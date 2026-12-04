package indexnow_test

import (
	"context"
	"slices"
	"sort"
	"testing"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// goldenOutcome is the per-host result a single-engine submission must
// produce for one cassette.
type goldenOutcome struct {
	status  string
	message string
	http    int
}

// goldenWant pins every indexnow cassette to its expected outcome.
var goldenWant = map[string]goldenOutcome{
	"submit-200": {status: "submitted", http: 200, message: "Submitted 1 URL(s)."},
	"submit-202": {status: "submitted", http: 202, message: "Submitted 1 URL(s). Search engines will verify the key file on https://www.example.com first."},
	"submit-403": {status: "failed", http: 403, message: "The key was not accepted. Check that the key file on https://www.example.com contains only the key."},
	"submit-429": {status: "failed", http: 429, message: "Search engines are refusing submissions right now. Try again later, and only submit pages that changed."},
	"submit-503": {status: "failed", http: 503, message: "IndexNow returned HTTP 503."},
}

func TestIndexNowGolden_EveryCassettePinned(t *testing.T) {
	names := dummyvendor.Names(t, goldenVendor)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
		if _, ok := goldenWant[name]; !ok {
			t.Errorf("cassette %s/%s has no expected outcome in goldenWant", goldenVendor, name)
		}
	}
	var missing []string
	for name := range goldenWant {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		t.Errorf("goldenWant row %q has no cassette %s/%s.json", name, goldenVendor, name)
	}

	for _, name := range names {
		want, ok := goldenWant[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := dummyvendor.Load(t, goldenVendor, name)
			if c.Provenance != "IndexNow protocol submission reference; synthetic" {
				t.Fatalf("provenance = %q", c.Provenance)
			}
			if !slices.Equal(c.Request.JSONFields, []string{"host", "key", "urlList"}) || c.Request.Method != "POST" || c.Request.Path != "/indexnow" ||
				c.Request.Headers["User-Agent"] != indexnow.UserAgent {
				t.Fatalf("request contract = %+v", c.Request)
			}

			env := newSubmitEnv(t, "example.com", nil, func(o *indexnow.ServiceOptions) {
				o.Engines = o.Engines[:1] // a single engine, so the cassette alone decides the outcome
			})
			env.engines.bing.Enqueue(c)

			res, err := env.svc.Submit(context.Background(), uuid.New(), []string{"https://www.example.com/updated-page#section"})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if len(res.Hosts) != 1 {
				t.Fatalf("hosts = %+v", res.Hosts)
			}
			h := res.Hosts[0]
			if h.Status != want.status || h.Message != want.message || intPtrVal(h.HTTPStatus) != want.http || strPtrVal(h.Engine) != "bing" {
				t.Fatalf("host = %+v (http %d), want %+v", h, intPtrVal(h.HTTPStatus), want)
			}

			calls := env.engines.bing.Calls()
			if len(calls) != 1 || calls[0].Served != name {
				t.Fatalf("calls = %+v, want exactly one serving %s", calls, name)
			}
			ps := payloads(t, env.engines.bing)
			if ps[0].Host != "www.example.com" || ps[0].Key != genKey || !slices.Equal(ps[0].URLList, []string{"https://www.example.com/updated-page"}) {
				t.Fatalf("payload = %+v", ps[0])
			}
		})
	}
}

func TestDefaultEngines_SpecCascadeOrder(t *testing.T) {
	got := indexnow.DefaultEngines()
	want := []indexnow.Engine{
		{Name: "bing", Endpoint: "https://www.bing.com/indexnow"},
		{Name: "yandex", Endpoint: "https://yandex.com/indexnow"},
		{Name: "yep", Endpoint: "https://indexnow.yep.com/indexnow"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("DefaultEngines() = %+v, want %+v", got, want)
	}
	got[0].Name = "mutated"
	if indexnow.DefaultEngines()[0].Name != "bing" {
		t.Fatal("DefaultEngines must return a fresh slice")
	}
}

func TestIndexNowConstants(t *testing.T) {
	if indexnow.KeyFileMaxBytes != 2<<20 || indexnow.MaxSubmitURLs != 10000 || indexnow.MaxURLLength != 2048 || indexnow.BatchSize != 10000 {
		t.Fatal("limit constants drifted from Spec 6")
	}
	if indexnow.VerifyTimeout.Seconds() != 10 || indexnow.EngineTimeout.Seconds() != 10 || indexnow.SubmitTimeout.Seconds() != 90 || indexnow.SubmitHostConcurrency != 4 {
		t.Fatal("timing constants drifted from Spec 6")
	}
	if indexnow.UserAgent != "Quasarank-IndexNow/1.0" {
		t.Fatalf("UserAgent = %q", indexnow.UserAgent)
	}
}
