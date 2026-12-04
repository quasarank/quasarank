package ga4

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// PropertyIDPattern is the only accepted GA4 property resource name. Every
// property ID is checked against it before it is placed in a request path,
// because the client does not escape paths.
var PropertyIDPattern = regexp.MustCompile("^properties/[0-9]+$")

// Bind-time fallbacks (Spec 20 3.1) for properties Google returns without a
// time zone or currency.
const (
	defaultPropertyTimeZone = "UTC"
	defaultCurrencyCode     = "USD"
)

// Property is one GA4 property the connected account can read. The cached list
// never sets IsSelected; it is computed per read against the current binding.
type Property struct {
	PropertyID         string `json:"property_id"`
	DisplayName        string `json:"display_name"`
	AccountDisplayName string `json:"account_display_name"`
	IsSelected         bool   `json:"is_selected"`
}

// PropertyList is the ListProperties result.
type PropertyList struct {
	Properties []Property `json:"properties"`
	Cached     bool       `json:"cached"`
}

// BoundProperty is the property a BindProperty call stored.
type BoundProperty struct {
	PropertyID           string `json:"property_id"`
	PropertyDisplayName  string `json:"property_display_name"`
	PropertyTimeZone     string `json:"property_time_zone"`
	PropertyCurrencyCode string `json:"property_currency_code"`
}

// accountSummariesPage is one decoded GET /accountSummaries page.
type accountSummariesPage struct {
	AccountSummaries []struct {
		DisplayName       string `json:"displayName"`
		PropertySummaries []struct {
			Property    string `json:"property"`
			DisplayName string `json:"displayName"`
		} `json:"propertySummaries"`
	} `json:"accountSummaries"`
	NextPageToken string `json:"nextPageToken"`
}

// propertyResource is the decoded GET /{propertyId} body.
type propertyResource struct {
	Name         string `json:"name"`
	DisplayName  string `json:"displayName"`
	TimeZone     string `json:"timeZone"`
	CurrencyCode string `json:"currencyCode"`
}

// ListProperties lists the GA4 properties of the project's connected Google
// account (Spec 20 3.1). The raw list is cached for PropertiesTTL under the
// fixed ga4_properties key of the project and account; refresh bypasses and
// rewrites it. IsSelected marks the item equal to the bound property. Every
// accountSummaries page of one fetch shares a single upstreamBudget. No GA4
// row returns domain.ErrNotConnected before any upstream call.
func (s *Service) ListProperties(ctx context.Context, projectID uuid.UUID, refresh bool) (PropertyList, error) {
	conn, err := s.connection(ctx, projectID)
	if err != nil {
		return PropertyList{}, err
	}
	key := google.GA4PropertiesCacheKey(projectID, conn.GoogleAccountID)
	var props []Property
	cached := !refresh && s.cacheGet(ctx, google.GA4PropertiesCacheNamespace, key, &props)
	if !cached {
		if props, err = s.fetchPropertiesBudgeted(ctx, conn); err != nil {
			return PropertyList{}, err
		}
		s.cacheSet(ctx, google.GA4PropertiesCacheNamespace, key, PropertiesTTL, props)
	}
	selected := ""
	if conn.PropertyID != nil {
		selected = *conn.PropertyID
	}
	out := PropertyList{Properties: make([]Property, len(props)), Cached: cached}
	for i, p := range props {
		p.IsSelected = selected != "" && p.PropertyID == selected
		out.Properties[i] = p
	}
	return out, nil
}

// fetchPropertiesBudgeted runs fetchProperties under one upstreamBudget, so
// every accountSummaries page shares the budget behind the route's write
// deadline instead of taking a fresh per-call timeout.
func (s *Service) fetchPropertiesBudgeted(ctx context.Context, conn google.Connection) ([]Property, error) {
	budgetCtx, cancel := s.upstreamBudget(ctx)
	defer cancel()
	return s.fetchProperties(budgetCtx, conn)
}

// fetchProperties pages through accountSummaries with pageSize AdminPageSize,
// following nextPageToken for at most MaxAdminPages pages. A token still
// present after the last allowed page, a repeated token, or a summary whose
// property fails PropertyIDPattern is ErrMalformedResponse. Display names are
// NUL-stripped.
func (s *Service) fetchProperties(ctx context.Context, conn google.Connection) ([]Property, error) {
	props := make([]Property, 0)
	seen := make(map[string]bool)
	token := ""
	for page := 0; ; page++ {
		if page == MaxAdminPages {
			return nil, adminMalformed(fmt.Sprintf("accountSummaries still paginating after %d pages", MaxAdminPages))
		}
		q := url.Values{"pageSize": {strconv.Itoa(AdminPageSize)}}
		if token != "" {
			q.Set("pageToken", token)
		}
		var resp accountSummariesPage
		if err := s.client.getJSON(ctx, conn, APIAdmin, s.client.endpoints.AdminV1Beta, "accountSummaries", q, &resp); err != nil {
			return nil, err
		}
		for _, account := range resp.AccountSummaries {
			for _, ps := range account.PropertySummaries {
				if !PropertyIDPattern.MatchString(ps.Property) {
					return nil, adminMalformed("accountSummaries entry has an invalid property name")
				}
				props = append(props, Property{
					PropertyID:         ps.Property,
					DisplayName:        domain.SanitizeNUL(ps.DisplayName),
					AccountDisplayName: domain.SanitizeNUL(account.DisplayName),
				})
			}
		}
		if resp.NextPageToken == "" {
			return props, nil
		}
		if seen[resp.NextPageToken] {
			return nil, adminMalformed("accountSummaries repeated a nextPageToken")
		}
		seen[resp.NextPageToken] = true
		token = resp.NextPageToken
	}
}

