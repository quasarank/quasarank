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

	// ErrBudgetExceeded indicates a paid external call exceeds single-call, daily, or per-invocation USD budget limits.
	ErrBudgetExceeded = errors.New("domain: budget exceeded")

	// ErrEstimateOnly indicates a dry-run --estimate-only short-circuit completed with zero egress and zero ledger writes.
	ErrEstimateOnly = errors.New("domain: estimate only")

	// ErrExternalNotConfigured indicates required external commercial provider or LLM credentials are missing or partially configured.
	ErrExternalNotConfigured = errors.New("domain: external provider not configured")

	// ErrExternalAuth indicates an external data or LLM provider rejected authentication or authorization (HTTP 401/403).
	ErrExternalAuth = errors.New("domain: external authentication failed")

	// ErrExternalBalance indicates an external commercial provider account or prepaid proxy balance is depleted (HTTP 402).
	ErrExternalBalance = errors.New("domain: external balance depleted")

	// ErrExternalRateLimited indicates an external data or LLM provider rejected a request due to rate limits (HTTP 429).
	ErrExternalRateLimited = errors.New("domain: external rate limit exceeded")

	// ErrExternalUnavailable indicates an external data or LLM provider failed with 5xx, timeout, or network failure.
	ErrExternalUnavailable = errors.New("domain: external provider unavailable")

	// ErrExternalUnsupportedEndpoint indicates the configured external provider route does not support the requested endpoint.
	ErrExternalUnsupportedEndpoint = errors.New("domain: external endpoint unsupported")

	// ErrInvalidModelName indicates a pre-call model catalog validation rejected an unknown AI engine or model_name.
	ErrInvalidModelName = errors.New("domain: invalid model name")

	// ErrUnknownLocation indicates a requested sub-country local research location was not found in the location catalog.
	ErrUnknownLocation = errors.New("domain: unknown location")

	// ErrTagInUse indicates a saved keyword tag cannot be deleted while it is still assigned to saved keywords.
	ErrTagInUse = errors.New("domain: tag in use")

	// ErrForbidden indicates the caller lacks permission for the requested resource,
	// such as binding a Search Console site the Google account cannot read.
	ErrForbidden = errors.New("domain: forbidden")

	// ErrAuthConfigMissing indicates the Google OAuth client credentials are not configured.
	ErrAuthConfigMissing = errors.New("domain: google oauth client not configured")

	// ErrNotConnected indicates the project has no Google connection for the requested provider.
	ErrNotConnected = errors.New("domain: google account not connected")

	// ErrPropertyNotSelected indicates a Google connection exists but no Search Console site
	// or GA4 property is bound to it yet.
	ErrPropertyNotSelected = errors.New("domain: google property not selected")

	// ErrRequiresReconnect indicates the Google grant is unusable (missing or revoked refresh
	// token, invalid access token, or insufficient scope) and the user must reconnect. It maps
	// to 424, never 401, so it cannot be confused with a local session expiry.
	ErrRequiresReconnect = errors.New("domain: google connection requires reconnect")

	// ErrAPIDisabled indicates the Google API is disabled for the OAuth client's cloud project.
	ErrAPIDisabled = errors.New("domain: google api disabled")

	// ErrSiteInaccessible indicates the bound Search Console site returned 403 or 404.
	ErrSiteInaccessible = errors.New("domain: search console site inaccessible")

	// ErrPropertyInaccessible indicates the bound GA4 property returned 403 or 404.
	ErrPropertyInaccessible = errors.New("domain: analytics property inaccessible")

	// ErrReportIncompatible indicates the GA4 Data API rejected the requested report (HTTP 400).
	ErrReportIncompatible = errors.New("domain: report incompatible")

	// ErrQuotaExhausted indicates a first-party Google API quota or rate limit was hit (HTTP 429).
	ErrQuotaExhausted = errors.New("domain: quota exhausted")

	// ErrMalformedResponse indicates a first-party upstream 2xx body failed schema, header,
	// or numeric validation.
	ErrMalformedResponse = errors.New("domain: malformed upstream response")

	// ErrTransientUpstream indicates a first-party upstream timeout, network error, or HTTP 5xx.
	ErrTransientUpstream = errors.New("domain: transient upstream error")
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
	case errors.Is(err, ErrBudgetExceeded):
		return http.StatusPaymentRequired, "BUDGET_EXCEEDED"
	case errors.Is(err, ErrEstimateOnly):
		return http.StatusOK, "ESTIMATE_ONLY"
	case errors.Is(err, ErrExternalNotConfigured):
		return http.StatusPreconditionFailed, "EXTERNAL_NOT_CONFIGURED"
	case errors.Is(err, ErrExternalAuth):
		return http.StatusBadGateway, "EXTERNAL_AUTH_FAILED"
	case errors.Is(err, ErrExternalBalance):
		return http.StatusPaymentRequired, "EXTERNAL_BALANCE_DEPLETED"
	case errors.Is(err, ErrExternalRateLimited):
		return http.StatusTooManyRequests, "RATE_LIMITED"
	case errors.Is(err, ErrExternalUnavailable):
		return http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"
	case errors.Is(err, ErrExternalUnsupportedEndpoint):
		return http.StatusNotImplemented, "ENDPOINT_UNSUPPORTED"
	case errors.Is(err, ErrInvalidModelName):
		return http.StatusBadRequest, "INVALID_MODEL_NAME"
	case errors.Is(err, ErrUnknownLocation):
		return http.StatusBadRequest, "UNKNOWN_LOCATION"
	case errors.Is(err, ErrTagInUse):
		return http.StatusConflict, "TAG_IN_USE"
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden, "FORBIDDEN"
	case errors.Is(err, ErrAuthConfigMissing):
		return http.StatusServiceUnavailable, "AUTH_CONFIG_MISSING"
	case errors.Is(err, ErrNotConnected):
		return http.StatusNotFound, "NOT_CONNECTED"
	case errors.Is(err, ErrPropertyNotSelected):
		return http.StatusConflict, "PROPERTY_NOT_SELECTED"
	case errors.Is(err, ErrRequiresReconnect):
		return http.StatusFailedDependency, "REQUIRES_RECONNECT"
	case errors.Is(err, ErrAPIDisabled):
		return http.StatusServiceUnavailable, "API_DISABLED"
	case errors.Is(err, ErrSiteInaccessible):
		return http.StatusForbidden, "SITE_INACCESSIBLE"
	case errors.Is(err, ErrPropertyInaccessible):
		return http.StatusForbidden, "PROPERTY_INACCESSIBLE"
	case errors.Is(err, ErrReportIncompatible):
		return http.StatusBadRequest, "REPORT_INCOMPATIBLE"
	case errors.Is(err, ErrQuotaExhausted):
		return http.StatusTooManyRequests, "QUOTA_EXHAUSTED"
	case errors.Is(err, ErrMalformedResponse):
		return http.StatusBadGateway, "MALFORMED_RESPONSE"
	case errors.Is(err, ErrTransientUpstream):
		return http.StatusBadGateway, "TRANSIENT_ERROR"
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
	{ErrBudgetExceeded, "budget exceeded"},
	{ErrEstimateOnly, "estimate only"},
	{ErrExternalNotConfigured, "external provider not configured"},
	{ErrExternalAuth, "external authentication failed"},
	{ErrExternalBalance, "external balance depleted"},
	{ErrExternalRateLimited, "external rate limit exceeded"},
	{ErrExternalUnavailable, "external provider unavailable"},
	{ErrExternalUnsupportedEndpoint, "external endpoint unsupported"},
	{ErrInvalidModelName, "invalid model name"},
	{ErrUnknownLocation, "unknown location"},
	{ErrTagInUse, "tag is in use"},
	{ErrForbidden, "forbidden"},
	{ErrAuthConfigMissing, "Google OAuth client is not configured"},
	{ErrNotConnected, "Google account is not connected"},
	{ErrPropertyNotSelected, "no Google property is selected"},
	{ErrRequiresReconnect, "Google connection requires reconnect"},
	{ErrAPIDisabled, "Google API is disabled for this cloud project"},
	{ErrSiteInaccessible, "Search Console site is inaccessible"},
	{ErrPropertyInaccessible, "Analytics property is inaccessible"},
	{ErrReportIncompatible, "report is incompatible"},
	{ErrQuotaExhausted, "quota exhausted"},
	{ErrMalformedResponse, "malformed upstream response"},
	{ErrTransientUpstream, "transient upstream error"},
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
	case err == nil, errors.Is(err, ErrEstimateOnly):
		return 0
	case errors.Is(err, ErrBudgetExceeded):
		return 4
	case errors.Is(err, ErrValidation),
		errors.Is(err, ErrExternalNotConfigured),
		errors.Is(err, ErrInvalidModelName),
		errors.Is(err, ErrUnknownLocation):
		return 2
	case errors.Is(err, ErrNotFound),
		errors.Is(err, ErrConflict),
		errors.Is(err, ErrTagInUse),
		errors.Is(err, ErrBlockedTarget),
		errors.Is(err, ErrExternalAuth),
		errors.Is(err, ErrExternalBalance),
		errors.Is(err, ErrExternalRateLimited),
		errors.Is(err, ErrExternalUnavailable),
		errors.Is(err, ErrExternalUnsupportedEndpoint):
		return 3
	case errors.Is(err, ErrAuthConfigMissing),
		errors.Is(err, ErrReportIncompatible):
		return 2
	case errors.Is(err, ErrForbidden),
		errors.Is(err, ErrNotConnected),
		errors.Is(err, ErrPropertyNotSelected),
		errors.Is(err, ErrRequiresReconnect),
		errors.Is(err, ErrAPIDisabled),
		errors.Is(err, ErrSiteInaccessible),
		errors.Is(err, ErrPropertyInaccessible),
		errors.Is(err, ErrQuotaExhausted),
		errors.Is(err, ErrMalformedResponse),
		errors.Is(err, ErrTransientUpstream):
		return 3
	default:
		return 1
	}
}
