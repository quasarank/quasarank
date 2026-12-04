package dummyvendor_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

// recordingTB captures Errorf calls so tests can assert on the server's
// failure reports without failing the enclosing test.
type recordingTB struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func newRecordingTB(t *testing.T) *recordingTB { return &recordingTB{TB: t} }

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recordingTB) Errors() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.errors...)
}

const validBody = `{"items":[{"url":"https://example.com/"}]}`

type request struct {
	method  string
	target  string // path plus optional query, appended to srv.URL()
	headers map[string]string
	body    string
}

func validRequest() request {
	return request{
		method:  http.MethodPost,
		target:  "/v1/echo?key=k1",
		headers: map[string]string{"Authorization": "Bearer t0k", "X-Request-ID": "req-1"},
		body:    validBody,
	}
}

func newClient() *http.Client {
	return netguard.NewTestClientAllowLoopback().HTTPClient()
}

func send(ctx context.Context, t *testing.T, srv *dummyvendor.Server, rq request) (int, string, error) {
	t.Helper()
	var body io.Reader
	if rq.body != "" {
		body = strings.NewReader(rq.body)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, srv.URL()+rq.target, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for k, v := range rq.headers {
		req.Header.Set(k, v)
	}
	resp, err := newClient().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp.StatusCode, string(data), nil
}

func mustSend(t *testing.T, srv *dummyvendor.Server, rq request) (int, string) {
	t.Helper()
	status, body, err := send(context.Background(), t, srv, rq)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	return status, body
}

func mustParse(t *testing.T, raw string) dummyvendor.Cassette {
	t.Helper()
	c, err := dummyvendor.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return c
}

func TestServer_ServesCassetteRecordsCallAndChecksBudget(t *testing.T) {
	rec := newRecordingTB(t)
	srv := dummyvendor.New(rec)
	srv.Enqueue(dummyvendor.Load(t, "selftest", "ok-200"))

	status, body := mustSend(t, srv, validRequest())
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if body != `{"ok": true}` {
		t.Fatalf("body = %q, want the cassette body verbatim", body)
	}

	calls := srv.Calls()
	if len(calls) != 1 {
		t.Fatalf("len(Calls()) = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.Served != "ok-200" || c.Status != http.StatusOK {
		t.Fatalf("call Served=%q Status=%d, want ok-200/200", c.Served, c.Status)
	}
	if c.Method != http.MethodPost || c.Path != "/v1/echo" || c.RawQuery != "key=k1" {
		t.Fatalf("call = %s %s?%s, want POST /v1/echo?key=k1", c.Method, c.Path, c.RawQuery)
	}
	if got := c.Header.Get("X-Request-ID"); got != "req-1" {
		t.Fatalf("recorded X-Request-ID = %q, want req-1", got)
	}
	if string(c.Body) != validBody {
		t.Fatalf("recorded body = %q, want %q", c.Body, validBody)
	}

	srv.AssertPositiveCallBudget(rec, 1)
	if errs := rec.Errors(); len(errs) != 0 {
		t.Fatalf("unexpected errors: %q", errs)
	}
}

func TestServer_WritesResponseHeadersAndBodyTextVerbatim(t *testing.T) {
	rec := newRecordingTB(t)
	srv := dummyvendor.New(rec)
	srv.Enqueue(mustParse(t, `{
		"vendor": "selftest", "name": "truncated", "provenance": "inline test fixture",
		"request": {"method": "GET", "path": "/v1/raw"},
		"response": {"status": 502, "headers": {"Content-Type": "application/json"}, "body_text": "{\"tasks\": ["}
	}`))

	status, body := mustSend(t, srv, request{method: http.MethodGet, target: "/v1/raw"})
	if status != http.StatusBadGateway || body != `{"tasks": [` {
		t.Fatalf("got %d %q, want 502 %q", status, body, `{"tasks": [`)
	}
	if errs := rec.Errors(); len(errs) != 0 {
		t.Fatalf("unexpected errors: %q", errs)
	}
}

func TestServer_ReportsEachRequestContractViolation(t *testing.T) {
	topLevelArray := `{
		"vendor": "selftest", "name": "array-body", "provenance": "inline test fixture",
		"request": {"method": "POST", "path": "/v1/tasks", "json_fields": ["0.url"]},
		"response": {"status": 200, "body": {"ok": true}}
	}`
	cases := []struct {
		name     string
		cassette string // empty selects the selftest ok-200 cassette
		mutate   func(*request)
		wantErr  string
	}{
		{
			name:    "missing query key",
			mutate:  func(r *request) { r.target = "/v1/echo" },
			wantErr: `dummyvendor: selftest/ok-200 request contract: missing query parameter "key"`,
		},
		{
			name:    "empty query key",
			mutate:  func(r *request) { r.target = "/v1/echo?key=" },
			wantErr: `dummyvendor: selftest/ok-200 request contract: missing query parameter "key"`,
		},
		{
			name:    "missing X-Request-ID",
			mutate:  func(r *request) { delete(r.headers, "X-Request-ID") },
			wantErr: `dummyvendor: selftest/ok-200 request contract: missing header "X-Request-ID"`,
		},
		{
			name:    "wrong Authorization scheme",
			mutate:  func(r *request) { r.headers["Authorization"] = "Token x" },
			wantErr: `dummyvendor: selftest/ok-200 request contract: header "Authorization" = "Token x", want prefix "Bearer "`,
		},
		{
			name:    "body without items.0.url",
			mutate:  func(r *request) { r.body = `{"items":[]}` },
			wantErr: `dummyvendor: selftest/ok-200 request contract: json field "items.0.url" missing`,
		},
		{
			name:     "top-level array without 0.url",
			cassette: topLevelArray,
			mutate: func(r *request) {
				r.target = "/v1/tasks"
				r.body = `[{"target":"example.com"}]`
			},
			wantErr: `dummyvendor: selftest/array-body request contract: json field "0.url" missing`,
		},
		{
			name:    "non-JSON body",
			mutate:  func(r *request) { r.body = "url=https://example.com/" },
			wantErr: `dummyvendor: selftest/ok-200 request contract: body is not JSON`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecordingTB(t)
			srv := dummyvendor.New(rec)
			if tc.cassette == "" {
				srv.Enqueue(dummyvendor.Load(t, "selftest", "ok-200"))
			} else {
				srv.Enqueue(mustParse(t, tc.cassette))
			}
			rq := validRequest()
			tc.mutate(&rq)

			status, body := mustSend(t, srv, rq)
			if status != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", status)
			}
			if body != "dummyvendor: request contract violation" {
				t.Fatalf("body = %q", body)
			}
			errs := rec.Errors()
			if len(errs) != 1 || !strings.Contains(errs[0], tc.wantErr) {
				t.Fatalf("errors = %q, want one containing %q", errs, tc.wantErr)
			}
			if calls := srv.Calls(); len(calls) != 1 || calls[0].Status != http.StatusInternalServerError {
				t.Fatalf("calls = %+v, want one 500 call", calls)
			}
		})
	}
}

