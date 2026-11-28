package audit

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

const (
	goldenPSIKey    = "golden-canary-psi-key-0000"
	goldenDFSLogin  = "golden-login@example.com"
	goldenDFSPass   = "golden-canary-dfs-pass-0000"
	goldenTregToken = "golden-canary-treg-token-0000"

	goldenTargetURL = "https://example.com/"
)

var goldenCanaries = []string{goldenPSIKey, goldenDFSLogin, goldenDFSPass, goldenTregToken}

// lighthouseGoldenWant is the expected client outcome for one cassette.
type lighthouseGoldenWant struct {
	ok          bool   // raw parses, validate()==nil, and the golden category scores match
	httpStatus  int    // >0: errors.As *lighthouseHTTPError with Status==httpStatus and Message==msg
	msg         string // httpStatus==0: strings.Contains(err.Error(), msg)
	unavailable bool   // isLighthouseBackendUnavailable(provider, err)
}

var pageSpeedGoldenWant = map[string]lighthouseGoldenWant{
	"ok-200":                 {ok: true},
	"missing-lighthouse-200": {msg: "pagespeed response missing lighthouseResult"},
	"truncated-200":          {msg: "decode pagespeed response"},
	"invalid-key-400":        {httpStatus: 400, msg: "API key not valid. Please pass a valid API key."},
	"permission-denied-403":  {httpStatus: 403, msg: "PageSpeed Insights API has not been used in project 000000000000 before or it is disabled.", unavailable: true},
	"quota-429":              {httpStatus: 429, msg: "Quota exceeded for quota metric 'Queries' and limit 'Queries per minute'.", unavailable: true},
	"lighthouse-error-500":   {httpStatus: 500, msg: "Lighthouse returned error: FAILED_DOCUMENT_REQUEST. Lighthouse was unable to reliably load the page you requested."},
}

var dataForSEOGoldenWant = map[string]lighthouseGoldenWant{
	"ok-200":              {ok: true},
	"balance-40200":       {msg: "dataforseo task status 40200: Account balance is too low"},
	"invalid-field-40501": {msg: "dataforseo task status 40501"},
	"internal-50000":      {msg: "dataforseo status 50000: Internal Server Error."},
	"missing-result-200":  {msg: "dataforseo response missing result"},
	"unauthorized-401":    {httpStatus: 401, msg: "You are not authorized to access this resource."},
}

var tregGoldenWant = map[string]lighthouseGoldenWant{
	"ok-200": {ok: true},
}

// newGoldenPhaseRun builds a phase run whose three remote backends all point at srv.
func newGoldenPhaseRun(t *testing.T, srv *dummyvendor.Server, ext config.ExternalConfig) *lighthousePhaseRun {
	t.Helper()
	runner := NewLighthouseRunner(LighthouseRunnerOptions{
		NetGuard:          netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(lighthouseMaxReportBytes)),
		PageSpeedEndpoint: srv.URL() + "/pagespeedonline/v5/runPagespeed",
		DataForSEOBaseURL: srv.URL(),
		TregBaseURL:       srv.URL() + "/call/dataforseo",
	})
	return &lighthousePhaseRun{r: runner, cfg: config.Config{External: ext}}
}

type lighthouseGoldenSuite struct {
	vendor   string
	provider string
	ext      config.ExternalConfig
	want     map[string]lighthouseGoldenWant
	call     func(t *testing.T, p *lighthousePhaseRun) ([]byte, error)
	// checkRequest pins the credential and strategy encoding of the one request.
	checkRequest func(t *testing.T, c dummyvendor.Call)
}

func runLighthouseGoldenSuite(t *testing.T, s lighthouseGoldenSuite) {
	t.Helper()

	names := dummyvendor.Names(t, s.vendor)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
		if _, ok := s.want[name]; !ok {
			t.Errorf("cassette %s/%s has no expected outcome", s.vendor, name)
		}
	}
	missing := make([]string, 0)
	for name := range s.want {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		t.Errorf("expected-outcome row %q has no cassette %s/%s.json", name, s.vendor, name)
	}

	for _, name := range names {
		want, ok := s.want[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := dummyvendor.New(t)
			srv.Enqueue(dummyvendor.Load(t, s.vendor, name))
			p := newGoldenPhaseRun(t, srv, s.ext)

			raw, err := s.call(t, p)
			if want.ok {
				if err != nil {
					t.Fatalf("call error = %v, want nil", err)
				}
				assertGoldenReport(t, raw)
			} else {
				assertGoldenError(t, s.provider, err, want)
			}

			calls := srv.Calls()
			if len(calls) != 1 {
				t.Fatalf("server received %d calls, want exactly 1 (the client never retries)", len(calls))
			}
			s.checkRequest(t, calls[0])
			srv.AssertPositiveCallBudget(t, 1)
		})
	}
}

func assertGoldenReport(t *testing.T, raw []byte) {
	t.Helper()
	rep, err := parseLighthouseReport(raw)
	if err != nil {
		t.Fatalf("parseLighthouseReport() error = %v", err)
	}
	if err := rep.validate(); err != nil {
		t.Fatalf("validate() error = %v, want nil", err)
	}
	for category, want := range map[string]int{"performance": 91, "accessibility": 88, "best-practices": 100, "seo": 92} {
		got := rep.categoryScore(category)
		if got == nil || *got != want {
			t.Errorf("categoryScore(%q) = %v, want %d", category, got, want)
		}
	}
	if got := rep.numericValue("largest-contentful-paint"); got == nil || *got != 2100.5 {
		t.Errorf("numericValue(largest-contentful-paint) = %v, want 2100.5", got)
	}
}

