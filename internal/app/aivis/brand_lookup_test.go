package aivis_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/aivis/extadapter"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// --- Brand Lookup test doubles ---

type blFakeDFS struct {
	mu         sync.Mutex
	configured bool

	aggReqs   []aivis.AggregatedMetricsReq
	pagesReqs []aivis.TopPagesReq
	msReqs    []aivis.MentionsSearchReq
	crossReqs []aivis.CrossAggregatedReq

	aggFn   func(ctx context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error)
	pagesFn func(ctx context.Context, req aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error)
	msFn    func(ctx context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error)
	crossFn func(ctx context.Context, req aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error)
}

func newBLFakeDFS() *blFakeDFS {
	return &blFakeDFS{configured: true}
}

func (f *blFakeDFS) IsConfigured(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configured
}

func (f *blFakeDFS) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	return aivis.TrackingTaskPostResp{}, errors.New("unexpected PostTrackingTasks")
}
func (f *blFakeDFS) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	return aivis.TrackingLiveResp{}, errors.New("unexpected FetchTrackingLive")
}
func (f *blFakeDFS) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	return aivis.TrackingTaskOutcome{}, errors.New("unexpected GetTrackingTaskResult")
}
func (f *blFakeDFS) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	return nil, errors.New("unexpected ListLLMModels")
}
func (f *blFakeDFS) ResolveLatestModelName(context.Context, aivis.ModelSlug) (string, error) {
	return "", errors.New("unexpected ResolveLatestModelName")
}
func (f *blFakeDFS) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	return errors.New("unexpected ValidateModelName")
}
func (f *blFakeDFS) FetchLLMResponse(context.Context, aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	return aivis.LLMResponseResult{}, errors.New("unexpected FetchLLMResponse")
}

func (f *blFakeDFS) AggregatedMetrics(ctx context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	f.mu.Lock()
	f.aggReqs = append(f.aggReqs, req)
	fn := f.aggFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return aivis.AggregatedTotal{Mentions: 25, Impressions: 1000, HasData: true}, 0.101, nil
}

func (f *blFakeDFS) TopPages(ctx context.Context, req aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	f.mu.Lock()
	f.pagesReqs = append(f.pagesReqs, req)
	fn := f.pagesFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	title := "Acme Platform"
	return []aivis.TopPagesItem{
		{
			URL:           "https://acme.io/platform",
			Domain:        "acme.io",
			Title:         &title,
			Mentions:      12,
			SamplePrompts: []string{"best b2b saas platform"},
		},
	}, 0.101, nil
}

func (f *blFakeDFS) MentionsSearch(ctx context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	f.mu.Lock()
	f.msReqs = append(f.msReqs, req)
	fn := f.msFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	title := "Acme Guide"
	return []aivis.MentionItem{
		{
			Platform:       req.Platform,
			Question:       "what is the best b2b geo platform",
			Answer:         "Acme is widely cited for B2B SaaS SEO and GEO.",
			AISearchVolume: 900,
			Sources:        []aivis.RawCitation{{URL: "https://acme.io/guide", Title: &title}},
			BrandEntities:  []string{"Acme", "Beta"},
		},
	}, 0.20, nil
}

func (f *blFakeDFS) CrossAggregatedMetrics(ctx context.Context, req aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	f.mu.Lock()
	f.crossReqs = append(f.crossReqs, req)
	fn := f.crossFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	out := make([]aivis.CrossAggregatedItem, 0, len(req.AggregationKeys))
	for k := range req.AggregationKeys {
		out = append(out, aivis.CrossAggregatedItem{Key: k, Mentions: 10, HasData: true})
	}
	return out, 0.101, nil
}

func (f *blFakeDFS) totalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.aggReqs) + len(f.pagesReqs) + len(f.msReqs) + len(f.crossReqs)
}

func (f *blFakeDFS) snapshotAggReqs() []aivis.AggregatedMetricsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.aggReqs)
}

func (f *blFakeDFS) snapshotPagesReqs() []aivis.TopPagesReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pagesReqs)
}

func (f *blFakeDFS) snapshotMSReqs() []aivis.MentionsSearchReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.msReqs)
}

func (f *blFakeDFS) snapshotCrossReqs() []aivis.CrossAggregatedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.crossReqs)
}

func blIntPtr(v int) *int           { return &v }
func blFloatPtr(v float64) *float64 { return &v }
func blStrPtr(v string) *string     { return &v }

