package google

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// GSCStatus is the Search Console section of Status. Pointer fields are null
// when the project has no connection or the column is NULL.
type GSCStatus struct {
	Connected     bool    `json:"connected"`
	AuthStatus    *string `json:"auth_status"`
	SiteURL       *string `json:"site_url"`
	AccountEmail  *string `json:"account_email"`
	LastErrorCode *string `json:"last_error_code"`
}

// GA4Status is the GA4 section of Status.
type GA4Status struct {
	Connected           bool    `json:"connected"`
	AuthStatus          *string `json:"auth_status"`
	PropertyID          *string `json:"property_id"`
	PropertyDisplayName *string `json:"property_display_name"`
	PropertyTimeZone    *string `json:"property_time_zone"`
	// PropertyCurrencyCode is the bound property's currency, so the web
	// property card can show it after a reload.
	PropertyCurrencyCode *string `json:"property_currency_code"`
	AccountEmail         *string `json:"account_email"`
	LastErrorCode        *string `json:"last_error_code"`
}

// Status is the Spec 7.1 Google connection status of one project.
type Status struct {
	OAuthConfigured bool      `json:"oauth_configured"`
	GSC             GSCStatus `json:"gsc"`
	GA4             GA4Status `json:"ga4"`
}

// Status reports whether OAuth is configured and the state of both connections.
// It never returns domain.ErrAuthConfigMissing: an unconfigured client yields
// OAuthConfigured false. An unknown project returns domain.ErrNotFound.
func (s *Service) Status(ctx context.Context, projectID uuid.UUID) (Status, error) {
	if s.projects != nil {
		if _, err := s.projects.Get(ctx, projectID, true); err != nil {
			return Status{}, err
		}
	}
	out := Status{OAuthConfigured: s.OAuthConfigured()}

	gsc, found, err := s.lookupConnection(ctx, ProviderGSC, projectID)
	if err != nil {
		return Status{}, err
	}
	if found {
		out.GSC = GSCStatus{
			Connected:     true,
			AuthStatus:    &gsc.AuthStatus,
			SiteURL:       gsc.SiteURL,
			AccountEmail:  gsc.AccountEmail,
			LastErrorCode: gsc.LastErrorCode,
		}
	}

	ga4, found, err := s.lookupConnection(ctx, ProviderGA4, projectID)
	if err != nil {
		return Status{}, err
	}
	if found {
		out.GA4 = GA4Status{
			Connected:            true,
			AuthStatus:           &ga4.AuthStatus,
			PropertyID:           ga4.PropertyID,
			PropertyDisplayName:  ga4.PropertyDisplayName,
			PropertyTimeZone:     ga4.PropertyTimeZone,
			PropertyCurrencyCode: ga4.PropertyCurrencyCode,
			AccountEmail:         ga4.AccountEmail,
			LastErrorCode:        ga4.LastErrorCode,
		}
	}
	return out, nil
}

// lookupConnection reads a connection and reports whether it exists.
func (s *Service) lookupConnection(ctx context.Context, provider string, projectID uuid.UUID) (Connection, bool, error) {
	conn, err := s.store.GetConnection(ctx, provider, projectID)
	switch {
	case err == nil:
		return conn, true, nil
	case errors.Is(err, domain.ErrNotFound):
		return Connection{}, false, nil
	default:
		return Connection{}, false, err
	}
}

// BindGSCSite binds a Search Console site to the project's gsc connection. Both
// values are NUL-stripped and trimmed; a blank site is domain.ErrValidation and
// a missing connection is domain.ErrNotConnected. The fixed-key gsc_sites entry
// is deleted so the next listing recomputes the selection. Callers verify the
// site against the account's site list first.
func (s *Service) BindGSCSite(ctx context.Context, projectID uuid.UUID, siteURL, permissionLevel string) (Connection, error) {
	site := strings.TrimSpace(domain.SanitizeNUL(siteURL))
	if site == "" {
		return Connection{}, fmt.Errorf("%w: site_url is required", domain.ErrValidation)
	}
	permission := strings.TrimSpace(domain.SanitizeNUL(permissionLevel))
	conn, err := s.store.BindGSCSite(ctx, projectID, site, permission, s.now())
	if err != nil {
		return Connection{}, notConnected(err)
	}
	s.dropSitesCache(ctx, projectID, conn.GoogleAccountID)
	return conn, nil
}

// RecordAPIOutcome keeps auth_status in step with a Google API call (D10):
// domain.ErrRequiresReconnect sets requires_reconnect and domain.ErrAPIDisabled
// sets api_disabled, each with the *APIError reason as last_error_code; a nil
// outcome resets api_disabled to active. Every other outcome, including
// inaccessible sites and transient failures, leaves the row untouched. A
// connection that no longer exists is a no-op.
func (s *Service) RecordAPIOutcome(ctx context.Context, provider string, projectID uuid.UUID, outcome error) error {
	if err := validateConnectionProvider(provider); err != nil {
		return err
	}
	var err error
	switch {
	case outcome == nil:
		conn, found, lerr := s.lookupConnection(ctx, provider, projectID)
		if lerr != nil || !found || conn.AuthStatus != AuthStatusAPIDisabled {
			return lerr
		}
		err = s.setAuthStatus(ctx, provider, projectID, AuthStatusActive, "")
	case errors.Is(outcome, domain.ErrRequiresReconnect):
		err = s.setAuthStatus(ctx, provider, projectID, AuthStatusRequiresReconnect, reasonOf(outcome, ""))
	case errors.Is(outcome, domain.ErrAPIDisabled):
		err = s.setAuthStatus(ctx, provider, projectID, AuthStatusAPIDisabled, reasonOf(outcome, ReasonServiceDisabled))
	default:
		return nil
	}
	if errors.Is(err, domain.ErrNotConnected) {
		return nil
	}
	return err
}
