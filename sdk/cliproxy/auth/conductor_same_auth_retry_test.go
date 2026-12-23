package auth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// brokenConnectionExecutor breaks the connection on the next failures calls and records which
// credential each call used.
type brokenConnectionExecutor struct {
	fail     error
	failures int
	// afterHeaders breaks a stream after its headers, before its first payload.
	afterHeaders bool
	calls        []string
}

func (*brokenConnectionExecutor) Identifier() string { return "claude" }

func (e *brokenConnectionExecutor) call(auth *Auth) error {
	e.calls = append(e.calls, auth.ID)
	if e.failures > 0 {
		e.failures--
		return e.fail
	}
	return nil
}

func (e *brokenConnectionExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errCall := e.call(auth); errCall != nil {
		return cliproxyexecutor.Response{}, errCall
	}
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *brokenConnectionExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func (e *brokenConnectionExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	errCall := e.call(auth)
	if errCall != nil && !e.afterHeaders {
		return nil, errCall
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	if errCall != nil {
		chunks <- cliproxyexecutor.StreamChunk{Err: errCall}
	} else {
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
	}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (*brokenConnectionExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*brokenConnectionExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// send runs one request of a session and returns the credentials it called, in order.
func (e *brokenConnectionExecutor) send(m *Manager, kind, model, session string) ([]string, error) {
	e.calls = nil
	providers := []string{"claude"}
	req := cliproxyexecutor.Request{Model: model}
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {session}}}
	var errSend error
	switch kind {
	case "execute":
		_, errSend = m.Execute(context.Background(), providers, req, opts)
	case "count":
		_, errSend = m.ExecuteCount(context.Background(), providers, req, opts)
	default:
		var stream *cliproxyexecutor.StreamResult
		stream, errSend = m.ExecuteStream(context.Background(), providers, req, opts)
		if errSend == nil {
			for chunk := range stream.Chunks {
				errSend = errors.Join(errSend, chunk.Err)
			}
		}
	}
	return e.calls, errSend
}

func badRecordMACError() error {
	return &url.Error{
		Op:  "Post",
		URL: "https://api.anthropic.com/v1/messages?beta=true",
		Err: &net.OpError{Op: "remote error", Err: errors.New("tls: bad record MAC")},
	}
}

// newBrokenConnectionPool returns a soonest-reset pool with session affinity whose session "bound"
// sits on the credential "late", although the strategy prefers "soon" for a new session.
func newBrokenConnectionPool(t *testing.T, rebindOn string, executor *brokenConnectionExecutor) (m *Manager, model, soon, late string) {
	t.Helper()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &SoonestResetSelector{}, RebindOn: rebindOn})
	t.Cleanup(selector.Stop)
	m = NewManager(nil, selector, nil)
	m.SetRetryConfig(0, 0, 0)
	m.RegisterExecutor(executor)

	suffix := uuid.NewString()
	model, soon, late = "claude-same-auth-"+suffix, "soon-"+suffix, "late-"+suffix
	register := func(authID string, weeklyReset time.Duration) {
		t.Helper()
		registry.GetGlobalRegistry().RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		auth := &Auth{ID: authID, Provider: "claude", Quota: claudeQuotaSignals("0.1", time.Now().Add(weeklyReset), "", time.Time{})}
		if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", authID, errRegister)
		}
	}
	register(late, 96*time.Hour)
	if calls, errSend := executor.send(m, "stream", model, "bound"); errSend != nil || !slices.Equal(calls, []string{late}) {
		t.Fatalf("bind session: calls = %v, error = %v; want [%s]", calls, errSend, late)
	}
	register(soon, 24*time.Hour)
	if calls, errSend := executor.send(m, "stream", model, "new"); errSend != nil || !slices.Equal(calls, []string{soon}) {
		t.Fatalf("new session: calls = %v, error = %v; want [%s]", calls, errSend, soon)
	}
	return m, model, soon, late
}

func TestBrokenConnectionRetriesTheSameCredentialFirst(t *testing.T) {
	brokenConnections := map[string]error{
		"bad record MAC":   badRecordMACError(),
		"connection reset": &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
	}
	for _, rebindOn := range []string{SessionAffinityRebindOnAny, SessionAffinityRebindOnQuota} {
		for _, kind := range []string{"stream", "stream after headers", "execute", "count"} {
			for name, errBroken := range brokenConnections {
				t.Run(rebindOn+"/"+kind+"/"+name, func(t *testing.T) {
					executor := &brokenConnectionExecutor{fail: errBroken, afterHeaders: kind == "stream after headers"}
					m, model, soon, late := newBrokenConnectionPool(t, rebindOn, executor)
					first, other := late, soon
					if kind == "count" {
						// Token counting has no session binding: the strategy picks.
						first, other = soon, late
					}

					executor.failures = 1
					if calls, errSend := executor.send(m, kind, model, "bound"); errSend != nil || !slices.Equal(calls, []string{first, first}) {
						t.Fatalf("one broken connection: calls = %v, error = %v; want %s twice", calls, errSend, first)
					}
					if calls, errSend := executor.send(m, "stream", model, "bound"); errSend != nil || !slices.Equal(calls, []string{late}) {
						t.Fatalf("next request: calls = %v, error = %v; want the session still on %s", calls, errSend, late)
					}

					executor.failures = 2
					if calls, errSend := executor.send(m, kind, model, "bound"); errSend != nil || !slices.Equal(calls, []string{first, first, other}) {
						t.Fatalf("two broken connections: calls = %v, error = %v; want %s twice, then %s", calls, errSend, first, other)
					}
				})
			}
		}
	}
}

// A cooling credential still counts as another one to fail over to, so the healthy one gets its
// second try at once and not only from a request-retry round, of which there are none here.
func TestBrokenConnectionRetriesAtOnceWhileTheOtherCredentialCools(t *testing.T) {
	previous := quotaCooldownDisabled.Swap(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	for _, kind := range []string{"stream", "execute"} {
		t.Run(kind, func(t *testing.T) {
			executor := &brokenConnectionExecutor{fail: badRecordMACError()}
			m, model, soon, late := newBrokenConnectionPool(t, SessionAffinityRebindOnQuota, executor)
			retryAfter := time.Hour
			m.MarkResult(context.Background(), Result{AuthID: soon, Provider: "claude", Model: model, RetryAfter: &retryAfter, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"}})

			executor.failures = 1
			if calls, errSend := executor.send(m, kind, model, "bound"); errSend != nil || !slices.Equal(calls, []string{late, late}) {
				t.Fatalf("calls = %v, error = %v; want %s twice", calls, errSend, late)
			}
		})
	}
}