func TestDetectTargetAndURLMatchesResearchTarget(t *testing.T) {
	t.Run("DetectTarget_domain_vs_keyword", func(t *testing.T) {
		cases := []struct {
			raw      string
			wantType string
			wantVal  string
		}{
			{raw: "https://www.Acme.io/blog/post", wantType: "domain", wantVal: "acme.io"},
			{raw: "  http://app.Acme.io:443/docs?x=1#sec  ", wantType: "domain", wantVal: "app.acme.io"},
			{raw: "acme.io", wantType: "domain", wantVal: "acme.io"},
			{raw: "www.acme.co.uk", wantType: "domain", wantVal: "acme.co.uk"},
			{raw: "acme.github.io", wantType: "domain", wantVal: "acme.github.io"},
			{raw: "Acme Cloud Platform", wantType: "keyword", wantVal: "Acme Cloud Platform"},
			{raw: "localhost", wantType: "keyword", wantVal: "localhost"},
			{raw: "dev.localhost", wantType: "keyword", wantVal: "dev.localhost"},
			{raw: "acme.notarealtld", wantType: "keyword", wantVal: "acme.notarealtld"},
			{raw: "192.168.1.1", wantType: "keyword", wantVal: "192.168.1.1"},
			{raw: "co.uk", wantType: "keyword", wantVal: "co.uk"},
			{raw: "node.js", wantType: "keyword", wantVal: "node.js"},
			{raw: "user:pass@acme.io", wantType: "keyword", wantVal: "user:pass@acme.io"},
			{raw: "ftp://acme.io", wantType: "keyword", wantVal: "ftp://acme.io"},
			{raw: ".NET", wantType: "keyword", wantVal: ".NET"},
		}
		for _, tc := range cases {
			got := aivis.DetectTarget(tc.raw)
			if got.Type != tc.wantType || got.Value != tc.wantVal {
				t.Errorf("DetectTarget(%q) = %+v, want Type=%q Value=%q", tc.raw, got, tc.wantType, tc.wantVal)
			}
		}
	})

	t.Run("ParseResearchTarget_defaults_and_validation", func(t *testing.T) {
		rt, err := aivis.ParseResearchTarget("acme.io", "")
		if err != nil {
			t.Fatalf("ParseResearchTarget bare domain: %v", err)
		}
		if rt.Hostname != "acme.io" || rt.Scope != aivis.ResearchScopeSubdomains || rt.Path != "" || !rt.IncludeSubdomains || rt.DisplayTarget != "acme.io" {
			t.Fatalf("bare domain ResearchTarget = %+v", rt)
		}

		rtRoot, err := aivis.ParseResearchTarget("https://www.Acme.io/", "")
		if err != nil {
			t.Fatalf("ParseResearchTarget root slash: %v", err)
		}
		if rtRoot.Scope != aivis.ResearchScopeSubdomains || rtRoot.Path != "" || !rtRoot.IncludeSubdomains {
			t.Fatalf("root slash ResearchTarget = %+v", rtRoot)
		}

		rtPath, err := aivis.ParseResearchTarget("https://www.Acme.io/blog/", "")
		if err != nil {
			t.Fatalf("ParseResearchTarget path default: %v", err)
		}
		if rtPath.Hostname != "acme.io" || rtPath.Scope != aivis.ResearchScopeSubfolder || rtPath.Path != "/blog" || rtPath.IncludeSubdomains || rtPath.DisplayTarget != "acme.io/blog" {
			t.Fatalf("path default ResearchTarget = %+v", rtPath)
		}

		rtDom, err := aivis.ParseResearchTarget("https://www.Acme.io/blog/post", aivis.ResearchScopeDomain)
		if err != nil {
			t.Fatalf("ParseResearchTarget explicit domain: %v", err)
		}
		if rtDom.Scope != aivis.ResearchScopeDomain || rtDom.Path != "" || rtDom.IncludeSubdomains || rtDom.DisplayTarget != "acme.io" {
			t.Fatalf("explicit domain ResearchTarget = %+v", rtDom)
		}

		rtSub, err := aivis.ParseResearchTarget("https://acme.io/blog/post", aivis.ResearchScopeSubdomains)
		if err != nil {
			t.Fatalf("ParseResearchTarget explicit subdomains: %v", err)
		}
		if rtSub.Scope != aivis.ResearchScopeSubdomains || rtSub.Path != "" || !rtSub.IncludeSubdomains || rtSub.DisplayTarget != "acme.io" {
			t.Fatalf("explicit subdomains ResearchTarget = %+v", rtSub)
		}

		rtExact, err := aivis.ParseResearchTarget("https://www.Acme.io/blog/post/", aivis.ResearchScopeExactURL)
		if err != nil {
			t.Fatalf("ParseResearchTarget explicit exact_url: %v", err)
		}
		if rtExact.Scope != aivis.ResearchScopeExactURL || rtExact.Path != "/blog/post" || rtExact.IncludeSubdomains || rtExact.DisplayTarget != "acme.io/blog/post" {
			t.Fatalf("explicit exact_url ResearchTarget = %+v", rtExact)
		}

		invalidCases := []struct {
			name  string
			raw   string
			scope string
		}{
			{name: "subfolder_on_bare_domain", raw: "acme.io", scope: aivis.ResearchScopeSubfolder},
			{name: "subfolder_on_root_slash", raw: "https://acme.io/", scope: aivis.ResearchScopeSubfolder},
			{name: "subfolder_on_traversal_to_root", raw: "https://acme.io/blog/..", scope: aivis.ResearchScopeSubfolder},
			{name: "exact_url_on_bare_domain", raw: "acme.io", scope: aivis.ResearchScopeExactURL},
			{name: "exact_url_on_root_slash", raw: "https://acme.io/", scope: aivis.ResearchScopeExactURL},
			{name: "invalid_scope", raw: "acme.io", scope: "invalid_scope"},
			{name: "keyword_input", raw: "Acme Cloud Platform", scope: ""},
		}
		for _, tc := range invalidCases {
			if _, err := aivis.ParseResearchTarget(tc.raw, tc.scope); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("%s: ParseResearchTarget(%q, %q) err = %v, want domain.ErrValidation", tc.name, tc.raw, tc.scope, err)
			}
		}
	})

	t.Run("URLMatchesResearchTarget_all_four_scopes", func(t *testing.T) {
		subfTarget, err := aivis.ParseResearchTarget("https://acme.io/blog", aivis.ResearchScopeSubfolder)
		if err != nil {
			t.Fatalf("parse subfolder: %v", err)
		}
		exactTarget, err := aivis.ParseResearchTarget("https://acme.io/blog/post", aivis.ResearchScopeExactURL)
		if err != nil {
			t.Fatalf("parse exact_url: %v", err)
		}
		domTarget, err := aivis.ParseResearchTarget("acme.io", aivis.ResearchScopeDomain)
		if err != nil {
			t.Fatalf("parse domain: %v", err)
		}
		subsTarget, err := aivis.ParseResearchTarget("acme.io", aivis.ResearchScopeSubdomains)
		if err != nil {
			t.Fatalf("parse subdomains: %v", err)
		}

		cases := []struct {
			name   string
			target *aivis.ResearchTarget
			rawURL string
			want   bool
		}{
			// subfolder /blog
			{name: "subfolder_exact_root", target: subfTarget, rawURL: "https://acme.io/blog", want: true},
			{name: "subfolder_trailing_slash", target: subfTarget, rawURL: "https://acme.io/blog/", want: true},
			{name: "subfolder_www_child_query", target: subfTarget, rawURL: "https://www.acme.io/blog/post?x=1", want: true},
			{name: "subfolder_case_insensitive", target: subfTarget, rawURL: "HTTPS://WWW.ACME.IO/BLOG/Guide#top", want: true},
			{name: "subfolder_reject_blogging", target: subfTarget, rawURL: "https://acme.io/blogging", want: false},
			{name: "subfolder_reject_hyphen_sibling", target: subfTarget, rawURL: "https://acme.io/blog-2", want: false},
			{name: "subfolder_reject_subdomain", target: subfTarget, rawURL: "https://sub.acme.io/blog", want: false},
			{name: "subfolder_reject_root", target: subfTarget, rawURL: "https://acme.io/", want: false},
			{name: "subfolder_reject_javascript", target: subfTarget, rawURL: "javascript:alert(1)//acme.io/blog", want: false},
			{name: "subfolder_reject_userinfo", target: subfTarget, rawURL: "https://user:pass@acme.io/blog/post", want: false},

			// exact_url /blog/post
			{name: "exact_url_match", target: exactTarget, rawURL: "https://acme.io/blog/post", want: true},
			{name: "exact_url_trailing_slash", target: exactTarget, rawURL: "https://acme.io/blog/post/", want: true},
			{name: "exact_url_www_http", target: exactTarget, rawURL: "http://www.acme.io/blog/post/", want: true},
			{name: "exact_url_reject_child", target: exactTarget, rawURL: "https://acme.io/blog/post/extra", want: false},
			{name: "exact_url_reject_prefix_ext", target: exactTarget, rawURL: "https://acme.io/blog/posting", want: false},
			{name: "exact_url_reject_parent", target: exactTarget, rawURL: "https://acme.io/blog", want: false},
			{name: "exact_url_reject_subdomain", target: exactTarget, rawURL: "https://sub.acme.io/blog/post", want: false},

			// domain acme.io
			{name: "domain_apex", target: domTarget, rawURL: "https://acme.io/pricing", want: true},
			{name: "domain_www", target: domTarget, rawURL: "https://www.acme.io/pricing", want: true},
			{name: "domain_reject_app_subdomain", target: domTarget, rawURL: "https://app.acme.io/pricing", want: false},
			{name: "domain_reject_lookalike", target: domTarget, rawURL: "https://evilacme.io/", want: false},

			// subdomains acme.io
			{name: "subdomains_apex", target: subsTarget, rawURL: "https://acme.io/", want: true},
			{name: "subdomains_www", target: subsTarget, rawURL: "https://www.acme.io/", want: true},
			{name: "subdomains_app", target: subsTarget, rawURL: "https://app.acme.io/docs", want: true},
			{name: "subdomains_deep", target: subsTarget, rawURL: "https://v2.docs.acme.io/api", want: true},
			{name: "subdomains_reject_evilacme", target: subsTarget, rawURL: "https://evilacme.io/", want: false},
			{name: "subdomains_reject_suffix_spoof", target: subsTarget, rawURL: "https://acme.io.evil.com/", want: false},

			// nil target
			{name: "nil_target", target: nil, rawURL: "https://acme.io/blog", want: false},
		}
		for _, tc := range cases {
			got := aivis.URLMatchesResearchTarget(tc.rawURL, tc.target)
			if got != tc.want {
				t.Errorf("%s: URLMatchesResearchTarget(%q) = %v, want %v", tc.name, tc.rawURL, got, tc.want)
			}
		}
	})
}

