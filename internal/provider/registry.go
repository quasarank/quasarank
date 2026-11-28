package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// LocalImplementations registers optional built-in local capability implementations
// wired by Iterations 2-4. Nil fields fall back to canonical not_configured stubs
// in local/stub mode and fail closed with ErrLocalFallbackUnavailable under
// remote_api + fallback_local.
type LocalImplementations struct {
	AuditExtAnalyzer      domain.AuditExtAnalyzer
	OpportunityScorer     domain.OpportunityScorer
	AIVisibilityEvaluator domain.AIVisibilityEvaluator
	SemanticProcessor     domain.SemanticProcessor
	SearchDataEnricher    domain.SearchDataEnricher
	PageRenderer          domain.PageRenderer
}

// Option customizes Registry construction.
type Option func(*registryOptions)

type registryOptions struct {
	netguardClient *netguard.Client
}

// WithNetGuardClient injects a custom SSRF-guarded HTTP client into the Registry's
// RemoteSwapClient (for example netguard.NewTestClientAllowLoopback in tests).
// When omitted or nil, NewRegistry defaults to netguard.New(netguard.WithTimeout(timeout)).
func WithNetGuardClient(c *netguard.Client) Option {
	return func(o *registryOptions) {
		o.netguardClient = c
	}
}

// Registry routes all 6 placeholder capability slots across local, stub, and remote_api modes.
type Registry struct {
	auditExt      domain.AuditExtAnalyzer
	opportunity   domain.OpportunityScorer
	aiVisibility  domain.AIVisibilityEvaluator
	semantic      domain.SemanticProcessor
	serpEnricher  domain.SearchDataEnricher
	pageRenderer  domain.PageRenderer
	slotStatusMap map[string]string
}

var knownCapabilitySet = map[string]struct{}{
	domain.CapAuditPageAnalyzerExt:     {},
	domain.CapSearchOpportunityScorer:  {},
	domain.CapAIVisibilityEvaluator:    {},
	domain.CapContentSemanticProcessor: {},
	domain.CapDataSERPEnrichment:       {},
	domain.CapDataJSRenderer:           {},
}

var defaultSlotModes = map[string]string{
	domain.CapAuditPageAnalyzerExt:     config.ModeStub,
	domain.CapSearchOpportunityScorer:  config.ModeLocal,
	domain.CapAIVisibilityEvaluator:    config.ModeLocal,
	domain.CapContentSemanticProcessor: config.ModeStub,
	domain.CapDataSERPEnrichment:       config.ModeLocal,
	domain.CapDataJSRenderer:           config.ModeLocal,
}

