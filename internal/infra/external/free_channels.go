package external

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// AIModelEngine identifies a DataForSEO AI Optimization LLM Responses engine.
type AIModelEngine string

const (
	EngineChatGPT    AIModelEngine = "chat_gpt"
	EngineClaude     AIModelEngine = "claude"
	EngineGemini     AIModelEngine = "gemini"
	EnginePerplexity AIModelEngine = "perplexity"
)

// TaskState describes the lifecycle state of an async DataForSEO task retrieved via task_get.
type TaskState string

const (
	TaskStatePending   TaskState = "pending"
	TaskStateCompleted TaskState = "completed"
	TaskStateFailed    TaskState = "failed"
)

// TaskGetOutcome is the structured result of a free task_get/* retrieval call.
type TaskGetOutcome struct {
	State              TaskState
	Retryable          bool
	Task               DataForSEOTask
	UpstreamStatusCode int
	StatusMessage      string
}

// UserDataSnapshot captures a live DataForSEO account balance and usage statistics snapshot.
type UserDataSnapshot struct {
	Provider     string         `json:"provider"`
	Login        string         `json:"login"`
	Timezone     string         `json:"timezone"`
	MoneyTotal   float64        `json:"total_deposited_usd"`
	MoneyBalance float64        `json:"balance_usd"`
	DayStats     map[string]any `json:"day_stats"`
	MinuteStats  map[string]any `json:"minute_stats"`
	CheckedAt    time.Time      `json:"checked_at"`
}

// SERPLocationRow represents a single row from /v3/serp/google/locations/{iso}.
type SERPLocationRow struct {
	LocationCode       int    `json:"location_code"`
	LocationName       string `json:"location_name"`
	LocationCodeParent *int   `json:"location_code_parent"`
	CountryISOCode     string `json:"country_iso_code"`
	LocationType       string `json:"location_type"`
}

const (
	// MaxGotoURLsPerRequest bounds the number of Google redirect URLs sent per goto_url_converter batch.
	MaxGotoURLsPerRequest = 100

	gotoCacheNamespace     = "dfs_goto"
	gotoCacheSchemaVersion = 1
	gotoCacheTTL           = 24 * time.Hour

	aiModelsCacheNamespace     = "dfs_ai_models"
	aiModelsCacheSchemaVersion = 1
	aiModelsCacheTTL           = 1 * time.Hour

	sandboxProbeTimeout = 10 * time.Second
	sandboxProbePath    = "/v3/serp/google/organic/live/advanced"
)

var (
	taskGetPathRe = regexp.MustCompile(`^/v3/[a-z0-9_/]+/task_get/(?:advanced/)?[A-Za-z0-9_-]+$`)
	isoCountryRe  = regexp.MustCompile(`^[a-z]{2}$`)

	// FallbackModelNames holds the static Spec §6.1 snapshot fallback catalogs used when live
	// catalog fetches fail transiently or return an empty list (never cached).
	FallbackModelNames = map[AIModelEngine][]string{
		EngineChatGPT:    {"gpt-5.6-luna", "gpt-5.5", "gpt-5.4", "gpt-5.2", "gpt-5.1", "gpt-5"},
		EngineClaude:     {"claude-sonnet-5", "claude-sonnet-4-6", "claude-sonnet-4-5"},
		EngineGemini:     {"gemini-3.5-flash"},
		EnginePerplexity: {"sonar-reasoning-pro", "sonar-pro", "sonar"},
	}

	// PinnedModelNames maps engines to their preferred flagship model whenever present in the live catalog.
	PinnedModelNames = map[AIModelEngine]string{
		EngineChatGPT: "gpt-5.6-luna",
		EngineClaude:  "claude-sonnet-5",
		EngineGemini:  "gemini-3.5-flash",
	}

	// LatestRules selects the highest numeric dotted/hyphenated version when no pinned flagship is present.
	LatestRules = map[AIModelEngine]*regexp.Regexp{
		EngineChatGPT:    regexp.MustCompile(`^gpt-(\d+(?:\.\d+)*)$`),
		EngineClaude:     regexp.MustCompile(`^claude-sonnet-(\d+(?:-\d+)*)$`),
		EngineGemini:     regexp.MustCompile(`^gemini-(\d+(?:\.\d+)*)-flash$`),
		EnginePerplexity: regexp.MustCompile(`^sonar-reasoning-pro$`),
	}
)

