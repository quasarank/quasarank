package gsc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// maxLanguageCodeLen bounds an inspection language code (a BCP-47 tag).
const maxLanguageCodeLen = 35

// InspectRequest is one batch URL Inspection call (Spec 4.4): 1..MaxInspectURLs
// URLs, an optional BCP-47 language code for translated issue text, and a
// cache bypass.
type InspectRequest struct {
	URLs         []string `json:"urls"`
	LanguageCode string   `json:"language_code,omitempty"`
	Refresh      bool     `json:"refresh,omitempty"`
}

// URLInspectionResult holds the Spec 4.4 surfaced fields of one inspected URL.
// The index-status fields come from inspectionResult.indexStatusResult; the
// two verdicts come from the mobile usability and rich results sections.
type URLInspectionResult struct {
	Verdict                string   `json:"verdict"`
	IndexingState          string   `json:"indexingState"`
	CoverageState          string   `json:"coverageState"`
	GoogleCanonical        string   `json:"googleCanonical"`
	UserCanonical          string   `json:"userCanonical"`
	LastCrawlTime          string   `json:"lastCrawlTime"`
	RobotsTxtState         string   `json:"robotsTxtState"`
	PageFetchState         string   `json:"pageFetchState"`
	CrawledAs              string   `json:"crawledAs"`
	Sitemap                []string `json:"sitemap"`
	ReferringURLs          []string `json:"referringUrls"`
	MobileUsabilityVerdict string   `json:"mobileUsabilityVerdict"`
	RichResultsVerdict     string   `json:"richResultsVerdict"`
	InspectionResultLink   string   `json:"inspectionResultLink"`
}

// InspectError is a failure isolated to one URL. Code is the lowercased
// domain error code (for example site_inaccessible); Message is sanitized
// upstream text; HTTPStatus is the upstream status, or 0 for transport failures.
type InspectError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status"`
}

// InspectItem is one URL of a batch: exactly one of Result and Error is set.
type InspectItem struct {
	URL    string               `json:"url"`
	Result *URLInspectionResult `json:"result"`
	Error  *InspectError        `json:"error"`
}

// InspectResult is a batch result. Results follow the request's URL order.
type InspectResult struct {
	SiteURL string        `json:"site_url"`
	Results []InspectItem `json:"results"`
}

// inspectWire is the URL Inspection wire request.
type inspectWire struct {
	SiteURL       string `json:"siteUrl"`
	InspectionURL string `json:"inspectionUrl"`
	LanguageCode  string `json:"languageCode,omitempty"`
}

// inspectResponse is the decoded URL Inspection body.
type inspectResponse struct {
	InspectionResult *struct {
		InspectionResultLink string `json:"inspectionResultLink"`
		IndexStatusResult    struct {
			Verdict         string   `json:"verdict"`
			CoverageState   string   `json:"coverageState"`
			RobotsTxtState  string   `json:"robotsTxtState"`
			IndexingState   string   `json:"indexingState"`
			LastCrawlTime   string   `json:"lastCrawlTime"`
			PageFetchState  string   `json:"pageFetchState"`
			GoogleCanonical string   `json:"googleCanonical"`
			UserCanonical   string   `json:"userCanonical"`
			Sitemap         []string `json:"sitemap"`
			ReferringURLs   []string `json:"referringUrls"`
			CrawledAs       string   `json:"crawledAs"`
		} `json:"indexStatusResult"`
		MobileUsabilityResult struct {
			Verdict string `json:"verdict"`
		} `json:"mobileUsabilityResult"`
		RichResultsResult struct {
			Verdict string `json:"verdict"`
		} `json:"richResultsResult"`
	} `json:"inspectionResult"`
}

