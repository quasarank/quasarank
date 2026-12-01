package extadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	defaultTrackCMaxOutputTokens = 4096
	defaultLLMGenerateMaxTokens  = 2000
	defaultLLMCallTimeout        = 60 * time.Second
	maxTaskPostBatchSize         = 100
)

var claudeAllowedCountrySet = func() map[string]struct{} {
	countries := aivis.ClaudeAllowedCountries()
	m := make(map[string]struct{}, len(countries))
	for _, cc := range countries {
		m[cc] = struct{}{}
	}
	return m
}()

func attachProjectID(ctx context.Context, explicit uuid.UUID) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if explicit != uuid.Nil {
		return external.WithProjectID(ctx, explicit)
	}
	if opts := external.CallOptionsFromContext(ctx); opts.ProjectID == nil {
		if pid, ok := aivis.ProjectIDFromContext(ctx); ok {
			return external.WithProjectID(ctx, pid)
		}
	}
	return ctx
}

type dataForSEOAIClientAdapter struct {
	dfs      *external.DataForSEOClient
	settings external.SettingsProvider
}

// NewDataForSEOAIClientAdapter wraps Wave 10's DataForSEOClient and SettingsProvider
// into the decoupled aivis.DataForSEOAIClient consumer port.
func NewDataForSEOAIClientAdapter(dfs *external.DataForSEOClient, settings external.SettingsProvider) aivis.DataForSEOAIClient {
	return &dataForSEOAIClientAdapter{
		dfs:      dfs,
		settings: settings,
	}
}

func (a *dataForSEOAIClientAdapter) IsConfigured(ctx context.Context) bool {
	if a == nil || a.dfs == nil || a.settings == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s, err := a.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return false
	}
	return strings.TrimSpace(s.DataForSEOLogin) != "" && strings.TrimSpace(s.DataForSEOPassword) != ""
}

func mapExternalError(err error) error {
	if err == nil {
		return nil
	}
	var aiErr *aivis.AiVisibilityError
	if errors.As(err, &aiErr) {
		return err
	}
	switch {
	case errors.Is(err, domain.ErrExternalNotConfigured):
		return aivis.ErrProviderNotConfigured(err.Error())
	case errors.Is(err, domain.ErrBudgetExceeded):
		return aivis.ErrCostLimitExceeded(err.Error())
	case errors.Is(err, domain.ErrInvalidModelName):
		return aivis.ErrInvalidModelName(err.Error())
	default:
		var charged *external.ChargedTaskError
		if errors.As(err, &charged) && charged != nil {
			return &aivis.ChargedUpstreamError{
				UpstreamStatusCode: charged.UpstreamStatusCode,
				ParseError:         charged.ParseError,
				IsInvalidField:     charged.IsInvalidField,
				Err:                err,
			}
		}
		return err
	}
}

func trackingEndpointSpec(engine aivis.Engine, mode string) (path string, product external.ProductLine, treatNoResults bool, err error) {
	switch engine {
	case aivis.EngineChatGPT:
		return "/v3/ai_optimization/chat_gpt/llm_scraper/" + mode, external.ProductAIOptimization, false, nil
	case aivis.EngineGemini:
		return "/v3/ai_optimization/gemini/llm_scraper/" + mode, external.ProductAIOptimization, false, nil
	case aivis.EngineGoogleAIOverview:
		return "/v3/serp/google/organic/" + mode, external.ProductSERP, true, nil
	case aivis.EngineGoogleAIMode:
		return "/v3/serp/google/ai_mode/" + mode, external.ProductSERP, true, nil
	default:
		return "", "", false, fmt.Errorf("%w: engine %q does not support Track A/B endpoint %q", domain.ErrValidation, engine, mode)
	}
}

func buildTrackingTaskPayload(engine aivis.Engine, prompt string, locationCode int, languageCode, tag string) map[string]any {
	item := map[string]any{
		"keyword":       aivis.EscapeTrackingPrompt(domain.SanitizeNUL(prompt)),
		"location_code": locationCode,
		"language_code": aivis.MapEngineLanguage(engine, languageCode),
	}
	if engine == aivis.EngineGoogleAIOverview {
		item["depth"] = 10
		item["load_async_ai_overview"] = true
	}
	if trimmedTag := strings.TrimSpace(domain.SanitizeNUL(tag)); trimmedTag != "" {
		item["tag"] = trimmedTag
	}
	return item
}

func extractTaskTag(rawData json.RawMessage, fallback string) string {
	if len(bytes.TrimSpace(rawData)) > 0 {
		var data struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(rawData, &data); err == nil && strings.TrimSpace(data.Tag) != "" {
			return strings.TrimSpace(domain.SanitizeNUL(data.Tag))
		}
	}
	return fallback
}

