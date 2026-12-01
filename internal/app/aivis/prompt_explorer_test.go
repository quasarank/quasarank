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
	"unicode/utf16"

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

// --- Prompt Explorer test doubles ---

type peFakeProjects struct {
	mu       sync.Mutex
	projects map[uuid.UUID]aivis.ProjectMeta
	err      error
}

func (f *peFakeProjects) GetProject(_ context.Context, projectID uuid.UUID) (aivis.ProjectMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return aivis.ProjectMeta{}, f.err
	}
	p, ok := f.projects[projectID]
	if !ok {
		return aivis.ProjectMeta{}, fmt.Errorf("%w: project %s not found", domain.ErrNotFound, projectID)
	}
	return p, nil
}
func (f *peFakeProjects) ListSections(context.Context, uuid.UUID) ([]aivis.ProjectSection, error) {
	return nil, nil
}
func (f *peFakeProjects) ListCompetitors(context.Context, uuid.UUID) ([]aivis.ProjectCompetitor, error) {
	return nil, nil
}
func (f *peFakeProjects) GetBusinessOverview(context.Context, uuid.UUID) (string, error) {
	return "", nil
}
func (f *peFakeProjects) ListResearchKeywords(context.Context, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (f *peFakeProjects) ReplaceResearchKeywords(context.Context, uuid.UUID, []string) error {
	return nil
}

type peFakeDFS struct {
	mu          sync.Mutex
	configured  bool
	modelNames  map[aivis.ModelSlug]string
	resolveErrs map[aivis.ModelSlug]error
	resolveHits map[aivis.ModelSlug]int
	fetchReqs   []aivis.LLMResponseReq
	fetchHits   map[aivis.ModelSlug]int
	fetchFn     func(ctx context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error)
}

func newPEFakeDFS() *peFakeDFS {
	return &peFakeDFS{
		configured: true,
		modelNames: map[aivis.ModelSlug]string{
			aivis.ModelSlugChatGPT:    "gpt-5.6-luna",
			aivis.ModelSlugClaude:     "claude-sonnet-5",
			aivis.ModelSlugGemini:     "gemini-2.5-pro",
			aivis.ModelSlugPerplexity: "sonar-pro",
		},
		resolveErrs: make(map[aivis.ModelSlug]error),
		resolveHits: make(map[aivis.ModelSlug]int),
		fetchHits:   make(map[aivis.ModelSlug]int),
	}
}

func (f *peFakeDFS) IsConfigured(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configured
}

func (f *peFakeDFS) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	return aivis.TrackingTaskPostResp{}, errors.New("unexpected PostTrackingTasks")
}
func (f *peFakeDFS) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	return aivis.TrackingLiveResp{}, errors.New("unexpected FetchTrackingLive")
}
func (f *peFakeDFS) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	return aivis.TrackingTaskOutcome{}, errors.New("unexpected GetTrackingTaskResult")
}
func (f *peFakeDFS) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	return nil, errors.New("unexpected ListLLMModels")
}
func (f *peFakeDFS) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	return errors.New("unexpected ValidateModelName")
}
func (f *peFakeDFS) MentionsSearch(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	return nil, 0, errors.New("unexpected MentionsSearch")
}
func (f *peFakeDFS) AggregatedMetrics(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	return aivis.AggregatedTotal{}, 0, errors.New("unexpected AggregatedMetrics")
}
func (f *peFakeDFS) TopPages(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	return nil, 0, errors.New("unexpected TopPages")
}
func (f *peFakeDFS) CrossAggregatedMetrics(context.Context, aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	return nil, 0, errors.New("unexpected CrossAggregatedMetrics")
}

func (f *peFakeDFS) ResolveLatestModelName(_ context.Context, slug aivis.ModelSlug) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolveHits[slug]++
	if err, ok := f.resolveErrs[slug]; ok && err != nil {
		return "", err
	}
	return f.modelNames[slug], nil
}

func (f *peFakeDFS) FetchLLMResponse(ctx context.Context, req aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	f.mu.Lock()
	f.fetchReqs = append(f.fetchReqs, req)
	f.fetchHits[req.Slug]++
	callNum := f.fetchHits[req.Slug]
	fn := f.fetchFn
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, req, callNum)
	}
	return makeExplorerOKResponse(req.ModelName, "Default response text.", true, 120, nil, nil), nil
}

func (f *peFakeDFS) totalResolveHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.resolveHits {
		total += n
	}
	return total
}

func (f *peFakeDFS) totalFetchHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.fetchHits {
		total += n
	}
	return total
}

func (f *peFakeDFS) slugFetchHits(slug aivis.ModelSlug) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetchHits[slug]
}

func (f *peFakeDFS) slugResolveHits(slug aivis.ModelSlug) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resolveHits[slug]
}

func (f *peFakeDFS) snapshotReqs() []aivis.LLMResponseReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]aivis.LLMResponseReq, len(f.fetchReqs))
	copy(out, f.fetchReqs)
	return out
}

type peBudgetCall struct {
	ProjectID uuid.UUID
	EstUSD    float64
	MaxCost   *float64
}

type peFakeBudget struct {
	mu    sync.Mutex
	calls []peBudgetCall
	fn    func(callNum int, est float64, maxCost *float64) error
}

func (b *peFakeBudget) CheckBudget(_ context.Context, projectID uuid.UUID, estimatedUpperBoundUSD float64, callerMaxCostUSD *float64) error {
	b.mu.Lock()
	var maxCopy *float64
	if callerMaxCostUSD != nil {
		v := *callerMaxCostUSD
		maxCopy = &v
	}
	b.calls = append(b.calls, peBudgetCall{
		ProjectID: projectID,
		EstUSD:    estimatedUpperBoundUSD,
		MaxCost:   maxCopy,
	})
	callNum := len(b.calls)
	fn := b.fn
	b.mu.Unlock()
	if fn != nil {
		return fn(callNum, estimatedUpperBoundUSD, maxCopy)
	}
	return nil
}

func (b *peFakeBudget) snapshotCalls() []peBudgetCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]peBudgetCall, len(b.calls))
	copy(out, b.calls)
	return out
}

type peStaticSettings struct {
	s external.RuntimeSettings
}

func (s peStaticSettings) ResolveExternalSettings(context.Context) (external.RuntimeSettings, error) {
	return s.s, nil
}

func makeExplorerOKResponse(modelName, text string, webSearch bool, outputTokens int, annotations []map[string]any, fanOut []string) aivis.LLMResponseResult {
	payload := map[string]any{
		"model_name":      modelName,
		"output_tokens":   outputTokens,
		"web_search":      webSearch,
		"fan_out_queries": fanOut,
		"items": []map[string]any{
			{
				"type": "message",
				"sections": []map[string]any{
					{
						"type":        "text",
						"text":        text,
						"annotations": annotations,
					},
				},
			},
		},
	}
	raw, _ := json.Marshal(payload)
	return aivis.LLMResponseResult{
		TaskID:             "task-" + modelName,
		ModelName:          modelName,
		UpstreamStatusCode: 20000,
		StatusMessage:      "Ok.",
		Result:             raw,
	}
}

func peFloatPtr(v float64) *float64 {
	return &v
}

func sliceUTF16(s string, start, end int) string {
	u := utf16.Encode([]rune(s))
	if start < 0 || end < start || end > len(u) {
		return fmt.Sprintf("<out-of-bounds %d..%d len=%d>", start, end, len(u))
	}
	return string(utf16.Decode(u[start:end]))
}

// --- Test 1: Pricing table parity ---

func TestExplorerModelCostCeilingUSD_MatchesPricingTable(t *testing.T) {
	cases := []struct {
		slug      aivis.ModelSlug
		webSearch bool
		want      float64
	}{
		{aivis.ModelSlugChatGPT, true, 0.09},
		{aivis.ModelSlugChatGPT, false, 0.05},
		{aivis.ModelSlugClaude, true, 0.18},
		{aivis.ModelSlugClaude, false, 0.08},
		{aivis.ModelSlugGemini, true, 0.11},
		{aivis.ModelSlugGemini, false, 0.05},
		{aivis.ModelSlugPerplexity, true, 0.04},
		{aivis.ModelSlugPerplexity, false, 0.04},
	}

	for _, tc := range cases {
		got, err := aivis.ExplorerModelCostCeilingUSD(tc.slug, tc.webSearch)
		if err != nil {
			t.Fatalf("ExplorerModelCostCeilingUSD(%q, %t) unexpected error: %v", tc.slug, tc.webSearch, err)
		}
		if got != tc.want {
			t.Errorf("ExplorerModelCostCeilingUSD(%q, %t) = %.6f, want %.6f", tc.slug, tc.webSearch, got, tc.want)
		}

		// Verify exact parity with external/pricing.go OperationAILLMResponse.
		pricingGot, pErr := external.EstimateCostUSD(external.OperationAILLMResponse, external.EstimateInput{
			Engine:           string(tc.slug),
			DisableWebSearch: !tc.webSearch,
		})
		if pErr != nil {
			t.Fatalf("external.EstimateCostUSD(%q, web=%t): %v", tc.slug, tc.webSearch, pErr)
		}
		if got != pricingGot {
			t.Errorf("pricing parity mismatch for (%q, web=%t): explorer=%.6f, pricing.go=%.6f", tc.slug, tc.webSearch, got, pricingGot)
		}
	}

	for _, invalid := range []aivis.ModelSlug{"", "chatgpt", "openai", "gpt-5", "unknown"} {
		if _, err := aivis.ExplorerModelCostCeilingUSD(invalid, true); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("ExplorerModelCostCeilingUSD(%q) err = %v, want domain.ErrValidation", invalid, err)
		}
	}
}

