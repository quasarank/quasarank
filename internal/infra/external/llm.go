package external

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

const (
	defaultLLMConcurrency       = 4
	defaultLLMNonStreamTimeout  = 120 * time.Second
	defaultLLMCheckTimeout      = 15 * time.Second
	defaultLLMStreamHeaderWait  = 30 * time.Second
	defaultLLMStreamIdleWait    = 45 * time.Second
	defaultLLMStreamTotalWait   = 5 * time.Minute
	llmSSEInitialBufBytes       = 64 * 1024
	llmSSEMaxLineBytes          = 2 * 1024 * 1024
	llmConservativeMinCancelUSD = 0.0001
	maxLLMErrorBodyBytes        = 64 * 1024
	maxLLMErrorDiagBytes        = 600
	llmProviderName             = "openrouter"
	llmChatEndpoint             = "/chat/completions"
	llmKeyCheckEndpoint         = "/key"
	llmModelsCheckEndpoint      = "/models"
	llmKeyCheckOperation        = "llm.key_check"
	llmModelsCheckOperation     = "llm.models_check"
	openRouterTitleHeader       = "quasarank"
)

// LLMMessage is a single chat message in an OpenAI-compatible chat completions request.
type LLMMessage struct {
	Role       string        `json:"role"` // "system" | "user" | "assistant" | "tool"
	Content    string        `json:"content,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	ToolCalls  []LLMToolCall `json:"tool_calls,omitempty"`
}

// LLMToolDefinition describes a callable tool in an OpenAI-compatible request.
type LLMToolDefinition struct {
	Type     string          `json:"type"` // "function"
	Function LLMFunctionSpec `json:"function"`
}

// LLMFunctionSpec defines a function tool's signature and JSON Schema parameters.
type LLMFunctionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// LLMToolCall represents a model-emitted tool invocation (complete or streaming delta).
type LLMToolCall struct {
	Index    int             `json:"index,omitempty"`
	ID       string          `json:"id,omitempty"`
	Type     string          `json:"type,omitempty"`
	Function LLMFunctionCall `json:"function"`
}

// LLMFunctionCall carries the target function name and JSON arguments string.
type LLMFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// LLMResponseFormat configures structured output formatting on compatible models.
type LLMResponseFormat struct {
	Type       string          `json:"type"` // "text" | "json_object" | "json_schema"
	JSONSchema json.RawMessage `json:"json_schema,omitempty"`
}

// LLMRequest describes a chat completions invocation for Complete or Stream.
type LLMRequest struct {
	Model           string // Optional; defaults to settings model -> "openai/gpt-5.6-luna"
	Messages        []LLMMessage
	Tools           []LLMToolDefinition
	ToolChoice      any // Optional: "auto" | "none" | object
	Temperature     *float64
	MaxTokens       int // Default 2048 when <= 0
	ResponseFormat  *LLMResponseFormat
	ReasoningEffort string // Optional: "low" | "medium" | "max"
}

// LLMUsage records token counts, optional provider-reported USD cost, and settled ledger USD cost.
type LLMUsage struct {
	PromptTokens     int      `json:"prompt_tokens"`
	CompletionTokens int      `json:"completion_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens,omitempty"`
	TotalTokens      int      `json:"total_tokens"`
	ProviderCostUSD  *float64 `json:"cost,omitempty"` // Exact USD from OpenRouter usage.cost when present
	SettledCostUSD   float64  `json:"settled_cost_usd"`
}

// LLMResponse is the normalized result of a non-streaming Complete call.
type LLMResponse struct {
	ID           string        `json:"id"`
	Model        string        `json:"model"`
	Content      string        `json:"content"`
	Reasoning    string        `json:"reasoning,omitempty"`
	ToolCalls    []LLMToolCall `json:"tool_calls,omitempty"`
	FinishReason string        `json:"finish_reason"`
	Usage        LLMUsage      `json:"usage"`
}

// LLMStreamChunk is one parsed Server-Sent Events delta emitted by LLMStream.Next.
type LLMStreamChunk struct {
	ContentDelta   string
	ReasoningDelta string
	ToolCallDeltas []LLMToolCall
	FinishReason   string
	Usage          *LLMUsage // Populated on final usage chunk when present
}

// LLMOption configures optional dependencies and runtime bounds on LLMClient.
type LLMOption func(*LLMClient)

// WithLLMConcurrency overrides the in-flight concurrency semaphore capacity (default 4).
func WithLLMConcurrency(n int) LLMOption {
	return func(c *LLMClient) {
		if n > 0 {
			c.sem = make(chan struct{}, n)
		}
	}
}

// WithLLMNetGuard overrides the SSRF-guarded HTTP client used for LLM requests.
func WithLLMNetGuard(client *netguard.Client) LLMOption {
	return func(c *LLMClient) {
		if client != nil {
			c.netClient = client
		}
	}
}

// WithLLMClock overrides the UTC wall clock used for timestamps and latency measurement.
func WithLLMClock(now func() time.Time) LLMOption {
	return func(c *LLMClient) {
		if now != nil {
			c.now = now
		}
	}
}

// WithLLMStreamTimeouts overrides the streaming header deadline, inter-chunk idle timeout,
// and hard total stream ceiling. Non-positive durations keep their defaults.
func WithLLMStreamTimeouts(header, idle, total time.Duration) LLMOption {
	return func(c *LLMClient) {
		if header > 0 {
			c.streamHeaderTimeout = header
		}
		if idle > 0 {
			c.streamIdleTimeout = idle
		}
		if total > 0 {
			c.streamTotalTimeout = total
		}
	}
}

// LLMClient executes budget-guarded OpenRouter and OpenAI-compatible chat completions
// (non-streaming JSON and 2 MiB-buffered SSE streaming) and zero-cost connectivity checks.
type LLMClient struct {
	settings            SettingsProvider
	guard               *BudgetGuard
	netClient           *netguard.Client
	sem                 chan struct{}
	now                 func() time.Time
	streamHeaderTimeout time.Duration
	streamIdleTimeout   time.Duration
	streamTotalTimeout  time.Duration
}

// NewLLMClient constructs an LLMClient with default concurrency (4), 16 MiB non-stream body cap,
// and 30s/45s/5m streaming timeout bounds.
func NewLLMClient(settings SettingsProvider, guard *BudgetGuard, opts ...LLMOption) *LLMClient {
	c := &LLMClient{
		settings: settings,
		guard:    guard,
		netClient: netguard.New(
			netguard.WithTimeout(defaultLLMNonStreamTimeout),
			netguard.WithMaxBodyBytes(MaxGeneralResponseBytes),
		),
		sem:                 make(chan struct{}, defaultLLMConcurrency),
		now:                 func() time.Time { return time.Now().UTC() },
		streamHeaderTimeout: defaultLLMStreamHeaderWait,
		streamIdleTimeout:   defaultLLMStreamIdleWait,
		streamTotalTimeout:  defaultLLMStreamTotalWait,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func (c *LLMClient) nowUTC() time.Time {
	if c != nil && c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *LLMClient) acquireSem(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *LLMClient) releaseSem() {
	select {
	case <-c.sem:
	default:
	}
}

// isOpenRouterHost reports whether baseURL targets openrouter.ai or any subdomain of openrouter.ai.
func isOpenRouterHost(baseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimRight(strings.TrimSpace(parsed.Hostname()), "."))
	return host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")
}

func isMinimaxM3Model(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "minimax/minimax-m3")
}

type preparedLLMCall struct {
	apiKey       string
	baseURL      string
	targetURL    string
	model        string
	openRouter   bool
	maxTokens    int
	promptBytes  int
	estimatedUSD float64
	bodyBytes    []byte
}

func (c *LLMClient) prepareCall(ctx context.Context, req LLMRequest, stream bool) (preparedLLMCall, error) {
	if c == nil || c.settings == nil {
		return preparedLLMCall{}, fmt.Errorf("%w: LLMClient is not initialized", domain.ErrValidation)
	}
	if len(req.Messages) == 0 {
		return preparedLLMCall{}, fmt.Errorf("%w: at least one LLM message is required", domain.ErrValidation)
	}

	settings, err := c.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return preparedLLMCall{}, err
	}

	apiKey := strings.TrimSpace(settings.OpenRouterAPIKey)
	if apiKey == "" {
		return preparedLLMCall{}, fmt.Errorf("%w: QUASARANK_OPENROUTER_API_KEY is not configured", domain.ErrExternalNotConfigured)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(settings.OpenRouterBaseURL), "/")
	if baseURL == "" {
		baseURL = config.DefaultOpenRouterBaseURL
	}
	openRouter := isOpenRouterHost(baseURL)

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(settings.OpenRouterModel)
	}
	if model == "" {
		model = DefaultOpenRouterModel
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultLLMMaxOutputTokens
	}

	effort := strings.ToLower(strings.TrimSpace(req.ReasoningEffort))
	if effort != "" {
		switch effort {
		case "low", "medium", "max":
		default:
			return preparedLLMCall{}, fmt.Errorf("%w: unsupported reasoning_effort %q", domain.ErrValidation, req.ReasoningEffort)
		}
		if isMinimaxM3Model(model) && effort == "max" {
			effort = "medium"
		}
	}

	payload := map[string]any{
		"model":      model,
		"messages":   req.Messages,
		"max_tokens": maxTokens,
	}
	if len(req.Tools) > 0 {
		payload["tools"] = req.Tools
	}
	if req.ToolChoice != nil {
		payload["tool_choice"] = req.ToolChoice
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.ResponseFormat != nil {
		payload["response_format"] = req.ResponseFormat
	}
	if effort != "" {
		payload["reasoning"] = map[string]any{
			"effort": effort,
		}
	}
	if openRouter {
		payload["usage"] = map[string]any{
			"include": true,
		}
		if isMinimaxM3Model(model) {
			payload["provider"] = map[string]any{
				"order":           []string{"together", "atlas-cloud/fp8"},
				"zdr":             true,
				"allow_fallbacks": true,
			}
		}
	}
	if stream {
		payload["stream"] = true
		payload["stream_options"] = map[string]any{
			"include_usage": true,
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return preparedLLMCall{}, fmt.Errorf("%w: marshal LLM request body: %v", domain.ErrValidation, err)
	}

	promptBytes := estimatePromptBytes(req)
	estUSD, err := EstimateCostUSD(OperationLLMChatCompletions, EstimateInput{
		Model:           model,
		PromptBytes:     promptBytes,
		MaxOutputTokens: maxTokens,
	})
	if err != nil {
		return preparedLLMCall{}, err
	}

	return preparedLLMCall{
		apiKey:       apiKey,
		baseURL:      baseURL,
		targetURL:    baseURL + llmChatEndpoint,
		model:        model,
		openRouter:   openRouter,
		maxTokens:    maxTokens,
		promptBytes:  promptBytes,
		estimatedUSD: estUSD,
		bodyBytes:    bodyBytes,
	}, nil
}

func estimatePromptBytes(req LLMRequest) int {
	total := 0
	if b, err := json.Marshal(req.Messages); err == nil {
		total += len(b)
	}
	if len(req.Tools) > 0 {
		if b, err := json.Marshal(req.Tools); err == nil {
			total += len(b)
		}
	}
	return total
}

func buildLLMHTTPRequest(
	ctx context.Context,
	method string,
	targetURL string,
	apiKey string,
	openRouter bool,
	accept string,
	bodyBytes []byte,
) (*http.Request, error) {
	var bodyReader io.Reader
	if method == http.MethodPost {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("%w: build LLM HTTP request: %v", domain.ErrValidation, err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", accept)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if openRouter {
		req.Header.Set("X-Title", openRouterTitleHeader)
	}
	return req, nil
}

type rawLLMUsage struct {
	PromptTokens            int      `json:"prompt_tokens"`
	CompletionTokens        int      `json:"completion_tokens"`
	ReasoningTokens         int      `json:"reasoning_tokens"`
	TotalTokens             int      `json:"total_tokens"`
	Cost                    *float64 `json:"cost"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type rawLLMCompletionResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string        `json:"role"`
			Content          string        `json:"content"`
			Reasoning        string        `json:"reasoning"`
			ReasoningContent string        `json:"reasoning_content"`
			ToolCalls        []LLMToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *rawLLMUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type rawLLMStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string        `json:"role"`
			Content          string        `json:"content"`
			Reasoning        string        `json:"reasoning"`
			ReasoningContent string        `json:"reasoning_content"`
			ToolCalls        []LLMToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *rawLLMUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func convertLLMUsage(model string, raw rawLLMUsage) LLMUsage {
	promptTokens := raw.PromptTokens
	if promptTokens < 0 {
		promptTokens = 0
	}
	completionTokens := raw.CompletionTokens
	if completionTokens < 0 {
		completionTokens = 0
	}

	reasoningTokens := 0
	if raw.CompletionTokensDetails != nil && raw.CompletionTokensDetails.ReasoningTokens > 0 {
		reasoningTokens = raw.CompletionTokensDetails.ReasoningTokens
	} else if raw.ReasoningTokens > 0 {
		reasoningTokens = raw.ReasoningTokens
	}

	totalTokens := raw.TotalTokens
	if totalTokens <= 0 {
		if completionTokens > 0 {
			totalTokens = promptTokens + completionTokens
		} else if raw.ReasoningTokens > 0 {
			totalTokens = promptTokens + raw.ReasoningTokens
		} else {
			totalTokens = promptTokens
		}
	}

	usage := LLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		ReasoningTokens:  reasoningTokens,
		TotalTokens:      totalTokens,
	}

	if raw.Cost != nil && !math.IsNaN(*raw.Cost) && !math.IsInf(*raw.Cost, 0) && *raw.Cost >= 0 {
		costCopy := *raw.Cost
		usage.ProviderCostUSD = &costCopy
		usage.SettledCostUSD = roundUSD(costCopy)
		return usage
	}

	// OpenAI/OpenRouter responses already include completion_tokens_details.reasoning_tokens
	// inside completion_tokens. Only bill top-level reasoning_tokens when a non-standard
	// provider reports completion_tokens == 0 with top-level reasoning_tokens > 0.
	billableOutputTokens := completionTokens
	if billableOutputTokens == 0 && raw.ReasoningTokens > 0 {
		billableOutputTokens = raw.ReasoningTokens
	}
	usage.SettledCostUSD = EstimateLLMTokensCostUSD(model, promptTokens, billableOutputTokens)
	return usage
}

