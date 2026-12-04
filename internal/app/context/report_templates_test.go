package projctx_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
)

var execTemplate = projctx.ReportTemplateSummary{
	ID:          uuid.MustParse("00000000-0000-4000-8000-000000000001"),
	Name:        "Executive B2B SEO/GEO Brief",
	Description: "High-level B2B organic and AI search KPI scorecard, top wins, and prioritized next actions for leadership.",
}

const execTemplateLine = "- Executive B2B SEO/GEO Brief: High-level B2B organic and AI search KPI scorecard, top wins, and prioritized next actions for leadership. [id: 00000000-0000-4000-8000-000000000001]"

// fakeContextStore returns a fixed context from every read and write path.
type fakeContextStore struct {
	ctx projctx.ProjectContext
}

func (f *fakeContextStore) GetContext(context.Context, uuid.UUID) (projctx.ProjectContext, error) {
	return f.ctx, nil
}

func (f *fakeContextStore) ApplyPatchBatch(context.Context, uuid.UUID, string, func(projctx.CurrentState) ([]projctx.ResolvedOp, error)) (projctx.ProjectContext, error) {
	return f.ctx, nil
}

func (f *fakeContextStore) SaveOnboarding(context.Context, uuid.UUID, string, func(projects.Project, projctx.CurrentState) (projctx.OnboardingProjectPatch, []projctx.ResolvedOp, error)) (projects.Project, projctx.ProjectContext, error) {
	return projects.Project{Name: "Acme"}, f.ctx, nil
}

func (f *fakeContextStore) SaveWebsiteSetup(context.Context, uuid.UUID, string, func(projects.Project, []projctx.Competitor) (projctx.WebsiteSetupStoreInput, bool, error)) (projects.Project, bool, error) {
	return projects.Project{}, false, nil
}

// fakeTemplateLister implements projctx.ReportTemplateLister with a call counter.
type fakeTemplateLister struct {
	mu        sync.Mutex
	summaries []projctx.ReportTemplateSummary
	err       error
	calls     int
	lastID    uuid.UUID
}

func (f *fakeTemplateLister) ListTemplateSummaries(_ context.Context, projectID uuid.UUID) ([]projctx.ReportTemplateSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastID = projectID
	if f.err != nil {
		return nil, f.err
	}
	return f.summaries, nil
}

func baseContext() projctx.ProjectContext {
	return projctx.ProjectContext{
		Sections:        []projctx.Section{},
		MissingSections: projctx.CanonicalSectionKeys,
		CustomSections:  []projctx.CustomSection{},
		Competitors:     []projctx.Competitor{},
		KeyPages:        []projctx.KeyPage{},
		ResearchLog:     []projctx.ResearchLogEntry{},
	}
}