// --- Test 2: ProjectWebSearchCountry ---

func TestProjectWebSearchCountry(t *testing.T) {
	cases := []struct {
		name         string
		locationCode int
		models       []aivis.ModelSlug
		want         string
	}{
		{
			name:         "US with chat_gpt and claude",
			locationCode: 2840,
			models:       []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude},
			want:         "US",
		},
		{
			name:         "US with single chat_gpt",
			locationCode: 2840,
			models:       []aivis.ModelSlug{aivis.ModelSlugChatGPT},
			want:         "US",
		},
		{
			name:         "GB with claude and perplexity",
			locationCode: 2826,
			models:       []aivis.ModelSlug{aivis.ModelSlugClaude, aivis.ModelSlugPerplexity},
			want:         "GB",
		},
		{
			name:         "Nigeria with chat_gpt and perplexity",
			locationCode: 2566,
			models:       []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugPerplexity},
			want:         "NG",
		},
		{
			name:         "Nigeria with chat_gpt and claude unsupported by claude",
			locationCode: 2566,
			models:       []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude},
			want:         "",
		},
		{
			name:         "US with gemini only ignores country",
			locationCode: 2840,
			models:       []aivis.ModelSlug{aivis.ModelSlugGemini},
			want:         "",
		},
		{
			name:         "US with chat_gpt and gemini returns empty because gemini does not support country",
			locationCode: 2840,
			models:       []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugGemini},
			want:         "",
		},
		{
			name:         "Unknown location code",
			locationCode: 999999,
			models:       []aivis.ModelSlug{aivis.ModelSlugChatGPT},
			want:         "",
		},
		{
			name:         "Empty models slice",
			locationCode: 2840,
			models:       nil,
			want:         "",
		},
		{
			name:         "Unknown model slug",
			locationCode: 2840,
			models:       []aivis.ModelSlug{"unknown"},
			want:         "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := aivis.ProjectWebSearchCountry(tc.locationCode, tc.models); got != tc.want {
				t.Errorf("ProjectWebSearchCountry(%d, %v) = %q, want %q", tc.locationCode, tc.models, got, tc.want)
			}
		})
	}
}

// --- Test 3: Pure-Go Boundary Highlighting, Casing-Preserving 7d Cache, & Retry-Once Fail-Open ---

