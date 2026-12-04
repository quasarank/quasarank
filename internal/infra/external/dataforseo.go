package external

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// ProductLine identifies an isolated DataForSEO concurrency lane.
type ProductLine string

const (
	ProductLabs           ProductLine = "labs"
	ProductKeywords       ProductLine = "keywords"
	ProductSERP           ProductLine = "serp"
	ProductBacklinks      ProductLine = "backlinks"
	ProductAIOptimization ProductLine = "ai_optimization"
	ProductLighthouse     ProductLine = "lighthouse"
	ProductFreeAux        ProductLine = "free_aux"
)

const (
	defaultRequestTimeout  = 60 * time.Second
	longAIRequestTimeout   = 150 * time.Second
	defaultNetGuardTimeout = 180 * time.Second
	maxTransientRetries    = 2
	retryBaseBackoff       = 250 * time.Millisecond
	maxMultiTaskBatchSize  = 100
	maxFieldDiagRunes      = 120
)

var (
	aiLLMResponseLivePathRe = regexp.MustCompile(`^/v3/ai_optimization/(chat_gpt|claude|gemini|perplexity)/llm_responses/live$`)
	invalidFieldRe          = regexp.MustCompile(`(?i)Invalid Field:\s*'([^']+)'`)

	billingPhrases = []string{
		"insufficient funds",
		"balance is too low",
		"payment required",
		"problem billing",
		"recharged",
	}

	defaultProductConcurrency = map[ProductLine]int{
		ProductLabs:           4,
		ProductKeywords:       4,
		ProductSERP:           6,
		ProductBacklinks:      4,
		ProductAIOptimization: 4,
		ProductLighthouse:     2,
		ProductFreeAux:        32,
	}
)

// DataForSEOEnvelope is the canonical top-level DataForSEO v3 response envelope.
type DataForSEOEnvelope struct {
	StatusCode    int              `json:"status_code"`
	StatusMessage string           `json:"status_message"`
	Cost          float64          `json:"cost"`
	TasksCount    int              `json:"tasks_count"`
	TasksError    int              `json:"tasks_error"`
	Tasks         []DataForSEOTask `json:"tasks"`
}

// DataForSEOTask is a single task entry inside a DataForSEO v3 response envelope.
type DataForSEOTask struct {
	ID            string            `json:"id"`
	StatusCode    int               `json:"status_code"`
	StatusMessage string            `json:"status_message"`
	Cost          *float64          `json:"cost"`
	Path          []string          `json:"path"`
	ResultCount   *int              `json:"result_count"`
	Data          json.RawMessage   `json:"data"`
	Result        []json.RawMessage `json:"result"`
}

// PaidCallRequest describes a paid DataForSEO API call dispatched via DataForSEOClient.
type PaidCallRequest struct {
	Product               ProductLine
	Operation             OperationKey  // Canonical pricing key (Section 8.1)
	Method                string        // http.MethodPost (default) or http.MethodGet
	Path                  string        // Must begin with "/v3/"
	Body                  any           // Serialized as JSON array/object
	EstimateInput         EstimateInput // Mandatory upper-bound cost input
	ExpectedTaskStatus    int           // Default 20000; 20100 for task_post
	TreatNoResultsAsEmpty bool          // True for SERP & AI Tracking endpoints where 40501 "no search results" is valid empty
	Retryable             bool          // Forced false for task_post, lighthouse, llm_responses, llm_scraper/live
	Timeout               time.Duration // Optional per-call override (0 uses product default)
}

// PaidCallResponse holds the settled response details of a paid DataForSEO API call.
type PaidCallResponse struct {
	RequestID          string
	Provider           string // "dataforseo"
	HTTPStatus         int
	UpstreamStatusCode int
	ActualCostUSD      float64
	Task               DataForSEOTask
	Tasks              []DataForSEOTask // Populated on multi-task calls
}

type freeCallResult struct {
	RequestID          string
	Provider           string // "dataforseo"
	Login              string // Plain login for masked display (never logged)
	HTTPStatus         int
	UpstreamStatusCode int
	Envelope           DataForSEOEnvelope
	RawBody            []byte
}

// DataForSEOOption configures optional dependencies on DataForSEOClient.
type DataForSEOOption func(*DataForSEOClient)

// WithDataForSEONetGuard overrides the general (16 MiB) SSRF-guarded HTTP client.
func WithDataForSEONetGuard(client *netguard.Client) DataForSEOOption {
	return func(c *DataForSEOClient) {
		if client != nil {
			c.netClient = client
		}
	}
}

// WithDataForSEOLargeNetGuard overrides the large-body (32 MiB) SSRF-guarded HTTP client
// used by ProductLighthouse and FetchSERPLocations.
func WithDataForSEOLargeNetGuard(client *netguard.Client) DataForSEOOption {
	return func(c *DataForSEOClient) {
		if client != nil {
			c.largeNetClient = client
		}
	}
}

// WithDataForSEOClock overrides the wall clock and context-aware sleep helper (for fakeclock tests).
func WithDataForSEOClock(now func() time.Time, sleep func(context.Context, time.Duration) error) DataForSEOOption {
	return func(c *DataForSEOClient) {
		if now != nil {
			c.now = now
		}
		if sleep != nil {
			c.sleep = sleep
		}
	}
}

// WithProductConcurrency overrides the in-flight concurrency semaphore size for a single ProductLine.
func WithProductConcurrency(p ProductLine, n int) DataForSEOOption {
	return func(c *DataForSEOClient) {
		if p != "" && n > 0 {
			c.sems[p] = make(chan struct{}, n)
		}
	}
}