func firstNonNullJSON(items []json.RawMessage) json.RawMessage {
	for _, raw := range items {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		out := make([]byte, len(trimmed))
		copy(out, trimmed)
		return json.RawMessage(out)
	}
	return nil
}

func (a *dataForSEOAIClientAdapter) PostTrackingTasks(ctx context.Context, req aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	if a == nil || a.dfs == nil {
		return aivis.TrackingTaskPostResp{}, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	if len(req.Tasks) == 0 || len(req.Tasks) > maxTaskPostBatchSize {
		return aivis.TrackingTaskPostResp{}, fmt.Errorf("%w: task_post batch must contain 1..%d tasks", domain.ErrValidation, maxTaskPostBatchSize)
	}
	path, product, _, err := trackingEndpointSpec(req.Engine, "task_post")
	if err != nil {
		return aivis.TrackingTaskPostResp{}, err
	}

	body := make([]map[string]any, 0, len(req.Tasks))
	for _, t := range req.Tasks {
		body = append(body, buildTrackingTaskPayload(req.Engine, t.Prompt, req.LocationCode, req.LanguageCode, t.Tag))
	}

	ctx = attachProjectID(ctx, req.ProjectID)

	paidResp, err := a.dfs.DoPaidMultiTask(ctx, external.PaidCallRequest{
		Product:               product,
		Operation:             external.OperationAITrackingTaskPost,
		Method:                http.MethodPost,
		Path:                  path,
		Body:                  body,
		EstimateInput:         external.EstimateInput{TaskCount: len(req.Tasks)},
		ExpectedTaskStatus:    20100,
		TreatNoResultsAsEmpty: false,
		Retryable:             false,
	}, nil)
	if err != nil {
		return aivis.TrackingTaskPostResp{}, mapExternalError(err)
	}

	posted := make([]aivis.TrackingTaskPosted, 0, len(paidResp.Tasks))
	for i, task := range paidResp.Tasks {
		fallbackTag := ""
		if i < len(req.Tasks) {
			fallbackTag = req.Tasks[i].Tag
		}
		costUSD := 0.0
		if task.Cost != nil && *task.Cost >= 0 {
			costUSD = *task.Cost
		}
		posted = append(posted, aivis.TrackingTaskPosted{
			Tag:                extractTaskTag(task.Data, fallbackTag),
			TaskID:             strings.TrimSpace(domain.SanitizeNUL(task.ID)),
			Accepted:           task.StatusCode == 20100 && strings.TrimSpace(task.ID) != "",
			UpstreamStatusCode: task.StatusCode,
			StatusMessage:      domain.SanitizeNUL(task.StatusMessage),
			CostUSD:            costUSD,
		})
	}

	return aivis.TrackingTaskPostResp{
		Tasks:         posted,
		ActualCostUSD: paidResp.ActualCostUSD,
	}, nil
}

func (a *dataForSEOAIClientAdapter) FetchTrackingLive(ctx context.Context, req aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	if a == nil || a.dfs == nil {
		return aivis.TrackingLiveResp{}, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	path, product, treatNoResults, err := trackingEndpointSpec(req.Engine, "live/advanced")
	if err != nil {
		return aivis.TrackingLiveResp{}, err
	}

	body := []map[string]any{
		buildTrackingTaskPayload(req.Engine, req.Prompt, req.LocationCode, req.LanguageCode, req.Tag),
	}

	ctx = attachProjectID(ctx, req.ProjectID)

	paidResp, err := a.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:               product,
		Operation:             external.OperationAITrackingLive,
		Method:                http.MethodPost,
		Path:                  path,
		Body:                  body,
		EstimateInput:         external.EstimateInput{},
		ExpectedTaskStatus:    20000,
		TreatNoResultsAsEmpty: treatNoResults,
		Retryable:             false,
	}, nil)
	if err != nil {
		return aivis.TrackingLiveResp{}, mapExternalError(err)
	}

	noResults := paidResp.UpstreamStatusCode == 40501
	var result json.RawMessage
	if !noResults {
		result = firstNonNullJSON(paidResp.Task.Result)
	}

	return aivis.TrackingLiveResp{
		TaskID:             strings.TrimSpace(domain.SanitizeNUL(paidResp.Task.ID)),
		NoResults:          noResults,
		UpstreamStatusCode: paidResp.UpstreamStatusCode,
		StatusMessage:      domain.SanitizeNUL(paidResp.Task.StatusMessage),
		Result:             result,
		ActualCostUSD:      paidResp.ActualCostUSD,
	}, nil
}

