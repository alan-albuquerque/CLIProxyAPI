package auth

import "time"

// loginRetryAfter bounds the pool's Retry-After while a credential waits for a login. A person can
// sign in at any moment, but a client told to come back when another credential's quota resets,
// days later, gives up at once. Claude Code tries ten times, so it now waits about ten minutes.
const loginRetryAfter = time.Minute

// awaitsLogin reports whether a block has no known end: the login was refused, or the access token
// ran out and no refresh has replaced it.
func awaitsLogin(reason blockReason, next time.Time) bool {
	return reason == blockReasonOther && next.IsZero()
}

// capLoginRetry shortens earliest, the pool's next timed recovery, while a credential awaits a login.
func capLoginRetry(earliest, now time.Time, loginWait bool) time.Time {
	if limit := now.Add(loginRetryAfter); loginWait && earliest.After(limit) {
		return limit
	}
	return earliest
}

// loginWaitReason says why a credential awaits a login. Its model states cannot tell: they keep
// the last failure of a request.
func loginWaitReason(auth *Auth) string {
	if auth.Unavailable {
		if reason := cooldownReason(auth.StatusMessage, QuotaState{}, auth.LastError); reason != "" {
			return reason
		}
	}
	return "access token expired"
}
