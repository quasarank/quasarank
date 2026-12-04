package httpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	externalUpstreamWriteDeadline = 65 * time.Second
	defaultBudgetSummaryLimit     = 25
	maxBudgetSummaryLimit         = 200
)

type externalCheckRequest struct {
	Provider string `json:"provider"`
}

type externalCheckResponse struct {
	Checks []external.ConnectivityCheckResult `json:"checks"`
}

func collectExternalSecrets(cfg config.Config) []string {
	seen := make(map[string]struct{}, 18)
	secrets := make([]string, 0, 18)
	add := func(v string) {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return
		}
		for _, candidate := range []string{
			trimmed,
			url.QueryEscape(trimmed),
			url.PathEscape(trimmed),
		} {
			if candidate == "" {
				continue
			}
			if _, ok := seen[candidate]; ok {
				continue
			}
			seen[candidate] = struct{}{}
			secrets = append(secrets, candidate)
		}
	}
	login := strings.TrimSpace(cfg.External.DataForSEO.Login)
	password := strings.TrimSpace(cfg.External.DataForSEO.Password)
	if login != "" && password != "" {
		pair := []byte(login + ":" + password)
		add(base64.StdEncoding.EncodeToString(pair))
		add(base64.RawStdEncoding.EncodeToString(pair))
	}
	add(login)
	add(password)
	add(cfg.External.OpenRouter.APIKey)
	add(cfg.External.GoogleOAuth.ClientSecret)

	slices.SortFunc(secrets, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return secrets
}

func (s *Server) sanitizeExternalText(raw string) string {
	clean := domain.SanitizeNUL(raw)
	if s == nil || clean == "" {
		return clean
	}
	for _, secret := range s.externalSecrets {
		if secret != "" && strings.Contains(clean, secret) {
			clean = strings.ReplaceAll(clean, secret, config.RedactedValue)
		}
	}
	return clean
}

func (s *Server) extendExternalWriteDeadline(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(externalUpstreamWriteDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		if s.logger != nil {
			s.logger.DebugContext(r.Context(), "extend external write deadline failed",
				slog.String("path", redactedRequestPath(r)),
				slog.String("err", s.sanitizeExternalText(err.Error())),
			)
		}
	}
}

// writeExternalDomainError writes a domain error JSON envelope while preserving sanitized,
// secret-free diagnostic text for known external upstream >=500 sentinels (501/502/503)
// and masking unexpected 500 internal failures.
func (s *Server) writeExternalDomainError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := domain.ErrorStatusAndCode(err)
	if status >= http.StatusInternalServerError {
		if s.logger != nil {
			s.logger.ErrorContext(r.Context(), "external http handler error",
				slog.String("method", r.Method),
				slog.String("path", redactedRequestPath(r)),
				slog.String("code", code),
				slog.String("err", s.sanitizeExternalText(err.Error())),
			)
		}
		if errors.Is(err, domain.ErrExternalUnsupportedEndpoint) ||
			errors.Is(err, domain.ErrExternalAuth) ||
			errors.Is(err, domain.ErrExternalUnavailable) {
			msg := strings.TrimSpace(s.sanitizeExternalText(domain.UserMessage(err)))
			if msg == "" {
				msg = "external provider request failed"
			}
			writeJSONErrorWithCode(w, status, code, msg)
			return
		}
		writeJSONErrorWithCode(w, status, code, "internal server error")
		return
	}
	writeJSONErrorWithCode(w, status, code, s.sanitizeExternalText(domain.UserMessage(err)))
}

func (s *Server) handleGetBudgetSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseOptionalUUIDQuery(w, r, "project_id")
	if !ok {
		return
	}

	provider := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	switch provider {
	case "", "all":
		provider = ""
	case "dataforseo", "openrouter":
	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid provider %q: must be dataforseo or openrouter", provider))
		return
	}

	channel := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("channel")))
	switch channel {
	case "", "all":
		channel = ""
	case "paid", "free":
	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid channel %q: must be paid, free, or all", channel))
		return
	}

	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if !hasLimit {
		limit = defaultBudgetSummaryLimit
	} else if limit < 0 || limit > maxBudgetSummaryLimit {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %d: must be between 0 and %d", limit, maxBudgetSummaryLimit))
		return
	}

	offset, hasOffset, ok := parseOptionalIntQuery(w, r, "offset")
	if !ok {
		return
	}
	if !hasOffset {
		offset = 0
	} else if offset < 0 {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid offset %d: must be >= 0", offset))
		return
	}

	summary, err := s.budgetGuard.Summary(r.Context(), external.BudgetSummaryQuery{
		ProjectID: projectID,
		Provider:  provider,
		Channel:   channel,
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleGetExternalBalance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.extendExternalWriteDeadline(w, r)

	snap, err := s.dataForSEO.FetchUserData(r.Context())
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handlePostExternalCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	var req externalCheckRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = "all"
	}
	switch provider {
	case "all", "dataforseo", "openrouter":
	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid provider %q: must be dataforseo, openrouter, or all", req.Provider))
		return
	}

	s.extendExternalWriteDeadline(w, r)

	checks := make([]external.ConnectivityCheckResult, 0, 2)
	if provider == "all" || provider == "dataforseo" {
		if s.dataForSEO != nil {
			res, err := s.dataForSEO.CheckConnectivity(r.Context())
			if err != nil {
				s.writeExternalDomainError(w, r, err)
				return
			}
			res.Message = s.sanitizeExternalText(res.Message)
			checks = append(checks, res)
		} else {
			checks = append(checks, external.ConnectivityCheckResult{
				Provider:   "dataforseo",
				Configured: false,
				OK:         false,
				Code:       "EXTERNAL_NOT_CONFIGURED",
				Message:    "DataForSEO client is not configured",
				CheckedAt:  time.Now().UTC(),
			})
		}
	}
	if provider == "all" || provider == "openrouter" {
		if s.llmClient != nil {
			res, err := s.llmClient.CheckConnectivity(r.Context())
			if err != nil {
				s.writeExternalDomainError(w, r, err)
				return
			}
			res.Message = s.sanitizeExternalText(res.Message)
			checks = append(checks, res)
		} else {
			checks = append(checks, external.ConnectivityCheckResult{
				Provider:   "openrouter",
				Configured: false,
				OK:         false,
				Code:       "EXTERNAL_NOT_CONFIGURED",
				Message:    "OpenRouter client is not configured",
				CheckedAt:  time.Now().UTC(),
			})
		}
	}

	writeJSON(w, http.StatusOK, externalCheckResponse{Checks: checks})
}

func decodeOptionalJSONObject(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	limited := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer limited.Close()

	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return err
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return err
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		writeJSONError(w, http.StatusBadRequest, "request body must be a JSON object")
		return errors.New("request body must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "unexpected trailing JSON content")
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}