// WithSandboxBaseURL overrides the DataForSEO sandbox API root (used in loopback QA/tests).
func WithSandboxBaseURL(raw string) DataForSEOOption {
	return func(c *DataForSEOClient) {
		if trimmed := strings.TrimRight(strings.TrimSpace(raw), "/"); trimmed != "" {
			c.sandboxBaseURL = trimmed
		}
	}
}

// DataForSEOClient is the unified gateway for all paid DataForSEO product lines
// and budget-bypassing free auxiliary channels.
type DataForSEOClient struct {
	settings       SettingsProvider
	guard          *BudgetGuard
	cache          *filecache.Store
	netClient      *netguard.Client
	largeNetClient *netguard.Client
	sems           map[ProductLine]chan struct{}
	parseMu        sync.Mutex
	modelMu        sync.Mutex
	modelCache     map[AIModelEngine]cachedModelCatalog
	modelFlights   map[AIModelEngine]*modelFlight
	sandboxBaseURL string
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	modelValidator func(ctx context.Context, engine, model string) error
}

// NewDataForSEOClient constructs a unified DataForSEOClient with isolated per-product semaphores.
func NewDataForSEOClient(
	settings SettingsProvider,
	guard *BudgetGuard,
	cache *filecache.Store,
	opts ...DataForSEOOption,
) *DataForSEOClient {
	sems := make(map[ProductLine]chan struct{}, len(defaultProductConcurrency))
	for p, n := range defaultProductConcurrency {
		sems[p] = make(chan struct{}, n)
	}
	c := &DataForSEOClient{
		settings:       settings,
		guard:          guard,
		cache:          cache,
		sems:           sems,
		modelCache:     make(map[AIModelEngine]cachedModelCatalog),
		modelFlights:   make(map[AIModelEngine]*modelFlight),
		sandboxBaseURL: DefaultSandboxBaseURL,
		now:            func() time.Time { return time.Now().UTC() },
		sleep:          defaultContextSleep,
	}
	c.modelValidator = func(ctx context.Context, engine, model string) error {
		return c.ValidateModelName(ctx, AIModelEngine(engine), model)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	customNetClient := c.netClient != nil
	if c.netClient == nil {
		c.netClient = netguard.New(
			netguard.WithTimeout(defaultNetGuardTimeout),
			netguard.WithMaxBodyBytes(MaxGeneralResponseBytes),
		)
	}
	if c.largeNetClient == nil {
		if customNetClient {
			// When callers inject only WithDataForSEONetGuard (for example loopback test clients),
			// share that client if no explicit large client was provided; otherwise construct a 32 MiB client.
			c.largeNetClient = c.netClient
		} else {
			c.largeNetClient = netguard.New(
				netguard.WithTimeout(defaultNetGuardTimeout),
				netguard.WithMaxBodyBytes(MaxLargeResponseBytes),
			)
		}
	}
	return c
}

func defaultContextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *DataForSEOClient) nowUTC() time.Time {
	if c != nil && c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *DataForSEOClient) sleepCtx(ctx context.Context, d time.Duration) error {
	if c != nil && c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return defaultContextSleep(ctx, d)
}

func (c *DataForSEOClient) acquireSem(ctx context.Context, product ProductLine) error {
	sem, ok := c.sems[product]
	if !ok {
		sem = c.sems[ProductLabs]
	}
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *DataForSEOClient) releaseSem(product ProductLine) {
	sem, ok := c.sems[product]
	if !ok {
		sem = c.sems[ProductLabs]
	}
	<-sem
}

func isNonRetryablePaidPath(path string) bool {
	clean, _ := splitPathAndQuery(path)
	lower := strings.ToLower(clean)
	return strings.HasSuffix(lower, "/task_post") ||
		strings.HasSuffix(lower, "/on_page/lighthouse/live/json") ||
		strings.HasSuffix(lower, "/llm_responses/live") ||
		strings.HasSuffix(lower, "/llm_scraper/live/advanced")
}

func isLongTimeoutPath(path string) bool {
	clean, _ := splitPathAndQuery(path)
	lower := strings.ToLower(clean)
	return strings.Contains(lower, "/llm_responses/live") ||
		strings.Contains(lower, "/llm_scraper/live/")
}

func resolveRequestTimeout(path string, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if isLongTimeoutPath(path) {
		return longAIRequestTimeout
	}
	return defaultRequestTimeout
}

