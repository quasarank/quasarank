package ga4_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// Stream types as the Admin API names them.
const (
	streamWeb     = "WEB_DATA_STREAM"
	streamAndroid = "ANDROID_APP_DATA_STREAM"
)

// fakeStream is one data stream of the fake property and its enhanced
// measurement settings.
type fakeStream struct {
	name, typ, display, uri string
	streamEnabled           bool
	siteSearchEnabled       bool
}

func webStream(id int, streamEnabled, siteSearch bool) fakeStream {
	return fakeStream{
		name:    testPropertyPath + "/dataStreams/" + strconv.Itoa(id),
		typ:     streamWeb,
		display: "Web " + strconv.Itoa(id),
		uri:     "https://www" + strconv.Itoa(id) + ".example.com",

		streamEnabled:     streamEnabled,
		siteSearchEnabled: siteSearch,
	}
}

// healthFake is a loopback Admin API for one property. It counts in-flight
// requests, and with gate set it holds every enhancedMeasurementSettings call
// until gate of them are in flight, then a short grace period, so a bounded
// fetch shows a peak of exactly gate and an unbounded one exceeds it.
type healthFake struct {
	t       *testing.T
	srv     *httptest.Server
	closing chan struct{}

	mu            sync.Mutex
	streams       []fakeStream
	keyEventPages [][]string // one inner slice per nextPageToken page
	dimensions    []string
	metrics       []string
	requests      []string // "METHOD path?query"
	inFlight      int
	peak          int
	settingsHeld  int
	gate          int
	release       chan struct{}
	releaseOnce   sync.Once
}

func newHealthFake(t *testing.T) *healthFake {
	f := &healthFake{t: t, closing: make(chan struct{}), release: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		close(f.closing)
		f.srv.Close()
	})
	return f
}

func (f *healthFake) configure(fn func(f *healthFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *healthFake) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *healthFake) peakInFlight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