func (a *dataForSEOAIClientAdapter) GetTrackingTaskResult(ctx context.Context, engine aivis.Engine, taskID string) (aivis.TrackingTaskOutcome, error) {
	if a == nil || a.dfs == nil {
		return aivis.TrackingTaskOutcome{}, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	trimmedID := strings.TrimSpace(domain.SanitizeNUL(taskID))
	if trimmedID == "" {
		return aivis.TrackingTaskOutcome{}, fmt.Errorf("%w: task_id is required", domain.ErrValidation)
	}
	basePath, _, treatNoResults, err := trackingEndpointSpec(engine, "task_get/advanced")
	if err != nil {
		return aivis.TrackingTaskOutcome{}, err
	}

	ctx = attachProjectID(ctx, uuid.Nil)

	out, err := a.dfs.FetchTaskResult(ctx, basePath+"/"+trimmedID)
	if err != nil {
		return aivis.TrackingTaskOutcome{}, mapExternalError(err)
	}

	state := aivis.TaskOutcomeFailed
	switch out.State {
	case external.TaskStatePending:
		state = aivis.TaskOutcomePending
	case external.TaskStateCompleted:
		state = aivis.TaskOutcomeCompleted
	case external.TaskStateFailed:
		state = aivis.TaskOutcomeFailed
	}

	noResults := state == aivis.TaskOutcomeCompleted && treatNoResults && out.UpstreamStatusCode == 40501
	var result json.RawMessage
	if state == aivis.TaskOutcomeCompleted && !noResults {
		result = firstNonNullJSON(out.Task.Result)
	}

	return aivis.TrackingTaskOutcome{
		State:              state,
		Retryable:          out.Retryable,
		NoResults:          noResults,
		TaskID:             strings.TrimSpace(domain.SanitizeNUL(out.Task.ID)),
		UpstreamStatusCode: out.UpstreamStatusCode,
		StatusMessage:      domain.SanitizeNUL(out.StatusMessage),
		Result:             result,
	}, nil
}

func (a *dataForSEOAIClientAdapter) ListLLMModels(ctx context.Context, slug aivis.ModelSlug) ([]string, error) {
	if a == nil || a.dfs == nil {
		return nil, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	ctx = attachProjectID(ctx, uuid.Nil)
	names, err := a.dfs.ListAIModelNames(ctx, external.AIModelEngine(slug))
	if err != nil {
		return nil, mapExternalError(err)
	}
	return names, nil
}

func (a *dataForSEOAIClientAdapter) ResolveLatestModelName(ctx context.Context, slug aivis.ModelSlug) (string, error) {
	if a == nil || a.dfs == nil {
		return "", aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	ctx = attachProjectID(ctx, uuid.Nil)
	name, err := a.dfs.ResolveLatestModelName(ctx, external.AIModelEngine(slug))
	if err != nil {
		return "", mapExternalError(err)
	}
	return name, nil
}

func (a *dataForSEOAIClientAdapter) ValidateModelName(ctx context.Context, slug aivis.ModelSlug, modelName string) error {
	if a == nil || a.dfs == nil {
		return aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	ctx = attachProjectID(ctx, uuid.Nil)
	return mapExternalError(a.dfs.ValidateModelName(ctx, external.AIModelEngine(slug), modelName))
}

func isValidModelSlug(slug aivis.ModelSlug) bool {
	switch slug {
	case aivis.ModelSlugChatGPT, aivis.ModelSlugClaude, aivis.ModelSlugGemini, aivis.ModelSlugPerplexity:
		return true
	default:
		return false
	}
}

func (a *dataForSEOAIClientAdapter) FetchLLMResponse(ctx context.Context, req aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	if a == nil || a.dfs == nil {
		return aivis.LLMResponseResult{}, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	if !isValidModelSlug(req.Slug) {
		return aivis.LLMResponseResult{}, aivis.ErrInvalidModelName(fmt.Sprintf("unsupported LLM model slug %q", req.Slug))
	}
	modelName := strings.TrimSpace(domain.SanitizeNUL(req.ModelName))
	if modelName == "" {
		return aivis.LLMResponseResult{}, aivis.ErrInvalidModelName(fmt.Sprintf("model_name is required for %s", req.Slug))
	}

	maxOutputTokens := req.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = defaultTrackCMaxOutputTokens
	}

	item := map[string]any{
		"user_prompt":       domain.SanitizeNUL(req.UserPrompt),
		"model_name":        modelName,
		"web_search":        req.WebSearch,
		"max_output_tokens": maxOutputTokens,
	}

	// force_web_search is Claude-only when web_search is enabled.
	// web_search_country_iso_code is forwarded when web_search is enabled for
	// claude (allowlisted), chat_gpt, and perplexity; omitted for gemini and when !web_search.
	if req.WebSearch {
		if req.ForceWebSearch && req.Slug == aivis.ModelSlugClaude {
			item["force_web_search"] = true
		}
		if cc := strings.ToUpper(strings.TrimSpace(domain.SanitizeNUL(req.WebSearchCountryISOCode))); cc != "" {
			switch req.Slug {
			case aivis.ModelSlugClaude:
				if _, ok := claudeAllowedCountrySet[cc]; !ok {
					return aivis.LLMResponseResult{}, aivis.ErrUnsupportedMarket(fmt.Sprintf("country %q is not supported for Claude web search", cc))
				}
				item["web_search_country_iso_code"] = cc
			case aivis.ModelSlugChatGPT, aivis.ModelSlugPerplexity:
				item["web_search_country_iso_code"] = cc
			case aivis.ModelSlugGemini:
				// Gemini LLM Responses does not support web_search_country_iso_code.
			}
		}
	}

	if sysMsg := strings.TrimSpace(domain.SanitizeNUL(req.SystemMessage)); sysMsg != "" {
		item["system_message"] = sysMsg
	}
	if req.Temperature != nil {
		item["temperature"] = *req.Temperature
	}
	if tag := strings.TrimSpace(domain.SanitizeNUL(req.Tag)); tag != "" {
		item["tag"] = tag
	}

	ctx = attachProjectID(ctx, req.ProjectID)

	path := fmt.Sprintf("/v3/ai_optimization/%s/llm_responses/live", req.Slug)
	paidResp, err := a.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:   external.ProductAIOptimization,
		Operation: external.OperationAILLMResponse,
		Method:    http.MethodPost,
		Path:      path,
		Body:      []map[string]any{item},
		EstimateInput: external.EstimateInput{
			Engine:           string(req.Slug),
			DisableWebSearch: !req.WebSearch,
		},
		ExpectedTaskStatus:    20000,
		TreatNoResultsAsEmpty: false,
		Retryable:             false,
	}, nil)
	if err != nil {
		return aivis.LLMResponseResult{}, mapExternalError(err)
	}

	return aivis.LLMResponseResult{
		TaskID:             strings.TrimSpace(domain.SanitizeNUL(paidResp.Task.ID)),
		ModelName:          modelName,
		UpstreamStatusCode: paidResp.UpstreamStatusCode,
		StatusMessage:      domain.SanitizeNUL(paidResp.Task.StatusMessage),
		Result:             firstNonNullJSON(paidResp.Task.Result),
		ActualCostUSD:      paidResp.ActualCostUSD,
	}, nil
}

type llmMentionsPlatformBucket struct {
	Key         string   `json:"key"`
	Mentions    *float64 `json:"mentions"`
	Impressions *float64 `json:"impressions"`
}

type llmMentionsMetricsObj struct {
	Mentions    *float64        `json:"mentions"`
	Impressions *float64        `json:"impressions"`
	Platform    json.RawMessage `json:"platform"`
	Total       json.RawMessage `json:"total"`
}

func decodeMetricsObject(raw json.RawMessage, reqPlatform string) (mentions int, impressions int, hasData bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, 0, false
	}
	var obj llmMentionsMetricsObj
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return 0, 0, false
	}
	if obj.Mentions != nil || obj.Impressions != nil {
		if obj.Mentions != nil {
			mentions = int(math.Round(*obj.Mentions))
		}
		if obj.Impressions != nil {
			impressions = int(math.Round(*obj.Impressions))
		}
		return mentions, impressions, true
	}
	platformTrimmed := bytes.TrimSpace(obj.Platform)
	if len(platformTrimmed) > 0 && platformTrimmed[0] == '[' {
		var buckets []llmMentionsPlatformBucket
		if err := json.Unmarshal(platformTrimmed, &buckets); err == nil && len(buckets) > 0 {
			var matched []llmMentionsPlatformBucket
			if p := strings.TrimSpace(reqPlatform); p != "" {
				hasKeyed := false
				for _, b := range buckets {
					bk := strings.TrimSpace(b.Key)
					if bk != "" {
						hasKeyed = true
					}
					if strings.EqualFold(bk, p) {
						matched = append(matched, b)
					}
				}
				if len(matched) == 0 && !hasKeyed {
					matched = buckets
				}
			} else {
				matched = buckets
			}
			for _, b := range matched {
				if b.Mentions != nil {
					mentions += int(math.Round(*b.Mentions))
					hasData = true
				}
				if b.Impressions != nil {
					impressions += int(math.Round(*b.Impressions))
					hasData = true
				}
			}
			if hasData {
				return mentions, impressions, true
			}
		}
	}
	totalTrimmed := bytes.TrimSpace(obj.Total)
	if len(totalTrimmed) > 0 && !bytes.Equal(totalTrimmed, []byte("null")) {
		return decodeMetricsObject(totalTrimmed, reqPlatform)
	}
	return 0, 0, false
}