type cachedModelCatalog struct {
	names     []string
	expiresAt time.Time
}

type modelFlight struct {
	done  chan struct{}
	names []string
	err   error
}

func isValidAIModelEngine(engine AIModelEngine) bool {
	switch engine {
	case EngineChatGPT, EngineClaude, EngineGemini, EnginePerplexity:
		return true
	default:
		return false
	}
}

func isValidHTTPURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	return (scheme == "http" || scheme == "https") && parsed.Host != ""
}

func classifyFreeTaskError(endpoint string, task DataForSEOTask) error {
	if isDataForSEOBillingError(task.StatusCode, task.StatusMessage) {
		return fmt.Errorf("%w: DataForSEO task status %d on %s: %s", domain.ErrExternalBalance, task.StatusCode, endpoint, task.StatusMessage)
	}
	if isUpstreamFlakeCode(task.StatusCode) {
		return fmt.Errorf("%w: DataForSEO task status %d on %s: %s", domain.ErrExternalUnavailable, task.StatusCode, endpoint, task.StatusMessage)
	}
	return fmt.Errorf("%w: DataForSEO task status %d on %s: %s", domain.ErrInvalidResponse, task.StatusCode, endpoint, task.StatusMessage)
}

// FetchTaskResult retrieves an asynchronous DataForSEO task via a budget-bypassing free task_get/* path.
func (c *DataForSEOClient) FetchTaskResult(ctx context.Context, taskGetPath string) (TaskGetOutcome, error) {
	trimmed := strings.TrimSpace(taskGetPath)
	if !taskGetPathRe.MatchString(trimmed) {
		return TaskGetOutcome{}, fmt.Errorf("%w: invalid task_get path %q", domain.ErrValidation, domain.SanitizeNUL(trimmed))
	}

	res, err := c.doFree(ctx, trimmed, http.MethodGet, nil, false, "free.task_get")
	if err != nil {
		return TaskGetOutcome{}, err
	}
	if len(res.Envelope.Tasks) == 0 {
		return TaskGetOutcome{}, fmt.Errorf("%w: task_get response missing task entry on %s", domain.ErrInvalidResponse, trimmed)
	}

	task := res.Envelope.Tasks[0]
	switch task.StatusCode {
	case 20100, 40601, 40602:
		return TaskGetOutcome{
			State:              TaskStatePending,
			Retryable:          false,
			Task:               task,
			UpstreamStatusCode: task.StatusCode,
			StatusMessage:      task.StatusMessage,
		}, nil
	case 20000:
		return TaskGetOutcome{
			State:              TaskStateCompleted,
			Retryable:          false,
			Task:               task,
			UpstreamStatusCode: task.StatusCode,
			StatusMessage:      task.StatusMessage,
		}, nil
	case 40501:
		if strings.Contains(strings.ToLower(task.StatusMessage), "no search results") {
			task.Result = nil
			return TaskGetOutcome{
				State:              TaskStateCompleted,
				Retryable:          false,
				Task:               task,
				UpstreamStatusCode: task.StatusCode,
				StatusMessage:      task.StatusMessage,
			}, nil
		}
		return TaskGetOutcome{
			State:              TaskStateFailed,
			Retryable:          false,
			Task:               task,
			UpstreamStatusCode: task.StatusCode,
			StatusMessage:      task.StatusMessage,
		}, nil
	default:
		return TaskGetOutcome{
			State:              TaskStateFailed,
			Retryable:          isUpstreamFlakeCode(task.StatusCode),
			Task:               task,
			UpstreamStatusCode: task.StatusCode,
			StatusMessage:      task.StatusMessage,
		}, nil
	}
}

