package indexnow_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const goldenVendor = "indexnow"

// engineFakes holds one dummyvendor server per default engine name.
type engineFakes struct {
	bing, yandex, yep *dummyvendor.Server
	engines           []indexnow.Engine
}

func newEngineFakes(t *testing.T) engineFakes {
	t.Helper()
	f := engineFakes{bing: dummyvendor.New(t), yandex: dummyvendor.New(t), yep: dummyvendor.New(t)}
	f.engines = []indexnow.Engine{
		{Name: "bing", Endpoint: f.bing.URL() + "/indexnow"},
		{Name: "yandex", Endpoint: f.yandex.URL() + "/indexnow"},
		{Name: "yep", Endpoint: f.yep.URL() + "/indexnow"},
	}
	return f
}

func (f engineFakes) callCounts() [3]int {
	return [3]int{len(f.bing.Calls()), len(f.yandex.Calls()), len(f.yep.Calls())}
}

func cassette(t *testing.T, name string) dummyvendor.Cassette {
	t.Helper()
	return dummyvendor.Load(t, goldenVendor, name)
}

// statusCassette is the submit-403 contract replaying an arbitrary status.
func statusCassette(t *testing.T, status int) dummyvendor.Cassette {
	t.Helper()
	c := cassette(t, "submit-403")
	c.Name = fmt.Sprintf("inline-%d", status)
	c.Response.Status = status
	return c
}

// submitPayload is the IndexNow POST body.
type submitPayload struct {
	Host    string   `json:"host"`
	Key     string   `json:"key"`
	URLList []string `json:"urlList"`
}

func payloads(t *testing.T, srv *dummyvendor.Server) []submitPayload {
	t.Helper()
	var out []submitPayload
	for _, c := range srv.Calls() {
		var p submitPayload
		dec := json.NewDecoder(bytes.NewReader(c.Body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode payload %q: %v", c.Body, err)
		}
		if ct := c.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type = %q", ct)
		}
		out = append(out, p)
	}
	return out
}

// seededRand returns a Rand whose first key is genKey.
var keySeed = bytes.Repeat([]byte{0x5a}, 16)
var genKey = hex.EncodeToString(keySeed)

type submitEnv struct {
	svc     *indexnow.Service
	store   *fakeKeyStore
	engines engineFakes
}