func (f *healthFake) write(w http.ResponseWriter, leave func(), v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		f.t.Errorf("encode: %v", err)
	}
	leave()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (f *healthFake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	f.mu.Lock()
	entry := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		entry += "?" + r.URL.RawQuery
	}
	f.requests = append(f.requests, entry)
	f.inFlight++
	f.peak = max(f.peak, f.inFlight)
	streams := slices.Clone(f.streams)
	keyEventPages := slices.Clone(f.keyEventPages)
	dims, metrics := slices.Clone(f.dimensions), slices.Clone(f.metrics)
	gate := f.gate
	f.mu.Unlock()
	// The request leaves the in-flight count before its response is written,
	// so a client that frees a slot on the response can never overlap it.
	var once sync.Once
	leave := func() {
		once.Do(func() {
			f.mu.Lock()
			f.inFlight--
			f.mu.Unlock()
		})
	}
	defer leave()

	const v1beta, v1alpha = "/v1beta/" + testPropertyPath, "/v1alpha/" + testPropertyPath
	switch {
	case r.URL.Path == v1beta+"/keyEvents":
		page := 0
		if tok := r.URL.Query().Get("pageToken"); tok != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(tok, "page-"))
		}
		var items []map[string]any
		if page < len(keyEventPages) {
			for _, e := range keyEventPages[page] {
				items = append(items, map[string]any{"name": testPropertyPath + "/keyEvents/" + e, "eventName": e, "countingMethod": "ONCE_PER_EVENT"})
			}
		}
		body := map[string]any{"keyEvents": items}
		if page+1 < len(keyEventPages) {
			body["nextPageToken"] = fmt.Sprintf("page-%d", page+1)
		}
		f.write(w, leave, body)
	case r.URL.Path == v1beta+"/customDimensions":
		var items []map[string]any
		for _, d := range dims {
			items = append(items, map[string]any{"name": testPropertyPath + "/customDimensions/" + d, "parameterName": d, "displayName": "Dim " + d, "scope": "EVENT"})
		}
		f.write(w, leave, map[string]any{"customDimensions": items})
	case r.URL.Path == v1beta+"/customMetrics":
		var items []map[string]any
		for _, m := range metrics {
			items = append(items, map[string]any{"name": testPropertyPath + "/customMetrics/" + m, "parameterName": m, "displayName": "Metric " + m, "scope": "EVENT", "measurementUnit": "STANDARD"})
		}
		f.write(w, leave, map[string]any{"customMetrics": items})
	case r.URL.Path == v1alpha+"/dataStreams":
		var items []map[string]any
		for _, s := range streams {
			item := map[string]any{"name": s.name, "type": s.typ, "displayName": s.display}
			if s.typ == streamWeb {
				item["webStreamData"] = map[string]any{"measurementId": "G-TEST", "defaultUri": s.uri}
			} else {
				item["androidAppStreamData"] = map[string]any{"packageName": "com.example.app"}
			}
			items = append(items, item)
		}
		f.write(w, leave, map[string]any{"dataStreams": items})
	case strings.HasPrefix(r.URL.Path, v1alpha+"/dataStreams/") && strings.HasSuffix(r.URL.Path, "/enhancedMeasurementSettings"):
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1alpha/"), "/enhancedMeasurementSettings")
		i := slices.IndexFunc(streams, func(s fakeStream) bool { return s.name == name })
		if i < 0 {
			f.t.Errorf("settings for unknown stream %s", name)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if gate > 0 {
			f.mu.Lock()
			f.settingsHeld++
			if f.settingsHeld == gate {
				time.AfterFunc(150*time.Millisecond, func() { f.releaseOnce.Do(func() { close(f.release) }) })
			}
			f.mu.Unlock()
			select {
			case <-f.release:
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
				return
			case <-f.closing:
				return
			}
		}
		f.write(w, leave, map[string]any{
			"name":              name + "/enhancedMeasurementSettings",
			"streamEnabled":     streams[i].streamEnabled,
			"siteSearchEnabled": streams[i].siteSearchEnabled,
			"scrollsEnabled":    true,
		})
	default:
		f.t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func newHealthHarness(t *testing.T) (*svcHarness, *healthFake) {
	t.Helper()
	h := newSvcHarness(t, testPropertyPath)
	f := newHealthFake(t)
	h.svc = ga4.NewService(ga4.ServiceOptions{
		Repo:            h.repo,
		Google:          h.access,
		Projects:        h.projects,
		HTTP:            netguard.NewTestClientAllowLoopback(),
		Cache:           h.cache,
		Endpoints:       ga4.Endpoints{AdminV1Beta: f.srv.URL + "/v1beta", AdminV1Alpha: f.srv.URL + "/v1alpha", Data: f.srv.URL + "/v1beta"},
		Now:             h.clk.Now,
		UpstreamTimeout: 10 * time.Second,
	})
	return h, f
}

func (h *svcHarness) health(t *testing.T, refresh bool) *ga4.HealthReport {
	t.Helper()
	res, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, Refresh: refresh})
	if err != nil {
		t.Fatalf("RunReport(measurement_health): %v", err)
	}
	if res.Health == nil || res.Tabular != nil || res.Overview != nil {
		t.Fatalf("RunReport(measurement_health) = %+v, want a health report only", res)
	}
	return res.Health
}