// InspectURLs inspects 1..MaxInspectURLs URLs against the project's bound site
// (Spec 4.4). Each URL is served from gsc_inspect for six hours unless
// req.Refresh is set; the rest share one pre-minted access token and fan out
// over at most the configured inspection concurrency.
//
// A 403 without SERVICE_DISABLED, a 400, a 404 and every other per-request
// failure (quota, 5xx, timeout, malformed body) is isolated on its URL as an
// InspectError: it neither aborts siblings nor changes auth_status. Only a
// token-mint failure (domain.ErrRequiresReconnect among others), a 403
// SERVICE_DISABLED (domain.ErrAPIDisabled, marks api_disabled) or a 401
// (domain.ErrRequiresReconnect, marks requires_reconnect) fails the batch,
// cancelling the requests still in flight. An empty or oversized batch, a blank
// URL or an invalid language code is domain.ErrValidation; no connection is
// domain.ErrNotConnected and no bound site is domain.ErrPropertyNotSelected.
func (s *Service) InspectURLs(ctx context.Context, projectID uuid.UUID, req InspectRequest) (InspectResult, error) {
	urls, lang, err := normalizeInspectRequest(req)
	if err != nil {
		return InspectResult{}, err
	}
	b, err := s.boundSite(ctx, projectID)
	if err != nil {
		return InspectResult{}, err
	}

	items := make([]InspectItem, len(urls))
	keys := make([]string, len(urls))
	var pending []int
	for i, u := range urls {
		items[i].URL = u
		keys[i] = inspectCacheKey(b, u, lang)
		if !req.Refresh {
			var cached URLInspectionResult
			if s.cacheGet(ctx, NamespaceInspect, keys[i], &cached) {
				items[i].Result = &cached
				continue
			}
		}
		pending = append(pending, i)
	}
	if len(pending) > 0 {
		if err := s.inspectPending(ctx, b, lang, items, keys, pending); err != nil {
			return InspectResult{}, err
		}
	}
	return InspectResult{SiteURL: b.siteURL, Results: items}, nil
}

// inspectPending mints one token and inspects items[pending] concurrently,
// filling each item's Result or Error. It returns the batch-aborting error, or
// the caller's context error.
func (s *Service) inspectPending(ctx context.Context, b binding, lang string, items []InspectItem, keys []string, pending []int) error {
	token, err := s.google.GetAccessToken(ctx, google.ProviderGSC, b.projectID)
	if err != nil {
		// GetAccessToken already recorded any grant failure.
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.inspectConcurrency)
	var succeeded atomic.Bool
	for _, i := range pending {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			res, itemErr, abort := s.inspectOne(gctx, b, items[i].URL, lang, token)
			switch {
			case abort != nil:
				return abort
			case itemErr != nil:
				items[i].Error = itemErr
			default:
				items[i].Result = res
				succeeded.Store(true)
				s.cacheSet(gctx, NamespaceInspect, keys[i], inspectCacheTTL, res)
			}
			return nil
		})
	}
	werr := g.Wait()
	if werr != nil && abortsInspection(werr) {
		google.RecordOutcomeBestEffort(ctx, s.google, s.logger, google.ProviderGSC, b.projectID, werr)
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if werr != nil {
		return werr
	}
	if succeeded.Load() {
		// A success clears a stale api_disabled (D10).
		google.RecordOutcomeBestEffort(ctx, s.google, s.logger, google.ProviderGSC, b.projectID, nil)
	}
	return nil
}

// inspectOne sends one URL Inspection request. It returns the result, or an
// isolated per-URL error, or the error that aborts the batch (a 401, a 403
// SERVICE_DISABLED, or a cancellation of ctx).
func (s *Service) inspectOne(ctx context.Context, b binding, target, lang, token string) (*URLInspectionResult, *InspectError, error) {
	payload, err := json.Marshal(inspectWire{SiteURL: b.siteURL, InspectionURL: target, LanguageCode: lang})
	if err != nil {
		return nil, nil, fmt.Errorf("gsc: encode url inspection request: %w", err)
	}
	endpoint := s.endpoints.InspectionBaseURL + "/urlInspection/index:inspect"
	status, header, body, err := google.DoJSON(ctx, s.http, s.endpoints.Timeout, http.MethodPost, endpoint, payload, token)
	resp := apiResponse{status: status, header: header, body: body}
	if err == nil {
		err = google.ClassifyAPIResponse(resp.status, resp.header, resp.body, google.ResourceGSCSite, s.now())
	}
	if err == nil {
		var res *URLInspectionResult
		if res, err = decodeInspection(resp); err == nil {
			return res, nil, nil
		}
	}
	err = google.WithAPIName(err, searchConsoleAPI)
	if cerr := ctx.Err(); cerr != nil {
		return nil, nil, cerr
	}
	if abortsInspection(err) {
		return nil, nil, err
	}
	return nil, inspectError(err), nil
}

