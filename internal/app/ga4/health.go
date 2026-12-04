package ga4

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// HealthConcurrency caps the measurement_health Admin API requests in flight
// at once (Spec 20 3.2 guard 4).
const HealthConcurrency = 5

// dataStreamNamePattern is the only accepted data stream resource name. Every
// stream name is checked against it, and against the bound property, before
// it is placed in a request path, because the client does not escape paths.
var dataStreamNamePattern = regexp.MustCompile("^properties/[0-9]+/dataStreams/[0-9]+$")

// webDataStreamType is the Admin API type of a web data stream; every other
// type is an app stream.
const webDataStreamType = "WEB_DATA_STREAM"

// Decoded Admin API list pages and resources.
type (
	keyEventsPage struct {
		KeyEvents []struct {
			EventName string `json:"eventName"`
		} `json:"keyEvents"`
		NextPageToken string `json:"nextPageToken"`
	}
	rawCustomDefinition struct {
		ParameterName string `json:"parameterName"`
		DisplayName   string `json:"displayName"`
		Scope         string `json:"scope"`
	}
	customDimensionsPage struct {
		CustomDimensions []rawCustomDefinition `json:"customDimensions"`
		NextPageToken    string                `json:"nextPageToken"`
	}
	customMetricsPage struct {
		CustomMetrics []rawCustomDefinition `json:"customMetrics"`
		NextPageToken string                `json:"nextPageToken"`
	}
	dataStreamsPage struct {
		DataStreams []struct {
			Name          string `json:"name"`
			Type          string `json:"type"`
			DisplayName   string `json:"displayName"`
			WebStreamData *struct {
				DefaultURI string `json:"defaultUri"`
			} `json:"webStreamData"`
		} `json:"dataStreams"`
		NextPageToken string `json:"nextPageToken"`
	}
	enhancedMeasurementSettings struct {
		StreamEnabled     bool `json:"streamEnabled"`
		SiteSearchEnabled bool `json:"siteSearchEnabled"`
	}
)

// runHealth serves the measurement_health report from the fixed ga4_health key
// of the project and property, or fetches and caches it for HealthTTL.
// refresh bypasses and rewrites the entry. BindProperty and the Google
// connection service delete the key on rebind, connect and disconnect.
func (s *Service) runHealth(ctx context.Context, conn google.Connection, propertyID string, refresh bool) (HealthReport, error) {
	key := google.GA4HealthCacheKey(conn.ProjectID, propertyID)
	var rep HealthReport
	if !refresh && s.cacheGet(ctx, google.GA4HealthCacheNamespace, key, &rep) {
		return rep, nil
	}
	budgetCtx, cancel := s.upstreamBudget(ctx)
	rep, err := s.fetchHealth(budgetCtx, conn, propertyID)
	cancel()
	if err != nil {
		return HealthReport{}, err
	}
	s.cacheSet(ctx, google.GA4HealthCacheNamespace, key, HealthTTL, rep)
	return rep, nil
}