// NewRegistry validates api_swap configuration and wires all 6 capability slots.
func NewRegistry(cfg config.APISwapConfig, locals LocalImplementations, opts ...Option) (*Registry, error) {
	var o registryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	timeoutMS := cfg.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = config.DefaultAPITimeoutMS
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond

	fallbackPolicy := strings.TrimSpace(cfg.FallbackPolicy)
	if fallbackPolicy == "" {
		fallbackPolicy = config.FallbackPolicyFailClosed
	}
	switch fallbackPolicy {
	case config.FallbackPolicyFailClosed, config.FallbackPolicyFallbackLocal:
	default:
		return nil, fmt.Errorf("provider: unsupported fallback_policy %q", fallbackPolicy)
	}

	// Reject unknown capability slot keys deterministically.
	if len(cfg.Capabilities) > 0 {
		keys := make([]string, 0, len(cfg.Capabilities))
		for k := range cfg.Capabilities {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if _, ok := knownCapabilitySet[k]; !ok {
				return nil, fmt.Errorf("provider: unknown capability slot %q", k)
			}
		}
	}

	resolvedSlots := make(map[string]config.CapabilitySlotConfig, len(knownCapabilitySet))
	hasRemote := false
	for _, capID := range domain.AllCapabilities() {
		slotCfg, ok := cfg.Capabilities[capID]
		if !ok || strings.TrimSpace(slotCfg.Mode) == "" {
			slotCfg.Mode = defaultSlotModes[capID]
		}
		slotCfg.Mode = strings.TrimSpace(slotCfg.Mode)
		slotCfg.Endpoint = strings.TrimSpace(slotCfg.Endpoint)

		switch slotCfg.Mode {
		case config.ModeLocal, config.ModeStub:
		case config.ModeRemoteAPI:
			hasRemote = true
			if strings.TrimSpace(cfg.APIKey) == "" {
				return nil, fmt.Errorf("provider: capability %s in remote_api mode requires api_key", capID)
			}
			if _, err := resolveCapabilityURL(cfg.BaseURL, slotCfg.Endpoint, capID); err != nil {
				return nil, fmt.Errorf("provider: %w", err)
			}
		default:
			return nil, fmt.Errorf("provider: capability %s has invalid mode %q", capID, slotCfg.Mode)
		}
		resolvedSlots[capID] = slotCfg
	}

	var remoteClient *RemoteSwapClient
	if hasRemote {
		ngClient := o.netguardClient
		if ngClient == nil {
			ngClient = netguard.New(netguard.WithTimeout(timeout))
		}
		remoteClient = NewRemoteSwapClient(cfg.BaseURL, cfg.APIKey, timeout, ngClient)
	}

	statusMap := make(map[string]string, len(knownCapabilitySet))

	reg := &Registry{
		slotStatusMap: statusMap,
	}

	// 1. audit.page_analyzer_ext
	reg.auditExt, statusMap[domain.CapAuditPageAnalyzerExt] = wireAuditExt(
		resolvedSlots[domain.CapAuditPageAnalyzerExt],
		locals.AuditExtAnalyzer,
		remoteClient,
		fallbackPolicy,
	)

	// 2. search.opportunity_scorer
	reg.opportunity, statusMap[domain.CapSearchOpportunityScorer] = wireOpportunityScorer(
		resolvedSlots[domain.CapSearchOpportunityScorer],
		locals.OpportunityScorer,
		remoteClient,
		fallbackPolicy,
	)

	// 3. ai_visibility.evaluator
	reg.aiVisibility, statusMap[domain.CapAIVisibilityEvaluator] = wireAIVisibility(
		resolvedSlots[domain.CapAIVisibilityEvaluator],
		locals.AIVisibilityEvaluator,
		remoteClient,
		fallbackPolicy,
	)

	// 4. content.semantic_processor
	reg.semantic, statusMap[domain.CapContentSemanticProcessor] = wireSemanticProcessor(
		resolvedSlots[domain.CapContentSemanticProcessor],
		locals.SemanticProcessor,
		remoteClient,
		fallbackPolicy,
	)

	// 5. data.serp_enrichment
	reg.serpEnricher, statusMap[domain.CapDataSERPEnrichment] = wireSearchDataEnricher(
		resolvedSlots[domain.CapDataSERPEnrichment],
		locals.SearchDataEnricher,
		remoteClient,
		fallbackPolicy,
	)

	// 6. data.js_renderer
	reg.pageRenderer, statusMap[domain.CapDataJSRenderer] = wirePageRenderer(
		resolvedSlots[domain.CapDataJSRenderer],
		locals.PageRenderer,
		remoteClient,
		fallbackPolicy,
	)

	return reg, nil
}

// AuditExtAnalyzer returns the wired audit.page_analyzer_ext implementation.
func (r *Registry) AuditExtAnalyzer() domain.AuditExtAnalyzer { return r.auditExt }

// OpportunityScorer returns the wired search.opportunity_scorer implementation.
func (r *Registry) OpportunityScorer() domain.OpportunityScorer { return r.opportunity }

// AIVisibilityEvaluator returns the wired ai_visibility.evaluator implementation.
func (r *Registry) AIVisibilityEvaluator() domain.AIVisibilityEvaluator { return r.aiVisibility }

