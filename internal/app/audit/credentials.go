package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// CrawlerProviderCookie is the only crawler credential provider stored in
// public.crawler_credentials.provider: a Cookie header replayed over https:// to one exact host.
const CrawlerProviderCookie = "cookie"

// CrawlerProblemExpired is the reason of the HTTP 422 problem returned when a credential
// is saved with an expiresAt that has already elapsed.
const CrawlerProblemExpired = "expired"

const maxCookieBytes = 4096

var printableASCIIRe = regexp.MustCompile(`^[\x20-\x7e]+$`)

// SaveCrawlerCredentialInput carries one plaintext cookie credential to validate, encrypt, and store.
type SaveCrawlerCredentialInput struct {
	ProjectID     uuid.UUID
	Host          string
	Provider      string
	SecretPayload string
	ExpiresAt     *time.Time
}

// CrawlerCredentialOptions configures a CrawlerCredentialService.
type CrawlerCredentialOptions struct {
	Repo      domain.AuditRepository
	Projects  *projects.Service
	MasterKey []byte
	Clock     func() time.Time
	Logger    *slog.Logger
}

// CrawlerCredentialService stores AAD-encrypted per-project, per-host cookie credentials
// and resolves them in process memory only, replaying them strictly over https:// to the
// exact stored host while unexpired.
type CrawlerCredentialService struct {
	repo      domain.AuditRepository
	projects  *projects.Service
	masterKey []byte
	clock     func() time.Time
	logger    *slog.Logger
}

var _ domain.CredentialResolver = (*CrawlerCredentialService)(nil)

// NewCrawlerCredentialService constructs a CrawlerCredentialService with canonical defaults.
func NewCrawlerCredentialService(opts CrawlerCredentialOptions) *CrawlerCredentialService {
	clk := opts.Clock
	if clk == nil {
		clk = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &CrawlerCredentialService{
		repo:      opts.Repo,
		projects:  opts.Projects,
		masterKey: append([]byte(nil), opts.MasterKey...),
		clock:     clk,
		logger:    logger,
	}
}

// CanStoreCredentials reports whether a repository and a 32-byte master key are configured.
func (s *CrawlerCredentialService) CanStoreCredentials() bool {
	return s != nil && s.repo != nil && len(s.masterKey) == 32
}

// NormalizeCrawlerHost canonicalizes a bare host or http(s):// URL into a lowercase DNS
// hostname via projects.NormalizeDomain, preserving an explicit leading "www." label
// (credentials are pinned to the exact host) and rejecting SSRF-blocked hosts.
func NormalizeCrawlerHost(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	norm, err := projects.NormalizeDomain(trimmed)
	if err != nil {
		return "", err
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	if u, parseErr := url.Parse(candidate); parseErr == nil {
		exact := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if strings.HasPrefix(exact, "www.") && strings.TrimPrefix(exact, "www.") == norm {
			norm = exact
		}
	}
	if !IsCrawlableURL("https://"+norm, false) {
		return "", fmt.Errorf("%w: host %q is not allowed", domain.ErrBlockedTarget, norm)
	}
	return norm, nil
}

// List returns secret-free credential summaries for projectID.
func (s *CrawlerCredentialService) List(ctx context.Context, projectID uuid.UUID) ([]domain.CrawlerCredentialSummary, error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("%w: crawler credential storage is not configured", domain.ErrNotConfigured)
	}
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: projectId is required", domain.ErrValidation)
	}
	if err := s.requireProject(ctx, projectID); err != nil {
		return nil, err
	}
	return s.repo.ListCrawlerCredentials(ctx, projectID)
}

// Save validates, encrypts (AAD-bound), and upserts one cookie credential. An elapsed
// expiresAt returns a non-nil expired problem (HTTP 422) with a nil error; malformed input,
// including any provider other than cookie, returns domain.ErrValidation without echoing
// secret values.
func (s *CrawlerCredentialService) Save(ctx context.Context, in SaveCrawlerCredentialInput) (domain.CrawlerCredentialSummary, *domain.CrawlerCredentialProblem, error) {
	if !s.CanStoreCredentials() {
		return domain.CrawlerCredentialSummary{}, nil, fmt.Errorf("%w: crawler credential storage requires a 32-byte master key", domain.ErrNotConfigured)
	}
	if in.ProjectID == uuid.Nil {
		return domain.CrawlerCredentialSummary{}, nil, fmt.Errorf("%w: projectId is required", domain.ErrValidation)
	}
	if provider := strings.ToLower(strings.TrimSpace(in.Provider)); provider != CrawlerProviderCookie {
		return domain.CrawlerCredentialSummary{}, nil, fmt.Errorf("%w: provider must be cookie", domain.ErrValidation)
	}
	host, err := NormalizeCrawlerHost(in.Host)
	if err != nil {
		return domain.CrawlerCredentialSummary{}, nil, err
	}
	if err := validateCookiePayload(in.SecretPayload); err != nil {
		return domain.CrawlerCredentialSummary{}, nil, err
	}
	if isCredentialExpired(in.ExpiresAt, s.clock()) {
		return domain.CrawlerCredentialSummary{}, &domain.CrawlerCredentialProblem{Reason: CrawlerProblemExpired, Host: host}, nil
	}

	if err := s.requireProject(ctx, in.ProjectID); err != nil {
		return domain.CrawlerCredentialSummary{}, nil, err
	}

	stored := domain.StoredCrawlerCredential{
		ProjectID: in.ProjectID,
		Host:      host,
		Provider:  CrawlerProviderCookie,
		ExpiresAt: in.ExpiresAt,
	}
	if stored.SecretPayloadEnc, err = s.encrypt(in.SecretPayload); err != nil {
		return domain.CrawlerCredentialSummary{}, nil, err
	}

	saved, err := s.repo.UpsertCrawlerCredential(ctx, stored)
	if err != nil {
		return domain.CrawlerCredentialSummary{}, nil, err
	}
	return domain.CrawlerCredentialSummary{
		ID:        saved.ID,
		ProjectID: saved.ProjectID,
		Host:      saved.Host,
		Provider:  saved.Provider,
		CreatedAt: saved.CreatedAt,
		ExpiresAt: saved.ExpiresAt,
	}, nil, nil
}