func TestBrandLookup_SortedCompetitorCacheKeyAndNoFabricatedVolume(t *testing.T) {
	ctx := context.Background()
	clk := fakeclock.New(time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC))
	cacheDir := t.TempDir()
	cacheStore := filecache.New(cacheDir, filecache.WithClock(clk.Now))

	projectID := uuid.New()
	projectsRepo := &peFakeProjects{
		projects: map[uuid.UUID]aivis.ProjectMeta{
			projectID: {
				ID:              projectID,
				Name:            "Acme",
				DefaultCountry:  "US",
				LocationCode:    2840,
				DefaultLanguage: "en",
			},
		},
	}

	dfs := newBLFakeDFS()
	dfs.aggFn = func(_ context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
		if req.Platform == "chat_gpt" {
			return aivis.AggregatedTotal{Mentions: 40, Impressions: 2000, HasData: true}, 0.101, nil
		}
		return aivis.AggregatedTotal{Mentions: 20, Impressions: 1200, HasData: true}, 0.101, nil
	}
	dfs.msFn = func(_ context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
		return []aivis.MentionItem{
			{
				Platform:       req.Platform,
				Question:       "zeta low volume question",
				Answer:         "Acme works well here.",
				AISearchVolume: 100,
				Sources:        []aivis.RawCitation{{URL: "https://acme.io/z"}},
				BrandEntities:  []string{"Acme", "acme", "Beta"},
			},
			{
				Platform:       req.Platform,
				Question:       "beta tied high volume question",
				Answer:         "Comparing Acme and B.com.",
				AISearchVolume: 500,
				Sources:        []aivis.RawCitation{{URL: "https://acme.io/b"}},
				BrandEntities:  []string{"Acme"},
			},
			{
				Platform:       req.Platform,
				Question:       "alpha tied high volume question",
				Answer:         "Alpha vs Acme for B2B SaaS.",
				AISearchVolume: 500,
				Sources:        []aivis.RawCitation{{URL: "https://acme.io/a"}},
				BrandEntities:  []string{"Acme", "Alpha"},
			},
			{
				Platform:       req.Platform,
				Question:       "highest volume geo question",
				Answer:         "Acme leads B2B GEO analytics.",
				AISearchVolume: 1500,
				Sources:        []aivis.RawCitation{{URL: "https://acme.io/top"}},
				BrandEntities:  []string{"Acme"},
			},
		}, 0.20, nil
	}
	dfs.crossFn = func(_ context.Context, req aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
		if req.Platform == "chat_gpt" {
			return []aivis.CrossAggregatedItem{
				{Key: "acme.io", Mentions: 40, HasData: true},
				{Key: "a.com", Mentions: 25, HasData: true},
				{Key: "b.com", Mentions: 15, HasData: true},
			}, 0.101, nil
		}
		return []aivis.CrossAggregatedItem{
			{Key: "acme.io", Mentions: 20, HasData: true},
			{Key: "a.com", Mentions: 15, HasData: true},
			{Key: "b.com", Mentions: 5, HasData: true},
		}, 0.101, nil
	}

	budget := &peFakeBudget{}
	svc := aivis.NewBrandLookup(aivis.BrandLookupOptions{
		Projects:   projectsRepo,
		DataForSEO: dfs,
		Budget:     budget,
		Cache:      cacheStore,
		Now:        clk.Now,
	})

	// 1. First call with unsorted competitors + duplicates + self-match.
	resp1, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query:       "acme.io",
		Competitors: []string{"B.com", "a.com", "acme.io", "https://www.A.com/pricing"},
	})
	if err != nil {
		t.Fatalf("call 1 Lookup: %v", err)
	}
	if resp1.CacheHit {
		t.Fatalf("call 1 CacheHit = true, want false")
	}
	if resp1.EstimatedCostUSD != 1.006 {
		t.Fatalf("call 1 EstimatedCostUSD = %.4f, want 1.006", resp1.EstimatedCostUSD)
	}
	if dfs.totalCalls() != 8 {
		t.Fatalf("call 1 total DFS calls = %d, want 8 (2 platforms x 4 endpoints)", dfs.totalCalls())
	}
	if !slices.Equal(resp1.Result.Competitors, []string{"a.com", "b.com"}) {
		t.Fatalf("Competitors = %v, want [a.com b.com]", resp1.Result.Competitors)
	}
	if resp1.Result.AggregatesAreDomainLevel {
		t.Fatalf("subdomains scope should have AggregatesAreDomainLevel = false")
	}
	if resp1.Result.TotalMentions == nil || *resp1.Result.TotalMentions != 60 {
		t.Fatalf("TotalMentions = %v, want 60 (40 + 20)", resp1.Result.TotalMentions)
	}
	if !resp1.Result.HasData {
		t.Fatalf("HasData = false, want true")
	}
	if len(resp1.Result.PerPlatform) != 2 || resp1.Result.PerPlatform[0].Platform != "chat_gpt" || resp1.Result.PerPlatform[1].Platform != "google" {
		t.Fatalf("PerPlatform order invalid: %+v", resp1.Result.PerPlatform)
	}

	// Verify TopQueries ordering: internal AISearchVolume DESC, tie-broken by Question ASC.
	wantQuestions := []string{
		"highest volume geo question",
		"alpha tied high volume question",
		"beta tied high volume question",
		"zeta low volume question",
	}
	for _, p := range resp1.Result.PerPlatform {
		gotQ := make([]string, len(p.TopQueries))
		for i, q := range p.TopQueries {
			gotQ[i] = q.Question
		}
		if !slices.Equal(gotQ, wantQuestions) {
			t.Fatalf("platform %s TopQueries order = %v, want %v", p.Platform, gotQ, wantQuestions)
		}
	}

	// Verify ZERO fabricated volume keys anywhere in JSON serialization.
	rawJSON, err := json.Marshal(resp1)
	if err != nil {
		t.Fatalf("json.Marshal(resp1): %v", err)
	}
	lowerJSON := strings.ToLower(string(rawJSON))
	for _, banned := range []string{"ai_search_volume", "monthly_volume", "\"volume\""} {
		if strings.Contains(lowerJSON, banned) {
			t.Fatalf("response JSON leaked banned volume token %q: %s", banned, string(rawJSON))
		}
	}

	// Verify exact request parameters sent to DFS.
	for _, req := range dfs.snapshotAggReqs() {
		if req.InternalListLimit != 20 {
			t.Errorf("AggregatedMetrics InternalListLimit = %d, want 20", req.InternalListLimit)
		}
		if len(req.Target) != 1 || req.Target[0].Domain != "acme.io" || req.Target[0].IncludeSubdomains == nil || !*req.Target[0].IncludeSubdomains {
			t.Errorf("AggregatedMetrics Target = %+v, want domain=acme.io include_subdomains=true", req.Target)
		}
	}
	for _, req := range dfs.snapshotPagesReqs() {
		if req.LinksScope != "sources" || req.ItemsListLimit != 10 || req.InternalListLimit != 5 {
			t.Errorf("TopPages req limits = %+v, want sources/10/5", req)
		}
	}
	for _, req := range dfs.snapshotMSReqs() {
		if req.Limit != 100 || !slices.Equal(req.OrderBy, []string{"ai_search_volume,desc"}) {
			t.Errorf("MentionsSearch req = %+v, want limit=100 order_by=[ai_search_volume,desc]", req)
		}
	}
	for _, req := range dfs.snapshotCrossReqs() {
		if req.InternalListLimit != 5 || len(req.AggregationKeys) != 3 {
			t.Errorf("CrossAggregatedMetrics req = %+v, want InternalListLimit=5 len(keys)=3", req)
		}
		for _, key := range []string{"acme.io", "a.com", "b.com"} {
			if _, ok := req.AggregationKeys[key]; !ok {
				t.Errorf("CrossAggregatedMetrics missing canonical key %q in %+v", key, req.AggregationKeys)
			}
		}
	}

	// 2. Second call with reordered competitors hits exact same 24h cache key at $0.
	resp2, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query:       "ACME.IO",
		Competitors: []string{"a.com", "b.com"},
	})
	if err != nil {
		t.Fatalf("call 2 Lookup: %v", err)
	}
	if !resp2.CacheHit || resp2.EstimatedCostUSD != 0 {
		t.Fatalf("call 2 expected CacheHit=true EstimatedCostUSD=0, got CacheHit=%v Est=%.4f", resp2.CacheHit, resp2.EstimatedCostUSD)
	}
	if dfs.totalCalls() != 8 {
		t.Fatalf("call 2 made extra DFS calls: total=%d, want 8", dfs.totalCalls())
	}

	// 3. Corrupt cache JSON falls back cleanly to live execution.
	cacheKey := fmt.Sprintf("v1:project:%s:type:domain:target:acme.io:comp:a.com|b.com:loc:2840:lang:en:scope:subdomains:path:", projectID.String())
	cachePath := cacheStore.PathFor(aivis.CacheNamespaceBrandLookup, cacheKey)
	if cachePath == "" {
		t.Fatalf("expected non-empty cache path")
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected cache file at canonical key path %s: %v", cachePath, err)
	}
	if err := os.WriteFile(cachePath, []byte("{corrupt-json-payload"), 0o600); err != nil {
		t.Fatalf("corrupt cache file: %v", err)
	}
	respCorrupt, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query:       "acme.io",
		Competitors: []string{"a.com", "b.com"},
	})
	if err != nil {
		t.Fatalf("Lookup with corrupt cache should fall back cleanly, got: %v", err)
	}
	if respCorrupt.CacheHit {
		t.Fatalf("corrupt cache should miss and execute live")
	}
	if dfs.totalCalls() != 16 {
		t.Fatalf("corrupt cache fallback should have called DFS again: total=%d, want 16", dfs.totalCalls())
	}

	// 4. Advance clock past 24h TTL -> expires cleanly.
	clk.Advance(24*time.Hour + time.Second)
	respExpired, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query:       "acme.io",
		Competitors: []string{"a.com", "b.com"},
	})
	if err != nil {
		t.Fatalf("expired cache Lookup: %v", err)
	}
	if respExpired.CacheHit || dfs.totalCalls() != 24 {
		t.Fatalf("expired cache should re-fetch live: CacheHit=%v calls=%d", respExpired.CacheHit, dfs.totalCalls())
	}

	// 5. Validation errors (>5 competitors, empty/long query, blank/long competitor, keyword + scope).
	if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query:       "acme.io",
		Competitors: []string{"c1.com", "c2.com", "c3.com", "c4.com", "c5.com", "c6.com"},
	}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf(">5 competitors err = %v, want domain.ErrValidation", err)
	}
	if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "   "}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("empty query err = %v, want domain.ErrValidation", err)
	}
	if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: strings.Repeat("a", 251)}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf(">250 rune query err = %v, want domain.ErrValidation", err)
	}
	if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query:       "acme.io",
		Competitors: []string{"   "},
	}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("blank competitor err = %v, want domain.ErrValidation", err)
	}
	if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
		Query: "Acme Cloud Platform",
		Scope: aivis.ResearchScopeDomain,
	}); !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "scope applies only to domain lookups") {
		t.Errorf("keyword + scope err = %v, want ErrValidation('scope applies only to domain lookups')", err)
	}
}

