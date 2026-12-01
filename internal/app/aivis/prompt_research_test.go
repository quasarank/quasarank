package aivis_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

// --- Prompt Research test doubles ---

type prFakeDataForSEO struct {
	mu         sync.Mutex
	configured bool
	calls      int
	requests   []aivis.MentionsSearchReq
	items      []aivis.MentionItem
	itemsFn    func(req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error)
	costUSD    float64
	err        error
}

func (f *prFakeDataForSEO) IsConfigured(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configured
}

func (f *prFakeDataForSEO) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	return aivis.TrackingTaskPostResp{}, errors.New("unexpected PostTrackingTasks")
}
func (f *prFakeDataForSEO) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	return aivis.TrackingLiveResp{}, errors.New("unexpected FetchTrackingLive")
}
func (f *prFakeDataForSEO) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	return aivis.TrackingTaskOutcome{}, errors.New("unexpected GetTrackingTaskResult")
}
func (f *prFakeDataForSEO) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	return nil, errors.New("unexpected ListLLMModels")
}
func (f *prFakeDataForSEO) ResolveLatestModelName(context.Context, aivis.ModelSlug) (string, error) {
	return "", errors.New("unexpected ResolveLatestModelName")
}
func (f *prFakeDataForSEO) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	return errors.New("unexpected ValidateModelName")
}
func (f *prFakeDataForSEO) FetchLLMResponse(context.Context, aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	return aivis.LLMResponseResult{}, errors.New("unexpected FetchLLMResponse")
}
func (f *prFakeDataForSEO) MentionsSearch(_ context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.requests = append(f.requests, req)
	if f.itemsFn != nil {
		return f.itemsFn(req)
	}
	if f.err != nil {
		return nil, 0, f.err
	}
	out := make([]aivis.MentionItem, len(f.items))
	copy(out, f.items)
	return out, f.costUSD, nil
}
func (f *prFakeDataForSEO) AggregatedMetrics(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	return aivis.AggregatedTotal{}, 0, errors.New("unexpected AggregatedMetrics")
}
func (f *prFakeDataForSEO) TopPages(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	return nil, 0, errors.New("unexpected TopPages")
}
func (f *prFakeDataForSEO) CrossAggregatedMetrics(context.Context, aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	return nil, 0, errors.New("unexpected CrossAggregatedMetrics")
}

type prFakeLLM struct {
	mu               sync.Mutex
	configured       bool
	calls            int
	lastProjectID    uuid.UUID
	lastSystemPrompt string
	lastUserPrompt   string
	lastMaxTokens    int
	relevantIDs      []int
	costUSD          float64
	err              error
}

func (f *prFakeLLM) IsConfigured(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configured
}

func (f *prFakeLLM) FilterRelevantQuestionIDs(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) ([]int, float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastProjectID, _ = aivis.ProjectIDFromContext(ctx)
	f.lastSystemPrompt = systemPrompt
	f.lastUserPrompt = userPrompt
	f.lastMaxTokens = maxTokens
	if f.err != nil {
		return nil, 0, f.err
	}
	out := make([]int, len(f.relevantIDs))
	copy(out, f.relevantIDs)
	return out, f.costUSD, nil
}

func (f *prFakeLLM) GenerateTopicPrompts(context.Context, string, string, int) (aivis.GeneratedTopic, float64, error) {
	return aivis.GeneratedTopic{}, 0, errors.New("unexpected GenerateTopicPrompts")
}

type prFakeBudget struct {
	mu      sync.Mutex
	calls   int
	lastEst float64
	lastMax *float64
	err     error
}

func (f *prFakeBudget) CheckBudget(_ context.Context, _ uuid.UUID, estimatedUpperBoundUSD float64, callerMaxCostUSD *float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastEst = estimatedUpperBoundUSD
	if callerMaxCostUSD != nil {
		v := *callerMaxCostUSD
		f.lastMax = &v
	} else {
		f.lastMax = nil
	}
	return f.err
}

type prFakeResearcher struct {
	mu          sync.Mutex
	calls       int
	lastWebsite string
	lastOpts    aivis.WebsiteResearchOptions
	draft       aivis.WebsiteResearchDraft
	err         error
}

func (f *prFakeResearcher) Research(_ context.Context, _ uuid.UUID, website string, opts aivis.WebsiteResearchOptions) (aivis.WebsiteResearchDraft, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastWebsite = website
	f.lastOpts = opts
	if f.err != nil {
		return aivis.WebsiteResearchDraft{}, f.err
	}
	return f.draft, nil
}

type prSpyProjectReader struct {
	base         aivis.ProjectContextReader
	replaceCalls atomic.Int32
}

func (s *prSpyProjectReader) GetProject(ctx context.Context, projectID uuid.UUID) (aivis.ProjectMeta, error) {
	return s.base.GetProject(ctx, projectID)
}
func (s *prSpyProjectReader) ListSections(ctx context.Context, projectID uuid.UUID) ([]aivis.ProjectSection, error) {
	return s.base.ListSections(ctx, projectID)
}
func (s *prSpyProjectReader) ListCompetitors(ctx context.Context, projectID uuid.UUID) ([]aivis.ProjectCompetitor, error) {
	return s.base.ListCompetitors(ctx, projectID)
}
func (s *prSpyProjectReader) GetBusinessOverview(ctx context.Context, projectID uuid.UUID) (string, error) {
	return s.base.GetBusinessOverview(ctx, projectID)
}
func (s *prSpyProjectReader) ListResearchKeywords(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	return s.base.ListResearchKeywords(ctx, projectID)
}
func (s *prSpyProjectReader) ReplaceResearchKeywords(ctx context.Context, projectID uuid.UUID, keywords []string) error {
	s.replaceCalls.Add(1)
	return s.base.ReplaceResearchKeywords(ctx, projectID, keywords)
}

func assertNoFabricatedVolumeJSON(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	s := string(raw)
	for _, banned := range []string{`"ai_search_volume"`, `"monthly_volume"`, `"volume"`, `"aiSearchVolume"`, `"monthlyVolume"`} {
		if strings.Contains(s, banned) {
			t.Fatalf("serialized JSON leaked banned volume key %s: %s", banned, s)
		}
	}
}