func sanitizeLLMErrorMessage(rawMsg, apiKey string) string {
	msg := domain.SanitizeNUL(strings.TrimSpace(rawMsg))
	if apiKey != "" && strings.Contains(msg, apiKey) {
		msg = strings.ReplaceAll(msg, apiKey, "[REDACTED]")
	}
	return truncateUTF8Bytes(msg, maxLLMErrorDiagBytes)
}

func extractLLMErrorMessage(body []byte, apiKey string) string {
	var errEnv struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	msg := ""
	if len(body) > 0 && json.Unmarshal(body, &errEnv) == nil {
		if errEnv.Error != nil && strings.TrimSpace(errEnv.Error.Message) != "" {
			msg = errEnv.Error.Message
		} else if strings.TrimSpace(errEnv.Message) != "" {
			msg = errEnv.Message
		}
	}
	return sanitizeLLMErrorMessage(msg, apiKey)
}

func classifyLLMHTTPError(status int, body []byte, apiKey string) (unbilled bool, err error) {
	detail := extractLLMErrorMessage(body, apiKey)
	suffix := ""
	if detail != "" {
		suffix = ": " + detail
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return true, fmt.Errorf("%w: HTTP %d from LLM provider%s", domain.ErrExternalAuth, status, suffix)
	case status == http.StatusPaymentRequired:
		return true, fmt.Errorf("%w: HTTP 402 from LLM provider%s", domain.ErrExternalBalance, suffix)
	case status == http.StatusTooManyRequests:
		return true, fmt.Errorf("%w: HTTP 429 from LLM provider%s", domain.ErrExternalRateLimited, suffix)
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return true, fmt.Errorf("%w: HTTP %d from LLM provider%s", domain.ErrValidation, status, suffix)
	case status >= 500:
		return false, fmt.Errorf("%w: HTTP %d from LLM provider%s", domain.ErrExternalUnavailable, status, suffix)
	default:
		return true, fmt.Errorf("%w: HTTP %d from LLM provider%s", domain.ErrInvalidResponse, status, suffix)
	}
}