func TestPromptExplorer_BoundaryHighlightCasingAndRetryFailOpen(t *testing.T) {
	t.Run("ReapplyHighlightBrand pure-Go boundaries, UTF-16 offsets, and citation matching", func(t *testing.T) {
		titleCPP := "Modern C++ Benchmarks"
		titleOther := "Rust Systems Guide"
		origCitations := []aivis.ExplorerCitation{
			{URL: "https://cpp-tools.example.com/docs", Domain: "cpp-tools.example.com", Title: &titleCPP, MatchedBrand: false},
			{URL: "https://example.com/c++-guide", Domain: "example.com", Title: &titleOther, MatchedBrand: false},
			{URL: "https://example.com/rust", Domain: "example.com", Title: &titleOther, MatchedBrand: true},
		}

		// C++ matches "Use C++ today" and "(c++)", skips "C+++" and "SC++".
		cppText := "Use C++ today, avoid C+++ and SC++, try (c++)!"
		mentioned, spans, updated := aivis.ReapplyHighlightBrand(cppText, origCitations, "C++")
		if !mentioned {
			t.Fatal("expected C++ to be mentioned")
		}
		if len(spans) != 2 {
			t.Fatalf("C++ spans = %+v, want 2 spans", spans)
		}
		if got := sliceUTF16(cppText, spans[0].Start, spans[0].End); got != "C++" {
			t.Errorf("span[0] slice = %q, want %q", got, "C++")
		}
		if got := sliceUTF16(cppText, spans[1].Start, spans[1].End); got != "c++" {
			t.Errorf("span[1] slice = %q, want %q", got, "c++")
		}
		if spans[0] != (domain.AIVisibilityTextSpan{Start: 4, End: 7}) {
			t.Errorf("span[0] = %+v, want {Start:4 End:7}", spans[0])
		}
		if !updated[0].MatchedBrand || !updated[1].MatchedBrand || updated[2].MatchedBrand {
			t.Errorf("citation MatchedBrand = [%t, %t, %t], want [true, true, false]",
				updated[0].MatchedBrand, updated[1].MatchedBrand, updated[2].MatchedBrand)
		}
		// Ensure input slice was never mutated.
		if origCitations[0].MatchedBrand || !origCitations[2].MatchedBrand {
			t.Fatal("ReapplyHighlightBrand mutated caller citations slice")
		}

		// AT&T matches cleanly with word boundaries.
		attText := "Try AT&T fiber and at&t enterprise; not CAT&T or AT&TS."
		attMentioned, attSpans, _ := aivis.ReapplyHighlightBrand(attText, nil, "AT&T")
		if !attMentioned || len(attSpans) != 2 {
			t.Fatalf("AT&T mentioned=%t spans=%+v, want true with 2 spans", attMentioned, attSpans)
		}
		if sliceUTF16(attText, attSpans[0].Start, attSpans[0].End) != "AT&T" ||
			sliceUTF16(attText, attSpans[1].Start, attSpans[1].End) != "at&t" {
			t.Errorf("AT&T slices = (%q, %q)", sliceUTF16(attText, attSpans[0].Start, attSpans[0].End), sliceUTF16(attText, attSpans[1].Start, attSpans[1].End))
		}

		// .NET matches leading non-word punctuation without matching ..NET or .NET8.
		dotNetText := "Use .NET for APIs, never ..NET or .NET8."
		dnMentioned, dnSpans, _ := aivis.ReapplyHighlightBrand(dotNetText, nil, ".NET")
		if !dnMentioned || len(dnSpans) != 1 || sliceUTF16(dotNetText, dnSpans[0].Start, dnSpans[0].End) != ".NET" {
			t.Fatalf(".NET mentioned=%t spans=%+v", dnMentioned, dnSpans)
		}

		// Non-BMP surrogate pair (\U0001D400 = 2 UTF-16 units) + Turkish dotted I (\u0130 = 1 UTF-16 unit) offset fidelity.
		unicodeText := "\U0001D400 \u0130nfo C++ tool"
		uMentioned, uSpans, _ := aivis.ReapplyHighlightBrand(unicodeText, nil, "C++")
		if !uMentioned || len(uSpans) != 1 {
			t.Fatalf("unicode C++ mentioned=%t spans=%+v", uMentioned, uSpans)
		}
		// UTF-16 positions: \U0001D400 (0..2), ' ' (2..3), '\u0130' (3..4), 'n' (4..5), 'f' (5..6), 'o' (6..7), ' ' (7..8), "C++" (8..11).
		if uSpans[0] != (domain.AIVisibilityTextSpan{Start: 8, End: 11}) {
			t.Errorf("unicode C++ span = %+v, want {Start:8 End:11}", uSpans[0])
		}
		if got := sliceUTF16(unicodeText, uSpans[0].Start, uSpans[0].End); got != "C++" {
			t.Errorf("unicode UTF-16 slice = %q, want %q", got, "C++")
		}

		// Overlapping candidate "a-a" in "a-a-a" advances non-overlapping (only 1 span [0,3)).
		ovMentioned, ovSpans, _ := aivis.ReapplyHighlightBrand("a-a-a", nil, "a-a")
		if !ovMentioned || len(ovSpans) != 1 || ovSpans[0] != (domain.AIVisibilityTextSpan{Start: 0, End: 3}) {
			t.Fatalf("overlapping candidate spans = %+v, want [{Start:0 End:3}]", ovSpans)
		}

		// Empty highlight brand clears MatchedBrand and returns non-nil empty spans/citations.
		emptyMentioned, emptySpans, clearedCits := aivis.ReapplyHighlightBrand(cppText, origCitations, "   ")
		if emptyMentioned || emptySpans == nil || len(emptySpans) != 0 {
			t.Fatalf("empty brand mentioned=%t spans=%#v", emptyMentioned, emptySpans)
		}
		if len(clearedCits) != len(origCitations) || clearedCits[2].MatchedBrand {
			t.Fatalf("empty brand should reset MatchedBrand=false: %+v", clearedCits)
		}
	})

	t.Run("7d v7 cache preserves prompt casing, re-applies highlight_brand at $0, handles corrupt cache & model upgrade & TTL", func(t *testing.T) {
		ctx := context.Background()
		start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		clk := fakeclock.New(start)
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}
		dfs := newPEFakeDFS()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			return makeExplorerOKResponse(
				req.ModelName,
				"Compare Acme Cloud and BetaStack for C++ telemetry.",
				true,
				250,
				[]map[string]any{
					{"url": "https://acme.io/telemetry", "title": "Acme Telemetry"},
					{"url": "https://betastack.dev/compare", "title": "BetaStack Compare"},
				},
				[]string{"acme vs betastack"},
			), nil
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		// Call 1: cold miss for "Compare Go vs go" with highlight_brand="Acme".
		res1, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:         "Compare Go vs go",
			Models:         []aivis.ModelSlug{aivis.ModelSlugChatGPT},
			HighlightBrand: "Acme",
		})
		if err != nil {
			t.Fatalf("call 1 ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 1 {
			t.Fatalf("call 1 fetch hits = %d, want 1", dfs.totalFetchHits())
		}
		if res1.EstimatedCostUSD != 0.09 || res1.FetchedAt != start {
			t.Fatalf("call 1 est=%.4f fetchedAt=%v", res1.EstimatedCostUSD, res1.FetchedAt)
		}
		if len(res1.Results) != 1 || res1.Results[0].CacheHit || !res1.Results[0].BrandMentioned {
			t.Fatalf("call 1 result = %+v", res1.Results)
		}
		if !res1.Results[0].Citations[0].MatchedBrand || res1.Results[0].Citations[1].MatchedBrand {
			t.Fatalf("call 1 citation matching unexpected: %+v", res1.Results[0].Citations)
		}

		// Call 2 (6 days later): whitespace variant "Compare   Go\nvs  go" with DIFFERENT highlight_brand="BetaStack" -> $0 cache hit!
		clk.Advance(6 * 24 * time.Hour)
		res2, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:         "  Compare   Go\nvs  go  ",
			Models:         []aivis.ModelSlug{aivis.ModelSlugChatGPT},
			HighlightBrand: "BetaStack",
		})
		if err != nil {
			t.Fatalf("call 2 ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 1 {
			t.Fatalf("call 2 expected 0 extra paid calls (total 1), got %d", dfs.totalFetchHits())
		}
		if res2.EstimatedCostUSD != 0 {
			t.Fatalf("call 2 cache hit EstimatedCostUSD = %.4f, want 0", res2.EstimatedCostUSD)
		}
		if !res2.Results[0].CacheHit || !res2.Results[0].BrandMentioned {
			t.Fatalf("call 2 result = %+v", res2.Results[0])
		}
		if got := sliceUTF16(res2.Results[0].Text, res2.Results[0].HighlightSpans[0].Start, res2.Results[0].HighlightSpans[0].End); got != "BetaStack" {
			t.Fatalf("call 2 re-highlighted span = %q, want BetaStack", got)
		}
		if res2.Results[0].Citations[0].MatchedBrand || !res2.Results[0].Citations[1].MatchedBrand {
			t.Fatalf("call 2 citation matching did not update to BetaStack: %+v", res2.Results[0].Citations)
		}

		// Call 3: different prompt casing "compare go vs go" MUST NOT collide with "Compare Go vs go".
		res3, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "compare go vs go",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 3 ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 2 || res3.Results[0].CacheHit {
			t.Fatalf("call 3 different casing collided with cache: hits=%d cacheHit=%t", dfs.totalFetchHits(), res3.Results[0].CacheHit)
		}

		// Corrupt cache file for "Compare Go vs go" -> falls back cleanly to live fetch!
		expectedKey := fmt.Sprintf("v7:project:%s:model:chat_gpt:modelName:gpt-5.6-luna:web:true:cc:none:prompt:Compare Go vs go", projectID)
		cachePath := cacheStore.PathFor(aivis.CacheNamespacePromptExplorer, expectedKey)
		if _, statErr := os.Stat(cachePath); statErr != nil {
			t.Fatalf("expected cache file at canonical v7 key %s: %v", cachePath, statErr)
		}
		if writeErr := os.WriteFile(cachePath, []byte("{corrupt-json"), 0o600); writeErr != nil {
			t.Fatalf("corrupt cache file: %v", writeErr)
		}
		resCorrupt, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "Compare Go vs go",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("corrupt cache ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 3 || resCorrupt.Results[0].CacheHit {
			t.Fatalf("corrupt cache should fall back to live fetch: hits=%d cacheHit=%t", dfs.totalFetchHits(), resCorrupt.Results[0].CacheHit)
		}

		// Model upgrade ("gpt-5.6-luna" -> "gpt-5.7") auto-refreshes cache.
		dfs.mu.Lock()
		dfs.modelNames[aivis.ModelSlugChatGPT] = "gpt-5.7"
		dfs.mu.Unlock()
		resUpgrade, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "Compare Go vs go",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("model upgrade ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 4 || resUpgrade.Results[0].CacheHit || resUpgrade.Results[0].ModelName != "gpt-5.7" {
			t.Fatalf("model upgrade did not auto-refresh: hits=%d res=%+v", dfs.totalFetchHits(), resUpgrade.Results[0])
		}

		// After 7d + 1m, TTL expires and triggers fresh live call.
		clk.Advance(7*24*time.Hour + time.Minute)
		resExpired, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "Compare Go vs go",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("expired cache ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 5 || resExpired.Results[0].CacheHit {
			t.Fatalf("expired 7d cache did not refresh: hits=%d cacheHit=%t", dfs.totalFetchHits(), resExpired.Results[0].CacheHit)
		}
	})

	t.Run("Retry-once heuristic succeeds, fails open on error or budget decline, and Claude never retries", func(t *testing.T) {
		ctx := context.Background()
		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		// 3a. chat_gpt call 1 returns web_search=false, call 2 returns web_search=true -> returns call 2 (exact 2 calls).
		dfsOK := newPEFakeDFS()
		budgetOK := &peFakeBudget{}
		dfsOK.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
			if callNum == 1 {
				return makeExplorerOKResponse(req.ModelName, "First answer without web search.", false, 100, nil, nil), nil
			}
			return makeExplorerOKResponse(req.ModelName, "Second answer WITH web search.", true, 220, []map[string]any{
				{"url": "https://acme.io/fresh", "title": "Fresh"},
			}, []string{"fresh query"}), nil
		}
		exOK := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsOK, Budget: budgetOK})
		resOK, err := exOK.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "latest b2b pricing",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("retry success ExplorePrompt: %v", err)
		}
		if dfsOK.slugFetchHits(aivis.ModelSlugChatGPT) != 2 {
			t.Fatalf("retry success calls = %d, want 2", dfsOK.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if !resOK.Results[0].WebSearch || resOK.Results[0].Text != "Second answer WITH web search." || resOK.Results[0].OutputTokens != 220 {
			t.Fatalf("retry success result = %+v", resOK.Results[0])
		}
		bCalls := budgetOK.snapshotCalls()
		if len(bCalls) != 2 || bCalls[1].EstUSD != 0.09 || bCalls[1].MaxCost != nil {
			t.Fatalf("expected retry budget check (est=0.09, max=nil), got %+v", bCalls)
		}

		// 3b. chat_gpt call 1 returns web_search=false, call 2 fails 500 -> retains call 1 paid result (fail-open, exact 2 calls).
		dfsFail := newPEFakeDFS()
		dfsFail.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
			if callNum == 1 {
				return makeExplorerOKResponse(req.ModelName, "Paid call 1 answer.", false, 150, nil, nil), nil
			}
			return aivis.LLMResponseResult{}, fmt.Errorf("%w: upstream 500", domain.ErrExternalUnavailable)
		}
		exFail := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsFail, Budget: &peFakeBudget{}})
		resFail, err := exFail.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "retry fail open error",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("retry fail-open error: %v", err)
		}
		if dfsFail.slugFetchHits(aivis.ModelSlugChatGPT) != 2 {
			t.Fatalf("retry fail-open calls = %d, want 2", dfsFail.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if resFail.Results[0].Status != "ok" || resFail.Results[0].Text != "Paid call 1 answer." || resFail.Results[0].WebSearch {
			t.Fatalf("retry fail-open did not retain call 1: %+v", resFail.Results[0])
		}

		// 3c. chat_gpt call 1 returns web_search=false, retry budget declines -> retains call 1 paid result (exact 1 call).
		dfsBud := newPEFakeDFS()
		dfsBud.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			return makeExplorerOKResponse(req.ModelName, "Paid call 1 kept on budget decline.", false, 90, nil, nil), nil
		}
		budgetDecline := &peFakeBudget{
			fn: func(callNum int, _ float64, _ *float64) error {
				if callNum >= 2 {
					return domain.ErrBudgetExceeded
				}
				return nil
			},
		}
		exBud := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsBud, Budget: budgetDecline})
		resBud, err := exBud.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "retry budget decline",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("retry budget decline error: %v", err)
		}
		if dfsBud.slugFetchHits(aivis.ModelSlugChatGPT) != 1 {
			t.Fatalf("retry budget decline calls = %d, want 1", dfsBud.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if resBud.Results[0].Status != "ok" || resBud.Results[0].Text != "Paid call 1 kept on budget decline." {
			t.Fatalf("retry budget decline did not retain call 1: %+v", resBud.Results[0])
		}

		// 3d. chat_gpt call 1 & call 2 both return web_search=false -> keeps call 1 (never loops >2 calls).
		dfsBothFalse := newPEFakeDFS()
		dfsBothFalse.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
			return makeExplorerOKResponse(req.ModelName, fmt.Sprintf("Answer attempt %d", callNum), false, 80, nil, nil), nil
		}
		exBothFalse := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsBothFalse, Budget: &peFakeBudget{}})
		resBothFalse, err := exBothFalse.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "both false",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("both false error: %v", err)
		}
		if dfsBothFalse.slugFetchHits(aivis.ModelSlugChatGPT) != 2 {
			t.Fatalf("both false calls = %d, want 2", dfsBothFalse.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if resBothFalse.Results[0].Text != "Answer attempt 1" {
			t.Fatalf("both false should retain call 1 text, got %q", resBothFalse.Results[0].Text)
		}

		// 3e. Claude NEVER triggers retry-once and sends ForceWebSearch=true.
		dfsClaude := newPEFakeDFS()
		dfsClaude.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			return makeExplorerOKResponse(req.ModelName, "Claude answer.", false, 110, nil, nil), nil
		}
		exClaude := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsClaude, Budget: &peFakeBudget{}})
		resClaude, err := exClaude.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "claude no retry",
			Models: []aivis.ModelSlug{aivis.ModelSlugClaude},
		})
		if err != nil {
			t.Fatalf("claude no retry error: %v", err)
		}
		if dfsClaude.slugFetchHits(aivis.ModelSlugClaude) != 1 {
			t.Fatalf("claude calls = %d, want 1 (never retries)", dfsClaude.slugFetchHits(aivis.ModelSlugClaude))
		}
		claudeReqs := dfsClaude.snapshotReqs()
		if len(claudeReqs) != 1 || !claudeReqs[0].ForceWebSearch {
			t.Fatalf("claude req ForceWebSearch = %+v, want true", claudeReqs)
		}
		if resClaude.Results[0].Text != "Claude answer." {
			t.Fatalf("claude result = %+v", resClaude.Results[0])
		}
	})
}

