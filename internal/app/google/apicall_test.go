package google_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// seenRequest is what the loopback server observed for one request.
type seenRequest struct {
	method, path, query    string
	contentType, accept    string
	authorization          string
	hasAuthorizationHeader bool
	body                   string
}

// newRecordingServer answers every request with status, a header and body,
// and records what it saw.
func newRecordingServer(t *testing.T, status int, body string) (*httptest.Server, func() []seenRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_, hasAuth := r.Header["Authorization"]
		mu.Lock()
		seen = append(seen, seenRequest{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			contentType: r.Header.Get("Content-Type"), accept: r.Header.Get("Accept"),
			authorization: r.Header.Get("Authorization"), hasAuthorizationHeader: hasAuth,
			body: string(raw),
		})
		mu.Unlock()
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenRequest(nil), seen...)
	}
}

func TestDoJSON_SendsAuthorizedJSONRoundTrip(t *testing.T) {
	ctx := context.Background()
	httpc := netguard.NewTestClientAllowLoopback()

	t.Run("payload and bearer", func(t *testing.T) {
		srv, seen := newRecordingServer(t, http.StatusTeapot, `{"ok":true}`)
		status, header, body, err := google.DoJSON(ctx, httpc, 5*time.Second, http.MethodPost, srv.URL+"/v1/items:run?x=1", []byte(`{"a":1}`), "tok-123")
		if err != nil {
			t.Fatalf("DoJSON err = %v", err)
		}
		if status != http.StatusTeapot || header.Get("X-Upstream") != "yes" || string(body) != `{"ok":true}` {
			t.Fatalf("DoJSON = %d %v %q", status, header, body)
		}
		got := seen()
		want := seenRequest{
			method: http.MethodPost, path: "/v1/items:run", query: "x=1",
			contentType: "application/json", accept: "application/json",
			authorization: "Bearer tok-123", hasAuthorizationHeader: true, body: `{"a":1}`,
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("request = %+v, want %+v", got, want)
		}
	})

	t.Run("nil payload sends no body and no content type", func(t *testing.T) {
		srv, seen := newRecordingServer(t, http.StatusOK, `{}`)
		if _, _, _, err := google.DoJSON(ctx, httpc, 5*time.Second, http.MethodGet, srv.URL+"/v1/list", nil, "tok-123"); err != nil {
			t.Fatalf("DoJSON err = %v", err)
		}
		got := seen()
		if len(got) != 1 || got[0].method != http.MethodGet || got[0].contentType != "" || got[0].body != "" || got[0].authorization != "Bearer tok-123" {
			t.Fatalf("request = %+v", got)
		}
	})

	t.Run("empty bearer sends no authorization header", func(t *testing.T) {
		srv, seen := newRecordingServer(t, http.StatusOK, `{}`)
		if _, _, _, err := google.DoJSON(ctx, httpc, 5*time.Second, http.MethodGet, srv.URL+"/v1/list", nil, ""); err != nil {
			t.Fatalf("DoJSON err = %v", err)
		}
		if got := seen(); len(got) != 1 || got[0].hasAuthorizationHeader {
			t.Fatalf("request = %+v, want no Authorization header", got)
		}
	})
}

func TestDoJSON_FailuresReturnNoStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("timeout is a classified transient timeout without the url", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })
		status, header, body, err := google.DoJSON(ctx, netguard.NewTestClientAllowLoopback(), 50*time.Millisecond, http.MethodGet, srv.URL+"/v1/slow?access_token=secret", nil, "tok-123")
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || !errors.Is(err, domain.ErrTransientUpstream) || !apiErr.Timeout {
			t.Fatalf("err = %#v, want a transient timeout *APIError", err)
		}
		if status != 0 || header != nil || body != nil {
			t.Fatalf("DoJSON = %d %v %q, want zero values", status, header, body)
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "tok-123") || strings.Contains(err.Error(), srv.URL) {
			t.Fatalf("error leaks request details: %q", err.Error())
		}
	})

	t.Run("nil client", func(t *testing.T) {
		status, _, _, err := google.DoJSON(ctx, nil, time.Second, http.MethodGet, "http://127.0.0.1:9/x", nil, "")
		if err == nil || status != 0 {
			t.Fatalf("DoJSON(nil client) = %d %v, want an error", status, err)
		}
	})

	t.Run("invalid endpoint", func(t *testing.T) {
		status, _, _, err := google.DoJSON(ctx, netguard.NewTestClientAllowLoopback(), time.Second, http.MethodGet, "http://[::1", nil, "tok-123")
		if err == nil || status != 0 || strings.Contains(err.Error(), "tok-123") {
			t.Fatalf("DoJSON(invalid url) = %d %v, want an error without the bearer", status, err)
		}
	})
}