func TestMeasurementHealth_IssuesAndBoundedConcurrency(t *testing.T) {
	t.Run("7 web streams fetch settings at most 5 at a time", func(t *testing.T) {
		h, f := newHealthHarness(t)
		f.configure(func(f *healthFake) {
			for id := 1; id <= 7; id++ {
				f.streams = append(f.streams, webStream(id, true, true))
			}
			f.streams = append(f.streams, fakeStream{name: testPropertyPath + "/dataStreams/8", typ: streamAndroid, display: "Android app"})
			f.keyEventPages = [][]string{{"generate_lead"}}
			f.dimensions = []string{"plan_tier"}
			f.metrics = []string{"seats"}
			f.gate = ga4.HealthConcurrency
		})
		rep := h.health(t, false)

		if peak := f.peakInFlight(); peak != ga4.HealthConcurrency || ga4.HealthConcurrency != 5 {
			t.Fatalf("peak in-flight = %d, want %d (HealthConcurrency %d)", peak, 5, ga4.HealthConcurrency)
		}
		seen := f.seen()
		var lists, settings []string
		for _, s := range seen {
			if strings.HasSuffix(s, "/enhancedMeasurementSettings") {
				settings = append(settings, s)
			} else {
				lists = append(lists, s)
			}
		}
		slices.Sort(lists)
		wantLists := []string{
			"GET /v1alpha/properties/123456/dataStreams?pageSize=200",
			"GET /v1beta/properties/123456/customDimensions?pageSize=200",
			"GET /v1beta/properties/123456/customMetrics?pageSize=200",
			"GET /v1beta/properties/123456/keyEvents?pageSize=200",
		}
		if !slices.Equal(lists, wantLists) {
			t.Fatalf("list calls = %v, want %v", lists, wantLists)
		}
		slices.Sort(settings)
		var wantSettings []string
		for id := 1; id <= 7; id++ {
			wantSettings = append(wantSettings, fmt.Sprintf("GET /v1alpha/properties/123456/dataStreams/%d/enhancedMeasurementSettings", id))
		}
		if !slices.Equal(settings, wantSettings) {
			t.Fatalf("settings calls = %v, want %v", settings, wantSettings)
		}

		if rep.Source != "ga4" || rep.Kind != ga4.KindMeasurementHealth || rep.PropertyID != testPropertyPath {
			t.Fatalf("header = %s %s %s", rep.Source, rep.Kind, rep.PropertyID)
		}
		if len(rep.WebStreams) != 7 || len(rep.OtherStreams) != 1 {
			t.Fatalf("streams = %d web, %d other", len(rep.WebStreams), len(rep.OtherStreams))
		}
		for i, s := range rep.WebStreams {
			want := ga4.WebStream{
				Name: fmt.Sprintf("%s/dataStreams/%d", testPropertyPath, i+1), DisplayName: fmt.Sprintf("Web %d", i+1),
				DefaultURI:          fmt.Sprintf("https://www%d.example.com", i+1),
				EnhancedMeasurement: ga4.EnhancedMeasurement{StreamEnabled: true, SiteSearchEnabled: true},
			}
			if s != want {
				t.Fatalf("web stream %d = %+v, want %+v", i, s, want)
			}
		}
		if want := (ga4.OtherStream{Name: testPropertyPath + "/dataStreams/8", DisplayName: "Android app", Type: streamAndroid}); rep.OtherStreams[0] != want {
			t.Fatalf("other stream = %+v", rep.OtherStreams[0])
		}
		if !slices.Equal(rep.KeyEvents, []ga4.KeyEventDef{{EventName: "generate_lead"}}) {
			t.Fatalf("key events = %+v", rep.KeyEvents)
		}
		wantDims := []ga4.CustomDefinition{{ParameterName: "plan_tier", DisplayName: "Dim plan_tier", Scope: "EVENT"}}
		wantMetrics := []ga4.CustomDefinition{{ParameterName: "seats", DisplayName: "Metric seats", Scope: "EVENT"}}
		if !slices.Equal(rep.CustomDefinitions.Dimensions, wantDims) || !slices.Equal(rep.CustomDefinitions.Metrics, wantMetrics) {
			t.Fatalf("custom definitions = %+v", rep.CustomDefinitions)
		}
		wantSummary := ga4.HealthSummary{WebStreamCount: 7, OtherStreamCount: 1, KeyEventCount: 1, CustomDimensionCount: 1, CustomMetricCount: 1}
		if rep.Summary != wantSummary || len(rep.Issues) != 0 || rep.Issues == nil || rep.Warnings == nil {
			t.Fatalf("summary %+v issues %#v warnings %#v", rep.Summary, rep.Issues, rep.Warnings)
		}

		raw, err := json.Marshal(ga4.ReportResult{Health: rep})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if got, want := jsonKeys(t, raw), sorted("source", "kind", "property_id", "summary", "issues", "web_streams",
			"other_streams", "key_events", "custom_definitions", "warnings"); !slices.Equal(got, want) {
			t.Fatalf("keys = %v, want %v", got, want)
		}

		// A repeat call is served from ga4_health; refresh refetches.
		key := google.GA4HealthCacheKey(h.projectID, testPropertyPath)
		if hit := h.cachedKeys(t, map[string]string{key: google.GA4HealthCacheNamespace}); !hit[key] {
			t.Fatalf("no ga4_health entry at %s", key)
		}
		cached := h.health(t, false)
		if n := len(f.seen()); n != 11 {
			t.Fatalf("calls after a cached read = %d, want 11", n)
		}
		a, _ := json.Marshal(rep)
		b, _ := json.Marshal(cached)
		if string(a) != string(b) {
			t.Fatalf("cached report differs:\n%s\n%s", a, b)
		}
		h.health(t, true)
		if n := len(f.seen()); n != 22 {
			t.Fatalf("calls after refresh = %d, want 22", n)
		}
		h.clk.Advance(ga4.HealthTTL + time.Minute)
		h.health(t, false)
		if n := len(f.seen()); n != 33 {
			t.Fatalf("calls after the TTL = %d, want 33", n)
		}
	})

	issueCases := []struct {
		name      string
		streams   []fakeStream
		keyEvents []string
		want      []string
	}{
		{"no streams and no key events", nil, nil, []string{codeNoWebStream, codeNoKeyEvents}},
		{"only an app stream", []fakeStream{{name: testPropertyPath + "/dataStreams/9", typ: streamAndroid}}, []string{"generate_lead"},
			[]string{codeNoWebStream}},
		{"every stream disabled", []fakeStream{webStream(1, false, true), webStream(2, false, false)}, []string{"generate_lead"},
			[]string{codeEnhancedDisabled, codeSiteSearchMeasure}},
		{"enabled without site search plus a disabled stream", []fakeStream{webStream(1, true, false), webStream(2, false, true)}, []string{"generate_lead"},
			[]string{codeSiteSearchMeasure}},
		{"one fully enabled stream", []fakeStream{webStream(1, true, true), webStream(2, false, false)}, []string{"generate_lead"},
			[]string{}},
		{"fully enabled but no key events", []fakeStream{webStream(1, true, true)}, nil, []string{codeNoKeyEvents}},
	}
	for _, c := range issueCases {
		t.Run(c.name, func(t *testing.T) {
			h, f := newHealthHarness(t)
			f.configure(func(f *healthFake) {
				f.streams = c.streams
				if c.keyEvents != nil {
					f.keyEventPages = [][]string{c.keyEvents}
				}
			})
			rep := h.health(t, false)
			if got := diagnosticCodes(rep.Issues); !slices.Equal(got, c.want) {
				t.Fatalf("issues = %v, want %v", got, c.want)
			}
			for _, d := range rep.Issues {
				if d.Severity != "warning" || d.Message == "" {
					t.Fatalf("issue %+v: want severity warning and a message", d)
				}
			}
			if rep.Summary.IssueCount != len(c.want) {
				t.Fatalf("summary issue count = %d, want %d", rep.Summary.IssueCount, len(c.want))
			}
			raw, _ := json.Marshal(rep)
			for _, frag := range []string{`"web_streams":[`, `"other_streams":[`, `"key_events":[`, `"issues":[`, `"dimensions":[`, `"metrics":[`} {
				if !strings.Contains(string(raw), frag) {
					t.Fatalf("JSON lacks %s (nil slice?):\n%s", frag, raw)
				}
			}
		})
	}

	t.Run("HealthIssues", func(t *testing.T) {
		on := ga4.WebStream{EnhancedMeasurement: ga4.EnhancedMeasurement{StreamEnabled: true, SiteSearchEnabled: true}}
		off := ga4.WebStream{}
		noSearch := ga4.WebStream{EnhancedMeasurement: ga4.EnhancedMeasurement{StreamEnabled: true}}
		searchOnly := ga4.WebStream{EnhancedMeasurement: ga4.EnhancedMeasurement{SiteSearchEnabled: true}}
		ke := []ga4.KeyEventDef{{EventName: "generate_lead"}}
		for _, c := range []struct {
			web  []ga4.WebStream
			ke   []ga4.KeyEventDef
			want []string
		}{
			{nil, nil, []string{codeNoWebStream, codeNoKeyEvents}},
			{[]ga4.WebStream{off}, ke, []string{codeEnhancedDisabled, codeSiteSearchMeasure}},
			{[]ga4.WebStream{searchOnly}, ke, []string{codeEnhancedDisabled, codeSiteSearchMeasure}},
			{[]ga4.WebStream{noSearch, off}, ke, []string{codeSiteSearchMeasure}},
			{[]ga4.WebStream{noSearch, searchOnly}, ke, []string{codeSiteSearchMeasure}},
			{[]ga4.WebStream{on, off}, ke, []string{}},
			{[]ga4.WebStream{on}, nil, []string{codeNoKeyEvents}},
		} {
			got := ga4.HealthIssues(c.web, c.ke)
			if got == nil || !slices.Equal(diagnosticCodes(got), c.want) {
				t.Errorf("HealthIssues(%+v, %d key events) = %#v, want %v", c.web, len(c.ke), got, c.want)
			}
		}
	})

	t.Run("admin lists follow nextPageToken", func(t *testing.T) {
		h, f := newHealthHarness(t)
		f.configure(func(f *healthFake) {
			f.streams = []fakeStream{webStream(1, true, true)}
			f.keyEventPages = [][]string{{"generate_lead", "demo_request"}, {"trial_start"}, {"signup"}}
		})
		rep := h.health(t, false)
		want := []ga4.KeyEventDef{{EventName: "generate_lead"}, {EventName: "demo_request"}, {EventName: "trial_start"}, {EventName: "signup"}}
		if !slices.Equal(rep.KeyEvents, want) {
			t.Fatalf("key events = %+v", rep.KeyEvents)
		}
		var pages []string
		for _, s := range f.seen() {
			if strings.Contains(s, "/keyEvents") {
				pages = append(pages, s)
			}
		}
		slices.Sort(pages)
		wantPages := []string{
			"GET /v1beta/properties/123456/keyEvents?pageSize=200",
			"GET /v1beta/properties/123456/keyEvents?pageSize=200&pageToken=page-1",
			"GET /v1beta/properties/123456/keyEvents?pageSize=200&pageToken=page-2",
		}
		if !slices.Equal(pages, wantPages) {
			t.Fatalf("key event pages = %v, want %v", pages, wantPages)
		}
	})

	for _, bad := range []string{
		"properties/999/dataStreams/1",
		testPropertyPath + "/dataStreams/1/../../../accountSummaries",
		testPropertyPath + "/dataStreams/abc",
		testPropertyPath + "/dataStreams/1?x=1",
	} {
		t.Run("an invalid stream name "+bad+" is malformed before any settings call", func(t *testing.T) {
			h, f := newHealthHarness(t)
			f.configure(func(f *healthFake) {
				f.streams = []fakeStream{webStream(1, true, true), {name: bad, typ: streamWeb, display: "Bad"}}
				f.keyEventPages = [][]string{{"generate_lead"}}
			})
			_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindMeasurementHealth})
			requireErrIs(t, err, domain.ErrMalformedResponse)
			for _, s := range f.seen() {
				if strings.Contains(s, "enhancedMeasurementSettings") {
					t.Fatalf("settings fetched despite an invalid stream name: %s", s)
				}
			}
		})
	}
}