// abortsInspection reports whether an inspection failure aborts the batch:
// a 403 SERVICE_DISABLED or a 401 invalid access token (Spec 4.4).
func abortsInspection(err error) bool {
	if errors.Is(err, domain.ErrAPIDisabled) {
		return true
	}
	var apiErr *google.APIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusUnauthorized
}

// inspectError converts an isolated failure into its InspectError.
func inspectError(err error) *InspectError {
	_, code := domain.ErrorStatusAndCode(err)
	out := &InspectError{Code: strings.ToLower(code), Message: domain.UserMessage(err)}
	var apiErr *google.APIError
	if errors.As(err, &apiErr) {
		out.HTTPStatus = apiErr.HTTPStatus
	}
	return out
}

// decodeInspection validates a 2xx URL Inspection body: invalid JSON or a body
// without inspectionResult is domain.ErrMalformedResponse.
func decodeInspection(resp apiResponse) (*URLInspectionResult, error) {
	var decoded inspectResponse
	if err := json.Unmarshal(resp.body, &decoded); err != nil {
		return nil, google.MalformedResponse(google.ResourceGSCSite, resp.status, "url inspection response is not valid JSON")
	}
	r := decoded.InspectionResult
	if r == nil {
		return nil, google.MalformedResponse(google.ResourceGSCSite, resp.status, "url inspection response lacks inspectionResult")
	}
	idx := r.IndexStatusResult
	return &URLInspectionResult{
		Verdict:                domain.SanitizeNUL(idx.Verdict),
		IndexingState:          domain.SanitizeNUL(idx.IndexingState),
		CoverageState:          domain.SanitizeNUL(idx.CoverageState),
		GoogleCanonical:        domain.SanitizeNUL(idx.GoogleCanonical),
		UserCanonical:          domain.SanitizeNUL(idx.UserCanonical),
		LastCrawlTime:          domain.SanitizeNUL(idx.LastCrawlTime),
		RobotsTxtState:         domain.SanitizeNUL(idx.RobotsTxtState),
		PageFetchState:         domain.SanitizeNUL(idx.PageFetchState),
		CrawledAs:              domain.SanitizeNUL(idx.CrawledAs),
		Sitemap:                cleanList(idx.Sitemap),
		ReferringURLs:          cleanList(idx.ReferringURLs),
		MobileUsabilityVerdict: domain.SanitizeNUL(r.MobileUsabilityResult.Verdict),
		RichResultsVerdict:     domain.SanitizeNUL(r.RichResultsResult.Verdict),
		InspectionResultLink:   domain.SanitizeNUL(r.InspectionResultLink),
	}, nil
}

// cleanList NUL-strips each entry and returns a non-nil slice.
func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, domain.SanitizeNUL(v))
	}
	return out
}

// normalizeInspectRequest trims each URL and the language code and validates
// the batch bounds (Spec 4.4).
func normalizeInspectRequest(req InspectRequest) ([]string, string, error) {
	if len(req.URLs) == 0 || len(req.URLs) > MaxInspectURLs {
		return nil, "", invalid("urls must hold 1 to %d URLs", MaxInspectURLs)
	}
	urls := make([]string, len(req.URLs))
	for i, raw := range req.URLs {
		u := strings.TrimSpace(domain.SanitizeNUL(raw))
		if u == "" {
			return nil, "", invalid("urls[%d] is blank", i)
		}
		urls[i] = u
	}
	lang := strings.TrimSpace(domain.SanitizeNUL(req.LanguageCode))
	if !validLanguageCode(lang) {
		return nil, "", invalid("language_code must be a BCP-47 tag such as en-US")
	}
	return urls, lang, nil
}

// validLanguageCode accepts an empty code or a BCP-47-shaped tag: ASCII
// letters, digits and hyphens, starting with a letter, at most 35 bytes.
func validLanguageCode(lang string) bool {
	if lang == "" {
		return true
	}
	if len(lang) > maxLanguageCodeLen {
		return false
	}
	for i, c := range lang {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// inspectCacheKey is the gsc_inspect key of one URL and language (Spec 4.6):
// v1:project:{p}:conn:{id}:v:{nano}:site:{site}:url:{url}:lang:{lang}.
func inspectCacheKey(b binding, target, lang string) string {
	return versionedPrefix(b) + ":url:" + target + ":lang:" + lang
}
