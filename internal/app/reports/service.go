package reports

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// MaxListLimit caps one page of List.
	MaxListLimit = 100
)

// shareTokenPattern is the exact shape of a raw share token: 24 random bytes
// in unpadded base64url.
var shareTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

// errReportNotFound is the single not-found answer for document lookups, so
// malformed, unknown and revoked share tokens are indistinguishable.
var errReportNotFound = fmt.Errorf("%w: report not found", domain.ErrNotFound)

// ErrShareTokenUnreadable marks a stored share token that no longer decrypts
// (for example after a master key change). Transports match it to show a clean
// message instead of the underlying crypto error; rotating mints a new link.
var ErrShareTokenUnreadable = errors.New("decrypt report share token")

// ServiceDeps wires the report service. Now and Rand are injected so tests are
// deterministic; Now is required, and a nil Rand falls back to crypto/rand.
type ServiceDeps struct {
	Repo      ReportRepository
	Templates TemplateRepository
	Projects  ProjectGetter
	MasterKey []byte
	Now       func() time.Time
	Rand      io.Reader
}

// Service owns report validation, storage rules and encrypted share links.
type Service struct {
	repo      ReportRepository
	templates TemplateRepository
	projects  ProjectGetter
	masterKey []byte
	now       func() time.Time
	rand      io.Reader
}

// NewService builds a report Service. It panics when a required dependency is
// missing, because that is a wiring bug in a composition root.
func NewService(deps ServiceDeps) *Service {
	if deps.Repo == nil || deps.Templates == nil || deps.Projects == nil || deps.Now == nil {
		panic("reports: NewService requires Repo, Templates, Projects and Now")
	}
	r := deps.Rand
	if r == nil {
		r = rand.Reader
	}
	return &Service{
		repo:      deps.Repo,
		templates: deps.Templates,
		projects:  deps.Projects,
		masterKey: deps.MasterKey,
		now:       deps.Now,
		rand:      r,
	}
}

// HashToken returns the lowercase hex SHA-256 digest of a raw share token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ceilKiB rounds a byte count up to whole KiB.
func ceilKiB(n int) int {
	return (n + 1023) / 1024
}

// ValidateReportHTML strips NUL bytes and checks the 512,000-byte cap and the
// document shape: the trimmed, case-folded HTML must contain "<html" and end
// with "</html>". Literal backticks and "${" are allowed. It returns the UTF-8
// byte size after NUL stripping, which is the value stored in size_bytes.
func ValidateReportHTML(html string) (int, error) {
	html = domain.SanitizeNUL(html)
	size := len(html)
	trimmed := strings.TrimSpace(html)
	if trimmed == "" {
		return size, fmt.Errorf("%w: report html is required", domain.ErrValidation)
	}
	if size > MaxReportHTMLBytes {
		return size, fmt.Errorf("%w: report html is %d KiB (%d bytes), over the 500 KiB (512,000 bytes) limit",
			domain.ErrValidation, ceilKiB(size), size)
	}
	lower := strings.ToLower(trimmed)
	if !strings.Contains(lower, "<html") {
		return size, fmt.Errorf("%w: report html must be a complete document that contains <html and must end with </html>",
			domain.ErrValidation)
	}
	if !strings.HasSuffix(lower, "</html>") {
		return size, fmt.Errorf("%w: report html must end with </html>; the document looks truncated, which often happens when an unescaped template literal backtick or ${ cuts the output short, so send the complete document",
			domain.ErrValidation)
	}
	return size, nil
}

func (s *Service) requireProject(ctx context.Context, projectID uuid.UUID) error {
	_, err := s.projects.Get(ctx, projectID, false)
	return err
}

type cleanReportFields struct {
	title       string
	description string
	html        string
	size        int
	skill       Patch[string]
}

func validateReportFields(in SaveReportInput) (cleanReportFields, error) {
	if !in.CreatedBy.valid() {
		return cleanReportFields{}, fmt.Errorf("%w: unsupported report author %q", domain.ErrValidation, in.CreatedBy)
	}

	title := strings.TrimSpace(domain.SanitizeNUL(in.Title))
	titleRunes := utf8.RuneCountInString(title)
	titleCap := MaxReportTitleRunesREST
	if in.CreatedBy.usesMCPCaps() {
		titleCap = MaxReportTitleRunesMCP
	}
	if titleRunes == 0 {
		return cleanReportFields{}, fmt.Errorf("%w: report title is required", domain.ErrValidation)
	}
	if titleRunes > titleCap {
		return cleanReportFields{}, fmt.Errorf("%w: report title must be at most %d characters, got %d", domain.ErrValidation, titleCap, titleRunes)
	}

	description := strings.TrimSpace(domain.SanitizeNUL(in.Description))
	if n := utf8.RuneCountInString(description); n > MaxReportDescriptionRunes {
		return cleanReportFields{}, fmt.Errorf("%w: report description must be at most %d characters, got %d", domain.ErrValidation, MaxReportDescriptionRunes, n)
	}

	skill := in.Skill
	if skill.Set && skill.Value != nil {
		clean := strings.TrimSpace(domain.SanitizeNUL(*skill.Value))
		if n := utf8.RuneCountInString(clean); n > MaxSkillRunes {
			return cleanReportFields{}, fmt.Errorf("%w: report skill must be at most %d characters, got %d", domain.ErrValidation, MaxSkillRunes, n)
		}
		if clean == "" {
			skill = Patch[string]{Set: true}
		} else {
			skill = Patch[string]{Set: true, Value: &clean}
		}
	}

	html := domain.SanitizeNUL(in.HTML)
	size, err := ValidateReportHTML(html)
	if err != nil {
		return cleanReportFields{}, err
	}

	return cleanReportFields{title: title, description: description, html: html, size: size, skill: skill}, nil
}

