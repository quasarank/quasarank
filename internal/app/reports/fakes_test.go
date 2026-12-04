package reports_test

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

var testMasterKey = bytes.Repeat([]byte{0x42}, 32)

var fixedStart = time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)

var (
	builtinExecID  = uuid.MustParse(reports.BuiltinExecutiveTemplateID)
	builtinAuditID = uuid.MustParse("00000000-0000-4000-8000-000000000002")
	builtinAIVisID = uuid.MustParse("00000000-0000-4000-8000-000000000003")
)

const builtinExecHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>{{title}}</title></head><body><h1>{{title}}</h1></body></html>`

// seqReader is a deterministic io.Reader that yields an incrementing byte sequence.
type seqReader struct {
	mu   sync.Mutex
	next byte
}

func (r *seqReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range p {
		p[i] = r.next
		r.next++
	}
	return len(p), nil
}

// fakeProjects implements reports.ProjectGetter with a call counter.
type fakeProjects struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (f *fakeProjects) Get(_ context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if includeArchived {
		return projects.Project{}, fmt.Errorf("fake projects: includeArchived must be false")
	}
	if f.err != nil {
		return projects.Project{}, f.err
	}
	return projects.Project{ID: id, Name: "Project"}, nil
}

type storedReport struct {
	meta reports.ReportMetadata
	html string
	hash *string
	enc  *string
}

// fakeReportRepo is an in-memory reports.ReportRepository with per-method call counters.
type fakeReportRepo struct {
	mu    sync.Mutex
	rows  map[uuid.UUID]*storedReport
	calls map[string]int

	countOverride *int
	sumOverride   *int64

	setShareHashes []string
	setShareEncs   []string
}

func newFakeReportRepo() *fakeReportRepo {
	return &fakeReportRepo{rows: map[uuid.UUID]*storedReport{}, calls: map[string]int{}}
}

func (f *fakeReportRepo) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeReportRepo) totalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

func (f *fakeReportRepo) hit(name string) {
	f.calls[name]++
}

func notFound() error {
	return fmt.Errorf("%w: report not found", domain.ErrNotFound)
}

func (f *fakeReportRepo) Insert(_ context.Context, rec reports.ReportRecord) (reports.ReportMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("Insert")
	if _, ok := f.rows[rec.ID]; ok {
		return reports.ReportMetadata{}, fmt.Errorf("%w: duplicate id", domain.ErrConflict)
	}
	meta := rec.ReportMetadata
	meta.SizeBytes = len(rec.HTML)
	meta.Shared = false
	meta.SharedAt = nil
	f.rows[rec.ID] = &storedReport{meta: meta, html: rec.HTML}
	return meta, nil
}

func (f *fakeReportRepo) Update(_ context.Context, rec reports.ReportRecord) (reports.ReportMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("Update")
	row, ok := f.rows[rec.ID]
	if !ok || row.meta.ProjectID != rec.ProjectID {
		return reports.ReportMetadata{}, notFound()
	}
	meta := rec.ReportMetadata
	meta.SizeBytes = len(rec.HTML)
	meta.Shared = row.meta.Shared
	meta.SharedAt = row.meta.SharedAt
	row.meta = meta
	row.html = rec.HTML
	return meta, nil
}

func (f *fakeReportRepo) Delete(_ context.Context, projectID, reportID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("Delete")
	row, ok := f.rows[reportID]
	if !ok || row.meta.ProjectID != projectID {
		return notFound()
	}
	delete(f.rows, reportID)
	return nil
}

func (f *fakeReportRepo) GetDetail(_ context.Context, projectID, reportID uuid.UUID, includeHTML bool) (reports.ReportRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("GetDetail")
	row, ok := f.rows[reportID]
	if !ok || row.meta.ProjectID != projectID {
		return reports.ReportRow{}, notFound()
	}
	out := reports.ReportRow{ReportMetadata: row.meta, ShareTokenEnc: row.enc}
	if includeHTML {
		h := row.html
		out.HTML = &h
	}
	return out, nil
}

func (f *fakeReportRepo) FindIDByTitle(_ context.Context, projectID uuid.UUID, title string) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("FindIDByTitle")
	want := strings.ToLower(strings.TrimSpace(title))
	for id, row := range f.rows {
		if row.meta.ProjectID == projectID && strings.ToLower(strings.TrimSpace(row.meta.Title)) == want {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}

func (f *fakeReportRepo) List(_ context.Context, projectID uuid.UUID, limit, offset int) ([]reports.ReportMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("List")
	out := []reports.ReportMetadata{}
	for _, row := range f.rows {
		if row.meta.ProjectID == projectID {
			out = append(out, row.meta)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID.String() > out[j].ID.String()
	})
	if offset >= len(out) {
		return []reports.ReportMetadata{}, nil
	}
	out = out[offset:]
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeReportRepo) Count(_ context.Context, projectID uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("Count")
	if f.countOverride != nil {
		return *f.countOverride, nil
	}
	n := 0
	for _, row := range f.rows {
		if row.meta.ProjectID == projectID {
			n++
		}
	}
	return n, nil
}

func (f *fakeReportRepo) SumSizeBytes(_ context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("SumSizeBytes")
	if f.sumOverride != nil {
		return *f.sumOverride, nil
	}
	var n int64
	for _, row := range f.rows {
		n += int64(row.meta.SizeBytes)
	}
	return n, nil
}

func (f *fakeReportRepo) SetShare(_ context.Context, projectID, reportID uuid.UUID, tokenHash, tokenEnc string, sharedAt time.Time) (reports.ReportMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("SetShare")
	row, ok := f.rows[reportID]
	if !ok || row.meta.ProjectID != projectID {
		return reports.ReportMetadata{}, notFound()
	}
	f.setShareHashes = append(f.setShareHashes, tokenHash)
	f.setShareEncs = append(f.setShareEncs, tokenEnc)
	h, e, at := tokenHash, tokenEnc, sharedAt
	row.hash, row.enc = &h, &e
	row.meta.Shared = true
	row.meta.SharedAt = &at
	return row.meta, nil
}

func (f *fakeReportRepo) ClearShare(_ context.Context, projectID, reportID uuid.UUID) (reports.ReportMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("ClearShare")
	row, ok := f.rows[reportID]
	if !ok || row.meta.ProjectID != projectID {
		return reports.ReportMetadata{}, notFound()
	}
	row.hash, row.enc = nil, nil
	row.meta.Shared = false
	row.meta.SharedAt = nil
	return row.meta, nil
}

func (f *fakeReportRepo) GetDocumentByID(_ context.Context, reportID uuid.UUID) (reports.ReportDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("GetDocumentByID")
	row, ok := f.rows[reportID]
	if !ok {
		return reports.ReportDocument{}, notFound()
	}
	return reports.ReportDocument{ID: row.meta.ID, ProjectID: row.meta.ProjectID, HTML: row.html}, nil
}

func (f *fakeReportRepo) GetByShareTokenHash(_ context.Context, hash string) (reports.ReportDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hit("GetByShareTokenHash")
	for _, row := range f.rows {
		if row.hash != nil && *row.hash == hash {
			return reports.ReportDocument{ID: row.meta.ID, ProjectID: row.meta.ProjectID, HTML: row.html}, nil
		}
	}
	return reports.ReportDocument{}, notFound()
}

// fakeTemplateRepo is an in-memory reports.TemplateRepository seeded with the
// three built-in templates, with per-method call counters.
type fakeTemplateRepo struct {
	mu    sync.Mutex
	rows  map[uuid.UUID]reports.ReportTemplate
	calls map[string]int
}

func newFakeTemplateRepo() *fakeTemplateRepo {
	f := &fakeTemplateRepo{rows: map[uuid.UUID]reports.ReportTemplate{}, calls: map[string]int{}}
	seed := []struct {
		id         uuid.UUID
		name, desc string
		html       string
	}{
		{builtinExecID, "Executive B2B SEO/GEO Brief", "High-level B2B organic and AI search KPI scorecard, top wins, and prioritized next actions for leadership.", builtinExecHTML},
		{builtinAuditID, "Technical Audit Action Plan", "Prioritized critical/warning crawl defects, affected URLs, and remediation checklist.", "<html><body>audit</body></html>"},
		{builtinAIVisID, "AI Visibility & Citation Scorecard", "AI search mention and citation rates per engine, prompt coverage, and cited competitor domains.", "<html><body>aivis</body></html>"},
	}
	for _, s := range seed {
		f.rows[s.id] = reports.ReportTemplate{
			ID:           s.id,
			Name:         s.name,
			Description:  s.desc,
			Instructions: "Built-in brief.",
			HTMLTemplate: s.html,
			CreatedBy:    reports.CreatedBySystem,
			IsBuiltin:    true,
			CreatedAt:    fixedStart.Add(-time.Hour),
			UpdatedAt:    fixedStart.Add(-time.Hour),
		}
	}
	return f
}

func (f *fakeTemplateRepo) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeTemplateRepo) ListVisible(_ context.Context, projectID uuid.UUID) ([]reports.ReportTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["ListVisible"]++
	var builtins, own []reports.ReportTemplate
	for _, t := range f.rows {
		switch {
		case t.IsBuiltin:
			builtins = append(builtins, t)
		case t.ProjectID != nil && *t.ProjectID == projectID:
			own = append(own, t)
		}
	}
	sort.Slice(builtins, func(i, j int) bool { return builtins[i].ID.String() < builtins[j].ID.String() })
	sort.Slice(own, func(i, j int) bool {
		if !own[i].UpdatedAt.Equal(own[j].UpdatedAt) {
			return own[i].UpdatedAt.After(own[j].UpdatedAt)
		}
		return own[i].ID.String() > own[j].ID.String()
	})
	return append(builtins, own...), nil
}

func (f *fakeTemplateRepo) Get(_ context.Context, templateID uuid.UUID) (reports.ReportTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Get"]++
	t, ok := f.rows[templateID]
	if !ok {
		return reports.ReportTemplate{}, fmt.Errorf("%w: report template not found", domain.ErrNotFound)
	}
	return t, nil
}

func (f *fakeTemplateRepo) FindIDByName(_ context.Context, projectID uuid.UUID, name string) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["FindIDByName"]++
	want := strings.ToLower(strings.TrimSpace(name))
	for id, t := range f.rows {
		if t.ProjectID != nil && *t.ProjectID == projectID && strings.ToLower(strings.TrimSpace(t.Name)) == want {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}

func (f *fakeTemplateRepo) CountProject(_ context.Context, projectID uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["CountProject"]++
	n := 0
	for _, t := range f.rows {
		if !t.IsBuiltin && t.ProjectID != nil && *t.ProjectID == projectID {
			n++
		}
	}
	return n, nil
}

func (f *fakeTemplateRepo) Insert(_ context.Context, t reports.ReportTemplate) (reports.ReportTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Insert"]++
	if _, ok := f.rows[t.ID]; ok {
		return reports.ReportTemplate{}, fmt.Errorf("%w: duplicate id", domain.ErrConflict)
	}
	f.rows[t.ID] = t
	return t, nil
}

func (f *fakeTemplateRepo) Update(_ context.Context, t reports.ReportTemplate) (reports.ReportTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Update"]++
	cur, ok := f.rows[t.ID]
	if !ok || cur.IsBuiltin || cur.ProjectID == nil || t.ProjectID == nil || *cur.ProjectID != *t.ProjectID {
		return reports.ReportTemplate{}, fmt.Errorf("%w: report template not found", domain.ErrNotFound)
	}
	f.rows[t.ID] = t
	return t, nil
}

func (f *fakeTemplateRepo) Delete(_ context.Context, projectID, templateID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Delete"]++
	cur, ok := f.rows[templateID]
	if !ok || cur.IsBuiltin || cur.ProjectID == nil || *cur.ProjectID != projectID {
		return fmt.Errorf("%w: report template not found", domain.ErrNotFound)
	}
	delete(f.rows, templateID)
	return nil
}

// addProjectTemplate seeds a project-scoped template directly into the fake.
func (f *fakeTemplateRepo) addProjectTemplate(projectID uuid.UUID, name string) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uuid.New()
	pid := projectID
	f.rows[id] = reports.ReportTemplate{
		ID:           id,
		ProjectID:    &pid,
		Name:         name,
		Description:  "Seeded template.",
		HTMLTemplate: "<html><body>seed</body></html>",
		CreatedBy:    reports.CreatedByUser,
		CreatedAt:    fixedStart,
		UpdatedAt:    fixedStart,
	}
	return id
}

type reportHarness struct {
	svc       *reports.Service
	repo      *fakeReportRepo
	templates *fakeTemplateRepo
	projects  *fakeProjects
	clock     *fakeclock.Clock
}

func newReportHarness() *reportHarness {
	h := &reportHarness{
		repo:      newFakeReportRepo(),
		templates: newFakeTemplateRepo(),
		projects:  &fakeProjects{},
		clock:     fakeclock.New(fixedStart),
	}
	h.svc = reports.NewService(reports.ServiceDeps{
		Repo:      h.repo,
		Templates: h.templates,
		Projects:  h.projects,
		MasterKey: testMasterKey,
		Now:       h.clock.Now,
		Rand:      &seqReader{},
	})
	return h
}

type templateHarness struct {
	svc      *reports.TemplateService
	repo     *fakeTemplateRepo
	projects *fakeProjects
	clock    *fakeclock.Clock
}

func newTemplateHarness() *templateHarness {
	h := &templateHarness{
		repo:     newFakeTemplateRepo(),
		projects: &fakeProjects{},
		clock:    fakeclock.New(fixedStart),
	}
	h.svc = reports.NewTemplateService(h.repo, h.projects, h.clock.Now)
	return h
}