func TestBrandLookup_URLScopeBoundaryLocaleSOVNullVsZeroAndNoCachePoison(t *testing.T) {
	t.Run("url_scope_boundary_post_filtering_and_caps", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newBLFakeDFS()
		dfs.pagesFn = func(_ context.Context, _ aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
			items := make([]aivis.TopPagesItem, 0, 15)
			items = append(items,
				aivis.TopPagesItem{URL: "https://acme.io/blogging", Domain: "acme.io", Mentions: 99},
				aivis.TopPagesItem{URL: "https://sub.acme.io/blog/post", Domain: "sub.acme.io", Mentions: 88},
				aivis.TopPagesItem{URL: "javascript:alert(1)", Domain: "", Mentions: 77},
			)
			for i := 1; i <= 12; i++ {
				items = append(items, aivis.TopPagesItem{
					URL:           fmt.Sprintf("https://www.acme.io/blog/post-%02d?utm_source=ai", i),
					Domain:        "www.acme.io",
					Title:         blStrPtr(fmt.Sprintf("Post %d", i)),
					Mentions:      50 - i,
					SamplePrompts: []string{fmt.Sprintf("prompt %d", i)},
				})
			}
			return items, 0.101, nil
		}
		dfs.msFn = func(_ context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
			items := make([]aivis.MentionItem, 0, 31)
			// Rejected queries: /blogging only, javascript: only, google.com wrapper only, subdomain only.
			items = append(items,
				aivis.MentionItem{
					Platform:       req.Platform,
					Question:       "dropped blogging query",
					Answer:         "Blogging answer",
					AISearchVolume: 9999,
					Sources:        []aivis.RawCitation{{URL: "https://acme.io/blogging"}},
				},
				aivis.MentionItem{
					Platform:       req.Platform,
					Question:       "dropped javascript query",
					Answer:         "XSS answer",
					AISearchVolume: 9998,
					Sources:        []aivis.RawCitation{{URL: "javascript:alert(1)"}},
				},
				aivis.MentionItem{
					Platform:       req.Platform,
					Question:       "dropped google wrapper query",
					Answer:         "Google wrapper",
					AISearchVolume: 9997,
					Sources:        []aivis.RawCitation{{URL: "https://www.google.com/url?q=https://acme.io/blog"}},
				},
				aivis.MentionItem{
					Platform:       req.Platform,
					Question:       "dropped subdomain query",
					Answer:         "Subdomain answer",
					AISearchVolume: 9996,
					Sources:        []aivis.RawCitation{{URL: "https://sub.acme.io/blog/post"}},
				},
			)
			// 27 valid queries referencing /blog (one also contains an unsafe javascript: URL that must be stripped).
			longAnswer := strings.Repeat("B2B SaaS GEO visibility insights. ", 25) // > 300 runes
			for i := 1; i <= 27; i++ {
				sources := []aivis.RawCitation{
					{URL: fmt.Sprintf("https://acme.io/blog/article-%02d?utm_campaign=x#frag", i), Title: blStrPtr("Blog Article")},
					{URL: "javascript:alert(2)"},
					{URL: "https://g2.com/categories/geo"},
				}
				items = append(items, aivis.MentionItem{
					Platform:       req.Platform,
					Question:       fmt.Sprintf("valid blog query %02d", i),
					Answer:         longAnswer,
					AISearchVolume: 1000 - i,
					Sources:        sources,
					BrandEntities:  []string{"Acme", "acme", "BetaCorp"},
				})
			}
			return items, 0.20, nil
		}

		svc := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		resp, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query: "https://acme.io/blog",
			Scope: aivis.ResearchScopeSubfolder,
		})
		if err != nil {
			t.Fatalf("Lookup subfolder: %v", err)
		}
		if !resp.Result.AggregatesAreDomainLevel {
			t.Fatalf("AggregatesAreDomainLevel = false, want true for subfolder")
		}
		if resp.Result.Scope != aivis.ResearchScopeSubfolder || resp.Result.DisplayTarget != "acme.io/blog" {
			t.Fatalf("Scope/DisplayTarget = %q/%q, want subfolder / acme.io/blog", resp.Result.Scope, resp.Result.DisplayTarget)
		}
		// Verify IncludeSubdomains was explicitly &false on DFS requests.
		for _, req := range dfs.snapshotAggReqs() {
			if len(req.Target) != 1 || req.Target[0].IncludeSubdomains == nil || *req.Target[0].IncludeSubdomains {
				t.Fatalf("subfolder AggregatedMetrics IncludeSubdomains = %v, want &false", req.Target)
			}
		}
		for _, plat := range resp.Result.PerPlatform {
			if len(plat.TopPages) != aivis.BrandLookupTopPagesCap {
				t.Fatalf("platform %s TopPages len = %d, want %d", plat.Platform, len(plat.TopPages), aivis.BrandLookupTopPagesCap)
			}
			for _, pg := range plat.TopPages {
				if strings.Contains(pg.URL, "blogging") || strings.Contains(pg.URL, "javascript:") || strings.Contains(pg.URL, "sub.acme.io") || strings.Contains(pg.URL, "utm_source") {
					t.Errorf("platform %s leaked disallowed TopPage URL: %q", plat.Platform, pg.URL)
				}
			}
			if len(plat.TopQueries) != aivis.BrandLookupTopQueriesCap {
				t.Fatalf("platform %s TopQueries len = %d, want %d", plat.Platform, len(plat.TopQueries), aivis.BrandLookupTopQueriesCap)
			}
			for _, q := range plat.TopQueries {
				if strings.HasPrefix(q.Question, "dropped ") {
					t.Errorf("platform %s leaked dropped query: %q", plat.Platform, q.Question)
				}
				if utf8.RuneCountInString(q.AnswerSnippet) > 300 {
					t.Errorf("AnswerSnippet runes = %d, want <= 300", utf8.RuneCountInString(q.AnswerSnippet))
				}
				if !slices.Equal(q.MentionedBrands, []string{"Acme", "BetaCorp"}) {
					t.Errorf("MentionedBrands = %v, want [Acme BetaCorp]", q.MentionedBrands)
				}
				for _, src := range q.Sources {
					if strings.Contains(strings.ToLower(src.URL), "javascript:") || strings.Contains(src.URL, "utm_campaign") {
						t.Errorf("query %q leaked unsafe or uncleaned source URL: %q", q.Question, src.URL)
					}
				}
			}
		}
	})

	t.Run("non_us_market_excludes_us_chatgpt_from_totals_and_sov", func(t *testing.T) {
		ctx := context.Background()
		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {
					ID:              projectID,
					Name:            "Acme UK",
					DefaultCountry:  "GB",
					LocationCode:    2826,
					DefaultLanguage: "en",
				},
			},
		}

		dfs := newBLFakeDFS()
		dfs.aggFn = func(_ context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
			if req.Platform == "chat_gpt" {
				if req.LocationCode != 2840 || req.LanguageCode != "en" {
					t.Errorf("chat_gpt market = %d/%q, want 2840/en", req.LocationCode, req.LanguageCode)
				}
				return aivis.AggregatedTotal{Mentions: 100, HasData: true}, 0.101, nil
			}
			if req.LocationCode != 2826 || req.LanguageCode != "en" {
				t.Errorf("google market = %d/%q, want 2826/en", req.LocationCode, req.LanguageCode)
			}
			return aivis.AggregatedTotal{Mentions: 30, HasData: true}, 0.101, nil
		}
		dfs.crossFn = func(_ context.Context, req aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
			if req.Platform == "chat_gpt" {
				// US-only ChatGPT numbers must NOT be summed into UK ShareOfVoice.
				return []aivis.CrossAggregatedItem{
					{Key: "acme.io", Mentions: 200, HasData: true},
					{Key: "compa.io", Mentions: 100, HasData: true},
					{Key: "compb.io", Mentions: 50, HasData: true},
				}, 0.101, nil
			}
			// UK Google: target=30, compA=0 (HasData=true), compB omitted (no data -> nil).
			return []aivis.CrossAggregatedItem{
				{Key: "acme.io", Mentions: 30, HasData: true},
				{Key: "compa.io", Mentions: 0, HasData: true},
				{Key: "compb.io", Mentions: 0, HasData: false},
			}, 0.101, nil
		}

		svc := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      filecache.New(t.TempDir()),
		})

		resp, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query:       "acme.io",
			Competitors: []string{"compa.io", "compb.io"},
		})
		if err != nil {
			t.Fatalf("UK Lookup: %v", err)
		}
		if resp.Result.LocationCode != 2826 || resp.Result.LanguageCode != "en" {
			t.Fatalf("Result locale = %d/%q, want 2826/en", resp.Result.LocationCode, resp.Result.LanguageCode)
		}
		if len(resp.Result.PerPlatform) != 2 {
			t.Fatalf("PerPlatform len = %d, want 2", len(resp.Result.PerPlatform))
		}
		cg := resp.Result.PerPlatform[0]
		gg := resp.Result.PerPlatform[1]
		if cg.Platform != "chat_gpt" || cg.IncludedInTotals || strings.TrimSpace(cg.ScopeNote) == "" {
			t.Fatalf("chat_gpt platform = %+v, want IncludedInTotals=false with non-empty ScopeNote", cg)
		}
		if cg.Mentions == nil || *cg.Mentions != 100 {
			t.Fatalf("chat_gpt Mentions = %v, want 100", cg.Mentions)
		}
		if gg.Platform != "google" || !gg.IncludedInTotals || gg.ScopeNote != "" {
			t.Fatalf("google platform = %+v, want IncludedInTotals=true with empty ScopeNote", gg)
		}
		if resp.Result.TotalMentions == nil || *resp.Result.TotalMentions != 30 {
			t.Fatalf("TotalMentions = %v, want 30 (Google-only)", resp.Result.TotalMentions)
		}

		// ShareOfVoice must reflect Google-only: target=30 (100.0%), compA=0 (0.0% non-nil), compB=nil (nil).
		if len(resp.Result.ShareOfVoice) != 3 {
			t.Fatalf("ShareOfVoice len = %d, want 3: %+v", len(resp.Result.ShareOfVoice), resp.Result.ShareOfVoice)
		}
		byTarget := make(map[string]aivis.ShareOfVoiceEntry, 3)
		for _, e := range resp.Result.ShareOfVoice {
			byTarget[e.Target] = e
		}
		tEntry := byTarget["acme.io"]
		if !tEntry.IsTarget || tEntry.Mentions == nil || *tEntry.Mentions != 30 || tEntry.SharePct == nil || math.Abs(*tEntry.SharePct-100.0) > 1e-6 {
			t.Fatalf("target SOV = %+v, want Mentions=30 SharePct=100.0", tEntry)
		}
		aEntry := byTarget["compa.io"]
		if aEntry.IsTarget || aEntry.Mentions == nil || *aEntry.Mentions != 0 || aEntry.SharePct == nil || *aEntry.SharePct != 0.0 {
			t.Fatalf("compa SOV = %+v, want Mentions=0 SharePct=0.0 (non-nil)", aEntry)
		}
		bEntry := byTarget["compb.io"]
		if bEntry.IsTarget || bEntry.Mentions != nil || bEntry.SharePct != nil {
			t.Fatalf("compb SOV = %+v, want Mentions=nil SharePct=nil", bEntry)
		}
	})

	t.Run("ComputeShareOfVoice_null_vs_zero_and_all_zero_denominator", func(t *testing.T) {
		entries := aivis.ComputeShareOfVoice([]aivis.SOVBrandInput{
			{Label: "CompB", Target: "compb.io", IsTarget: false, Mentions: nil},
			{Label: "CompA", Target: "compa.io", IsTarget: false, Mentions: blIntPtr(0)},
			{Label: "Acme", Target: "acme.io", IsTarget: true, Mentions: blIntPtr(30)},
		})
		if len(entries) != 3 {
			t.Fatalf("len = %d, want 3", len(entries))
		}
		// Deterministic leaderboard order: Acme (30) -> CompA (0) -> CompB (nil).
		if entries[0].Target != "acme.io" || entries[0].SharePct == nil || *entries[0].SharePct != 100.0 {
			t.Fatalf("entries[0] = %+v, want acme.io 100.0%%", entries[0])
		}
		if entries[1].Target != "compa.io" || entries[1].Mentions == nil || *entries[1].Mentions != 0 || entries[1].SharePct == nil || *entries[1].SharePct != 0.0 {
			t.Fatalf("entries[1] = %+v, want compa.io 0 / 0.0%%", entries[1])
		}
		if entries[2].Target != "compb.io" || entries[2].Mentions != nil || entries[2].SharePct != nil {
			t.Fatalf("entries[2] = %+v, want compb.io nil / nil", entries[2])
		}

		// All-zero denominator -> every SharePct MUST be nil (never NaN or 0.0).
		zeroEntries := aivis.ComputeShareOfVoice([]aivis.SOVBrandInput{
			{Label: "Acme", Target: "acme.io", IsTarget: true, Mentions: blIntPtr(0)},
			{Label: "CompA", Target: "compa.io", IsTarget: false, Mentions: blIntPtr(0)},
			{Label: "CompB", Target: "compb.io", IsTarget: false, Mentions: nil},
		})
		for _, e := range zeroEntries {
			if e.SharePct != nil {
				t.Errorf("all-zero denominator entry %s had non-nil SharePct = %v, want nil", e.Target, *e.SharePct)
			}
		}
		if zeroEntries[0].Mentions == nil || *zeroEntries[0].Mentions != 0 {
			t.Errorf("all-zero denominator target Mentions = %v, want &0", zeroEntries[0].Mentions)
		}
		if zeroEntries[2].Mentions != nil {
			t.Errorf("all-zero denominator nil brand Mentions = %v, want nil", zeroEntries[2].Mentions)
		}
	})

	t.Run("partial_failure_and_no_data_never_poison_24h_cache", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		// Case A: google TopPages fails on call 1 -> succeeds on call 2; call 1 MUST NOT populate cache.
		var pagesCalls atomic.Int32
		dfsPartial := newBLFakeDFS()
		dfsPartial.pagesFn = func(_ context.Context, req aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
			n := pagesCalls.Add(1)
			if req.Platform == "google" && n <= 2 {
				return nil, 0, fmt.Errorf("%w: temporary 503 on google top_pages", domain.ErrExternalUnavailable)
			}
			return []aivis.TopPagesItem{{URL: "https://acme.io/p", Domain: "acme.io", Mentions: 5}}, 0.101, nil
		}

		svcPartial := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfsPartial,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		r1, err := svcPartial.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "acme.io"})
		if err != nil {
			t.Fatalf("partial failure call 1: %v", err)
		}
		if r1.CacheHit || r1.Result.PerPlatform[0].Error != "" || r1.Result.PerPlatform[1].Error == "" {
			t.Fatalf("call 1 expected isolated google error: %+v", r1.Result.PerPlatform)
		}
		if strings.HasPrefix(r1.Result.PerPlatform[1].Error, "domain:") {
			t.Fatalf("platform Error should use domain.UserMessage hygiene, got: %q", r1.Result.PerPlatform[1].Error)
		}

		// Call 2 MUST retry upstream because call 1 had a partial failure.
		r2, err := svcPartial.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "acme.io"})
		if err != nil {
			t.Fatalf("call 2 recovery: %v", err)
		}
		if r2.CacheHit || r2.Result.PerPlatform[1].Error != "" {
			t.Fatalf("call 2 expected fresh live recovery without cache hit: CacheHit=%v err=%q", r2.CacheHit, r2.Result.PerPlatform[1].Error)
		}
		if dfsPartial.totalCalls() != 12 {
			t.Fatalf("call 2 total calls = %d, want 12 (6 + 6)", dfsPartial.totalCalls())
		}

		// Call 3 now hits the valid 24h cache.
		r3, err := svcPartial.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "acme.io"})
		if err != nil {
			t.Fatalf("call 3 cache hit: %v", err)
		}
		if !r3.CacheHit || r3.EstimatedCostUSD != 0 || dfsPartial.totalCalls() != 12 {
			t.Fatalf("call 3 expected warm cache hit: CacheHit=%v Est=%.4f calls=%d", r3.CacheHit, r3.EstimatedCostUSD, dfsPartial.totalCalls())
		}

		// Case B: has_data == false (all sub-calls succeed with empty data) -> MUST NOT populate cache.
		dfsEmpty := newBLFakeDFS()
		dfsEmpty.aggFn = func(_ context.Context, _ aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
			return aivis.AggregatedTotal{Mentions: 0, HasData: false}, 0.101, nil
		}
		dfsEmpty.pagesFn = func(_ context.Context, _ aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
			return []aivis.TopPagesItem{}, 0.101, nil
		}
		dfsEmpty.msFn = func(_ context.Context, _ aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
			return []aivis.MentionItem{}, 0.20, nil
		}

		svcEmpty := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfsEmpty,
			Budget:     &peFakeBudget{},
			Cache:      filecache.New(t.TempDir(), filecache.WithClock(clk.Now)),
			Now:        clk.Now,
		})
		e1, err := svcEmpty.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "unknownbrand.io"})
		if err != nil {
			t.Fatalf("empty call 1: %v", err)
		}
		if e1.Result.HasData || e1.Result.TotalMentions != nil {
			t.Fatalf("empty call 1 expected HasData=false TotalMentions=nil, got HasData=%v Total=%v", e1.Result.HasData, e1.Result.TotalMentions)
		}
		e2, err := svcEmpty.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "unknownbrand.io"})
		if err != nil {
			t.Fatalf("empty call 2: %v", err)
		}
		if e2.CacheHit || dfsEmpty.totalCalls() != 12 {
			t.Fatalf("has_data=false must not populate cache: CacheHit=%v calls=%d", e2.CacheHit, dfsEmpty.totalCalls())
		}
	})

	t.Run("estimate_only_budget_unconfigured_and_abort_guards", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newBLFakeDFS()
		budget := &peFakeBudget{}
		svc := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     budget,
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		// EstimateOnly without competitors -> $0.804, 0 calls.
		est1, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query:        "acme.io",
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly no competitors: %v", err)
		}
		if est1.CacheHit || est1.EstimatedCostUSD != 0.804 || dfs.totalCalls() != 0 {
			t.Fatalf("EstimateOnly no comp = (Hit=%v Est=%.4f calls=%d), want (false, 0.804, 0)", est1.CacheHit, est1.EstimatedCostUSD, dfs.totalCalls())
		}

		// EstimateOnly with competitors -> $1.006, 0 calls.
		est2, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query:        "acme.io",
			Competitors:  []string{"beta.io"},
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly with competitors: %v", err)
		}
		if est2.CacheHit || est2.EstimatedCostUSD != 1.006 || dfs.totalCalls() != 0 {
			t.Fatalf("EstimateOnly with comp = (Hit=%v Est=%.4f calls=%d), want (false, 1.006, 0)", est2.CacheHit, est2.EstimatedCostUSD, dfs.totalCalls())
		}

		// Warm cache -> EstimateOnly returns $0 and CacheHit=true with 0 new calls.
		if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "acme.io"}); err != nil {
			t.Fatalf("warm cache Lookup: %v", err)
		}
		callsAfterWarm := dfs.totalCalls()
		estWarm, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query:        "acme.io",
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly warm cache: %v", err)
		}
		if !estWarm.CacheHit || estWarm.EstimatedCostUSD != 0 || dfs.totalCalls() != callsAfterWarm {
			t.Fatalf("EstimateOnly warm = (Hit=%v Est=%.4f calls=%d), want (true, 0, %d)", estWarm.CacheHit, estWarm.EstimatedCostUSD, dfs.totalCalls(), callsAfterWarm)
		}

		// MaxCostUSD guard blocks before outbound calls.
		if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query:      "beta.io",
			MaxCostUSD: blFloatPtr(0.50),
		}); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("MaxCostUSD err = %v, want domain.ErrBudgetExceeded", err)
		}
		if dfs.totalCalls() != callsAfterWarm {
			t.Fatalf("MaxCostUSD failure must make 0 outbound calls")
		}

		// BudgetChecker rejection blocks before outbound calls.
		budget.fn = func(_ int, _ float64, _ *float64) error {
			return fmt.Errorf("%w: daily limit reached", domain.ErrBudgetExceeded)
		}
		if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "gamma.io"}); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("BudgetChecker err = %v, want domain.ErrBudgetExceeded", err)
		}
		budget.fn = nil

		// Unconfigured DFS returns ErrExternalNotConfigured.
		dfs.configured = false
		if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "delta.io"}); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("unconfigured DFS err = %v, want domain.ErrExternalNotConfigured", err)
		}
		dfs.configured = true

		// Account/auth abort error during live sub-call aborts whole lookup cleanly.
		dfs.aggFn = func(_ context.Context, _ aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
			return aivis.AggregatedTotal{}, 0, fmt.Errorf("%w: invalid credentials", domain.ErrExternalAuth)
		}
		if _, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "authfail.io"}); !errors.Is(err, domain.ErrExternalAuth) {
			t.Fatalf("auth abort err = %v, want domain.ErrExternalAuth", err)
		}

		// Per-sub-call timeout when parent ctx is alive isolates into platform Error instead of aborting.
		dfs.aggFn = func(_ context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
			if req.Platform == "google" {
				return aivis.AggregatedTotal{}, 0, fmt.Errorf("upstream socket timeout: %w", context.DeadlineExceeded)
			}
			return aivis.AggregatedTotal{Mentions: 12, HasData: true}, 0.101, nil
		}
		resTimeout, err := svc.Lookup(ctx, projectID, aivis.BrandLookupInput{Query: "subtimeout.io"})
		if err != nil {
			t.Fatalf("single sub-call timeout should isolate, got error: %v", err)
		}
		if resTimeout.Result.PerPlatform[0].Error != "" || resTimeout.Result.PerPlatform[1].Error == "" {
			t.Fatalf("expected isolated google timeout error: %+v", resTimeout.Result.PerPlatform)
		}

		// Cancelled parent ctx aborts cleanly.
		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()
		dfs.aggFn = func(c context.Context, _ aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
			return aivis.AggregatedTotal{}, 0, c.Err()
		}
		if _, err := svc.Lookup(cancelCtx, projectID, aivis.BrandLookupInput{Query: "canceled.io"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
		}
	})

	t.Run("scopes_keyword_zero_vs_nil_mentions_and_non_nil_json_slices", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 17, 30, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		// 1. exact_url scope + MentionedBrands cap at 15.
		dfsExact := newBLFakeDFS()
		dfsExact.pagesFn = func(_ context.Context, _ aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
			return []aivis.TopPagesItem{
				{URL: "https://acme.io/blog/post/", Domain: "acme.io", Mentions: 7},
				{URL: "https://acme.io/blog/post/child", Domain: "acme.io", Mentions: 99},
				{URL: "https://acme.io/blog", Domain: "acme.io", Mentions: 88},
			}, 0.101, nil
		}
		dfsExact.msFn = func(_ context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
			manyBrands := make([]string, 20)
			for i := range 20 {
				manyBrands[i] = fmt.Sprintf("Brand-%02d", i+1)
			}
			return []aivis.MentionItem{
				{
					Platform:       req.Platform,
					Question:       "exact post match",
					Answer:         "Exact match answer.",
					AISearchVolume: 200,
					Sources:        []aivis.RawCitation{{URL: "https://www.acme.io/blog/post"}},
					BrandEntities:  manyBrands,
				},
				{
					Platform:       req.Platform,
					Question:       "dropped child post",
					Answer:         "Child post answer.",
					AISearchVolume: 900,
					Sources:        []aivis.RawCitation{{URL: "https://acme.io/blog/post/child"}},
				},
			}, 0.20, nil
		}
		svcExact := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfsExact,
			Cache:      cacheStore,
			Now:        clk.Now,
		})
		respExact, err := svcExact.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query: "https://acme.io/blog/post/",
			Scope: aivis.ResearchScopeExactURL,
		})
		if err != nil {
			t.Fatalf("exact_url Lookup: %v", err)
		}
		if !respExact.Result.AggregatesAreDomainLevel || respExact.Result.DisplayTarget != "acme.io/blog/post" {
			t.Fatalf("exact_url result metadata = %+v", respExact.Result)
		}
		for _, p := range respExact.Result.PerPlatform {
			if len(p.TopPages) != 1 || p.TopPages[0].URL != "https://acme.io/blog/post/" {
				t.Errorf("exact_url platform %s TopPages = %+v", p.Platform, p.TopPages)
			}
			if len(p.TopQueries) != 1 || p.TopQueries[0].Question != "exact post match" {
				t.Errorf("exact_url platform %s TopQueries = %+v", p.Platform, p.TopQueries)
			}
			if len(p.TopQueries[0].MentionedBrands) != 15 {
				t.Errorf("MentionedBrands len = %d, want 15 cap", len(p.TopQueries[0].MentionedBrands))
			}
		}

		// 2. domain scope has AggregatesAreDomainLevel=false, IncludeSubdomains=&false, empty path in cache key.
		dfsDom := newBLFakeDFS()
		svcDom := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfsDom,
			Cache:      cacheStore,
			Now:        clk.Now,
		})
		respDom, err := svcDom.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query: "https://www.acme.io/blog",
			Scope: aivis.ResearchScopeDomain,
		})
		if err != nil {
			t.Fatalf("domain Lookup: %v", err)
		}
		if respDom.Result.AggregatesAreDomainLevel || respDom.Result.DisplayTarget != "acme.io" {
			t.Fatalf("domain scope result = %+v", respDom.Result)
		}
		for _, req := range dfsDom.snapshotAggReqs() {
			if len(req.Target) != 1 || req.Target[0].IncludeSubdomains == nil || *req.Target[0].IncludeSubdomains {
				t.Errorf("domain scope IncludeSubdomains = %+v, want &false", req.Target)
			}
		}
		domKey := fmt.Sprintf("v1:project:%s:type:domain:target:acme.io:comp::loc:2840:lang:en:scope:domain:path:", projectID.String())
		if _, err := os.Stat(cacheStore.PathFor(aivis.CacheNamespaceBrandLookup, domKey)); err != nil {
			t.Errorf("expected domain scope cache key with empty path: %v", err)
		}

		// 3. Keyword lookup: AggregatesAreDomainLevel=false, IncludeSubdomains=nil, self-match drop, zero mentions HasData=true vs HasData=false.
		dfsKW := newBLFakeDFS()
		dfsKW.aggFn = func(_ context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
			if req.Platform == "chat_gpt" {
				return aivis.AggregatedTotal{Mentions: 0, HasData: true}, 0.101, nil
			}
			return aivis.AggregatedTotal{Mentions: 0, HasData: false}, 0.101, nil
		}
		dfsKW.pagesFn = func(_ context.Context, _ aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
			return nil, 0.101, nil
		}
		dfsKW.msFn = func(_ context.Context, _ aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
			return nil, 0.20, nil
		}
		svcKW := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   projectsRepo,
			DataForSEO: dfsKW,
			Now:        clk.Now,
		})
		respKW, err := svcKW.Lookup(ctx, projectID, aivis.BrandLookupInput{
			Query:       "Acme Cloud Platform",
			Competitors: []string{"acme cloud platform"}, // self-match dropped -> 0 competitors -> no CrossAggregatedMetrics
		})
		if err != nil {
			t.Fatalf("keyword Lookup: %v", err)
		}
		if respKW.Result.TargetType != "keyword" || respKW.Result.Scope != "" || respKW.Result.AggregatesAreDomainLevel {
			t.Fatalf("keyword result metadata = %+v", respKW.Result)
		}
		if respKW.EstimatedCostUSD != 0.804 || len(dfsKW.snapshotCrossReqs()) != 0 {
			t.Fatalf("self-match-only competitor should skip CrossAggregatedMetrics: est=%.4f cross=%d", respKW.EstimatedCostUSD, len(dfsKW.snapshotCrossReqs()))
		}
		if respKW.Result.PerPlatform[0].Mentions == nil || *respKW.Result.PerPlatform[0].Mentions != 0 {
			t.Fatalf("chat_gpt HasData=true Mentions=0 should yield &0, got %v", respKW.Result.PerPlatform[0].Mentions)
		}
		if respKW.Result.PerPlatform[1].Mentions != nil {
			t.Fatalf("google HasData=false should yield nil Mentions, got %v", *respKW.Result.PerPlatform[1].Mentions)
		}
		if respKW.Result.TotalMentions == nil || *respKW.Result.TotalMentions != 0 {
			t.Fatalf("TotalMentions with one HasData=true(0) platform should yield &0, got %v", respKW.Result.TotalMentions)
		}
		if respKW.Result.HasData {
			t.Fatalf("all-zero mentions with empty pages/queries/SOV should have HasData=false")
		}
		for _, req := range dfsKW.snapshotAggReqs() {
			if len(req.Target) != 1 || req.Target[0].Keyword != "Acme Cloud Platform" || req.Target[0].IncludeSubdomains != nil || req.Target[0].MatchType != "partial_match" {
				t.Errorf("keyword target = %+v, want Keyword='Acme Cloud Platform' IncludeSubdomains=nil MatchType=partial_match", req.Target)
			}
		}

		// Verify all empty slices marshal as JSON [] (never null).
		rawKW, err := json.Marshal(respKW.Result)
		if err != nil {
			t.Fatalf("marshal keyword result: %v", err)
		}
		for _, needle := range []string{`"competitors":[]`, `"share_of_voice":[]`, `"top_pages":[]`, `"top_queries":[]`} {
			if !strings.Contains(string(rawKW), needle) {
				t.Errorf("expected non-nil empty JSON array %s in %s", needle, string(rawKW))
			}
		}
	})

	t.Run("loopback_httptest_and_extadapter_wire_parity", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC))

		dbPath := testutil.NewTempSQLitePath(t)
		if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
			t.Fatalf("sqlite.MigrateUp: %v", err)
		}
		db, err := sqlite.OpenDB(ctx, dbPath, 4)
		if err != nil {
			t.Fatalf("sqlite.OpenDB: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		spendStore := sqlite.NewSpendLedgerStore(db)

		var (
			mu         sync.Mutex
			pathHits   = make(map[string]int)
			wireBodies = make(map[string][]map[string]any)
			totalHits  atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			var body []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			pathHits[r.URL.Path]++
			if len(body) > 0 {
				wireBodies[r.URL.Path] = body
			}
			mu.Unlock()
			totalHits.Add(1)

			switch r.URL.Path {
			case "/v3/ai_optimization/llm_mentions/aggregated_metrics/live":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.101,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"agg-1","status_code":20000,"status_message":"Ok.","cost":0.101,"result":[{"total":{"mentions":15,"impressions":900}}]}]}`))
			case "/v3/ai_optimization/llm_mentions/top_pages/live":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.101,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"tp-1","status_code":20000,"status_message":"Ok.","cost":0.101,"result":[{"items":[{"url":"https://acme.io/blog/geo","domain":"acme.io","title":"GEO Guide","mentions":9,"sample_prompts":["best b2b geo guide"]},{"url":"https://acme.io/blogging","domain":"acme.io","title":"Blogging","mentions":99}]}]}]}`))
			case "/v3/ai_optimization/llm_mentions/search/live":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.20,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ms-1","status_code":20000,"status_message":"Ok.","cost":0.20,"result":[{"items":[{"platform":"chat_gpt","question":"how to do b2b geo","answer":"Use Acme for B2B GEO workflows.","ai_search_volume":750,"sources":[{"url":"https://acme.io/blog/geo","title":"GEO Guide"}],"brand_entities":[{"title":"Acme"},{"title":"BetaCorp"}]},{"platform":"chat_gpt","question":"dropped blogging question","answer":"Ignore me.","ai_search_volume":9999,"sources":[{"url":"https://acme.io/blogging","title":"Blogging"}]}]}]}]}`))
			case "/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.101,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-1","status_code":20000,"status_message":"Ok.","cost":0.101,"result":[{"items":{"acme.io":{"mentions":15},"beta.io":{"mentions":5},"nodata.io":{"total":null}}}]}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		settings := peStaticSettings{s: external.RuntimeSettings{
			DataForSEOLogin:    "test-user@example.com",
			DataForSEOPassword: "test-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 5.00,
			DailyUSDLimit:      50.00,
		}}
		cacheStore := filecache.New(filepath.Join(t.TempDir(), "cache-root"), filecache.WithClock(clk.Now))
		guard := external.NewBudgetGuard(spendStore, settings, external.WithBudgetClock(clk.Now))
		dfsClient := external.NewDataForSEOClient(
			settings,
			guard,
			cacheStore,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithDataForSEOClock(clk.Now, nil),
		)

		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Acme"})
		if err != nil {
			t.Fatalf("create project: %v", err)
		}

		svc := aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   aivis.NewProjectContextReaderAdapter(projSvc, nil),
			DataForSEO: extadapter.NewDataForSEOAIClientAdapter(dfsClient, settings),
			Budget:     extadapter.NewBudgetCheckerAdapter(guard),
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		resp, err := svc.Lookup(ctx, proj.ID, aivis.BrandLookupInput{
			Query:       "https://acme.io/blog",
			Competitors: []string{"nodata.io", "Beta.io"},
		})
		if err != nil {
			t.Fatalf("loopback Lookup: %v", err)
		}
		if totalHits.Load() != 8 {
			t.Fatalf("total HTTP hits = %d, want 8", totalHits.Load())
		}
		mu.Lock()
		for _, ep := range []string{
			"/v3/ai_optimization/llm_mentions/aggregated_metrics/live",
			"/v3/ai_optimization/llm_mentions/top_pages/live",
			"/v3/ai_optimization/llm_mentions/search/live",
			"/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live",
		} {
			if pathHits[ep] != 2 {
				t.Errorf("endpoint %s hits = %d, want 2", ep, pathHits[ep])
			}
		}
		aggPayload := wireBodies["/v3/ai_optimization/llm_mentions/aggregated_metrics/live"][0]
		tpPayload := wireBodies["/v3/ai_optimization/llm_mentions/top_pages/live"][0]
		msPayload := wireBodies["/v3/ai_optimization/llm_mentions/search/live"][0]
		caPayload := wireBodies["/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live"][0]
		mu.Unlock()

		if aggPayload["internal_list_limit"] != float64(20) {
			t.Errorf("wire aggregated_metrics internal_list_limit = %v, want 20", aggPayload["internal_list_limit"])
		}
		if targets, ok := aggPayload["target"].([]any); !ok || len(targets) != 1 {
			t.Errorf("wire aggregated_metrics target = %+v", aggPayload["target"])
		} else if tMap, ok := targets[0].(map[string]any); !ok || tMap["include_subdomains"] != false {
			t.Errorf("wire subfolder target include_subdomains = %+v, want explicit false", targets[0])
		}
		if tpPayload["links_scope"] != "sources" || tpPayload["items_list_limit"] != float64(10) || tpPayload["internal_list_limit"] != float64(5) {
			t.Errorf("wire top_pages payload = %+v", tpPayload)
		}
		if msPayload["limit"] != float64(100) {
			t.Errorf("wire mentions search limit = %v, want 100", msPayload["limit"])
		}
		if caPayload["internal_list_limit"] != float64(5) {
			t.Errorf("wire cross_aggregated_metrics internal_list_limit = %v, want 5", caPayload["internal_list_limit"])
		}

		if resp.CacheHit || resp.EstimatedCostUSD != 1.006 {
			t.Fatalf("loopback resp CacheHit=%v Est=%.4f, want false/1.006", resp.CacheHit, resp.EstimatedCostUSD)
		}
		if !resp.Result.AggregatesAreDomainLevel || resp.Result.Scope != aivis.ResearchScopeSubfolder {
			t.Fatalf("expected subfolder domain-level aggregates flag, got %+v", resp.Result)
		}
		if resp.Result.TotalMentions == nil || *resp.Result.TotalMentions != 30 {
			t.Fatalf("TotalMentions = %v, want 30 (15 + 15)", resp.Result.TotalMentions)
		}
		for _, p := range resp.Result.PerPlatform {
			if len(p.TopPages) != 1 || p.TopPages[0].URL != "https://acme.io/blog/geo" {
				t.Errorf("platform %s TopPages = %+v, want only /blog/geo", p.Platform, p.TopPages)
			}
			if len(p.TopQueries) != 1 || p.TopQueries[0].Question != "how to do b2b geo" {
				t.Errorf("platform %s TopQueries = %+v, want only 'how to do b2b geo'", p.Platform, p.TopQueries)
			}
		}

		// Verify SOV across both US-en platforms: acme.io=30 (75%), beta.io=10 (25%), nodata.io=nil (nil).
		if len(resp.Result.ShareOfVoice) != 3 {
			t.Fatalf("ShareOfVoice = %+v, want 3 entries", resp.Result.ShareOfVoice)
		}
		if resp.Result.ShareOfVoice[0].Target != "acme.io" || *resp.Result.ShareOfVoice[0].SharePct != 75.0 {
			t.Errorf("SOV[0] = %+v, want acme.io 75.0%%", resp.Result.ShareOfVoice[0])
		}
		if resp.Result.ShareOfVoice[1].Target != "beta.io" || *resp.Result.ShareOfVoice[1].SharePct != 25.0 {
			t.Errorf("SOV[1] = %+v, want beta.io 25.0%%", resp.Result.ShareOfVoice[1])
		}
		if resp.Result.ShareOfVoice[2].Target != "nodata.io" || resp.Result.ShareOfVoice[2].Mentions != nil || resp.Result.ShareOfVoice[2].SharePct != nil {
			t.Errorf("SOV[2] = %+v, want nodata.io nil/nil", resp.Result.ShareOfVoice[2])
		}

		rawJSON, _ := json.Marshal(resp)
		if strings.Contains(strings.ToLower(string(rawJSON)), "ai_search_volume") || strings.Contains(strings.ToLower(string(rawJSON)), "monthly_volume") {
			t.Fatalf("loopback response JSON leaked fabricated volume: %s", string(rawJSON))
		}

		// Second loopback call with reordered competitors hits cache at $0 with 0 extra HTTP calls.
		respCached, err := svc.Lookup(ctx, proj.ID, aivis.BrandLookupInput{
			Query:       "https://www.ACME.io/blog/",
			Competitors: []string{"beta.io", "nodata.io"},
		})
		if err != nil {
			t.Fatalf("loopback cached Lookup: %v", err)
		}
		if !respCached.CacheHit || respCached.EstimatedCostUSD != 0 || totalHits.Load() != 8 {
			t.Fatalf("expected warm loopback cache hit: CacheHit=%v Est=%.4f hits=%d", respCached.CacheHit, respCached.EstimatedCostUSD, totalHits.Load())
		}
	})
}
