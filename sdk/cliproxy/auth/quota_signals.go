package auth

import (
	"context"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	maxQuotaSignalHeaders = 64
	maxQuotaSignalValue   = 512
)

// ProviderSupportsQuotaObservation reports whether the named provider emits a
// passive credential-level quota snapshot understood by collectQuotaSignals.
func ProviderSupportsQuotaObservation(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude", "codex", "devin":
		return true
	default:
		return false
	}
}

// ObserveResponseHeadersForProvider replaces the passive quota snapshot with the
// signals carried by the current upstream response.
//
// The snapshot is replaced rather than merged: a watermark such as Retry-After
// or a "limit reached" flag only appears on the response that produced it, so
// accumulating signals across responses would leave an expired value visible
// indefinitely. Responses that carry no quota signal at all (transport
// failures, 5xx, unrelated endpoints) leave the previous snapshot untouched.
//
// This function only ever touches ObservedAt and Signals. Cooldown and
// scheduling fields are never read or written here.
func (q *QuotaState) ObserveResponseHeadersForProvider(provider string, headers http.Header, observedAt time.Time) bool {
	if q == nil {
		return false
	}
	if !ProviderSupportsQuotaObservation(provider) {
		return q.ClearObservationSignals()
	}
	next := collectQuotaSignals(provider, headers)
	if len(next) == 0 {
		return false
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	q.Signals = next
	q.ObservedAt = observedAt
	return true
}

// ClearObservationSignals removes only passive observation data. It leaves
// cooldown and scheduler state untouched.
func (q *QuotaState) ClearObservationSignals() bool {
	if q == nil || (len(q.Signals) == 0 && q.ObservedAt.IsZero()) {
		return false
	}
	q.Signals = nil
	q.ObservedAt = time.Time{}
	return true
}

// cooldownFieldsOf copies only scheduler cooldown fields. Observation data is
// omitted so cooldown persistence and restore cannot replace a live snapshot.
func cooldownFieldsOf(q QuotaState) QuotaState {
	return QuotaState{
		Exceeded:      q.Exceeded,
		Reason:        q.Reason,
		NextRecoverAt: q.NextRecoverAt,
		BackoffLevel:  q.BackoffLevel,
	}
}

// applyCooldownFields writes only scheduler cooldown fields. ObservedAt and
// Signals are left untouched so a cooldown transition cannot erase the last
// upstream watermark.
func applyCooldownFields(dst *QuotaState, cooldown QuotaState) {
	if dst == nil {
		return
	}
	dst.Exceeded = cooldown.Exceeded
	dst.Reason = cooldown.Reason
	dst.NextRecoverAt = cooldown.NextRecoverAt
	dst.BackoffLevel = cooldown.BackoffLevel
	dst.cooldownSignals = maps.Clone(cooldown.cooldownSignals)
	dst.cooldownEvaluated = cooldown.Exceeded || cooldown.cooldownEvaluated
}

// copyCooldownFields copies scheduler cooldown fields from an existing
// QuotaState verbatim without altering cooldownEvaluated or touching passive
// observation fields (ObservedAt and Signals).
func copyCooldownFields(dst *QuotaState, source QuotaState) {
	if dst == nil {
		return
	}
	dst.Exceeded = source.Exceeded
	dst.Reason = source.Reason
	dst.NextRecoverAt = source.NextRecoverAt
	dst.BackoffLevel = source.BackoffLevel
	dst.cooldownSignals = maps.Clone(source.cooldownSignals)
	dst.cooldownEvaluated = source.cooldownEvaluated
}

func rejectedClaudeSignalsForCooldown(provider string, headers http.Header) map[string]string {
	if !strings.EqualFold(strings.TrimSpace(provider), "claude") {
		return nil
	}
	signals := collectQuotaSignals("claude", headers)
	if !hasRejectedClaudeUnifiedSignals(signals) {
		return nil
	}
	return signals
}

func sanitizePersistedClaudeCooldownSignals(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	headers := make(http.Header, len(raw))
	for key, val := range raw {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(key)), "anthropic-ratelimit-unified-") {
			headers.Set(key, val)
		}
	}
	return rejectedClaudeSignalsForCooldown("claude", headers)
}