// Save creates a report (ReportID nil) or overwrites one in place. It returns
// the stored metadata and whether a new report was created. On overwrite an
// unset Skill or TemplateID keeps the stored value, and created_by and
// created_at never change.
func (s *Service) Save(ctx context.Context, in SaveReportInput) (ReportMetadata, bool, error) {
	if err := s.requireProject(ctx, in.ProjectID); err != nil {
		return ReportMetadata{}, false, err
	}
	f, err := validateReportFields(in)
	if err != nil {
		return ReportMetadata{}, false, err
	}
	if in.TemplateID.Set && in.TemplateID.Value != nil {
		if _, err := resolveVisibleTemplate(ctx, s.templates, in.ProjectID, *in.TemplateID.Value); err != nil {
			return ReportMetadata{}, false, err
		}
	}

	var existing *ReportRow
	if in.ReportID != nil {
		row, err := s.repo.GetDetail(ctx, in.ProjectID, *in.ReportID, false)
		if err != nil {
			return ReportMetadata{}, false, err
		}
		existing = &row
	}

	dupID, found, err := s.repo.FindIDByTitle(ctx, in.ProjectID, f.title)
	if err != nil {
		return ReportMetadata{}, false, err
	}
	if found && (existing == nil || dupID != existing.ID) {
		return ReportMetadata{}, false, fmt.Errorf("%w: a report titled %q already exists in this project (id %s); pass that report id to overwrite it",
			domain.ErrConflict, f.title, dupID)
	}

	if existing == nil {
		count, err := s.repo.Count(ctx, in.ProjectID)
		if err != nil {
			return ReportMetadata{}, false, err
		}
		if count >= MaxReportsPerProject {
			return ReportMetadata{}, false, fmt.Errorf("%w: project already has %d reports (max %d); delete one before saving another",
				domain.ErrValidation, count, MaxReportsPerProject)
		}
	}

	total, err := s.repo.SumSizeBytes(ctx)
	if err != nil {
		return ReportMetadata{}, false, err
	}
	next := total + int64(f.size)
	if existing != nil {
		next -= int64(existing.SizeBytes)
	}
	if next > MaxReportBytesWorkspace {
		return ReportMetadata{}, false, fmt.Errorf("%w: saving this report would bring workspace report storage to %d bytes, over the %d-byte (5 GB) limit",
			domain.ErrValidation, next, MaxReportBytesWorkspace)
	}

	now := s.now().UTC()
	if existing == nil {
		id, err := uuid.NewRandomFromReader(s.rand)
		if err != nil {
			return ReportMetadata{}, false, fmt.Errorf("generate report id: %w", err)
		}
		meta := ReportMetadata{
			ID:          id,
			ProjectID:   in.ProjectID,
			Title:       f.title,
			Description: f.description,
			SizeBytes:   f.size,
			Skill:       f.skill.Value,
			TemplateID:  in.TemplateID.Value,
			CreatedBy:   in.CreatedBy,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		stored, err := s.repo.Insert(ctx, ReportRecord{ReportMetadata: meta, HTML: f.html})
		if err != nil {
			return ReportMetadata{}, false, err
		}
		return stored, true, nil
	}

	meta := existing.ReportMetadata
	meta.Title = f.title
	meta.Description = f.description
	meta.SizeBytes = f.size
	if f.skill.Set {
		meta.Skill = f.skill.Value
	}
	if in.TemplateID.Set {
		meta.TemplateID = in.TemplateID.Value
	}
	meta.UpdatedAt = now
	stored, err := s.repo.Update(ctx, ReportRecord{ReportMetadata: meta, HTML: f.html})
	if err != nil {
		return ReportMetadata{}, false, err
	}
	return stored, false, nil
}

// List returns one page of report metadata (never HTML) and the project total.
func (s *Service) List(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]ReportMetadata, int, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return nil, 0, err
	}
	if limit < 1 || limit > MaxListLimit {
		return nil, 0, fmt.Errorf("%w: limit must be between 1 and %d, got %d", domain.ErrValidation, MaxListLimit, limit)
	}
	if offset < 0 {
		return nil, 0, fmt.Errorf("%w: offset must be 0 or greater, got %d", domain.ErrValidation, offset)
	}
	items, err := s.repo.List(ctx, projectID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []ReportMetadata{}
	}
	total, err := s.repo.Count(ctx, projectID)
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// GetDetail returns a report's metadata, its HTML when includeHTML is true, and
// the active share token decrypted on demand.
func (s *Service) GetDetail(ctx context.Context, projectID, reportID uuid.UUID, includeHTML bool) (ReportDetail, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return ReportDetail{}, err
	}
	row, err := s.repo.GetDetail(ctx, projectID, reportID, includeHTML)
	if err != nil {
		return ReportDetail{}, err
	}
	detail := ReportDetail{Report: row.ReportMetadata}
	if includeHTML {
		detail.HTML = row.HTML
	}
	if row.ShareTokenEnc != nil {
		token, err := s.decryptToken(*row.ShareTokenEnc)
		if err != nil {
			return ReportDetail{}, err
		}
		detail.ShareToken = &token
	}
	return detail, nil
}

