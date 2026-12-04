package httpserver

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"time"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	websiteResearchWriteDeadline = 125 * time.Second
)

type estimateOnlyHTTPResponse struct {
	EstimateOnly bool                        `json:"estimate_only"`
	Estimate     external.CostEstimateReport `json:"estimate"`
}

type websiteResearchHTTPRequest struct {
	Website      string   `json:"website"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type verifiedCompetitorHTTPDTO struct {
	Name      string `json:"name"`
	Domain    string `json:"domain"`
	Notes     string `json:"notes"`
	SourceURL string `json:"source_url,omitempty"`
}

type suggestedTopicHTTPDTO struct {
	Name    string   `json:"name"`
	Prompts []string `json:"prompts"`
}

type websiteResearchHTTPResponse struct {
	Name                string                      `json:"name"`
	Domain              string                      `json:"domain"`
	Overview            string                      `json:"overview"`
	Competitors         []verifiedCompetitorHTTPDTO `json:"competitors"`
	PreserveCompetitors bool                        `json:"preserve_competitors"`
	SuggestedTopics     []suggestedTopicHTTPDTO     `json:"suggested_topics"`
	SuggestedKeywords   []string                    `json:"suggested_keywords"`
}

type websiteSetupCompetitorHTTPRequest struct {
	Name      string `json:"name"`
	Domain    string `json:"domain"`
	Notes     string `json:"notes,omitempty"`
	SourceURL string `json:"source_url,omitempty"`
}

type websiteSetupKeyPageHTTPRequest struct {
	URL   string  `json:"url"`
	Role  string  `json:"role,omitempty"`
	Topic *string `json:"topic,omitempty"`
	Notes *string `json:"notes,omitempty"`
}

type websiteSetupHTTPRequest struct {
	Name              string                              `json:"name"`
	Domain            string                              `json:"domain"`
	Overview          string                              `json:"overview"`
	Competitors       []websiteSetupCompetitorHTTPRequest `json:"competitors"`
	SuggestedTopics   []suggestedTopicHTTPDTO             `json:"suggested_topics"`
	SuggestedKeywords []string                            `json:"suggested_keywords"`
	KeyPages          []websiteSetupKeyPageHTTPRequest    `json:"key_pages"`
	RunSeededTracking bool                                `json:"run_seeded_tracking"`
}

type websiteSetupHTTPResponse struct {
	Project         projects.Project `json:"project"`
	SeededTracking  bool             `json:"seeded_tracking"`
	KeywordsIgnored bool             `json:"keywords_ignored"`
}

func (s *Server) extendWriteDeadline(w http.ResponseWriter, r *http.Request, d time.Duration) {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(d)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		if s.logger != nil {
			s.logger.DebugContext(r.Context(), "extend write deadline failed",
				// /e/{token}/data extends its deadline too, so the path is redacted.
				slog.String("path", redactedRequestPath(r)),
				slog.Duration("deadline", d),
				slog.String("err", s.sanitizeExternalText(err.Error())),
			)
		}
	}
}

func (s *Server) writePaidHandlerError(w http.ResponseWriter, r *http.Request, err error) {
	var estErr *external.EstimateOnlyError
	if errors.As(err, &estErr) {
		writeJSON(w, http.StatusOK, estimateOnlyHTTPResponse{
			EstimateOnly: true,
			Estimate:     estErr.Estimate,
		})
		return
	}
	if errors.Is(err, domain.ErrEstimateOnly) {
		writeJSON(w, http.StatusOK, estimateOnlyHTTPResponse{
			EstimateOnly: true,
		})
		return
	}
	s.writeExternalDomainError(w, r, err)
}

func validateOptionalMaxCostUSD(w http.ResponseWriter, maxCost *float64) bool {
	if maxCost == nil {
		return true
	}
	if math.IsNaN(*maxCost) || math.IsInf(*maxCost, 0) || *maxCost < 0 {
		writeJSONError(w, http.StatusBadRequest, "max_cost_usd must be a non-negative finite number")
		return false
	}
	return true
}

func (s *Server) handleWebsiteResearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req websiteResearchHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, websiteResearchWriteDeadline)

	res, err := s.websiteResearch.Research(r.Context(), projectID, req.Website, projctx.ResearchWebsiteOptions{
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}

	competitors := make([]verifiedCompetitorHTTPDTO, 0, len(res.Competitors))
	for _, c := range res.Competitors {
		competitors = append(competitors, verifiedCompetitorHTTPDTO{
			Name:      c.Name,
			Domain:    c.Domain,
			Notes:     c.Notes,
			SourceURL: c.SourceURL,
		})
	}

	topics := make([]suggestedTopicHTTPDTO, 0, len(res.SuggestedTopics))
	for _, t := range res.SuggestedTopics {
		prompts := make([]string, len(t.Prompts))
		copy(prompts, t.Prompts)
		topics = append(topics, suggestedTopicHTTPDTO{
			Name:    t.Name,
			Prompts: prompts,
		})
	}

	keywordsList := make([]string, len(res.SuggestedKeywords))
	copy(keywordsList, res.SuggestedKeywords)

	writeJSON(w, http.StatusOK, websiteResearchHTTPResponse{
		Name:                res.Name,
		Domain:              res.Domain,
		Overview:            res.Overview,
		Competitors:         competitors,
		PreserveCompetitors: res.PreserveCompetitors,
		SuggestedTopics:     topics,
		SuggestedKeywords:   keywordsList,
	})
}

func (s *Server) handleWebsiteSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req websiteSetupHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	competitors := make([]projctx.VerifiedCompetitorDraft, 0, len(req.Competitors))
	for _, c := range req.Competitors {
		competitors = append(competitors, projctx.VerifiedCompetitorDraft{
			Name:      c.Name,
			Domain:    c.Domain,
			Notes:     c.Notes,
			SourceURL: c.SourceURL,
		})
	}

	topics := make([]projctx.SuggestedTopicDraft, 0, len(req.SuggestedTopics))
	for _, t := range req.SuggestedTopics {
		prompts := make([]string, len(t.Prompts))
		copy(prompts, t.Prompts)
		topics = append(topics, projctx.SuggestedTopicDraft{
			Name:    t.Name,
			Prompts: prompts,
		})
	}

	keyPages := make([]projctx.KeyPageSetupInput, 0, len(req.KeyPages))
	for _, kp := range req.KeyPages {
		keyPages = append(keyPages, projctx.KeyPageSetupInput{
			URL:   kp.URL,
			Role:  kp.Role,
			Topic: kp.Topic,
			Notes: kp.Notes,
		})
	}

	res, err := s.websiteResearch.Save(
		r.Context(),
		projctx.SaveWebsiteSetupInput{
			ProjectID:         projectID,
			Name:              req.Name,
			Domain:            req.Domain,
			Overview:          req.Overview,
			Competitors:       competitors,
			SuggestedTopics:   topics,
			SuggestedKeywords: req.SuggestedKeywords,
			KeyPages:          keyPages,
		},
		projctx.AuthorUser,
		projctx.SaveWebsiteSetupOptions{
			RunSeededTracking: req.RunSeededTracking,
		},
	)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, websiteSetupHTTPResponse{
		Project:         res.Project,
		SeededTracking:  res.SeededTracking,
		KeywordsIgnored: res.KeywordsIgnored,
	})
}