func (c *LLMClient) settleReservation(
	ctx context.Context,
	res *Reservation,
	actualUSD float64,
	chargedOnParse bool,
	httpStatus *int,
) {
	if c == nil || c.guard == nil || res == nil {
		return
	}
	if sErr := c.guard.Settle(ctx, res, Settlement{
		ActualUSD:           roundUSD(nonNegFloat(actualUSD)),
		ChargedOnParseError: chargedOnParse,
		HTTPStatus:          httpStatus,
	}); sErr != nil {
		slog.Warn("settle spend_ledger LLM paid entry failed",
			"endpoint", llmChatEndpoint,
			"error", sErr,
		)
	}
}

// Complete executes a non-streaming POST {baseURL}/chat/completions request guarded by
// BudgetGuard and the LLM concurrency semaphore, with zero automatic retries.
func (c *LLMClient) Complete(ctx context.Context, req LLMRequest) (LLMResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	prep, err := c.prepareCall(ctx, req, false)
	if err != nil {
		return LLMResponse{}, err
	}

	var reservation *Reservation
	if c.guard != nil {
		reservation, err = c.guard.Reserve(ctx, ReserveRequest{
			Provider:     llmProviderName,
			Endpoint:     llmChatEndpoint,
			Operation:    string(OperationLLMChatCompletions),
			EstimatedUSD: prep.estimatedUSD,
		})
		if err != nil {
			return LLMResponse{}, err
		}
	}

	if err := c.acquireSem(ctx); err != nil {
		c.settleReservation(ctx, reservation, 0, false, nil)
		return LLMResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, err)
	}

	httpReq, err := buildLLMHTTPRequest(
		ctx,
		http.MethodPost,
		prep.targetURL,
		prep.apiKey,
		prep.openRouter,
		"application/json",
		prep.bodyBytes,
	)
	if err != nil {
		c.releaseSem()
		c.settleReservation(ctx, reservation, 0, false, nil)
		return LLMResponse{}, err
	}

	resp, respBody, reqErr := readResponseBodyOnce(c.netClient, httpReq)
	c.releaseSem()

	if reqErr != nil {
		if resp != nil {
			status := resp.StatusCode
			if status >= 200 && status <= 299 {
				c.settleReservation(ctx, reservation, prep.estimatedUSD, true, &status)
				return LLMResponse{}, fmt.Errorf("%w: read LLM response body: %v", domain.ErrInvalidResponse, reqErr)
			}
			unbilled, classifiedErr := classifyLLMHTTPError(status, nil, prep.apiKey)
			actual := prep.estimatedUSD
			if unbilled {
				actual = 0
			}
			c.settleReservation(ctx, reservation, actual, false, &status)
			return LLMResponse{}, classifiedErr
		}
		if isPreTransmissionNetworkError(reqErr) {
			c.settleReservation(ctx, reservation, 0, false, nil)
			if errors.Is(reqErr, netguard.ErrBlockedScheme) ||
				errors.Is(reqErr, netguard.ErrBlockedHost) ||
				errors.Is(reqErr, netguard.ErrBlockedIP) ||
				errors.Is(reqErr, netguard.ErrTestEgressBlocked) {
				return LLMResponse{}, fmt.Errorf("%w: %w", domain.ErrBlockedTarget, reqErr)
			}
			return LLMResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
		}
		c.settleReservation(ctx, reservation, prep.estimatedUSD, false, nil)
		return LLMResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
	}

	httpStatus := resp.StatusCode
	if httpStatus < 200 || httpStatus > 299 {
		unbilled, classifiedErr := classifyLLMHTTPError(httpStatus, respBody, prep.apiKey)
		actual := prep.estimatedUSD
		if unbilled {
			actual = 0
		}
		c.settleReservation(ctx, reservation, actual, false, &httpStatus)
		return LLMResponse{}, classifiedErr
	}

	var raw rawLLMCompletionResponse
	if err := json.Unmarshal(respBody, &raw); err != nil {
		c.settleReservation(ctx, reservation, prep.estimatedUSD, true, &httpStatus)
		return LLMResponse{}, fmt.Errorf("%w: decode LLM response: %v", domain.ErrInvalidResponse, err)
	}
	if raw.Error != nil && strings.TrimSpace(raw.Error.Message) != "" {
		msg := extractLLMErrorMessage(respBody, prep.apiKey)
		c.settleReservation(ctx, reservation, prep.estimatedUSD, false, &httpStatus)
		return LLMResponse{}, fmt.Errorf("%w: %s", domain.ErrExternalUnavailable, msg)
	}
	if len(raw.Choices) == 0 {
		c.settleReservation(ctx, reservation, prep.estimatedUSD, true, &httpStatus)
		return LLMResponse{}, fmt.Errorf("%w: LLM response contained no choices", domain.ErrInvalidResponse)
	}

	choice := raw.Choices[0]
	reasoning := choice.Message.Reasoning
	if reasoning == "" {
		reasoning = choice.Message.ReasoningContent
	}

	var usage LLMUsage
	if raw.Usage != nil {
		usage = convertLLMUsage(prep.model, *raw.Usage)
	} else {
		usage.SettledCostUSD = roundUSD(prep.estimatedUSD)
	}

	c.settleReservation(ctx, reservation, usage.SettledCostUSD, false, &httpStatus)

	respModel := strings.TrimSpace(raw.Model)
	if respModel == "" {
		respModel = prep.model
	}
	return LLMResponse{
		ID:           domain.SanitizeNUL(raw.ID),
		Model:        domain.SanitizeNUL(respModel),
		Content:      choice.Message.Content,
		Reasoning:    reasoning,
		ToolCalls:    choice.Message.ToolCalls,
		FinishReason: domain.SanitizeNUL(choice.FinishReason),
		Usage:        usage,
	}, nil
}