func isBillingPhrase(msg string) bool {
	lower := strings.ToLower(msg)
	for _, phrase := range billingPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func isDataForSEOBillingError(code int, msg string) bool {
	if code == 50001 {
		return false
	}
	if code == 40200 || code == 40210 {
		return true
	}
	return isBillingPhrase(msg)
}

func isUpstreamFlakeCode(code int) bool {
	switch code {
	case 40101, 40103, 50000, 50301, 50302, 50303, 50304, 50401, 50402:
		return true
	default:
		return false
	}
}

func isSensitiveFieldName(name string) bool {
	lower := strings.ToLower(name)
	for _, frag := range []string{"token", "secret", "password", "passwd", "key", "auth"} {
		if strings.Contains(lower, frag) {
			return true
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func extractInvalidField(statusMsg string, taskData json.RawMessage) (isInvalid bool, fieldName, detail string) {
	m := invalidFieldRe.FindStringSubmatch(statusMsg)
	if len(m) < 2 {
		return false, "", ""
	}
	fieldName = domain.SanitizeNUL(strings.TrimSpace(m[1]))
	if fieldName == "" {
		return false, "", ""
	}
	detail = domain.SanitizeNUL(strings.TrimSpace(statusMsg))
	if len(taskData) == 0 {
		return true, fieldName, detail
	}
	var obj map[string]any
	if err := json.Unmarshal(taskData, &obj); err != nil {
		return true, fieldName, detail
	}
	val, exists := obj[fieldName]
	if !exists {
		return true, fieldName, detail
	}
	if isSensitiveFieldName(fieldName) {
		return true, fieldName, detail + " (value=[REDACTED])"
	}
	rawVal, err := json.Marshal(val)
	if err != nil {
		return true, fieldName, detail
	}
	valStr := truncateRunes(domain.SanitizeNUL(string(rawVal)), maxFieldDiagRunes)
	return true, fieldName, fmt.Sprintf("%s (value=%s)", detail, valStr)
}

func sanitizeEnvelope(env *DataForSEOEnvelope, settings RuntimeSettings) {
	env.StatusMessage = scrubExternalSecrets(env.StatusMessage, settings)
	for i := range env.Tasks {
		env.Tasks[i].ID = scrubExternalSecrets(env.Tasks[i].ID, settings)
		env.Tasks[i].StatusMessage = scrubExternalSecrets(env.Tasks[i].StatusMessage, settings)
	}
}

func nonNegFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func isPreTransmissionNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, netguard.ErrBlockedScheme) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrBlockedIP) ||
		errors.Is(err, netguard.ErrTestEgressBlocked) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	return false
}

func extractModelNamesFromBody(bodyBytes []byte) []string {
	trimmed := bytes.TrimSpace(bodyBytes)
	if len(trimmed) == 0 {
		return []string{""}
	}
	if trimmed[0] == '[' {
		var items []map[string]any
		if err := json.Unmarshal(trimmed, &items); err != nil || len(items) == 0 {
			return []string{""}
		}
		models := make([]string, 0, len(items))
		for _, item := range items {
			if raw, ok := item["model_name"]; ok {
				if s, ok := raw.(string); ok {
					models = append(models, s)
				} else {
					models = append(models, "")
				}
			} else {
				models = append(models, "")
			}
		}
		return models
	}
	if trimmed[0] == '{' {
		var item map[string]any
		if err := json.Unmarshal(trimmed, &item); err != nil {
			return []string{""}
		}
		if raw, ok := item["model_name"]; ok {
			if s, ok := raw.(string); ok {
				return []string{s}
			}
		}
		return []string{""}
	}
	return []string{""}
}

func buildDataForSEOHTTPRequest(
	ctx context.Context,
	method string,
	transport resolvedTransport,
	bodyBytes []byte,
) (*http.Request, error) {
	var bodyReader *bytes.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, transport.TargetURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("%w: build upstream request: %v", domain.ErrValidation, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", transport.AuthHeader)
	return req, nil
}

func classifyNon2xxHTTPStatus(httpStatus int, provider string, body []byte) (sentinel error, upstreamCode *int, err error) {
	var bestEffortEnv DataForSEOEnvelope
	if len(body) > 0 && json.Unmarshal(body, &bestEffortEnv) == nil && bestEffortEnv.StatusCode != 0 {
		code := bestEffortEnv.StatusCode
		upstreamCode = &code
	}
	switch {
	case httpStatus == http.StatusPaymentRequired:
		return domain.ErrExternalBalance, upstreamCode, fmt.Errorf("%w: HTTP 402 from %s", domain.ErrExternalBalance, provider)
	case httpStatus == http.StatusUnauthorized || httpStatus == http.StatusForbidden:
		return domain.ErrExternalAuth, upstreamCode, fmt.Errorf("%w: HTTP %d from %s", domain.ErrExternalAuth, httpStatus, provider)
	case httpStatus == http.StatusTooManyRequests:
		return domain.ErrExternalRateLimited, upstreamCode, fmt.Errorf("%w: HTTP 429 from %s", domain.ErrExternalRateLimited, provider)
	case httpStatus >= 500:
		return domain.ErrExternalUnavailable, upstreamCode, fmt.Errorf("%w: HTTP %d from %s", domain.ErrExternalUnavailable, httpStatus, provider)
	default:
		if isBillingPhrase(domain.SanitizeNUL(string(body))) ||
			(upstreamCode != nil && isDataForSEOBillingError(*upstreamCode, domain.SanitizeNUL(bestEffortEnv.StatusMessage))) {
			return domain.ErrExternalBalance, upstreamCode, fmt.Errorf("%w: HTTP %d billing refusal from %s", domain.ErrExternalBalance, httpStatus, provider)
		}
		return domain.ErrInvalidResponse, upstreamCode, fmt.Errorf("%w: HTTP %d from %s", domain.ErrInvalidResponse, httpStatus, provider)
	}
}

func (c *DataForSEOClient) selectHTTPClient(product ProductLine, largeBody bool) *netguard.Client {
	if (product == ProductLighthouse || largeBody) && c.largeNetClient != nil {
		return c.largeNetClient
	}
	return c.netClient
}

// DoPaid executes a single-task paid DataForSEO API call with pre-call model validation (when wired),
// fail-closed BudgetGuard reservation, isolated product semaphore, bounded retry policy,
// 5-step status/billing classification ladder, and guaranteed charged-on-parse-failure settlement.
func (c *DataForSEOClient) DoPaid(
	ctx context.Context,
	req PaidCallRequest,
	decodeFn func(task DataForSEOTask) error,
) (PaidCallResponse, error) {
	return c.executePaid(ctx, req, false, decodeFn, nil)
}

// DoPaidMultiTask executes a multi-task paid DataForSEO task_post call (1..100 tasks, zero retries),
// summing upstream costs across all returned task entries (both accepted and rejected) and passing
// the full task slice to decodeFn on full or partial acceptance.
func (c *DataForSEOClient) DoPaidMultiTask(
	ctx context.Context,
	req PaidCallRequest,
	decodeFn func(tasks []DataForSEOTask) error,
) (PaidCallResponse, error) {
	return c.executePaid(ctx, req, true, nil, decodeFn)
}

func (c *DataForSEOClient) executePaid(
	ctx context.Context,
	req PaidCallRequest,
	multiTask bool,
	singleDecode func(task DataForSEOTask) error,
	multiDecode func(tasks []DataForSEOTask) error,
) (PaidCallResponse, error) {
	if c == nil || c.settings == nil || c.guard == nil {
		return PaidCallResponse{}, fmt.Errorf("%w: DataForSEOClient is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	settings, err := c.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return PaidCallResponse{}, err
	}
	transport, err := resolveDataForSEOTransport(settings, req.Path)
	if err != nil {
		return PaidCallResponse{}, err
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodPost
	}

	var bodyBytes []byte
	if req.Body != nil {
		bodyBytes, err = json.Marshal(req.Body)
		if err != nil {
			return PaidCallResponse{}, fmt.Errorf("%w: marshal request body: %v", domain.ErrValidation, err)
		}
	}

	if multiTask {
		var rawTasks []json.RawMessage
		if len(bodyBytes) == 0 || json.Unmarshal(bodyBytes, &rawTasks) != nil || len(rawTasks) < 1 || len(rawTasks) > maxMultiTaskBatchSize {
			return PaidCallResponse{}, fmt.Errorf(
				"%w: multi-task request body must be a JSON array of 1..%d tasks",
				domain.ErrValidation, maxMultiTaskBatchSize,
			)
		}
	}

	// Pre-call AI model validation runs BEFORE BudgetGuard.Reserve so invalid model names
	// incur zero paid egress and zero spend_ledger writes.
	if c.modelValidator != nil {
		if m := aiLLMResponseLivePathRe.FindStringSubmatch(transport.NormalizedPath); len(m) == 2 {
			engine := m[1]
			modelNames := extractModelNamesFromBody(bodyBytes)
			if len(modelNames) == 0 {
				modelNames = []string{""}
			}
			for _, modelName := range modelNames {
				if vErr := c.modelValidator(ctx, engine, modelName); vErr != nil {
					return PaidCallResponse{}, vErr
				}
			}
		}
	}

	estUSD, err := EstimateCostUSD(req.Operation, req.EstimateInput)
	if err != nil {
		return PaidCallResponse{}, err
	}

	reservation, err := c.guard.Reserve(ctx, ReserveRequest{
		Provider:     transport.Provider,
		Endpoint:     transport.NormalizedPath,
		Operation:    string(req.Operation),
		EstimatedUSD: estUSD,
	})
	if err != nil {
		return PaidCallResponse{}, err
	}

	settle := func(actualUSD float64, chargedOnParse bool, httpStatus, upstreamCode *int) {
		if sErr := c.guard.Settle(ctx, reservation, Settlement{
			ActualUSD:           roundUSD(nonNegFloat(actualUSD)),
			ChargedOnParseError: chargedOnParse,
			HTTPStatus:          httpStatus,
			UpstreamStatusCode:  upstreamCode,
		}); sErr != nil {
			slog.Warn("settle spend_ledger paid entry failed",
				"operation", string(req.Operation),
				"endpoint", transport.NormalizedPath,
				"error", sErr,
			)
		}
	}

	product := req.Product
	if product == "" {
		product = ProductLabs
	}

	nonRetryablePath := multiTask || isNonRetryablePaidPath(transport.NormalizedPath)
	retryable := req.Retryable && !nonRetryablePath
	maxAttempts := 1
	if retryable {
		maxAttempts = 1 + maxTransientRetries
	}

	reqTimeout := resolveRequestTimeout(transport.NormalizedPath, req.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	httpClient := c.selectHTTPClient(product, false)

	var (
		resp              *http.Response
		body              []byte
		rawDeferred       []byte
		reqErr            error
		holdingLighthouse bool
	)
	// For ProductLighthouse, keep the semaphore permit held across parseMu so at most 2
	// multi-megabyte compressed payloads are buffered in memory simultaneously. Registered
	// before parseMu.Lock() so defer unlocks parseMu first, then releases the semaphore.
	defer func() {
		if holdingLighthouse {
			c.releaseSem(ProductLighthouse)
		}
	}()

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := c.acquireSem(callCtx, product); err != nil {
			if attempt == 0 {
				settle(0, false, nil, nil)
			} else {
				conservative := 0.0
				if nonRetryablePath {
					conservative = reservation.EstimatedUSD
				}
				settle(conservative, false, nil, nil)
			}
			return PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, err)
		}
		if product == ProductLighthouse {
			holdingLighthouse = true
		}

		httpReq, bErr := buildDataForSEOHTTPRequest(callCtx, method, transport, bodyBytes)
		if bErr != nil {
			if product != ProductLighthouse {
				c.releaseSem(product)
			}
			settle(0, false, nil, nil)
			return PaidCallResponse{}, bErr
		}

		if product == ProductLighthouse {
			resp, rawDeferred, reqErr = httpClient.DoLimited(httpReq)
			if reqErr != nil && errors.Is(reqErr, netguard.ErrBodyTooLarge) {
				reqErr = fmt.Errorf("%w: response body exceeded compressed byte limit: %v", domain.ErrInvalidResponse, reqErr)
			}
		} else {
			resp, body, reqErr = readResponseBodyOnce(httpClient, httpReq)
			c.releaseSem(product)
		}

		if reqErr != nil {
			// Timeouts, cancellations, resets, and body errors are never retried on paid calls.
			if resp != nil {
				status := resp.StatusCode
				if status >= 200 && status <= 299 {
					settle(reservation.EstimatedUSD, true, &status, nil)
					return PaidCallResponse{}, &ChargedTaskError{
						Endpoint:   transport.NormalizedPath,
						CostUSD:    reservation.EstimatedUSD,
						HTTPStatus: status,
						ParseError: true,
						Sentinel:   domain.ErrInvalidResponse,
						Cause:      reqErr,
					}
				}
				if status >= 500 && retryable && attempt < maxTransientRetries {
					if holdingLighthouse {
						c.releaseSem(ProductLighthouse)
						holdingLighthouse = false
					}
					if sErr := c.sleepCtx(callCtx, retryBaseBackoff*time.Duration(attempt+1)); sErr != nil {
						settle(0, false, &status, nil)
						return PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, sErr)
					}
					continue
				}
				actual := 0.0
				if status >= 500 && nonRetryablePath {
					actual = reservation.EstimatedUSD
				}
				settle(actual, false, &status, nil)
				if !errors.Is(reqErr, domain.ErrInvalidResponse) {
					return PaidCallResponse{}, fmt.Errorf("%w: HTTP %d from %s: %w", domain.ErrExternalUnavailable, status, transport.Provider, reqErr)
				}
				return PaidCallResponse{}, reqErr
			}

			if isPreTransmissionNetworkError(reqErr) {
				settle(0, false, nil, nil)
				if errors.Is(reqErr, netguard.ErrBlockedScheme) ||
					errors.Is(reqErr, netguard.ErrBlockedHost) ||
					errors.Is(reqErr, netguard.ErrBlockedIP) ||
					errors.Is(reqErr, netguard.ErrTestEgressBlocked) {
					return PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrBlockedTarget, reqErr)
				}
				return PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
			}

			// Ambiguous post-transmission timeout or connection drop: settle conservative EstimatedUSD.
			settle(reservation.EstimatedUSD, false, nil, nil)
			return PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
		}

		// Retry strictly on HTTP >= 500 when retryable and attempts remain.
		if resp.StatusCode >= 500 && retryable && attempt < maxTransientRetries {
			if holdingLighthouse {
				c.releaseSem(ProductLighthouse)
				holdingLighthouse = false
			}
			if sErr := c.sleepCtx(callCtx, retryBaseBackoff*time.Duration(attempt+1)); sErr != nil {
				status := resp.StatusCode
				settle(0, false, &status, nil)
				return PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, sErr)
			}
			continue
		}
		break
	}

	httpStatus := resp.StatusCode

	// For Lighthouse, serialize inflation + unmarshal + decodeFn behind parseMu after network fetch completes.
	if product == ProductLighthouse {
		c.parseMu.Lock()
		defer c.parseMu.Unlock()

		inflated, inflateErr := inflateResponseBody(rawDeferred)
		if inflateErr != nil {
			if httpStatus >= 200 && httpStatus <= 299 {
				settle(reservation.EstimatedUSD, true, &httpStatus, nil)
				return PaidCallResponse{}, &ChargedTaskError{
					Endpoint:   transport.NormalizedPath,
					CostUSD:    reservation.EstimatedUSD,
					HTTPStatus: httpStatus,
					ParseError: true,
					Sentinel:   domain.ErrInvalidResponse,
					Cause:      inflateErr,
				}
			}
			actual := 0.0
			if httpStatus >= 500 && nonRetryablePath {
				actual = reservation.EstimatedUSD
			}
			settle(actual, false, &httpStatus, nil)
			return PaidCallResponse{}, inflateErr
		}
		body = inflated
	}

	// Step 1: HTTP non-2xx classification (explicit HTTP statuses BEFORE phrase matching).
	if httpStatus < 200 || httpStatus > 299 {
		_, upCodePtr, httpErr := classifyNon2xxHTTPStatus(httpStatus, transport.Provider, body)
		actual := 0.0
		if httpStatus >= 500 && nonRetryablePath {
			actual = reservation.EstimatedUSD
		}
		settle(actual, false, &httpStatus, upCodePtr)
		return PaidCallResponse{}, httpErr
	}

	// Step 2: Envelope JSON unmarshal on HTTP 2xx.
	if len(bytes.TrimSpace(body)) == 0 {
		settle(reservation.EstimatedUSD, true, &httpStatus, nil)
		return PaidCallResponse{}, &ChargedTaskError{
			Endpoint:      transport.NormalizedPath,
			CostUSD:       reservation.EstimatedUSD,
			HTTPStatus:    httpStatus,
			StatusMessage: "empty HTTP 2xx response body",
			ParseError:    true,
			Sentinel:      domain.ErrInvalidResponse,
		}
	}

	var env DataForSEOEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		settle(reservation.EstimatedUSD, true, &httpStatus, nil)
		return PaidCallResponse{}, &ChargedTaskError{
			Endpoint:   transport.NormalizedPath,
			CostUSD:    reservation.EstimatedUSD,
			HTTPStatus: httpStatus,
			ParseError: true,
			Sentinel:   domain.ErrInvalidResponse,
			Cause:      err,
		}
	}
	sanitizeEnvelope(&env, settings)

	// Step 3: Top-level env.StatusCode != 20000.
	if env.StatusCode != 20000 {
		upCode := env.StatusCode
		if isDataForSEOBillingError(env.StatusCode, env.StatusMessage) {
			settle(0, false, &httpStatus, &upCode)
			return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO status %d: %s", domain.ErrExternalBalance, env.StatusCode, env.StatusMessage)
		}
		actual := nonNegFloat(env.Cost)
		sentinel := domain.ErrInvalidResponse
		if isUpstreamFlakeCode(env.StatusCode) {
			sentinel = domain.ErrExternalUnavailable
		}
		settle(actual, false, &httpStatus, &upCode)
		if actual > 0 {
			return PaidCallResponse{}, &ChargedTaskError{
				Endpoint:           transport.NormalizedPath,
				CostUSD:            actual,
				HTTPStatus:         httpStatus,
				UpstreamStatusCode: env.StatusCode,
				StatusMessage:      env.StatusMessage,
				Sentinel:           sentinel,
			}
		}
		return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO status %d: %s", sentinel, env.StatusCode, env.StatusMessage)
	}

	// Step 4 & 5: Multi-task vs Single-task validation, cost extraction, and decodeFn.
	if multiTask {
		return c.handleMultiTaskResponse(req, settings, transport, reservation, httpStatus, env, settle, multiDecode)
	}
	return c.handleSingleTaskResponse(req, settings, transport, reservation, httpStatus, env, settle, singleDecode)
}