// ResolveGotoURLs unwraps Google redirect URLs via free POST /v3/appendix/goto_url_converter,
// deduplicating inputs, serving 24h filecache hits first, chunking uncached URLs into batches of 100,
// and omitting unresolved or non-http/https targets cleanly.
func (c *DataForSEOClient) ResolveGotoURLs(ctx context.Context, gotoURLs []string) (map[string]string, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: DataForSEOClient is not initialized", domain.ErrValidation)
	}
	resolved := make(map[string]string)
	if len(gotoURLs) == 0 {
		return resolved, nil
	}

	seen := make(map[string]struct{}, len(gotoURLs))
	uncached := make([]string, 0, len(gotoURLs))
	for _, raw := range gotoURLs {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}

		if c.cache != nil {
			var cached string
			hit, err := c.cache.Get(gotoCacheNamespace, u, gotoCacheSchemaVersion, &cached)
			if err == nil && hit && isValidHTTPURL(cached) {
				resolved[u] = cached
				continue
			}
		}
		uncached = append(uncached, u)
	}

	for start := 0; start < len(uncached); start += MaxGotoURLsPerRequest {
		end := start + MaxGotoURLsPerRequest
		if end > len(uncached) {
			end = len(uncached)
		}
		batch := uncached[start:end]

		res, err := c.doFree(
			ctx,
			"/v3/appendix/goto_url_converter",
			http.MethodPost,
			[]map[string]any{{"goto_urls": batch}},
			false,
			"free.goto_url_converter",
		)
		if err != nil {
			return nil, err
		}
		if len(res.Envelope.Tasks) == 0 {
			return nil, fmt.Errorf("%w: goto_url_converter response missing task entry", domain.ErrInvalidResponse)
		}
		task := res.Envelope.Tasks[0]
		if task.StatusCode != 20000 {
			return nil, classifyFreeTaskError("/v3/appendix/goto_url_converter", task)
		}

		for _, rawRow := range task.Result {
			var row struct {
				GotoURL string `json:"goto_url"`
				URL     string `json:"url"`
			}
			if err := json.Unmarshal(rawRow, &row); err != nil {
				continue
			}
			src := domain.SanitizeNUL(strings.TrimSpace(row.GotoURL))
			dst := domain.SanitizeNUL(strings.TrimSpace(row.URL))
			if src == "" || !isValidHTTPURL(dst) {
				continue
			}
			resolved[src] = dst
			if c.cache != nil {
				if err := c.cache.Set(gotoCacheNamespace, src, gotoCacheSchemaVersion, gotoCacheTTL, dst); err != nil {
					slog.Warn("write dfs_goto filecache entry failed", "error", err)
				}
			}
		}
	}

	return resolved, nil
}

// FetchUserData retrieves a live uncached account balance and spend snapshot via free GET /v3/appendix/user_data.
func (c *DataForSEOClient) FetchUserData(ctx context.Context) (UserDataSnapshot, error) {
	res, err := c.doFree(ctx, "/v3/appendix/user_data", http.MethodGet, nil, false, "free.user_data")
	if err != nil {
		return UserDataSnapshot{}, err
	}
	if len(res.Envelope.Tasks) == 0 {
		return UserDataSnapshot{}, fmt.Errorf("%w: user_data response missing task entry", domain.ErrInvalidResponse)
	}
	task := res.Envelope.Tasks[0]
	if task.StatusCode != 20000 {
		return UserDataSnapshot{}, classifyFreeTaskError("/v3/appendix/user_data", task)
	}
	if len(task.Result) == 0 || bytes.Equal(bytes.TrimSpace(task.Result[0]), []byte("null")) {
		return UserDataSnapshot{}, fmt.Errorf("%w: user_data response missing result payload", domain.ErrInvalidResponse)
	}

	var payload struct {
		Login    string `json:"login"`
		Timezone string `json:"timezone"`
		Money    struct {
			Total      float64 `json:"total"`
			Balance    float64 `json:"balance"`
			Statistics struct {
				Day    map[string]any `json:"day"`
				Minute map[string]any `json:"minute"`
			} `json:"statistics"`
		} `json:"money"`
	}
	if err := json.Unmarshal(task.Result[0], &payload); err != nil {
		return UserDataSnapshot{}, fmt.Errorf("%w: decode user_data result: %v", domain.ErrInvalidResponse, err)
	}

	rawLogin := domain.SanitizeNUL(strings.TrimSpace(payload.Login))
	if rawLogin == "" {
		rawLogin = res.Login
	}
	dayStats := payload.Money.Statistics.Day
	if dayStats == nil {
		dayStats = map[string]any{}
	}
	minuteStats := payload.Money.Statistics.Minute
	if minuteStats == nil {
		minuteStats = map[string]any{}
	}

	return UserDataSnapshot{
		Provider:     res.Provider,
		Login:        MaskLogin(rawLogin),
		Timezone:     domain.SanitizeNUL(strings.TrimSpace(payload.Timezone)),
		MoneyTotal:   payload.Money.Total,
		MoneyBalance: payload.Money.Balance,
		DayStats:     dayStats,
		MinuteStats:  minuteStats,
		CheckedAt:    c.nowUTC(),
	}, nil
}

