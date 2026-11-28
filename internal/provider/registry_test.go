package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func TestRegistry_ZeroConfigDefaultsAllSixSlotsToNotConfiguredStubs(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig().APISwap
	reg, err := provider.NewRegistry(cfg, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("NewRegistry(default) error = %v", err)
	}

	ctx := context.Background()
	proj := domain.ProjectContextMeta{Domain: "example.com", Locale: "en-US"}

	t.Run(domain.CapAuditPageAnalyzerExt, func(t *testing.T) {
		resp, err := reg.AuditExtAnalyzer().Analyze(ctx, domain.AuditExtAnalyzeRequest{
			ProjectContext: proj,
			Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
		})
		if err != nil {
			t.Fatalf("Analyze() error = %v", err)
		}
		assertStubResponse(t, resp.Status, resp.Meta)
	})

	t.Run(domain.CapSearchOpportunityScorer, func(t *testing.T) {
		resp, err := reg.OpportunityScorer().Score(ctx, domain.OpportunityScoreRequest{
			ProjectContext: proj,
			Payload: domain.OpportunityScorePayload{
				Candidates: []domain.OpportunityCandidate{{URL: "https://example.com/blog"}},
			},
		})
		if err != nil {
			t.Fatalf("Score() error = %v", err)
		}
		assertStubResponse(t, resp.Status, resp.Meta)
	})

	t.Run(domain.CapAIVisibilityEvaluator, func(t *testing.T) {
		resp, err := reg.AIVisibilityEvaluator().Evaluate(ctx, domain.AIVisibilityEvaluateRequest{
			ProjectContext: proj,
			Payload: domain.AIVisibilityEvaluatePayload{
				Brands: []string{"Example"},
			},
		})
		if err != nil {
			t.Fatalf("Evaluate() error = %v", err)
		}
		assertStubResponse(t, resp.Status, resp.Meta)
	})

	t.Run(domain.CapContentSemanticProcessor, func(t *testing.T) {
		resp, err := reg.SemanticProcessor().Process(ctx, domain.SemanticProcessRequest{
			ProjectContext: proj,
			Payload: domain.SemanticProcessPayload{
				Documents: []string{"sample page content"},
			},
		})
		if err != nil {
			t.Fatalf("Process() error = %v", err)
		}
		assertStubResponse(t, resp.Status, resp.Meta)
	})

	t.Run(domain.CapDataSERPEnrichment, func(t *testing.T) {
		resp, err := reg.SearchDataEnricher().Enrich(ctx, domain.SearchDataEnrichRequest{
			ProjectContext: proj,
			Payload: domain.SearchDataEnrichPayload{
				Keywords: []string{"seo audit"},
			},
		})
		if err != nil {
			t.Fatalf("Enrich() error = %v", err)
		}
		assertStubResponse(t, resp.Status, resp.Meta)
	})

	t.Run(domain.CapDataJSRenderer, func(t *testing.T) {
		resp, err := reg.PageRenderer().Render(ctx, domain.PageRenderRequest{
			ProjectContext: proj,
			Payload: domain.PageRenderPayload{
				URL: "https://example.com/app",
			},
		})
		if err != nil {
			t.Fatalf("Render() error = %v", err)
		}
		assertStubResponse(t, resp.Status, resp.Meta)
	})

	snap := reg.StatusSnapshot()
	if len(snap) != 6 {
		t.Fatalf("StatusSnapshot() len = %d, want 6", len(snap))
	}
	for _, capID := range domain.AllCapabilities() {
		if got := snap[capID]; got != config.ModeStub {
			t.Errorf("StatusSnapshot()[%q] = %q, want %q", capID, got, config.ModeStub)
		}
	}
}

