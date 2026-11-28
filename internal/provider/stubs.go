package provider

import (
	"context"

	"github.com/quasarank/quasarank/internal/domain"
)

const stubProviderVersion = "stub"

func stubMeta() domain.CapabilityMeta {
	return domain.CapabilityMeta{
		ProviderVersion: stubProviderVersion,
		Degraded:        false,
	}
}

type stubAuditExtAnalyzer struct{}

func (stubAuditExtAnalyzer) Analyze(_ context.Context, _ domain.AuditExtAnalyzeRequest) (domain.AuditExtAnalyzeResponse, error) {
	return domain.AuditExtAnalyzeResponse{
		Status: domain.StatusNotConfigured,
		Meta:   stubMeta(),
	}, nil
}

type stubOpportunityScorer struct{}

func (stubOpportunityScorer) Score(_ context.Context, _ domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	return domain.OpportunityScoreResponse{
		Status: domain.StatusNotConfigured,
		Meta:   stubMeta(),
	}, nil
}

type stubAIVisibilityEvaluator struct{}

func (stubAIVisibilityEvaluator) Evaluate(_ context.Context, _ domain.AIVisibilityEvaluateRequest) (domain.AIVisibilityEvaluateResponse, error) {
	return domain.AIVisibilityEvaluateResponse{
		Status: domain.StatusNotConfigured,
		Meta:   stubMeta(),
	}, nil
}

type stubSemanticProcessor struct{}

func (stubSemanticProcessor) Process(_ context.Context, _ domain.SemanticProcessRequest) (domain.SemanticProcessResponse, error) {
	return domain.SemanticProcessResponse{
		Status: domain.StatusNotConfigured,
		Meta:   stubMeta(),
	}, nil
}

type stubSearchDataEnricher struct{}

func (stubSearchDataEnricher) Enrich(_ context.Context, _ domain.SearchDataEnrichRequest) (domain.SearchDataEnrichResponse, error) {
	return domain.SearchDataEnrichResponse{
		Status: domain.StatusNotConfigured,
		Meta:   stubMeta(),
	}, nil
}

type stubPageRenderer struct{}

func (stubPageRenderer) Render(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
	return domain.PageRenderResponse{
		Status: domain.StatusNotConfigured,
		Meta:   stubMeta(),
	}, nil
}