// Delete removes a report scoped to the project.
func (s *Service) Delete(ctx context.Context, projectID, reportID uuid.UUID) error {
	if err := s.requireProject(ctx, projectID); err != nil {
		return err
	}
	return s.repo.Delete(ctx, projectID, reportID)
}

// ShareReport returns the report's local loopback share token. When the report
// is already shared and rotate is false, the stored token is decrypted and
// returned with AlreadyShared set, so existing links keep working. Otherwise a
// fresh token is minted, which invalidates any previous link.
func (s *Service) ShareReport(ctx context.Context, projectID, reportID uuid.UUID, rotate bool) (ShareResult, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return ShareResult{}, err
	}
	row, err := s.repo.GetDetail(ctx, projectID, reportID, false)
	if err != nil {
		return ShareResult{}, err
	}
	if row.ShareTokenEnc != nil && !rotate {
		token, err := s.decryptToken(*row.ShareTokenEnc)
		if err != nil {
			return ShareResult{}, err
		}
		return ShareResult{Report: row.ReportMetadata, ShareToken: token, AlreadyShared: true}, nil
	}

	buf := make([]byte, ShareTokenBytes)
	if _, err := io.ReadFull(s.rand, buf); err != nil {
		return ShareResult{}, fmt.Errorf("generate report share token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	enc, err := config.EncryptSecretWithAAD(s.masterKey, token, []byte(config.ReportShareTokenAAD))
	if err != nil {
		return ShareResult{}, fmt.Errorf("encrypt report share token: %w", err)
	}
	meta, err := s.repo.SetShare(ctx, projectID, reportID, HashToken(token), enc, s.now().UTC())
	if err != nil {
		return ShareResult{}, err
	}
	return ShareResult{Report: meta, ShareToken: token}, nil
}

// UnshareReport revokes the share link. It is idempotent.
func (s *Service) UnshareReport(ctx context.Context, projectID, reportID uuid.UUID) (ReportMetadata, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return ReportMetadata{}, err
	}
	return s.repo.ClearShare(ctx, projectID, reportID)
}

// DocumentByID returns the HTML document of a report in a non-archived project.
func (s *Service) DocumentByID(ctx context.Context, reportID uuid.UUID) (ReportDocument, error) {
	doc, err := s.repo.GetDocumentByID(ctx, reportID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return ReportDocument{}, errReportNotFound
		}
		return ReportDocument{}, err
	}
	return doc, nil
}

// DocumentByShareToken returns the shared report for a raw token. A token of
// the wrong shape fails before any repository call, and malformed, unknown
// and revoked tokens all return the same not-found error. Only the token hash
// reaches the repository, and the raw token never appears in an error.
func (s *Service) DocumentByShareToken(ctx context.Context, raw string) (ReportDocument, error) {
	if !shareTokenPattern.MatchString(raw) {
		return ReportDocument{}, errReportNotFound
	}
	doc, err := s.repo.GetByShareTokenHash(ctx, HashToken(raw))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return ReportDocument{}, errReportNotFound
		}
		return ReportDocument{}, fmt.Errorf("look up shared report: %w", err)
	}
	return doc, nil
}

func (s *Service) decryptToken(enc string) (string, error) {
	token, err := config.DecryptSecretWithAAD(s.masterKey, enc, []byte(config.ReportShareTokenAAD))
	if err != nil {
		return "", fmt.Errorf("%w (rotate the link to mint a new one): %w", ErrShareTokenUnreadable, err)
	}
	return token, nil
}