// collectQuotaSignals builds the bounded snapshot for a single response.
func collectQuotaSignals(provider string, headers http.Header) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	names := make([]string, 0, len(headers))
	values := make(map[string]string, len(headers))
	for key, headerValues := range headers {
		canonicalKey := http.CanonicalHeaderKey(strings.TrimSpace(key))
		if !isQuotaSignalHeaderForProvider(provider, canonicalKey) || len(headerValues) == 0 {
			continue
		}
		value := strings.TrimSpace(headerValues[len(headerValues)-1])
		if !validQuotaSignalValue(value) {
			continue
		}
		if _, exists := values[canonicalKey]; !exists {
			names = append(names, canonicalKey)
		}
		values[canonicalKey] = value
	}
	if len(names) == 0 {
		return nil
	}
	// Rank then sort so truncation is deterministic and keeps credential-level
	// watermarks (plan, credits, primary) ahead of additional-limit namespaces.
	sort.Slice(names, func(i, j int) bool {
		ri, rj := quotaSignalRetentionRank(names[i]), quotaSignalRetentionRank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	if len(names) > maxQuotaSignalHeaders {
		names = names[:maxQuotaSignalHeaders]
	}
	signals := make(map[string]string, len(names))
	for _, name := range names {
		signals[name] = values[name]
	}
	return signals
}

// validQuotaSignalValue rejects empty, oversized, and control-character values.
// Observed values reach the plain-text upstream request log, so a value
// containing CR/LF could otherwise forge a header line there.
func validQuotaSignalValue(value string) bool {
	if value == "" || len(value) > maxQuotaSignalValue {
		return false
	}
	for _, char := range value {
		if char < 0x20 || char == 0x7f {
			return false
		}
	}
	return true
}

func quotaSignalRetentionRank(name string) int {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "retry-after", strings.HasPrefix(lower, "anthropic-ratelimit-unified-"):
		return 0
	case lower == "x-codex-plan-type", lower == "x-codex-active-limit", strings.HasPrefix(lower, "x-codex-credits-"):
		return 1
	case lower == "x-codex-allowed", lower == "x-codex-limit-reached",
		strings.HasPrefix(lower, "x-codex-primary-"), strings.HasPrefix(lower, "x-codex-secondary-"):
		return 2
	case strings.HasPrefix(lower, "x-codex-code-review-"):
		return 3
	case strings.HasPrefix(lower, "x-codex-additional-"):
		return 5
	case strings.HasPrefix(lower, "x-codex-"):
		return 4
	default:
		return 6
	}
}

