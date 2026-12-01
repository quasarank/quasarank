package keywords_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type stubGSCSeedSource struct {
	mu        sync.Mutex
	seeds     []keywords.SuggestedKeyword
	connected bool
	err       error
	calls     int
}

func (s *stubGSCSeedSource) ListStrikingDistanceSeeds(_ context.Context, _ uuid.UUID) ([]keywords.SuggestedKeyword, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return nil, false, s.err
	}
	return slices.Clone(s.seeds), s.connected, nil
}

type stubTrackerTopicSource struct {
	mu     sync.Mutex
	topics []string
	err    error
	calls  int
}

func (s *stubTrackerTopicSource) ListActiveTrackerTopics(_ context.Context, _ uuid.UUID) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return slices.Clone(s.topics), nil
}

type stubWebsiteResearcher struct {
	mu          sync.Mutex
	result      projctx.WebsiteResearchResult
	err         error
	calls       int
	lastProjID  uuid.UUID
	lastWebsite string
	lastOpts    projctx.ResearchWebsiteOptions
	lastCallOpt external.CallOptions
}

func (s *stubWebsiteResearcher) Research(
	ctx context.Context,
	projectID uuid.UUID,
	website string,
	opts projctx.ResearchWebsiteOptions,
) (projctx.WebsiteResearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastProjID = projectID
	s.lastWebsite = website
	s.lastOpts = opts
	s.lastCallOpt = external.CallOptionsFromContext(ctx)
	if s.err != nil {
		return projctx.WebsiteResearchResult{}, s.err
	}
	return s.result, nil
}

func (s *stubWebsiteResearcher) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type keywordsDualBackend struct {
	name          string
	projSvc       *projects.Service
	repo          keywords.Repository
	spendStore    domain.SpendLedgerStore
	createProject func(t *testing.T, name string, domainName *string) projects.Project
}

func forEachKeywordsBackend(t *testing.T, fn func(t *testing.T, b keywordsDualBackend)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		ctx := context.Background()
		dbPath := testutil.NewTempSQLitePath(t)
		if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
			t.Fatalf("sqlite.MigrateUp: %v", err)
		}
		db, err := sqlite.OpenDB(ctx, dbPath, 4)
		if err != nil {
			t.Fatalf("sqlite.OpenDB: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })

		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		b := keywordsDualBackend{
			name:       "sqlite",
			projSvc:    projSvc,
			repo:       sqlite.NewKeywordsRepository(db),
			spendStore: sqlite.NewSpendLedgerStore(db),
			createProject: func(t *testing.T, name string, domainName *string) projects.Project {
				t.Helper()
				proj, err := projSvc.Create(context.Background(), projects.CreateProjectInput{
					Name:            name,
					Domain:          domainName,
					DefaultCountry:  strPtr("US"),
					LocationCode:    intPtr(2840),
					DefaultLanguage: strPtr("en"),
				})
				if err != nil {
					t.Fatalf("sqlite projSvc.Create: %v", err)
				}
				return proj
			},
		}
		fn(t, b)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := postgres.MigrateUp(ctx, dsn); err != nil {
			t.Fatalf("postgres.MigrateUp: %v", err)
		}
		pool, err := postgres.OpenPool(ctx, dsn, 6)
		if err != nil {
			t.Fatalf("postgres.OpenPool: %v", err)
		}
		t.Cleanup(pool.Close)

		projSvc := projects.NewService(postgres.NewProjectRepository(pool))
		b := keywordsDualBackend{
			name:       "postgres",
			projSvc:    projSvc,
			repo:       postgres.NewKeywordsRepository(pool),
			spendStore: postgres.NewSpendLedgerStore(pool),
			createProject: func(t *testing.T, name string, domainName *string) projects.Project {
				t.Helper()
				proj, err := projSvc.Create(context.Background(), projects.CreateProjectInput{
					Name:            name,
					Domain:          domainName,
					DefaultCountry:  strPtr("US"),
					LocationCode:    intPtr(2840),
					DefaultLanguage: strPtr("en"),
				})
				if err != nil {
					t.Fatalf("postgres projSvc.Create: %v", err)
				}
				t.Cleanup(func() {
					cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cleanCancel()
					_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, proj.ID)
				})
				return proj
			},
		}
		fn(t, b)
	})
}