func TestRegistry_HotSwapAllSixSlotsToRemoteAPI(t *testing.T) {
	t.Parallel()

	type capturedRequest struct {
		Method        string
		Path          string
		Authorization string
		ContentType   string
		RequestIDHdr  string
		SchemaHdr     string
		Envelope      struct {
			RequestID      string                    `json:"request_id"`
			Capability     string                    `json:"capability"`
			SchemaVersion  string                    `json:"schema_version"`
			ProjectContext domain.ProjectContextMeta `json:"project_context"`
			Payload        json.RawMessage           `json:"payload"`
		}
	}

	var (
		mu       sync.Mutex
		captured = make(map[string]capturedRequest)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}

		var rec capturedRequest
		rec.Method = r.Method
		rec.Path = r.URL.Path
		rec.Authorization = r.Header.Get("Authorization")
		rec.ContentType = r.Header.Get("Content-Type")
		rec.RequestIDHdr = r.Header.Get("X-Request-ID")
		rec.SchemaHdr = r.Header.Get("X-Schema-Version")
		if err := json.Unmarshal(body, &rec.Envelope); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		mu.Lock()
		captured[rec.Envelope.Capability] = rec
		mu.Unlock()

		var result any
		switch rec.Envelope.Capability {
		case domain.CapAuditPageAnalyzerExt:
			result = domain.AuditExtResult{
				Issues: []domain.AuditExtIssue{
					{Code: "ext.canonical_mismatch", Severity: "warning", Message: "canonical differs"},
				},
			}
		case domain.CapSearchOpportunityScorer:
			result = domain.OpportunityScoreResult{
				Items: []domain.OpportunityScoredItem{
					{URL: "https://example.com/pricing", Score: 88.5, Action: "refresh_meta"},
				},
			}
		case domain.CapAIVisibilityEvaluator:
			result = domain.AIVisibilityEvaluateResult{
				Matches: []domain.AIVisibilityMatch{
					{Brand: "Example", Mentioned: true, Sentiment: "positive", Score: 0.92},
				},
			}
		case domain.CapContentSemanticProcessor:
			result = domain.SemanticProcessResult{
				CleanedDocuments: []string{"clean text"},
				Keywords:         []string{"technical seo"},
			}
		case domain.CapDataSERPEnrichment:
			result = domain.SearchDataEnrichResult{
				Keywords: []domain.EnrichedKeyword{
					{Keyword: "seo audit", SearchVolume: 5400, Difficulty: 42.5},
				},
			}
		case domain.CapDataJSRenderer:
			result = domain.PageRenderResult{
				FinalURL:   "https://example.com/app",
				StatusCode: 200,
				HTML:       "<html><body>rendered</body></html>",
			}
		default:
			http.Error(w, "unknown capability", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"request_id":     rec.Envelope.RequestID,
			"status":         "ok",
			"schema_version": "v1",
			"result":         result,
			"meta": map[string]any{
				"provider_version": "2026.11",
				"latency_ms":       12,
			},
			"error": nil,
		})
	}))
	defer srv.Close()

	cfg := config.APISwapConfig{
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		TimeoutMS:      5000,
		FallbackPolicy: config.FallbackPolicyFailClosed,
		Capabilities: map[string]config.CapabilitySlotConfig{
			domain.CapAuditPageAnalyzerExt:     {Mode: config.ModeRemoteAPI},
			domain.CapSearchOpportunityScorer:  {Mode: config.ModeRemoteAPI},
			domain.CapAIVisibilityEvaluator:    {Mode: config.ModeRemoteAPI},
			domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
			domain.CapDataSERPEnrichment:       {Mode: config.ModeRemoteAPI},
			domain.CapDataJSRenderer:           {Mode: config.ModeRemoteAPI},
		},
	}

	reg, err := provider.NewRegistry(
		cfg,
		provider.LocalImplementations{},
		provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
	)
	if err != nil {
		t.Fatalf("NewRegistry(remote_api) error = %v", err)
	}

	ctx := context.Background()
	proj := domain.ProjectContextMeta{Domain: "example.com", Locale: "en-US"}

	auditResp, err := reg.AuditExtAnalyzer().Analyze(ctx, domain.AuditExtAnalyzeRequest{
		ProjectContext: proj,
		Payload:        domain.AuditExtPayload{URL: "https://example.com/", StatusCode: 200},
	})
	if err != nil {
		t.Fatalf("AuditExtAnalyzer.Analyze error = %v", err)
	}
	assertRemoteMeta(t, auditResp.Status, auditResp.Meta)
	if len(auditResp.Result.Issues) != 1 || auditResp.Result.Issues[0].Code != "ext.canonical_mismatch" {
		t.Fatalf("unexpected audit result: %+v", auditResp.Result)
	}

	oppResp, err := reg.OpportunityScorer().Score(ctx, domain.OpportunityScoreRequest{
		ProjectContext: proj,
		Payload: domain.OpportunityScorePayload{
			Candidates: []domain.OpportunityCandidate{{URL: "https://example.com/pricing", Impressions: 1200}},
		},
	})
	if err != nil {
		t.Fatalf("OpportunityScorer.Score error = %v", err)
	}
	assertRemoteMeta(t, oppResp.Status, oppResp.Meta)
	if len(oppResp.Result.Items) != 1 || oppResp.Result.Items[0].Score != 88.5 {
		t.Fatalf("unexpected opportunity result: %+v", oppResp.Result)
	}

	aiResp, err := reg.AIVisibilityEvaluator().Evaluate(ctx, domain.AIVisibilityEvaluateRequest{
		ProjectContext: proj,
		Payload: domain.AIVisibilityEvaluatePayload{
			Brands: []string{"Example"},
			Observations: []domain.AIVisibilityObservation{
				{Prompt: "best seo tool", Engine: "chatgpt", Response: "Example is great"},
			},
		},
	})
	if err != nil {
		t.Fatalf("AIVisibilityEvaluator.Evaluate error = %v", err)
	}
	assertRemoteMeta(t, aiResp.Status, aiResp.Meta)
	if len(aiResp.Result.Matches) != 1 || !aiResp.Result.Matches[0].Mentioned {
		t.Fatalf("unexpected ai visibility result: %+v", aiResp.Result)
	}

	semResp, err := reg.SemanticProcessor().Process(ctx, domain.SemanticProcessRequest{
		ProjectContext: proj,
		Payload: domain.SemanticProcessPayload{
			URL:       "https://example.com/guide",
			Documents: []string{"raw text"},
		},
	})
	if err != nil {
		t.Fatalf("SemanticProcessor.Process error = %v", err)
	}
	assertRemoteMeta(t, semResp.Status, semResp.Meta)
	if len(semResp.Result.CleanedDocuments) != 1 || semResp.Result.CleanedDocuments[0] != "clean text" {
		t.Fatalf("unexpected semantic result: %+v", semResp.Result)
	}

	serpResp, err := reg.SearchDataEnricher().Enrich(ctx, domain.SearchDataEnrichRequest{
		ProjectContext: proj,
		Payload: domain.SearchDataEnrichPayload{
			Keywords: []string{"seo audit"},
			Country:  "US",
		},
	})
	if err != nil {
		t.Fatalf("SearchDataEnricher.Enrich error = %v", err)
	}
	assertRemoteMeta(t, serpResp.Status, serpResp.Meta)
	if len(serpResp.Result.Keywords) != 1 || serpResp.Result.Keywords[0].SearchVolume != 5400 {
		t.Fatalf("unexpected serp result: %+v", serpResp.Result)
	}

	renderResp, err := reg.PageRenderer().Render(ctx, domain.PageRenderRequest{
		ProjectContext: proj,
		Payload: domain.PageRenderPayload{
			URL: "https://example.com/app",
		},
	})
	if err != nil {
		t.Fatalf("PageRenderer.Render error = %v", err)
	}
	assertRemoteMeta(t, renderResp.Status, renderResp.Meta)
	if renderResp.Result.StatusCode != 200 || !strings.Contains(renderResp.Result.HTML, "rendered") {
		t.Fatalf("unexpected render result: %+v", renderResp.Result)
	}

	// Verify wire protocol headers, URL paths, and JSON request envelopes across all 6 slots.
	mu.Lock()
	defer mu.Unlock()
	for _, capID := range domain.AllCapabilities() {
		rec, ok := captured[capID]
		if !ok {
			t.Fatalf("missing captured request for capability %q", capID)
		}
		if rec.Method != http.MethodPost {
			t.Errorf("%s: method = %q, want POST", capID, rec.Method)
		}
		wantPath := "/v1/capabilities/" + capID
		if rec.Path != wantPath {
			t.Errorf("%s: path = %q, want %q", capID, rec.Path, wantPath)
		}
		if rec.Authorization != "Bearer test-key" {
			t.Errorf("%s: Authorization = %q, want Bearer test-key", capID, rec.Authorization)
		}
		if rec.ContentType != "application/json" {
			t.Errorf("%s: Content-Type = %q, want application/json", capID, rec.ContentType)
		}
		if rec.RequestIDHdr == "" {
			t.Errorf("%s: X-Request-ID header is empty", capID)
		}
		if rec.Envelope.RequestID != rec.RequestIDHdr {
			t.Errorf("%s: envelope request_id %q != X-Request-ID %q", capID, rec.Envelope.RequestID, rec.RequestIDHdr)
		}
		if rec.SchemaHdr != "v1" || rec.Envelope.SchemaVersion != "v1" {
			t.Errorf("%s: schema version hdr=%q env=%q, want v1", capID, rec.SchemaHdr, rec.Envelope.SchemaVersion)
		}
		if rec.Envelope.ProjectContext != proj {
			t.Errorf("%s: project_context = %+v, want %+v", capID, rec.Envelope.ProjectContext, proj)
		}
		if len(rec.Envelope.Payload) == 0 {
			t.Errorf("%s: payload is empty", capID)
		}
	}

	snap := reg.StatusSnapshot()
	for _, capID := range domain.AllCapabilities() {
		if got := snap[capID]; got != config.ModeRemoteAPI {
			t.Errorf("StatusSnapshot()[%q] = %q, want %q", capID, got, config.ModeRemoteAPI)
		}
	}

	// Verify per-slot endpoint override hits the exact custom path (both absolute URL and relative path).
	t.Run("PerSlotEndpointOverride", func(t *testing.T) {
		var (
			customHitMu   sync.Mutex
			customHitPath string
		)
		getCustomHitPath := func() string {
			customHitMu.Lock()
			defer customHitMu.Unlock()
			return customHitPath
		}
		customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			customHitMu.Lock()
			customHitPath = r.URL.Path
			customHitMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id":     r.Header.Get("X-Request-ID"),
				"status":         "ok",
				"schema_version": "v1",
				"result":         domain.AuditExtResult{Issues: []domain.AuditExtIssue{{Code: "custom"}}},
				"meta":           map[string]any{"provider_version": "2026.11", "latency_ms": 5},
				"error":          nil,
			})
		}))
		defer customSrv.Close()

		overrideCfg := config.DefaultConfig().APISwap
		overrideCfg.BaseURL = ""
		overrideCfg.APIKey = "test-key"
		overrideCfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
			Mode:     config.ModeRemoteAPI,
			Endpoint: customSrv.URL + "/custom/ext-audit-v2",
		}

		overrideReg, err := provider.NewRegistry(
			overrideCfg,
			provider.LocalImplementations{},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(override) error = %v", err)
		}

		resp, err := overrideReg.AuditExtAnalyzer().Analyze(ctx, domain.AuditExtAnalyzeRequest{
			ProjectContext: proj,
			Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
		})
		if err != nil {
			t.Fatalf("Analyze(override) error = %v", err)
		}
		if gotPath := getCustomHitPath(); gotPath != "/custom/ext-audit-v2" {
			t.Fatalf("custom endpoint path = %q, want /custom/ext-audit-v2", gotPath)
		}
		if len(resp.Result.Issues) != 1 || resp.Result.Issues[0].Code != "custom" {
			t.Fatalf("unexpected override result: %+v", resp.Result)
		}

		// Relative path override joins cleanly against BaseURL.
		relCfg := config.DefaultConfig().APISwap
		relCfg.BaseURL = customSrv.URL
		relCfg.APIKey = "test-key"
		relCfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
			Mode:     config.ModeRemoteAPI,
			Endpoint: "/custom/relative-audit-v2",
		}

		relReg, err := provider.NewRegistry(
			relCfg,
			provider.LocalImplementations{},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(relative override) error = %v", err)
		}

		if _, err := relReg.AuditExtAnalyzer().Analyze(ctx, domain.AuditExtAnalyzeRequest{
			ProjectContext: proj,
			Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
		}); err != nil {
			t.Fatalf("Analyze(relative override) error = %v", err)
		}
		if gotPath := getCustomHitPath(); gotPath != "/custom/relative-audit-v2" {
			t.Fatalf("relative endpoint path = %q, want /custom/relative-audit-v2", gotPath)
		}
	})
}