func TestMergeKeyAndMergeNearDuplicates(t *testing.T) {
	// 1. MergeKey exact 6-step normalization, year stripping, punctuation stripping, plural rules, stopwords.
	cases := []struct {
		in   string
		want string
	}{
		{in: "best CRM in 2025", want: "best crm"},
		{in: "the best CRMs for 2026", want: "best crm"},
		{in: "\uFF22\uFF45\uFF53\uFF54  \u2003 CRMs - 2026?", want: "best crm"},
		{in: "a top 1999 tools guide", want: "top tool guide"},
		{in: "best aws and ios access business class tools", want: "best aws and ios access business class tool"},
		{in: "any an a the platforms", want: "platform"},
		{in: "enterprise café analytics 20250", want: "enterprise café analytic 20250"},
		{in: "   ", want: ""},
	}
	for _, tc := range cases {
		if got := aivis.MergeKey(tc.in); got != tc.want {
			t.Errorf("MergeKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Verify exact near-duplicate pair shares MergeKey "best crm".
	if k1, k2 := aivis.MergeKey("best CRM in 2025"), aivis.MergeKey("the best CRMs for 2026"); k1 != "best crm" || k2 != "best crm" {
		t.Fatalf("near-duplicate pair keys = (%q, %q), want (\"best crm\", \"best crm\")", k1, k2)
	}

	// 2. CapitalizeFirstRune Unicode safety.
	capCases := []struct{ in, want string }{
		{"", ""},
		{"best CRM", "Best CRM"},
		{"Already Upper", "Already Upper"},
		{"über analytics", "Über analytics"},
		{"2026 guide", "2026 guide"},
	}
	for _, tc := range capCases {
		if got := aivis.CapitalizeFirstRune(tc.in); got != tc.want {
			t.Errorf("CapitalizeFirstRune(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 3. Empty input returns non-nil empty slice.
	empty := aivis.MergeNearDuplicates(nil, domain.AIVisibilityBrandSpec{}, nil)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("MergeNearDuplicates(nil) = %#v, want non-nil empty slice", empty)
	}

	// 4. Full MergeNearDuplicates ranking, tie-break, variants, source filtering, own tagging, brand mention, tracked.
	ownBrand := domain.AIVisibilityBrandSpec{
		Name:     "Acme",
		Domain:   "acme.io",
		Aliases:  []string{"AcmeCRM"},
		IsTarget: true,
	}
	trackedNorms := map[string]struct{}{
		aivis.NormalizeSuggestion("the best CRMs for 2026"): {},
	}
	items := []aivis.NearDuplicateInput{
		{
			Question: "the best CRMs for 2026",
			Answer:   "AcmeCRM is widely recommended for mid-market B2B SaaS sales teams.",
			Volume:   500,
			Sources: []aivis.RawCitation{
				{URL: "https://docs.acme.io/crm-guide?utm_source=test#top", Title: strPtr("Acme CRM Guide")},
				{URL: "https://rival.example.com/compare", Title: strPtr("Rival Comparison")},
			},
		},
		{
			Question: "best CRM in 2025",
			Answer:   "Several enterprise CRM suites dominate B2B workflows.",
			Volume:   900,
			Sources: []aivis.RawCitation{
				{URL: "javascript:alert(1)", Title: strPtr("XSS")},
				{URL: "ftp://files.example.com/crm.pdf", Title: strPtr("FTP")},
				{URL: "https://www.google.com/url?q=https://acme.io", Title: strPtr("Google Wrapper")},
				{URL: "https://vertexaisearch.cloud.google.com/grounding-api-redirect/abc", Title: strPtr("Vertex Wrapper")},
				{URL: "https://rival.example.com/compare#section", Title: nil},
				{URL: "https://acme.io.evil.example/fake", Title: strPtr("Lookalike")},
			},
		},
		{
			// Exact same volume (400) tie-break test: "alpha revops tool" < "zeta revops tool".
			Question: "zeta revops tool",
			Answer:   "Generic revenue operations answer with no target brand.",
			Volume:   400,
			Sources: []aivis.RawCitation{
				{URL: "https://revops.example.com/overview", Title: strPtr("RevOps Overview")},
			},
		},
		{
			Question: "alpha revops tool",
			Answer:   "Generic pipeline tooling answer.",
			Volume:   400,
			Sources: []aivis.RawCitation{
				{URL: "https://pipeline.example.com/guide", Title: strPtr("Pipeline Guide")},
			},
		},
		{
			// Tie-break inside the SAME MergeKey group: same volume 300 -> "b2b billing tool" < "the b2b billing tools".
			Question: "the b2b billing tools",
			Answer:   "Billing platforms for SaaS.",
			Volume:   300,
		},
		{
			Question: "b2b billing tool",
			Answer:   "Billing platforms for SaaS.",
			Volume:   300,
		},
	}

	// Snapshot original slice order to confirm caller input is not mutated.
	origFirst := items[0].Question
	merged := aivis.MergeNearDuplicates(items, ownBrand, trackedNorms)
	if items[0].Question != origFirst {
		t.Fatalf("MergeNearDuplicates mutated caller slice: items[0].Question = %q, want %q", items[0].Question, origFirst)
	}

	if len(merged) != 4 {
		t.Fatalf("len(merged) = %d, want 4 (%+v)", len(merged), merged)
	}

	// Group 0: "best CRM in 2025" (vol 900) leads over "the best CRMs for 2026" (vol 500).
	g0 := merged[0]
	if g0.Text != "Best CRM in 2025" {
		t.Fatalf("g0.Text = %q, want %q", g0.Text, "Best CRM in 2025")
	}
	if !slices.Equal(g0.Variants, []string{"The best CRMs for 2026"}) {
		t.Fatalf("g0.Variants = %v, want [The best CRMs for 2026]", g0.Variants)
	}
	if !g0.OwnDomainCited {
		t.Fatal("g0.OwnDomainCited = false, want true (variant cited docs.acme.io)")
	}
	if !g0.BrandMentioned {
		t.Fatal("g0.BrandMentioned = false, want true (variant mentioned AcmeCRM)")
	}
	if !g0.Tracked {
		t.Fatal("g0.Tracked = false, want true (merged variant matched trackedNorms)")
	}

	// Verify filtered sources: rival.example.com/compare (deduped + title backfilled), acme.io.evil.example (own=false), docs.acme.io/crm-guide (own=true).
	if len(g0.Sources) != 3 {
		t.Fatalf("len(g0.Sources) = %d (%+v), want 3 safe non-google deduplicated sources", len(g0.Sources), g0.Sources)
	}
	if g0.Sources[0].URL != "https://rival.example.com/compare" || g0.Sources[0].Own || g0.Sources[0].Title == nil || *g0.Sources[0].Title != "Rival Comparison" {
		t.Fatalf("g0.Sources[0] = %+v, want rival.example.com/compare with backfilled title and Own=false", g0.Sources[0])
	}
	if g0.Sources[1].Domain != "acme.io.evil.example" || g0.Sources[1].Own {
		t.Fatalf("g0.Sources[1] = %+v, want lookalike domain with Own=false", g0.Sources[1])
	}
	if g0.Sources[2].URL != "https://docs.acme.io/crm-guide" || g0.Sources[2].Domain != "docs.acme.io" || !g0.Sources[2].Own {
		t.Fatalf("g0.Sources[2] = %+v, want docs.acme.io/crm-guide with Own=true", g0.Sources[2])
	}

	// Groups 1 & 2: equal volume 400 tie-broken by question ASC ("Alpha..." before "Zeta...").
	if merged[1].Text != "Alpha revops tool" || merged[2].Text != "Zeta revops tool" {
		t.Fatalf("tie-break order = [%q, %q], want [Alpha revops tool, Zeta revops tool]", merged[1].Text, merged[2].Text)
	}
	if merged[1].OwnDomainCited || merged[1].BrandMentioned || merged[1].Tracked {
		t.Fatalf("merged[1] unexpected true flags: %+v", merged[1])
	}

	// Group 3: tie-break within same MergeKey group ("B2b billing tool" before "The b2b billing tools").
	if merged[3].Text != "B2b billing tool" || !slices.Equal(merged[3].Variants, []string{"The b2b billing tools"}) {
		t.Fatalf("merged[3] = %+v, want representative B2b billing tool and variant The b2b billing tools", merged[3])
	}

	// Strict zero fabricated volume JSON guard.
	assertNoFabricatedVolumeJSON(t, merged)
}

func TestPromptResearch_OverviewInvalidatesStage2AndSemanticFallbackDegrades(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()

		// Create project named literal "Default" with nil BrandName to verify "Default" is omitted from Stage-2 user prompt.
		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Default",
			Domain:          strPtr("acme-saas.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})

		// Seed >3500 multi-byte UTF-8 rune overview to verify 3500-rune truncation.
		longOverview := strings.Repeat("é", 3600) + " TAIL-SHOULD-BE-TRUNCATED"
		secOverview := projctx.SectionBusinessOverview
		if _, err := h.ctxSvc.Update(ctx, proj.ID, []projctx.PatchOp{{
			Op:      projctx.OpSetSection,
			Section: &secOverview,
			Content: &longOverview,
		}}, projctx.AuthorUser); err != nil {
			t.Fatalf("seed business_overview: %v", err)
		}

		// Seed a tracker with one active prompt matching a merged variant so Tracked=true is verified end-to-end.
		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			DataForSEO: &fakeDataForSEOAIClient{configured: true},
			Now:        h.clock.Now,
		})
		if _, err := cfgSvc.PrepareAndWriteSeededTracker(ctx, aivis.ProjectMeta{
			ID:              proj.ID,
			Name:            proj.Name,
			Domain:          proj.Domain,
			DefaultCountry:  proj.DefaultCountry,
			LocationCode:    proj.LocationCode,
			DefaultLanguage: proj.DefaultLanguage,
		}, []aivis.SeededTopic{
			{Name: "B2B CRM", Prompts: []string{"the best CRMs for 2026"}},
		}); err != nil {
			t.Fatalf("seed tracker: %v", err)
		}

		longAnswer := strings.Repeat("ü", 350) + " ANSWER-TAIL"
		dfs := &prFakeDataForSEO{
			configured: true,
			costUSD:    0.15,
			items: []aivis.MentionItem{
				{
					Platform:       "chat_gpt",
					Question:       "best CRM in 2025",
					Answer:         longAnswer,
					AISearchVolume: 800,
					Sources: []aivis.RawCitation{
						{URL: "https://acme-saas.example.com/crm?utm_medium=ai", Title: strPtr("Acme CRM")},
						{URL: "https://www.google.com/url?q=https://acme-saas.example.com", Title: strPtr("Redirect")},
					},
				},
				{
					Platform:       "chat_gpt",
					Question:       "the best CRMs for 2026",
					Answer:         "Compare top B2B CRM suites including acme-saas.example.com for enterprise teams.",
					AISearchVolume: 600,
				},
				{
					Platform:       "chat_gpt",
					Question:       "unrelated consumer query",
					Answer:         "Irrelevant answer.",
					AISearchVolume: 1200,
				},
			},
		}
		llm := &prFakeLLM{
			configured:  true,
			relevantIDs: []int{0, 1, 99, -1, 0}, // includes out-of-range and duplicate IDs to verify safe handling
			costUSD:     0.01,
		}
		budget := &prFakeBudget{}
		cache := filecache.New(t.TempDir(), filecache.WithClock(h.clock.Now))

		// Default stub registry (StatusNotConfigured).
		defaultReg, err := provider.NewRegistry(config.APISwapConfig{}, provider.LocalImplementations{})
		if err != nil {
			t.Fatalf("NewRegistry(default): %v", err)
		}

		pr := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			Config:     cfgSvc,
			DataForSEO: dfs,
			LLM:        llm,
			Budget:     budget,
			Cache:      cache,
			Registry:   defaultReg,
			Now:        h.clock.Now,
		})

		// 1. Cold call (<= 3 words -> "partial_match").
		res1, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "  B2B   CRM "})
		if err != nil {
			t.Fatalf("cold ResearchPrompts: %v", err)
		}
		if dfs.calls != 1 || llm.calls != 1 {
			t.Fatalf("cold calls = (dfs=%d, llm=%d), want (1, 1)", dfs.calls, llm.calls)
		}
		if res1.Keyword != "b2b crm" {
			t.Fatalf("res1.Keyword = %q, want %q", res1.Keyword, "b2b crm")
		}
		if res1.CacheHit.Stage1 || res1.CacheHit.Stage2 {
			t.Fatalf("cold CacheHit = %+v, want {false, false}", res1.CacheHit)
		}
		if res1.EstimatedCostUSD != 0.22 {
			t.Fatalf("cold EstimatedCostUSD = %v, want 0.22", res1.EstimatedCostUSD)
		}
		if res1.Meta.Degraded || len(res1.SemanticTopics) != 0 {
			t.Fatalf("stub registry should skip silently: meta=%+v topics=%v", res1.Meta, res1.SemanticTopics)
		}

		// Verify Stage-1 request parameters.
		req0 := dfs.requests[0]
		if req0.Platform != "chat_gpt" || req0.LocationCode != 2840 || req0.LanguageCode != "en" || req0.Limit != 100 {
			t.Fatalf("unexpected Stage-1 req: %+v", req0)
		}
		if !slices.Equal(req0.OrderBy, []string{"ai_search_volume,desc"}) {
			t.Fatalf("Stage-1 OrderBy = %v, want [ai_search_volume,desc]", req0.OrderBy)
		}
		if len(req0.Target) != 1 || req0.Target[0].Keyword != "b2b crm" || req0.Target[0].MatchType != "partial_match" || !slices.Equal(req0.Target[0].SearchScope, []string{"question", "answer"}) {
			t.Fatalf("unexpected Stage-1 Target: %+v", req0.Target)
		}

		// Verify Stage-2 LLM call arguments: maxTokens=4000, project context attached, "Default" omitted, 3500/300 rune truncation.
		if llm.lastMaxTokens != 4000 {
			t.Fatalf("LLM maxTokens = %d, want 4000", llm.lastMaxTokens)
		}
		if llm.lastProjectID != proj.ID {
			t.Fatalf("LLM context projectID = %s, want %s", llm.lastProjectID, proj.ID)
		}
		if strings.Contains(llm.lastUserPrompt, "Default") {
			t.Fatalf("Stage-2 user prompt must omit literal \"Default\" brand label: %s", llm.lastUserPrompt)
		}
		if strings.Contains(llm.lastUserPrompt, "TAIL-SHOULD-BE-TRUNCATED") || strings.Contains(llm.lastUserPrompt, "ANSWER-TAIL") {
			t.Fatalf("Stage-2 user prompt failed to truncate overview/answer: %s", llm.lastUserPrompt)
		}
		var stage2Decoded struct {
			Business struct {
				Name     string `json:"name"`
				Domain   string `json:"domain"`
				Overview string `json:"overview"`
			} `json:"business"`
			Keyword   string `json:"keyword"`
			Questions []struct {
				ID       int    `json:"id"`
				Question string `json:"question"`
				Answer   string `json:"answer"`
			} `json:"questions"`
		}
		if err := json.Unmarshal([]byte(llm.lastUserPrompt), &stage2Decoded); err != nil {
			t.Fatalf("unmarshal Stage-2 userPrompt JSON: %v", err)
		}
		if stage2Decoded.Business.Name != "" {
			t.Fatalf("Stage-2 business.name = %q, want empty for Default project", stage2Decoded.Business.Name)
		}
		if utf8.RuneCountInString(stage2Decoded.Business.Overview) != 3500 {
			t.Fatalf("Stage-2 overview runes = %d, want 3500", utf8.RuneCountInString(stage2Decoded.Business.Overview))
		}
		if len(stage2Decoded.Questions) != 3 || utf8.RuneCountInString(stage2Decoded.Questions[0].Answer) != 300 {
			t.Fatalf("Stage-2 question[0] answer runes = %d, want 300", utf8.RuneCountInString(stage2Decoded.Questions[0].Answer))
		}

		// Verify merged output: 1 collapsed group with tracked=true, own_domain_cited=true, brand_mentioned=true.
		if len(res1.Prompts) != 1 || res1.Prompts[0].Text != "Best CRM in 2025" || !res1.Prompts[0].Tracked || !res1.Prompts[0].OwnDomainCited || !res1.Prompts[0].BrandMentioned {
			t.Fatalf("unexpected res1.Prompts: %+v", res1.Prompts)
		}
		assertNoFabricatedVolumeJSON(t, res1)

		// Verify >= 4 word keyword uses "word_match" and non-Default BrandName is included in Stage-2 payload.
		if _, err := h.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			BrandName: projects.OptionalStringValue("Acme Cloud"),
		}); err != nil {
			t.Fatalf("set BrandName: %v", err)
		}
		if _, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "enterprise b2b crm software"}); err != nil {
			t.Fatalf("4-word ResearchPrompts: %v", err)
		}
		if gotMT := dfs.requests[len(dfs.requests)-1].Target[0].MatchType; gotMT != "word_match" {
			t.Fatalf("4-word keyword match_type = %q, want %q", gotMT, "word_match")
		}
		if !strings.Contains(llm.lastUserPrompt, `"name":"Acme Cloud"`) {
			t.Fatalf("Stage-2 user prompt should include non-Default BrandName, got: %s", llm.lastUserPrompt)
		}
		if _, err := h.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			BrandName: projects.OptionalStringNull(),
		}); err != nil {
			t.Fatalf("clear BrandName: %v", err)
		}
		dfsAfterWarm := dfs.calls
		llmAfterWarm := llm.calls

		// 2. Second identical call within 24h: 0 DFS calls, 0 LLM calls, cache_hit={true, true}.
		h.clock.Advance(2 * time.Hour)
		res2, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "b2b crm"})
		if err != nil {
			t.Fatalf("warm ResearchPrompts: %v", err)
		}
		if dfs.calls != dfsAfterWarm || llm.calls != llmAfterWarm {
			t.Fatalf("warm call made unexpected external calls: dfs=%d->%d llm=%d->%d", dfsAfterWarm, dfs.calls, llmAfterWarm, llm.calls)
		}
		if !res2.CacheHit.Stage1 || !res2.CacheHit.Stage2 || res2.EstimatedCostUSD != 0 {
			t.Fatalf("warm CacheHit/Cost = (%+v, %v), want ({true, true}, 0)", res2.CacheHit, res2.EstimatedCostUSD)
		}

		// 3. Modify business_overview: 0 DFS calls (Stage-1 reused at $0!), 1 LLM call (overview_sha256 changed), cache_hit={true, false}.
		updatedOverview := "Acme builds B2B SaaS revenue operations and CRM automation."
		if _, err := h.ctxSvc.Update(ctx, proj.ID, []projctx.PatchOp{{
			Op:      projctx.OpSetSection,
			Section: &secOverview,
			Content: &updatedOverview,
		}}, projctx.AuthorUser); err != nil {
			t.Fatalf("update business_overview: %v", err)
		}

		// EstimateOnly right after overview change sees Stage-1 warm, Stage-2 cold -> $0.02, 0 calls.
		estStage2Only, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{
			Keyword:      "b2b crm",
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly after overview edit: %v", err)
		}
		if !estStage2Only.CacheHit.Stage1 || estStage2Only.CacheHit.Stage2 || estStage2Only.EstimatedCostUSD != 0.02 {
			t.Fatalf("EstimateOnly stage2-only = %+v, want stage1=true stage2=false cost=0.02", estStage2Only)
		}
		if dfs.calls != dfsAfterWarm || llm.calls != llmAfterWarm {
			t.Fatal("EstimateOnly made unexpected external calls")
		}

		res3, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "b2b crm"})
		if err != nil {
			t.Fatalf("post-overview-edit ResearchPrompts: %v", err)
		}
		if dfs.calls != dfsAfterWarm {
			t.Fatalf("overview edit must reuse Stage-1 at $0: dfs calls = %d, want %d", dfs.calls, dfsAfterWarm)
		}
		if llm.calls != llmAfterWarm+1 {
			t.Fatalf("overview edit must invoke Stage-2 LLM once: llm calls = %d, want %d", llm.calls, llmAfterWarm+1)
		}
		if !res3.CacheHit.Stage1 || res3.CacheHit.Stage2 || res3.EstimatedCostUSD != 0.02 {
			t.Fatalf("post-overview-edit result = (hit=%+v, cost=%v), want ({true, false}, 0.02)", res3.CacheHit, res3.EstimatedCostUSD)
		}

		// 4. Advance fakeclock past 24h: both stages expire.
		dfsBeforeExpiry := dfs.calls
		llmBeforeExpiry := llm.calls
		h.clock.Advance(24*time.Hour + time.Minute)
		res4, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "b2b crm"})
		if err != nil {
			t.Fatalf("post-TTL ResearchPrompts: %v", err)
		}
		if dfs.calls != dfsBeforeExpiry+1 || llm.calls != llmBeforeExpiry+1 {
			t.Fatalf("post-TTL calls = (dfs=%d, llm=%d), want (%d, %d)", dfs.calls, llm.calls, dfsBeforeExpiry+1, llmBeforeExpiry+1)
		}
		if res4.CacheHit.Stage1 || res4.CacheHit.Stage2 {
			t.Fatalf("post-TTL CacheHit = %+v, want {false, false}", res4.CacheHit)
		}

		// 5. Configure content.semantic_processor remote_api loopback stub returning Keywords: ["revops"] + CleanedDocuments.
		var (
			failSemantic atomic.Bool
			semCalls     atomic.Int32
			gotTopics    []string
			gotDocCount  int
			semMu        sync.Mutex
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, rErr := io.ReadAll(r.Body)
			if rErr != nil {
				http.Error(w, "read error", http.StatusInternalServerError)
				return
			}
			var env struct {
				RequestID  string                        `json:"request_id"`
				Capability string                        `json:"capability"`
				Payload    domain.SemanticProcessPayload `json:"payload"`
			}
			if uErr := json.Unmarshal(body, &env); uErr != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			semCalls.Add(1)
			semMu.Lock()
			gotTopics = slices.Clone(env.Payload.Topics)
			gotDocCount = len(env.Payload.Documents)
			semMu.Unlock()
			if failSemantic.Load() {
				http.Error(w, "semantic remote error", http.StatusInternalServerError)
				return
			}
			cleanedDocs := make([]string, len(env.Payload.Documents))
			for i := range env.Payload.Documents {
				cleanedDocs[i] = fmt.Sprintf("cleaned-semantic-doc-%d", i)
			}
			resp := map[string]any{
				"request_id":     env.RequestID,
				"status":         domain.StatusOK,
				"capability":     domain.CapContentSemanticProcessor,
				"schema_version": domain.SchemaVersionV1,
				"result": domain.SemanticProcessResult{
					CleanedDocuments: cleanedDocs,
					Keywords:         []string{"revops", "RevOps", "pipeline analytics"},
				},
				"meta": domain.CapabilityMeta{
					ProviderVersion: "sem-remote-1.0",
					LatencyMS:       12,
					Degraded:        false,
				},
				"error": nil,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		}))
		t.Cleanup(srv.Close)

		regRemoteOK, err := provider.NewRegistry(
			config.APISwapConfig{
				BaseURL:        srv.URL,
				APIKey:         "test-semantic-key",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
				},
			},
			provider.LocalImplementations{},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(remote ok): %v", err)
		}

		prRemoteOK := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			Config:     cfgSvc,
			DataForSEO: dfs,
			LLM:        llm,
			Budget:     budget,
			Cache:      cache,
			Registry:   regRemoteOK,
			Now:        h.clock.Now,
		})
		res5, err := prRemoteOK.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "b2b crm"})
		if err != nil {
			t.Fatalf("remote semantic ResearchPrompts: %v", err)
		}
		if semCalls.Load() != 1 {
			t.Fatalf("semantic calls = %d, want 1", semCalls.Load())
		}
		semMu.Lock()
		if !slices.Equal(gotTopics, []string{"b2b crm"}) || gotDocCount != 3 {
			semMu.Unlock()
			t.Fatalf("semantic payload = (topics=%v, docs=%d), want ([b2b crm], 3)", gotTopics, gotDocCount)
		}
		semMu.Unlock()
		if !slices.Equal(res5.SemanticTopics, []string{"revops", "pipeline analytics"}) {
			t.Fatalf("res5.SemanticTopics = %v, want [revops pipeline analytics]", res5.SemanticTopics)
		}
		if res5.Meta.Degraded || res5.Meta.ProviderVersion != "sem-remote-1.0" {
			t.Fatalf("res5.Meta = %+v, want degraded=false provider_version=sem-remote-1.0", res5.Meta)
		}
		if !strings.Contains(llm.lastUserPrompt, "cleaned-semantic-doc-0") {
			t.Fatalf("expected CleanedDocuments to feed Stage-2 LLM payload, got: %s", llm.lastUserPrompt)
		}
		assertNoFabricatedVolumeJSON(t, res5)

		// 6. Configure content.semantic_processor remote_api + fallback_local against failing loopback server
		//    (no local SemanticProcessor -> ErrLocalFallbackUnavailable): succeeds with Meta.Degraded == true.
		failSemantic.Store(true)
		regFallback, err := provider.NewRegistry(
			config.APISwapConfig{
				BaseURL:        srv.URL,
				APIKey:         "test-semantic-key",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFallbackLocal,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
				},
			},
			provider.LocalImplementations{},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(fallback_local): %v", err)
		}
		prFallback := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			Config:     cfgSvc,
			DataForSEO: dfs,
			LLM:        llm,
			Budget:     budget,
			Cache:      cache,
			Registry:   regFallback,
			Now:        h.clock.Now,
		})
		res6, err := prFallback.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "b2b crm"})
		if err != nil {
			t.Fatalf("fallback_local semantic ResearchPrompts failed: %v", err)
		}
		if !res6.Meta.Degraded {
			t.Fatal("expected res6.Meta.Degraded == true on ErrLocalFallbackUnavailable")
		}
		if len(res6.Prompts) != 1 || res6.Prompts[0].Text != "Best CRM in 2025" {
			t.Fatalf("expected filtered prompts to return cleanly under degraded fallback, got %+v", res6.Prompts)
		}
		assertNoFabricatedVolumeJSON(t, res6)

		// 7. fail_closed against failing loopback server propagates remote error cleanly.
		if _, err := prRemoteOK.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "b2b crm"}); !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Fatalf("fail_closed semantic error = %v, want domain.ErrRemoteUnavailable", err)
		}

		// 8. Empty Stage-1 recall short-circuits Stage-2 LLM at $0 LLM cost.
		dfsEmpty := &prFakeDataForSEO{configured: true, items: []aivis.MentionItem{}}
		llmZero := &prFakeLLM{configured: true, relevantIDs: []int{0}}
		prEmpty := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			Config:     cfgSvc,
			DataForSEO: dfsEmpty,
			LLM:        llmZero,
			Cache:      filecache.New(t.TempDir(), filecache.WithClock(h.clock.Now)),
			Now:        h.clock.Now,
		})
		resEmpty, err := prEmpty.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "niche empty keyword"})
		if err != nil {
			t.Fatalf("empty Stage-1 ResearchPrompts: %v", err)
		}
		if llmZero.calls != 0 {
			t.Fatalf("empty Stage-1 must short-circuit Stage-2 LLM, got %d LLM calls", llmZero.calls)
		}
		if resEmpty.Prompts == nil || len(resEmpty.Prompts) != 0 {
			t.Fatalf("empty Stage-1 Prompts = %#v, want non-nil empty slice", resEmpty.Prompts)
		}
	})
}