func newBackendKeywordsService(
	t *testing.T,
	b keywordsDualBackend,
	baseURL string,
	gsc keywords.GSCSeedSource,
	tracker keywords.TrackerTopicSource,
	researcher keywords.WebsiteResearcher,
) (*keywords.Service, *fakeclock.Clock) {
	t.Helper()
	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

	var dfs *external.DataForSEOClient
	var guard *external.BudgetGuard
	if baseURL != "" {
		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				DataForSEOLogin:    "test-login@example.com",
				DataForSEOPassword: "test-password-0000",
				DataForSEOBaseURL:  baseURL,
				SingleCallUSDLimit: 5.0,
				DailyUSDLimit:      25.0,
			},
		}
		guard = external.NewBudgetGuard(b.spendStore, settings, external.WithBudgetClock(clk.Now))
		dfs = external.NewDataForSEOClient(
			settings,
			guard,
			cache,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithDataForSEOClock(clk.Now, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
		)
	}

	svc := keywords.NewService(keywords.ServiceOptions{
		Repo:              b.repo,
		Projects:          b.projSvc,
		Cache:             cache,
		DataForSEO:        dfs,
		BudgetGuard:       guard,
		GSCSeeds:          gsc,
		TrackerTopics:     tracker,
		WebsiteResearcher: researcher,
		Clock:             clk.Now,
		Sleep:             func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	return svc, clk
}

func TestSuggestions_GetAndGenerate(t *testing.T) {
	ctx := context.Background()

	t.Run("get_nil_gsc_merges_tracker_and_ai_keywords_at_zero_cost", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newTestKeywordsHarness(t, srv.URL(), nil, 10, 2)

		rawKeywords := strings.Join([]string{
			"  B2B   CRM  ",
			"four word long phrase excluded",
			"revenue operations",
			"sales pipeline",
			"lead scoring",
			"pipeline analytics",
			"deal desk",
			"cpq software",
			"forecasting tool",
			"sales enablement",
			"quota planning",
			"territory management",
			"account scoring",
		}, "\n")
		if _, err := h.projSvc.Update(ctx, h.project.ID, projects.ProjectUpdate{
			AIResearchKeywords: projects.OptionalStringValue(rawKeywords),
		}); err != nil {
			t.Fatalf("update ai_research_keywords: %v", err)
		}

		tracker := &stubTrackerTopicSource{
			topics: []string{"  Account   Scoring  ", "RevOps Platform", "too many words in tracker topic"},
		}
		svc := keywords.NewService(keywords.ServiceOptions{
			Repo:          h.repo,
			Projects:      h.projSvc,
			Cache:         h.cache,
			DataForSEO:    h.dfs,
			BudgetGuard:   h.guard,
			TrackerTopics: tracker,
			Clock:         h.clock.Now,
		})

		resp, err := svc.GetSuggested(ctx, h.project.ID)
		if err != nil {
			t.Fatalf("GetSuggested: %v", err)
		}
		if resp.SearchConsoleConnected {
			t.Fatalf("SearchConsoleConnected = true, want false when GSCSeeds is nil")
		}
		if resp.CanGenerate {
			t.Fatalf("CanGenerate = true, want false when topics exist")
		}
		if len(resp.Suggestions) != 10 {
			t.Fatalf("len(Suggestions) = %d, want 10: %+v", len(resp.Suggestions), resp.Suggestions)
		}
		seen := make(map[string]struct{}, len(resp.Suggestions))
		for i, s := range resp.Suggestions {
			if s.Reason != keywords.SuggestionFromYourSite {
				t.Fatalf("Suggestions[%d].Reason = %q, want %q", i, s.Reason, keywords.SuggestionFromYourSite)
			}
			if words := len(strings.Fields(s.Keyword)); words == 0 || words > 3 {
				t.Fatalf("Suggestions[%d].Keyword = %q has %d words, want 1..3", i, s.Keyword, words)
			}
			if s.Keyword != strings.ToLower(strings.TrimSpace(s.Keyword)) {
				t.Fatalf("Suggestions[%d].Keyword = %q not normalized", i, s.Keyword)
			}
			if _, dup := seen[s.Keyword]; dup {
				t.Fatalf("duplicate suggestion %q", s.Keyword)
			}
			seen[s.Keyword] = struct{}{}
		}
		if resp.Suggestions[0].Keyword != "account scoring" || resp.Suggestions[1].Keyword != "revops platform" {
			t.Fatalf("expected tracker topics merged first, got %+v", resp.Suggestions[:3])
		}
		if resp.Suggestions[2].Keyword != "b2b crm" {
			t.Fatalf("expected normalized 'b2b crm' at index 2, got %q", resp.Suggestions[2].Keyword)
		}
		srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("get_gsc_connected_and_error_degradation", func(t *testing.T) {
		h := newTestKeywordsHarness(t, "http://127.0.0.1:1", nil, 10, 2)
		if _, err := h.projSvc.Update(ctx, h.project.ID, projects.ProjectUpdate{
			AIResearchKeywords: projects.OptionalStringValue("b2b crm\nlead scoring"),
		}); err != nil {
			t.Fatalf("update project: %v", err)
		}

		gscOK := &stubGSCSeedSource{
			connected: true,
			seeds: []keywords.SuggestedKeyword{
				{Keyword: "  B2B CRM  ", Reason: keywords.SuggestionCloseToTopThree},
				{Keyword: "crm migration", Reason: keywords.SuggestionCloseToPageOne},
				{Keyword: "too many words here indeed", Reason: keywords.SuggestionCloseToPageOne},
			},
		}
		svcOK := keywords.NewService(keywords.ServiceOptions{
			Repo:     h.repo,
			Projects: h.projSvc,
			GSCSeeds: gscOK,
			Clock:    h.clock.Now,
		})
		resp, err := svcOK.GetSuggested(ctx, h.project.ID)
		if err != nil {
			t.Fatalf("GetSuggested connected: %v", err)
		}
		if !resp.SearchConsoleConnected {
			t.Fatalf("SearchConsoleConnected = false, want true")
		}
		want := []keywords.SuggestedKeyword{
			{Keyword: "b2b crm", Reason: keywords.SuggestionCloseToTopThree},
			{Keyword: "crm migration", Reason: keywords.SuggestionCloseToPageOne},
			{Keyword: "lead scoring", Reason: keywords.SuggestionFromYourSite},
		}
		if !slices.Equal(resp.Suggestions, want) {
			t.Fatalf("Suggestions = %+v, want %+v", resp.Suggestions, want)
		}

		// GSC error must degrade cleanly without failing GetSuggested.
		gscErr := &stubGSCSeedSource{err: errors.New("oauth token revoked")}
		svcErr := keywords.NewService(keywords.ServiceOptions{
			Repo:     h.repo,
			Projects: h.projSvc,
			GSCSeeds: gscErr,
			Clock:    h.clock.Now,
		})
		respErr, err := svcErr.GetSuggested(ctx, h.project.ID)
		if err != nil {
			t.Fatalf("GetSuggested on GSC error should degrade cleanly, got err: %v", err)
		}
		if respErr.SearchConsoleConnected {
			t.Fatalf("SearchConsoleConnected = true on GSC error, want false")
		}
		if len(respErr.Suggestions) != 2 {
			t.Fatalf("len(Suggestions) = %d, want 2 site seeds", len(respErr.Suggestions))
		}
	})

	t.Run("get_can_generate_flags_and_not_found", func(t *testing.T) {
		h := newTestKeywordsHarness(t, "http://127.0.0.1:1", nil, 10, 2)
		noDomProj, err := h.projSvc.Create(ctx, projects.CreateProjectInput{Name: "No Domain"})
		if err != nil {
			t.Fatalf("create no-domain project: %v", err)
		}

		// Domain == nil -> CanGenerate == false.
		respNoDom, err := h.svc.GetSuggested(ctx, noDomProj.ID)
		if err != nil {
			t.Fatalf("GetSuggested no-domain: %v", err)
		}
		if respNoDom.CanGenerate {
			t.Fatalf("CanGenerate = true when project.Domain == nil, want false")
		}
		if respNoDom.Suggestions == nil || len(respNoDom.Suggestions) != 0 {
			t.Fatalf("expected non-nil empty suggestions slice, got %#v", respNoDom.Suggestions)
		}

		// Domain != nil and no topics -> CanGenerate == true.
		respCanGen, err := h.svc.GetSuggested(ctx, h.project.ID)
		if err != nil {
			t.Fatalf("GetSuggested with domain & empty topics: %v", err)
		}
		if !respCanGen.CanGenerate {
			t.Fatalf("CanGenerate = false when domain present and topics empty, want true")
		}

		// Invalid/missing project -> validation / not found.
		if _, err := h.svc.GetSuggested(ctx, uuid.Nil); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("uuid.Nil err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.GetSuggested(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown project err = %v, want ErrNotFound", err)
		}
	})

	t.Run("generate_rejects_missing_domain_noops_when_populated_and_persists_newline_keywords", func(t *testing.T) {
		h := newTestKeywordsHarness(t, "http://127.0.0.1:1", nil, 10, 2)
		noDomProj, err := h.projSvc.Create(ctx, projects.CreateProjectInput{Name: "No Domain Project"})
		if err != nil {
			t.Fatalf("create no-domain project: %v", err)
		}

		researcher := &stubWebsiteResearcher{
			result: projctx.WebsiteResearchResult{
				Name:     "Acme",
				Domain:   "example.com",
				Overview: "B2B SaaS platform",
				SuggestedTopics: []projctx.SuggestedTopicDraft{
					{Name: "Revenue Operations", Prompts: []string{"p1", "p2", "p3", "p4", "p5"}},
					{Name: "B2B CRM", Prompts: []string{"p6", "p7", "p8", "p9", "p10"}},
				},
				SuggestedKeywords: []string{
					"b2b crm", // duplicate of topic
					"deal desk",
					"enterprise revenue intelligence platform", // > 3 words: persisted in ai_research_keywords, filtered in GetSuggested
				},
			},
		}
		svc := keywords.NewService(keywords.ServiceOptions{
			Repo:              h.repo,
			Projects:          h.projSvc,
			BudgetGuard:       h.guard,
			WebsiteResearcher: researcher,
			Clock:             h.clock.Now,
		})

		// 1. Missing domain -> ErrValidation, 0 researcher calls.
		if _, err := svc.GenerateSuggested(ctx, noDomProj.ID, keywords.GenerateSuggestedOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("missing domain err = %v, want ErrValidation", err)
		}
		if researcher.callCount() != 0 {
			t.Fatalf("researcher calls = %d, want 0", researcher.callCount())
		}

		// 2. EstimateOnly -> forwards SkipCompetitors=true, EstimateOnly=true, MaxCostUSD, ProjectID; writes 0 DB state.
		estResearcher := &stubWebsiteResearcher{
			err: &external.EstimateOnlyError{
				Estimate: external.CostEstimateReport{
					Operation:    "context.website_research",
					EstimatedUSD: 0.04,
				},
			},
		}
		svcEst := keywords.NewService(keywords.ServiceOptions{
			Repo:              h.repo,
			Projects:          h.projSvc,
			BudgetGuard:       h.guard,
			WebsiteResearcher: estResearcher,
			Clock:             h.clock.Now,
		})
		_, err = svcEst.GenerateSuggested(ctx, h.project.ID, keywords.GenerateSuggestedOptions{
			EstimateOnly: true,
			MaxCostUSD:   float64Ptr(0.50),
		})
		var estErr *external.EstimateOnlyError
		if !errors.As(err, &estErr) {
			t.Fatalf("EstimateOnly err = %v, want *external.EstimateOnlyError", err)
		}
		if !estResearcher.lastOpts.SkipCompetitors || !estResearcher.lastOpts.EstimateOnly {
			t.Fatalf("unexpected research opts: %+v", estResearcher.lastOpts)
		}
		if estResearcher.lastCallOpt.ProjectID == nil || *estResearcher.lastCallOpt.ProjectID != h.project.ID || !estResearcher.lastCallOpt.EstimateOnly {
			t.Fatalf("context call options missing D1 propagation: %+v", estResearcher.lastCallOpt)
		}
		afterEstProj, err := h.projSvc.Get(ctx, h.project.ID, false)
		if err != nil {
			t.Fatalf("get project after estimate: %v", err)
		}
		if afterEstProj.AIResearchKeywords != nil {
			t.Fatalf("EstimateOnly mutated ai_research_keywords: %q", *afterEstProj.AIResearchKeywords)
		}

		// 3. Nil WebsiteResearcher -> ErrExternalNotConfigured.
		svcNilResearcher := keywords.NewService(keywords.ServiceOptions{
			Repo:     h.repo,
			Projects: h.projSvc,
			Clock:    h.clock.Now,
		})
		if _, err := svcNilResearcher.GenerateSuggested(ctx, h.project.ID, keywords.GenerateSuggestedOptions{}); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("nil researcher err = %v, want ErrExternalNotConfigured", err)
		}

		// 4. Generate on empty ai_research_keywords -> calls WebsiteResearcher(SkipCompetitors: true) and persists newline-separated list.
		genResp, err := svc.GenerateSuggested(ctx, h.project.ID, keywords.GenerateSuggestedOptions{
			MaxCostUSD: float64Ptr(1.25),
		})
		if err != nil {
			t.Fatalf("GenerateSuggested: %v", err)
		}
		if !genResp.Generated {
			t.Fatalf("Generated = false, want true")
		}
		if researcher.callCount() != 1 {
			t.Fatalf("researcher calls = %d, want 1", researcher.callCount())
		}
		if !researcher.lastOpts.SkipCompetitors || researcher.lastOpts.EstimateOnly {
			t.Fatalf("lastOpts = %+v, want SkipCompetitors=true EstimateOnly=false", researcher.lastOpts)
		}
		if researcher.lastWebsite != "example.com" {
			t.Fatalf("lastWebsite = %q, want example.com", researcher.lastWebsite)
		}
		if researcher.lastCallOpt.ProjectID == nil || *researcher.lastCallOpt.ProjectID != h.project.ID {
			t.Fatalf("ctx ProjectID = %v, want %v", researcher.lastCallOpt.ProjectID, h.project.ID)
		}

		updatedProj, err := h.projSvc.Get(ctx, h.project.ID, false)
		if err != nil {
			t.Fatalf("get updated project: %v", err)
		}
		if updatedProj.AIResearchKeywords == nil {
			t.Fatalf("ai_research_keywords was not persisted")
		}
		wantFormatted := "Revenue Operations\nB2B CRM\ndeal desk\nenterprise revenue intelligence platform"
		if *updatedProj.AIResearchKeywords != wantFormatted {
			t.Fatalf("ai_research_keywords = %q, want %q", *updatedProj.AIResearchKeywords, wantFormatted)
		}
		wantSuggestions := []keywords.SuggestedKeyword{
			{Keyword: "revenue operations", Reason: keywords.SuggestionFromYourSite},
			{Keyword: "b2b crm", Reason: keywords.SuggestionFromYourSite},
			{Keyword: "deal desk", Reason: keywords.SuggestionFromYourSite},
		}
		if !slices.Equal(genResp.Suggestions, wantSuggestions) {
			t.Fatalf("Suggestions = %+v, want %+v", genResp.Suggestions, wantSuggestions)
		}

		// 5. Re-running GenerateSuggested when ai_research_keywords is non-empty -> clean no-op with 0 additional LLM calls.
		noopResp, err := svc.GenerateSuggested(ctx, h.project.ID, keywords.GenerateSuggestedOptions{})
		if err != nil {
			t.Fatalf("GenerateSuggested noop: %v", err)
		}
		if noopResp.Generated {
			t.Fatalf("noop Generated = true, want false")
		}
		if researcher.callCount() != 1 {
			t.Fatalf("researcher calls after noop = %d, want 1", researcher.callCount())
		}
		if !slices.Equal(noopResp.Suggestions, wantSuggestions) {
			t.Fatalf("noop Suggestions = %+v, want %+v", noopResp.Suggestions, wantSuggestions)
		}

		// 6. Decision D1: EstimateOnly when ai_research_keywords already populated returns EstimateOnlyError($0.00) with 0 LLM calls.
		_, err = svc.GenerateSuggested(ctx, h.project.ID, keywords.GenerateSuggestedOptions{EstimateOnly: true})
		var noopEstErr *external.EstimateOnlyError
		if !errors.As(err, &noopEstErr) || noopEstErr.Estimate.EstimatedUSD != 0 {
			t.Fatalf("populated EstimateOnly err = %v, want EstimateOnlyError($0)", err)
		}
		if researcher.callCount() != 1 {
			t.Fatalf("researcher calls after populated EstimateOnly = %d, want 1", researcher.callCount())
		}
	})
}