func (c *DataForSEOClient) handleSingleTaskResponse(
	req PaidCallRequest,
	settings RuntimeSettings,
	transport resolvedTransport,
	reservation *Reservation,
	httpStatus int,
	env DataForSEOEnvelope,
	settle func(actualUSD float64, chargedOnParse bool, httpStatus, upstreamCode *int),
	decodeFn func(task DataForSEOTask) error,
) (PaidCallResponse, error) {
	if len(env.Tasks) == 0 {
		upCode := env.StatusCode
		actual := math.Max(nonNegFloat(env.Cost), reservation.EstimatedUSD)
		settle(actual, true, &httpStatus, &upCode)
		return PaidCallResponse{}, &ChargedTaskError{
			Endpoint:           transport.NormalizedPath,
			CostUSD:            actual,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: env.StatusCode,
			StatusMessage:      "envelope contains no tasks",
			ParseError:         true,
			Sentinel:           domain.ErrInvalidResponse,
		}
	}

	task := env.Tasks[0]
	upCode := task.StatusCode
	expectedStatus := req.ExpectedTaskStatus
	if expectedStatus == 0 {
		expectedStatus = 20000
	}

	isNoResultsOK := req.TreatNoResultsAsEmpty &&
		task.StatusCode == 40501 &&
		strings.Contains(strings.ToLower(task.StatusMessage), "no search results")

	if task.StatusCode == expectedStatus || isNoResultsOK {
		var billedCost float64
		if task.Cost != nil && *task.Cost >= 0 {
			billedCost = roundUSD(*task.Cost)
		} else {
			// Fail closed for accounting when task.Cost is nil on an HTTP 200 paid success.
			billedCost = roundUSD(math.Max(nonNegFloat(env.Cost), reservation.EstimatedUSD))
		}

		// Step 5: Typed payload decoding with charged-on-parse-failure guarantee.
		if !isNoResultsOK && decodeFn != nil {
			if dErr := decodeFn(task); dErr != nil {
				settle(billedCost, true, &httpStatus, &upCode)
				return PaidCallResponse{}, &ChargedTaskError{
					Endpoint:           transport.NormalizedPath,
					TaskID:             task.ID,
					CostUSD:            billedCost,
					HTTPStatus:         httpStatus,
					UpstreamStatusCode: task.StatusCode,
					StatusMessage:      task.StatusMessage,
					ParseError:         true,
					Sentinel:           domain.ErrInvalidResponse,
					Cause:              dErr,
				}
			}
		}

		settle(billedCost, false, &httpStatus, &upCode)
		return PaidCallResponse{
			RequestID:          reservation.RequestID,
			Provider:           transport.Provider,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: task.StatusCode,
			ActualCostUSD:      billedCost,
			Task:               task,
		}, nil
	}

	// Non-OK task.StatusCode ladder (Spec §5.4 step 4.1-4.4).
	if isDataForSEOBillingError(task.StatusCode, task.StatusMessage) {
		actual := 0.0
		if task.Cost != nil && *task.Cost > 0 {
			actual = roundUSD(*task.Cost)
		}
		settle(actual, false, &httpStatus, &upCode)
		if actual > 0 {
			return PaidCallResponse{}, &ChargedTaskError{
				Endpoint:           transport.NormalizedPath,
				TaskID:             task.ID,
				CostUSD:            actual,
				HTTPStatus:         httpStatus,
				UpstreamStatusCode: task.StatusCode,
				StatusMessage:      task.StatusMessage,
				Sentinel:           domain.ErrExternalBalance,
			}
		}
		return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO task status %d: %s", domain.ErrExternalBalance, task.StatusCode, task.StatusMessage)
	}

	isInv, invField, invDetail := extractInvalidField(task.StatusMessage, task.Data)
	invField = scrubExternalSecrets(invField, settings)
	invDetail = scrubExternalSecrets(invDetail, settings)
	if isInv && (task.Cost == nil || *task.Cost <= 0) {
		settle(0, false, &httpStatus, &upCode)
		return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO invalid field %q: %s", domain.ErrValidation, invField, invDetail)
	}

	sentinel := domain.ErrInvalidResponse
	if isUpstreamFlakeCode(task.StatusCode) {
		sentinel = domain.ErrExternalUnavailable
	}

	if task.Cost != nil && *task.Cost > 0 {
		cost := roundUSD(*task.Cost)
		msg := task.StatusMessage
		if isInv && invDetail != "" {
			msg = invDetail
		}
		settle(cost, false, &httpStatus, &upCode)
		return PaidCallResponse{}, &ChargedTaskError{
			Endpoint:           transport.NormalizedPath,
			TaskID:             task.ID,
			CostUSD:            cost,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: task.StatusCode,
			StatusMessage:      msg,
			IsInvalidField:     isInv,
			InvalidFieldName:   invField,
			Sentinel:           sentinel,
		}
	}

	settle(0, false, &httpStatus, &upCode)
	return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO task status %d: %s", sentinel, task.StatusCode, task.StatusMessage)
}