func extractEntityTitles(raws []json.RawMessage) []string {
	if len(raws) == 0 {
		return nil
	}
	out := make([]string, 0, len(raws))
	for _, r := range raws {
		var obj struct {
			Title string `json:"title"`
		}
		var title string
		if err := json.Unmarshal(r, &obj); err == nil && strings.TrimSpace(obj.Title) != "" {
			title = obj.Title
		} else {
			var s string
			if err := json.Unmarshal(r, &s); err == nil {
				title = s
			}
		}
		if clean := strings.TrimSpace(domain.SanitizeNUL(title)); clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func extractSamplePrompts(raws []json.RawMessage) []string {
	if len(raws) == 0 {
		return nil
	}
	out := make([]string, 0, len(raws))
	for _, r := range raws {
		var s string
		if err := json.Unmarshal(r, &s); err == nil {
			if clean := strings.TrimSpace(domain.SanitizeNUL(s)); clean != "" {
				out = append(out, clean)
			}
			continue
		}
		var obj struct {
			Question string `json:"question"`
			Prompt   string `json:"prompt"`
			Text     string `json:"text"`
			Title    string `json:"title"`
			Key      string `json:"key"`
		}
		if err := json.Unmarshal(r, &obj); err == nil {
			for _, cand := range []string{obj.Question, obj.Prompt, obj.Text, obj.Title, obj.Key} {
				if clean := strings.TrimSpace(domain.SanitizeNUL(cand)); clean != "" {
					out = append(out, clean)
					break
				}
			}
		}
	}
	return out
}

func extractHostFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
}

func (a *dataForSEOAIClientAdapter) MentionsSearch(ctx context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	if a == nil || a.dfs == nil {
		return nil, 0, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	payload := map[string]any{}
	if req.Platform != "" {
		payload["platform"] = req.Platform
	}
	if len(req.Target) > 0 {
		payload["target"] = req.Target
	}
	if req.LocationCode > 0 {
		payload["location_code"] = req.LocationCode
	}
	if req.LanguageCode != "" {
		payload["language_code"] = req.LanguageCode
	}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	if req.Offset > 0 {
		payload["offset"] = req.Offset
	}
	if len(req.OrderBy) > 0 {
		payload["order_by"] = req.OrderBy
	}
	if len(req.Filters) > 0 {
		payload["filters"] = req.Filters
	}
	ctx = attachProjectID(ctx, req.ProjectID)

	paidResp, err := a.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:            external.ProductAIOptimization,
		Operation:          external.OperationAIMentionsSearch,
		Method:             http.MethodPost,
		Path:               "/v3/ai_optimization/llm_mentions/search/live",
		Body:               []map[string]any{payload},
		EstimateInput:      external.EstimateInput{Rows: req.Limit},
		ExpectedTaskStatus: 20000,
		Retryable:          false,
	}, nil)
	if err != nil {
		return nil, 0, mapExternalError(err)
	}

	raw := firstNonNullJSON(paidResp.Task.Result)
	if len(raw) == 0 {
		return []aivis.MentionItem{}, paidResp.ActualCostUSD, nil
	}
	var env struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, paidResp.ActualCostUSD, fmt.Errorf("%w: decode mentions search result: %v", domain.ErrInvalidResponse, err)
	}
	out := make([]aivis.MentionItem, 0, len(env.Items))
	for _, rawItem := range env.Items {
		var parsed struct {
			Platform       string  `json:"platform"`
			Question       string  `json:"question"`
			Answer         string  `json:"answer"`
			AISearchVolume float64 `json:"ai_search_volume"`
			Sources        []struct {
				URL   string  `json:"url"`
				Title *string `json:"title"`
			} `json:"sources"`
			BrandEntities []json.RawMessage `json:"brand_entities"`
		}
		_ = json.Unmarshal(rawItem, &parsed)
		srcs := make([]aivis.RawCitation, 0, len(parsed.Sources))
		for _, s := range parsed.Sources {
			var titlePtr *string
			if s.Title != nil {
				t := domain.SanitizeNUL(*s.Title)
				titlePtr = &t
			}
			srcs = append(srcs, aivis.RawCitation{
				URL:    domain.SanitizeNUL(s.URL),
				Title:  titlePtr,
				Origin: aivis.SourceOriginReference,
			})
		}
		vol := 0
		if parsed.AISearchVolume > 0 {
			vol = int(math.Round(parsed.AISearchVolume))
		}
		out = append(out, aivis.MentionItem{
			Platform:       domain.SanitizeNUL(parsed.Platform),
			Question:       domain.SanitizeNUL(parsed.Question),
			Answer:         domain.SanitizeNUL(parsed.Answer),
			AISearchVolume: vol,
			Sources:        srcs,
			BrandEntities:  extractEntityTitles(parsed.BrandEntities),
			Raw:            append([]byte(nil), rawItem...),
		})
	}
	return out, paidResp.ActualCostUSD, nil
}