func isQuotaSignalHeaderForProvider(provider, name string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "retry-after" {
		return provider == "claude" || provider == "codex"
	}
	if strings.HasPrefix(name, "anthropic-ratelimit-unified-") {
		return provider == "claude"
	}
	if strings.HasPrefix(name, "x-ratelimit-") {
		// Observed Codex responses do not carry x-ratelimit-* headers; the only
		// upstream seen emitting them is Grok, which is excluded from quota
		// observation. The rule is kept so a future Codex rollout is captured
		// without another change, but it is expected to be inert today.
		return provider == "codex"
	}
	if !strings.HasPrefix(name, "x-codex-") {
		return false
	}
	if provider != "codex" {
		return false
	}
	if name == "x-codex-active-limit" || name == "x-codex-plan-type" ||
		strings.HasPrefix(name, "x-codex-credits-") {
		return true
	}
	// Codex namespaces each additional limit by a short name on the HTTP path
	// (x-codex-bengalfox-primary-used-percent) and by limit name on the
	// websocket path (x-codex-additional-<limit>-primary-used-percent), so the
	// suffix is matched instead of an exhaustive header list.
	for _, marker := range []string{
		"-allowed",
		"-limit-reached",
		"-limit-name",
		"-used-percent",
		"-window-minutes",
		"-reset-after-seconds",
		"-reset-at",
		"-over-secondary-limit-percent",
	} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// mergeQuotaObservation keeps the newest observation snapshot instead of
// unioning signals captured at different times, so merging an older snapshot
// can never resurrect a stale watermark.
func mergeQuotaObservation(target, source QuotaState) QuotaState {
	if source.ObservedAt.IsZero() || source.ObservedAt.Before(target.ObservedAt) {
		return target
	}
	target.ObservedAt = source.ObservedAt
	target.Signals = source.Clone().Signals
	return target
}

var quotaObservationIdentityKeys = []string{
	AttributeConfiguredAccountID,
	"account_id",
	"account_uuid",
	"organization_uuid",
	"org_id",
	"team_id",
	"user_id",
	"user_name",
	"sub",
	"email",
}

func authQuotaIdentityField(auth *Auth, key string) string {
	if auth == nil || key == "" {
		return ""
	}
	if key == AttributeConfiguredAccountID {
		return auth.ConfiguredAccountID()
	}
	if value := authMetadataString(auth, key); value != "" {
		return value
	}
	return authAttribute(auth, key)
}

// sameQuotaObservationAccount reports whether existing and incoming still
// belong to the same provider account so passive quota observations can be
// carried across updates (including disable and re-enable transitions).
func sameQuotaObservationAccount(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	existingProvider := strings.ToLower(strings.TrimSpace(existing.Provider))
	incomingProvider := strings.ToLower(strings.TrimSpace(incoming.Provider))
	if existingProvider == "" || existingProvider != incomingProvider {
		return false
	}
	if existing.AuthKind() != incoming.AuthKind() {
		return false
	}
	if authQuotaIdentityField(existing, "base_url") != authQuotaIdentityField(incoming, "base_url") {
		return false
	}
	secretsChanged := secretGrantChanged(existing, incoming) ||
		authQuotaIdentityField(existing, "session_token") != authQuotaIdentityField(incoming, "session_token") ||
		(existingProvider == "devin" && DevinSessionToken(existing) != DevinSessionToken(incoming))
	matchedIdentity := false
	for _, key := range quotaObservationIdentityKeys {
		existingVal := authQuotaIdentityField(existing, key)
		incomingVal := authQuotaIdentityField(incoming, key)
		if existingVal == "" && incomingVal == "" {
			continue
		}
		if existingVal != "" && incomingVal != "" {
			equal := existingVal == incomingVal
			if key == "email" {
				equal = strings.EqualFold(existingVal, incomingVal)
			}
			if !equal {
				return false
			}
			matchedIdentity = true
			continue
		}
		if secretsChanged {
			return false
		}
	}
	if !secretsChanged || matchedIdentity {
		return true
	}
	existingRT := authRefreshToken(existing)
	return existingRT != "" && existingRT == authRefreshToken(incoming)
}

// MergeObservationSignals merges polled signals into the passive snapshot and
// stamps it with observedAt. Unlike ObserveResponseHeadersForProvider, keys
// absent from signals are kept. Nothing changes when the current snapshot was
// observed after observedAt, so a poll never overwrites a newer response.
// Cooldown and scheduling fields are never read or written here.
func (q *QuotaState) MergeObservationSignals(signals map[string]string, observedAt time.Time) bool {
	if q == nil || len(signals) == 0 || observedAt.IsZero() || q.ObservedAt.After(observedAt) {
		return false
	}
	merged := make(map[string]string, len(q.Signals)+len(signals))
	for key, value := range q.Signals {
		merged[key] = value
	}
	for key, value := range signals {
		merged[key] = value
	}
	q.Signals = merged
	q.ObservedAt = observedAt
	return true
}

// MergeQuotaSignals merges polled quota signals into the in-memory quota
// snapshot of the auth with the given id and syncs the scheduler. The change is
// not persisted. It reports false when the auth is unknown or already holds an
// observation newer than observedAt.
func (m *Manager) MergeQuotaSignals(id string, signals map[string]string, observedAt time.Time) bool {
	if m == nil || id == "" || len(signals) == 0 {
		return false
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.Lock()
	auth := m.auths[id]
	if auth == nil || !auth.Quota.MergeObservationSignals(signals, observedAt) {
		m.mu.Unlock()
		return false
	}
	auth.Generation++
	auth.UpdatedAt = time.Now()
	snapshot := auth.Clone()
	m.mu.Unlock()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	return true
}

// ClearRecoveredCredentialQuota ends an active credential_quota cooldown on the
// auth with the given id. Call it only when a usage poll newer than the
// cooldown shows every quota window has room: the deadline taken from a 429's
// Retry-After can outlive the limit, for example when the provider resets
// usage early, and polling alone never clears it. The Retry-After and overall
// Anthropic-Ratelimit-Unified-Status signals left by the rejected response are
// dropped too. Auths with a terminal unauthorized failure are left alone. It
// reports whether a cooldown was cleared.
func (m *Manager) ClearRecoveredCredentialQuota(ctx context.Context, id string) (bool, error) {
	if m == nil || id == "" {
		return false, nil
	}
	now := time.Now()
	releaseMutation := m.lockAuthMutation(id)
	m.mu.Lock()
	auth := m.auths[id]
	if auth == nil || !auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" ||
		!auth.Quota.NextRecoverAt.After(now) || hasUnauthorizedAuthFailure(auth) {
		m.mu.Unlock()
		releaseMutation()
		return false, nil
	}
	if len(auth.Quota.Signals) > 0 {
		signals := maps.Clone(auth.Quota.Signals)
		delete(signals, "Retry-After")
		delete(signals, "Anthropic-Ratelimit-Unified-Status")
		auth.Quota.Signals = signals
	}
	m.mu.Unlock()
	releaseMutation()
	if _, _, errReset := m.ResetQuota(ctx, id); errReset != nil {
		return true, errReset
	}
	return true, nil
}