func TestGetContext_ReportTemplatesNilSafeAndInjected(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	store := &fakeContextStore{ctx: baseContext()}

	// Without the option the field is an empty, non-nil slice.
	plain := projctx.NewService(store, nil)
	got, err := plain.GetContext(ctx, pid)
	if err != nil {
		t.Fatalf("GetContext without lister: %v", err)
	}
	if got.ReportTemplates == nil || len(got.ReportTemplates) != 0 {
		t.Fatalf("ReportTemplates = %#v, want empty non-nil slice", got.ReportTemplates)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"report_templates":[]`) {
		t.Fatalf("JSON %s missing \"report_templates\":[]", raw)
	}

	// A lister returning nil still yields [].
	nilLister := &fakeTemplateLister{}
	got, err = projctx.NewService(store, nil, projctx.WithReportTemplates(nilLister)).GetContext(ctx, pid)
	if err != nil || got.ReportTemplates == nil {
		t.Fatalf("nil lister result: %#v, %v", got.ReportTemplates, err)
	}

	lister := &fakeTemplateLister{summaries: []projctx.ReportTemplateSummary{execTemplate}}
	svc := projctx.NewService(store, nil, projctx.WithReportTemplates(lister))
	got, err = svc.GetContext(ctx, pid)
	if err != nil {
		t.Fatalf("GetContext with lister: %v", err)
	}
	if len(got.ReportTemplates) != 1 || got.ReportTemplates[0] != execTemplate {
		t.Fatalf("ReportTemplates = %#v", got.ReportTemplates)
	}
	if lister.calls != 1 || lister.lastID != pid {
		t.Fatalf("lister calls=%d lastID=%s", lister.calls, lister.lastID)
	}
	raw, err = json.Marshal(got.ReportTemplates[0])
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	want := `{"id":"00000000-0000-4000-8000-000000000001","name":"Executive B2B SEO/GEO Brief","description":"High-level B2B organic and AI search KPI scorecard, top wins, and prioritized next actions for leadership."}`
	if string(raw) != want {
		t.Fatalf("summary JSON = %s, want %s", raw, want)
	}

	boom := errors.New("lister failed")
	failing := projctx.NewService(store, nil, projctx.WithReportTemplates(&fakeTemplateLister{err: boom}))
	if _, err := failing.GetContext(ctx, pid); !errors.Is(err, boom) {
		t.Fatalf("lister error must propagate, got %v", err)
	}
}

func TestUpdateProjectContext_DigestKeepsReportTemplates(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	store := &fakeContextStore{ctx: baseContext()}
	lister := &fakeTemplateLister{summaries: []projctx.ReportTemplateSummary{execTemplate}}
	svc := projctx.NewService(store, nil, projctx.WithReportTemplates(lister))

	updated, err := svc.Update(ctx, pid, []projctx.PatchOp{{Op: projctx.OpSetBrandName, BrandName: ptr("Acme")}}, "user")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(updated.ReportTemplates) != 1 || updated.ReportTemplates[0] != execTemplate {
		t.Fatalf("Update response ReportTemplates = %#v", updated.ReportTemplates)
	}
	if !strings.Contains(projctx.RenderMarkdownDigest(updated), "## Report templates\n\n"+execTemplateLine+"\n") {
		t.Fatalf("Update digest lost the report templates:\n%s", projctx.RenderMarkdownDigest(updated))
	}

	_, onboarded, err := svc.SaveOnboarding(ctx, pid, projctx.OnboardingSaveInput{Domain: "acme.com"}, "user")
	if err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}
	if len(onboarded.ReportTemplates) != 1 || onboarded.ReportTemplates[0] != execTemplate {
		t.Fatalf("SaveOnboarding response ReportTemplates = %#v", onboarded.ReportTemplates)
	}
	if !strings.Contains(projctx.RenderMarkdownDigest(onboarded), execTemplateLine) {
		t.Fatalf("SaveOnboarding digest lost the report templates")
	}
	if lister.calls != 2 {
		t.Fatalf("lister calls = %d, want 2", lister.calls)
	}

	// Without a lister both write paths still answer with [].
	plain := projctx.NewService(store, nil)
	if c, err := plain.Update(ctx, pid, []projctx.PatchOp{{Op: projctx.OpSetBrandName, BrandName: ptr("Acme")}}, "user"); err != nil || c.ReportTemplates == nil {
		t.Fatalf("plain Update: %#v, %v", c.ReportTemplates, err)
	}
	if _, c, err := plain.SaveOnboarding(ctx, pid, projctx.OnboardingSaveInput{Domain: "acme.com"}, "user"); err != nil || c.ReportTemplates == nil {
		t.Fatalf("plain SaveOnboarding: %#v, %v", c.ReportTemplates, err)
	}

}

// TestWritePaths_ListerFailureDegradesToEmptyTemplates pins the fix-round-1
// ruling: after a committed Update or SaveOnboarding, a lister failure never
// fails the call. The response carries report_templates: [] and one warning is
// logged with the project id and error only. The read path still propagates.
func TestWritePaths_ListerFailureDegradesToEmptyTemplates(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	store := &fakeContextStore{ctx: baseContext()}
	boom := errors.New("lister failed")
	lister := &fakeTemplateLister{err: boom}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := projctx.NewService(store, nil, projctx.WithReportTemplates(lister), projctx.WithLogger(logger))

	updated, err := svc.Update(ctx, pid, []projctx.PatchOp{{Op: projctx.OpSetBrandName, BrandName: ptr("Acme")}}, "user")
	if err != nil {
		t.Fatalf("Update must not fail on a lister error after the write committed: %v", err)
	}
	assertEmptyTemplatesJSON(t, "Update", updated)

	proj, onboarded, err := svc.SaveOnboarding(ctx, pid, projctx.OnboardingSaveInput{Domain: "acme.com"}, "user")
	if err != nil {
		t.Fatalf("SaveOnboarding must not fail on a lister error after the write committed: %v", err)
	}
	if proj.Name != "Acme" {
		t.Fatalf("SaveOnboarding must return the committed project, got %+v", proj)
	}
	assertEmptyTemplatesJSON(t, "SaveOnboarding", onboarded)

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want exactly one warning per write (2), got %d:\n%s", len(lines), logs.String())
	}
	for _, line := range lines {
		if !strings.Contains(line, "level=WARN") || !strings.Contains(line, pid.String()) || !strings.Contains(line, "lister failed") {
			t.Fatalf("warning must carry level, project id and error: %s", line)
		}
	}

	if _, err := svc.GetContext(ctx, pid); !errors.Is(err, boom) {
		t.Fatalf("GetContext must still propagate the lister error, got %v", err)
	}
	if lister.calls != 3 {
		t.Fatalf("lister calls = %d, want 3", lister.calls)
	}
}

func assertEmptyTemplatesJSON(t *testing.T, name string, c projctx.ProjectContext) {
	t.Helper()
	if c.ReportTemplates == nil || len(c.ReportTemplates) != 0 {
		t.Fatalf("%s: ReportTemplates = %#v, want empty non-nil slice", name, c.ReportTemplates)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("%s: marshal: %v", name, err)
	}
	if !strings.Contains(string(raw), `"report_templates":[]`) {
		t.Fatalf("%s: JSON %s missing \"report_templates\":[]", name, raw)
	}
}

func TestRenderMarkdownDigest_ReportTemplatesSection(t *testing.T) {
	logID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	digest := projctx.RenderMarkdownDigest(projctx.ProjectContext{
		ResearchLog: []projctx.ResearchLogEntry{
			{ID: logID, EntryDate: "2026-08-15", Summary: "Keyword research.", CreatedBy: "sam"},
		},
		ReportTemplates: []projctx.ReportTemplateSummary{
			execTemplate,
			{ID: uuid.MustParse("00000000-0000-4000-8000-000000000002"), Name: "Technical Audit Action Plan", Description: "Prioritized crawl defects."},
		},
	})
	want := strings.Join([]string{
		"## Research log (1 entry)",
		"",
		"- 2026-08-15: Keyword research. [id: 11111111-2222-3333-4444-555555555555]",
		"",
		"## Report templates",
		"",
		execTemplateLine,
		"- Technical Audit Action Plan: Prioritized crawl defects. [id: 00000000-0000-4000-8000-000000000002]",
		"",
		"Missing sections: none",
	}, "\n")
	if !strings.HasSuffix(digest, want) {
		t.Fatalf("digest tail mismatch:\n--- got ---\n%s\n--- want suffix ---\n%s", digest, want)
	}

	empty := projctx.RenderMarkdownDigest(projctx.ProjectContext{})
	if !strings.HasSuffix(empty, "## Research log\n\n_Empty_\n\n## Report templates\n\n_Empty_\n\nMissing sections: none") {
		t.Fatalf("empty digest tail mismatch:\n%s", empty)
	}
}
