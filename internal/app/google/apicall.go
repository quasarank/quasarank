package google

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// Shared first-party request helpers. The OAuth endpoint client, the Search
// Console client and the GA4 client all send their round trips, name their
// errors and record their outcomes through these, so there is one copy of each.

const jsonContentType = "application/json"

// DoJSON sends one Google API request through the egress guard under timeout
// and returns the status, headers and size-limited body. A non-nil payload is
// sent as application/json; a non-empty bearer is sent as the Authorization
// header. A failed round trip returns zero values and the error from
// ClassifyTransportError, which never carries the request URL or bearer.
func DoJSON(ctx context.Context, httpc *netguard.Client, timeout time.Duration, method, endpoint string, payload []byte, bearer string) (int, http.Header, []byte, error) {
	return doRequest(ctx, httpc, timeout, method, endpoint, jsonContentType, payload, bearer)
}

// doRequest is the single authorized round trip behind DoJSON and the OAuth
// client's form posts. contentType is sent only with a non-nil payload.
func doRequest(ctx context.Context, httpc *netguard.Client, timeout time.Duration, method, endpoint, contentType string, payload []byte, bearer string) (int, http.Header, []byte, error) {
	if httpc == nil {
		return 0, nil, nil, errors.New("google: outbound http client not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var reqBody io.Reader
	if payload != nil {
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return 0, nil, nil, errors.New("google: build request: invalid endpoint url")
	}
	if payload != nil {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", jsonContentType)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, body, err := httpc.DoLimited(req)
	if err != nil {
		return 0, nil, nil, ClassifyTransportError(err)
	}
	return resp.StatusCode, resp.Header, body, nil
}

// WithAPIName fills an empty APIError.API (transport failures carry none) with
// api, returning a copy so a shared error value is never mutated. nil, errors
// that are not an *APIError, and an *APIError that already names its API are
// returned unchanged.
func WithAPIName(err error, api string) error {
	var apiErr *APIError
	if err == nil || !errors.As(err, &apiErr) || apiErr.API != "" {
		return err
	}
	cp := *apiErr
	cp.API = api
	return &cp
}

// MalformedResponse builds the ErrMalformedResponse *APIError for a 2xx body
// from res that fails validation. msg is caller text; never pass upstream bytes.
func MalformedResponse(res Resource, status int, msg string) error {
	return malformed(res, status, msg)
}

// OutcomeRecorder records a first-party upstream outcome on a connection so
// auth_status follows it; *Service satisfies it.
type OutcomeRecorder interface {
	RecordAPIOutcome(ctx context.Context, provider string, projectID uuid.UUID, err error) error
}

var _ OutcomeRecorder = (*Service)(nil)

// RecordOutcomeBestEffort records outcome for provider and projectID through
// rec. A bookkeeping failure is logged at warn level as "<provider> auth
// status update failed", never returned. A nil logger discards.
func RecordOutcomeBestEffort(ctx context.Context, rec OutcomeRecorder, logger *slog.Logger, provider string, projectID uuid.UUID, outcome error) {
	rerr := rec.RecordAPIOutcome(ctx, provider, projectID, outcome)
	if rerr == nil || logger == nil {
		return
	}
	logger.WarnContext(ctx, provider+" auth status update failed",
		slog.String("project_id", projectID.String()), slog.String("cause", rerr.Error()))
}