// SemanticProcessor returns the wired content.semantic_processor implementation.
func (r *Registry) SemanticProcessor() domain.SemanticProcessor { return r.semantic }

// SearchDataEnricher returns the wired data.serp_enrichment implementation.
func (r *Registry) SearchDataEnricher() domain.SearchDataEnricher { return r.serpEnricher }

// PageRenderer returns the wired data.js_renderer implementation.
func (r *Registry) PageRenderer() domain.PageRenderer { return r.pageRenderer }

// StatusSnapshot returns a defensive copy of the effective runtime mode for each of the 6 slots.
func (r *Registry) StatusSnapshot() map[string]string {
	out := make(map[string]string, len(r.slotStatusMap))
	maps.Copy(out, r.slotStatusMap)
	return out
}

func executeWithFallback[Req any, Resp any](
	ctx context.Context,
	capability string,
	fallbackPolicy string,
	remoteFn func(context.Context, Req) (Resp, error),
	localFn func(context.Context, Req) (Resp, error),
	markDegraded func(*Resp),
	req Req,
) (Resp, error) {
	resp, err := remoteFn(ctx, req)
	if err == nil {
		return resp, nil
	}
	if ctx != nil && ctx.Err() != nil {
		var zero Resp
		return zero, err
	}
	if fallbackPolicy != config.FallbackPolicyFallbackLocal {
		var zero Resp
		return zero, err
	}
	if localFn == nil {
		var zero Resp
		return zero, fmt.Errorf("%w: capability %s has no local implementation: %w", domain.ErrLocalFallbackUnavailable, capability, err)
	}
	localResp, localErr := localFn(ctx, req)
	if localErr != nil {
		var zero Resp
		return zero, fmt.Errorf("remote capability %s failed (%w) and local fallback failed: %w", capability, err, localErr)
	}
	markDegraded(&localResp)
	return localResp, nil
}

// --- Slot 1: audit.page_analyzer_ext ---

func wireAuditExt(
	slotCfg config.CapabilitySlotConfig,
	local domain.AuditExtAnalyzer,
	client *RemoteSwapClient,
	fallbackPolicy string,
) (domain.AuditExtAnalyzer, string) {
	switch slotCfg.Mode {
	case config.ModeRemoteAPI:
		return &remoteAuditExtAnalyzer{
			client:         client,
			endpoint:       slotCfg.Endpoint,
			fallbackPolicy: fallbackPolicy,
			local:          local,
		}, config.ModeRemoteAPI
	case config.ModeLocal:
		if local != nil {
			return local, config.ModeLocal
		}
		return stubAuditExtAnalyzer{}, config.ModeStub
	default:
		return stubAuditExtAnalyzer{}, config.ModeStub
	}
}

type remoteAuditExtAnalyzer struct {
	client         *RemoteSwapClient
	endpoint       string
	fallbackPolicy string
	local          domain.AuditExtAnalyzer
}

func (a *remoteAuditExtAnalyzer) Analyze(ctx context.Context, req domain.AuditExtAnalyzeRequest) (domain.AuditExtAnalyzeResponse, error) {
	var localFn func(context.Context, domain.AuditExtAnalyzeRequest) (domain.AuditExtAnalyzeResponse, error)
	if a.local != nil {
		localFn = a.local.Analyze
	}
	return executeWithFallback(
		ctx,
		domain.CapAuditPageAnalyzerExt,
		a.fallbackPolicy,
		func(callCtx context.Context, r domain.AuditExtAnalyzeRequest) (domain.AuditExtAnalyzeResponse, error) {
			capRes, err := a.client.Invoke(callCtx, domain.CapAuditPageAnalyzerExt, a.endpoint, r.ProjectContext, r.Payload)
			if err != nil {
				return domain.AuditExtAnalyzeResponse{}, err
			}
			decoded, err := decodeCapabilityResult[domain.AuditExtResult](domain.CapAuditPageAnalyzerExt, capRes.Result)
			if err != nil {
				return domain.AuditExtAnalyzeResponse{}, err
			}
			return domain.AuditExtAnalyzeResponse{
				Status: capRes.Status,
				Result: decoded,
				Meta:   capRes.Meta,
			}, nil
		},
		localFn,
		func(resp *domain.AuditExtAnalyzeResponse) { resp.Meta.Degraded = true },
		req,
	)
}