func TestTags_NormalizationPaletteDeterministicColorAndServiceCRUD(t *testing.T) {
	t.Run("normalize_tag_and_palette_validation", func(t *testing.T) {
		name, norm, err := keywords.NormalizeTag("  High   Intent  ")
		if err != nil {
			t.Fatalf("NormalizeTag valid: %v", err)
		}
		if name != "High Intent" || norm != "high intent" {
			t.Fatalf("NormalizeTag = (%q, %q), want (%q, %q)", name, norm, "High Intent", "high intent")
		}

		// Boundary: 64 runes OK, 65 runes rejected.
		tag64 := strings.Repeat("\u00e9", 64)
		if gotName, _, err := keywords.NormalizeTag(tag64); err != nil || gotName != tag64 {
			t.Fatalf("64-rune tag failed: name=%q err=%v", gotName, err)
		}
		tag65 := strings.Repeat("\u00e9", 65)
		if _, _, err := keywords.NormalizeTag(tag65); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("65-rune tag err = %v, want ErrValidation", err)
		}
		if _, _, err := keywords.NormalizeTag("   \t\n  "); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("blank tag err = %v, want ErrValidation", err)
		}

		// Exact 8-color palette.
		wantPalette := []string{"slate", "rose", "amber", "lime", "emerald", "sky", "violet", "fuchsia"}
		if !slices.Equal(keywords.TagColorPalette, wantPalette) {
			t.Fatalf("TagColorPalette = %v, want %v", keywords.TagColorPalette, wantPalette)
		}
		if got, err := keywords.ValidateTagColor(nil); err != nil || got != nil {
			t.Fatalf("ValidateTagColor(nil) = (%v, %v), want (nil, nil)", got, err)
		}
		for _, c := range wantPalette {
			got, err := keywords.ValidateTagColor(strPtr("  " + strings.ToUpper(c) + " "))
			if err != nil || got == nil || *got != c {
				t.Fatalf("ValidateTagColor(%q) = (%v, %v), want (%q, nil)", c, got, err, c)
			}
		}
		for _, bad := range []string{"", "   ", "blue", "red", "indigo", "cyan"} {
			if _, err := keywords.ValidateTagColor(strPtr(bad)); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("ValidateTagColor(%q) err = %v, want ErrValidation", bad, err)
			}
		}
	})

	t.Run("java_hash31_and_deterministic_tag_color", func(t *testing.T) {
		vectors := []struct {
			input         string
			hash          int32
			color         string
			wantNegNonMin bool
		}{
			{input: "", hash: 0, color: "slate"},
			{input: "abc", hash: 96354, color: "amber"},
			// Supplementary-plane code point U+1F680 -> UTF-16 [0xD83D, 0xDE80] -> 55357*31 + 56960 = 1773027.
			{input: "\U0001F680", hash: 1773027, color: "lime"},
			// Famous Java String.hashCode() == Integer.MIN_VALUE (-2147483648) vector; tests int64 abs safety.
			{input: "polygenelubricants", hash: math.MinInt32, color: "slate"},
			// Independently computed negative non-MinInt32 UUID hash vector: |-1885019005| % 8 == 5 -> "sky".
			{input: "f47ac10b-58cc-4372-a567-0e02b2c3d479", hash: -1885019005, color: "sky", wantNegNonMin: true},
		}
		for _, v := range vectors {
			gotHash := keywords.JavaHash31(v.input)
			if gotHash != v.hash {
				t.Fatalf("JavaHash31(%q) = %d, want %d", v.input, gotHash, v.hash)
			}
			if v.wantNegNonMin && !(gotHash < 0 && gotHash != math.MinInt32) {
				t.Fatalf("JavaHash31(%q) = %d, expected strictly negative non-MinInt32", v.input, gotHash)
			}
			gotColor := keywords.DeterministicTagColor(v.input)
			if !slices.Contains(keywords.TagColorPalette, gotColor) {
				t.Fatalf("DeterministicTagColor(%q) = %q not in palette", v.input, gotColor)
			}
			if gotColor != v.color {
				t.Fatalf("DeterministicTagColor(%q) = %q, want %q", v.input, gotColor, v.color)
			}
		}
	})

	forEachKeywordsBackend(t, func(t *testing.T, b keywordsDualBackend) {
		ctx := context.Background()
		svc, _ := newBackendKeywordsService(t, b, "", nil, nil, nil)
		projA := b.createProject(t, "Tags Project A", strPtr("alpha.example.com"))
		projB := b.createProject(t, "Tags Project B", strPtr("beta.example.com"))

		// Save validation boundaries.
		if _, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: projA.ID,
			Keywords:  nil,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("empty save err = %v, want ErrValidation", err)
		}
		tooMany := make([]string, keywords.MaxSaveKeywordsPerRequest+1)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("kw-%d", i)
		}
		if _, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: projA.ID,
			Keywords:  tooMany,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("501 keywords save err = %v, want ErrValidation", err)
		}
		if _, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: projA.ID,
			Keywords:  []string{"b2b crm"},
			TagMode:   "replace",
			TagNames:  nil,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("replace with empty tags err = %v, want ErrValidation", err)
		}

		// Save with tags + national metrics (relying on project default market resolution when loc/lang omitted).
		vol := 1400
		cpc := 3.75
		comp := 0.42
		kd := 38
		intent := "commercial"
		idsA, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: projA.ID,
			Keywords:  []string{"  B2B CRM  ", "sales analytics"},
			TagNames:  []string{"  High   Intent  ", "Blog"},
			TagMode:   "append",
			Metrics: []keywords.KeywordMetricUpsert{
				{
					Keyword:           "b2b crm",
					SearchVolume:      &vol,
					CPC:               &cpc,
					Competition:       &comp,
					KeywordDifficulty: &kd,
					Intent:            &intent,
				},
			},
		})
		if err != nil {
			t.Fatalf("Save projA: %v", err)
		}
		if len(idsA) != 2 {
			t.Fatalf("len(idsA) = %d, want 2", len(idsA))
		}

		idsB, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: projB.ID,
			Keywords:  []string{"other project kw"},
			TagNames:  []string{"Other Tag"},
		})
		if err != nil {
			t.Fatalf("Save projB: %v", err)
		}

		// Zero-cost ListSaved with filter, sort, NULLS LAST.
		page, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{
			ProjectID: projA.ID,
			TagNames:  []string{"high intent"},
			Sort:      "search_volume",
			Order:     "desc",
			Page:      1,
			PageSize:  50,
		})
		if err != nil {
			t.Fatalf("ListSaved: %v", err)
		}
		if page.TotalCount != 2 || len(page.Rows) != 2 {
			t.Fatalf("ListSaved total=%d len=%d, want 2", page.TotalCount, len(page.Rows))
		}
		if page.Rows[0].Keyword != "b2b crm" || page.Rows[0].SearchVolume == nil || *page.Rows[0].SearchVolume != 1400 {
			t.Fatalf("expected b2b crm with vol 1400 first (NULLS LAST), got %+v", page.Rows[0])
		}
		if page.Rows[1].Keyword != "sales analytics" || page.Rows[1].SearchVolume != nil {
			t.Fatalf("expected sales analytics with nil vol second, got %+v", page.Rows[1])
		}

		// ListTags + UpdateTag (color validation + rename + cross-project isolation).
		tagsA, err := svc.ListTags(ctx, projA.ID)
		if err != nil {
			t.Fatalf("ListTags: %v", err)
		}
		if len(tagsA) != 2 {
			t.Fatalf("len(tagsA) = %d, want 2", len(tagsA))
		}
		highIntentTag := tagsA[1] // sorted by normalized_name: "blog", "high intent"
		if highIntentTag.NormalizedName != "high intent" {
			t.Fatalf("tagsA = %+v, expected high intent at index 1", tagsA)
		}

		// Invalid color rejected.
		if _, err := svc.UpdateTag(ctx, projA.ID, highIntentTag.ID, keywords.UpdateTagInput{
			ColorSet: true,
			Color:    strPtr("neon-blue"),
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("UpdateTag invalid color err = %v, want ErrValidation", err)
		}

		// Cross-project UpdateTag & DeleteTag rejected with ErrNotFound.
		if _, err := svc.UpdateTag(ctx, projB.ID, highIntentTag.ID, keywords.UpdateTagInput{
			ColorSet: true,
			Color:    strPtr("sky"),
		}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project UpdateTag err = %v, want ErrNotFound", err)
		}
		if err := svc.DeleteTag(ctx, projB.ID, highIntentTag.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project DeleteTag err = %v, want ErrNotFound", err)
		}

		// Valid color update and rename, then clear color back to nil.
		updatedTag, err := svc.UpdateTag(ctx, projA.ID, highIntentTag.ID, keywords.UpdateTagInput{
			Name:     strPtr("  Priority   BOFU  "),
			ColorSet: true,
			Color:    strPtr("sky"),
		})
		if err != nil {
			t.Fatalf("UpdateTag valid: %v", err)
		}
		if updatedTag.Name != "Priority BOFU" || updatedTag.NormalizedName != "priority bofu" || updatedTag.Color == nil || *updatedTag.Color != "sky" {
			t.Fatalf("updatedTag = %+v", updatedTag)
		}
		clearedTag, err := svc.UpdateTag(ctx, projA.ID, highIntentTag.ID, keywords.UpdateTagInput{
			ColorSet: true,
			Color:    nil,
		})
		if err != nil || clearedTag.Color != nil {
			t.Fatalf("UpdateTag clear color: tag=%+v err=%v", clearedTag, err)
		}

		// ListSaved validation boundaries.
		if _, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID, Page: -1}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListSaved Page=-1 err = %v, want ErrValidation", err)
		}
		if _, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID, PageSize: 501}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListSaved PageSize=501 err = %v, want ErrValidation", err)
		}
		if _, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID, MinVolume: intPtr(-1)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListSaved MinVolume=-1 err = %v, want ErrValidation", err)
		}
		if _, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID, MaxDifficulty: intPtr(101)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListSaved MaxDifficulty=101 err = %v, want ErrValidation", err)
		}

		// DeleteTag while assigned MUST fail with domain.ErrTagInUse.
		if err := svc.DeleteTag(ctx, projA.ID, highIntentTag.ID); !errors.Is(err, domain.ErrTagInUse) {
			t.Fatalf("DeleteTag while assigned err = %v, want domain.ErrTagInUse", err)
		}

		// ManageTags boundaries + cross-project isolation + detaching tag.
		tooManyIDs := make([]uuid.UUID, keywords.MaxRemoveOrTagKeywordIDs+1)
		for i := range tooManyIDs {
			tooManyIDs[i] = uuid.New()
		}
		if _, err := svc.ManageTags(ctx, keywords.ManageTagsInput{
			ProjectID:       projA.ID,
			SavedKeywordIDs: tooManyIDs,
			AddTagNames:     []string{"x"},
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ManageTags >2000 err = %v, want ErrValidation", err)
		}
		if _, err := svc.RemoveSaved(ctx, projA.ID, tooManyIDs); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("RemoveSaved >2000 err = %v, want ErrValidation", err)
		}

		// Cross-project RemoveSaved must not delete projB's keyword.
		deletedCross, err := svc.RemoveSaved(ctx, projA.ID, idsB)
		if err != nil {
			t.Fatalf("RemoveSaved cross-project err: %v", err)
		}
		if deletedCross != 0 {
			t.Fatalf("RemoveSaved cross-project deleted %d rows, want 0", deletedCross)
		}

		// Detach tag from all projA saved keywords, then DeleteTag succeeds.
		detachRes, err := svc.ManageTags(ctx, keywords.ManageTagsInput{
			ProjectID:       projA.ID,
			SavedKeywordIDs: idsA,
			RemoveTagIDs:    []uuid.UUID{highIntentTag.ID},
		})
		if err != nil {
			t.Fatalf("ManageTags detach: %v", err)
		}
		if detachRes.RemovedAssignments != 2 {
			t.Fatalf("RemovedAssignments = %d, want 2", detachRes.RemovedAssignments)
		}
		if err := svc.DeleteTag(ctx, projA.ID, highIntentTag.ID); err != nil {
			t.Fatalf("DeleteTag after detach failed: %v", err)
		}

		// Save with tag_mode="replace" replaces existing tags cleanly.
		if _, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: projA.ID,
			Keywords:  []string{"b2b crm"},
			TagNames:  []string{"Replaced Tag"},
			TagMode:   "replace",
		}); err != nil {
			t.Fatalf("Save replace: %v", err)
		}
		afterReplace, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{
			ProjectID: projA.ID,
			Search:    "b2b crm",
		})
		if err != nil {
			t.Fatalf("ListSaved after replace: %v", err)
		}
		if len(afterReplace.Rows) != 1 || len(afterReplace.Rows[0].Tags) != 1 || afterReplace.Rows[0].Tags[0].NormalizedName != "replaced tag" {
			t.Fatalf("tags after replace = %+v, want only 'replaced tag'", afterReplace.Rows)
		}
	})
}