func (c *DataForSEOClient) handleMultiTaskResponse(
	req PaidCallRequest,
	settings RuntimeSettings,
	transport resolvedTransport,
	reservation *Reservation,
	httpStatus int,
	env DataForSEOEnvelope,
	settle func(actualUSD float64, chargedOnParse bool, httpStatus, upstreamCode *int),
	decodeFn func(tasks []DataForSEOTask) error,
) (PaidCallResponse, error) {
	if len(env.Tasks) == 0 {
		upCode := env.StatusCode
		actual := math.Max(nonNegFloat(env.Cost), reservation.EstimatedUSD)
		settle(actual, true, &httpStatus, &upCode)
		return PaidCallResponse{}, &ChargedTaskError{
			Endpoint:           transport.NormalizedPath,
			CostUSD:            actual,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: env.StatusCode,
			StatusMessage:      "multi-task envelope contains no tasks",
			ParseError:         true,
			Sentinel:           domain.ErrInvalidResponse,
		}
	}

	expectedStatus := req.ExpectedTaskStatus
	if expectedStatus == 0 {
		expectedStatus = 20100
	}

	var (
		summedCost          float64
		missingAcceptedCost bool
		acceptedCount       int
		firstAccepted       *DataForSEOTask
		firstRejected       *DataForSEOTask
		billingTask         *DataForSEOTask
	)

	for i := range env.Tasks {
		t := &env.Tasks[i]
		if t.Cost != nil && *t.Cost >= 0 {
			summedCost += *t.Cost
		}
		if t.StatusCode == expectedStatus {
			acceptedCount++
			if t.Cost == nil || *t.Cost < 0 {
				missingAcceptedCost = true
			}
			if firstAccepted == nil {
				firstAccepted = t
			}
		} else {
			if firstRejected == nil {
				firstRejected = t
			}
			if billingTask == nil && isDataForSEOBillingError(t.StatusCode, t.StatusMessage) {
				billingTask = t
			}
		}
	}
	if missingAcceptedCost {
		summedCost = math.Max(summedCost, math.Max(nonNegFloat(env.Cost), reservation.EstimatedUSD))
	}
	summedCost = roundUSD(summedCost)

	if acceptedCount >= 1 {
		upCode := firstAccepted.StatusCode
		if decodeFn != nil {
			if dErr := decodeFn(env.Tasks); dErr != nil {
				settle(summedCost, true, &httpStatus, &upCode)
				return PaidCallResponse{}, &ChargedTaskError{
					Endpoint:           transport.NormalizedPath,
					TaskID:             firstAccepted.ID,
					CostUSD:            summedCost,
					HTTPStatus:         httpStatus,
					UpstreamStatusCode: upCode,
					StatusMessage:      firstAccepted.StatusMessage,
					ParseError:         true,
					Sentinel:           domain.ErrInvalidResponse,
					Cause:              dErr,
				}
			}
		}
		settle(summedCost, false, &httpStatus, &upCode)
		return PaidCallResponse{
			RequestID:          reservation.RequestID,
			Provider:           transport.Provider,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: upCode,
			ActualCostUSD:      summedCost,
			Task:               *firstAccepted,
			Tasks:              env.Tasks,
		}, nil
	}

	// Zero tasks accepted in batch.
	ref := firstRejected
	if billingTask != nil {
		ref = billingTask
	}
	upCode := ref.StatusCode
	if billingTask != nil {
		settle(summedCost, false, &httpStatus, &upCode)
		if summedCost > 0 {
			return PaidCallResponse{}, &ChargedTaskError{
				Endpoint:           transport.NormalizedPath,
				TaskID:             ref.ID,
				CostUSD:            summedCost,
				HTTPStatus:         httpStatus,
				UpstreamStatusCode: ref.StatusCode,
				StatusMessage:      ref.StatusMessage,
				Sentinel:           domain.ErrExternalBalance,
			}
		}
		return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO batch status %d: %s", domain.ErrExternalBalance, ref.StatusCode, ref.StatusMessage)
	}

	isInv, invField, invDetail := extractInvalidField(ref.StatusMessage, ref.Data)
	invField = scrubExternalSecrets(invField, settings)
	invDetail = scrubExternalSecrets(invDetail, settings)
	if isInv && summedCost == 0 {
		settle(0, false, &httpStatus, &upCode)
		return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO invalid field %q: %s", domain.ErrValidation, invField, invDetail)
	}

	sentinel := domain.ErrInvalidResponse
	if isUpstreamFlakeCode(ref.StatusCode) {
		sentinel = domain.ErrExternalUnavailable
	}
	settle(summedCost, false, &httpStatus, &upCode)
	if summedCost > 0 {
		msg := ref.StatusMessage
		if isInv && invDetail != "" {
			msg = invDetail
		}
		return PaidCallResponse{}, &ChargedTaskError{
			Endpoint:           transport.NormalizedPath,
			TaskID:             ref.ID,
			CostUSD:            summedCost,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: ref.StatusCode,
			StatusMessage:      msg,
			IsInvalidField:     isInv,
			InvalidFieldName:   invField,
			Sentinel:           sentinel,
		}
	}
	return PaidCallResponse{}, fmt.Errorf("%w: DataForSEO batch status %d: %s", sentinel, ref.StatusCode, ref.StatusMessage)
}