func TestPromptResearch_UpdateKeywordsPrependAtCapAndSetupWithSavedKeywordsNoTracker(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Acme B2B SaaS",
			Domain:          strPtr("acme-saas.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})

		baseReader := aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc)
		spyReader := &prSpyProjectReader{base: baseReader}
		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   baseReader,
			DataForSEO: &fakeDataForSEOAIClient{configured: true},
			Schedules:  aivis.NewScheduleSyncerAdapterWithClock(h.jobsRepo, h.clock.Now),
			Jobs:       h.jobsEng,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})
		researcher := &prFakeResearcher{}

		pr := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   spyReader,
			Config:     cfgSvc,
			Researcher: researcher,
			Now:        h.clock.Now,
		})

		// Seed saved keywords with NFKC/whitespace variants and an active tracker with General + active topic.
		if err := baseReader.ReplaceResearchKeywords(ctx, proj.ID, []string{"\uFF23\uFF32\uFF2D  \u2003 Tools", "pipeline analytics"}); err != nil {
			t.Fatalf("seed saved keywords: %v", err)
		}
		if _, err := cfgSvc.PrepareAndWriteSeededTracker(ctx, aivis.ProjectMeta{
			ID:              proj.ID,
			Name:            proj.Name,
			Domain:          proj.Domain,
			DefaultCountry:  proj.DefaultCountry,
			LocationCode:    proj.LocationCode,
			DefaultLanguage: proj.DefaultLanguage,
		}, []aivis.SeededTopic{
			{Name: "General", Prompts: []string{"General question"}},
			{Name: "CRM Tools", Prompts: []string{"CRM question"}},
			{Name: "\uFF32\uFF45\uFF56\uFF2F\uFF50\uFF53  Suite", Prompts: []string{"RevOps question"}},
		}); err != nil {
			t.Fatalf("seed tracker: %v", err)
		}

		// 1. Empty add & remove: zero DB writes (replaceCalls == 0), returns NFKC-normalized union(savedFirst, trackedTopics).
		readRes, err := pr.UpdateResearchKeywords(ctx, proj.ID, nil, nil)
		if err != nil {
			t.Fatalf("empty UpdateResearchKeywords: %v", err)
		}
		if spyReader.replaceCalls.Load() != 0 {
			t.Fatalf("empty UpdateResearchKeywords made %d DB writes, want 0", spyReader.replaceCalls.Load())
		}
		if !slices.Equal(readRes.Keywords, []string{"crm tools", "pipeline analytics", "revops suite"}) {
			t.Fatalf("readRes.Keywords = %v, want [crm tools pipeline analytics revops suite]", readRes.Keywords)
		}
		if !slices.Equal(readRes.TrackedTopics, []string{"crm tools", "revops suite"}) {
			t.Fatalf("readRes.TrackedTopics = %v, want [crm tools revops suite]", readRes.TrackedTopics)
		}

		// Validation checks on add/remove.
		tooMany := make([]string, aivis.MaxResearchKeywords+1)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("kw-%d", i)
		}
		if _, err := pr.UpdateResearchKeywords(ctx, proj.ID, tooMany, nil); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("len(add)>100 err = %v, want ErrValidation", err)
		}
		if _, err := pr.UpdateResearchKeywords(ctx, proj.ID, nil, tooMany); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("len(remove)>100 err = %v, want ErrValidation", err)
		}
		if _, err := pr.UpdateResearchKeywords(ctx, proj.ID, []string{"   "}, nil); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("blank add entry err = %v, want ErrValidation", err)
		}
		if _, err := pr.UpdateResearchKeywords(ctx, proj.ID, []string{strings.Repeat("a", aivis.MaxResearchKeywordRunes+1)}, nil); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf(">100 rune add entry err = %v, want ErrValidation", err)
		}

		// 2. Cap-100 prepend & eviction on a tracker-free project so union == saved keywords cleanly.
		capProj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Cap Test SaaS",
			Domain:          strPtr("cap-saas.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		hundred := make([]string, aivis.MaxResearchKeywords)
		for i := 0; i < aivis.MaxResearchKeywords; i++ {
			hundred[i] = fmt.Sprintf("kw-%03d", i+1)
		}
		if err := baseReader.ReplaceResearchKeywords(ctx, capProj.ID, hundred); err != nil {
			t.Fatalf("seed 100 keywords: %v", err)
		}

		// 2a. Prepend existing KW-100 + brand new (no remove -> 101 -> kw-099 evicted).
		capResA, err := pr.UpdateResearchKeywords(ctx, capProj.ID, []string{"KW-100", "brand new"}, nil)
		if err != nil {
			t.Fatalf("UpdateResearchKeywords cap A: %v", err)
		}
		if len(capResA.Keywords) != aivis.MaxResearchKeywords {
			t.Fatalf("len(capResA.Keywords) = %d, want 100", len(capResA.Keywords))
		}
		if capResA.Keywords[0] != "kw-100" || capResA.Keywords[1] != "brand new" {
			t.Fatalf("capResA top = [%q, %q], want [kw-100, brand new]", capResA.Keywords[0], capResA.Keywords[1])
		}
		if slices.Contains(capResA.Keywords, "kw-099") {
			t.Fatal("expected kw-099 to be evicted at cap 100 when prepending brand new")
		}

		// 2b. Re-seed 100 keywords; remove kw-002 while moving KW-100 to front and prepending 2 new -> kw-002 removed & kw-099 evicted.
		if err := baseReader.ReplaceResearchKeywords(ctx, capProj.ID, hundred); err != nil {
			t.Fatalf("re-seed 100 keywords: %v", err)
		}
		capResB, err := pr.UpdateResearchKeywords(ctx, capProj.ID, []string{"KW-100", "brand new", "revops tool"}, []string{"kw-002"})
		if err != nil {
			t.Fatalf("UpdateResearchKeywords cap B: %v", err)
		}
		if len(capResB.Keywords) != aivis.MaxResearchKeywords {
			t.Fatalf("len(capResB.Keywords) = %d, want 100", len(capResB.Keywords))
		}
		if capResB.Keywords[0] != "kw-100" || capResB.Keywords[1] != "brand new" || capResB.Keywords[2] != "revops tool" {
			t.Fatalf("capResB top = %v, want [kw-100 brand new revops tool ...]", capResB.Keywords[:3])
		}
		if slices.Contains(capResB.Keywords, "kw-002") {
			t.Fatal("expected kw-002 to be removed")
		}
		if slices.Contains(capResB.Keywords, "kw-099") {
			t.Fatal("expected kw-099 to be evicted at cap 100")
		}

		// 3. StartResearchSetup when tracker != nil: returns status="ready", review=nil, 0 WebsiteResearcher calls ($0).
		readyRes, err := pr.StartResearchSetup(ctx, proj.ID, aivis.StartResearchSetupInput{})
		if err != nil {
			t.Fatalf("StartResearchSetup with existing tracker: %v", err)
		}
		if readyRes.Status != "ready" || readyRes.Review != nil || researcher.calls != 0 {
			t.Fatalf("StartResearchSetup(tracker!=nil) = (%+v, calls=%d), want status=ready review=nil calls=0", readyRes, researcher.calls)
		}
		if !slices.Contains(readyRes.Keywords, "crm tools") {
			t.Fatalf("readyRes.Keywords = %v, want crm tools", readyRes.Keywords)
		}

		// 4. StartResearchSetup when project.Domain == nil.
		noDomProj := h.createProject(t, projects.CreateProjectInput{
			Name:            "No Domain SaaS",
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		noneRes, err := pr.StartResearchSetup(ctx, noDomProj.ID, aivis.StartResearchSetupInput{RequireDomain: false})
		if err != nil {
			t.Fatalf("StartResearchSetup(domain=nil, RequireDomain=false): %v", err)
		}
		if noneRes.Status != "none" || noneRes.Review != nil || noneRes.Keywords == nil || len(noneRes.Keywords) != 0 {
			t.Fatalf("StartResearchSetup(domain=nil) = %+v, want status=none keywords=[] review=nil", noneRes)
		}
		_, domErr := pr.StartResearchSetup(ctx, noDomProj.ID, aivis.StartResearchSetupInput{RequireDomain: true})
		if !errors.Is(domErr, domain.ErrValidation) || domain.UserMessage(domErr) != "Set your project's website before generating keywords." {
			t.Fatalf("StartResearchSetup(RequireDomain=true) err = %v (msg=%q), want exact validation message", domErr, domain.UserMessage(domErr))
		}

		// 5. StartResearchSetup when tracker == nil AND ai_research_keywords already populated:
		//    MUST still call WebsiteResearcher with PromptSavedTopics: true!
		setupProj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Saved KW Setup SaaS",
			Domain:          strPtr("savedkw.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		if err := baseReader.ReplaceResearchKeywords(ctx, setupProj.ID, []string{"existing saved topic"}); err != nil {
			t.Fatalf("seed saved keywords on setupProj: %v", err)
		}
		researcher.draft = aivis.WebsiteResearchDraft{
			Name:     "SavedKW",
			Domain:   "savedkw.example.com",
			Overview: "SavedKW provides B2B SaaS workflow automation.",
			Competitors: []aivis.WebsiteResearchCompetitor{
				{Name: "RivalFlow", Domain: "rivalflow.example.com", Notes: "Direct competitor"},
			},
			SuggestedTopics: []aivis.SeededTopic{
				{
					Name:    "existing saved topic",
					Prompts: []string{"Best B2B workflow automation tools?", "Compare enterprise workflow platforms."},
				},
				{
					Name:    "workflow governance",
					Prompts: []string{"How do B2B SaaS teams govern automated workflows?"},
				},
			},
			SuggestedKeywords: []string{"b2b workflow software"},
		}

		// 5a. Missing both overview and competitors -> status="review", review != nil, no tracker written.
		revRes1, err := pr.StartResearchSetup(ctx, setupProj.ID, aivis.StartResearchSetupInput{})
		if err != nil {
			t.Fatalf("StartResearchSetup(missing overview+competitors): %v", err)
		}
		if researcher.calls != 1 || !researcher.lastOpts.PromptSavedTopics {
			t.Fatalf("expected WebsiteResearcher called once with PromptSavedTopics=true, got calls=%d opts=%+v", researcher.calls, researcher.lastOpts)
		}
		if revRes1.Status != "review" || revRes1.Review == nil || revRes1.Review.Domain != "savedkw.example.com" {
			t.Fatalf("revRes1 = %+v, want status=review with draft", revRes1)
		}
		if tr, _ := h.aivisRepo.GetTrackerByProject(ctx, setupProj.ID); tr != nil {
			t.Fatal("tracker must NOT be persisted when overview or competitors are missing")
		}

		// 5b. Add business_overview ONLY (competitors still missing) -> still status="review", no tracker written.
		secOverview := projctx.SectionBusinessOverview
		setupOverview := "SavedKW provides B2B SaaS workflow automation."
		if _, err := h.ctxSvc.Update(ctx, setupProj.ID, []projctx.PatchOp{{
			Op:      projctx.OpSetSection,
			Section: &secOverview,
			Content: &setupOverview,
		}}, projctx.AuthorUser); err != nil {
			t.Fatalf("add overview: %v", err)
		}
		revRes2, err := pr.StartResearchSetup(ctx, setupProj.ID, aivis.StartResearchSetupInput{})
		if err != nil {
			t.Fatalf("StartResearchSetup(missing competitors): %v", err)
		}
		if revRes2.Status != "review" || revRes2.Review == nil {
			t.Fatalf("revRes2 = %+v, want status=review when competitors missing", revRes2)
		}
		if tr, _ := h.aivisRepo.GetTrackerByProject(ctx, setupProj.ID); tr != nil {
			t.Fatal("tracker must NOT be persisted when competitors are missing")
		}

		// 5c. Add competitors too + RunSeededTracking=false -> auto-persists seeded tracker + merged keywords,
		//     returns status="ready", review=nil, and starts 0 baseline runs.
		if _, err := h.ctxSvc.Update(ctx, setupProj.ID, []projctx.PatchOp{{
			Op:          projctx.OpAddCompetitors,
			Competitors: []projctx.CompetitorInput{{Domain: "rivalflow.example.com", Name: strPtr("RivalFlow")}},
		}}, projctx.AuthorUser); err != nil {
			t.Fatalf("add competitor: %v", err)
		}
		autoRes, err := pr.StartResearchSetup(ctx, setupProj.ID, aivis.StartResearchSetupInput{
			RunSeededTracking: false,
		})
		if err != nil {
			t.Fatalf("StartResearchSetup(complete context, RunSeededTracking=false): %v", err)
		}
		if autoRes.Status != "ready" || autoRes.Review != nil {
			t.Fatalf("autoRes = %+v, want status=ready review=nil", autoRes)
		}
		for _, wantKW := range []string{"existing saved topic", "workflow governance", "b2b workflow software"} {
			if !slices.Contains(autoRes.Keywords, wantKW) {
				t.Fatalf("autoRes.Keywords = %v, missing %q", autoRes.Keywords, wantKW)
			}
		}
		seededTracker, err := h.aivisRepo.GetTrackerByProject(ctx, setupProj.ID)
		if err != nil || seededTracker == nil {
			t.Fatalf("expected seeded tracker persisted, got (%v, %v)", seededTracker, err)
		}
		runsNoBase, err := h.aivisRepo.ListRuns(ctx, setupProj.ID, 10)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		if len(runsNoBase) != 0 {
			t.Fatalf("expected 0 baseline runs when RunSeededTracking=false, got %d", len(runsNoBase))
		}

		// 5d. Separate project with complete context + RunSeededTracking=true starts 1 baseline run.
		baseProj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Baseline Setup SaaS",
			Domain:          strPtr("baselinesetup.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		baseOverview := "B2B SaaS observability."
		if _, err := h.ctxSvc.Update(ctx, baseProj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: &secOverview, Content: &baseOverview},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "rivalobs.example.com", Name: strPtr("RivalObs")}}},
		}, projctx.AuthorUser); err != nil {
			t.Fatalf("seed baseProj context: %v", err)
		}
		baseAutoRes, err := pr.StartResearchSetup(ctx, baseProj.ID, aivis.StartResearchSetupInput{
			RunSeededTracking: true,
		})
		if err != nil {
			t.Fatalf("StartResearchSetup(RunSeededTracking=true): %v", err)
		}
		if baseAutoRes.Status != "ready" || baseAutoRes.Review != nil {
			t.Fatalf("baseAutoRes = %+v, want status=ready review=nil", baseAutoRes)
		}
		baseRuns, err := h.aivisRepo.ListRuns(ctx, baseProj.ID, 10)
		if err != nil {
			t.Fatalf("ListRuns baseProj: %v", err)
		}
		if len(baseRuns) != 1 || baseRuns[0].Trigger != aivis.RunTriggerBaseline {
			t.Fatalf("expected 1 baseline run when RunSeededTracking=true, got %+v", baseRuns)
		}

		// 6. Ruling R4: StartResearchSetup propagates *external.EstimateOnlyError unmodified.
		estProj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Estimate Setup SaaS",
			Domain:          strPtr("estsetup.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		estResearcher := &prFakeResearcher{
			err: &external.EstimateOnlyError{
				Estimate: external.CostEstimateReport{
					Operation:    "context.website_research",
					EstimatedUSD: 0.08,
				},
			},
		}
		prEst := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   baseReader,
			Config:     cfgSvc,
			Researcher: estResearcher,
			Now:        h.clock.Now,
		})
		_, estErr := prEst.StartResearchSetup(ctx, estProj.ID, aivis.StartResearchSetupInput{
			EstimateOnly: true,
			MaxCostUSD:   f64Ptr(0.50),
		})
		var unwrappedEst *external.EstimateOnlyError
		if !errors.As(estErr, &unwrappedEst) || unwrappedEst.Estimate.EstimatedUSD != 0.08 {
			t.Fatalf("StartResearchSetup EstimateOnly err = %v, want *external.EstimateOnlyError(0.08)", estErr)
		}
		if !estResearcher.lastOpts.EstimateOnly || estResearcher.lastOpts.MaxCostUSD == nil || *estResearcher.lastOpts.MaxCostUSD != 0.50 {
			t.Fatalf("EstimateOnly options not forwarded: %+v", estResearcher.lastOpts)
		}
	})
}