func TestWithAPIName_FillsOnlyAnEmptyName(t *testing.T) {
	if google.WithAPIName(nil, "Search Console API") != nil {
		t.Fatal("WithAPIName(nil) != nil")
	}
	plain := domain.ErrNotConnected
	if got := google.WithAPIName(plain, "Search Console API"); got != plain { // identity, not errors.Is
		t.Fatalf("non-APIError = %v, want it unchanged", got)
	}
	named := &google.APIError{Sentinel: domain.ErrTransientUpstream, API: "Google Analytics Data API"}
	if got := google.WithAPIName(named, "Search Console API"); got != error(named) {
		t.Fatalf("named APIError = %#v, want it unchanged", got)
	}

	unnamed := &google.APIError{Sentinel: domain.ErrTransientUpstream, Timeout: true, Message: "Google request timed out"}
	got := google.WithAPIName(unnamed, "Google Analytics Admin API")
	var apiErr *google.APIError
	if !errors.As(got, &apiErr) || apiErr == unnamed {
		t.Fatalf("WithAPIName = %#v, want a copy", got)
	}
	if apiErr.API != "Google Analytics Admin API" || !apiErr.Timeout || apiErr.Message != unnamed.Message || !errors.Is(got, domain.ErrTransientUpstream) {
		t.Fatalf("copy = %#v", apiErr)
	}
	if unnamed.API != "" {
		t.Fatalf("original mutated: API = %q", unnamed.API)
	}
}

func TestMalformedResponse_NamesTheResourceAPI(t *testing.T) {
	cases := map[google.Resource]string{
		google.ResourceGSCSite:     "Search Console API",
		google.ResourceGA4Property: "Google Analytics Admin API",
		google.ResourceGA4Data:     "Google Analytics Data API",
	}
	for res, api := range cases {
		err := google.MalformedResponse(res, http.StatusOK, "body is not valid JSON")
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || !errors.Is(err, domain.ErrMalformedResponse) {
			t.Fatalf("MalformedResponse(%v) = %#v", res, err)
		}
		want := google.APIError{Sentinel: domain.ErrMalformedResponse, API: api, HTTPStatus: http.StatusOK, Message: "body is not valid JSON"}
		if *apiErr != want {
			t.Fatalf("MalformedResponse(%v) = %#v, want %#v", res, *apiErr, want)
		}
	}
}

// fakeRecorder is a google.OutcomeRecorder that records calls and returns err.
type fakeRecorder struct {
	err   error
	calls []error
	pid   uuid.UUID
	prov  string
}

func (f *fakeRecorder) RecordAPIOutcome(_ context.Context, provider string, projectID uuid.UUID, outcome error) error {
	f.calls = append(f.calls, outcome)
	f.prov, f.pid = provider, projectID
	return f.err
}

func TestRecordOutcomeBestEffort_LogsAndSwallowsFailures(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	outcome := &google.APIError{Sentinel: domain.ErrAPIDisabled, Reason: google.ReasonServiceDisabled}

	ok := &fakeRecorder{}
	var buf bytes.Buffer
	google.RecordOutcomeBestEffort(ctx, ok, slog.New(slog.NewTextHandler(&buf, nil)), google.ProviderGA4, pid, outcome)
	if len(ok.calls) != 1 || ok.calls[0] != error(outcome) || ok.prov != google.ProviderGA4 || ok.pid != pid {
		t.Fatalf("recorder calls = %+v (%s %s)", ok.calls, ok.prov, ok.pid)
	}
	if buf.Len() != 0 {
		t.Fatalf("logged on success: %q", buf.String())
	}

	failing := &fakeRecorder{err: errors.New("db locked")}
	buf.Reset()
	google.RecordOutcomeBestEffort(ctx, failing, slog.New(slog.NewTextHandler(&buf, nil)), google.ProviderGSC, pid, nil)
	if len(failing.calls) != 1 || failing.calls[0] != nil {
		t.Fatalf("recorder calls = %+v", failing.calls)
	}
	line := buf.String()
	for _, want := range []string{"level=WARN", `msg="gsc auth status update failed"`, "project_id=" + pid.String(), `cause="db locked"`} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line %q lacks %q", line, want)
		}
	}

	// A nil logger discards.
	google.RecordOutcomeBestEffort(ctx, failing, nil, google.ProviderGA4, pid, nil)
	if len(failing.calls) != 2 {
		t.Fatalf("recorder calls = %d, want 2", len(failing.calls))
	}
}
