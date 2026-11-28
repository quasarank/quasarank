package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// RemoteSwapClient invokes external placeholder API capability slots over the
// versioned JSON HTTP protocol backed by an SSRF-hardened netguard.Client.
type RemoteSwapClient struct {
	baseURL    string
	apiKey     string
	timeout    time.Duration
	httpClient *netguard.Client
}

type remoteRequestEnvelope struct {
	RequestID      string                    `json:"request_id"`
	Capability     string                    `json:"capability"`
	SchemaVersion  string                    `json:"schema_version"`
	ProjectContext domain.ProjectContextMeta `json:"project_context"`
	Payload        any                       `json:"payload"`
}

type remoteErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type remoteResponseEnvelope struct {
	RequestID     string                `json:"request_id"`
	Status        string                `json:"status"`
	SchemaVersion string                `json:"schema_version"`
	Result        json.RawMessage       `json:"result"`
	Meta          domain.CapabilityMeta `json:"meta"`
	Error         json.RawMessage       `json:"error"`
}

// NewRemoteSwapClient constructs a RemoteSwapClient using the supplied netguard client
// (defaulting to a production netguard.New client when httpClient is nil).
func NewRemoteSwapClient(baseURL, apiKey string, timeout time.Duration, httpClient *netguard.Client) *RemoteSwapClient {
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultAPITimeoutMS) * time.Millisecond
	}
	if httpClient == nil {
		httpClient = netguard.New(netguard.WithTimeout(timeout))
	}
	return &RemoteSwapClient{
		baseURL:    strings.TrimSpace(baseURL),
		apiKey:     strings.TrimSpace(apiKey),
		timeout:    timeout,
		httpClient: httpClient,
	}
}

// Invoke posts a versioned capability request envelope and validates the response envelope.
func (c *RemoteSwapClient) Invoke(
	ctx context.Context,
	capability string,
	endpointOverride string,
	projectCtx domain.ProjectContextMeta,
	payload any,
) (domain.CapabilityResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	targetURL, err := resolveCapabilityURL(c.baseURL, endpointOverride, capability)
	if err != nil {
		return domain.CapabilityResult{}, fmt.Errorf("%w: %v", domain.ErrRemoteUnavailable, err)
	}

	requestID := uuid.NewString()
	reqBody, err := json.Marshal(remoteRequestEnvelope{
		RequestID:      requestID,
		Capability:     capability,
		SchemaVersion:  domain.SchemaVersionV1,
		ProjectContext: projectCtx,
		Payload:        payload,
	})
	if err != nil {
		return domain.CapabilityResult{}, fmt.Errorf("marshal capability %s request: %w", capability, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(reqBody))
	if err != nil {
		return domain.CapabilityResult{}, fmt.Errorf("%w: build request for %s: %v", domain.ErrRemoteUnavailable, capability, err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("X-Request-ID", requestID)
	httpReq.Header.Set("X-Schema-Version", domain.SchemaVersionV1)

	resp, body, err := c.httpClient.DoLimited(httpReq)
	if err != nil {
		if errors.Is(err, netguard.ErrBodyTooLarge) {
			return domain.CapabilityResult{}, fmt.Errorf("%w: capability %s: %w", domain.ErrInvalidResponse, capability, err)
		}
		return domain.CapabilityResult{}, fmt.Errorf("%w: capability %s: %w", domain.ErrRemoteUnavailable, capability, err)
	}

	if err := mapHTTPStatusError(capability, resp.StatusCode); err != nil {
		return domain.CapabilityResult{}, err
	}

	var env remoteResponseEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return domain.CapabilityResult{}, fmt.Errorf("%w: capability %s malformed JSON: %v", domain.ErrInvalidResponse, capability, err)
	}

	if !isJSONNull(env.Error) {
		return domain.CapabilityResult{}, fmt.Errorf("%w: capability %s returned error: %s", domain.ErrInvalidResponse, capability, formatRemoteError(env.Error))
	}
	if env.Status != domain.StatusOK {
		return domain.CapabilityResult{}, fmt.Errorf("%w: capability %s returned unexpected status %q", domain.ErrInvalidResponse, capability, env.Status)
	}
	if env.SchemaVersion != "" && env.SchemaVersion != domain.SchemaVersionV1 {
		return domain.CapabilityResult{}, fmt.Errorf("%w: capability %s returned unsupported schema_version %q", domain.ErrInvalidResponse, capability, env.SchemaVersion)
	}

	schemaVersion := env.SchemaVersion
	if schemaVersion == "" {
		schemaVersion = domain.SchemaVersionV1
	}

	meta := env.Meta
	meta.Degraded = false

	return domain.CapabilityResult{
		Status:        env.Status,
		Capability:    capability,
		SchemaVersion: schemaVersion,
		Result:        env.Result,
		Meta:          meta,
	}, nil
}

func resolveCapabilityURL(baseURL, endpointOverride, capability string) (string, error) {
	base := strings.TrimSpace(baseURL)
	override := strings.TrimSpace(endpointOverride)

	var target string
	if override != "" {
		u, err := url.Parse(override)
		if err != nil {
			return "", fmt.Errorf("invalid endpoint %q: %w", override, err)
		}
		if u.Scheme != "" {
			target = override
		} else {
			if u.Host != "" {
				return "", fmt.Errorf("scheme-relative endpoint %q is not allowed", override)
			}
			if base == "" {
				return "", fmt.Errorf("relative endpoint %q requires base_url", override)
			}
			target = strings.TrimRight(base, "/") + "/" + strings.TrimLeft(override, "/")
		}
	} else {
		if base == "" {
			return "", fmt.Errorf("capability %s requires base_url or slot endpoint", capability)
		}
		target = strings.TrimRight(base, "/") + "/v1/capabilities/" + url.PathEscape(capability)
	}

	parsed, err := url.Parse(target)
	if err != nil {
		return "", fmt.Errorf("invalid capability URL for %s: %w", capability, err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("capability %s URL must use http or https with a non-empty host", capability)
	}
	return target, nil
}

func mapHTTPStatusError(capability string, statusCode int) error {
	switch statusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: capability %s returned HTTP %d", domain.ErrRemoteAuth, capability, statusCode)
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		return fmt.Errorf("%w: capability %s returned HTTP %d", domain.ErrRemoteQuota, capability, statusCode)
	case http.StatusRequestTimeout:
		return fmt.Errorf("%w: capability %s returned HTTP %d", domain.ErrRemoteUnavailable, capability, statusCode)
	default:
		if statusCode >= 500 && statusCode <= 599 {
			return fmt.Errorf("%w: capability %s returned HTTP %d", domain.ErrRemoteUnavailable, capability, statusCode)
		}
		return fmt.Errorf("%w: capability %s returned unexpected HTTP %d", domain.ErrInvalidResponse, capability, statusCode)
	}
}

func decodeCapabilityResult[T any](capability string, raw json.RawMessage) (T, error) {
	var out T
	if isJSONNull(raw) {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("%w: capability %s invalid result payload: %v", domain.ErrInvalidResponse, capability, err)
	}
	return out, nil
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func formatRemoteError(raw json.RawMessage) string {
	var detail remoteErrorDetail
	if err := json.Unmarshal(raw, &detail); err == nil && (detail.Code != "" || detail.Message != "") {
		if detail.Code != "" && detail.Message != "" {
			return detail.Code + ": " + detail.Message
		}
		if detail.Code != "" {
			return detail.Code
		}
		return detail.Message
	}
	const maxLen = 256
	s := strings.TrimSpace(string(raw))
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