func (a *dataForSEOAIClientAdapter) AggregatedMetrics(ctx context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	if a == nil || a.dfs == nil {
		return aivis.AggregatedTotal{}, 0, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	payload := map[string]any{}
	if req.Platform != "" {
		payload["platform"] = req.Platform
	}
	if len(req.Target) > 0 {
		payload["target"] = req.Target
	}
	if req.LocationCode > 0 {
		payload["location_code"] = req.LocationCode
	}
	if req.LanguageCode != "" {
		payload["language_code"] = req.LanguageCode
	}
	if req.InternalListLimit > 0 {
		payload["internal_list_limit"] = req.InternalListLimit
	}
	ctx = attachProjectID(ctx, req.ProjectID)

	paidResp, err := a.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:            external.ProductAIOptimization,
		Operation:          external.OperationAIMentionsAggregated,
		Method:             http.MethodPost,
		Path:               "/v3/ai_optimization/llm_mentions/aggregated_metrics/live",
		Body:               []map[string]any{payload},
		EstimateInput:      external.EstimateInput{},
		ExpectedTaskStatus: 20000,
		Retryable:          false,
	}, nil)
	if err != nil {
		return aivis.AggregatedTotal{}, 0, mapExternalError(err)
	}

	raw := firstNonNullJSON(paidResp.Task.Result)
	out := aivis.AggregatedTotal{Raw: raw}
	if len(raw) > 0 {
		mentions, impressions, hasData := decodeMetricsObject(raw, req.Platform)
		out.Mentions = mentions
		out.Impressions = impressions
		out.HasData = hasData
	}
	return out, paidResp.ActualCostUSD, nil
}