func TestServer_UnexpectedCallFailsWith501(t *testing.T) {
	rec := newRecordingTB(t)
	srv := dummyvendor.New(rec)

	status, body := mustSend(t, srv, request{method: http.MethodGet, target: "/v1/nope?x=1"})
	if status != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", status)
	}
	if body != `{"error":"dummyvendor: no scripted response"}` {
		t.Fatalf("body = %q", body)
	}
	errs := rec.Errors()
	want := "dummyvendor: unexpected GET /v1/nope (no scripted response)"
	if len(errs) != 1 || errs[0] != want {
		t.Fatalf("errors = %q, want [%q]", errs, want)
	}
	calls := srv.Calls()
	if len(calls) != 1 || calls[0].Served != "" || calls[0].Status != http.StatusNotImplemented {
		t.Fatalf("calls = %+v, want one unscripted 501 call", calls)
	}
}

func TestServer_FaultResetAndHang(t *testing.T) {
	t.Run("reset", func(t *testing.T) {
		rec := newRecordingTB(t)
		srv := dummyvendor.New(rec)
		srv.EnqueueFault(http.MethodPost, "/v1/echo", dummyvendor.FaultReset)

		if _, _, err := send(context.Background(), t, srv, validRequest()); err == nil {
			t.Fatal("Do returned nil error, want a connection error")
		}
		calls := srv.Calls()
		if len(calls) != 1 || calls[0].Served != "fault:reset" || calls[0].Status != 0 {
			t.Fatalf("calls = %+v, want one fault:reset call", calls)
		}
		if errs := rec.Errors(); len(errs) != 0 {
			t.Fatalf("unexpected errors: %q", errs)
		}
	})

	t.Run("hang until request deadline", func(t *testing.T) {
		rec := newRecordingTB(t)
		srv := dummyvendor.New(rec)
		srv.EnqueueFault(http.MethodPost, "/v1/echo", dummyvendor.FaultHang)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, _, err := send(ctx, t, srv, validRequest())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		calls := srv.Calls()
		if len(calls) != 1 || calls[0].Served != "fault:hang" || calls[0].Status != 0 {
			t.Fatalf("calls = %+v, want one fault:hang call", calls)
		}
	})

	t.Run("cleanup unblocks a hang without deadlock", func(t *testing.T) {
		done := make(chan error, 1)
		t.Run("server", func(st *testing.T) {
			srv := dummyvendor.New(newRecordingTB(st))
			srv.EnqueueFault(http.MethodPost, "/v1/echo", dummyvendor.FaultHang)
			rq := validRequest()
			req, err := http.NewRequest(rq.method, srv.URL()+rq.target, strings.NewReader(rq.body))
			if err != nil {
				st.Fatalf("NewRequest: %v", err)
			}
			for k, v := range rq.headers {
				req.Header.Set(k, v)
			}
			go func() {
				resp, err := newClient().Do(req)
				if err == nil {
					_ = resp.Body.Close()
				}
				done <- err
			}()
			deadline := time.Now().Add(5 * time.Second)
			for len(srv.Calls()) == 0 {
				if time.Now().After(deadline) {
					st.Fatal("hang request never reached the server")
				}
				time.Sleep(time.Millisecond)
			}
		})
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("hung request completed without error after server close")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hung request still blocked 5s after the server cleanup ran")
		}
	})
}

