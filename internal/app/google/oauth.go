package google

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// Callback outcome statuses.
const (
	CallbackStatusConnected = "connected"
	CallbackStatusError     = "error"
)

// Callback error codes carried in the redirect's error parameter. A consent error
// returned by Google (for example access_denied) is passed through instead.
const (
	CallbackErrStateMismatch          = "state_mismatch"
	CallbackErrMissingCode            = "missing_code"
	CallbackErrCodeVerificationFailed = "oauth_code_verification_failed"
	CallbackErrScopeNotGranted        = "scope_not_granted"
	CallbackErrConnectionSaveFailed   = "connection_save_failed"
)

// stateMismatchProvider is the google_link_error value when no state could be redeemed.
const stateMismatchProvider = "google"

// maxGoogleErrorLen caps the Google-supplied error code reflected into the redirect.
const maxGoogleErrorLen = 64

// CallbackOutcome is the result of one OAuth callback. RedirectLocation is the
// same-origin 303 target; Status is connected or error.
type CallbackOutcome struct {
	ProjectID        uuid.UUID
	Provider         string
	Status           string
	ErrorCode        string
	RedirectLocation string
}

// StartAuthRequest starts one consent flow. RedirectURI is the absolute loopback
// callback URL the transport derived; ReturnPath is sanitized against open redirects.
type StartAuthRequest struct {
	ProjectID     uuid.UUID
	Provider      string
	RedirectURI   string
	ReturnPath    string
	WaitForResult bool
}

// AuthStart is the consent URL plus the state it is bound to. Result is non-nil
// only when WaitForResult was set and receives exactly one outcome.
type AuthStart struct {
	AuthorizationURL string
	RedirectURI      string
	State            string
	StateExpiresAt   time.Time
	Result           <-chan CallbackOutcome
}

// CallbackQuery is the query string Google sends to the callback.
type CallbackQuery struct {
	State string
	Code  string
	Error string
}

// StartAuth validates the request, stores a single-use PKCE state and returns the
// Google consent URL. A missing client id returns domain.ErrAuthConfigMissing
// before anything is built or stored; unknown or archived projects return
// domain.ErrNotFound; a bad provider or redirect URI returns domain.ErrValidation.
func (s *Service) StartAuth(ctx context.Context, req StartAuthRequest) (AuthStart, error) {
	if !s.OAuthConfigured() {
		return AuthStart{}, domain.ErrAuthConfigMissing
	}
	requested, _, err := ScopesFor(req.Provider)
	if err != nil {
		return AuthStart{}, err
	}
	if err := validateRedirectURI(req.RedirectURI); err != nil {
		return AuthStart{}, err
	}
	if _, err := s.projects.Get(ctx, req.ProjectID, false); err != nil {
		return AuthStart{}, err
	}
	verifier, err := NewCodeVerifier()
	if err != nil {
		return AuthStart{}, err
	}
	state, err := NewState()
	if err != nil {
		return AuthStart{}, err
	}
	authURL, err := url.Parse(s.endpoints.AuthURL)
	if err != nil {
		return AuthStart{}, errors.New("google: invalid authorization endpoint url")
	}
	authURL.RawQuery = url.Values{
		"client_id":             {s.oauth.ClientID},
		"redirect_uri":          {req.RedirectURI},
		"response_type":         {"code"},
		"scope":                 {requested},
		"access_type":           {"offline"},
		"prompt":                {"select_account consent"},
		"state":                 {state},
		"code_challenge":        {CodeChallengeS256(verifier)},
		"code_challenge_method": {"S256"},
	}.Encode()

	pending := PendingState{
		State:        state,
		ProjectID:    req.ProjectID,
		Provider:     req.Provider,
		RedirectURI:  req.RedirectURI,
		ReturnPath:   SanitizeReturnPath(req.ReturnPath, req.ProjectID),
		CodeVerifier: verifier,
		ExpiresAt:    s.now().Add(StateTTL),
	}
	if req.WaitForResult {
		pending.ResultCh = make(chan CallbackOutcome, 1)
	}
	s.states.Put(pending)

	out := AuthStart{
		AuthorizationURL: authURL.String(),
		RedirectURI:      req.RedirectURI,
		State:            state,
		StateExpiresAt:   pending.ExpiresAt,
	}
	if pending.ResultCh != nil {
		out.Result = pending.ResultCh
	}
	return out, nil
}

func validateRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("%w: redirect_uri must be an absolute http or https URL", domain.ErrValidation)
	}
	return nil
}