// --- Slot 2: search.opportunity_scorer ---

func wireOpportunityScorer(
	slotCfg config.CapabilitySlotConfig,
	local domain.OpportunityScorer,
	client *RemoteSwapClient,
	fallbackPolicy string,
) (domain.OpportunityScorer, string) {
	switch slotCfg.Mode {
	case config.ModeRemoteAPI:
		return &remoteOpportunityScorer{
			client:         client,
			endpoint:       slotCfg.Endpoint,
			fallbackPolicy: fallbackPolicy,
			local:          local,
		}, config.ModeRemoteAPI
	case config.ModeLocal:
		if local != nil {
			return local, config.ModeLocal
		}
		return stubOpportunityScorer{}, config.ModeStub
	default:
		return stubOpportunityScorer{}, config.ModeStub
	}
}

type remoteOpportunityScorer struct {
	client         *RemoteSwapClient
	endpoint       string
	fallbackPolicy string
	local          domain.OpportunityScorer
}

func (s *remoteOpportunityScorer) Score(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	var localFn func(context.Context, domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error)
	if s.local != nil {
		localFn = s.local.Score
	}
	return executeWithFallback(
		ctx,
		domain.CapSearchOpportunityScorer,
		s.fallbackPolicy,
		func(callCtx context.Context, r domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
			capRes, err := s.client.Invoke(callCtx, domain.CapSearchOpportunityScorer, s.endpoint, r.ProjectContext, r.Payload)
			if err != nil {
				return domain.OpportunityScoreResponse{}, err
			}
			decoded, err := decodeCapabilityResult[domain.OpportunityScoreResult](domain.CapSearchOpportunityScorer, capRes.Result)
			if err != nil {
				return domain.OpportunityScoreResponse{}, err
			}
			return domain.OpportunityScoreResponse{
				Status: capRes.Status,
				Result: decoded,
				Meta:   capRes.Meta,
			}, nil
		},
		localFn,
		func(resp *domain.OpportunityScoreResponse) { resp.Meta.Degraded = true },
		req,
	)
}

// --- Slot 3: ai_visibility.evaluator ---

func wireAIVisibility(
	slotCfg config.CapabilitySlotConfig,
	local domain.AIVisibilityEvaluator,
	client *RemoteSwapClient,
	fallbackPolicy string,
) (domain.AIVisibilityEvaluator, string) {
	switch slotCfg.Mode {
	case config.ModeRemoteAPI:
		return &remoteAIVisibilityEvaluator{
			client:         client,
			endpoint:       slotCfg.Endpoint,
			fallbackPolicy: fallbackPolicy,
			local:          local,
		}, config.ModeRemoteAPI
	case config.ModeLocal:
		if local != nil {
			return local, config.ModeLocal
		}
		return stubAIVisibilityEvaluator{}, config.ModeStub
	default:
		return stubAIVisibilityEvaluator{}, config.ModeStub
	}
}

type remoteAIVisibilityEvaluator struct {
	client         *RemoteSwapClient
	endpoint       string
	fallbackPolicy string
	local          domain.AIVisibilityEvaluator
}