// newSubmitEnv wires a Service whose key-file origins come from hostHandlers
// (default: a correctly uploaded key file) and whose engines are dummyvendor fakes.
func newSubmitEnv(t *testing.T, projectDomain string, hostHandlers map[string]http.HandlerFunc, mutate func(*indexnow.ServiceOptions)) submitEnv {
	t.Helper()
	found := newKeyFileServer(t, echoKeyHandler)
	servers := map[string]*keyFileServer{}
	for host, h := range hostHandlers {
		servers[host] = newKeyFileServer(t, h)
	}
	store := &fakeKeyStore{domain: projectDomain}
	clock := fakeclock.New(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
	eng := newEngineFakes(t)
	opts := indexnow.ServiceOptions{
		Keys:    store,
		HTTP:    loopbackTLSClient(t),
		Engines: eng.engines,
		KeyFileOrigin: func(host string) string {
			if s, ok := servers[host]; ok {
				return s.URL()
			}
			return found.URL()
		},
		Rand: bytes.NewReader(keySeed),
		Now:  clock.Now,
	}
	if mutate != nil {
		mutate(&opts)
	}
	return submitEnv{svc: indexnow.NewService(opts), store: store, engines: eng}
}

func hostByName(t *testing.T, res indexnow.SubmitResult, host string) indexnow.HostSubmission {
	t.Helper()
	for _, h := range res.Hosts {
		if h.Host == host {
			return h
		}
	}
	t.Fatalf("no host %q in %+v", host, res.Hosts)
	return indexnow.HostSubmission{}
}

func strPtrVal(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func intPtrVal(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

func TestSubmit_GatingAndCascade(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()

	t.Run("only found and unknown hosts submit; missing fails with zero engine calls", func(t *testing.T) {
		env := newSubmitEnv(t, "example.com", map[string]http.HandlerFunc{
			"www.example.com":  statusHandler(http.StatusForbidden), // WAF: unknown
			"blog.example.com": statusHandler(http.StatusNotFound),  // missing
		}, nil)
		env.engines.bing.Enqueue(cassette(t, "submit-200"))
		env.engines.bing.Enqueue(cassette(t, "submit-200"))

		res, err := env.svc.Submit(ctx, pid, []string{
			"https://example.com/a",
			"https://www.example.com/c",
			"https://blog.example.com/d",
			"https://example.com/b",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if !res.KeyCreated || res.Key != genKey || env.store.EnsureCalls() != 1 {
			t.Fatalf("Key/KeyCreated = %q/%v (ensure calls %d), want the first submit to create %q", res.Key, res.KeyCreated, env.store.EnsureCalls(), genKey)
		}
		gotHosts := []string{}
		for _, h := range res.Hosts {
			gotHosts = append(gotHosts, h.Host)
		}
		if !slices.Equal(gotHosts, []string{"example.com", "www.example.com", "blog.example.com"}) {
			t.Fatalf("hosts = %v, want first-seen order", gotHosts)
		}

		bare := hostByName(t, res, "example.com")
		if bare.Status != indexnow.SubmitStatusSubmitted || bare.KeyFileStatus != indexnow.StateFound || bare.URLCount != 2 ||
			bare.Message != "Submitted 2 URL(s)." || strPtrVal(bare.Engine) != "bing" || intPtrVal(bare.HTTPStatus) != 200 {
			t.Fatalf("example.com = %+v", bare)
		}
		www := hostByName(t, res, "www.example.com")
		if www.Status != indexnow.SubmitStatusSubmitted || www.KeyFileStatus != indexnow.StateUnknown || www.Message != "Submitted 1 URL(s)." {
			t.Fatalf("www.example.com = %+v", www)
		}
		blog := hostByName(t, res, "blog.example.com")
		if blog.Status != indexnow.SubmitStatusFailed || blog.KeyFileStatus != indexnow.StateMissing || blog.URLCount != 1 ||
			blog.Message != "No key file at the root of https://blog.example.com. Upload it there, then try again." ||
			blog.Engine != nil || blog.HTTPStatus != nil {
			t.Fatalf("blog.example.com = %+v", blog)
		}
		raw, _ := json.Marshal(blog)
		if got, want := string(raw), `{"host":"blog.example.com","url_count":1,"key_file_status":"missing","status":"failed","message":"No key file at the root of https://blog.example.com. Upload it there, then try again."}`; got != want {
			t.Fatalf("failed host JSON = %s, want %s", got, want)
		}

		if got := env.engines.callCounts(); got != [3]int{2, 0, 0} {
			t.Fatalf("engine calls = %v, want only two bing calls", got)
		}
		byHost := map[string]submitPayload{}
		for _, p := range payloads(t, env.engines.bing) {
			if p.Key != genKey {
				t.Fatalf("payload key = %q, want %q", p.Key, genKey)
			}
			byHost[p.Host] = p
		}
		if !slices.Equal(byHost["example.com"].URLList, []string{"https://example.com/a", "https://example.com/b"}) ||
			!slices.Equal(byHost["www.example.com"].URLList, []string{"https://www.example.com/c"}) || len(byHost) != 2 {
			t.Fatalf("payloads = %+v, want host to equal the group host", byHost)
		}

		// A second submit reuses the stored key.
		env.engines.bing.Enqueue(cassette(t, "submit-200"))
		res2, err := env.svc.Submit(ctx, pid, []string{"https://example.com/z"})
		if err != nil {
			t.Fatalf("second Submit: %v", err)
		}
		if res2.KeyCreated || res2.Key != genKey || env.store.EnsureCalls() != 1 {
			t.Fatalf("second submit Key/KeyCreated = %q/%v, ensure calls %d", res2.Key, res2.KeyCreated, env.store.EnsureCalls())
		}

		raw, _ = json.Marshal(res2)
		for _, k := range []string{`"key":`, `"key_created":false`, `"hosts":[`, `"skipped":[]`, `"url_count":1`, `"key_file_status":"found"`, `"engine":"bing"`, `"http_status":200`} {
			if !strings.Contains(string(raw), k) {
				t.Fatalf("SubmitResult JSON %s lacks %s", raw, k)
			}
		}
	})

	type step struct {
		name   string
		status int // 0 with fault set means a connection fault
		fault  dummyvendor.Fault
	}
	cases := []struct {
		name       string
		bing       step
		yandex     *step
		yep        *step
		wantStatus string
		wantMsg    string
		wantEngine string
		wantHTTP   int
		wantCalls  [3]int
	}{
		{
			name: "bing 200 stops", bing: step{name: "submit-200"},
			wantStatus: "submitted", wantMsg: "Submitted 2 URL(s).", wantEngine: "bing", wantHTTP: 200, wantCalls: [3]int{1, 0, 0},
		},
		{
			name: "bing 429 then yandex 200 stops at yandex", bing: step{name: "submit-429"}, yandex: &step{name: "submit-200"},
			wantStatus: "submitted", wantMsg: "Submitted 2 URL(s).", wantEngine: "yandex", wantHTTP: 200, wantCalls: [3]int{1, 1, 0},
		},
		{
			name: "bing 503, yandex hang, yep 202", bing: step{name: "submit-503"}, yandex: &step{fault: dummyvendor.FaultHang}, yep: &step{name: "submit-202"},
			wantStatus: "submitted", wantMsg: "Submitted 2 URL(s). Search engines will verify the key file on https://example.com first.",
			wantEngine: "yep", wantHTTP: 202, wantCalls: [3]int{1, 1, 1},
		},
		{
			name: "bing 403 stops", bing: step{name: "submit-403"},
			wantStatus: "failed", wantMsg: "The key was not accepted. Check that the key file on https://example.com contains only the key.",
			wantEngine: "bing", wantHTTP: 403, wantCalls: [3]int{1, 0, 0},
		},
		{
			name: "all 429", bing: step{name: "submit-429"}, yandex: &step{name: "submit-429"}, yep: &step{name: "submit-429"},
			wantStatus: "failed", wantMsg: "Search engines are refusing submissions right now. Try again later, and only submit pages that changed.",
			wantEngine: "yep", wantHTTP: 429, wantCalls: [3]int{1, 1, 1},
		},
		{
			name: "all unreachable", bing: step{fault: dummyvendor.FaultReset}, yandex: &step{fault: dummyvendor.FaultReset}, yep: &step{fault: dummyvendor.FaultReset},
			wantStatus: "failed", wantMsg: "IndexNow did not respond. Try again later.", wantEngine: "yep", wantHTTP: -1, wantCalls: [3]int{1, 1, 1},
		},
		{
			name: "418 stops", bing: step{status: 418},
			wantStatus: "failed", wantMsg: "IndexNow returned HTTP 418.", wantEngine: "bing", wantHTTP: 418, wantCalls: [3]int{1, 0, 0},
		},
		{
			// Mixed exhaustion: the last engine's result selects the row.
			name: "bing 429, yandex 503, yep 503 reports the last 503", bing: step{name: "submit-429"}, yandex: &step{name: "submit-503"}, yep: &step{name: "submit-503"},
			wantStatus: "failed", wantMsg: "IndexNow returned HTTP 503.", wantEngine: "yep", wantHTTP: 503, wantCalls: [3]int{1, 1, 1},
		},
		{
			name: "bing 503, yandex 503, yep hang reports no response", bing: step{name: "submit-503"}, yandex: &step{name: "submit-503"}, yep: &step{fault: dummyvendor.FaultHang},
			wantStatus: "failed", wantMsg: "IndexNow did not respond. Try again later.", wantEngine: "yep", wantHTTP: -1, wantCalls: [3]int{1, 1, 1},
		},
		{
			name: "bing 503, yandex 503, yep reset reports no response", bing: step{name: "submit-503"}, yandex: &step{name: "submit-503"}, yep: &step{fault: dummyvendor.FaultReset},
			wantStatus: "failed", wantMsg: "IndexNow did not respond. Try again later.", wantEngine: "yep", wantHTTP: -1, wantCalls: [3]int{1, 1, 1},
		},
		{
			name: "bing 503, yandex 503, yep 429 reports refusing", bing: step{name: "submit-503"}, yandex: &step{name: "submit-503"}, yep: &step{name: "submit-429"},
			wantStatus: "failed", wantMsg: "Search engines are refusing submissions right now. Try again later, and only submit pages that changed.",
			wantEngine: "yep", wantHTTP: 429, wantCalls: [3]int{1, 1, 1},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newSubmitEnv(t, "example.com", nil, func(o *indexnow.ServiceOptions) {
				o.EngineTimeout = 200 * time.Millisecond
			})
			queue := func(srv *dummyvendor.Server, s *step) {
				switch {
				case s == nil:
				case s.fault != 0:
					srv.EnqueueFault(http.MethodPost, "/indexnow", s.fault)
				case s.status != 0:
					srv.Enqueue(statusCassette(t, s.status))
				default:
					srv.Enqueue(cassette(t, s.name))
				}
			}
			queue(env.engines.bing, &c.bing)
			queue(env.engines.yandex, c.yandex)
			queue(env.engines.yep, c.yep)

			start := time.Now()
			res, err := env.svc.Submit(ctx, pid, []string{"https://example.com/updated-page", "https://example.com/new-page"})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("Submit took %v; the injected engine timeout must bound a hang", elapsed)
			}
			if len(res.Hosts) != 1 {
				t.Fatalf("hosts = %+v, want one", res.Hosts)
			}
			h := res.Hosts[0]
			if h.Status != c.wantStatus || h.Message != c.wantMsg || strPtrVal(h.Engine) != c.wantEngine || intPtrVal(h.HTTPStatus) != c.wantHTTP {
				t.Fatalf("host = {status %q message %q engine %q http %d}, want {%q %q %q %d}",
					h.Status, h.Message, strPtrVal(h.Engine), intPtrVal(h.HTTPStatus), c.wantStatus, c.wantMsg, c.wantEngine, c.wantHTTP)
			}
			if h.KeyFileStatus != indexnow.StateFound || h.URLCount != 2 {
				t.Fatalf("host = %+v, want found with 2 URLs", h)
			}
			if got := env.engines.callCounts(); got != c.wantCalls {
				t.Fatalf("engine calls = %v, want %v", got, c.wantCalls)
			}
			for _, srv := range []*dummyvendor.Server{env.engines.bing, env.engines.yandex, env.engines.yep} {
				for _, p := range payloads(t, srv) {
					if p.Host != "example.com" || p.Key != genKey ||
						!slices.Equal(p.URLList, []string{"https://example.com/updated-page", "https://example.com/new-page"}) {
						t.Fatalf("payload = %+v", p)
					}
				}
				for _, call := range srv.Calls() {
					if ua := call.Header.Get("User-Agent"); ua != indexnow.UserAgent {
						t.Fatalf("engine User-Agent = %q", ua)
					}
				}
			}
		})
	}
}

func TestSubmit_BoundsAndBatching(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()

	t.Run("bounds are validation errors without side effects", func(t *testing.T) {
		long := "https://example.com/" + strings.Repeat("a", indexnow.MaxURLLength-len("https://example.com/")+1)
		if len(long) != 2049 {
			t.Fatalf("fixture length = %d", len(long))
		}
		tooMany := make([]string, indexnow.MaxSubmitURLs+1)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("https://example.com/p%d", i)
		}
		for name, urls := range map[string][]string{
			"zero":       nil,
			"10001":      tooMany,
			"2049 chars": {"https://example.com/ok", long},
		} {
			t.Run(name, func(t *testing.T) {
				env := newSubmitEnv(t, "example.com", nil, nil)
				_, err := env.svc.Submit(ctx, pid, urls)
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("err = %v, want ErrValidation", err)
				}
				if env.store.EnsureCalls() != 0 || env.engines.callCounts() != [3]int{} {
					t.Fatal("a rejected request must not create a key or call engines")
				}
			})
		}
	})

	t.Run("2048 chars is accepted", func(t *testing.T) {
		env := newSubmitEnv(t, "example.com", nil, nil)
		env.engines.bing.Enqueue(cassette(t, "submit-200"))
		exact := "https://example.com/" + strings.Repeat("a", indexnow.MaxURLLength-len("https://example.com/"))
		res, err := env.svc.Submit(ctx, pid, []string{exact})
		if err != nil || len(res.Hosts) != 1 || res.Hosts[0].Status != indexnow.SubmitStatusSubmitted {
			t.Fatalf("Submit = %+v, %v", res, err)
		}
	})

	t.Run("10000 same-host URLs go in one batch", func(t *testing.T) {
		env := newSubmitEnv(t, "example.com", nil, nil)
		env.engines.bing.Enqueue(cassette(t, "submit-200"))
		urls := make([]string, indexnow.MaxSubmitURLs)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.com/page-%05d", i)
		}
		res, err := env.svc.Submit(ctx, pid, urls)
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if len(res.Hosts) != 1 || res.Hosts[0].URLCount != 10000 || res.Hosts[0].Message != "Submitted 10000 URL(s)." {
			t.Fatalf("hosts = %+v", res.Hosts)
		}
		ps := payloads(t, env.engines.bing)
		if len(ps) != 1 || len(ps[0].URLList) != 10000 || !slices.Equal(ps[0].URLList, urls) {
			t.Fatalf("got %d engine payloads; want one batch of 10000 in input order", len(ps))
		}
	})

	t.Run("fragments stripped and duplicates collapsed in input order", func(t *testing.T) {
		env := newSubmitEnv(t, "example.com", nil, nil)
		env.engines.bing.Enqueue(cassette(t, "submit-200"))
		res, err := env.svc.Submit(ctx, pid, []string{
			"  https://example.com/b#x ",
			"https://example.com/a",
			"https://example.com/b",
			"https://example.com/a#frag",
			"https://example.com/c?q=1#top",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		ps := payloads(t, env.engines.bing)
		want := []string{"https://example.com/b", "https://example.com/a", "https://example.com/c?q=1"}
		if len(ps) != 1 || !slices.Equal(ps[0].URLList, want) {
			t.Fatalf("payloads = %+v, want %v", ps, want)
		}
		if res.Hosts[0].URLCount != 3 || len(res.Skipped) != 0 {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestIndexNowSubmit_SkippedURLsNeverEchoCredentials(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	env := newSubmitEnv(t, "example.com", nil, nil)

	res, err := env.svc.Submit(ctx, pid, []string{
		"ftp://user:pass@example.com/x",
		"https://user:pass@/x",
		"https://user:pass@example.com/y",
		"https://user:pass@badexample.com/z",
		"https://user:pass@%zz/w",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	wantSkipped := []indexnow.SkippedURL{
		{URL: "ftp://user:xxxxx@example.com/x", Reason: indexnow.SkipUnsupportedScheme},
		{URL: "https://user:xxxxx@/x", Reason: indexnow.SkipInvalidURL},
		{URL: "https://user:xxxxx@example.com/y", Reason: indexnow.SkipUserinfoNotAllowed},
		{URL: "https://user:xxxxx@badexample.com/z", Reason: indexnow.SkipUserinfoNotAllowed},
		{URL: "https://xxxxx@%zz/w", Reason: indexnow.SkipInvalidURL},
	}
	if !slices.Equal(res.Skipped, wantSkipped) {
		t.Fatalf("skipped = %+v\nwant      %+v", res.Skipped, wantSkipped)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "pass") {
		t.Fatalf("SubmitResult JSON echoes a password: %s", raw)
	}
	if len(res.Hosts) != 0 || env.engines.callCounts() != [3]int{} {
		t.Fatalf("no URL is submittable; hosts = %+v", res.Hosts)
	}
}

func TestIndexNowSubmit_ScopeFilterEdgeCases(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	env := newSubmitEnv(t, "example.com", nil, nil)
	for range 3 {
		env.engines.bing.Enqueue(cassette(t, "submit-200"))
	}

	res, err := env.svc.Submit(ctx, pid, []string{
		"HTTPS://WWW.EXAMPLE.COM/a",
		"https://example.com:8443/b",
		"https://example.com./c",
		"https://badexample.com/d",
		"https://user:pass@example.com/e",
		"javascript:alert(1)",
		"ftp://example.com/f",
		"https://bücher.example.com/g",
		"https://example.com/h#x",
		"https://example.com/h#y",
		"/relative/path",
		"https://%zz/i",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	wantSkipped := []indexnow.SkippedURL{
		{URL: "https://example.com./c", Reason: indexnow.SkipOffDomain},
		{URL: "https://badexample.com/d", Reason: indexnow.SkipOffDomain},
		{URL: "https://user:xxxxx@example.com/e", Reason: indexnow.SkipUserinfoNotAllowed},
		{URL: "javascript:alert(1)", Reason: indexnow.SkipUnsupportedScheme},
		{URL: "ftp://example.com/f", Reason: indexnow.SkipUnsupportedScheme},
		{URL: "/relative/path", Reason: indexnow.SkipInvalidURL},
		{URL: "https://%zz/i", Reason: indexnow.SkipInvalidURL},
	}
	if !slices.Equal(res.Skipped, wantSkipped) {
		t.Fatalf("skipped = %+v\nwant      %+v", res.Skipped, wantSkipped)
	}
	if got := []string{indexnow.SkipInvalidURL, indexnow.SkipUnsupportedScheme, indexnow.SkipOffDomain, indexnow.SkipUserinfoNotAllowed}; !slices.Equal(got,
		[]string{"invalid_url", "unsupported_scheme", "off_domain", "userinfo_not_allowed"}) {
		t.Fatalf("skip reasons = %v", got)
	}

	gotHosts := []string{}
	for _, h := range res.Hosts {
		gotHosts = append(gotHosts, h.Host)
		if h.Status != indexnow.SubmitStatusSubmitted {
			t.Fatalf("host %+v not submitted", h)
		}
	}
	if !slices.Equal(gotHosts, []string{"www.example.com", "example.com", "xn--bcher-kva.example.com"}) {
		t.Fatalf("hosts = %v", gotHosts)
	}

	byHost := map[string][]string{}
	for _, p := range payloads(t, env.engines.bing) {
		byHost[p.Host] = p.URLList
		for _, u := range p.URLList {
			if strings.Contains(u, "user") || strings.Contains(u, "pass") || strings.Contains(u, "#") {
				t.Fatalf("payload URL %q forwards credentials or a fragment", u)
			}
		}
	}
	want := map[string][]string{
		"www.example.com":           {"https://www.example.com/a"},
		"example.com":               {"https://example.com:8443/b", "https://example.com/h"},
		"xn--bcher-kva.example.com": {"https://xn--bcher-kva.example.com/g"},
	}
	if len(byHost) != len(want) {
		t.Fatalf("payload hosts = %v, want %v", byHost, want)
	}
	for host, urls := range want {
		if !slices.Equal(byHost[host], urls) {
			t.Fatalf("payload %s = %v, want %v", host, byHost[host], urls)
		}
	}
}