// HandleCallback redeems the state first and then runs Spec 3.4.1 steps 2-8. It
// never returns an error: every failure is an outcome with a redirect. The outcome
// is also sent, without blocking, to the pending state's waiter channel.
func (s *Service) HandleCallback(ctx context.Context, q CallbackQuery) CallbackOutcome {
	pending, ok := s.states.Consume(q.State)
	var out CallbackOutcome
	var cause error
	if !ok {
		out = CallbackOutcome{
			ProjectID:        pending.ProjectID,
			Provider:         pending.Provider,
			Status:           CallbackStatusError,
			ErrorCode:        CallbackErrStateMismatch,
			RedirectLocation: appendQuery("/", "google_link_error", stateMismatchProvider, "error", CallbackErrStateMismatch),
		}
	} else {
		out, cause = s.completeCallback(ctx, pending, q)
	}

	attrs := []any{
		slog.String("project_id", out.ProjectID.String()),
		slog.String("provider", out.Provider),
		slog.String("status", out.Status),
	}
	if out.Status == CallbackStatusConnected {
		s.logger.InfoContext(ctx, "google oauth callback", attrs...)
	} else {
		attrs = append(attrs, slog.String("error_code", out.ErrorCode))
		if cause != nil {
			attrs = append(attrs, slog.String("cause", cause.Error()))
		}
		s.logger.WarnContext(ctx, "google oauth callback", attrs...)
	}

	if pending.ResultCh != nil {
		select {
		case pending.ResultCh <- out:
		default:
		}
	}
	return out
}

// completeCallback runs the steps after the state was redeemed. The returned cause
// is for logging only and never carries a token, code or verifier.
func (s *Service) completeCallback(ctx context.Context, p PendingState, q CallbackQuery) (CallbackOutcome, error) {
	fail := func(code string, cause error) (CallbackOutcome, error) {
		return CallbackOutcome{
			ProjectID:        p.ProjectID,
			Provider:         p.Provider,
			Status:           CallbackStatusError,
			ErrorCode:        code,
			RedirectLocation: appendQuery(p.ReturnPath, "google_link_error", p.Provider, "error", code),
		}, cause
	}

	if q.Error != "" {
		return fail(sanitizeGoogleError(q.Error), nil)
	}
	if q.Code == "" {
		return fail(CallbackErrMissingCode, nil)
	}
	requested, mandatory, err := ScopesFor(p.Provider)
	if err != nil {
		return fail(CallbackErrCodeVerificationFailed, err)
	}

	issuedAt := s.now()
	tok, err := s.client.exchangeCode(ctx, q.Code, p.CodeVerifier, p.RedirectURI)
	if err != nil {
		return fail(CallbackErrCodeVerificationFailed, err)
	}
	granted := strings.TrimSpace(domain.SanitizeNUL(tok.Scope))
	if !scopesGranted(granted, mandatory) {
		return fail(CallbackErrScopeNotGranted, nil)
	}
	identity, err := s.client.fetchUserinfo(ctx, tok.AccessToken)
	if err != nil {
		return fail(CallbackErrCodeVerificationFailed, err)
	}
	sub := strings.TrimSpace(domain.SanitizeNUL(identity.Sub))
	if sub == "" {
		return fail(CallbackErrCodeVerificationFailed, errors.New("userinfo sub is empty"))
	}

	// Cross-account refresh-token guard (Spec 2.3 item 2, D9): every target table
	// is checked before any write.
	providers := connectionProviders(p.Provider)
	previousGSCAccount, previousGA4Account, previousGA4Property := "", "", ""
	for _, provider := range providers {
		existing, err := s.store.GetConnection(ctx, provider, p.ProjectID)
		found := err == nil
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return fail(CallbackErrConnectionSaveFailed, err)
		}
		if found && provider == ProviderGSC {
			previousGSCAccount = existing.GoogleAccountID
		}
		if found && provider == ProviderGA4 {
			previousGA4Account = existing.GoogleAccountID
			previousGA4Property = derefString(existing.PropertyID)
		}
		if tok.RefreshToken == "" && (!found || existing.GoogleAccountID != sub || existing.RefreshTokenEnc == "") {
			return fail(CallbackErrCodeVerificationFailed,
				errors.New("token response lacks refresh_token and no same-account refresh token is stored"))
		}
	}

	accessEnc, err := s.seal(tok.AccessToken)
	if err != nil {
		return fail(CallbackErrConnectionSaveFailed, err)
	}
	refreshEnc := ""
	if tok.RefreshToken != "" {
		if refreshEnc, err = s.seal(tok.RefreshToken); err != nil {
			return fail(CallbackErrConnectionSaveFailed, err)
		}
	}
	if granted == "" {
		granted = requested
	}
	var email *string
	if e := strings.TrimSpace(domain.SanitizeNUL(identity.Email)); e != "" {
		email = &e
	}
	expiresAt := issuedAt.Add(time.Duration(tok.ExpiresIn) * time.Second)

	for _, provider := range providers {
		_, err := s.store.UpsertConnection(ctx, UpsertConnectionInput{
			ID:              uuid.New(),
			ProjectID:       p.ProjectID,
			Provider:        provider,
			GoogleAccountID: sub,
			AccountEmail:    email,
			AccessTokenEnc:  accessEnc,
			RefreshTokenEnc: refreshEnc,
			TokenExpiresAt:  expiresAt,
			GrantedScopes:   granted,
			Now:             s.now(),
		})
		if err != nil {
			return fail(CallbackErrConnectionSaveFailed, err)
		}
		switch provider {
		case ProviderGSC:
			s.dropSitesCache(ctx, p.ProjectID, previousGSCAccount, sub)
		case ProviderGA4:
			// A same-account upsert keeps the bound property and an account
			// switch clears it; either way its health entry is stale.
			s.dropGA4Caches(ctx, p.ProjectID, []string{previousGA4Account, sub}, []string{previousGA4Property})
		}
	}

	return CallbackOutcome{
		ProjectID:        p.ProjectID,
		Provider:         p.Provider,
		Status:           CallbackStatusConnected,
		RedirectLocation: appendQuery(p.ReturnPath, "google_link", p.Provider, "status", CallbackStatusConnected),
	}, nil
}