func TestServer_AssertPositiveCallBudgetCountsOnly2xxPerRoute(t *testing.T) {
	newScripted := func(t *testing.T) (*recordingTB, *dummyvendor.Server) {
		rec := newRecordingTB(t)
		srv := dummyvendor.New(rec)
		srv.Enqueue(dummyvendor.Load(t, "selftest", "ok-200"))
		srv.Enqueue(dummyvendor.Load(t, "selftest", "ok-200"))
		srv.Enqueue(dummyvendor.Load(t, "selftest", "rate-limited-429"))
		srv.Enqueue(mustParse(t, `{
			"vendor": "selftest", "name": "other-route", "provenance": "inline test fixture",
			"request": {"method": "GET", "path": "/v1/other"},
			"response": {"status": 204}
		}`))
		wantStatus := []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}
		for i, want := range wantStatus {
			if status, _ := mustSend(t, srv, validRequest()); status != want {
				t.Fatalf("request %d status = %d, want %d", i, status, want)
			}
		}
		if status, _ := mustSend(t, srv, request{method: http.MethodGet, target: "/v1/other"}); status != http.StatusNoContent {
			t.Fatalf("other route status = %d, want 204", status)
		}
		return rec, srv
	}

	t.Run("budget 1", func(t *testing.T) {
		rec, srv := newScripted(t)
		srv.AssertPositiveCallBudget(rec, 1)
		errs := rec.Errors()
		want := "dummyvendor: route POST /v1/echo made 2 positive calls, budget 1"
		if len(errs) != 1 || errs[0] != want {
			t.Fatalf("errors = %q, want [%q]", errs, want)
		}
	})

	t.Run("budget 2", func(t *testing.T) {
		rec, srv := newScripted(t)
		srv.AssertPositiveCallBudget(rec, 2)
		if errs := rec.Errors(); len(errs) != 0 {
			t.Fatalf("unexpected errors: %q", errs)
		}
	})
}