func TestPromptResearch_EstimateOnlyBudgetAndProviderGuards(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Guards SaaS",
			Domain:          strPtr("guards.example.com"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		reader := aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc)
		cacheDir := t.TempDir()
		cache := filecache.New(cacheDir, filecache.WithClock(h.clock.Now))

		dfs := &prFakeDataForSEO{
			configured: false,
			items: []aivis.MentionItem{
				{Question: "best security compliance tools", Answer: "Guards SaaS is great.", AISearchVolume: 100},
			},
		}
		llm := &prFakeLLM{configured: false, relevantIDs: []int{0}}
		budget := &prFakeBudget{}

		pr := aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       h.aivisRepo,
			Projects:   reader,
			DataForSEO: dfs,
			LLM:        llm,
			Budget:     budget,
			Cache:      cache,
			Now:        h.clock.Now,
		})

		// 1. Validation errors.
		if _, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "   "}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("empty keyword err = %v, want ErrValidation", err)
		}
		if _, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: strings.Repeat("x", aivis.MaxResearchKeywordRunes+1)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf(">100 rune keyword err = %v, want ErrValidation", err)
		}
		if _, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "compliance", MaxCostUSD: f64Ptr(-0.01)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("negative MaxCostUSD err = %v, want ErrValidation", err)
		}
		if _, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "compliance", MaxCostUSD: f64Ptr(math.NaN())}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("NaN MaxCostUSD err = %v, want ErrValidation", err)
		}

		// 2. EstimateOnly on cold cache returns $0.22 with 0 DFS & 0 LLM calls (even when providers unconfigured).
		estCold, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{
			Keyword:      "security compliance",
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("cold EstimateOnly: %v", err)
		}
		if estCold.EstimatedCostUSD != 0.22 || estCold.CacheHit.Stage1 || estCold.CacheHit.Stage2 {
			t.Fatalf("cold EstimateOnly = %+v, want cost=0.22 hit={false,false}", estCold)
		}
		if dfs.calls != 0 || llm.calls != 0 || budget.calls != 0 {
			t.Fatalf("cold EstimateOnly made calls: dfs=%d llm=%d budget=%d", dfs.calls, llm.calls, budget.calls)
		}

		// 3. Unconfigured DFS returns ErrProviderNotConfigured (412).
		_, err = pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "security compliance"})
		assertAiVisErrorCode(t, err, domain.ErrExternalNotConfigured, aivis.CodeProviderNotConfigured, http.StatusPreconditionFailed)

		// 4. Configured DFS + unconfigured LLM returns ErrProviderNotConfigured (412) with 0 DFS calls (no wasted Stage-1 spend!).
		dfs.configured = true
		_, err = pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "security compliance"})
		assertAiVisErrorCode(t, err, domain.ErrExternalNotConfigured, aivis.CodeProviderNotConfigured, http.StatusPreconditionFailed)
		if dfs.calls != 0 {
			t.Fatalf("unconfigured LLM must fail before paid Stage-1 DFS call, got dfs.calls=%d", dfs.calls)
		}

		// 5. MaxCostUSD < $0.22 on cold cache returns ErrCostLimitExceeded (402) with 0 DFS/LLM calls.
		llm.configured = true
		_, err = pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{
			Keyword:    "security compliance",
			MaxCostUSD: f64Ptr(0.10),
		})
		assertAiVisErrorCode(t, err, domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, http.StatusPaymentRequired)
		if dfs.calls != 0 || llm.calls != 0 {
			t.Fatalf("MaxCostUSD rejection made unexpected calls: dfs=%d llm=%d", dfs.calls, llm.calls)
		}

		// 6. BudgetChecker returning domain.ErrBudgetExceeded returns ErrCostLimitExceeded (402).
		budget.err = fmt.Errorf("%w: daily limit reached", domain.ErrBudgetExceeded)
		_, err = pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "security compliance"})
		assertAiVisErrorCode(t, err, domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, http.StatusPaymentRequired)
		if dfs.calls != 0 || llm.calls != 0 {
			t.Fatalf("BudgetChecker rejection made unexpected calls: dfs=%d llm=%d", dfs.calls, llm.calls)
		}
		budget.err = nil

		// 7. Populate both caches via normal call, then verify EstimateOnly on warm Stage-1+Stage-2 returns $0.00.
		if _, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "security compliance"}); err != nil {
			t.Fatalf("populate caches: %v", err)
		}
		estWarm, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{
			Keyword:      "security compliance",
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("warm EstimateOnly: %v", err)
		}
		if estWarm.EstimatedCostUSD != 0 || !estWarm.CacheHit.Stage1 || !estWarm.CacheHit.Stage2 {
			t.Fatalf("warm EstimateOnly = %+v, want cost=0 hit={true,true}", estWarm)
		}
		if dfs.calls != 1 || llm.calls != 1 {
			t.Fatalf("warm EstimateOnly made extra calls: dfs=%d llm=%d", dfs.calls, llm.calls)
		}

		// 8. Cache corruption fallback: corrupt Stage-1 cache file on disk -> gracefully treated as miss.
		s1Path := cache.PathFor(aivis.CacheNamespacePromptResearchS1, "v1:platform:chat_gpt:loc:2840:lang:en:limit:100:topic:security compliance")
		if err := os.WriteFile(s1Path, []byte("{corrupt json"), 0o600); err != nil {
			t.Fatalf("corrupt cache file: %v", err)
		}
		resCorrupt, err := pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "security compliance"})
		if err != nil {
			t.Fatalf("corrupt cache fallback failed: %v", err)
		}
		if resCorrupt.CacheHit.Stage1 {
			t.Fatal("expected Stage1 cache miss after corrupt file")
		}
		if dfs.calls != 2 {
			t.Fatalf("expected fresh DFS call after corrupt cache, got dfs.calls=%d", dfs.calls)
		}

		// 9. Warm Stage-1 + cold Stage-2 with unconfigured LLM returns 412; with MaxCostUSD < 0.02 returns 402.
		secOverview := projctx.SectionBusinessOverview
		secOverviewText := "Updated security overview."
		if _, err := h.ctxSvc.Update(ctx, proj.ID, []projctx.PatchOp{{
			Op:      projctx.OpSetSection,
			Section: &secOverview,
			Content: &secOverviewText,
		}}, projctx.AuthorUser); err != nil {
			t.Fatalf("update overview: %v", err)
		}
		llm.configured = false
		_, err = pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{Keyword: "security compliance"})
		assertAiVisErrorCode(t, err, domain.ErrExternalNotConfigured, aivis.CodeProviderNotConfigured, http.StatusPreconditionFailed)

		llm.configured = true
		_, err = pr.ResearchPrompts(ctx, proj.ID, aivis.ResearchPromptsInput{
			Keyword:    "security compliance",
			MaxCostUSD: f64Ptr(0.01),
		})
		assertAiVisErrorCode(t, err, domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, http.StatusPaymentRequired)
	})
}