func (a *dataForSEOAIClientAdapter) TopPages(ctx context.Context, req aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	if a == nil || a.dfs == nil {
		return nil, 0, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	payload := map[string]any{}
	if req.Platform != "" {
		payload["platform"] = req.Platform
	}
	if len(req.Target) > 0 {
		payload["target"] = req.Target
	}
	if req.LocationCode > 0 {
		payload["location_code"] = req.LocationCode
	}
	if req.LanguageCode != "" {
		payload["language_code"] = req.LanguageCode
	}
	if req.LinksScope != "" {
		payload["links_scope"] = req.LinksScope
	}
	if req.ItemsListLimit > 0 {
		payload["items_list_limit"] = req.ItemsListLimit
	}
	if req.InternalListLimit > 0 {
		payload["internal_list_limit"] = req.InternalListLimit
	}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	ctx = attachProjectID(ctx, req.ProjectID)

	paidResp, err := a.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:            external.ProductAIOptimization,
		Operation:          external.OperationAIMentionsTopPages,
		Method:             http.MethodPost,
		Path:               "/v3/ai_optimization/llm_mentions/top_pages/live",
		Body:               []map[string]any{payload},
		EstimateInput:      external.EstimateInput{},
		ExpectedTaskStatus: 20000,
		Retryable:          false,
	}, nil)
	if err != nil {
		return nil, 0, mapExternalError(err)
	}

	raw := firstNonNullJSON(paidResp.Task.Result)
	if len(raw) == 0 {
		return []aivis.TopPagesItem{}, paidResp.ActualCostUSD, nil
	}
	var env struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, paidResp.ActualCostUSD, fmt.Errorf("%w: decode top_pages result: %v", domain.ErrInvalidResponse, err)
	}
	out := make([]aivis.TopPagesItem, 0, len(env.Items))
	for _, rawItem := range env.Items {
		var parsed struct {
			Key           string            `json:"key"`
			URL           string            `json:"url"`
			Domain        string            `json:"domain"`
			Title         *string           `json:"title"`
			Mentions      *float64          `json:"mentions"`
			SamplePrompts []json.RawMessage `json:"sample_prompts"`
			Questions     []json.RawMessage `json:"questions"`
			Prompts       []json.RawMessage `json:"prompts"`
		}
		_ = json.Unmarshal(rawItem, &parsed)
		u := strings.TrimSpace(domain.SanitizeNUL(parsed.URL))
		if u == "" {
			u = strings.TrimSpace(domain.SanitizeNUL(parsed.Key))
		}
		dom := strings.TrimSpace(domain.SanitizeNUL(parsed.Domain))
		if dom == "" && u != "" {
			dom = extractHostFromURL(u)
		}
		var titlePtr *string
		if parsed.Title != nil {
			if cleanTitle := strings.TrimSpace(domain.SanitizeNUL(*parsed.Title)); cleanTitle != "" {
				titlePtr = &cleanTitle
			}
		}
		mentions := 0
		if parsed.Mentions != nil {
			mentions = int(math.Round(*parsed.Mentions))
		} else {
			m, _, _ := decodeMetricsObject(rawItem, req.Platform)
			mentions = m
		}
		rawPrompts := parsed.SamplePrompts
		if len(rawPrompts) == 0 {
			rawPrompts = parsed.Questions
		}
		if len(rawPrompts) == 0 {
			rawPrompts = parsed.Prompts
		}
		out = append(out, aivis.TopPagesItem{
			URL:           u,
			Domain:        dom,
			Title:         titlePtr,
			Mentions:      mentions,
			SamplePrompts: extractSamplePrompts(rawPrompts),
			Raw:           append([]byte(nil), rawItem...),
		})
	}
	return out, paidResp.ActualCostUSD, nil
}