func assertGoldenError(t *testing.T, provider string, err error, want lighthouseGoldenWant) {
	t.Helper()
	if err == nil {
		t.Fatal("call error = nil, want an error")
	}
	if want.httpStatus > 0 {
		var httpErr *lighthouseHTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("call error = %v (%T), want *lighthouseHTTPError", err, err)
		}
		if httpErr.Status != want.httpStatus || httpErr.Message != want.msg {
			t.Errorf("lighthouseHTTPError = {%d %q}, want {%d %q}", httpErr.Status, httpErr.Message, want.httpStatus, want.msg)
		}
	} else if !strings.Contains(err.Error(), want.msg) {
		t.Errorf("call error = %q, want it to contain %q", err, want.msg)
	}
	if got := isLighthouseBackendUnavailable(provider, err); got != want.unavailable {
		t.Errorf("isLighthouseBackendUnavailable(%q, err) = %v, want %v", provider, got, want.unavailable)
	}
	for _, canary := range goldenCanaries {
		if strings.Contains(err.Error(), canary) {
			t.Errorf("call error leaks credential %q: %v", canary, err)
		}
	}
}

func TestPageSpeedGoldenParity(t *testing.T) {
	t.Parallel()
	runLighthouseGoldenSuite(t, lighthouseGoldenSuite{
		vendor:   "pagespeed",
		provider: lighthouseProviderPageSpeed,
		ext:      config.ExternalConfig{PageSpeed: config.PageSpeedConfig{APIKey: goldenPSIKey}},
		want:     pageSpeedGoldenWant,
		call: func(t *testing.T, p *lighthousePhaseRun) ([]byte, error) {
			return p.runPageSpeed(t.Context(), goldenTargetURL, "mobile")
		},
		checkRequest: func(t *testing.T, c dummyvendor.Call) {
			t.Helper()
			q, err := url.ParseQuery(c.RawQuery)
			if err != nil {
				t.Fatalf("parse query %q: %v", c.RawQuery, err)
			}
			if got := q.Get("url"); got != goldenTargetURL {
				t.Errorf("query url = %q, want %q", got, goldenTargetURL)
			}
			if got := q.Get("strategy"); got != "MOBILE" {
				t.Errorf("query strategy = %q, want MOBILE", got)
			}
			if got, want := strings.Join(q["category"], ","), "PERFORMANCE,ACCESSIBILITY,BEST_PRACTICES,SEO"; got != want {
				t.Errorf("query category = %q, want %q", got, want)
			}
			if got := q.Get("key"); got != goldenPSIKey {
				t.Errorf("query key = %q, want the configured PageSpeed key", got)
			}
		},
	})
}

func TestDataForSEOLighthouseGoldenParity(t *testing.T) {
	t.Parallel()
	runLighthouseGoldenSuite(t, lighthouseGoldenSuite{
		vendor:   "dataforseo",
		provider: lighthouseProviderDataForSEO,
		ext:      config.ExternalConfig{DataForSEO: config.DataForSEOConfig{Login: goldenDFSLogin, Password: goldenDFSPass}},
		want:     dataForSEOGoldenWant,
		call: func(t *testing.T, p *lighthousePhaseRun) ([]byte, error) {
			return p.runDataForSEO(t.Context(), goldenTargetURL, "desktop")
		},
		checkRequest: func(t *testing.T, c dummyvendor.Call) {
			t.Helper()
			wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(goldenDFSLogin+":"+goldenDFSPass))
			if got := c.Header.Get("Authorization"); got != wantAuth {
				t.Errorf("Authorization header does not carry the configured DataForSEO login and password")
			}
			if got := c.Header.Get("X-Treg-Token"); got != "" {
				t.Errorf("direct DataForSEO request carries X-Treg-Token %q, want none", got)
			}
			assertGoldenDesktopTaskBody(t, c.Body)
		},
	})
}

func TestTregLighthouseGoldenParity(t *testing.T) {
	t.Parallel()
	runLighthouseGoldenSuite(t, lighthouseGoldenSuite{
		vendor:   "treg",
		provider: lighthouseProviderDataForSEO,
		ext:      config.ExternalConfig{Treg: config.TregConfig{Token: goldenTregToken}},
		want:     tregGoldenWant,
		call: func(t *testing.T, p *lighthousePhaseRun) ([]byte, error) {
			return p.runDataForSEO(t.Context(), goldenTargetURL, "desktop")
		},
		checkRequest: func(t *testing.T, c dummyvendor.Call) {
			t.Helper()
			if got := c.Header.Get("X-Treg-Token"); got != goldenTregToken {
				t.Errorf("X-Treg-Token header does not carry the configured treg.to token")
			}
			if got := c.Header.Get("Authorization"); got != "" {
				t.Errorf("treg.to request carries an Authorization header, want none")
			}
			assertGoldenDesktopTaskBody(t, c.Body)
		},
	})
}

// assertGoldenDesktopTaskBody pins the single desktop task on_page/lighthouse/live payload.
func assertGoldenDesktopTaskBody(t *testing.T, body []byte) {
	t.Helper()
	var tasks []struct {
		URL        string   `json:"url"`
		ForMobile  bool     `json:"for_mobile"`
		Categories []string `json:"categories"`
	}
	if err := json.Unmarshal(body, &tasks); err != nil {
		t.Fatalf("decode request body %q: %v", body, err)
	}
	if len(tasks) != 1 {
		t.Fatalf("request body has %d tasks, want 1", len(tasks))
	}
	task := tasks[0]
	if task.URL != goldenTargetURL || task.ForMobile {
		t.Errorf("task = {url %q, for_mobile %v}, want {url %q, for_mobile false}", task.URL, task.ForMobile, goldenTargetURL)
	}
	if got, want := strings.Join(task.Categories, ","), "performance,accessibility,best_practices,seo"; got != want {
		t.Errorf("task categories = %q, want %q", got, want)
	}
}