// LLMStream iterates over an active Server-Sent Events chat completions stream with
// a 2 MiB line buffer, inter-chunk idle timeout, total ceiling timer, and guaranteed
// idempotent spend_ledger settlement on Close or stream termination.
type LLMStream struct {
	client       *LLMClient
	callerCtx    context.Context
	streamCtx    context.Context
	cancelStream context.CancelCauseFunc
	resp         *http.Response
	scanner      *bufio.Scanner

	reservation    *Reservation
	model          string
	promptBytes    int
	httpStatus     int
	idleTimeout    time.Duration
	sanitizeErrMsg func(string) string

	timerMu    sync.Mutex
	timersOff  bool
	idleTimer  *time.Timer
	totalTimer *time.Timer

	mu             sync.Mutex
	chunksReceived int
	emittedBytes   int
	hasFinalUsage  bool
	finalUsage     LLMUsage
	settledUsage   LLMUsage
	sawDone        bool
	done           bool
	parseError     bool
	err            error

	closeOnce sync.Once
	closeErr  error
}

// Stream opens a streaming POST {baseURL}/chat/completions SSE connection guarded by
// BudgetGuard, the LLM concurrency semaphore, a 2 MiB bufio.Scanner buffer, and
// header/idle/total timeout timers. Callers must call Close() when finished.
func (c *LLMClient) Stream(ctx context.Context, req LLMRequest) (*LLMStream, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	prep, err := c.prepareCall(ctx, req, true)
	if err != nil {
		return nil, err
	}

	var reservation *Reservation
	if c.guard != nil {
		reservation, err = c.guard.Reserve(ctx, ReserveRequest{
			Provider:     llmProviderName,
			Endpoint:     llmChatEndpoint,
			Operation:    string(OperationLLMChatCompletions),
			EstimatedUSD: prep.estimatedUSD,
		})
		if err != nil {
			return nil, err
		}
	}

	if err := c.acquireSem(ctx); err != nil {
		c.settleReservation(ctx, reservation, 0, false, nil)
		return nil, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, err)
	}

	streamCtx, cancelStream := context.WithCancelCause(ctx)
	totalTimer := time.AfterFunc(c.streamTotalTimeout, func() {
		cancelStream(fmt.Errorf("%w: LLM stream exceeded total ceiling (%s)", domain.ErrExternalUnavailable, c.streamTotalTimeout))
	})
	var (
		headerMu    sync.Mutex
		headersDone bool
	)
	headerTimer := time.AfterFunc(c.streamHeaderTimeout, func() {
		headerMu.Lock()
		defer headerMu.Unlock()
		if !headersDone {
			cancelStream(fmt.Errorf("%w: LLM stream header deadline exceeded (%s)", domain.ErrExternalUnavailable, c.streamHeaderTimeout))
		}
	})

	httpReq, err := buildLLMHTTPRequest(
		streamCtx,
		http.MethodPost,
		prep.targetURL,
		prep.apiKey,
		prep.openRouter,
		"text/event-stream",
		prep.bodyBytes,
	)
	if err != nil {
		headerMu.Lock()
		headersDone = true
		headerTimer.Stop()
		headerMu.Unlock()
		totalTimer.Stop()
		cancelStream(nil)
		c.releaseSem()
		c.settleReservation(ctx, reservation, 0, false, nil)
		return nil, err
	}

	hc := c.netClient.HTTPClient()
	hc.Timeout = 0

	resp, reqErr := hc.Do(httpReq)
	headerMu.Lock()
	headersDone = true
	headerTimer.Stop()
	headerMu.Unlock()

	if reqErr == nil && streamCtx.Err() != nil {
		_ = resp.Body.Close()
		totalTimer.Stop()
		cause := context.Cause(streamCtx)
		cancelStream(nil)
		c.releaseSem()
		c.settleReservation(ctx, reservation, prep.estimatedUSD, false, nil)
		return nil, cause
	}

	if reqErr != nil {
		totalTimer.Stop()
		cause := context.Cause(streamCtx)
		cancelStream(nil)
		c.releaseSem()

		if isPreTransmissionNetworkError(reqErr) {
			c.settleReservation(ctx, reservation, 0, false, nil)
			if errors.Is(reqErr, netguard.ErrBlockedScheme) ||
				errors.Is(reqErr, netguard.ErrBlockedHost) ||
				errors.Is(reqErr, netguard.ErrBlockedIP) ||
				errors.Is(reqErr, netguard.ErrTestEgressBlocked) {
				return nil, fmt.Errorf("%w: %w", domain.ErrBlockedTarget, reqErr)
			}
			return nil, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
		}

		c.settleReservation(ctx, reservation, prep.estimatedUSD, false, nil)
		if cause != nil && errors.Is(cause, domain.ErrExternalUnavailable) {
			return nil, cause
		}
		return nil, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, reqErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		status := resp.StatusCode
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxLLMErrorBodyBytes))
		_ = resp.Body.Close()
		totalTimer.Stop()
		cancelStream(nil)
		c.releaseSem()

		unbilled, classifiedErr := classifyLLMHTTPError(status, errBody, prep.apiKey)
		actual := prep.estimatedUSD
		if unbilled {
			actual = 0
		}
		c.settleReservation(ctx, reservation, actual, false, &status)
		return nil, classifiedErr
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, llmSSEInitialBufBytes), llmSSEMaxLineBytes)

	apiKey := prep.apiKey
	s := &LLMStream{
		client:         c,
		callerCtx:      ctx,
		streamCtx:      streamCtx,
		cancelStream:   cancelStream,
		resp:           resp,
		scanner:        scanner,
		reservation:    reservation,
		model:          prep.model,
		promptBytes:    prep.promptBytes,
		httpStatus:     resp.StatusCode,
		idleTimeout:    c.streamIdleTimeout,
		sanitizeErrMsg: func(raw string) string { return sanitizeLLMErrorMessage(raw, apiKey) },
		totalTimer:     totalTimer,
	}
	s.idleTimer = time.AfterFunc(c.streamIdleTimeout, func() {
		cancelStream(fmt.Errorf("%w: LLM stream inter-chunk idle timeout (%s)", domain.ErrExternalUnavailable, c.streamIdleTimeout))
	})
	return s, nil
}