func (a *dataForSEOAIClientAdapter) CrossAggregatedMetrics(ctx context.Context, req aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	if a == nil || a.dfs == nil {
		return nil, 0, aivis.ErrProviderNotConfigured("DataForSEO client is not configured")
	}
	payload := map[string]any{}
	if req.Platform != "" {
		payload["platform"] = req.Platform
	}
	if len(req.AggregationKeys) > 0 {
		payload["aggregation_keys"] = req.AggregationKeys
	}
	if req.LocationCode > 0 {
		payload["location_code"] = req.LocationCode
	}
	if req.LanguageCode != "" {
		payload["language_code"] = req.LanguageCode
	}
	if req.InternalListLimit > 0 {
		payload["internal_list_limit"] = req.InternalListLimit
	}
	ctx = attachProjectID(ctx, req.ProjectID)

	paidResp, err := a.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:            external.ProductAIOptimization,
		Operation:          external.OperationAIMentionsCrossAggregated,
		Method:             http.MethodPost,
		Path:               "/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live",
		Body:               []map[string]any{payload},
		EstimateInput:      external.EstimateInput{},
		ExpectedTaskStatus: 20000,
		Retryable:          false,
	}, nil)
	if err != nil {
		return nil, 0, mapExternalError(err)
	}

	raw := firstNonNullJSON(paidResp.Task.Result)
	if len(raw) == 0 {
		return []aivis.CrossAggregatedItem{}, paidResp.ActualCostUSD, nil
	}
	var env struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, paidResp.ActualCostUSD, fmt.Errorf("%w: decode cross_aggregated_metrics result: %v", domain.ErrInvalidResponse, err)
	}
	trimmedItems := bytes.TrimSpace(env.Items)
	if len(trimmedItems) == 0 || bytes.Equal(trimmedItems, []byte("null")) {
		return []aivis.CrossAggregatedItem{}, paidResp.ActualCostUSD, nil
	}

	switch trimmedItems[0] {
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(trimmedItems, &arr); err != nil {
			return nil, paidResp.ActualCostUSD, fmt.Errorf("%w: decode cross_aggregated_metrics items array: %v", domain.ErrInvalidResponse, err)
		}
		out := make([]aivis.CrossAggregatedItem, 0, len(arr))
		for _, rawItem := range arr {
			var header struct {
				Key string `json:"key"`
			}
			_ = json.Unmarshal(rawItem, &header)
			mentions, impressions, hasData := decodeMetricsObject(rawItem, req.Platform)
			out = append(out, aivis.CrossAggregatedItem{
				Key:         domain.SanitizeNUL(header.Key),
				Mentions:    mentions,
				Impressions: impressions,
				HasData:     hasData,
				Raw:         append([]byte(nil), rawItem...),
			})
		}
		return out, paidResp.ActualCostUSD, nil

	case '{':
		var objMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmedItems, &objMap); err != nil {
			return nil, paidResp.ActualCostUSD, fmt.Errorf("%w: decode cross_aggregated_metrics items map: %v", domain.ErrInvalidResponse, err)
		}
		keys := make([]string, 0, len(objMap))
		for k := range objMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]aivis.CrossAggregatedItem, 0, len(keys))
		for _, k := range keys {
			rawVal := objMap[k]
			mentions, impressions, hasData := decodeMetricsObject(rawVal, req.Platform)
			out = append(out, aivis.CrossAggregatedItem{
				Key:         domain.SanitizeNUL(k),
				Mentions:    mentions,
				Impressions: impressions,
				HasData:     hasData,
				Raw:         append([]byte(nil), rawVal...),
			})
		}
		return out, paidResp.ActualCostUSD, nil

	default:
		return nil, paidResp.ActualCostUSD, fmt.Errorf("%w: decode cross_aggregated_metrics items: unexpected JSON token %q", domain.ErrInvalidResponse, string(trimmedItems[0]))
	}
}

// --- RelevanceLLMClient adapter ---

type relevanceLLMClientAdapter struct {
	llm      *external.LLMClient
	settings external.SettingsProvider
}