func TestCSV_RoundTripBOMFormulaInjectionAndAtomicFailure(t *testing.T) {
	t.Run("export_saved_bom_owasp_rfc4180_and_research_localized", func(t *testing.T) {
		vol := 1200
		cpc := 4.5
		comp := 0.333
		kd := 42
		intent := "commercial"
		fetchedAt := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

		rows := []keywords.SavedKeywordRow{
			{
				Keyword:           "=SUM(A1)",
				SearchVolume:      &vol,
				CPC:               &cpc,
				Competition:       &comp,
				KeywordDifficulty: &kd,
				Intent:            &intent,
				FetchedAt:         &fetchedAt,
				Tags: []keywords.SavedKeywordTag{
					{Name: "high-intent"},
					{Name: "blog"},
				},
			},
			{Keyword: "+cmd"},
			{Keyword: "-1"},
			{Keyword: "@eval"},
			{Keyword: "\tindented"},
			{Keyword: "\rcarriage"},
			{Keyword: "\nnewline"},
			{
				Keyword: "b2b, \"quoted\" crm",
				Tags:    []keywords.SavedKeywordTag{{Name: "=danger-tag"}},
			},
		}

		var buf bytes.Buffer
		if err := keywords.ExportSavedKeywordsCSV(&buf, rows, true); err != nil {
			t.Fatalf("ExportSavedKeywordsCSV: %v", err)
		}
		raw := buf.Bytes()

		// Leading UTF-8 BOM.
		if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Fatalf("missing UTF-8 BOM prefix")
		}
		withoutBOM := raw[3:]
		// Verify LF line endings (no CRLF row endings).
		if bytes.Contains(withoutBOM, []byte("\r\n")) {
			t.Fatalf("exported CSV must use LF line endings, not CRLF")
		}

		r := csv.NewReader(bytes.NewReader(withoutBOM))
		records, err := r.ReadAll()
		if err != nil {
			t.Fatalf("csv.ReadAll exported saved CSV: %v", err)
		}
		wantHeader := []string{"Keyword", "Volume", "CPC", "Competition", "Score", "Intent", "Tags", "Fetched At"}
		if !slices.Equal(records[0], wantHeader) {
			t.Fatalf("header = %q, want %q", records[0], wantHeader)
		}
		wantRow1 := []string{"'=SUM(A1)", "1200", "4.50", "0.33", "42", "commercial", "blog, high-intent", "2026-11-24T10:00:00Z"}
		if !slices.Equal(records[1], wantRow1) {
			t.Fatalf("row1 = %q, want %q", records[1], wantRow1)
		}
		if records[2][0] != "'+cmd" || records[3][0] != "'-1" || records[4][0] != "'@eval" {
			t.Fatalf("OWASP formula prefixes wrong: %q %q %q", records[2][0], records[3][0], records[4][0])
		}
		if records[5][0] != "'\tindented" || records[6][0] != "'\rcarriage" || records[7][0] != "'\nnewline" {
			t.Fatalf("OWASP whitespace/control prefixes wrong: %q %q %q", records[5][0], records[6][0], records[7][0])
		}
		// Null metrics must export as empty string "".
		if records[2][1] != "" || records[2][2] != "" || records[2][3] != "" || records[2][4] != "" || records[2][5] != "" || records[2][6] != "" || records[2][7] != "" {
			t.Fatalf("null metric row should export empty cells, got %q", records[2])
		}
		if records[8][0] != `b2b, "quoted" crm` || records[8][6] != "'=danger-tag" {
			t.Fatalf("quoted/tag row = %q", records[8])
		}
		// Verify raw RFC 4180 escaping of comma & quotes.
		if !bytes.Contains(withoutBOM, []byte(`"b2b, ""quoted"" crm"`)) {
			t.Fatalf("expected RFC 4180 escaped quoted field in raw CSV:\n%s", string(withoutBOM))
		}

		// ExportResearchCSV national vs localized 6-column headers.
		resRows := []keywords.KeywordResearchRow{
			{
				Keyword:           "=formula kw",
				SearchVolume:      &vol,
				CPC:               &cpc,
				Competition:       &comp,
				KeywordDifficulty: &kd,
				Intent:            "commercial",
			},
		}
		var natBuf bytes.Buffer
		if err := keywords.ExportResearchCSV(&natBuf, resRows, "", false); err != nil {
			t.Fatalf("ExportResearchCSV national: %v", err)
		}
		if bytes.HasPrefix(natBuf.Bytes(), []byte{0xEF, 0xBB, 0xBF}) {
			t.Fatalf("includeBOM=false must not emit BOM")
		}
		natRecs, err := csv.NewReader(bytes.NewReader(natBuf.Bytes())).ReadAll()
		if err != nil {
			t.Fatalf("parse national research CSV: %v", err)
		}
		wantNatHeader := []string{"Keyword", "Volume", "CPC", "Competition", "Score", "Intent"}
		if !slices.Equal(natRecs[0], wantNatHeader) {
			t.Fatalf("national research header = %q, want %q", natRecs[0], wantNatHeader)
		}
		if natRecs[1][0] != "'=formula kw" || natRecs[1][2] != "4.50" || natRecs[1][3] != "0.33" {
			t.Fatalf("national research row = %q", natRecs[1])
		}

		var locBuf bytes.Buffer
		if err := keywords.ExportResearchCSV(&locBuf, resRows, "Austin, Texas, United States", false); err != nil {
			t.Fatalf("ExportResearchCSV localized: %v", err)
		}
		locRecs, err := csv.NewReader(bytes.NewReader(locBuf.Bytes())).ReadAll()
		if err != nil {
			t.Fatalf("parse localized research CSV: %v", err)
		}
		wantLocHeader := []string{
			"Keyword",
			"Volume (Austin, Texas, United States)",
			"CPC (Austin, Texas, United States)",
			"Competition (Austin, Texas, United States)",
			"Score",
			"Intent",
		}
		if !slices.Equal(locRecs[0], wantLocHeader) {
			t.Fatalf("localized research header = %q, want %q", locRecs[0], wantLocHeader)
		}
	})

	t.Run("parse_headerless_plaintext_dedup_and_validation_errors", func(t *testing.T) {
		plain := "\xEF\xBB\xBF\nkeyword\n\n  B2B CRM  \nkeywords\nb2b crm\nsales ops,ignored_col\nrevops\tignored_tab\n\"enterprise, \"\"quoted\"\" saas\"\n"
		recs, err := keywords.ParseImportKeywords([]byte(plain), 2840, "en", "  Imported   Batch ")
		if err != nil {
			t.Fatalf("ParseImportKeywords plain: %v", err)
		}
		wantKWs := []string{"b2b crm", "sales ops", "revops", `enterprise, "quoted" saas`}
		if len(recs) != len(wantKWs) {
			t.Fatalf("len(recs) = %d, want %d: %+v", len(recs), len(wantKWs), recs)
		}
		for i, wantKW := range wantKWs {
			if recs[i].Keyword != wantKW {
				t.Fatalf("recs[%d].Keyword = %q, want %q", i, recs[i].Keyword, wantKW)
			}
			if !slices.Equal(recs[i].TagNames, []string{"Imported Batch"}) {
				t.Fatalf("recs[%d].TagNames = %q, want [Imported Batch]", i, recs[i].TagNames)
			}
		}

		// Oversized raw CSV (> 5 MiB) rejected upfront.
		oversized := bytes.Repeat([]byte("a"), keywords.MaxCSVImportBytes+1)
		if _, err := keywords.ParseImportKeywords(oversized, 2840, "en", ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("oversized err = %v, want ErrValidation", err)
		}

		// Structured CSV validation errors must cite exact 1-based line number and column name.
		badCases := []struct {
			name    string
			csvText string
			wantSub []string
		}{
			{
				name:    "negative volume",
				csvText: "Keyword,Volume\nok kw,10\nbad kw,-5\n",
				wantSub: []string{"line 3", "volume"},
			},
			{
				name:    "negative cpc",
				csvText: "Keyword,CPC\nok kw,1.5\nbad kw,-0.1\n",
				wantSub: []string{"line 3", "cpc"},
			},
			{
				name:    "competition out of range",
				csvText: "Keyword,Competition\nbad kw,1.2\n",
				wantSub: []string{"line 2", "competition"},
			},
			{
				name:    "score out of range",
				csvText: "Keyword,Score\nok,50\nbad,150\n",
				wantSub: []string{"line 3", "score"},
			},
			{
				name:    "invalid intent",
				csvText: "Keyword,Intent\nbad,buy_now\n",
				wantSub: []string{"line 2", "intent"},
			},
			{
				name:    "malformed csv quote",
				csvText: "Keyword,Volume\nok,10\n\"unclosed,20\n",
				wantSub: []string{"line 3"},
			},
			{
				name:    "malformed structured header quote",
				csvText: "Keyword,\"Volume\nok,10\n",
				wantSub: []string{"line 1"},
			},
			{
				name:    "multiline quoted cell preserves exact physical line number",
				csvText: "Keyword,Score\n\"b2b\ncrm\",50\nok,40\nbad,150\n",
				wantSub: []string{"line 5", "score"},
			},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := keywords.ParseImportKeywords([]byte(tc.csvText), 2840, "en", "")
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("err = %v, want ErrValidation", err)
				}
				msg := strings.ToLower(err.Error())
				for _, sub := range tc.wantSub {
					if !strings.Contains(msg, strings.ToLower(sub)) {
						t.Fatalf("error %q missing %q", err.Error(), sub)
					}
				}
			})
		}

		// Structured CSV duplicate rows preserve first-seen order, union tags, and retain non-OWASP leading apostrophe.
		dupCSV := "Keyword,Volume,Tags\nB2B CRM,1200,\"blog, saas\"\n'90s crm,300,retro\nb2b crm,,\"High-Intent, Blog\"\n"
		dupRecs, err := keywords.ParseImportKeywords([]byte(dupCSV), 2840, "en", "imported")
		if err != nil {
			t.Fatalf("ParseImportKeywords structured dedup: %v", err)
		}
		if len(dupRecs) != 2 {
			t.Fatalf("len(dupRecs) = %d, want 2", len(dupRecs))
		}
		if dupRecs[0].Keyword != "b2b crm" || dupRecs[1].Keyword != "'90s crm" {
			t.Fatalf("unexpected order/keywords: %q, %q", dupRecs[0].Keyword, dupRecs[1].Keyword)
		}
		if dupRecs[0].Metric == nil || dupRecs[0].Metric.SearchVolume == nil || *dupRecs[0].Metric.SearchVolume != 1200 {
			t.Fatalf("duplicate blank metric row clobbered volume: %+v", dupRecs[0].Metric)
		}
		if !slices.Equal(dupRecs[0].TagNames, []string{"blog", "saas", "imported", "High-Intent"}) {
			t.Fatalf("unioned TagNames = %q, want [blog saas imported High-Intent]", dupRecs[0].TagNames)
		}
	})

	forEachKeywordsBackend(t, func(t *testing.T, b keywordsDualBackend) {
		ctx := context.Background()

		// Loopback dummyvendor server for FetchMetrics tests.
		dfsSrv := dummyvendor.New(t)
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo_v3",
			Name:       "csv-import-fetch-metrics-200",
			Provenance: "synthetic unit test fixture",
			Request: dummyvendor.RequestSpec{
				Method: http.MethodPost,
				Path:   "/v3/dataforseo_labs/google/keyword_overview/live",
			},
			Response: dummyvendor.ResponseSpec{
				Status: http.StatusOK,
				Headers: map[string]string{
					"Content-Type": "application/json",
				},
				Body: makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_overview", "live"},
					0.01224,
					map[string]any{
						"items": []map[string]any{
							{
								"keyword": "crm software",
								"keyword_info": map[string]any{
									"search_volume": 2400,
									"cpc":           6.25,
									"competition":   0.65,
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 54},
								"search_intent_info": map[string]any{"main_intent": "commercial"},
							},
						},
					},
				),
			},
		})

		svc, _ := newBackendKeywordsService(t, b, dfsSrv.URL(), nil, nil, nil)
		srcProj := b.createProject(t, "CSV Source", strPtr("src.example.com"))
		dstProj := b.createProject(t, "CSV Dest", strPtr("dst.example.com"))
		failProj := b.createProject(t, "CSV Atomic Fail", strPtr("fail.example.com"))
		estProj := b.createProject(t, "CSV Estimate Only", strPtr("est.example.com"))

		// 1. Save tricky OWASP formula + RFC 4180 + multi-tag + metrics + null-metrics rows in srcProj.
		vol := 1200
		cpc := 4.5
		comp := 0.33
		kd := 42
		intent := "commercial"
		fetchedAt := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

		if _, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: srcProj.ID,
			Keywords:  []string{"=sum(a1)", "+cmd", "-1", "@eval", `b2b, "quoted" crm`},
			TagNames:  []string{"high-intent", "blog"},
			Metrics: []keywords.KeywordMetricUpsert{
				{
					Keyword:           "=sum(a1)",
					SearchVolume:      &vol,
					CPC:               &cpc,
					Competition:       &comp,
					KeywordDifficulty: &kd,
					Intent:            &intent,
					FetchedAt:         fetchedAt,
				},
			},
		}); err != nil {
			t.Fatalf("Save srcProj formula rows: %v", err)
		}
		if _, err := svc.Save(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: srcProj.ID,
			Keywords:  []string{"null metrics kw"},
		}); err != nil {
			t.Fatalf("Save srcProj null-metrics row: %v", err)
		}

		// Export with BOM = true.
		var exported bytes.Buffer
		exportedCount, err := svc.ExportSavedKeywords(ctx, keywords.SavedKeywordListFilter{
			ProjectID: srcProj.ID,
			Sort:      "keyword",
			Order:     "asc",
		}, &exported, true)
		if err != nil {
			t.Fatalf("ExportSavedKeywords: %v", err)
		}
		if exportedCount != 6 {
			t.Fatalf("exportedCount = %d, want 6", exportedCount)
		}
		if !bytes.HasPrefix(exported.Bytes(), []byte{0xEF, 0xBB, 0xBF}) {
			t.Fatalf("ExportSavedKeywords did not emit UTF-8 BOM")
		}

		// Import exported CSV into dstProj — verify 100% lossless round-trip without OWASP apostrophe corruption!
		impRes, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID: dstProj.ID,
			RawCSV:    exported.Bytes(),
		})
		if err != nil {
			t.Fatalf("ImportKeywords round-trip: %v", err)
		}
		if impRes.ImportedCount != 6 || len(impRes.SavedKeywordIDs) != 6 || impRes.MetricsRefreshed != 0 {
			t.Fatalf("impRes = %+v, want ImportedCount=6 MetricsRefreshed=0", impRes)
		}

		dstPage, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{
			ProjectID: dstProj.ID,
			Sort:      "keyword",
			Order:     "asc",
			PageSize:  50,
		})
		if err != nil {
			t.Fatalf("ListSaved dstProj: %v", err)
		}
		byKW := make(map[string]keywords.SavedKeywordRow, len(dstPage.Rows))
		for _, row := range dstPage.Rows {
			byKW[row.Keyword] = row
		}
		for _, wantKW := range []string{"=sum(a1)", "+cmd", "-1", "@eval", `b2b, "quoted" crm`, "null metrics kw"} {
			if _, ok := byKW[wantKW]; !ok {
				t.Fatalf("round-trip missing keyword %q; got keys: %v", wantKW, dstPage.Rows)
			}
		}
		eqRow := byKW["=sum(a1)"]
		if eqRow.SearchVolume == nil || *eqRow.SearchVolume != 1200 ||
			eqRow.CPC == nil || math.Abs(*eqRow.CPC-4.50) > 1e-6 ||
			eqRow.Competition == nil || math.Abs(*eqRow.Competition-0.33) > 1e-6 ||
			eqRow.KeywordDifficulty == nil || *eqRow.KeywordDifficulty != 42 ||
			eqRow.Intent == nil || *eqRow.Intent != "commercial" ||
			eqRow.FetchedAt == nil || !eqRow.FetchedAt.UTC().Equal(fetchedAt) {
			t.Fatalf("round-trip metrics mismatch for =sum(a1): %+v", eqRow)
		}
		var eqTagNames []string
		for _, tg := range eqRow.Tags {
			eqTagNames = append(eqTagNames, tg.NormalizedName)
		}
		slices.Sort(eqTagNames)
		if !slices.Equal(eqTagNames, []string{"blog", "high-intent"}) {
			t.Fatalf("round-trip tags = %v, want [blog high-intent]", eqTagNames)
		}
		nullRow := byKW["null metrics kw"]
		if nullRow.SearchVolume != nil || nullRow.CPC != nil || nullRow.Competition != nil || nullRow.KeywordDifficulty != nil || nullRow.Intent != nil || nullRow.FetchedAt != nil {
			t.Fatalf("null metrics row should stay nil metrics, got %+v", nullRow)
		}

		// 2. Duplicate rows in structured CSV union tags cleanly + localized 6-column research CSV ignores local Volume/CPC/Competition while retaining national Score & Intent.
		var locResearch bytes.Buffer
		localVol := 9999
		localCPC := 9.99
		localComp := 0.88
		natKD := 61
		if err := keywords.ExportResearchCSV(&locResearch, []keywords.KeywordResearchRow{
			{
				Keyword:           "austin crm",
				SearchVolume:      &localVol,
				CPC:               &localCPC,
				Competition:       &localComp,
				KeywordDifficulty: &natKD,
				Intent:            "transactional",
			},
		}, "Austin, Texas, United States", true); err != nil {
			t.Fatalf("ExportResearchCSV localized: %v", err)
		}
		locImp, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID:  dstProj.ID,
			RawCSV:     locResearch.Bytes(),
			DefaultTag: "local-import",
		})
		if err != nil {
			t.Fatalf("ImportKeywords localized research CSV: %v", err)
		}
		if locImp.ImportedCount != 1 {
			t.Fatalf("locImp.ImportedCount = %d, want 1", locImp.ImportedCount)
		}
		locPage, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{
			ProjectID: dstProj.ID,
			Search:    "austin crm",
		})
		if err != nil || len(locPage.Rows) != 1 {
			t.Fatalf("ListSaved austin crm: page=%+v err=%v", locPage, err)
		}
		locRow := locPage.Rows[0]
		if locRow.SearchVolume != nil || locRow.CPC != nil || locRow.Competition != nil {
			t.Fatalf("localized volume/cpc/competition must NOT pollute national keyword_metrics: %+v", locRow)
		}
		if locRow.KeywordDifficulty == nil || *locRow.KeywordDifficulty != 61 || locRow.Intent == nil || *locRow.Intent != "transactional" {
			t.Fatalf("expected national KD=61 and intent=transactional retained from localized CSV: %+v", locRow)
		}

		// 3. Reject > 2,000 unique keywords with 0 DB writes.
		var overCap bytes.Buffer
		overCap.WriteString("Keyword\n")
		for i := 1; i <= keywords.MaxCSVImportKeywords+1; i++ {
			fmt.Fprintf(&overCap, "cap-kw-%04d\n", i)
		}
		if _, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID: failProj.ID,
			RawCSV:    overCap.Bytes(),
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf(">2000 keywords err = %v, want ErrValidation", err)
		}
		afterOverCap, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: failProj.ID})
		if err != nil || afterOverCap.TotalCount != 0 {
			t.Fatalf("expected 0 DB rows after >2000 rejection, got total=%d err=%v", afterOverCap.TotalCount, err)
		}

		// 4. 1,000-row CSV with invalid score=150 on exact line 600 -> atomic failure mentioning "line 600" & "score" and 0 rows committed.
		var bad1000 bytes.Buffer
		bad1000.WriteString("Keyword,Volume,CPC,Competition,Score,Intent,Tags,Fetched At\n") // line 1
		for line := 2; line <= 1001; line++ {
			score := 45
			if line == 600 {
				score = 150
			}
			fmt.Fprintf(&bad1000, "bulk-kw-%04d,500,1.25,0.40,%d,informational,bulk,2026-11-24T10:00:00Z\n", line, score)
		}
		_, err = svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID: failProj.ID,
			RawCSV:    bad1000.Bytes(),
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("line 600 bad score err = %v, want ErrValidation", err)
		}
		errLower := strings.ToLower(err.Error())
		if !strings.Contains(errLower, "line 600") || !strings.Contains(errLower, "score") {
			t.Fatalf("error %q must cite 'line 600' and 'score'", err.Error())
		}
		afterAtomicFail, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: failProj.ID})
		if err != nil || afterAtomicFail.TotalCount != 0 {
			t.Fatalf("atomic failure committed %d rows, want 0 (err=%v)", afterAtomicFail.TotalCount, err)
		}

		// 5. FetchMetrics=true + EstimateOnly=true on malformed CSV must still validate CSV first (0 egress, 0 writes).
		if _, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID:    estProj.ID,
			RawCSV:       bad1000.Bytes(),
			FetchMetrics: true,
			EstimateOnly: true,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("EstimateOnly malformed CSV err = %v, want ErrValidation", err)
		}

		// 6. FetchMetrics=true + EstimateOnly=true on valid CSV -> *external.EstimateOnlyError with 0 rows written & 0 egress.
		_, err = svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID:    estProj.ID,
			RawCSV:       []byte("Keyword\ncrm software\n"),
			FetchMetrics: true,
			EstimateOnly: true,
		})
		var estErr *external.EstimateOnlyError
		if !errors.As(err, &estErr) {
			t.Fatalf("FetchMetrics EstimateOnly err = %v, want *external.EstimateOnlyError", err)
		}
		if estErr.Estimate.EstimatedUSD <= 0 {
			t.Fatalf("EstimateOnly EstimatedUSD = %v, want > 0", estErr.Estimate.EstimatedUSD)
		}
		afterEst, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: estProj.ID})
		if err != nil || afterEst.TotalCount != 0 {
			t.Fatalf("EstimateOnly committed %d rows, want 0 (err=%v)", afterEst.TotalCount, err)
		}
		dfsSrv.AssertPositiveCallBudget(t, 0)

		// 7. FetchMetrics=true + tight MaxCostUSD -> ErrBudgetExceeded, 0 rows written, 0 egress.
		if _, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID:    estProj.ID,
			RawCSV:       []byte("Keyword\ncrm software\n"),
			FetchMetrics: true,
			MaxCostUSD:   float64Ptr(0.0001),
		}); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("tight MaxCostUSD err = %v, want ErrBudgetExceeded", err)
		}
		afterBudgetFail, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: estProj.ID})
		if err != nil || afterBudgetFail.TotalCount != 0 {
			t.Fatalf("budget rejection committed %d rows, want 0 (err=%v)", afterBudgetFail.TotalCount, err)
		}
		dfsSrv.AssertPositiveCallBudget(t, 0)

		// 8. FetchMetrics=true happy path persists rows and refreshes metrics (1 positive upstream call).
		fetchRes, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID:    estProj.ID,
			RawCSV:       []byte("Keyword\ncrm software\n"),
			FetchMetrics: true,
		})
		if err != nil {
			t.Fatalf("ImportKeywords FetchMetrics happy path: %v", err)
		}
		if fetchRes.ImportedCount != 1 || fetchRes.MetricsRefreshed != 1 {
			t.Fatalf("fetchRes = %+v, want ImportedCount=1 MetricsRefreshed=1", fetchRes)
		}
		refreshedPage, err := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: estProj.ID})
		if err != nil || len(refreshedPage.Rows) != 1 || refreshedPage.Rows[0].SearchVolume == nil || *refreshedPage.Rows[0].SearchVolume != 2400 {
			t.Fatalf("expected refreshed SearchVolume=2400, got %+v (err=%v)", refreshedPage.Rows, err)
		}
		dfsSrv.AssertPositiveCallBudget(t, 1)

		// 9. ExportSavedKeywords paginates cleanly beyond 500 rows and writes 0 bytes on unknown project 404.
		var unknownBuf bytes.Buffer
		if n, err := svc.ExportSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: uuid.New()}, &unknownBuf, true); !errors.Is(err, domain.ErrNotFound) || n != 0 || unknownBuf.Len() != 0 {
			t.Fatalf("ExportSavedKeywords unknown project: n=%d bytes=%d err=%v, want 0/0/ErrNotFound", n, unknownBuf.Len(), err)
		}

		bigProj := b.createProject(t, "CSV Paginated Export", strPtr("big.example.com"))
		var bigInput bytes.Buffer
		bigInput.WriteString("Keyword\n")
		for i := 1; i <= 550; i++ {
			fmt.Fprintf(&bigInput, "paged-kw-%04d\n", i)
		}
		if _, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID: bigProj.ID,
			RawCSV:    bigInput.Bytes(),
		}); err != nil {
			t.Fatalf("ImportKeywords 550 rows: %v", err)
		}
		var bigExport bytes.Buffer
		bigCount, err := svc.ExportSavedKeywords(ctx, keywords.SavedKeywordListFilter{
			ProjectID: bigProj.ID,
			Sort:      "keyword",
			Order:     "asc",
		}, &bigExport, false)
		if err != nil {
			t.Fatalf("ExportSavedKeywords 550 rows: %v", err)
		}
		if bigCount != 550 {
			t.Fatalf("bigCount = %d, want 550", bigCount)
		}
		bigCSVRecs, err := csv.NewReader(bytes.NewReader(bigExport.Bytes())).ReadAll()
		if err != nil || len(bigCSVRecs) != 551 {
			t.Fatalf("exported CSV records = %d (err=%v), want 551 (header + 550 rows)", len(bigCSVRecs), err)
		}
		if bigCSVRecs[1][0] != "paged-kw-0001" || bigCSVRecs[550][0] != "paged-kw-0550" {
			t.Fatalf("paginated export order wrong: first=%q last=%q", bigCSVRecs[1][0], bigCSVRecs[550][0])
		}
	})
}