func (s *LLMStream) resetIdleTimer() {
	s.timerMu.Lock()
	if !s.timersOff && s.idleTimer != nil {
		s.idleTimer.Reset(s.idleTimeout)
	}
	s.timerMu.Unlock()
}

func (s *LLMStream) stopTimers() {
	s.timerMu.Lock()
	s.timersOff = true
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	if s.totalTimer != nil {
		s.totalTimer.Stop()
	}
	s.timerMu.Unlock()
}

// Next advances to the next SSE delta chunk. It returns (zero, false) on [DONE], EOF, or error.
// Before returning false, Next guarantees the stream is closed and spend_ledger is settled.
func (s *LLMStream) Next() (LLMStreamChunk, bool) {
	if s == nil {
		return LLMStreamChunk{}, false
	}

	s.mu.Lock()
	if s.done || s.err != nil {
		s.mu.Unlock()
		return LLMStreamChunk{}, false
	}
	s.mu.Unlock()

	for {
		s.resetIdleTimer()
		if !s.scanner.Scan() {
			scanErr := s.scanner.Err()
			cause := context.Cause(s.streamCtx)

			var termErr error
			switch {
			case cause != nil && errors.Is(cause, domain.ErrExternalUnavailable):
				termErr = cause
			case cause != nil:
				termErr = cause
			case scanErr != nil:
				termErr = fmt.Errorf("%w: read LLM SSE stream: %v", domain.ErrExternalUnavailable, scanErr)
			}

			s.mu.Lock()
			if termErr != nil && s.err == nil {
				s.err = termErr
			}
			s.done = true
			s.mu.Unlock()

			_ = s.Close()
			return LLMStreamChunk{}, false
		}
		s.resetIdleTimer()

		line := strings.TrimRight(s.scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			s.mu.Lock()
			s.sawDone = true
			s.done = true
			s.mu.Unlock()
			_ = s.Close()
			return LLMStreamChunk{}, false
		}

		var raw rawLLMStreamChunk
		if err := json.Unmarshal([]byte(payload), &raw); err != nil {
			s.mu.Lock()
			s.parseError = true
			s.err = fmt.Errorf("%w: decode LLM SSE chunk: %v", domain.ErrInvalidResponse, err)
			s.done = true
			s.mu.Unlock()
			_ = s.Close()
			return LLMStreamChunk{}, false
		}

		if raw.Error != nil && strings.TrimSpace(raw.Error.Message) != "" {
			msg := sanitizeLLMErrorMessage(raw.Error.Message, "")
			if s.sanitizeErrMsg != nil {
				msg = s.sanitizeErrMsg(raw.Error.Message)
			}
			s.mu.Lock()
			s.err = fmt.Errorf("%w: %s", domain.ErrExternalUnavailable, msg)
			s.done = true
			s.mu.Unlock()
			_ = s.Close()
			return LLMStreamChunk{}, false
		}

		var chunk LLMStreamChunk
		if len(raw.Choices) > 0 {
			d := raw.Choices[0].Delta
			chunk.ContentDelta = d.Content
			chunk.ReasoningDelta = d.Reasoning
			if chunk.ReasoningDelta == "" {
				chunk.ReasoningDelta = d.ReasoningContent
			}
			chunk.ToolCallDeltas = d.ToolCalls
			if raw.Choices[0].FinishReason != nil {
				chunk.FinishReason = domain.SanitizeNUL(*raw.Choices[0].FinishReason)
			}
		}

		emitted := len(chunk.ContentDelta) + len(chunk.ReasoningDelta)
		for _, tc := range chunk.ToolCallDeltas {
			emitted += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments)
		}

		s.mu.Lock()
		s.chunksReceived++
		s.emittedBytes += emitted
		if raw.Usage != nil {
			u := convertLLMUsage(s.model, *raw.Usage)
			s.finalUsage = u
			s.hasFinalUsage = true
			uCopy := u
			chunk.Usage = &uCopy
		}
		s.mu.Unlock()

		return chunk, true
	}
}

