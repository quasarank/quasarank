package aivis_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

func TestEvaluator_HotSwapLocalRemoteFailClosedFallbackAndSemantic(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	projectID := uuid.New()
	obsID := uuid.New()
	promptID := uuid.New()
	answered := aivis.OutcomeStatusAnswered

	brands := []domain.AIVisibilityBrandSpec{
		{Name: "Acme", Domain: "acme.io", Aliases: []string{"Acme Cloud"}, IsTarget: true},
		{Name: "Beta", Domain: "beta.io", IsTarget: false},
		{Name: "Gamma", Domain: "gamma.io", IsTarget: false},
	}

	sources := []aivis.Source{
		{
			ID:            uuid.New(),
			ProjectID:     projectID,
			ObservationID: obsID,
			URL:           "https://docs.acme.io/mcp",
			Domain:        "docs.acme.io",
			Rank:          1,
			SourceOrigin:  aivis.SourceOriginReference,
		},
		{
			ID:            uuid.New(),
			ProjectID:     projectID,
			ObservationID: obsID,
			URL:           "https://beta.io/overview",
			Domain:        "beta.io",
			Rank:          2,
			SourceOrigin:  aivis.SourceOriginReference,
		},
	}

	answerText := "\U0001F50E Acme Cloud and https://beta.io/Beta are compared here."
	obs := aivis.Observation{
		ID:                obsID,
		ProjectID:         projectID,
		PromptID:          promptID,
		Engine:            aivis.EngineChatGPT,
		Branded:           false,
		CollectionStatus:  aivis.CollectionStatusCompleted,
		OutcomeStatus:     &answered,
		CleanedAnswerText: &answerText,
	}

	t.Run("default_local_evaluator_structured_and_legacy", func(t *testing.T) {
		t.Parallel()

		cfg := config.DefaultConfig().APISwap
		reg, err := provider.NewRegistry(cfg, provider.LocalImplementations{
			AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
		})
		if err != nil {
			t.Fatalf("NewRegistry(default) error = %v", err)
		}

		// Direct structured call returns StatusOK with exact spans and citations.
		evalResp, err := reg.AIVisibilityEvaluator().Evaluate(ctx, domain.AIVisibilityEvaluateRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "acme.io", Locale: "en-US"},
			Payload: domain.AIVisibilityEvaluatePayload{
				Brands:     []string{"Acme", "Beta", "Gamma"},
				BrandSpecs: brands,
				Observations: []domain.AIVisibilityObservation{
					{
						ObservationID: obsID.String(),
						Prompt:        "best b2b geo workbench",
						Engine:        string(aivis.EngineChatGPT),
						Response:      answerText,
						Citations:     []string{"https://docs.acme.io/mcp", "https://beta.io/overview"},
						OutcomeStatus: aivis.OutcomeStatusAnswered,
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("Evaluate(local) error = %v", err)
		}
		if evalResp.Status != domain.StatusOK {
			t.Fatalf("Status = %q, want %q", evalResp.Status, domain.StatusOK)
		}
		if evalResp.Meta.Degraded {
			t.Fatalf("Meta.Degraded = true, want false")
		}
		if len(evalResp.Result.Matches) != 3 {
			t.Fatalf("len(Matches) = %d, want 3", len(evalResp.Result.Matches))
		}
		// Acme: mentioned ("Acme Cloud" at UTF-16 [3, 13)) AND cited (docs.acme.io) -> "both".
		m0 := evalResp.Result.Matches[0]
		if !m0.Mentioned || !m0.Cited || m0.MatchSource != aivis.MatchSourceBoth {
			t.Fatalf("Acme match = %+v, want mentioned+cited (both)", m0)
		}
		if m0.FirstMentionOffset == nil || *m0.FirstMentionOffset != 3 {
			t.Fatalf("Acme FirstMentionOffset = %v, want 3", m0.FirstMentionOffset)
		}
		if !slices.Equal(m0.Spans, []domain.AIVisibilityTextSpan{{Start: 3, End: 13}}) {
			t.Fatalf("Acme Spans = %+v, want [{3 13}]", m0.Spans)
		}
		// Beta: URL https://beta.io/Beta masked -> NOT mentioned in prose, cited via beta.io -> "citation".
		m1 := evalResp.Result.Matches[1]
		if m1.Mentioned || !m1.Cited || m1.MatchSource != aivis.MatchSourceCitation {
			t.Fatalf("Beta match = %+v, want citation only", m1)
		}
		// Gamma: neither mentioned nor cited -> "none".
		m2 := evalResp.Result.Matches[2]
		if m2.Mentioned || m2.Cited || m2.MatchSource != aivis.MatchSourceNone {
			t.Fatalf("Gamma match = %+v, want none", m2)
		}

		// Legacy Iteration 1 Brands []string fallback (BrandSpecs empty).
		legacyResp, err := reg.AIVisibilityEvaluator().Evaluate(ctx, domain.AIVisibilityEvaluateRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "acme.io", Locale: "en-US"},
			Payload: domain.AIVisibilityEvaluatePayload{
				Brands: []string{"Acme", "MissingBrand"},
				Observations: []domain.AIVisibilityObservation{
					{Prompt: "best tool", Engine: "chatgpt", Response: "Acme is great."},
				},
			},
		})
		if err != nil {
			t.Fatalf("Evaluate(legacy) error = %v", err)
		}
		if legacyResp.Status != domain.StatusOK || len(legacyResp.Result.Matches) != 2 {
			t.Fatalf("legacy resp = %+v, want StatusOK with 2 matches", legacyResp)
		}
		if !legacyResp.Result.Matches[0].Mentioned || legacyResp.Result.Matches[1].Mentioned {
			t.Fatalf("legacy matches = %+v, want [true, false]", legacyResp.Result.Matches)
		}

		// EvaluateObservation end-to-end on default local registry (semantic_processor is stub).
		outcome, err := aivis.EvaluateObservation(ctx, reg, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(local) error = %v", err)
		}
		if outcome.EvaluatorMode != config.ModeLocal {
			t.Fatalf("EvaluatorMode = %q, want %q", outcome.EvaluatorMode, config.ModeLocal)
		}
		if outcome.Meta.Degraded || outcome.SemanticDegraded {
			t.Fatalf("unexpected degraded flags: meta=%v semantic=%v", outcome.Meta.Degraded, outcome.SemanticDegraded)
		}
		if len(outcome.SemanticKeywords) != 0 {
			t.Fatalf("SemanticKeywords = %v, want empty in stub mode", outcome.SemanticKeywords)
		}
		if len(outcome.Matches) != 3 {
			t.Fatalf("len(outcome.Matches) = %d, want 3", len(outcome.Matches))
		}
		if outcome.Matches[0].BrandName != "Acme" || outcome.Matches[0].BrandDomain != "acme.io" || !outcome.Matches[0].IsTargetBrand {
			t.Fatalf("copied point-in-time target match = %+v", outcome.Matches[0])
		}
		if outcome.Matches[0].MatchSource != aivis.MatchSourceBoth || outcome.Matches[1].MatchSource != aivis.MatchSourceCitation || outcome.Matches[2].MatchSource != aivis.MatchSourceNone {
			t.Fatalf("match sources = [%s, %s, %s], want [both, citation, none]", outcome.Matches[0].MatchSource, outcome.Matches[1].MatchSource, outcome.Matches[2].MatchSource)
		}
	})

	t.Run("remote_api_persists_custom_sentiment_score_and_spans", func(t *testing.T) {
		t.Parallel()

		var evalCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			var env struct {
				RequestID  string          `json:"request_id"`
				Capability string          `json:"capability"`
				Payload    json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal(body, &env); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if env.Capability != domain.CapAIVisibilityEvaluator {
				http.Error(w, "unexpected capability", http.StatusNotFound)
				return
			}
			evalCalls.Add(1)

			isTarget := true
			isComp := false
			offset := 3
			respBody := map[string]any{
				"request_id":     env.RequestID,
				"status":         domain.StatusOK,
				"schema_version": domain.SchemaVersionV1,
				"result": domain.AIVisibilityEvaluateResult{
					Matches: []domain.AIVisibilityMatch{
						{
							Brand:              "Acme",
							BrandDomain:        "acme.io",
							IsTargetBrand:      &isTarget,
							ObservationID:      obsID.String(),
							Mentioned:          true,
							Cited:              true,
							MatchSource:        aivis.MatchSourceBoth,
							FirstMentionOffset: &offset,
							Spans:              []domain.AIVisibilityTextSpan{{Start: 3, End: 13}},
							Sentiment:          "positive",
							Score:              0.92,
						},
						{
							Brand:         "Beta",
							BrandDomain:   "beta.io",
							IsTargetBrand: &isComp,
							ObservationID: obsID.String(),
							Mentioned:     false,
							Cited:         true,
							Sentiment:     "invalid_value_ignored",
						},
					},
				},
				"meta": map[string]any{
					"provider_version": "remote-eval-2.0",
					"latency_ms":       19,
				},
				"error": nil,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(respBody)
		}))
		defer srv.Close()

		cfg := config.APISwapConfig{
			BaseURL:        srv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFailClosed,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
			},
		}
		reg, err := provider.NewRegistry(
			cfg,
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(remote) error = %v", err)
		}

		outcome, err := aivis.EvaluateObservation(ctx, reg, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(remote) error = %v", err)
		}
		if evalCalls.Load() != 1 {
			t.Fatalf("remote evaluator calls = %d, want 1", evalCalls.Load())
		}
		if outcome.EvaluatorMode != config.ModeRemoteAPI {
			t.Fatalf("EvaluatorMode = %q, want %q", outcome.EvaluatorMode, config.ModeRemoteAPI)
		}
		if outcome.Meta.Degraded {
			t.Fatalf("Meta.Degraded = true, want false")
		}
		if outcome.Meta.ProviderVersion != "remote-eval-2.0" {
			t.Fatalf("Meta.ProviderVersion = %q, want remote-eval-2.0", outcome.Meta.ProviderVersion)
		}
		if len(outcome.Matches) != 3 {
			t.Fatalf("len(Matches) = %d, want 3 (omitted Gamma backfilled as none)", len(outcome.Matches))
		}
		m0 := outcome.Matches[0]
		if m0.Sentiment == nil || *m0.Sentiment != "positive" {
			t.Fatalf("Acme Sentiment = %v, want positive", m0.Sentiment)
		}
		if m0.Score == nil || *m0.Score != 0.92 {
			t.Fatalf("Acme Score = %v, want 0.92", m0.Score)
		}
		if !slices.Equal(m0.HighlightSpans, []domain.AIVisibilityTextSpan{{Start: 3, End: 13}}) {
			t.Fatalf("Acme HighlightSpans = %+v, want [{3 13}]", m0.HighlightSpans)
		}
		if m0.MatchSource != aivis.MatchSourceBoth {
			t.Fatalf("Acme MatchSource = %q, want both", m0.MatchSource)
		}
		// Beta had unrecognized sentiment -> nil, and omitted match_source -> derived "citation".
		if outcome.Matches[1].Sentiment != nil || outcome.Matches[1].MatchSource != aivis.MatchSourceCitation {
			t.Fatalf("Beta match = %+v, want nil sentiment and citation match_source", outcome.Matches[1])
		}
		// Gamma omitted by remote -> backfilled cleanly as "none" with point-in-time identity.
		if outcome.Matches[2].BrandName != "Gamma" || outcome.Matches[2].BrandDomain != "gamma.io" || outcome.Matches[2].MatchSource != aivis.MatchSourceNone {
			t.Fatalf("Gamma backfilled match = %+v", outcome.Matches[2])
		}
	})

	t.Run("remote_api_500_fail_closed_returns_evaluator_unavailable", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cfg := config.APISwapConfig{
			BaseURL:        srv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFailClosed,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
			},
		}
		reg, err := provider.NewRegistry(
			cfg,
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(fail_closed) error = %v", err)
		}

		_, err = aivis.EvaluateObservation(ctx, reg, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err == nil {
			t.Fatal("EvaluateObservation(500, fail_closed) succeeded, want error")
		}
		var aiErr *aivis.AiVisibilityError
		if !errors.As(err, &aiErr) {
			t.Fatalf("error type = %T (%v), want *aivis.AiVisibilityError", err, err)
		}
		if aiErr.Code != aivis.CodeEvaluatorUnavailable {
			t.Fatalf("AiVisibilityError.Code = %q, want %q", aiErr.Code, aivis.CodeEvaluatorUnavailable)
		}
		if !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Fatalf("errors.Is(err, domain.ErrRemoteUnavailable) = false, err = %v", err)
		}
	})

	t.Run("remote_api_500_fallback_local_sets_degraded", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cfg := config.APISwapConfig{
			BaseURL:        srv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFallbackLocal,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
			},
		}
		reg, err := provider.NewRegistry(
			cfg,
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(fallback_local) error = %v", err)
		}

		outcome, err := aivis.EvaluateObservation(ctx, reg, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(500, fallback_local) error = %v", err)
		}
		if !outcome.Meta.Degraded {
			t.Fatalf("Meta.Degraded = false, want true")
		}
		if outcome.SemanticDegraded {
			t.Fatalf("SemanticDegraded = true, want false (semantic slot is stub)")
		}
		if len(outcome.Matches) != 3 || outcome.Matches[0].MatchSource != aivis.MatchSourceBoth {
			t.Fatalf("fallback local matches = %+v, want Acme=both", outcome.Matches)
		}
	})

	t.Run("semantic_processor_remote_ok_fallback_local_and_fail_closed", func(t *testing.T) {
		t.Parallel()

		var (
			failSemantic atomic.Bool
			semCalls     atomic.Int32
			gotDocs      []string
			gotTopics    []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			var env struct {
				RequestID  string                        `json:"request_id"`
				Capability string                        `json:"capability"`
				Payload    domain.SemanticProcessPayload `json:"payload"`
			}
			if err := json.Unmarshal(body, &env); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if env.Capability != domain.CapContentSemanticProcessor {
				http.Error(w, "unexpected capability", http.StatusNotFound)
				return
			}
			semCalls.Add(1)
			if failSemantic.Load() {
				http.Error(w, "semantic down", http.StatusInternalServerError)
				return
			}
			gotDocs = slices.Clone(env.Payload.Documents)
			gotTopics = slices.Clone(env.Payload.Topics)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id":     env.RequestID,
				"status":         domain.StatusOK,
				"schema_version": domain.SchemaVersionV1,
				"result": domain.SemanticProcessResult{
					Keywords: []string{"b2b saas", "geo"},
				},
				"meta": map[string]any{
					"provider_version": "sem-1.0",
					"latency_ms":       8,
				},
				"error": nil,
			})
		}))
		defer srv.Close()

		// 1. remote_api returning keywords populates SemanticKeywords.
		cfgOK := config.APISwapConfig{
			BaseURL:        srv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFailClosed,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
			},
		}
		regOK, err := provider.NewRegistry(
			cfgOK,
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(semantic remote) error = %v", err)
		}

		outcome, err := aivis.EvaluateObservation(ctx, regOK, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(semantic remote ok) error = %v", err)
		}
		if !slices.Equal(outcome.SemanticKeywords, []string{"b2b saas", "geo"}) {
			t.Fatalf("SemanticKeywords = %v, want [b2b saas geo]", outcome.SemanticKeywords)
		}
		if outcome.SemanticDegraded || outcome.Meta.Degraded {
			t.Fatalf("unexpected degraded state: semantic=%v meta=%v", outcome.SemanticDegraded, outcome.Meta.Degraded)
		}
		if !slices.Equal(gotDocs, []string{answerText}) || !slices.Equal(gotTopics, []string{"GEO Analytics"}) {
			t.Fatalf("semantic request docs=%v topics=%v", gotDocs, gotTopics)
		}

		// Non-answered observation skips semantic processor cleanly with zero remote calls.
		callsBeforeNoAnswer := semCalls.Load()
		noAns := aivis.OutcomeStatusNoAnswer
		noAnsObs := aivis.Observation{
			ID:               uuid.New(),
			ProjectID:        projectID,
			PromptID:         promptID,
			Engine:           aivis.EngineGoogleAIOverview,
			CollectionStatus: aivis.CollectionStatusCompleted,
			OutcomeStatus:    &noAns,
		}
		noAnsOutcome, err := aivis.EvaluateObservation(ctx, regOK, "acme.io", "en-US", noAnsObs, "GEO Analytics", nil, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(no_answer) error = %v", err)
		}
		if len(noAnsOutcome.Matches) != 0 || semCalls.Load() != callsBeforeNoAnswer {
			t.Fatalf("no_answer should skip semantic calls and emit 0 matches: matches=%d callsDelta=%d", len(noAnsOutcome.Matches), semCalls.Load()-callsBeforeNoAnswer)
		}

		// 2. remote_api 500 + fallback_local (ErrLocalFallbackUnavailable) skips non-blockingly with SemanticDegraded=true & Meta.Degraded=true.
		failSemantic.Store(true)
		cfgFallback := config.APISwapConfig{
			BaseURL:        srv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFallbackLocal,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
			},
		}
		regFallback, err := provider.NewRegistry(
			cfgFallback,
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(semantic fallback_local) error = %v", err)
		}

		fbOutcome, err := aivis.EvaluateObservation(ctx, regFallback, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(semantic 500, fallback_local) error = %v, want non-blocking nil", err)
		}
		if !fbOutcome.SemanticDegraded || !fbOutcome.Meta.Degraded {
			t.Fatalf("expected SemanticDegraded=true and Meta.Degraded=true, got semantic=%v meta=%v", fbOutcome.SemanticDegraded, fbOutcome.Meta.Degraded)
		}
		if len(fbOutcome.SemanticKeywords) != 0 {
			t.Fatalf("SemanticKeywords = %v, want empty on degraded skip", fbOutcome.SemanticKeywords)
		}
		if len(fbOutcome.Matches) != 3 {
			t.Fatalf("local matches should still be returned on semantic degradation, got %d", len(fbOutcome.Matches))
		}

		// 3. remote_api 500 + fail_closed returns error.
		_, err = aivis.EvaluateObservation(ctx, regOK, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err == nil {
			t.Fatal("EvaluateObservation(semantic 500, fail_closed) succeeded, want error")
		}
		if !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Fatalf("errors.Is(err, domain.ErrRemoteUnavailable) = false, err = %v", err)
		}
	})

	t.Run("boundary_nil_registry_stub_mode_and_remote_401", func(t *testing.T) {
		t.Parallel()

		// Nil registry returns CodeEvaluatorUnavailable wrapping ErrRemoteUnavailable.
		_, err := aivis.EvaluateObservation(ctx, nil, "acme.io", "en-US", obs, "GEO", sources, brands)
		var aiErr *aivis.AiVisibilityError
		if !errors.As(err, &aiErr) || aiErr.Code != aivis.CodeEvaluatorUnavailable || !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Fatalf("nil registry err = %v, want CodeEvaluatorUnavailable wrapping ErrRemoteUnavailable", err)
		}

		// Canceled context short-circuits local evaluator immediately.
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := aivis.NewLocalEvaluator().Evaluate(canceledCtx, domain.AIVisibilityEvaluateRequest{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Evaluate err = %v, want context.Canceled", err)
		}

		// Stub evaluator mode (zero LocalImplementations) returns empty matches without error.
		stubReg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
		if err != nil {
			t.Fatalf("NewRegistry(stub) error = %v", err)
		}
		stubOut, err := aivis.EvaluateObservation(ctx, stubReg, "acme.io", "en-US", obs, "GEO", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(stub) error = %v", err)
		}
		if stubOut.EvaluatorMode != config.ModeStub || len(stubOut.Matches) != 0 || stubOut.Meta.Degraded {
			t.Fatalf("stub outcome = %+v, want mode=stub, 0 matches, degraded=false", stubOut)
		}

		// Remote HTTP 401 under fail_closed returns CodeEvaluatorUnavailable wrapping both ErrRemoteUnavailable and ErrRemoteAuth.
		srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv401.Close()

		reg401, err := provider.NewRegistry(
			config.APISwapConfig{
				BaseURL:        srv401.URL,
				APIKey:         "bad-key",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
				},
			},
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(401) error = %v", err)
		}
		_, err = aivis.EvaluateObservation(ctx, reg401, "acme.io", "en-US", obs, "GEO", sources, brands)
		if !errors.As(err, &aiErr) || aiErr.Code != aivis.CodeEvaluatorUnavailable || !errors.Is(err, domain.ErrRemoteUnavailable) || !errors.Is(err, domain.ErrRemoteAuth) {
			t.Fatalf("remote 401 err = %v, want CodeEvaluatorUnavailable wrapping ErrRemoteUnavailable & ErrRemoteAuth", err)
		}
	})

	t.Run("pending_observation_nil_outcome_skips_evaluator_and_semantic", func(t *testing.T) {
		t.Parallel()

		var remoteCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			remoteCalls.Add(1)
			http.Error(w, "should not be called for pending observation", http.StatusInternalServerError)
		}))
		defer srv.Close()

		reg, err := provider.NewRegistry(
			config.APISwapConfig{
				BaseURL:        srv.URL,
				APIKey:         "test-remote-key",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapAIVisibilityEvaluator:    {Mode: config.ModeRemoteAPI},
					domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
				},
			},
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(pending guard) error = %v", err)
		}

		pendingObs := aivis.Observation{
			ID:               uuid.New(),
			ProjectID:        projectID,
			PromptID:         promptID,
			Engine:           aivis.EngineChatGPT,
			CollectionStatus: aivis.CollectionStatusPending,
			OutcomeStatus:    nil,
		}
		out, err := aivis.EvaluateObservation(ctx, reg, "acme.io", "en-US", pendingObs, "GEO Analytics", nil, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(pending) error = %v", err)
		}
		if len(out.Matches) != 0 {
			t.Fatalf("pending observation Matches = %+v, want 0 matches", out.Matches)
		}
		if remoteCalls.Load() != 0 {
			t.Fatalf("pending observation made %d remote HTTP calls, want 0", remoteCalls.Load())
		}
		if out.EvaluatorMode != config.ModeRemoteAPI {
			t.Fatalf("pending observation EvaluatorMode = %q, want %q", out.EvaluatorMode, config.ModeRemoteAPI)
		}
	})

	t.Run("remote_extra_brand_coerces_is_target_brand_false", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			var env struct {
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(body, &env); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			isTargetTrue := true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id":     env.RequestID,
				"status":         domain.StatusOK,
				"schema_version": domain.SchemaVersionV1,
				"result": domain.AIVisibilityEvaluateResult{
					Matches: []domain.AIVisibilityMatch{
						{
							Brand:         "Acme",
							BrandDomain:   "acme.io",
							IsTargetBrand: &isTargetTrue,
							ObservationID: obsID.String(),
							Mentioned:     true,
							Cited:         true,
						},
						{
							Brand:         "Delta",
							BrandDomain:   "delta.io",
							IsTargetBrand: &isTargetTrue,
							ObservationID: obsID.String(),
							Mentioned:     true,
							Cited:         false,
						},
					},
				},
				"meta":  map[string]any{"provider_version": "remote-eval-2.0", "latency_ms": 5},
				"error": nil,
			})
		}))
		defer srv.Close()

		reg, err := provider.NewRegistry(
			config.APISwapConfig{
				BaseURL:        srv.URL,
				APIKey:         "test-remote-key",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
				},
			},
			provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
		)
		if err != nil {
			t.Fatalf("NewRegistry(extra target guard) error = %v", err)
		}

		out, err := aivis.EvaluateObservation(ctx, reg, "acme.io", "en-US", obs, "GEO Analytics", sources, brands)
		if err != nil {
			t.Fatalf("EvaluateObservation(extra target guard) error = %v", err)
		}

		targetCount := 0
		foundDelta := false
		for _, m := range out.Matches {
			if m.IsTargetBrand {
				targetCount++
			}
			if m.BrandDomain == "delta.io" {
				foundDelta = true
				if m.IsTargetBrand {
					t.Fatalf("unmatched extra brand delta.io persisted IsTargetBrand = true, want coerced false")
				}
			}
		}
		if !foundDelta {
			t.Fatalf("expected extra brand delta.io in Matches, got %+v", out.Matches)
		}
		if targetCount != 1 {
			t.Fatalf("count of IsTargetBrand == true matches = %d, want 1", targetCount)
		}
	})
}