// NewRelevanceLLMClientAdapter adapts Wave 10's LLMClient into the aivis.RelevanceLLMClient port.
func NewRelevanceLLMClientAdapter(llm *external.LLMClient, settings external.SettingsProvider) aivis.RelevanceLLMClient {
	return &relevanceLLMClientAdapter{
		llm:      llm,
		settings: settings,
	}
}

func (a *relevanceLLMClientAdapter) IsConfigured(ctx context.Context) bool {
	if a == nil || a.llm == nil || a.settings == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s, err := a.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return false
	}
	return strings.TrimSpace(s.OpenRouterAPIKey) != ""
}

func stripMarkdownJSONFence(raw string) string {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	trimmed = strings.TrimPrefix(trimmed, "```")
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
		trimmed = trimmed[nl+1:]
	}
	if idx := strings.LastIndex(trimmed, "```"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return strings.TrimSpace(trimmed)
}

func (a *relevanceLLMClientAdapter) FilterRelevantQuestionIDs(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) ([]int, float64, error) {
	if a == nil || a.llm == nil {
		return nil, 0, aivis.ErrProviderNotConfigured("LLM client is not configured")
	}
	if maxTokens <= 0 {
		maxTokens = defaultLLMGenerateMaxTokens
	}
	ctx = attachProjectID(ctx, uuid.Nil)
	callCtx, cancel := context.WithTimeout(ctx, defaultLLMCallTimeout)
	defer cancel()

	resp, err := a.llm.Complete(callCtx, external.LLMRequest{
		Messages: []external.LLMMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		MaxTokens:       maxTokens,
		ReasoningEffort: "low",
		ResponseFormat:  &external.LLMResponseFormat{Type: "json_object"},
	})
	if err != nil {
		return nil, 0, mapExternalError(err)
	}

	var parsed struct {
		Relevant []int `json:"relevant"`
	}
	content := stripMarkdownJSONFence(resp.Content)
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return nil, resp.Usage.SettledCostUSD, fmt.Errorf("%w: decode relevance filter JSON: %v", domain.ErrInvalidResponse, err)
	}
	if parsed.Relevant == nil {
		parsed.Relevant = []int{}
	}
	return parsed.Relevant, resp.Usage.SettledCostUSD, nil
}

func (a *relevanceLLMClientAdapter) GenerateTopicPrompts(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (aivis.GeneratedTopic, float64, error) {
	if a == nil || a.llm == nil {
		return aivis.GeneratedTopic{}, 0, aivis.ErrProviderNotConfigured("LLM client is not configured")
	}
	if maxTokens <= 0 {
		maxTokens = defaultLLMGenerateMaxTokens
	}
	ctx = attachProjectID(ctx, uuid.Nil)
	callCtx, cancel := context.WithTimeout(ctx, defaultLLMCallTimeout)
	defer cancel()

	resp, err := a.llm.Complete(callCtx, external.LLMRequest{
		Messages: []external.LLMMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		MaxTokens:       maxTokens,
		ReasoningEffort: "low",
		ResponseFormat:  &external.LLMResponseFormat{Type: "json_object"},
	})
	if err != nil {
		return aivis.GeneratedTopic{}, 0, mapExternalError(err)
	}

	var parsed aivis.GeneratedTopic
	content := stripMarkdownJSONFence(resp.Content)
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return aivis.GeneratedTopic{}, resp.Usage.SettledCostUSD, fmt.Errorf("%w: decode generated topic prompts JSON: %v", domain.ErrInvalidResponse, err)
	}
	parsed.Name = strings.TrimSpace(domain.SanitizeNUL(parsed.Name))
	if parsed.Prompts == nil {
		parsed.Prompts = []string{}
	}
	return parsed, resp.Usage.SettledCostUSD, nil
}

// --- BudgetChecker adapter ---

type budgetCheckerAdapter struct {
	guard *external.BudgetGuard
}

// NewBudgetCheckerAdapter adapts Wave 10's read-only BudgetGuard.CheckBudget into aivis.BudgetChecker.
func NewBudgetCheckerAdapter(guard *external.BudgetGuard) aivis.BudgetChecker {
	return &budgetCheckerAdapter{guard: guard}
}

func (a *budgetCheckerAdapter) CheckBudget(ctx context.Context, projectID uuid.UUID, estimatedUpperBoundUSD float64, callerMaxCostUSD *float64) error {
	if a == nil || a.guard == nil {
		return fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	ctx = attachProjectID(ctx, projectID)
	if callerMaxCostUSD != nil {
		ctx = external.WithMaxCostUSD(ctx, *callerMaxCostUSD)
	}
	if err := a.guard.CheckBudget(ctx, "aivis.preflight", estimatedUpperBoundUSD); err != nil {
		return mapExternalError(err)
	}
	return nil
}