// Err returns the non-nil error if the stream terminated abnormally.
func (s *LLMStream) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Usage returns the final settled token usage and USD cost (valid after Next returns false or Close).
func (s *LLMStream) Usage() LLMUsage {
	if s == nil {
		return LLMUsage{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settledUsage.SettledCostUSD > 0 || s.settledUsage.TotalTokens > 0 || s.settledUsage.ProviderCostUSD != nil {
		return s.settledUsage
	}
	return s.finalUsage
}

// Close is idempotent: it stops stream timers, closes the response body, releases the
// concurrency semaphore permit, and settles the spend_ledger reservation via BudgetGuard.Settle.
func (s *LLMStream) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.stopTimers()
		if s.cancelStream != nil {
			s.cancelStream(nil)
		}
		if s.resp != nil && s.resp.Body != nil {
			s.closeErr = s.resp.Body.Close()
		}
		if s.client != nil {
			s.client.releaseSem()
		}

		s.mu.Lock()
		hasUsage := s.hasFinalUsage
		finalUsage := s.finalUsage
		chunks := s.chunksReceived
		emittedBytes := s.emittedBytes
		parseErr := s.parseError
		streamErr := s.err
		sawDone := s.sawDone
		s.done = true
		s.mu.Unlock()

		var settled LLMUsage
		var actualUSD float64

		switch {
		case hasUsage:
			settled = finalUsage
			actualUSD = finalUsage.SettledCostUSD
		case chunks > 0:
			// Mid-stream disconnect, idle timeout, or caller cancellation after >= 1 chunk
			// without a final usage block: settle conservative max(estimatedEmittedUSD, 0.0001)
			// bounded by reservation.EstimatedUSD.
			estIn := int(math.Ceil(float64(s.promptBytes)/3.5)) + 64
			estOut := int(math.Ceil(float64(emittedBytes) / 3.5))
			estEmitted := EstimateLLMTokensCostUSD(s.model, estIn, estOut)
			actualUSD = math.Max(estEmitted, llmConservativeMinCancelUSD)
			if s.reservation != nil && actualUSD > s.reservation.EstimatedUSD {
				actualUSD = s.reservation.EstimatedUSD
			}
			actualUSD = roundUSD(actualUSD)
			settled.SettledCostUSD = actualUSD
		case sawDone && !parseErr && streamErr == nil:
			// Clean [DONE] with 0 emitted chunks and no error or usage block.
			actualUSD = 0
			settled.SettledCostUSD = 0
		default:
			// Stream returned HTTP 200 (prompt already transmitted) and ended or was closed
			// before [DONE] with no chunks and no usage: fail closed at reservation.EstimatedUSD.
			if s.reservation != nil {
				actualUSD = roundUSD(s.reservation.EstimatedUSD)
			}
			settled.SettledCostUSD = actualUSD
		}

		s.mu.Lock()
		s.settledUsage = settled
		s.mu.Unlock()

		if s.client != nil {
			status := s.httpStatus
			s.client.settleReservation(s.callerCtx, s.reservation, actualUSD, parseErr, &status)
		}
	})
	return s.closeErr
}