func (e *remoteAIVisibilityEvaluator) Evaluate(ctx context.Context, req domain.AIVisibilityEvaluateRequest) (domain.AIVisibilityEvaluateResponse, error) {
	var localFn func(context.Context, domain.AIVisibilityEvaluateRequest) (domain.AIVisibilityEvaluateResponse, error)
	if e.local != nil {
		localFn = e.local.Evaluate
	}
	return executeWithFallback(
		ctx,
		domain.CapAIVisibilityEvaluator,
		e.fallbackPolicy,
		func(callCtx context.Context, r domain.AIVisibilityEvaluateRequest) (domain.AIVisibilityEvaluateResponse, error) {
			capRes, err := e.client.Invoke(callCtx, domain.CapAIVisibilityEvaluator, e.endpoint, r.ProjectContext, r.Payload)
			if err != nil {
				return domain.AIVisibilityEvaluateResponse{}, err
			}
			decoded, err := decodeCapabilityResult[domain.AIVisibilityEvaluateResult](domain.CapAIVisibilityEvaluator, capRes.Result)
			if err != nil {
				return domain.AIVisibilityEvaluateResponse{}, err
			}
			return domain.AIVisibilityEvaluateResponse{
				Status: capRes.Status,
				Result: decoded,
				Meta:   capRes.Meta,
			}, nil
		},
		localFn,
		func(resp *domain.AIVisibilityEvaluateResponse) { resp.Meta.Degraded = true },
		req,
	)
}

// --- Slot 4: content.semantic_processor ---

func wireSemanticProcessor(
	slotCfg config.CapabilitySlotConfig,
	local domain.SemanticProcessor,
	client *RemoteSwapClient,
	fallbackPolicy string,
) (domain.SemanticProcessor, string) {
	switch slotCfg.Mode {
	case config.ModeRemoteAPI:
		return &remoteSemanticProcessor{
			client:         client,
			endpoint:       slotCfg.Endpoint,
			fallbackPolicy: fallbackPolicy,
			local:          local,
		}, config.ModeRemoteAPI
	case config.ModeLocal:
		if local != nil {
			return local, config.ModeLocal
		}
		return stubSemanticProcessor{}, config.ModeStub
	default:
		return stubSemanticProcessor{}, config.ModeStub
	}
}

type remoteSemanticProcessor struct {
	client         *RemoteSwapClient
	endpoint       string
	fallbackPolicy string
	local          domain.SemanticProcessor
}

func (p *remoteSemanticProcessor) Process(ctx context.Context, req domain.SemanticProcessRequest) (domain.SemanticProcessResponse, error) {
	var localFn func(context.Context, domain.SemanticProcessRequest) (domain.SemanticProcessResponse, error)
	if p.local != nil {
		localFn = p.local.Process
	}
	return executeWithFallback(
		ctx,
		domain.CapContentSemanticProcessor,
		p.fallbackPolicy,
		func(callCtx context.Context, r domain.SemanticProcessRequest) (domain.SemanticProcessResponse, error) {
			capRes, err := p.client.Invoke(callCtx, domain.CapContentSemanticProcessor, p.endpoint, r.ProjectContext, r.Payload)
			if err != nil {
				return domain.SemanticProcessResponse{}, err
			}
			decoded, err := decodeCapabilityResult[domain.SemanticProcessResult](domain.CapContentSemanticProcessor, capRes.Result)
			if err != nil {
				return domain.SemanticProcessResponse{}, err
			}
			return domain.SemanticProcessResponse{
				Status: capRes.Status,
				Result: decoded,
				Meta:   capRes.Meta,
			}, nil
		},
		localFn,
		func(resp *domain.SemanticProcessResponse) { resp.Meta.Degraded = true },
		req,
	)
}

// --- Slot 5: data.serp_enrichment ---

func wireSearchDataEnricher(
	slotCfg config.CapabilitySlotConfig,
	local domain.SearchDataEnricher,
	client *RemoteSwapClient,
	fallbackPolicy string,
) (domain.SearchDataEnricher, string) {
	switch slotCfg.Mode {
	case config.ModeRemoteAPI:
		return &remoteSearchDataEnricher{
			client:         client,
			endpoint:       slotCfg.Endpoint,
			fallbackPolicy: fallbackPolicy,
			local:          local,
		}, config.ModeRemoteAPI
	case config.ModeLocal:
		if local != nil {
			return local, config.ModeLocal
		}
		return stubSearchDataEnricher{}, config.ModeStub
	default:
		return stubSearchDataEnricher{}, config.ModeStub
	}
}