// FetchSERPLocations fetches the free sub-country SERP location catalog for a lowercase 2-letter ISO code
// using the 32 MiB large-body netguard client and decoding direct task.result[] rows.
func (c *DataForSEOClient) FetchSERPLocations(ctx context.Context, isoCountry string) ([]SERPLocationRow, error) {
	if !isoCountryRe.MatchString(isoCountry) {
		return nil, fmt.Errorf("%w: iso country code must match ^[a-z]{2}$", domain.ErrValidation)
	}

	path := "/v3/serp/google/locations/" + isoCountry
	res, err := c.doFree(ctx, path, http.MethodGet, nil, true, "free.serp_locations")
	if err != nil {
		return nil, err
	}
	if len(res.Envelope.Tasks) == 0 {
		return nil, fmt.Errorf("%w: serp locations response missing task entry on %s", domain.ErrInvalidResponse, path)
	}
	task := res.Envelope.Tasks[0]
	if task.StatusCode != 20000 {
		return nil, classifyFreeTaskError(path, task)
	}

	rows := make([]SERPLocationRow, 0, len(task.Result))
	for _, rawRow := range task.Result {
		if len(bytes.TrimSpace(rawRow)) == 0 || bytes.Equal(bytes.TrimSpace(rawRow), []byte("null")) {
			continue
		}
		var row SERPLocationRow
		if err := json.Unmarshal(rawRow, &row); err != nil {
			return nil, fmt.Errorf("%w: decode serp location row on %s: %v", domain.ErrInvalidResponse, path, err)
		}
		row.LocationName = domain.SanitizeNUL(row.LocationName)
		row.CountryISOCode = domain.SanitizeNUL(row.CountryISOCode)
		row.LocationType = domain.SanitizeNUL(row.LocationType)
		rows = append(rows, row)
	}
	return rows, nil
}

