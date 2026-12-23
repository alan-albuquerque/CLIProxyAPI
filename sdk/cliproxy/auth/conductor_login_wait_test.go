package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

// quotaResetIn is what the hub sent as Retry-After although a login was all it took.
const quotaResetIn = 340810 * time.Second

// refusedRefreshExecutor refuses every token refresh, as Anthropic does once a login has ended.
type refusedRefreshExecutor struct{ brokenConnectionExecutor }

func (*refusedRefreshExecutor) Refresh(context.Context, *Auth) (*Auth, error) {
	return nil, errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token expired"}`)
}

// loginWaitPool is a pool of Claude accounts with the hub's selector and retry settings.
type loginWaitPool struct {
	*Manager
	executor *refusedRefreshExecutor
	model    string
}

func newLoginWaitPool(t *testing.T) *loginWaitPool {
	t.Helper()
	previous := quotaCooldownDisabled.Swap(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &SoonestResetSelector{}})
	t.Cleanup(selector.Stop)
	p := &loginWaitPool{Manager: NewManager(nil, selector, nil), executor: &refusedRefreshExecutor{}, model: "claude-login-wait-" + uuid.NewString()}
	p.SetRetryConfig(3, 30*time.Second, 0)
	p.RegisterExecutor(p.executor)
	return p
}

func (p *loginWaitPool) add(t *testing.T, name string) string {
	t.Helper()
	authID := name + "-" + uuid.NewString()
	registry.GetGlobalRegistry().RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: p.model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	auth := &Auth{ID: authID, Provider: "claude", Metadata: map[string]any{
		"access_token":  "access-" + authID,
		"refresh_token": "refresh-" + authID,
		"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
	}}
	if _, errRegister := p.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register %s: %v", authID, errRegister)
	}
	return authID
}

func (p *loginWaitPool) useUpQuota(authID string) {
	retryAfter := quotaResetIn
	p.MarkResult(context.Background(), Result{AuthID: authID, Provider: "claude", Model: p.model, RetryAfter: &retryAfter, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"}})
}

func (p *loginWaitPool) expireAccessToken(authID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.auths[authID].Metadata["expired"] = time.Now().Add(-time.Second).Format(time.RFC3339)
}

// signOut takes the way of 12-22: the refresh is refused while the access token still works, the
// token runs out, and the refresh loop looks at the account once more.
func (p *loginWaitPool) signOut(t *testing.T, authID string) {
	t.Helper()
	p.refreshAuth(context.Background(), authID)
	if auth, _ := p.GetByID(authID); !auth.RequiresSignIn || auth.Unavailable {
		t.Fatalf("after the refused refresh: requires sign-in = %t, unavailable = %t; want true, false", auth.RequiresSignIn, auth.Unavailable)
	}
	p.expireAccessToken(authID)
	p.refreshAuth(context.Background(), authID)
	if auth, _ := p.GetByID(authID); !hasUnauthorizedAuthFailure(auth) {
		t.Fatalf("after the access token ran out: status = %s (%s); want the terminal unauthorized state", auth.Status, auth.StatusMessage)
	}
}

// send runs one streamed request and returns its status, its Retry-After in seconds (0 for none)
// and the "auth unavailable" log line.
func (p *loginWaitPool) send(t *testing.T) (errSend error, retryAfter int, logLine string) {
	t.Helper()
	hook := setupTestLoggerHook(t)
	_, errSend = p.executor.send(p.Manager, "stream", p.model, "session")
	if errSend == nil {
		t.Fatal("request succeeded, want no account available")
	}
	if header := SafeResponseHeaders(errSend).Get("Retry-After"); header != "" {
		seconds, errParse := strconv.Atoi(header)
		if errParse != nil {
			t.Fatalf("Retry-After = %q: %v", header, errParse)
		}
		retryAfter = seconds
	}
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel && strings.HasPrefix(entry.Message, "auth unavailable: ") {
			logLine = entry.Message
		}
	}
	return errSend, retryAfter, logLine
}

func TestRetryAfterIsShortWhileAnAccountWaitsForALogin(t *testing.T) {
	for name, tc := range map[string]struct {
		end    func(*loginWaitPool, *testing.T, string)
		reason string
	}{
		"login refused":             {end: (*loginWaitPool).signOut, reason: "unauthorized (refresh token invalid)"},
		"access token just expired": {end: func(p *loginWaitPool, _ *testing.T, authID string) { p.expireAccessToken(authID) }, reason: "access token expired"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newLoginWaitPool(t)
			working, waiting := p.add(t, "working"), p.add(t, "waiting")
			tc.end(p, t, waiting)

			// The request that uses up the quota of the last working account.
			p.executor.fail = &retryAfterStatusError{status: http.StatusTooManyRequests, message: "quota exhausted", retryAfter: quotaResetIn}
			p.executor.failures = 1
			errSend, retryAfter, _ := p.send(t)
			if status := statusCodeFromError(errSend); status != http.StatusTooManyRequests || retryAfter < 1 || retryAfter > 60 {
				t.Errorf("last request: status = %d, Retry-After = %d (%v); want 429 with at most 60", status, retryAfter, errSend)
			}

			// Every request after it.
			errSend, retryAfter, logLine := p.send(t)
			if status := statusCodeFromError(errSend); status != http.StatusServiceUnavailable || retryAfter < 1 || retryAfter > 60 {
				t.Errorf("next request: status = %d, Retry-After = %d (%v); want 503 with at most 60", status, retryAfter, errSend)
			}
			for _, want := range []string{"2 of 2 candidate(s)", working + ", reason=quota, remaining=94h", waiting + ", reason=" + tc.reason + ", remaining=unknown"} {
				if !strings.Contains(logLine, want) {
					t.Errorf("log line = %q, want %q in it", logLine, want)
				}
			}
		})
	}
}

func TestPoolsWithoutAMixedStateKeepTheirErrors(t *testing.T) {
	t.Run("all cooling", func(t *testing.T) {
		p := newLoginWaitPool(t)
		p.useUpQuota(p.add(t, "first"))
		p.useUpQuota(p.add(t, "second"))
		errSend, retryAfter, _ := p.send(t)
		if status := statusCodeFromError(errSend); status != http.StatusTooManyRequests || retryAfter < 340000 {
			t.Fatalf("status = %d, Retry-After = %d (%v); want 429 with the quota reset", status, retryAfter, errSend)
		}
	})
	t.Run("all signed out", func(t *testing.T) {
		p := newLoginWaitPool(t)
		p.signOut(t, p.add(t, "first"))
		p.signOut(t, p.add(t, "second"))
		errSend, retryAfter, _ := p.send(t)
		if !IsTerminalAuthError(errSend) || retryAfter != 0 {
			t.Fatalf("error = %v, Retry-After = %d; want the terminal auth error without one", errSend, retryAfter)
		}
	})
}

func TestAuthUnavailableLogNamesAServerErrorCooldown(t *testing.T) {
	p := newLoginWaitPool(t)
	authID := p.add(t, "failing")
	p.MarkResult(context.Background(), Result{AuthID: authID, Provider: "claude", Model: p.model, Error: &Error{HTTPStatus: http.StatusBadGateway, Message: "<html>\nbad gateway\n</html>"}})
	_, _, logLine := p.send(t)
	if want := authID + ", reason=<html> bad gateway </html>, remaining=1m0s"; !strings.Contains(logLine, want) {
		t.Fatalf("log line = %q, want %q in it", logLine, want)
	}
}
