package domain

import (
	"errors"
	"net/http"
	"strings"
)

var (
	// ErrNotConfigured indicates that a capability slot is not configured for execution.
	ErrNotConfigured = errors.New("domain: capability not configured")

	// ErrRemoteAuth indicates that a remote capability endpoint rejected authentication or authorization (HTTP 401/403).
	ErrRemoteAuth = errors.New("domain: remote capability authentication failed")

	// ErrRemoteQuota indicates that a remote capability endpoint rejected a call due to quota or rate limits (HTTP 402/429).
	ErrRemoteQuota = errors.New("domain: remote capability quota or rate limit exceeded")

	// ErrRemoteUnavailable indicates that a remote capability endpoint failed with 5xx, network error, or timeout.
	ErrRemoteUnavailable = errors.New("domain: remote capability unavailable")

	// ErrInvalidResponse indicates that a remote capability endpoint returned malformed JSON, an error envelope, or an invalid payload.
	ErrInvalidResponse = errors.New("domain: invalid remote capability response")

	// ErrLocalFallbackUnavailable indicates that fallback_local was requested after a remote failure,
	// but no local implementation is registered for the capability slot.
	ErrLocalFallbackUnavailable = errors.New("domain: local fallback implementation unavailable")

	// ErrValidation indicates invalid caller input, domain, cron expression, cap limit, or api_swap merge.
	ErrValidation = errors.New("domain: validation failed")

	// ErrNotFound indicates a missing or archived entity such as a project, job, schedule, or setting.
	ErrNotFound = errors.New("domain: not found")

	// ErrConflict indicates a state or uniqueness conflict such as archiving the last active project
	// or cancelling a terminal job.
	ErrConflict = errors.New("domain: conflict")

	// ErrBlockedTarget indicates an SSRF-blocked target host, private/metadata IP, or disallowed URL scheme.
	ErrBlockedTarget = errors.New("domain: target blocked")

	// ErrStepRetriesExhausted indicates a re-attempt on a failed paid_submission or an exhausted job step.
	ErrStepRetriesExhausted = errors.New("domain: step retries exhausted")

	// ErrPaidStepUncertain indicates a crash left a paid_submission step in running state; fail closed
	// to prevent duplicate paid upstream calls.
	ErrPaidStepUncertain = errors.New("domain: paid step state uncertain")

	// ErrDatabase indicates a persistence or database driver failure.
	ErrDatabase = errors.New("domain: database error")
)

// ErrorStatusAndCode maps a domain sentinel error (including wrapped errors) to its
// canonical HTTP status code and machine-readable error code.
func ErrorStatusAndCode(err error) (status int, code string) {
	switch {
	case err == nil:
		return http.StatusOK, ""
	case errors.Is(err, ErrValidation):
		return http.StatusBadRequest, "VALIDATION_ERROR"
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound, "NOT_FOUND"
	case errors.Is(err, ErrConflict):
		return http.StatusConflict, "CONFLICT"
	case errors.Is(err, ErrBlockedTarget):
		return http.StatusUnprocessableEntity, "TARGET_BLOCKED"
	case errors.Is(err, ErrStepRetriesExhausted):
		return http.StatusConflict, "STEP_RETRIES_EXHAUSTED"
	case errors.Is(err, ErrPaidStepUncertain):
		return http.StatusConflict, "PAID_STEP_UNCERTAIN"
	default:
		return http.StatusInternalServerError, "INTERNAL_ERROR"
	}
}

// userMessageSentinels lists the sentinels whose "domain: ..." prefix UserMessage strips,
// with the plain fallback used when the sentinel carries no detail.
var userMessageSentinels = []struct {
	err      error
	fallback string
}{
	{ErrValidation, "validation failed"},
	{ErrNotFound, "not found"},
	{ErrConflict, "conflict"},
	{ErrBlockedTarget, "target blocked"},
	{ErrStepRetriesExhausted, "step retries exhausted"},
	{ErrPaidStepUncertain, "paid step state uncertain"},
}

// UserMessage returns the caller-facing text of err with any leading domain
// sentinel prefix ("domain: not found: ") removed. A bare sentinel yields its
// plain fallback ("not found"); any other error yields its trimmed text. It is
// shared by the HTTP and MCP transports so both present identical messages.
func UserMessage(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	for _, s := range userMessageSentinels {
		if msg == s.err.Error() {
			return s.fallback
		}
		if trimmed, ok := strings.CutPrefix(msg, s.err.Error()+": "); ok {
			if trimmed = strings.TrimSpace(trimmed); trimmed != "" {
				return trimmed
			}
			return s.fallback
		}
	}
	return msg
}

// CLIExitCode maps an error to its canonical process exit code for CLI commands.
func CLIExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrValidation):
		return 2
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrConflict), errors.Is(err, ErrBlockedTarget):
		return 3
	default:
		return 1
	}
}
