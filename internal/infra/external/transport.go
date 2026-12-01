package external

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

const (
	// DefaultDataForSEOBaseURL is the default public DataForSEO v3 API root.
	DefaultDataForSEOBaseURL = "https://api.dataforseo.com"
	// DefaultSandboxBaseURL is the default public DataForSEO free sandbox API root.
	DefaultSandboxBaseURL = "https://sandbox.dataforseo.com"

	// MaxGeneralResponseBytes caps compressed HTTP response bytes for general endpoints (16 MiB).
	MaxGeneralResponseBytes int64 = 16 << 20
	// MaxLargeResponseBytes caps compressed HTTP response bytes for Lighthouse and location catalogs (32 MiB).
	MaxLargeResponseBytes int64 = 32 << 20
	// MaxInflatedResponseBytes caps gzip-inflated response bytes to defeat zip bombs (64 MiB).
	MaxInflatedResponseBytes int64 = 64 << 20
)

type resolvedTransport struct {
	Provider       string // "dataforseo"
	TargetURL      string // Resolved DataForSEO request URL
	NormalizedPath string // Original /v3/... path (without query) for ledger & error reporting
	AuthHeader     string // Basic auth header
	Login          string // Plain login for masked display (never logged)
}

func splitPathAndQuery(raw string) (cleanPath, rawQuery string) {
	if idx := strings.IndexByte(raw, '?'); idx >= 0 {
		return raw[:idx], raw[idx+1:]
	}
	return raw, ""
}

// resolveDataForSEOTransport enforces direct DataForSEO credential validation,
// partial credential rejection, plain-login validation, and /v3/ path normalization.
func resolveDataForSEOTransport(settings RuntimeSettings, path string) (resolvedTransport, error) {
	login := strings.TrimSpace(settings.DataForSEOLogin)
	password := strings.TrimSpace(settings.DataForSEOPassword)

	// Partial direct configuration is rejected fail-closed with zero outbound traffic.
	if (login != "") != (password != "") {
		return resolvedTransport{}, fmt.Errorf(
			"%w: both QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD are required",
			domain.ErrExternalNotConfigured,
		)
	}
	if login == "" && password == "" {
		return resolvedTransport{}, fmt.Errorf(
			"%w: QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD are not configured",
			domain.ErrExternalNotConfigured,
		)
	}

	effectiveDFSBase := strings.TrimRight(strings.TrimSpace(settings.DataForSEOBaseURL), "/")
	if effectiveDFSBase == "" {
		effectiveDFSBase = DefaultDataForSEOBaseURL
	}

	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return resolvedTransport{}, fmt.Errorf("%w: DataForSEO request path is required", domain.ErrValidation)
	}

	if err := ValidateDataForSEOLogin(login); err != nil {
		return resolvedTransport{}, err
	}

	var targetURL, normPath string
	if strings.HasPrefix(trimmedPath, "http://") || strings.HasPrefix(trimmedPath, "https://") {
		parsed, err := url.Parse(trimmedPath)
		if err != nil || parsed.Host == "" {
			return resolvedTransport{}, fmt.Errorf("%w: invalid DataForSEO target URL", domain.ErrValidation)
		}
		if !strings.HasPrefix(parsed.Path, "/v3/") || len(parsed.Path) <= len("/v3/") {
			return resolvedTransport{}, fmt.Errorf("%w: DataForSEO path must begin with /v3/", domain.ErrValidation)
		}
		targetURL = parsed.String()
		normPath = parsed.Path
	} else {
		relPath, _ := splitPathAndQuery(trimmedPath)
		if !strings.HasPrefix(relPath, "/v3/") || len(relPath) <= len("/v3/") {
			return resolvedTransport{}, fmt.Errorf("%w: DataForSEO path must begin with /v3/", domain.ErrValidation)
		}
		targetURL = effectiveDFSBase + trimmedPath
		normPath = relPath
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(login + ":" + password))
	return resolvedTransport{
		Provider:       "dataforseo",
		TargetURL:      targetURL,
		NormalizedPath: domain.SanitizeNUL(normPath),
		AuthHeader:     "Basic " + encoded,
		Login:          login,
	}, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s)
	end := maxBytes
	for end > 0 && !utf8.Valid(b[:end]) {
		end--
	}
	return string(b[:end])
}

// scrubExternalSecrets removes raw, URL-encoded, and Base64-encoded configured external
// credentials from upstream error strings, replacing longer variants first so overlapping
// substrings cannot leave partial tails behind.
func scrubExternalSecrets(raw string, settings RuntimeSettings) string {
	clean := domain.SanitizeNUL(raw)
	if clean == "" {
		return clean
	}

	seen := make(map[string]struct{}, 15)
	secrets := make([]string, 0, 15)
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

	login := strings.TrimSpace(settings.DataForSEOLogin)
	password := strings.TrimSpace(settings.DataForSEOPassword)
	if login != "" && password != "" {
		pair := []byte(login + ":" + password)
		add(base64.StdEncoding.EncodeToString(pair))
		add(base64.RawStdEncoding.EncodeToString(pair))
	}
	add(login)
	add(password)
	add(settings.OpenRouterAPIKey)

	slices.SortFunc(secrets, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})

	for _, secret := range secrets {
		if secret != "" && strings.Contains(clean, secret) {
			clean = strings.ReplaceAll(clean, secret, config.RedactedValue)
		}
	}
	return clean
}

// inflateResponseBody checks the gzip magic bytes (0x1f 0x8b) regardless of Content-Encoding
// and inflates through an io.LimitReader capped at MaxInflatedResponseBytes (64 MiB).
func inflateResponseBody(raw []byte) ([]byte, error) {
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		return raw, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip response header: %v", domain.ErrInvalidResponse, err)
	}
	defer func() { _ = gz.Close() }()

	inflated, err := io.ReadAll(io.LimitReader(gz, MaxInflatedResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to inflate gzip response: %v", domain.ErrInvalidResponse, err)
	}
	if int64(len(inflated)) > MaxInflatedResponseBytes {
		return nil, fmt.Errorf("%w: inflated gzip response exceeded %d bytes", domain.ErrInvalidResponse, MaxInflatedResponseBytes)
	}
	return inflated, nil
}

// readResponseBodyOnce executes req through netguard.Client.DoLimited so resp.Body is
// fully buffered and closed in one pass, then inflates gzip payloads via magic-byte detection.
func readResponseBodyOnce(client *netguard.Client, req *http.Request) (*http.Response, []byte, error) {
	resp, raw, err := client.DoLimited(req)
	if err != nil {
		if errors.Is(err, netguard.ErrBodyTooLarge) {
			return resp, nil, fmt.Errorf("%w: response body exceeded compressed byte limit: %v", domain.ErrInvalidResponse, err)
		}
		return resp, nil, err
	}
	body, inflateErr := inflateResponseBody(raw)
	if inflateErr != nil {
		return resp, nil, inflateErr
	}
	return resp, body, nil
}