// Delete removes credentialID scoped to projectID (domain.ErrNotFound otherwise).
func (s *CrawlerCredentialService) Delete(ctx context.Context, projectID, credentialID uuid.UUID) error {
	if s == nil || s.repo == nil {
		return fmt.Errorf("%w: crawler credential storage is not configured", domain.ErrNotConfigured)
	}
	if projectID == uuid.Nil || credentialID == uuid.Nil {
		return fmt.Errorf("%w: projectId and credentialId are required", domain.ErrValidation)
	}
	return s.repo.DeleteCrawlerCredential(ctx, projectID, credentialID)
}

// ResolveForHost looks up the cookie credential for the lowercase hostname of hostOrURL (a
// bare host or full URL), skips expired rows, and decrypts it in process memory. The returned
// ApplyToRequest sets the Cookie header only when req is https://, targets exactly the stored
// host, and is unexpired.
func (s *CrawlerCredentialService) ResolveForHost(ctx context.Context, projectID uuid.UUID, hostOrURL string) (*domain.ResolvedCrawlerCredential, error) {
	if !s.CanStoreCredentials() || projectID == uuid.Nil {
		return nil, nil
	}
	host := credentialTarget(hostOrURL)
	if host == "" {
		return nil, nil
	}
	stored, err := s.repo.GetCrawlerCredentialByHost(ctx, projectID, host)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("crawler credential: lookup: %w", err)
	}
	if isCredentialExpired(stored.ExpiresAt, s.clock()) {
		return nil, nil
	}
	if stored.Provider != CrawlerProviderCookie {
		return nil, fmt.Errorf("crawler credential: unsupported provider %q", stored.Provider)
	}
	cookie, err := s.decrypt(stored.SecretPayloadEnc)
	if err != nil {
		return nil, err
	}

	credHost := stored.Host
	var expiresAt *time.Time
	if stored.ExpiresAt != nil {
		exp := *stored.ExpiresAt
		expiresAt = &exp
	}
	clock := s.clock
	return &domain.ResolvedCrawlerCredential{
		CredentialID: stored.ID,
		Host:         credHost,
		Provider:     stored.Provider,
		ApplyToRequest: func(req *http.Request) bool {
			if req == nil || req.URL == nil {
				return false
			}
			if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Hostname(), credHost) {
				return false
			}
			if isCredentialExpired(expiresAt, clock()) {
				return false
			}
			if req.Header == nil {
				req.Header = http.Header{}
			}
			req.Header.Set("Cookie", cookie)
			return true
		},
	}, nil
}

func (s *CrawlerCredentialService) requireProject(ctx context.Context, projectID uuid.UUID) error {
	if s.projects == nil {
		return nil
	}
	_, err := s.projects.Get(ctx, projectID, false)
	return err
}

func (s *CrawlerCredentialService) encrypt(plaintext string) (*string, error) {
	enc, err := config.EncryptSecretWithAAD(s.masterKey, plaintext, []byte(config.CrawlerAccessAAD))
	if err != nil {
		return nil, fmt.Errorf("crawler credential: encrypt: %w", err)
	}
	return &enc, nil
}

func (s *CrawlerCredentialService) decrypt(enc *string) (string, error) {
	if enc == nil || *enc == "" {
		return "", errors.New("crawler credential: missing ciphertext")
	}
	plain, err := config.DecryptSecretWithAAD(s.masterKey, *enc, []byte(config.CrawlerAccessAAD))
	if err != nil {
		return "", errors.New("crawler credential: decrypt failed")
	}
	return plain, nil
}

func validateCookiePayload(v string) error {
	if len(v) == 0 || len(v) > maxCookieBytes {
		return fmt.Errorf("%w: cookie secret must be 1..%d bytes", domain.ErrValidation, maxCookieBytes)
	}
	if !printableASCIIRe.MatchString(v) {
		return fmt.Errorf("%w: cookie secret must be printable ASCII without CR, LF, or NUL", domain.ErrValidation)
	}
	return nil
}

// credentialTarget extracts the lowercase hostname of hostOrURL (a bare host, host:port,
// or full URL).
func credentialTarget(hostOrURL string) string {
	raw := strings.TrimSpace(hostOrURL)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		return strings.ToLower(u.Hostname())
	}
	if h, _, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(h)
	}
	return strings.ToLower(raw)
}

func isCredentialExpired(expiresAt *time.Time, now time.Time) bool {
	return expiresAt != nil && !expiresAt.After(now)
}