// doFree executes a budget-bypassing free auxiliary channel call on the isolated ProductFreeAux
// semaphore (32 slots) and records a best-effort zero-cost audit entry in spend_ledger.
func (c *DataForSEOClient) doFree(
	ctx context.Context,
	path, method string,
	body any,
	largeBody bool,
	op string,
) (freeCallResult, error) {
	if c == nil || c.settings == nil {
		return freeCallResult{}, fmt.Errorf("%w: DataForSEOClient is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	settings, err := c.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return freeCallResult{}, err
	}
	transport, err := resolveDataForSEOTransport(settings, path)
	if err != nil {
		return freeCallResult{}, err
	}

	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = http.MethodGet
	}

	var bodyBytes []byte
	if body != nil {
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return freeCallResult{}, fmt.Errorf("%w: marshal free request body: %v", domain.ErrValidation, err)
		}
	}

	requestID := "req_" + uuid.NewString()
	recordFree := func(httpStatus, upstreamCode *int) {
		if c.guard == nil {
			return
		}
		recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultSettleTimeout)
		defer cancel()
		if recErr := c.guard.RecordFree(recCtx, FreeLedgerEntry{
			Provider:           transport.Provider,
			Endpoint:           transport.NormalizedPath,
			Operation:          op,
			RequestID:          requestID,
			HTTPStatus:         httpStatus,
			UpstreamStatusCode: upstreamCode,
		}); recErr != nil {
			slog.Warn("record free spend_ledger entry failed",
				"operation", op,
				"endpoint", transport.NormalizedPath,
				"error", recErr,
			)
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	httpClient := c.selectHTTPClient(ProductFreeAux, largeBody)

	var (
		resp     *http.Response
		respBody []byte
		reqErr   error
	)
	for attempt := 0; attempt <= maxTransientRetries; attempt++ {
		if err := c.acquireSem(callCtx, ProductFreeAux); err != nil {
			return freeCallResult{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, err)
		}
		httpReq, bErr := buildDataForSEOHTTPRequest(callCtx, method, transport, bodyBytes)
		if bErr != nil {
			c.releaseSem(ProductFreeAux)
			return freeCallResult{}, bErr
		}
		resp, respBody, reqErr = readResponseBodyOnce(httpClient, httpReq)
		c.releaseSem(ProductFreeAux)

		if reqErr != nil {
			if resp != nil {
				status := resp.StatusCode
				if status >= 500 && attempt < maxTransientRetries {
					if sErr := c.sleepCtx(callCtx, retryBaseBackoff*time.Duration(attempt+1)); sErr != nil {
						recordFree(&status, nil)
						return freeCallResult{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, sErr)
					}
					continue
				}
				recordFree(&status, nil)
				if !errors.Is(reqErr, domain.ErrInvalidResponse) {
					return freeCallResult{}, fmt.Errorf("%w: HTTP %d from %s: %w", domain.ErrExternalUnavailable, status, transport.Provider, reqErr)
				}
				return freeCallResult{}, reqErr
			}
			recordFree(nil, nil)
			if errors.Is(reqErr, netguard.ErrBlockedScheme) ||
				errors.Is(reqErr, netguard.ErrBlockedHost) ||
				errors.Is(reqErr, netguard.ErrBlockedIP) ||
				errors.Is(reqErr, netguard.ErrTestEgressBlocked) {
				return freeCallResult{}, fmt.Errorf("%w: %w", domain.ErrBlockedTarget, reqErr)
			}
			return freeCallResult{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
		}

		if resp.StatusCode >= 500 && attempt < maxTransientRetries {
			if sErr := c.sleepCtx(callCtx, retryBaseBackoff*time.Duration(attempt+1)); sErr != nil {
				status := resp.StatusCode
				recordFree(&status, nil)
				return freeCallResult{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, sErr)
			}
			continue
		}
		break
	}

	httpStatus := resp.StatusCode

	if httpStatus < 200 || httpStatus > 299 {
		_, upCodePtr, httpErr := classifyNon2xxHTTPStatus(httpStatus, transport.Provider, respBody)
		recordFree(&httpStatus, upCodePtr)
		return freeCallResult{}, httpErr
	}

	if len(bytes.TrimSpace(respBody)) == 0 {
		recordFree(&httpStatus, nil)
		return freeCallResult{}, fmt.Errorf("%w: empty HTTP 2xx response body on %s", domain.ErrInvalidResponse, transport.NormalizedPath)
	}

	var env DataForSEOEnvelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		recordFree(&httpStatus, nil)
		return freeCallResult{}, fmt.Errorf("%w: decode DataForSEO envelope on %s: %v", domain.ErrInvalidResponse, transport.NormalizedPath, err)
	}
	sanitizeEnvelope(&env, settings)

	upCode := env.StatusCode
	recordFree(&httpStatus, &upCode)

	if env.StatusCode != 20000 {
		if isDataForSEOBillingError(env.StatusCode, env.StatusMessage) {
			return freeCallResult{}, fmt.Errorf("%w: DataForSEO status %d: %s", domain.ErrExternalBalance, env.StatusCode, env.StatusMessage)
		}
		if isUpstreamFlakeCode(env.StatusCode) {
			return freeCallResult{}, fmt.Errorf("%w: DataForSEO status %d: %s", domain.ErrExternalUnavailable, env.StatusCode, env.StatusMessage)
		}
		return freeCallResult{}, fmt.Errorf("%w: DataForSEO status %d: %s", domain.ErrInvalidResponse, env.StatusCode, env.StatusMessage)
	}

	return freeCallResult{
		RequestID:          requestID,
		Provider:           transport.Provider,
		Login:              transport.Login,
		HTTPStatus:         httpStatus,
		UpstreamStatusCode: env.StatusCode,
		Envelope:           env,
		RawBody:            respBody,
	}, nil
}