type remoteSearchDataEnricher struct {
	client         *RemoteSwapClient
	endpoint       string
	fallbackPolicy string
	local          domain.SearchDataEnricher
}

func (e *remoteSearchDataEnricher) Enrich(ctx context.Context, req domain.SearchDataEnrichRequest) (domain.SearchDataEnrichResponse, error) {
	var localFn func(context.Context, domain.SearchDataEnrichRequest) (domain.SearchDataEnrichResponse, error)
	if e.local != nil {
		localFn = e.local.Enrich
	}
	return executeWithFallback(
		ctx,
		domain.CapDataSERPEnrichment,
		e.fallbackPolicy,
		func(callCtx context.Context, r domain.SearchDataEnrichRequest) (domain.SearchDataEnrichResponse, error) {
			capRes, err := e.client.Invoke(callCtx, domain.CapDataSERPEnrichment, e.endpoint, r.ProjectContext, r.Payload)
			if err != nil {
				return domain.SearchDataEnrichResponse{}, err
			}
			decoded, err := decodeCapabilityResult[domain.SearchDataEnrichResult](domain.CapDataSERPEnrichment, capRes.Result)
			if err != nil {
				return domain.SearchDataEnrichResponse{}, err
			}
			return domain.SearchDataEnrichResponse{
				Status: capRes.Status,
				Result: decoded,
				Meta:   capRes.Meta,
			}, nil
		},
		localFn,
		func(resp *domain.SearchDataEnrichResponse) { resp.Meta.Degraded = true },
		req,
	)
}

// --- Slot 6: data.js_renderer ---

func wirePageRenderer(
	slotCfg config.CapabilitySlotConfig,
	local domain.PageRenderer,
	client *RemoteSwapClient,
	fallbackPolicy string,
) (domain.PageRenderer, string) {
	switch slotCfg.Mode {
	case config.ModeRemoteAPI:
		return &remotePageRenderer{
			client:         client,
			endpoint:       slotCfg.Endpoint,
			fallbackPolicy: fallbackPolicy,
			local:          local,
		}, config.ModeRemoteAPI
	case config.ModeLocal:
		if local != nil {
			return local, config.ModeLocal
		}
		return stubPageRenderer{}, config.ModeStub
	default:
		return stubPageRenderer{}, config.ModeStub
	}
}

type remotePageRenderer struct {
	client         *RemoteSwapClient
	endpoint       string
	fallbackPolicy string
	local          domain.PageRenderer
}

func (p *remotePageRenderer) Render(ctx context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
	var localFn func(context.Context, domain.PageRenderRequest) (domain.PageRenderResponse, error)
	if p.local != nil {
		localFn = p.local.Render
	}
	return executeWithFallback(
		ctx,
		domain.CapDataJSRenderer,
		p.fallbackPolicy,
		func(callCtx context.Context, r domain.PageRenderRequest) (domain.PageRenderResponse, error) {
			capRes, err := p.client.Invoke(callCtx, domain.CapDataJSRenderer, p.endpoint, r.ProjectContext, r.Payload)
			if err != nil {
				return domain.PageRenderResponse{}, err
			}
			decoded, err := decodeCapabilityResult[domain.PageRenderResult](domain.CapDataJSRenderer, capRes.Result)
			if err != nil {
				return domain.PageRenderResponse{}, err
			}
			return domain.PageRenderResponse{
				Status: capRes.Status,
				Result: decoded,
				Meta:   capRes.Meta,
			}, nil
		},
		localFn,
		func(resp *domain.PageRenderResponse) { resp.Meta.Degraded = true },
		req,
	)
}