// fetchHealth reads the property's measurement configuration from the Admin
// API under the caller's upstreamBudget: key events, custom dimensions and
// custom metrics (v1beta), data streams (v1alpha), then the enhanced
// measurement settings of every web stream (v1alpha). Lists follow
// nextPageToken for at most MaxAdminPages pages. All requests share one
// semaphore, so at most HealthConcurrency are in flight; the first failure
// cancels the rest and is returned. Every stream name is validated before any
// settings request is built.
func (s *Service) fetchHealth(ctx context.Context, conn google.Connection, propertyID string) (HealthReport, error) {
	sem := make(chan struct{}, HealthConcurrency)
	rep := HealthReport{
		Source:            SourceGA4,
		Kind:              KindMeasurementHealth,
		PropertyID:        propertyID,
		WebStreams:        []WebStream{},
		OtherStreams:      []OtherStream{},
		KeyEvents:         []KeyEventDef{},
		CustomDefinitions: CustomDefinitions{Dimensions: []CustomDefinition{}, Metrics: []CustomDefinition{}},
		Warnings:          []string{},
	}
	beta, alpha := s.client.endpoints.AdminV1Beta, s.client.endpoints.AdminV1Alpha

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return s.listAdmin(gctx, conn, sem, beta, propertyID+"/keyEvents", "keyEvents", func(raw json.RawMessage) (string, error) {
			var p keyEventsPage
			if err := decodeAdmin(raw, &p, "keyEvents"); err != nil {
				return "", err
			}
			for _, e := range p.KeyEvents {
				rep.KeyEvents = append(rep.KeyEvents, KeyEventDef{EventName: domain.SanitizeNUL(e.EventName)})
			}
			return p.NextPageToken, nil
		})
	})
	g.Go(func() error {
		return s.listAdmin(gctx, conn, sem, beta, propertyID+"/customDimensions", "customDimensions", func(raw json.RawMessage) (string, error) {
			var p customDimensionsPage
			if err := decodeAdmin(raw, &p, "customDimensions"); err != nil {
				return "", err
			}
			rep.CustomDefinitions.Dimensions = appendCustomDefinitions(rep.CustomDefinitions.Dimensions, p.CustomDimensions)
			return p.NextPageToken, nil
		})
	})
	g.Go(func() error {
		return s.listAdmin(gctx, conn, sem, beta, propertyID+"/customMetrics", "customMetrics", func(raw json.RawMessage) (string, error) {
			var p customMetricsPage
			if err := decodeAdmin(raw, &p, "customMetrics"); err != nil {
				return "", err
			}
			rep.CustomDefinitions.Metrics = appendCustomDefinitions(rep.CustomDefinitions.Metrics, p.CustomMetrics)
			return p.NextPageToken, nil
		})
	})
	g.Go(func() error {
		err := s.listAdmin(gctx, conn, sem, alpha, propertyID+"/dataStreams", "dataStreams", func(raw json.RawMessage) (string, error) {
			var p dataStreamsPage
			if err := decodeAdmin(raw, &p, "dataStreams"); err != nil {
				return "", err
			}
			for _, ds := range p.DataStreams {
				if !dataStreamNamePattern.MatchString(ds.Name) || !strings.HasPrefix(ds.Name, propertyID+"/dataStreams/") {
					return "", adminMalformed("dataStreams entry has an invalid stream name")
				}
				if ds.Type != webDataStreamType {
					rep.OtherStreams = append(rep.OtherStreams, OtherStream{
						Name: ds.Name, DisplayName: domain.SanitizeNUL(ds.DisplayName), Type: domain.SanitizeNUL(ds.Type),
					})
					continue
				}
				ws := WebStream{Name: ds.Name, DisplayName: domain.SanitizeNUL(ds.DisplayName)}
				if ds.WebStreamData != nil {
					ws.DefaultURI = domain.SanitizeNUL(ds.WebStreamData.DefaultURI)
				}
				rep.WebStreams = append(rep.WebStreams, ws)
			}
			return p.NextPageToken, nil
		})
		if err != nil {
			return err
		}
		// Each settings goroutine owns one element of the fully listed slice.
		for i := range rep.WebStreams {
			g.Go(func() error {
				var em enhancedMeasurementSettings
				if err := s.adminGet(gctx, conn, sem, alpha, rep.WebStreams[i].Name+"/enhancedMeasurementSettings", nil, &em); err != nil {
					return err
				}
				rep.WebStreams[i].EnhancedMeasurement = EnhancedMeasurement(em)
				return nil
			})
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		return HealthReport{}, err
	}

	rep.Issues = HealthIssues(rep.WebStreams, rep.KeyEvents)
	rep.Summary = HealthSummary{
		WebStreamCount:       len(rep.WebStreams),
		OtherStreamCount:     len(rep.OtherStreams),
		KeyEventCount:        len(rep.KeyEvents),
		CustomDimensionCount: len(rep.CustomDefinitions.Dimensions),
		CustomMetricCount:    len(rep.CustomDefinitions.Metrics),
		IssueCount:           len(rep.Issues),
	}
	return rep, nil
}

// listAdmin pages through one Admin API list at base/path with pageSize
// AdminPageSize, following nextPageToken for at most MaxAdminPages pages, and
// hands each page body to collect, which returns the page's nextPageToken. A
// token still present after the last allowed page, or a repeated token, is
// ErrMalformedResponse. what names the list in errors.
func (s *Service) listAdmin(ctx context.Context, conn google.Connection, sem chan struct{}, base, path, what string, collect func(json.RawMessage) (string, error)) error {
	seen := make(map[string]bool)
	token := ""
	for page := 0; ; page++ {
		if page == MaxAdminPages {
			return adminMalformed(fmt.Sprintf("%s still paginating after %d pages", what, MaxAdminPages))
		}
		q := url.Values{"pageSize": {strconv.Itoa(AdminPageSize)}}
		if token != "" {
			q.Set("pageToken", token)
		}
		var raw json.RawMessage
		if err := s.adminGet(ctx, conn, sem, base, path, q, &raw); err != nil {
			return err
		}
		next, err := collect(raw)
		if err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		if seen[next] {
			return adminMalformed(what + " repeated a nextPageToken")
		}
		seen[next] = true
		token = next
	}
}

// adminGet runs one Admin API GET while holding a slot of sem. Waiting for a
// slot ends with the budget, classified exactly as a transport timeout.
func (s *Service) adminGet(ctx context.Context, conn google.Connection, sem chan struct{}, base, path string, q url.Values, out any) error {
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return google.WithAPIName(google.ClassifyTransportError(ctx.Err()), string(APIAdmin))
	}
	defer func() { <-sem }()
	return s.client.getJSON(ctx, conn, APIAdmin, base, path, q, out)
}