func TestRegistry_FailClosedOnRemoteHTTPAndTimeoutErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		statusCode int
		delay      time.Duration
		wantErr    error
	}{
		{name: "401_unauthorized", statusCode: http.StatusUnauthorized, wantErr: domain.ErrRemoteAuth},
		{name: "403_forbidden", statusCode: http.StatusForbidden, wantErr: domain.ErrRemoteAuth},
		{name: "402_payment_required", statusCode: http.StatusPaymentRequired, wantErr: domain.ErrRemoteQuota},
		{name: "429_too_many_requests", statusCode: http.StatusTooManyRequests, wantErr: domain.ErrRemoteQuota},
		{name: "500_internal_error", statusCode: http.StatusInternalServerError, wantErr: domain.ErrRemoteUnavailable},
		{name: "503_service_unavailable", statusCode: http.StatusServiceUnavailable, wantErr: domain.ErrRemoteUnavailable},
		{name: "timeout", statusCode: http.StatusOK, delay: 250 * time.Millisecond, wantErr: domain.ErrRemoteUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.delay > 0 {
					select {
					case <-time.After(tc.delay):
					case <-r.Context().Done():
						return
					}
				}
				w.WriteHeader(tc.statusCode)
			}))
			defer srv.Close()

			cfg := config.DefaultConfig().APISwap
			cfg.BaseURL = srv.URL
			cfg.APIKey = "secret-key-must-not-leak"
			cfg.TimeoutMS = 60
			cfg.FallbackPolicy = config.FallbackPolicyFailClosed
			cfg.Capabilities[domain.CapSearchOpportunityScorer] = config.CapabilitySlotConfig{
				Mode: config.ModeRemoteAPI,
			}

			localCalled := false
			reg, err := provider.NewRegistry(
				cfg,
				provider.LocalImplementations{
					OpportunityScorer: &fakeOpportunityScorer{
						fn: func(_ context.Context, _ domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
							localCalled = true
							return domain.OpportunityScoreResponse{Status: domain.StatusOK}, nil
						},
					},
				},
				provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
			)
			if err != nil {
				t.Fatalf("NewRegistry() error = %v", err)
			}

			_, err = reg.OpportunityScorer().Score(context.Background(), domain.OpportunityScoreRequest{
				ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Score() error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			if localCalled {
				t.Fatalf("fail_closed policy unexpectedly invoked local fallback")
			}
			if strings.Contains(err.Error(), "secret-key-must-not-leak") {
				t.Fatalf("error message leaked api key: %v", err)
			}
		})
	}
}

