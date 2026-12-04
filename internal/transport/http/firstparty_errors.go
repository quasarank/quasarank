package httpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// Remote opportunity-scorer error codes (D24). ErrRemote* is not part of
// domain.ErrorStatusAndCode, so the first-party transport maps it here.
const (
	codeScorerUpstreamError = "SCORER_UPSTREAM_ERROR"
	codeScorerUnavailable   = "SCORER_UNAVAILABLE"
	codeScorerTimeout       = "SCORER_TIMEOUT"
)

// Fixed, safe first-party messages. They never echo upstream text.
const (
	msgAuthConfigMissing = "Google OAuth client is not configured. Set QUASARANK_GOOGLE_OAUTH_CLIENT_ID " +
		"(and QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET when your client has one) in the Quasarank env file " +
		"(quasarank config init), check it with quasarank config check, then restart Quasarank."
	msgAPIDisabledFormat = "The %s is disabled for the Google Cloud project of your OAuth client. " +
		"Enable it in the Google Cloud console, wait a few minutes, then retry."
	msgMalformedResponse = "Google returned a response Quasarank could not read. Retry later."
	msgTransientError    = "Google could not be reached or returned a server error. Retry shortly."
	msgTransientTimeout  = "The Google request timed out. Retry shortly."
	msgScorerUpstream    = "The remote opportunity scorer rejected the request or returned an invalid response."
	msgScorerUnavailable = "The opportunity scorer is unavailable. Check the search.opportunity_scorer slot " +
		"configuration or retry later."
	msgScorerTimeout = "The remote opportunity scorer timed out. Retry shortly."
	// defaultAPIName names the API when an API_DISABLED error carries no API name.
	defaultAPIName = "Google API"
)

// writeFirstPartyError writes the flat error envelope for a Google, Search
// Console, opportunity or IndexNow service error (D4, D24):
//
//   - remote scorer failures map to 502 SCORER_UPSTREAM_ERROR (auth, quota,
//     invalid response), 503 SCORER_UNAVAILABLE (unavailable, not configured, no
//     local fallback) or 504 SCORER_TIMEOUT (deadline exceeded);
//   - QUOTA_EXHAUSTED adds retryable and retry_after_seconds;
//   - TRANSIENT_ERROR adds retryable and becomes 504 when the upstream timed out;
//   - AUTH_CONFIG_MISSING, API_DISABLED (naming APIError.API), MALFORMED_RESPONSE
//     and TRANSIENT_ERROR carry fixed safe messages;
//   - any other status below 500 carries the sanitized domain message, and an
//     unexpected failure is a masked 500.
//
// Every message passes through sanitizeExternalText, and 5xx causes are logged
// sanitized. REQUIRES_RECONNECT stays 424 so it never collides with the 401 of
// an expired lab_session.
func (s *Server) writeFirstPartyError(w http.ResponseWriter, r *http.Request, err error) {
	if status, code, msg, ok := scorerErrorStatus(err); ok {
		s.logFirstPartyError(r, code, err)
		var retryable *bool
		if code == codeScorerTimeout {
			retryable = boolPtr(true)
		}
		writeJSONErrorEnvelope(w, status, code, s.sanitizeExternalText(msg), retryable, nil)
		return
	}

	status, code := domain.ErrorStatusAndCode(err)
	var apiErr *google.APIError
	errors.As(err, &apiErr)

	var (
		msg        string
		retryable  *bool
		retryAfter *int
	)
	switch {
	case errors.Is(err, domain.ErrAuthConfigMissing):
		msg = msgAuthConfigMissing
	case errors.Is(err, domain.ErrAPIDisabled):
		api := defaultAPIName
		if apiErr != nil && strings.TrimSpace(apiErr.API) != "" {
			api = strings.TrimSpace(apiErr.API)
		}
		msg = fmt.Sprintf(msgAPIDisabledFormat, api)
	case errors.Is(err, domain.ErrMalformedResponse):
		msg = msgMalformedResponse
	case errors.Is(err, domain.ErrTransientUpstream):
		retryable = boolPtr(true)
		msg = msgTransientError
		if apiErr != nil && apiErr.Timeout {
			status = http.StatusGatewayTimeout
			msg = msgTransientTimeout
		}
	case errors.Is(err, domain.ErrQuotaExhausted):
		retryable = boolPtr(true)
		seconds := google.ParseRetryAfter("", time.Time{})
		if apiErr != nil && apiErr.RetryAfterSeconds > 0 {
			seconds = apiErr.RetryAfterSeconds
		}
		retryAfter = &seconds
		msg = domain.UserMessage(err)
	case status >= http.StatusInternalServerError:
		msg = "internal server error"
	default:
		msg = domain.UserMessage(err)
	}

	if status >= http.StatusInternalServerError {
		s.logFirstPartyError(r, code, err)
	}
	msg = strings.TrimSpace(s.sanitizeExternalText(msg))
	if msg == "" {
		msg = strings.ToLower(strings.ReplaceAll(code, "_", " "))
	}
	writeJSONErrorEnvelope(w, status, code, msg, retryable, retryAfter)
}

// scorerErrorStatus applies the D24 table to remote scorer failures. The
// deadline check runs first because the remote client wraps a timeout in
// domain.ErrRemoteUnavailable.
func scorerErrorStatus(err error) (status int, code, msg string, ok bool) {
	switch {
	case !isScorerError(err):
		return 0, "", "", false
	case isDeadlineError(err):
		return http.StatusGatewayTimeout, codeScorerTimeout, msgScorerTimeout, true
	case errors.Is(err, domain.ErrRemoteUnavailable),
		errors.Is(err, domain.ErrNotConfigured),
		errors.Is(err, domain.ErrLocalFallbackUnavailable):
		return http.StatusServiceUnavailable, codeScorerUnavailable, msgScorerUnavailable, true
	default:
		return http.StatusBadGateway, codeScorerUpstreamError, msgScorerUpstream, true
	}
}

func isScorerError(err error) bool {
	return errors.Is(err, domain.ErrRemoteAuth) ||
		errors.Is(err, domain.ErrRemoteQuota) ||
		errors.Is(err, domain.ErrRemoteUnavailable) ||
		errors.Is(err, domain.ErrInvalidResponse) ||
		errors.Is(err, domain.ErrNotConfigured) ||
		errors.Is(err, domain.ErrLocalFallbackUnavailable)
}

func isDeadlineError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// logFirstPartyError logs a failure with its sanitized cause. It never logs the
// query string, where OAuth callbacks carry the code and state.
func (s *Server) logFirstPartyError(r *http.Request, code string, err error) {
	if s.logger == nil {
		return
	}
	s.logger.ErrorContext(r.Context(), "first-party http handler error",
		slog.String("method", r.Method),
		slog.String("path", redactedRequestPath(r)),
		slog.String("code", code),
		slog.String("err", s.sanitizeExternalText(err.Error())),
	)
}

func boolPtr(v bool) *bool { return &v }