// decodeAdmin decodes an Admin API page body into out; a body of the wrong
// shape is ErrMalformedResponse.
func decodeAdmin(raw json.RawMessage, out any, what string) error {
	if json.Unmarshal(raw, out) != nil {
		return adminMalformed(what + " body does not match the expected JSON shape")
	}
	return nil
}

func appendCustomDefinitions(dst []CustomDefinition, src []rawCustomDefinition) []CustomDefinition {
	for _, d := range src {
		dst = append(dst, CustomDefinition{
			ParameterName: domain.SanitizeNUL(d.ParameterName),
			DisplayName:   domain.SanitizeNUL(d.DisplayName),
			Scope:         domain.SanitizeNUL(d.Scope),
		})
	}
	return dst
}

// HealthIssues derives the measurement_health issues with universal
// quantifiers over the web streams (Spec 20 3.2 guard 4), in this order:
//   - no_web_stream: there is no web stream;
//   - enhanced_measurement_disabled: every web stream has enhanced
//     measurement off;
//   - site_search_measurement_disabled: no web stream has both enhanced
//     measurement and site search on;
//   - no_key_events_configured: there is no key event.
//
// Every issue is a warning. The result is never nil.
func HealthIssues(web []WebStream, keyEvents []KeyEventDef) []Diagnostic {
	out := []Diagnostic{}
	if len(web) == 0 {
		out = append(out, Diagnostic{
			Code:     DiagNoWebStream,
			Severity: SeverityWarning,
			Message:  "The property has no web data stream, so no website traffic is measured.",
		})
	} else {
		allDisabled, noSiteSearch := true, true
		for _, s := range web {
			em := s.EnhancedMeasurement
			if em.StreamEnabled {
				allDisabled = false
				if em.SiteSearchEnabled {
					noSiteSearch = false
				}
			}
		}
		if allDisabled {
			out = append(out, Diagnostic{
				Code:     DiagEnhancedMeasurementDisabled,
				Severity: SeverityWarning,
				Message:  "Enhanced measurement is off on every web stream, so scrolls, outbound clicks, site search and other interactions are not collected.",
			})
		}
		if noSiteSearch {
			out = append(out, Diagnostic{
				Code:     DiagSiteSearchMeasurementDisabled,
				Severity: SeverityWarning,
				Message:  "No web stream measures site search, so the site_search report cannot show what visitors look for.",
			})
		}
	}
	if len(keyEvents) == 0 {
		out = append(out, Diagnostic{
			Code:     DiagNoKeyEventsConfigured,
			Severity: SeverityWarning,
			Message:  "No key events are configured, so conversions such as demo requests or sign-ups cannot be measured.",
		})
	}
	return out
}