// BindProperty binds propertyID to the project's GA4 connection (Spec 20 2.1,
// 3.1). In order it: validates propertyID against PropertyIDPattern
// (domain.ErrValidation, before any lookup or call); requires it in a fresh
// accountSummaries listing, bypassing the cache (domain.ErrNotFound if
// absent); reads GET /{propertyId} for the authoritative display name, time
// zone and currency; validates and sanitizes them; stores all four columns in
// one Repo.BindGA4Property call, which bumps updated_at and so invalidates the
// versioned report caches; and deletes the fixed ga4_properties key and the
// old and new ga4_health keys. A blank display name, a property name that
// differs from propertyID, or a "Local" or unloadable time zone is
// ErrMalformedResponse; an empty time zone binds as UTC and an empty currency
// as USD. No GA4 row returns domain.ErrNotConnected. The listing and the
// property read share one upstreamBudget; the write and the cache deletes run
// on ctx.
func (s *Service) BindProperty(ctx context.Context, projectID uuid.UUID, propertyID string) (BoundProperty, error) {
	if !PropertyIDPattern.MatchString(propertyID) {
		return BoundProperty{}, fmt.Errorf("%w: property_id must match %s", domain.ErrValidation, PropertyIDPattern.String())
	}
	conn, err := s.connection(ctx, projectID)
	if err != nil {
		return BoundProperty{}, err
	}

	res, err := s.readBindTarget(ctx, conn, propertyID)
	if err != nil {
		return BoundProperty{}, err
	}
	binding, err := propertyBinding(propertyID, res)
	if err != nil {
		return BoundProperty{}, err
	}
	binding.Now = s.now()

	if _, err := s.repo.BindGA4Property(ctx, projectID, binding); err != nil {
		return BoundProperty{}, notConnected(err)
	}

	s.cacheDelete(ctx, google.GA4PropertiesCacheNamespace, google.GA4PropertiesCacheKey(projectID, conn.GoogleAccountID))
	if conn.PropertyID != nil && *conn.PropertyID != "" && *conn.PropertyID != propertyID {
		s.cacheDelete(ctx, google.GA4HealthCacheNamespace, google.GA4HealthCacheKey(projectID, *conn.PropertyID))
	}
	s.cacheDelete(ctx, google.GA4HealthCacheNamespace, google.GA4HealthCacheKey(projectID, propertyID))

	return BoundProperty{
		PropertyID:           binding.PropertyID,
		PropertyDisplayName:  binding.DisplayName,
		PropertyTimeZone:     binding.TimeZone,
		PropertyCurrencyCode: binding.CurrencyCode,
	}, nil
}

// readBindTarget makes the upstream half of BindProperty under one
// upstreamBudget: it requires propertyID in a fresh accountSummaries listing
// (domain.ErrNotFound if absent) and reads GET /{propertyId}. The binding
// write and cache deletes stay on the caller's context, so an expired budget
// can never fail or interrupt them.
func (s *Service) readBindTarget(ctx context.Context, conn google.Connection, propertyID string) (propertyResource, error) {
	budgetCtx, cancel := s.upstreamBudget(ctx)
	defer cancel()

	props, err := s.fetchProperties(budgetCtx, conn)
	if err != nil {
		return propertyResource{}, err
	}
	listed := false
	for _, p := range props {
		if p.PropertyID == propertyID {
			listed = true
			break
		}
	}
	if !listed {
		return propertyResource{}, fmt.Errorf("%w: property is not in the connected account's GA4 account summaries", domain.ErrNotFound)
	}

	var res propertyResource
	if err := s.client.getJSON(budgetCtx, conn, APIAdmin, s.client.endpoints.AdminV1Beta, propertyID, nil, &res); err != nil {
		return propertyResource{}, err
	}
	return res, nil
}

// propertyBinding validates and sanitizes a GET /{propertyId} body into the
// four bound columns (Now is left for the caller).
func propertyBinding(propertyID string, res propertyResource) (google.GA4PropertyBinding, error) {
	if name := strings.TrimSpace(domain.SanitizeNUL(res.Name)); name != "" && name != propertyID {
		return google.GA4PropertyBinding{}, adminMalformed("property name does not match the requested property")
	}
	displayName := strings.TrimSpace(domain.SanitizeNUL(res.DisplayName))
	if displayName == "" {
		return google.GA4PropertyBinding{}, adminMalformed("property has a blank displayName")
	}
	timeZone := strings.TrimSpace(domain.SanitizeNUL(res.TimeZone))
	switch {
	case timeZone == "":
		timeZone = defaultPropertyTimeZone
	case timeZone == "Local":
		return google.GA4PropertyBinding{}, adminMalformed("property timeZone is not an IANA zone")
	default:
		if _, err := time.LoadLocation(timeZone); err != nil {
			return google.GA4PropertyBinding{}, adminMalformed("property timeZone is not an IANA zone")
		}
	}
	currency := strings.TrimSpace(domain.SanitizeNUL(res.CurrencyCode))
	if currency == "" {
		currency = defaultCurrencyCode
	}
	return google.GA4PropertyBinding{
		PropertyID:   propertyID,
		DisplayName:  displayName,
		TimeZone:     timeZone,
		CurrencyCode: currency,
	}, nil
}

// adminMalformed is the ErrMalformedResponse for a 2xx Admin API body that
// fails validation. msg is caller text and never carries upstream bytes.
func adminMalformed(msg string) error {
	return google.WithAPIName(google.MalformedResponse(APIAdmin.resource(), http.StatusOK, msg), string(APIAdmin))
}