func TestParse_RejectsInvalidCassettes(t *testing.T) {
	valid := `{
		"vendor": "selftest", "name": "n", "provenance": "p",
		"request": {"method": "GET", "path": "/x"},
		"response": {"status": 200, "body": {"ok": true}}
	}`
	if _, err := dummyvendor.Parse([]byte(valid)); err != nil {
		t.Fatalf("Parse(valid) = %v, want nil", err)
	}
	cases := []struct{ name, raw, wantErr string }{
		{"unknown field", strings.Replace(valid, `"provenance": "p",`, `"provenance": "p", "recorded_at": "2026-11-26",`, 1), `unknown field "recorded_at"`},
		{"empty provenance", strings.Replace(valid, `"provenance": "p"`, `"provenance": ""`, 1), "provenance is empty"},
		{"both body and body_text", strings.Replace(valid, `"body": {"ok": true}`, `"body": {"ok": true}, "body_text": "raw"`, 1), "at most one of response.body and response.body_text"},
		{"status 0", strings.Replace(valid, `"status": 200`, `"status": 0`, 1), "response.status 0 outside 100..599"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw == valid {
				t.Fatal("test case did not mutate the valid cassette")
			}
			_, err := dummyvendor.Parse([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

var (
	secretPattern = regexp.MustCompile(`(sk-[A-Za-z0-9]{16,}|AIza[0-9A-Za-z_-]{20,}|ghp_[0-9A-Za-z]{20,}|AKIA[0-9A-Z]{16})`)
	urlHostRegexp = regexp.MustCompile(`https?://([^/"\s]+)`)
)

// isGoogleGotoWrapper reports a Google SERP /goto redirect wrapper: host www.google.com
// followed by the path "/goto" and then the URL's end or its query. DataForSEO returns it
// as an organic item's url, and the free goto_url_converter unwraps it; the wrapper is a
// SERP item shape that clients never fetch, so cassettes may carry it verbatim. after is
// the input following the host; only its path prefix is inspected, so a URL nested in the
// wrapper's query is still scanned as a separate match.
func isGoogleGotoWrapper(hostport string, after []byte) bool {
	if !strings.EqualFold(hostport, "www.google.com") || !bytes.HasPrefix(after, []byte("/goto")) {
		return false
	}
	rest := after[len("/goto"):]
	return len(rest) == 0 || bytes.IndexByte([]byte("?\" \t\n"), rest[0]) >= 0
}

// disallowedCassetteURLHosts returns the host of every URL in raw that is neither under
// example.com, example.org or example.net nor a Google /goto wrapper. The host-only regex
// never consumes a path or query, so every nested URL is scanned on its own.
func disallowedCassetteURLHosts(raw []byte) []string {
	var bad []string
	for _, m := range urlHostRegexp.FindAllSubmatchIndex(raw, -1) {
		host := string(raw[m[2]:m[3]])
		if !allowedCassetteHost(host) && !isGoogleGotoWrapper(host, raw[m[3]:]) {
			bad = append(bad, host)
		}
	}
	return bad
}

func TestDisallowedCassetteURLHosts_ScansNestedURLs(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{`"url": "https://www.google.com/goto?url=abc"`, nil},
		{`"url": "https://www.google.com/goto"`, nil},
		{`"url": "https://alpha.example.org/x?u=https://www.example.com/p"`, nil},
		{`"url": "https://alpha.example.org/x?u=https://real-customer.io/p"`, []string{"real-customer.io"}},
		{`"url": "https://www.google.com/goto?url=https://real-customer.io/p"`, []string{"real-customer.io"}},
		{`"url": "https://www.google.com/search?q=x"`, []string{"www.google.com"}},
		{`"url": "https://www.google.com/gotox"`, []string{"www.google.com"}},
		{`"url": "https://real-customer.io/goto?url=abc"`, []string{"real-customer.io"}},
	} {
		if got := disallowedCassetteURLHosts([]byte(tc.raw)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("disallowedCassetteURLHosts(%s) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func allowedCassetteHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	for _, base := range []string{"example.com", "example.org", "example.net"} {
		if host == base || strings.HasSuffix(host, "."+base) {
			return true
		}
	}
	return false
}

// TestGoldenLibrary_AllCassettesParseAndAreSanitized walks the on-disk golden
// tree (the embed source) so stray files that embed would silently skip are
// also caught, and cross-checks each cassette against the embedded library.
func TestGoldenLibrary_AllCassettesParseAndAreSanitized(t *testing.T) {
	root := os.DirFS("testdata/golden")
	seen := 0
	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.Count(p, "/") > 0 {
				t.Errorf("%s: nested directory; cassettes live at <vendor>/<name>.json", p)
			}
			return nil
		}
		vendor, file := path.Split(p)
		vendor = strings.TrimSuffix(vendor, "/")
		if vendor == "" || strings.Contains(vendor, "/") || path.Ext(file) != ".json" {
			t.Errorf("%s: unexpected file; cassettes live at <vendor>/<name>.json", p)
			return nil
		}
		name := strings.TrimSuffix(file, ".json")
		seen++

		raw, err := fs.ReadFile(root, p)
		if err != nil {
			return err
		}
		c, err := dummyvendor.Parse(raw)
		if err != nil {
			t.Errorf("%s: Parse: %v", p, err)
			return nil
		}
		if c.Vendor != vendor || c.Name != name {
			t.Errorf("%s: vendor/name = %q/%q, want %q/%q", p, c.Vendor, c.Name, vendor, name)
		}
		if m := secretPattern.Find(raw); m != nil {
			t.Errorf("%s: contains a secret-shaped token %q", p, m)
		}
		for _, host := range disallowedCassetteURLHosts(raw) {
			t.Errorf("%s: URL host %q is not under example.com, example.org or example.net", p, host)
		}
		if bytes.Contains(raw, []byte("/opt/")) {
			t.Errorf("%s: contains an internal host path (/opt/)", p)
		}
		embedded := false
		for _, n := range dummyvendor.Names(t, vendor) {
			if n == name {
				embedded = true
			}
		}
		if !embedded {
			t.Errorf("%s: not present in the embedded library", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk golden library: %v", err)
	}
	if seen == 0 {
		t.Fatal("golden library is empty")
	}
}

func TestNames_ListsSortedStems(t *testing.T) {
	got := dummyvendor.Names(t, "selftest")
	want := []string{"ok-200", "rate-limited-429"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Names(selftest) = %q, want %q", got, want)
	}
}
