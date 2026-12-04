package gsc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// PermissionUnverified is the Search Console permission level that cannot be bound.
const PermissionUnverified = "siteUnverifiedUser"

// sitesResponse is the decoded GET /sites body.
type sitesResponse struct {
	SiteEntry []struct {
		SiteURL         string `json:"siteUrl"`
		PermissionLevel string `json:"permissionLevel"`
	} `json:"siteEntry"`
}

// ListSites lists the Search Console sites of the project's connected account
// (Spec 4.1). The list is cached for 15 minutes per project and Google account
// under the fixed gsc_sites key; refresh bypasses and rewrites it. IsSelected
// and SelectedSiteURL reflect the current binding, compared byte for byte. No
// connection returns domain.ErrNotConnected.
func (s *Service) ListSites(ctx context.Context, projectID uuid.UUID, refresh bool) (SitesResult, error) {
	conn, err := s.google.GetConnection(ctx, google.ProviderGSC, projectID)
	if err != nil {
		return SitesResult{}, err
	}
	sites, cached, err := s.sites(ctx, conn, refresh)
	if err != nil {
		return SitesResult{}, err
	}
	out := SitesResult{Sites: make([]Site, len(sites)), Cached: cached}
	if conn.SiteURL != nil && *conn.SiteURL != "" {
		selected := *conn.SiteURL
		out.SelectedSiteURL = &selected
	}
	for i, site := range sites {
		site.IsSelected = out.SelectedSiteURL != nil && site.SiteURL == *out.SelectedSiteURL
		out.Sites[i] = site
	}
	return out, nil
}

// sites returns the account's site list from the gsc_sites cache or, on a miss
// or refresh, from upstream (and caches it). Cached entries carry no selection.
func (s *Service) sites(ctx context.Context, conn google.Connection, refresh bool) ([]Site, bool, error) {
	key := google.GSCSitesCacheKey(conn.ProjectID, conn.GoogleAccountID)
	if !refresh {
		var cached []Site
		if s.cacheGet(ctx, google.GSCSitesCacheNamespace, key, &cached) {
			return cached, true, nil
		}
	}
	var sites []Site
	err := s.call(ctx, conn.ProjectID, http.MethodGet, s.endpoints.WebmastersBaseURL+"/sites", nil, google.ResourceAccount,
		func(resp apiResponse) error {
			var decoded sitesResponse
			if err := json.Unmarshal(resp.body, &decoded); err != nil {
				return google.MalformedResponse(google.ResourceGSCSite, resp.status, "site list is not valid JSON")
			}
			sites = make([]Site, 0, len(decoded.SiteEntry))
			for _, entry := range decoded.SiteEntry {
				if entry.SiteURL == "" {
					return google.MalformedResponse(google.ResourceGSCSite, resp.status, "site list entry lacks siteUrl")
				}
				sites = append(sites, Site{SiteURL: entry.SiteURL, PermissionLevel: entry.PermissionLevel})
			}
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	s.cacheSet(ctx, google.GSCSitesCacheNamespace, key, sitesCacheTTL, sites)
	return sites, false, nil
}

// bindOptions collects BindSite options.
type bindOptions struct {
	expectedAccountID string
}

// BindOption configures BindSite.
type BindOption func(*bindOptions)

// WithExpectedAccountID makes BindSite fail with domain.ErrValidation, before
// any upstream call or write, unless the connection belongs to Google account id.
func WithExpectedAccountID(id string) BindOption {
	return func(o *bindOptions) { o.expectedAccountID = id }
}

// BindSite binds siteURL to the project's Search Console connection (Spec 4.1).
// It always fetches a fresh site list and requires an exact byte-for-byte
// match: an unlisted site is domain.ErrNotFound and a siteUnverifiedUser entry
// is domain.ErrForbidden. The site is stored verbatim, which bumps updated_at
// and so invalidates every versioned GSC cache. A blank site or a mismatched
// expected account id is domain.ErrValidation; no connection is
// domain.ErrNotConnected.
func (s *Service) BindSite(ctx context.Context, projectID uuid.UUID, siteURL string, opts ...BindOption) (BoundSite, error) {
	var o bindOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if strings.TrimSpace(domain.SanitizeNUL(siteURL)) == "" {
		return BoundSite{}, fmt.Errorf("%w: site_url is required", domain.ErrValidation)
	}
	conn, err := s.google.GetConnection(ctx, google.ProviderGSC, projectID)
	if err != nil {
		return BoundSite{}, err
	}
	if o.expectedAccountID != "" && o.expectedAccountID != conn.GoogleAccountID {
		return BoundSite{}, fmt.Errorf("%w: the Search Console connection belongs to a different Google account", domain.ErrValidation)
	}

	sites, _, err := s.sites(ctx, conn, true)
	if err != nil {
		return BoundSite{}, err
	}
	var match *Site
	for i := range sites {
		if sites[i].SiteURL == siteURL {
			match = &sites[i]
			break
		}
	}
	if match == nil {
		return BoundSite{}, fmt.Errorf("%w: site is not in the connected account's Search Console site list", domain.ErrNotFound)
	}
	if match.PermissionLevel == PermissionUnverified {
		return BoundSite{}, fmt.Errorf("%w: the connected account is not a verified user of this site", domain.ErrForbidden)
	}

	bound, err := s.google.BindGSCSite(ctx, projectID, match.SiteURL, match.PermissionLevel)
	if err != nil {
		return BoundSite{}, err
	}
	out := BoundSite{SiteURL: match.SiteURL, PermissionLevel: match.PermissionLevel, AccountEmail: bound.AccountEmail}
	if bound.SiteURL != nil {
		out.SiteURL = *bound.SiteURL
	}
	if bound.PermissionLevel != nil {
		out.PermissionLevel = *bound.PermissionLevel
	}
	return out, nil
}