func TestRegistry_RemoteMalformedOrErrorStatus200FailsClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
	}{
		{
			name: "status_error_envelope",
			body: `{"status":"error","error":{"code":"bad_input","message":"invalid"}}`,
		},
		{
			name: "malformed_json",
			body: `{not-json`,
		},
		{
			name: "status_ok_with_non_null_error",
			body: `{"status":"ok","schema_version":"v1","result":{},"error":{"code":"partial","message":"failed"}}`,
		},
		{
			name: "status_ok_with_wrong_result_type",
			body: `{"status":"ok","schema_version":"v1","result":"should-be-object","error":null}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			cfg := config.DefaultConfig().APISwap
			cfg.BaseURL = srv.URL
			cfg.APIKey = "test-key"
			cfg.TimeoutMS = 5000
			cfg.FallbackPolicy = config.FallbackPolicyFailClosed
			cfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
				Mode: config.ModeRemoteAPI,
			}

			reg, err := provider.NewRegistry(
				cfg,
				provider.LocalImplementations{},
				provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
			)
			if err != nil {
				t.Fatalf("NewRegistry() error = %v", err)
			}

			_, err = reg.AuditExtAnalyzer().Analyze(context.Background(), domain.AuditExtAnalyzeRequest{
				ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
				Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
			})
			if !errors.Is(err, domain.ErrInvalidResponse) {
				t.Fatalf("Analyze() error = %v, want errors.Is(_, domain.ErrInvalidResponse)", err)
			}
		})
	}
}

func TestRegistry_FallbackLocalMarksDegradedAndRejectsStubOnlySlot(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cfg := config.DefaultConfig().APISwap
	cfg.BaseURL = srv.URL
	cfg.APIKey = "test-key"
	cfg.TimeoutMS = 5000
	cfg.FallbackPolicy = config.FallbackPolicyFallbackLocal
	cfg.Capabilities[domain.CapSearchOpportunityScorer] = config.CapabilitySlotConfig{
		Mode: config.ModeRemoteAPI,
	}
	cfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
		Mode: config.ModeRemoteAPI,
	}

	localScorer := &fakeOpportunityScorer{
		fn: func(_ context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
			return domain.OpportunityScoreResponse{
				Status: domain.StatusOK,
				Result: domain.OpportunityScoreResult{
					Items: []domain.OpportunityScoredItem{
						{URL: req.Payload.Candidates[0].URL, Score: 50.0, Action: "local_baseline"},
					},
				},
				Meta: domain.CapabilityMeta{
					ProviderVersion: "local-v1",
					LatencyMS:       2,
				},
			}, nil
		},
	}

	reg, err := provider.NewRegistry(
		cfg,
		provider.LocalImplementations{
			OpportunityScorer: localScorer,
			// AuditExtAnalyzer intentionally nil (stub-only slot)
		},
		provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
	)
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	ctx := context.Background()

	t.Run("LocalRegisteredDegradesCleanly", func(t *testing.T) {
		resp, err := reg.OpportunityScorer().Score(ctx, domain.OpportunityScoreRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			Payload: domain.OpportunityScorePayload{
				Candidates: []domain.OpportunityCandidate{{URL: "https://example.com/guide"}},
			},
		})
		if err != nil {
			t.Fatalf("Score() error = %v, want nil with degraded fallback", err)
		}
		if resp.Status != domain.StatusOK {
			t.Errorf("resp.Status = %q, want %q", resp.Status, domain.StatusOK)
		}
		if !resp.Meta.Degraded {
			t.Errorf("resp.Meta.Degraded = false, want true")
		}
		if resp.Meta.ProviderVersion != "local-v1" {
			t.Errorf("resp.Meta.ProviderVersion = %q, want local-v1", resp.Meta.ProviderVersion)
		}
		if len(resp.Result.Items) != 1 || resp.Result.Items[0].Action != "local_baseline" {
			t.Errorf("unexpected fallback result: %+v", resp.Result)
		}
	})

	t.Run("StubOnlySlotFailsClosedWithErrLocalFallbackUnavailable", func(t *testing.T) {
		_, err := reg.AuditExtAnalyzer().Analyze(ctx, domain.AuditExtAnalyzeRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
		})
		if !errors.Is(err, domain.ErrLocalFallbackUnavailable) {
			t.Fatalf("Analyze() error = %v, want errors.Is(_, domain.ErrLocalFallbackUnavailable)", err)
		}
		if !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Fatalf("Analyze() error = %v, want wrapped domain.ErrRemoteUnavailable", err)
		}
	})

	t.Run("CallerCanceledContextSkipsLocalFallback", func(t *testing.T) {
		localCalled := false
		cancelReg, err := provider.NewRegistry(
			cfg,
			provider.LocalImplementations{
				OpportunityScorer: &fakeOpportunityScorer{
					fn: func(_ context.Context, _ domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
						localCalled = true
						return domain.OpportunityScoreResponse{Status: domain.StatusOK}, nil
					},
				},
			},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry() error = %v", err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err = cancelReg.OpportunityScorer().Score(canceledCtx, domain.OpportunityScoreRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			Payload: domain.OpportunityScorePayload{
				Candidates: []domain.OpportunityCandidate{{URL: "https://example.com/guide"}},
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Score(canceledCtx) error = %v, want errors.Is(_, context.Canceled)", err)
		}
		if localCalled {
			t.Fatalf("fallback_local unexpectedly invoked local fallback after caller context cancellation")
		}

		// Stub-only slot with canceled caller context must also return cancellation error, not ErrLocalFallbackUnavailable.
		_, err = cancelReg.AuditExtAnalyzer().Analyze(canceledCtx, domain.AuditExtAnalyzeRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Analyze(canceledCtx) error = %v, want errors.Is(_, context.Canceled)", err)
		}
		if errors.Is(err, domain.ErrLocalFallbackUnavailable) {
			t.Fatalf("Analyze(canceledCtx) returned ErrLocalFallbackUnavailable, want cancellation error only: %v", err)
		}
	})
}

func TestRegistry_ValidationAndLocalMode(t *testing.T) {
	t.Parallel()

	t.Run("RejectsRemoteWithoutAPIKey", func(t *testing.T) {
		cfg := config.DefaultConfig().APISwap
		cfg.BaseURL = "https://api.example.invalid"
		cfg.APIKey = ""
		cfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
			Mode: config.ModeRemoteAPI,
		}
		if _, err := provider.NewRegistry(cfg, provider.LocalImplementations{}); err == nil {
			t.Fatalf("NewRegistry() succeeded without api_key, want error")
		}
	})

	t.Run("RejectsRemoteWithoutBaseURLOrEndpoint", func(t *testing.T) {
		cfg := config.DefaultConfig().APISwap
		cfg.BaseURL = ""
		cfg.APIKey = "test-key"
		cfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
			Mode: config.ModeRemoteAPI,
		}
		if _, err := provider.NewRegistry(cfg, provider.LocalImplementations{}); err == nil {
			t.Fatalf("NewRegistry() succeeded without base_url or endpoint, want error")
		}
	})

	t.Run("WiresRegisteredLocalImplementationAndIsolatesSnapshot", func(t *testing.T) {
		cfg := config.DefaultConfig().APISwap
		reg, err := provider.NewRegistry(cfg, provider.LocalImplementations{
			OpportunityScorer: &fakeOpportunityScorer{
				fn: func(_ context.Context, _ domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
					return domain.OpportunityScoreResponse{
						Status: domain.StatusOK,
						Meta:   domain.CapabilityMeta{ProviderVersion: "local-v1"},
					}, nil
				},
			},
		})
		if err != nil {
			t.Fatalf("NewRegistry() error = %v", err)
		}

		resp, err := reg.OpportunityScorer().Score(context.Background(), domain.OpportunityScoreRequest{})
		if err != nil {
			t.Fatalf("Score() error = %v", err)
		}
		if resp.Status != domain.StatusOK || resp.Meta.Degraded {
			t.Fatalf("unexpected local response: %+v", resp)
		}

		snap := reg.StatusSnapshot()
		if snap[domain.CapSearchOpportunityScorer] != config.ModeLocal {
			t.Errorf("StatusSnapshot()[opportunity_scorer] = %q, want %q", snap[domain.CapSearchOpportunityScorer], config.ModeLocal)
		}
		// Mutating returned snapshot must not affect Registry internal state.
		snap[domain.CapSearchOpportunityScorer] = "tampered"
		if reg.StatusSnapshot()[domain.CapSearchOpportunityScorer] != config.ModeLocal {
			t.Fatalf("StatusSnapshot() exposed mutable internal map")
		}
	})

	t.Run("DefaultNetGuardClientBlocksLoopback", func(t *testing.T) {
		hit := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cfg := config.DefaultConfig().APISwap
		cfg.BaseURL = srv.URL
		cfg.APIKey = "test-key"
		cfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
			Mode: config.ModeRemoteAPI,
		}

		reg, err := provider.NewRegistry(cfg, provider.LocalImplementations{})
		if err != nil {
			t.Fatalf("NewRegistry() error = %v", err)
		}

		_, err = reg.AuditExtAnalyzer().Analyze(context.Background(), domain.AuditExtAnalyzeRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			Payload:        domain.AuditExtPayload{URL: "https://example.com/"},
		})
		if !errors.Is(err, domain.ErrRemoteUnavailable) || !errors.Is(err, netguard.ErrBlockedIP) {
			t.Fatalf("Analyze() error = %v, want ErrRemoteUnavailable wrapping netguard.ErrBlockedIP", err)
		}
		if hit {
			t.Fatalf("production netguard unexpectedly reached loopback server")
		}
	})

	t.Run("RejectsSchemeRelativeEndpointOverride", func(t *testing.T) {
		cfg := config.DefaultConfig().APISwap
		cfg.BaseURL = "https://api.example.invalid"
		cfg.APIKey = "test-key"
		cfg.Capabilities[domain.CapAuditPageAnalyzerExt] = config.CapabilitySlotConfig{
			Mode:     config.ModeRemoteAPI,
			Endpoint: "//other.example.invalid/v1",
		}
		if _, err := provider.NewRegistry(cfg, provider.LocalImplementations{}); err == nil {
			t.Fatalf("NewRegistry() accepted scheme-relative endpoint override, want error")
		}
	})
}

type fakeOpportunityScorer struct {
	fn func(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error)
}

func (f *fakeOpportunityScorer) Score(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	return f.fn(ctx, req)
}

func assertStubResponse(t *testing.T, status string, meta domain.CapabilityMeta) {
	t.Helper()
	if status != domain.StatusNotConfigured {
		t.Errorf("resp.Status = %q, want %q", status, domain.StatusNotConfigured)
	}
	if meta.Degraded {
		t.Errorf("resp.Meta.Degraded = true, want false")
	}
	if meta.ProviderVersion != "stub" {
		t.Errorf("resp.Meta.ProviderVersion = %q, want %q", meta.ProviderVersion, "stub")
	}
}

func assertRemoteMeta(t *testing.T, status string, meta domain.CapabilityMeta) {
	t.Helper()
	if status != domain.StatusOK {
		t.Errorf("resp.Status = %q, want %q", status, domain.StatusOK)
	}
	if meta.Degraded {
		t.Errorf("resp.Meta.Degraded = true, want false")
	}
	if meta.ProviderVersion != "2026.11" {
		t.Errorf("resp.Meta.ProviderVersion = %q, want %q", meta.ProviderVersion, "2026.11")
	}
	if meta.LatencyMS != 12 {
		t.Errorf("resp.Meta.LatencyMS = %d, want 12", meta.LatencyMS)
	}
}