// --- Test 4: Fault Isolation, Country Enforcement, Budget Abort, Caps, EstimateOnly, Validation, & Loopback Wire Fidelity ---

func TestPromptExplorer_FaultIsolationCountryEnforcementAndBudgetAbort(t *testing.T) {
	t.Run("Fault isolation, country enforcement, caps, search_results fallback, and JSON non-nil slices", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "NG", LocationCode: 2566, DefaultLanguage: "en"},
			},
		}

		// Build 30 valid citations + 3 unsafe/google URLs + 25 fan-out queries to verify exact caps (25 and 20).
		searchResults := make([]map[string]any, 0, 33)
		searchResults = append(searchResults,
			map[string]any{"url": "javascript:alert(1)", "title": "XSS"},
			map[string]any{"url": "https://www.google.com/url?q=https://acme.io", "title": "Google Redirect"},
			map[string]any{"url": "https://vertexaisearch.cloud.google.com/grounding-api-redirect/xyz", "title": "Vertex Wrapper"},
		)
		for i := 1; i <= 30; i++ {
			searchResults = append(searchResults, map[string]any{
				"url":   fmt.Sprintf("https://docs%02d.example.com/page?utm_source=test#top", i),
				"title": fmt.Sprintf("Doc %d", i),
			})
		}
		fanOut := make([]string, 0, 25)
		for i := 1; i <= 25; i++ {
			fanOut = append(fanOut, fmt.Sprintf("b2b query %d", i))
		}

		dfs := newPEFakeDFS()
		budget := &peFakeBudget{}
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			switch req.Slug {
			case aivis.ModelSlugChatGPT:
				return aivis.LLMResponseResult{}, fmt.Errorf("%w: upstream HTTP 500", domain.ErrExternalUnavailable)
			case aivis.ModelSlugGemini:
				// Return multi-section message + reasoning item + search_results fallback (no annotations).
				raw, _ := json.Marshal(map[string]any{
					"model_name":      req.ModelName,
					"output_tokens":   333,
					"web_search":      true,
					"fan_out_queries": fanOut,
					"search_results":  searchResults,
					"items": []map[string]any{
						{
							"type": "reasoning",
							"sections": []map[string]any{
								{"type": "text", "text": "hidden internal chain of thought"},
							},
						},
						{
							"type": "message",
							"sections": []map[string]any{
								{"type": "text", "text": "First section\x00 with Acme."},
								{"type": "text", "text": "   "},
								{"type": "text", "text": "Second section."},
							},
						},
					},
				})
				return aivis.LLMResponseResult{
					TaskID:    "gem-1",
					ModelName: req.ModelName,
					Result:    raw,
				}, nil
			default:
				return aivis.LLMResponseResult{}, errors.New("unexpected model call")
			}
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     budget,
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		// EstimateOnly cold with [chat_gpt, claude, gemini] and NG: claude is UNSUPPORTED_COUNTRY ($0), chat_gpt=$0.09, gemini=$0.11 -> $0.20 with 0 outbound calls.
		estCold, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:               "best b2b saas crm",
			Models:               []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude, aivis.ModelSlugGemini},
			WebSearchCountryCode: "ng",
			EstimateOnly:         true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly cold: %v", err)
		}
		if estCold.EstimatedCostUSD != 0.20 {
			t.Fatalf("EstimateOnly cold = %.4f, want 0.20 (claude excluded)", estCold.EstimatedCostUSD)
		}
		if dfs.totalResolveHits() != 0 || dfs.totalFetchHits() != 0 {
			t.Fatalf("EstimateOnly made outbound calls: resolve=%d fetch=%d", dfs.totalResolveHits(), dfs.totalFetchHits())
		}

		// Real call with [chat_gpt, claude, gemini] and country="NG".
		res, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:               "best b2b saas crm",
			Models:               []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude, aivis.ModelSlugGemini},
			WebSearchCountryCode: "NG",
		})
		if err != nil {
			t.Fatalf("ExplorePrompt multi-model: %v", err)
		}
		if len(res.Results) != 3 {
			t.Fatalf("results len = %d, want 3", len(res.Results))
		}
		if res.EstimatedCostUSD != 0.20 {
			t.Fatalf("EstimatedCostUSD = %.4f, want 0.20 (claude excluded)", res.EstimatedCostUSD)
		}

		// Slot 0: ChatGPT failed 500 -> isolated UPSTREAM_ERROR, received "NG".
		cg := res.Results[0]
		if cg.Model != aivis.ModelSlugChatGPT || cg.Status != "error" || cg.ErrorCode != aivis.CodeUpstreamError {
			t.Fatalf("ChatGPT result = %+v, want isolated UPSTREAM_ERROR", cg)
		}

		// Slot 1: Claude rejected NG pre-flight -> UNSUPPORTED_COUNTRY with 0 outbound calls!
		cl := res.Results[1]
		if cl.Model != aivis.ModelSlugClaude || cl.Status != "error" || cl.ErrorCode != aivis.CodeUnsupportedCountry {
			t.Fatalf("Claude result = %+v, want UNSUPPORTED_COUNTRY", cl)
		}
		if dfs.slugResolveHits(aivis.ModelSlugClaude) != 0 || dfs.slugFetchHits(aivis.ModelSlugClaude) != 0 {
			t.Fatalf("Claude made outbound calls despite UNSUPPORTED_COUNTRY: resolve=%d fetch=%d",
				dfs.slugResolveHits(aivis.ModelSlugClaude), dfs.slugFetchHits(aivis.ModelSlugClaude))
		}

		// Slot 2: Gemini succeeded with empty country, capped citations (25 safe http(s), no google/javascript), capped fan_out (20).
		gm := res.Results[2]
		if gm.Model != aivis.ModelSlugGemini || gm.Status != "ok" {
			t.Fatalf("Gemini result = %+v, want status=ok", gm)
		}
		if gm.WebSearchCountryCode != nil {
			t.Fatalf("Gemini WebSearchCountryCode = %v, want nil", *gm.WebSearchCountryCode)
		}
		if gm.Text != "First section with Acme.\n\nSecond section." {
			t.Fatalf("Gemini text = %q", gm.Text)
		}
		if len(gm.Citations) != aivis.ExplorerMaxCitations {
			t.Fatalf("Gemini citations len = %d, want %d", len(gm.Citations), aivis.ExplorerMaxCitations)
		}
		for _, c := range gm.Citations {
			if !strings.HasPrefix(c.URL, "https://docs") || strings.Contains(c.URL, "utm_") || strings.Contains(c.URL, "#") {
				t.Errorf("unexpected citation URL: %+v", c)
			}
		}
		if len(gm.FanOutQueries) != aivis.ExplorerMaxFanOutQueries {
			t.Fatalf("Gemini fan_out_queries len = %d, want %d", len(gm.FanOutQueries), aivis.ExplorerMaxFanOutQueries)
		}

		// Verify wire requests: ChatGPT got "NG", Gemini got "".
		reqs := dfs.snapshotReqs()
		var gotCGCC, gotGMCC string
		for _, r := range reqs {
			if r.Slug == aivis.ModelSlugChatGPT {
				gotCGCC = r.WebSearchCountryISOCode
			}
			if r.Slug == aivis.ModelSlugGemini {
				gotGMCC = r.WebSearchCountryISOCode
			}
		}
		if gotCGCC != "NG" {
			t.Errorf("ChatGPT WebSearchCountryISOCode = %q, want NG", gotCGCC)
		}
		if gotGMCC != "" {
			t.Errorf("Gemini WebSearchCountryISOCode = %q, want empty", gotGMCC)
		}

		// JSON serialization: non-nil empty arrays & null highlight_brand.
		rawJSON, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal(res): %v", err)
		}
		jsonStr := string(rawJSON)
		if !strings.Contains(jsonStr, `"highlight_brand":null`) {
			t.Errorf("expected highlight_brand:null in JSON: %s", jsonStr)
		}
		if strings.Contains(jsonStr, `"citations":null`) || strings.Contains(jsonStr, `"fan_out_queries":null`) || strings.Contains(jsonStr, `"highlight_spans":null`) {
			t.Errorf("slices must serialize as [], never null: %s", jsonStr)
		}

		// Warm EstimateOnly after partial success: Gemini is cached ($0), ChatGPT failed (not cached -> $0.09), Claude unsupported ($0) => $0.09!
		estPartial, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:               "best b2b saas crm",
			Models:               []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude, aivis.ModelSlugGemini},
			WebSearchCountryCode: "NG",
			EstimateOnly:         true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly partial warm: %v", err)
		}
		if estPartial.EstimatedCostUSD != 0.09 {
			t.Fatalf("EstimateOnly partial warm = %.4f, want 0.09 (only uncached chat_gpt)", estPartial.EstimatedCostUSD)
		}

		// Warm EstimateOnly for Gemini alone -> $0 with 0 extra outbound calls (even on a brand-new PromptExplorer sharing cacheStore!).
		resBefore := dfs.totalResolveHits()
		fetchBefore := dfs.totalFetchHits()
		freshExplorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     budget,
			Cache:      cacheStore,
			Now:        clk.Now,
		})
		estWarm, err := freshExplorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:       "best b2b saas crm",
			Models:       []aivis.ModelSlug{aivis.ModelSlugGemini},
			EstimateOnly: true,
		})
		if err != nil {
			t.Fatalf("EstimateOnly warm gemini: %v", err)
		}
		if estWarm.EstimatedCostUSD != 0 {
			t.Fatalf("EstimateOnly warm gemini = %.4f, want 0", estWarm.EstimatedCostUSD)
		}
		if dfs.totalResolveHits() != resBefore || dfs.totalFetchHits() != fetchBefore {
			t.Fatalf("EstimateOnly warm gemini made outbound calls")
		}

		// Mixed cache-hit (Gemini cached) + cache-miss (Perplexity cold) live call:
		// EstimatedCostUSD = $0.04 (Perplexity only), Gemini CacheHit=true, Perplexity CacheHit=false.
		dfs.mu.Lock()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			return makeExplorerOKResponse(req.ModelName, "Perplexity B2B answer.", true, 64, nil, nil), nil
		}
		dfs.mu.Unlock()
		resMixed, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "best b2b saas crm",
			Models: []aivis.ModelSlug{aivis.ModelSlugGemini, aivis.ModelSlugPerplexity},
		})
		if err != nil {
			t.Fatalf("mixed cache-hit/miss ExplorePrompt: %v", err)
		}
		if resMixed.EstimatedCostUSD != 0.04 {
			t.Fatalf("mixed EstimatedCostUSD = %.4f, want 0.04 (only uncached perplexity)", resMixed.EstimatedCostUSD)
		}
		if !resMixed.Results[0].CacheHit || resMixed.Results[1].CacheHit {
			t.Fatalf("mixed CacheHit flags = [%t, %t], want [true, false]", resMixed.Results[0].CacheHit, resMixed.Results[1].CacheHit)
		}
		if dfs.slugFetchHits(aivis.ModelSlugPerplexity) != 1 {
			t.Fatalf("perplexity fetch hits = %d, want 1", dfs.slugFetchHits(aivis.ModelSlugPerplexity))
		}
	})

	t.Run("Account, budget, and provider config errors abort cleanly", func(t *testing.T) {
		ctx := context.Background()
		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		// 1. Provider not configured -> PROVIDER_NOT_CONFIGURED (412).
		dfsUnconf := newPEFakeDFS()
		dfsUnconf.configured = false
		exUnconf := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsUnconf})
		_, err := exUnconf.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{Prompt: "hello"})
		var aiErr *aivis.AiVisibilityError
		if !errors.Is(err, domain.ErrExternalNotConfigured) || !errors.As(err, &aiErr) || aiErr.Code != aivis.CodeProviderNotConfigured {
			t.Fatalf("unconfigured err = %v, want PROVIDER_NOT_CONFIGURED", err)
		}
		if dfsUnconf.totalResolveHits() != 0 || dfsUnconf.totalFetchHits() != 0 {
			t.Fatalf("unconfigured should make 0 outbound calls")
		}

		// 2. Caller MaxCostUSD below aggregate estimate -> COST_LIMIT_EXCEEDED (402).
		dfsCap := newPEFakeDFS()
		exCap := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsCap})
		_, err = exCap.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:     "hello",
			Models:     []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugGemini},
			MaxCostUSD: peFloatPtr(0.15), // needs 0.20
		})
		if !errors.Is(err, domain.ErrBudgetExceeded) || !errors.As(err, &aiErr) || aiErr.Code != aivis.CodeCostLimitExceeded {
			t.Fatalf("max_cost_usd err = %v, want COST_LIMIT_EXCEEDED", err)
		}
		if dfsCap.totalFetchHits() != 0 {
			t.Fatalf("max_cost_usd breach should make 0 paid calls, got %d", dfsCap.totalFetchHits())
		}

		// 3. Pre-flight BudgetChecker rejects -> COST_LIMIT_EXCEEDED.
		dfsBudPre := newPEFakeDFS()
		exBudPre := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfsBudPre,
			Budget:     &peFakeBudget{fn: func(int, float64, *float64) error { return domain.ErrBudgetExceeded }},
		})
		_, err = exBudPre.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{Prompt: "hello"})
		if !errors.Is(err, domain.ErrBudgetExceeded) || !errors.As(err, &aiErr) || aiErr.Code != aivis.CodeCostLimitExceeded {
			t.Fatalf("budget pre-flight err = %v, want COST_LIMIT_EXCEEDED", err)
		}
		if dfsBudPre.totalFetchHits() != 0 {
			t.Fatalf("budget pre-flight rejection should make 0 paid calls")
		}

		// 4. Mid-flight FetchLLMResponse returns budget or account auth/balance error -> aborts whole request cleanly!
		for _, tc := range []struct {
			name    string
			retErr  error
			wantErr error
		}{
			{"mid-flight budget exceeded", aivis.ErrCostLimitExceeded("daily cap reached"), domain.ErrBudgetExceeded},
			{"mid-flight provider not configured", aivis.ErrProviderNotConfigured("missing creds"), domain.ErrExternalNotConfigured},
			{"mid-flight external auth", fmt.Errorf("%w: 401 unauthorized", domain.ErrExternalAuth), domain.ErrExternalAuth},
			{"mid-flight external balance", fmt.Errorf("%w: 402 depleted", domain.ErrExternalBalance), domain.ErrExternalBalance},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dfsMid := newPEFakeDFS()
				dfsMid.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
					if req.Slug == aivis.ModelSlugChatGPT {
						return aivis.LLMResponseResult{}, tc.retErr
					}
					return makeExplorerOKResponse(req.ModelName, "Sibling OK", true, 50, nil, nil), nil
				}
				exMid := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfsMid})
				_, err := exMid.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
					Prompt: "abort check",
					Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugGemini},
				})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("%s err = %v, want errors.Is(_, %v)", tc.name, err, tc.wantErr)
				}
			})
		}
	})

	t.Run("Defaults, AutoResolveProjectCountry, and input validation", func(t *testing.T) {
		ctx := context.Background()
		usProjectID := uuid.New()
		ngProjectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				usProjectID: {ID: usProjectID, Name: "US Co", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
				ngProjectID: {ID: ngProjectID, Name: "NG Co", DefaultCountry: "NG", LocationCode: 2566, DefaultLanguage: "en"},
			},
		}
		dfs := newPEFakeDFS()
		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{Projects: projectsRepo, DataForSEO: dfs})

		// Defaults: empty Models -> [chat_gpt], nil WebSearch -> true; AutoResolveProjectCountry resolves "US".
		resUS, err := explorer.ExplorePrompt(ctx, usProjectID, aivis.ExplorePromptInput{
			Prompt:                    "default test",
			AutoResolveProjectCountry: true,
		})
		if err != nil {
			t.Fatalf("US auto-resolve: %v", err)
		}
		if len(resUS.Results) != 1 || resUS.Results[0].Model != aivis.ModelSlugChatGPT || !resUS.Results[0].WebSearch {
			t.Fatalf("default models/web_search = %+v", resUS.Results)
		}
		if resUS.Results[0].WebSearchCountryCode == nil || *resUS.Results[0].WebSearchCountryCode != "US" {
			t.Fatalf("US auto-resolved country = %v, want US", resUS.Results[0].WebSearchCountryCode)
		}

		// AutoResolveProjectCountry on NG project with [chat_gpt, claude] -> resolves "" so Claude succeeds!
		resNG, err := explorer.ExplorePrompt(ctx, ngProjectID, aivis.ExplorePromptInput{
			Prompt:                    "ng auto-resolve test",
			Models:                    []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude},
			AutoResolveProjectCountry: true,
		})
		if err != nil {
			t.Fatalf("NG auto-resolve: %v", err)
		}
		if len(resNG.Results) != 2 || resNG.Results[0].Status != "ok" || resNG.Results[1].Status != "ok" {
			t.Fatalf("NG auto-resolve should omit unsupported country so both succeed: %+v", resNG.Results)
		}
		if resNG.Results[0].WebSearchCountryCode != nil || resNG.Results[1].WebSearchCountryCode != nil {
			t.Fatalf("NG auto-resolve expected nil WebSearchCountryCode: %+v", resNG.Results)
		}

		// WebSearch=false ignores country code and never emits UNSUPPORTED_COUNTRY for Claude.
		resNoWeb, err := explorer.ExplorePrompt(ctx, ngProjectID, aivis.ExplorePromptInput{
			Prompt:               "no web search test",
			Models:               []aivis.ModelSlug{aivis.ModelSlugClaude},
			WebSearch:            boolPtr(false),
			WebSearchCountryCode: "NG",
		})
		if err != nil {
			t.Fatalf("web_search=false claude NG: %v", err)
		}
		if resNoWeb.EstimatedCostUSD != 0.08 || resNoWeb.Results[0].Status != "ok" || resNoWeb.Results[0].WebSearchCountryCode != nil {
			t.Fatalf("web_search=false result = %+v est=%.4f", resNoWeb.Results[0], resNoWeb.EstimatedCostUSD)
		}

		// Validation errors (all return ErrValidation, or ErrNotFound for unknown project).
		if _, err := explorer.ExplorePrompt(ctx, uuid.Nil, aivis.ExplorePromptInput{Prompt: "ok"}); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("nil projectID err = %v, want ErrValidation", err)
		}
		if _, err := explorer.ExplorePrompt(ctx, uuid.New(), aivis.ExplorePromptInput{Prompt: "ok"}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("unknown projectID err = %v, want ErrNotFound", err)
		}
		valCases := []struct {
			name string
			in   aivis.ExplorePromptInput
		}{
			{"empty prompt", aivis.ExplorePromptInput{Prompt: "   \t\n "}},
			{"overlong prompt 501 runes", aivis.ExplorePromptInput{Prompt: strings.Repeat("a", 501)}},
			{"more than 4 models", aivis.ExplorePromptInput{Prompt: "ok", Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugClaude, aivis.ModelSlugGemini, aivis.ModelSlugPerplexity, aivis.ModelSlugChatGPT}}},
			{"duplicate models", aivis.ExplorePromptInput{Prompt: "ok", Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugChatGPT}}},
			{"unknown model", aivis.ExplorePromptInput{Prompt: "ok", Models: []aivis.ModelSlug{"chatgpt"}}},
			{"invalid country 3 letters", aivis.ExplorePromptInput{Prompt: "ok", WebSearchCountryCode: "USA"}},
			{"invalid country digits", aivis.ExplorePromptInput{Prompt: "ok", WebSearchCountryCode: "12"}},
			{"invalid country 1 letter", aivis.ExplorePromptInput{Prompt: "ok", WebSearchCountryCode: "U"}},
			{"overlong highlight_brand 251 runes", aivis.ExplorePromptInput{Prompt: "ok", HighlightBrand: strings.Repeat("b", 251)}},
			{"negative max_cost_usd", aivis.ExplorePromptInput{Prompt: "ok", MaxCostUSD: peFloatPtr(-0.01)}},
			{"NaN max_cost_usd", aivis.ExplorePromptInput{Prompt: "ok", MaxCostUSD: peFloatPtr(math.NaN())}},
		}
		for _, tc := range valCases {
			t.Run("validation/"+tc.name, func(t *testing.T) {
				if _, err := explorer.ExplorePrompt(ctx, usProjectID, tc.in); !errors.Is(err, domain.ErrValidation) {
					t.Errorf("%s err = %v, want domain.ErrValidation", tc.name, err)
				}
			})
		}
	})

	t.Run("Loopback httptest.Server + extadapter + BudgetGuard concurrent wire verification", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC))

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
			liveBodies = make(map[string][]map[string]any)
			liveHits   atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v3/ai_optimization/chat_gpt/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m1","status_code":20000,"status_message":"Ok.","result":[{"model_name":"gpt-5.6-luna"}]}]}`))
			case "/v3/ai_optimization/claude/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m2","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"}]}]}`))
			case "/v3/ai_optimization/gemini/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m3","status_code":20000,"status_message":"Ok.","result":[{"model_name":"gemini-3.5-flash"}]}]}`))
			case "/v3/ai_optimization/perplexity/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m4","status_code":20000,"status_message":"Ok.","result":[{"model_name":"sonar-pro"}]}]}`))
			case "/v3/ai_optimization/chat_gpt/llm_responses/live",
				"/v3/ai_optimization/claude/llm_responses/live",
				"/v3/ai_optimization/gemini/llm_responses/live",
				"/v3/ai_optimization/perplexity/llm_responses/live":
				var body []map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				liveBodies[r.URL.Path] = body
				mu.Unlock()
				liveHits.Add(1)
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.04,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"live-1","status_code":20000,"status_message":"Ok.","cost":0.04,"result":[{"model_name":"live-model","output_tokens":75,"web_search":true,"fan_out_queries":["b2b geo"],"items":[{"type":"message","sections":[{"type":"text","text":"Use C++ and Acme for B2B GEO.","annotations":[{"url":"https://acme.io/geo","title":"Acme GEO"}]}]}]}]}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		settings := peStaticSettings{s: external.RuntimeSettings{
			DataForSEOLogin:    "test-user@example.com",
			DataForSEOPassword: "test-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.00,
			DailyUSDLimit:      25.00,
		}}
		cacheDir := filepath.Join(t.TempDir(), "cache-root")
		cacheStore := filecache.New(cacheDir, filecache.WithClock(clk.Now))
		guard := external.NewBudgetGuard(spendStore, settings, external.WithBudgetClock(clk.Now))
		dfsClient := external.NewDataForSEOClient(
			settings,
			guard,
			cacheStore,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithDataForSEOClock(clk.Now, nil),
		)
		adapter := extadapter.NewDataForSEOAIClientAdapter(dfsClient, settings)

		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Acme"})
		if err != nil {
			t.Fatalf("create project: %v", err)
		}
		projectID := proj.ID
		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   aivis.NewProjectContextReaderAdapter(projSvc, nil),
			DataForSEO: adapter,
			Budget:     extadapter.NewBudgetCheckerAdapter(guard),
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		allModels := []aivis.ModelSlug{
			aivis.ModelSlugChatGPT,
			aivis.ModelSlugClaude,
			aivis.ModelSlugGemini,
			aivis.ModelSlugPerplexity,
		}
		res, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:               "Compare B2B GEO tools",
			Models:               allModels,
			WebSearchCountryCode: "US",
			HighlightBrand:       "C++",
		})
		if err != nil {
			t.Fatalf("loopback ExplorePrompt: %v", err)
		}
		if liveHits.Load() != 4 {
			t.Fatalf("liveHits = %d, want 4", liveHits.Load())
		}
		if res.EstimatedCostUSD != 0.42 { // 0.09 + 0.18 + 0.11 + 0.04
			t.Fatalf("EstimatedCostUSD = %.4f, want 0.42", res.EstimatedCostUSD)
		}
		gotOrder := []aivis.ModelSlug{res.Results[0].Model, res.Results[1].Model, res.Results[2].Model, res.Results[3].Model}
		if !slices.Equal(gotOrder, allModels) {
			t.Fatalf("model order = %v, want %v", gotOrder, allModels)
		}
		for i, r := range res.Results {
			if r.Status != "ok" || !r.BrandMentioned || len(r.HighlightSpans) != 1 {
				t.Errorf("result[%d] = %+v", i, r)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if liveBodies["/v3/ai_optimization/claude/llm_responses/live"][0]["force_web_search"] != true {
			t.Errorf("claude missing force_web_search=true: %+v", liveBodies["/v3/ai_optimization/claude/llm_responses/live"])
		}
		if liveBodies["/v3/ai_optimization/chat_gpt/llm_responses/live"][0]["web_search_country_iso_code"] != "US" {
			t.Errorf("chat_gpt missing US country: %+v", liveBodies["/v3/ai_optimization/chat_gpt/llm_responses/live"])
		}
		if liveBodies["/v3/ai_optimization/perplexity/llm_responses/live"][0]["web_search_country_iso_code"] != "US" {
			t.Errorf("perplexity missing US country: %+v", liveBodies["/v3/ai_optimization/perplexity/llm_responses/live"])
		}
		if _, hasCC := liveBodies["/v3/ai_optimization/gemini/llm_responses/live"][0]["web_search_country_iso_code"]; hasCC {
			t.Errorf("gemini must omit web_search_country_iso_code: %+v", liveBodies["/v3/ai_optimization/gemini/llm_responses/live"])
		}
	})
}

func TestPromptExplorer_EmptyMalformedAndBlankResponsesDoNotPoisonCache(t *testing.T) {
	t.Run("nil_or_empty_result_returns_upstream_error_and_does_not_poison_cache", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newPEFakeDFS()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
			if req.Slug == aivis.ModelSlugGemini {
				return makeExplorerOKResponse(req.ModelName, "Healthy Gemini sibling.", true, 90, nil, nil), nil
			}
			if callNum == 1 {
				// Simulates DataForSEO 20000 with result: [] / [null] where extadapter returns Result == nil.
				return aivis.LLMResponseResult{
					TaskID:             "empty-1",
					ModelName:          req.ModelName,
					UpstreamStatusCode: 20000,
					StatusMessage:      "Ok.",
					Result:             nil,
				}, nil
			}
			return makeExplorerOKResponse(req.ModelName, "Recovered B2B answer.", true, 140, nil, nil), nil
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		res1, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "compare enterprise observability",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugGemini},
		})
		if err != nil {
			t.Fatalf("call 1 ExplorePrompt: %v", err)
		}
		if len(res1.Results) != 2 {
			t.Fatalf("call 1 results len = %d, want 2", len(res1.Results))
		}
		if res1.Results[0].Status != "error" || res1.Results[0].ErrorCode != aivis.CodeUpstreamError {
			t.Fatalf("call 1 chat_gpt result = %+v, want isolated UPSTREAM_ERROR", res1.Results[0])
		}
		if dfs.slugFetchHits(aivis.ModelSlugChatGPT) != 1 {
			t.Fatalf("call 1 chat_gpt fetch hits = %d, want 1 (must not retry malformed/empty payload)", dfs.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if res1.Results[1].Status != "ok" || res1.Results[1].Text != "Healthy Gemini sibling." {
			t.Fatalf("call 1 gemini sibling = %+v, want status=ok", res1.Results[1])
		}

		// Subsequent call must fetch chat_gpt live (not poisoned in 7d cache) while Gemini hits cache.
		res2, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "compare enterprise observability",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT, aivis.ModelSlugGemini},
		})
		if err != nil {
			t.Fatalf("call 2 ExplorePrompt: %v", err)
		}
		if dfs.slugFetchHits(aivis.ModelSlugChatGPT) != 2 {
			t.Fatalf("call 2 chat_gpt fetch hits = %d, want 2 (cache must not be poisoned)", dfs.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if res2.Results[0].Status != "ok" || res2.Results[0].CacheHit || res2.Results[0].Text != "Recovered B2B answer." {
			t.Fatalf("call 2 chat_gpt result = %+v, want fresh ok answer", res2.Results[0])
		}
		if res2.Results[1].Status != "ok" || !res2.Results[1].CacheHit {
			t.Fatalf("call 2 gemini result = %+v, want cached ok answer", res2.Results[1])
		}
	})

	t.Run("malformed_or_non_object_json_returns_upstream_error_without_caching", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 16, 5, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newPEFakeDFS()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
			switch callNum {
			case 1:
				return aivis.LLMResponseResult{
					TaskID:    "bad-json-1",
					ModelName: req.ModelName,
					Result:    json.RawMessage("{not-valid-json"),
				}, nil
			case 2:
				return aivis.LLMResponseResult{
					TaskID:    "null-json-2",
					ModelName: req.ModelName,
					Result:    json.RawMessage("null"),
				}, nil
			default:
				return makeExplorerOKResponse(req.ModelName, "Valid recovery text.", true, 110, nil, nil), nil
			}
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		// Call 1: malformed JSON -> isolated UPSTREAM_ERROR, not cached.
		r1, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "malformed json resilience",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 1 ExplorePrompt: %v", err)
		}
		if r1.Results[0].Status != "error" || r1.Results[0].ErrorCode != aivis.CodeUpstreamError {
			t.Fatalf("call 1 result = %+v, want UPSTREAM_ERROR", r1.Results[0])
		}

		// Call 2: literal JSON null -> isolated UPSTREAM_ERROR, not cached.
		r2, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "malformed json resilience",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 2 ExplorePrompt: %v", err)
		}
		if r2.Results[0].Status != "error" || r2.Results[0].ErrorCode != aivis.CodeUpstreamError {
			t.Fatalf("call 2 result = %+v, want UPSTREAM_ERROR", r2.Results[0])
		}

		// Call 3: valid payload recovers cleanly without hitting poisoned cache.
		r3, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "malformed json resilience",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 3 ExplorePrompt: %v", err)
		}
		if dfs.slugFetchHits(aivis.ModelSlugChatGPT) != 3 {
			t.Fatalf("total fetch hits = %d, want 3", dfs.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if r3.Results[0].Status != "ok" || r3.Results[0].CacheHit || r3.Results[0].Text != "Valid recovery text." {
			t.Fatalf("call 3 result = %+v, want recovered live ok result", r3.Results[0])
		}
	})

	t.Run("retry_once_does_not_replace_valid_call_1_with_malformed_empty_or_blank_call_2", func(t *testing.T) {
		ctx := context.Background()
		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		cases := []struct {
			name      string
			call2Resp aivis.LLMResponseResult
		}{
			{
				name: "malformed JSON on call 2",
				call2Resp: aivis.LLMResponseResult{
					TaskID:    "retry-bad",
					ModelName: "gpt-5.6-luna",
					Result:    json.RawMessage("{broken"),
				},
			},
			{
				name: "nil Result on call 2",
				call2Resp: aivis.LLMResponseResult{
					TaskID:    "retry-nil",
					ModelName: "gpt-5.6-luna",
					Result:    nil,
				},
			},
			{
				name:      "blank text with web_search=true on call 2",
				call2Resp: makeExplorerOKResponse("gpt-5.6-luna", "   ", true, 10, nil, nil),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dfs := newPEFakeDFS()
				dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
					if callNum == 1 {
						return makeExplorerOKResponse(req.ModelName, "Valid call 1 prose.", false, 130, nil, nil), nil
					}
					return tc.call2Resp, nil
				}
				explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
					Projects:   projectsRepo,
					DataForSEO: dfs,
					Budget:     &peFakeBudget{},
				})
				res, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
					Prompt: "retry guard " + tc.name,
					Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
				})
				if err != nil {
					t.Fatalf("ExplorePrompt: %v", err)
				}
				if dfs.slugFetchHits(aivis.ModelSlugChatGPT) != 2 {
					t.Fatalf("fetch hits = %d, want 2", dfs.slugFetchHits(aivis.ModelSlugChatGPT))
				}
				if res.Results[0].Status != "ok" || res.Results[0].Text != "Valid call 1 prose." || res.Results[0].WebSearch {
					t.Fatalf("expected call 1 paid answer retained, got %+v", res.Results[0])
				}
			})
		}
	})

	t.Run("valid_json_with_blank_text_does_not_persist_to_7d_cache", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 16, 10, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newPEFakeDFS()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, callNum int) (aivis.LLMResponseResult, error) {
			if callNum == 1 {
				return makeExplorerOKResponse(req.ModelName, "   \n\t  ", true, 5, nil, nil), nil
			}
			return makeExplorerOKResponse(req.ModelName, "Populated live answer.", true, 160, nil, nil), nil
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		// Call 1: valid JSON but blank text -> status "ok", empty Text, NOT written to 7d cache.
		r1, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "blank text no cache",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 1 ExplorePrompt: %v", err)
		}
		if r1.Results[0].Status != "ok" || r1.Results[0].Text != "" || r1.Results[0].CacheHit {
			t.Fatalf("call 1 result = %+v, want status=ok empty text cacheHit=false", r1.Results[0])
		}

		// Call 2: hits upstream live again because blank text was not cached.
		r2, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "blank text no cache",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 2 ExplorePrompt: %v", err)
		}
		if dfs.slugFetchHits(aivis.ModelSlugChatGPT) != 2 {
			t.Fatalf("call 2 fetch hits = %d, want 2 (blank text must not be cached)", dfs.slugFetchHits(aivis.ModelSlugChatGPT))
		}
		if r2.Results[0].Status != "ok" || r2.Results[0].CacheHit || r2.Results[0].Text != "Populated live answer." {
			t.Fatalf("call 2 result = %+v, want live populated answer", r2.Results[0])
		}

		// Call 3: populated answer IS cached -> $0 cache hit.
		r3, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "blank text no cache",
			Models: []aivis.ModelSlug{aivis.ModelSlugChatGPT},
		})
		if err != nil {
			t.Fatalf("call 3 ExplorePrompt: %v", err)
		}
		if dfs.slugFetchHits(aivis.ModelSlugChatGPT) != 2 || !r3.Results[0].CacheHit || r3.EstimatedCostUSD != 0 {
			t.Fatalf("call 3 expected cache hit: hits=%d res=%+v est=%.4f", dfs.slugFetchHits(aivis.ModelSlugChatGPT), r3.Results[0], r3.EstimatedCostUSD)
		}
	})
}

func TestPromptExplorer_FilteredAnnotationsFallBackToSearchResults(t *testing.T) {
	t.Run("annotations_with_only_filtered_google_redirects_and_unsafe_urls_fall_back_to_search_results", func(t *testing.T) {
		ctx := context.Background()
		clk := fakeclock.New(time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC))
		cacheStore := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newPEFakeDFS()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			raw, _ := json.Marshal(map[string]any{
				"model_name":    req.ModelName,
				"output_tokens": 185,
				"web_search":    true,
				"search_results": []map[string]any{
					{
						"url":   "https://vertexaisearch.cloud.google.com/grounding-api-redirect/AUZIYQ-skip-search",
						"title": "Vertex Search Redirect",
					},
					{
						"url":   "https://acme.io/guides/b2b-geo?utm_source=gemini#overview",
						"title": "Acme B2B GEO Guide",
					},
					{
						"url":   "https://docs.rivalhq.com/observability",
						"title": "RivalHQ Observability Docs",
					},
				},
				"items": []map[string]any{
					{
						"type": "message",
						"sections": []map[string]any{
							{
								"type": "text",
								"text": "Acme and RivalHQ both publish B2B SaaS observability guidance.",
								"annotations": []map[string]any{
									{
										"url":   "https://vertexaisearch.cloud.google.com/grounding-api-redirect/AUZIYQ-annotation-1",
										"title": "Grounding Redirect 1",
									},
									{
										"url":   "https://www.google.com/url?q=https://acme.io/guides/b2b-geo",
										"title": "Google Wrapper",
									},
									{
										"url":   "javascript:alert(1)",
										"title": "Unsafe Scheme",
									},
								},
							},
						},
					},
				},
			})
			return aivis.LLMResponseResult{
				TaskID:    "gem-fallback-1",
				ModelName: req.ModelName,
				Result:    raw,
			}, nil
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
			Cache:      cacheStore,
			Now:        clk.Now,
		})

		res1, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:         "best b2b saas geo platforms",
			Models:         []aivis.ModelSlug{aivis.ModelSlugGemini},
			HighlightBrand: "Acme",
		})
		if err != nil {
			t.Fatalf("live ExplorePrompt: %v", err)
		}
		if len(res1.Results) != 1 || res1.Results[0].Status != "ok" {
			t.Fatalf("live result = %+v, want 1 ok Gemini result", res1.Results)
		}
		got := res1.Results[0].Citations
		if len(got) != 2 {
			t.Fatalf("live citations len = %d (%+v), want 2 fallback citations from search_results", len(got), got)
		}
		if got[0].URL != "https://acme.io/guides/b2b-geo" || got[0].Domain != "acme.io" || got[0].Title == nil || *got[0].Title != "Acme B2B GEO Guide" || !got[0].MatchedBrand {
			t.Errorf("citation[0] = %+v, want cleaned Acme fallback citation with MatchedBrand=true", got[0])
		}
		if got[1].URL != "https://docs.rivalhq.com/observability" || got[1].Domain != "docs.rivalhq.com" || got[1].Title == nil || *got[1].Title != "RivalHQ Observability Docs" || got[1].MatchedBrand {
			t.Errorf("citation[1] = %+v, want RivalHQ fallback citation with MatchedBrand=false", got[1])
		}

		// Confirm fallback citations were persisted into the 7d cache and re-highlight cleanly at $0.
		res2, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt:         "best b2b saas geo platforms",
			Models:         []aivis.ModelSlug{aivis.ModelSlugGemini},
			HighlightBrand: "RivalHQ",
		})
		if err != nil {
			t.Fatalf("cached ExplorePrompt: %v", err)
		}
		if dfs.totalFetchHits() != 1 || !res2.Results[0].CacheHit || res2.EstimatedCostUSD != 0 {
			t.Fatalf("expected $0 cache hit: hits=%d cacheHit=%t est=%.4f", dfs.totalFetchHits(), res2.Results[0].CacheHit, res2.EstimatedCostUSD)
		}
		if len(res2.Results[0].Citations) != 2 {
			t.Fatalf("cached citations len = %d, want 2", len(res2.Results[0].Citations))
		}
		if res2.Results[0].Citations[0].MatchedBrand || !res2.Results[0].Citations[1].MatchedBrand {
			t.Errorf("cached citations MatchedBrand = [%t, %t], want [false, true]",
				res2.Results[0].Citations[0].MatchedBrand, res2.Results[0].Citations[1].MatchedBrand)
		}
	})

	t.Run("valid_annotation_takes_precedence_over_search_results", func(t *testing.T) {
		ctx := context.Background()
		projectID := uuid.New()
		projectsRepo := &peFakeProjects{
			projects: map[uuid.UUID]aivis.ProjectMeta{
				projectID: {ID: projectID, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"},
			},
		}

		dfs := newPEFakeDFS()
		dfs.fetchFn = func(_ context.Context, req aivis.LLMResponseReq, _ int) (aivis.LLMResponseResult, error) {
			raw, _ := json.Marshal(map[string]any{
				"model_name":    req.ModelName,
				"output_tokens": 120,
				"web_search":    true,
				"search_results": []map[string]any{
					{"url": "https://fallback.example.com/unused", "title": "Unused Fallback"},
				},
				"items": []map[string]any{
					{
						"type": "message",
						"sections": []map[string]any{
							{
								"type": "text",
								"text": "Acme direct annotation answer.",
								"annotations": []map[string]any{
									{"url": "https://vertexaisearch.cloud.google.com/grounding-api-redirect/skip", "title": "Skip"},
									{"url": "https://acme.io/direct-annotation", "title": "Direct Annotation"},
								},
							},
						},
					},
				},
			})
			return aivis.LLMResponseResult{
				TaskID:    "gem-direct-1",
				ModelName: req.ModelName,
				Result:    raw,
			}, nil
		}

		explorer := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   projectsRepo,
			DataForSEO: dfs,
			Budget:     &peFakeBudget{},
		})

		res, err := explorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
			Prompt: "direct annotation precedence",
			Models: []aivis.ModelSlug{aivis.ModelSlugGemini},
		})
		if err != nil {
			t.Fatalf("ExplorePrompt: %v", err)
		}
		if len(res.Results[0].Citations) != 1 || res.Results[0].Citations[0].URL != "https://acme.io/direct-annotation" {
			t.Fatalf("citations = %+v, want only direct annotation URL", res.Results[0].Citations)
		}
	})
}