// fetchLiveAIModelNames performs an uncached live free GET for an AI engine's model catalog.
func (c *DataForSEOClient) fetchLiveAIModelNames(ctx context.Context, engine AIModelEngine) ([]string, error) {
	path := fmt.Sprintf("/v3/ai_optimization/%s/llm_responses/models", engine)
	res, err := c.doFree(ctx, path, http.MethodGet, nil, false, "free.ai_models")
	if err != nil {
		return nil, err
	}
	if len(res.Envelope.Tasks) == 0 {
		return nil, fmt.Errorf("%w: ai models response missing task entry on %s", domain.ErrInvalidResponse, path)
	}
	task := res.Envelope.Tasks[0]
	if task.StatusCode != 20000 {
		return nil, classifyFreeTaskError(path, task)
	}

	seen := make(map[string]struct{}, len(task.Result))
	names := make([]string, 0, len(task.Result))
	for _, rawRow := range task.Result {
		if len(bytes.TrimSpace(rawRow)) == 0 || bytes.Equal(bytes.TrimSpace(rawRow), []byte("null")) {
			continue
		}
		var row struct {
			ModelName string `json:"model_name"`
		}
		if err := json.Unmarshal(rawRow, &row); err != nil {
			continue
		}
		name := domain.SanitizeNUL(strings.TrimSpace(row.ModelName))
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names, nil
}

// ListAIModelNames returns available model names for an AI engine using the lookup order:
// 1h in-memory cache (singleflight per engine) -> 1h filecache (dfs_ai_models) -> live free GET.
// Transient fetch failures or empty catalogs are never cached and fall back to FallbackModelNames[engine].
func (c *DataForSEOClient) ListAIModelNames(ctx context.Context, engine AIModelEngine) ([]string, error) {
	if !isValidAIModelEngine(engine) {
		return nil, fmt.Errorf("%w: unsupported AI model engine %q", domain.ErrInvalidModelName, domain.SanitizeNUL(string(engine)))
	}
	if c == nil {
		return nil, fmt.Errorf("%w: DataForSEOClient is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := c.nowUTC()
	c.modelMu.Lock()
	if c.modelCache == nil {
		c.modelCache = make(map[AIModelEngine]cachedModelCatalog)
	}
	if c.modelFlights == nil {
		c.modelFlights = make(map[AIModelEngine]*modelFlight)
	}
	if entry, ok := c.modelCache[engine]; ok && now.Before(entry.expiresAt) && len(entry.names) > 0 {
		out := slices.Clone(entry.names)
		c.modelMu.Unlock()
		return out, nil
	}
	if flight, ok := c.modelFlights[engine]; ok {
		c.modelMu.Unlock()
		select {
		case <-flight.done:
			return slices.Clone(flight.names), flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &modelFlight{done: make(chan struct{})}
	c.modelFlights[engine] = flight
	c.modelMu.Unlock()

	defer func() {
		c.modelMu.Lock()
		delete(c.modelFlights, engine)
		c.modelMu.Unlock()
		close(flight.done)
	}()

	// 1. Check 1h filecache (dfs_ai_models).
	if c.cache != nil {
		var diskNames []string
		hit, err := c.cache.Get(aiModelsCacheNamespace, string(engine), aiModelsCacheSchemaVersion, &diskNames)
		if err == nil && hit && len(diskNames) > 0 {
			c.modelMu.Lock()
			c.modelCache[engine] = cachedModelCatalog{
				names:     slices.Clone(diskNames),
				expiresAt: c.nowUTC().Add(aiModelsCacheTTL),
			}
			c.modelMu.Unlock()
			flight.names = slices.Clone(diskNames)
			return slices.Clone(diskNames), nil
		}
	}

	// 2. Live free fetch.
	liveNames, err := c.fetchLiveAIModelNames(ctx, engine)
	if err == nil && len(liveNames) > 0 {
		c.modelMu.Lock()
		c.modelCache[engine] = cachedModelCatalog{
			names:     slices.Clone(liveNames),
			expiresAt: c.nowUTC().Add(aiModelsCacheTTL),
		}
		c.modelMu.Unlock()
		if c.cache != nil {
			if cacheErr := c.cache.Set(aiModelsCacheNamespace, string(engine), aiModelsCacheSchemaVersion, aiModelsCacheTTL, liveNames); cacheErr != nil {
				slog.Warn("write dfs_ai_models filecache entry failed", "engine", string(engine), "error", cacheErr)
			}
		}
		flight.names = slices.Clone(liveNames)
		return slices.Clone(liveNames), nil
	}

	// 3. Transient failure or empty catalog: NEVER cache; fall back to snapshot so next call self-heals.
	if err != nil {
		slog.Warn("ai model catalog fetch failed; falling back to static snapshot without caching",
			"engine", string(engine),
			"error", err,
		)
	} else {
		slog.Warn("ai model catalog returned empty list; falling back to static snapshot without caching",
			"engine", string(engine),
		)
	}
	fallback := slices.Clone(FallbackModelNames[engine])
	flight.names = fallback
	return slices.Clone(fallback), nil
}

func parseRuleVersion(re *regexp.Regexp, candidate string) (bool, []int) {
	m := re.FindStringSubmatch(candidate)
	if m == nil {
		return false, nil
	}
	if len(m) == 1 {
		return true, []int{1}
	}
	tokens := strings.FieldsFunc(m[1], func(r rune) bool {
		return r == '.' || r == '-'
	})
	if len(tokens) == 0 {
		return false, nil
	}
	parts := make([]int, 0, len(tokens))
	for _, tok := range tokens {
		n, err := strconv.Atoi(tok)
		if err != nil {
			return false, nil
		}
		parts = append(parts, n)
	}
	return true, parts
}

func compareVersionParts(a, b []int) int {
	maxLen := len(a)
	if len(b) > maxLen {
		maxLen = len(b)
	}
	for i := 0; i < maxLen; i++ {
		av := 0
		if i < len(a) {
			av = a[i]
		}
		bv := 0
		if i < len(b) {
			bv = b[i]
		}
		if av != bv {
			if av > bv {
				return 1
			}
			return -1
		}
	}
	return 0
}

// ResolveLatestModelName selects the canonical model for an AI engine using Spec §6.1 precedence:
// 1) PinnedModelNames[engine] when present in the catalog,
// 2) highest numeric dotted/hyphenated version matching LatestRules[engine],
// 3) first FallbackModelNames[engine] candidate present in the catalog (fallback tie-breaker),
// 4) FallbackModelNames[engine][0] when none match.
func (c *DataForSEOClient) ResolveLatestModelName(ctx context.Context, engine AIModelEngine) (string, error) {
	names, err := c.ListAIModelNames(ctx, engine)
	if err != nil {
		return "", err
	}

	if pin, ok := PinnedModelNames[engine]; ok && slices.Contains(names, pin) {
		return pin, nil
	}

	if rule, ok := LatestRules[engine]; ok && rule != nil {
		var (
			bestName    string
			bestVersion []int
			found       bool
		)
		for _, candidate := range names {
			matched, ver := parseRuleVersion(rule, candidate)
			if !matched {
				continue
			}
			if !found || compareVersionParts(ver, bestVersion) > 0 {
				bestName = candidate
				bestVersion = ver
				found = true
			}
		}
		if found {
			return bestName, nil
		}
	}

	fallbacks := FallbackModelNames[engine]
	for _, candidate := range fallbacks {
		if slices.Contains(names, candidate) {
			return candidate, nil
		}
	}
	if len(fallbacks) > 0 {
		return fallbacks[0], nil
	}
	return "", fmt.Errorf("%w: no model candidates available for engine %s", domain.ErrInvalidModelName, engine)
}

// ValidateModelName verifies that engine is supported and model is present in the engine's model catalog.
func (c *DataForSEOClient) ValidateModelName(ctx context.Context, engine AIModelEngine, model string) error {
	if !isValidAIModelEngine(engine) {
		return fmt.Errorf("%w: unsupported AI model engine %q", domain.ErrInvalidModelName, domain.SanitizeNUL(string(engine)))
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return fmt.Errorf("%w: model_name is required for engine %s", domain.ErrInvalidModelName, engine)
	}

	names, err := c.ListAIModelNames(ctx, engine)
	if err != nil {
		return err
	}
	if !slices.Contains(names, trimmed) {
		return fmt.Errorf("%w: model %q is not supported for engine %s", domain.ErrInvalidModelName, domain.SanitizeNUL(trimmed), engine)
	}
	return nil
}

// ProbeSERPLocation runs a free 10s sandbox probe against DataForSEO's sandbox SERP endpoint
// when DataForSEO credentials are configured. Under unconfigured mode or any network/5xx/auth outage, it
// fails open (returns nil). It returns domain.ErrValidation only when the sandbox returns a
// 4xxxx task error explicitly naming Invalid Field: 'location_name'.
func (c *DataForSEOClient) ProbeSERPLocation(ctx context.Context, locationName, languageCode string) error {
	if c == nil || c.settings == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	settings, err := c.settings.ResolveExternalSettings(ctx)
	if err != nil {
		slog.Warn("sandbox location probe skipped due to settings error (fail-open)", "error", err)
		return nil
	}

	login := strings.TrimSpace(settings.DataForSEOLogin)
	password := strings.TrimSpace(settings.DataForSEOPassword)
	// Unconfigured mode fails open with zero outbound calls.
	if login == "" || password == "" {
		return nil
	}
	if err := ValidateDataForSEOLogin(login); err != nil {
		slog.Warn("sandbox location probe skipped due to invalid direct login format (fail-open)", "error", err)
		return nil
	}

	sandboxRoot := strings.TrimRight(strings.TrimSpace(c.sandboxBaseURL), "/")
	if sandboxRoot == "" {
		sandboxRoot = DefaultSandboxBaseURL
	}
	targetURL := sandboxRoot + sandboxProbePath

	bodyBytes, err := json.Marshal([]map[string]any{{
		"keyword":       "seo",
		"location_name": locationName,
		"language_code": languageCode,
	}})
	if err != nil {
		return nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, sandboxProbeTimeout)
	defer cancel()

	if err := c.acquireSem(probeCtx, ProductFreeAux); err != nil {
		slog.Warn("sandbox location probe skipped on semaphore wait (fail-open)", "error", err)
		return nil
	}

	requestID := "req_" + uuid.NewString()
	recordFree := func(httpStatus, upstreamCode *int) {
		if c.guard == nil {
			return
		}
		recCtx, recCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultSettleTimeout)
		defer recCancel()
		if recErr := c.guard.RecordFree(recCtx, FreeLedgerEntry{
			Provider:           "dataforseo",
			Endpoint:           sandboxProbePath,
			Operation:          "free.sandbox_probe",
			RequestID:          requestID,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: upstreamCode,
		}); recErr != nil {
			slog.Warn("record free sandbox probe spend_ledger entry failed", "error", recErr)
		}
	}

	transport := resolvedTransport{
		Provider:       "dataforseo",
		TargetURL:      targetURL,
		NormalizedPath: sandboxProbePath,
		AuthHeader:     "Basic " + base64.StdEncoding.EncodeToString([]byte(login+":"+password)),
	}
	httpReq, err := buildDataForSEOHTTPRequest(probeCtx, http.MethodPost, transport, bodyBytes)
	if err != nil {
		c.releaseSem(ProductFreeAux)
		return nil
	}

	resp, respBody, reqErr := readResponseBodyOnce(c.netClient, httpReq)
	c.releaseSem(ProductFreeAux)
	if reqErr != nil {
		var statusPtr *int
		if resp != nil {
			s := resp.StatusCode
			statusPtr = &s
		}
		recordFree(statusPtr, nil)
		slog.Warn("sandbox location probe failed (fail-open)", "error", reqErr)
		return nil
	}

	httpStatus := resp.StatusCode
	if httpStatus < 200 || httpStatus > 299 {
		recordFree(&httpStatus, nil)
		slog.Warn("sandbox location probe returned non-2xx (fail-open)", "http_status", httpStatus)
		return nil
	}

	var env DataForSEOEnvelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		recordFree(&httpStatus, nil)
		slog.Warn("sandbox location probe decode failed (fail-open)", "error", err)
		return nil
	}
	sanitizeEnvelope(&env, settings)

	upCode := env.StatusCode
	if len(env.Tasks) > 0 && env.Tasks[0].StatusCode != 0 {
		upCode = env.Tasks[0].StatusCode
	}
	recordFree(&httpStatus, &upCode)

	if env.StatusCode != 20000 || len(env.Tasks) == 0 {
		return nil
	}

	task := env.Tasks[0]
	if task.StatusCode >= 40000 && task.StatusCode < 50000 {
		isInv, invField, invDetail := extractInvalidField(task.StatusMessage, task.Data)
		invDetail = scrubExternalSecrets(invDetail, settings)
		if isInv && strings.EqualFold(invField, "location_name") {
			return fmt.Errorf("%w: invalid SERP location_name: %s", domain.ErrValidation, invDetail)
		}
	}
	return nil
}

// CheckConnectivity performs a zero-cost, budget-bypassing connectivity self-check for the active
// DataForSEO direct configuration.
func (c *DataForSEOClient) CheckConnectivity(ctx context.Context) (ConnectivityCheckResult, error) {
	if c == nil || c.settings == nil {
		return ConnectivityCheckResult{}, fmt.Errorf("%w: DataForSEOClient is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	settings, err := c.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return ConnectivityCheckResult{}, err
	}

	login := strings.TrimSpace(settings.DataForSEOLogin)
	password := strings.TrimSpace(settings.DataForSEOPassword)

	startedAt := c.nowUTC()
	latencyMS := func() int64 {
		ms := c.nowUTC().Sub(startedAt).Milliseconds()
		if ms < 0 {
			return 0
		}
		return ms
	}

	// Partial direct credentials or completely unconfigured.
	if (login != "") != (password != "") {
		return ConnectivityCheckResult{
			Provider:   "dataforseo",
			Configured: false,
			OK:         false,
			Code:       "EXTERNAL_NOT_CONFIGURED",
			Message:    "both QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD are required",
			LatencyMS:  0,
			CheckedAt:  c.nowUTC(),
		}, nil
	}
	if login == "" && password == "" {
		return ConnectivityCheckResult{
			Provider:   "dataforseo",
			Configured: false,
			OK:         false,
			Code:       "EXTERNAL_NOT_CONFIGURED",
			Message:    "QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD are not configured",
			LatencyMS:  0,
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	if vErr := ValidateDataForSEOLogin(login); vErr != nil {
		_, code := domain.ErrorStatusAndCode(vErr)
		return ConnectivityCheckResult{
			Provider:   "dataforseo",
			Configured: true,
			OK:         false,
			Code:       code,
			Message:    domain.UserMessage(vErr),
			LatencyMS:  0,
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	snap, uErr := c.FetchUserData(ctx)
	if uErr != nil {
		_, code := domain.ErrorStatusAndCode(uErr)
		return ConnectivityCheckResult{
			Provider:   "dataforseo",
			Configured: true,
			OK:         false,
			Code:       code,
			Message:    domain.UserMessage(uErr),
			LatencyMS:  latencyMS(),
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	return ConnectivityCheckResult{
		Provider:   "dataforseo",
		Configured: true,
		OK:         true,
		LatencyMS:  latencyMS(),
		Detail: map[string]any{
			"mode":         "direct",
			"login_masked": snap.Login,
			"balance_usd":  snap.MoneyBalance,
			"timezone":     snap.Timezone,
		},
		CheckedAt: c.nowUTC(),
	}, nil
}

// FetchPaidLighthouse routes tier-3 DataForSEO Lighthouse audits through DoPaid with
// ProductLighthouse concurrency + parseMu serialization and OperationLighthouseLive ($0.005) accounting.
func (c *DataForSEOClient) FetchPaidLighthouse(
	ctx context.Context,
	projectID uuid.UUID,
	targetURL, strategy string,
) ([]byte, error) {
	trimmedURL := strings.TrimSpace(targetURL)
	if trimmedURL == "" {
		return nil, fmt.Errorf("%w: target URL is required for Lighthouse audit", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID != uuid.Nil {
		ctx = WithProjectID(ctx, projectID)
	}

	var rawResult []byte
	_, err := c.DoPaid(ctx, PaidCallRequest{
		Product:   ProductLighthouse,
		Operation: OperationLighthouseLive,
		Method:    http.MethodPost,
		Path:      "/v3/on_page/lighthouse/live/json",
		Body: []map[string]any{{
			"url":        trimmedURL,
			"for_mobile": strings.EqualFold(strings.TrimSpace(strategy), "mobile"),
			"categories": []string{"performance", "accessibility", "best_practices", "seo"},
		}},
		EstimateInput:      EstimateInput{},
		ExpectedTaskStatus: 20000,
		Retryable:          false,
	}, func(task DataForSEOTask) error {
		if len(task.Result) == 0 {
			return errors.New("dataforseo lighthouse response missing result")
		}
		trimmed := bytes.TrimSpace(task.Result[0])
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return errors.New("dataforseo lighthouse response missing result")
		}
		rawResult = append([]byte(nil), trimmed...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rawResult, nil
}