func TestImportKeywords_PreFlightCredentialsAndMaxCostValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("FetchMetrics true with unconfigured DataForSEO credentials returns ErrExternalNotConfigured with 0 rows committed", func(t *testing.T) {
		dfsSrv := dummyvendor.New(t)
		h := newTestKeywordsHarness(t, dfsSrv.URL(), nil, 25.0, 5.0)

		// Wire a non-nil DataForSEOClient backed by empty credentials (matching production cli/root.go & cli/web.go).
		unconfiguredSettings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				DataForSEOLogin:    "",
				DataForSEOPassword: "",
				DataForSEOBaseURL:  dfsSrv.URL(),
				SingleCallUSDLimit: 5.0,
				DailyUSDLimit:      25.0,
			},
		}
		unconfiguredGuard := external.NewBudgetGuard(h.spendStore, unconfiguredSettings, external.WithBudgetClock(h.clock.Now))
		unconfiguredDFS := external.NewDataForSEOClient(
			unconfiguredSettings,
			unconfiguredGuard,
			h.cache,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithDataForSEOClock(h.clock.Now, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
		)
		svc := keywords.NewService(keywords.ServiceOptions{
			Repo:        h.repo,
			Projects:    h.projSvc,
			Cache:       h.cache,
			DataForSEO:  unconfiguredDFS,
			BudgetGuard: unconfiguredGuard,
			Clock:       h.clock.Now,
			Sleep:       func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		})

		_, err := svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
			ProjectID:    h.project.ID,
			RawCSV:       []byte("Keyword\nb2b crm software\n"),
			FetchMetrics: true,
		})
		if !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("ImportKeywords(FetchMetrics=true, unconfigured creds) err = %v, want ErrExternalNotConfigured", err)
		}
		after, listErr := svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: h.project.ID})
		if listErr != nil || after.TotalCount != 0 {
			t.Fatalf("expected 0 DB rows after unconfigured credentials rejection, got total=%d err=%v", after.TotalCount, listErr)
		}
		dfsSrv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("invalid MaxCostUSD (negative/NaN/Inf) returns ErrValidation with 0 rows committed", func(t *testing.T) {
		dfsSrv := dummyvendor.New(t)
		h := newTestKeywordsHarness(t, dfsSrv.URL(), nil, 25.0, 5.0)

		for _, tc := range []struct {
			name         string
			maxCost      float64
			fetchMetrics bool
		}{
			{name: "negative with fetch_metrics=false", maxCost: -0.5, fetchMetrics: false},
			{name: "negative with fetch_metrics=true", maxCost: -1.0, fetchMetrics: true},
			{name: "NaN with fetch_metrics=true", maxCost: math.NaN(), fetchMetrics: true},
			{name: "Inf with fetch_metrics=false", maxCost: math.Inf(1), fetchMetrics: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := h.svc.ImportKeywords(ctx, keywords.ImportKeywordsInput{
					ProjectID:    h.project.ID,
					RawCSV:       []byte("Keyword\nrevenue ops\n"),
					FetchMetrics: tc.fetchMetrics,
					MaxCostUSD:   float64Ptr(tc.maxCost),
				})
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("ImportKeywords(%s) err = %v, want ErrValidation", tc.name, err)
				}
			})
		}

		after, listErr := h.svc.ListSaved(ctx, keywords.SavedKeywordListFilter{ProjectID: h.project.ID})
		if listErr != nil || after.TotalCount != 0 {
			t.Fatalf("expected 0 DB rows after invalid MaxCostUSD rejections, got total=%d err=%v", after.TotalCount, listErr)
		}
		dfsSrv.AssertPositiveCallBudget(t, 0)
	})
}