// connectionProviders maps a consent provider to the tables it writes, in order.
func connectionProviders(provider string) []string {
	if provider == ProviderBoth {
		return []string{ProviderGSC, ProviderGA4}
	}
	return []string{provider}
}

// scopesGranted applies the Spec 3.4.5 guard: an empty granted scope passes (Google
// may omit it), otherwise every mandatory data scope must be present.
func scopesGranted(granted string, mandatory []string) bool {
	if granted == "" {
		return true
	}
	have := make(map[string]bool)
	for _, s := range strings.Fields(granted) {
		have[s] = true
	}
	for _, m := range mandatory {
		if !have[m] {
			return false
		}
	}
	return true
}

func (s *Service) seal(plaintext string) (string, error) {
	return config.EncryptSecretWithAAD(s.masterKey, plaintext, []byte(config.GoogleOAuthTokensAAD))
}

// dropSitesCache deletes the fixed-key gsc_sites entries of the previous and the
// newly connected account. Failures are logged and never fail the callback.
func (s *Service) dropSitesCache(ctx context.Context, projectID uuid.UUID, accounts ...string) {
	s.dropFixedKeys(ctx, projectID, GSCSitesCacheNamespace, GSCSitesCacheKey, accounts)
}

// dropGA4Caches deletes the fixed-key ga4_properties entries of accounts and the
// ga4_health entries of propertyIDs (Spec 20 2.2, A20-5). Failures are logged
// and never fail the caller.
func (s *Service) dropGA4Caches(ctx context.Context, projectID uuid.UUID, accounts, propertyIDs []string) {
	s.dropFixedKeys(ctx, projectID, GA4PropertiesCacheNamespace, GA4PropertiesCacheKey, accounts)
	s.dropFixedKeys(ctx, projectID, GA4HealthCacheNamespace, GA4HealthCacheKey, propertyIDs)
}

// dropFixedKeys deletes key(projectID, id) from namespace for each distinct
// non-empty id. Failures are logged.
func (s *Service) dropFixedKeys(ctx context.Context, projectID uuid.UUID, namespace string, key func(uuid.UUID, string) string, ids []string) {
	if s.cache == nil {
		return
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if err := s.cache.Delete(namespace, key(projectID, id)); err != nil {
			s.logger.WarnContext(ctx, "google "+namespace+" cache delete failed",
				slog.String("project_id", projectID.String()), slog.String("cause", err.Error()))
		}
	}
}

// derefString returns *p, or "" when p is nil.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// sanitizeGoogleError keeps a Google consent error code to a short [A-Za-z0-9_.-] token.
func sanitizeGoogleError(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if b.Len() >= maxGoogleErrorLen {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "oauth_error"
	}
	return b.String()
}

// callbackQueryKeys are owned by the callback contract and replaced on every redirect.
var callbackQueryKeys = map[string]bool{"google_link": true, "google_link_error": true, "status": true, "error": true}

// appendQuery appends key/value pairs to a same-origin path, keeping the path's own
// query parameters first and in their original order, so "?tab=gsc" becomes
// "?tab=gsc&google_link=gsc&status=connected". Stale callback keys are dropped.
func appendQuery(path string, kv ...string) string {
	u, err := url.Parse(path)
	if err != nil {
		u = &url.URL{Path: "/"}
	}
	var parts []string
	for _, part := range strings.Split(u.RawQuery, "&") {
		if part == "" {
			continue
		}
		key, _, _ := strings.Cut(part, "=")
		if k, err := url.QueryUnescape(key); err == nil && callbackQueryKeys[k] {
			continue
		}
		parts = append(parts, part)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, url.QueryEscape(kv[i])+"="+url.QueryEscape(kv[i+1]))
	}
	u.RawQuery = strings.Join(parts, "&")
	return u.String()
}