// CheckConnectivity performs a zero-cost, budget-bypassing connectivity self-check for the
// configured OpenRouter or custom OpenAI-compatible endpoint (Spec §4.3 item 3).
func (c *LLMClient) CheckConnectivity(ctx context.Context) (ConnectivityCheckResult, error) {
	if c == nil || c.settings == nil {
		return ConnectivityCheckResult{}, fmt.Errorf("%w: LLMClient is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	settings, err := c.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return ConnectivityCheckResult{}, err
	}

	startedAt := c.nowUTC()
	latencyMS := func() int64 {
		ms := c.nowUTC().Sub(startedAt).Milliseconds()
		if ms < 0 {
			return 0
		}
		return ms
	}

	apiKey := strings.TrimSpace(settings.OpenRouterAPIKey)
	baseURL := strings.TrimRight(strings.TrimSpace(settings.OpenRouterBaseURL), "/")
	if baseURL == "" {
		baseURL = config.DefaultOpenRouterBaseURL
	}
	model := strings.TrimSpace(settings.OpenRouterModel)
	if model == "" {
		model = DefaultOpenRouterModel
	}

	if apiKey == "" {
		return ConnectivityCheckResult{
			Provider:   llmProviderName,
			Configured: false,
			OK:         false,
			Code:       "EXTERNAL_NOT_CONFIGURED",
			Message:    "QUASARANK_OPENROUTER_API_KEY is not configured",
			LatencyMS:  0,
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	openRouter := isOpenRouterHost(baseURL)
	endpoint := llmModelsCheckEndpoint
	operation := llmModelsCheckOperation
	if openRouter {
		endpoint = llmKeyCheckEndpoint
		operation = llmKeyCheckOperation
	}
	targetURL := baseURL + endpoint

	checkCtx, cancel := context.WithTimeout(ctx, defaultLLMCheckTimeout)
	defer cancel()

	requestID := "req_" + uuid.NewString()
	recordFree := func(httpStatus *int) {
		if c.guard == nil {
			return
		}
		recCtx, recCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultSettleTimeout)
		defer recCancel()
		if recErr := c.guard.RecordFree(recCtx, FreeLedgerEntry{
			Provider:   llmProviderName,
			Endpoint:   endpoint,
			Operation:  operation,
			RequestID:  requestID,
			HTTPStatus: httpStatus,
		}); recErr != nil {
			slog.Warn("record free LLM connectivity check spend_ledger entry failed", "error", recErr)
		}
	}

	httpReq, err := buildLLMHTTPRequest(
		checkCtx,
		http.MethodGet,
		targetURL,
		apiKey,
		openRouter,
		"application/json",
		nil,
	)
	if err != nil {
		_, code := domain.ErrorStatusAndCode(err)
		return ConnectivityCheckResult{
			Provider:   llmProviderName,
			Configured: true,
			OK:         false,
			Code:       code,
			Message:    domain.UserMessage(err),
			LatencyMS:  latencyMS(),
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	resp, body, reqErr := readResponseBodyOnce(c.netClient, httpReq)
	if reqErr != nil {
		var statusPtr *int
		if resp != nil {
			s := resp.StatusCode
			statusPtr = &s
		}
		recordFree(statusPtr)

		wrappedErr := fmt.Errorf("%w: %v", domain.ErrExternalUnavailable, reqErr)
		if errors.Is(reqErr, netguard.ErrBlockedScheme) ||
			errors.Is(reqErr, netguard.ErrBlockedHost) ||
			errors.Is(reqErr, netguard.ErrBlockedIP) ||
			errors.Is(reqErr, netguard.ErrTestEgressBlocked) {
			wrappedErr = fmt.Errorf("%w: %v", domain.ErrBlockedTarget, reqErr)
		}
		_, code := domain.ErrorStatusAndCode(wrappedErr)
		msg := domain.UserMessage(wrappedErr)
		if strings.Contains(msg, apiKey) {
			msg = strings.ReplaceAll(msg, apiKey, "[REDACTED]")
		}
		return ConnectivityCheckResult{
			Provider:   llmProviderName,
			Configured: true,
			OK:         false,
			Code:       code,
			Message:    msg,
			LatencyMS:  latencyMS(),
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	status := resp.StatusCode
	recordFree(&status)

	if status < 200 || status > 299 {
		_, classifiedErr := classifyLLMHTTPError(status, body, apiKey)
		_, code := domain.ErrorStatusAndCode(classifiedErr)
		return ConnectivityCheckResult{
			Provider:   llmProviderName,
			Configured: true,
			OK:         false,
			Code:       code,
			Message:    domain.UserMessage(classifiedErr),
			LatencyMS:  latencyMS(),
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	if openRouter {
		var keyResp struct {
			Data *struct {
				Label          string   `json:"label"`
				Usage          *float64 `json:"usage"`
				Limit          *float64 `json:"limit"`
				LimitRemaining *float64 `json:"limit_remaining"`
				IsFreeTier     bool     `json:"is_free_tier"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &keyResp); err != nil || keyResp.Data == nil {
			return ConnectivityCheckResult{
				Provider:   llmProviderName,
				Configured: true,
				OK:         false,
				Code:       "INTERNAL_ERROR",
				Message:    "invalid OpenRouter /key JSON response",
				LatencyMS:  latencyMS(),
				CheckedAt:  c.nowUTC(),
			}, nil
		}
		detail := map[string]any{
			"base_url":     baseURL,
			"model":        model,
			"is_free_tier": keyResp.Data.IsFreeTier,
		}
		if keyResp.Data.Limit != nil {
			detail["limit_usd"] = *keyResp.Data.Limit
		}
		if keyResp.Data.LimitRemaining != nil {
			detail["limit_remaining_usd"] = *keyResp.Data.LimitRemaining
		}
		if keyResp.Data.Usage != nil {
			detail["usage_usd"] = *keyResp.Data.Usage
		}
		return ConnectivityCheckResult{
			Provider:   llmProviderName,
			Configured: true,
			OK:         true,
			LatencyMS:  latencyMS(),
			Detail:     detail,
			CheckedAt:  c.nowUTC(),
		}, nil
	}

	var modelsResp struct {
		Data []json.RawMessage `json:"data"`
	}
	if !json.Valid(body) || json.Unmarshal(body, &modelsResp) != nil {
		return ConnectivityCheckResult{
			Provider:   llmProviderName,
			Configured: true,
			OK:         false,
			Code:       "INTERNAL_ERROR",
			Message:    "invalid /models JSON response",
			LatencyMS:  latencyMS(),
			CheckedAt:  c.nowUTC(),
		}, nil
	}
	detail := map[string]any{
		"base_url": baseURL,
		"model":    model,
	}
	if len(modelsResp.Data) > 0 {
		detail["models_available"] = len(modelsResp.Data)
	}
	return ConnectivityCheckResult{
		Provider:   llmProviderName,
		Configured: true,
		OK:         true,
		LatencyMS:  latencyMS(),
		Detail:     detail,
		CheckedAt:  c.nowUTC(),
	}, nil
}
