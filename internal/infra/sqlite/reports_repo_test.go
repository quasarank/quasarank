package sqlite_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
)

var (
	reportT0SQ       = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	reportHTMLWordSQ = regexp.MustCompile(`(?i)\bhtml\b`)
	reportEncWordSQ  = regexp.MustCompile(`(?i)share_token_enc`)
)

const (
	reportHashASQ = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reportHashBSQ = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func openReportsTestSQLite(t *testing.T) (context.Context, *sqlite.DB, reports.ReportRepository, reports.TemplateRepository, uuid.UUID) {
	t.Helper()
	ctx, sdb, _ := openGoogleTestSQLite(t)
	proj := insertGoogleTestProjectSQ(t, ctx, sdb, "example.com", false)
	return ctx, sdb, sqlite.NewReportRepository(sdb), sqlite.NewReportTemplateRepository(sdb), proj
}

func archiveReportProjectSQ(t *testing.T, ctx context.Context, sdb *sqlite.DB, projectID uuid.UUID) {
	t.Helper()
	if _, err := sdb.WriteDB().ExecContext(ctx, `UPDATE projects SET archived_at = ? WHERE id = ?`,
		sqlite.FormatTime(reportT0SQ), projectID.String()); err != nil {
		t.Fatalf("archive project: %v", err)
	}
}

func reportHTMLSQ(body string) string {
	return "<!doctype html><html><body>" + body + "</body></html>"
}

func newReportRecordSQ(projectID uuid.UUID, title, html string, at time.Time) reports.ReportRecord {
	return reports.ReportRecord{
		ReportMetadata: reports.ReportMetadata{
			ID:          uuid.New(),
			ProjectID:   projectID,
			Title:       title,
			Description: "Summary for " + title,
			SizeBytes:   len(html),
			CreatedBy:   reports.CreatedByUser,
			CreatedAt:   at,
			UpdatedAt:   at,
		},
		HTML: html,
	}
}

func mustInsertReportSQ(t *testing.T, ctx context.Context, repo reports.ReportRepository, rec reports.ReportRecord) reports.ReportMetadata {
	t.Helper()
	meta, err := repo.Insert(ctx, rec)
	if err != nil {
		t.Fatalf("Insert(%q): %v", rec.Title, err)
	}
	return meta
}

func TestReportRepository_ListExcludesHTMLAndShareCiphertext(t *testing.T) {
	for name, q := range map[string]string{
		"list":            sqlite.ReportListSQLForTest,
		"metadata":        sqlite.ReportMetadataColumnsForTest,
		"detail_metadata": sqlite.ReportDetailSQLForTest(false),
	} {
		if reportHTMLWordSQ.MatchString(q) {
			t.Fatalf("%s SQL selects html: %s", name, q)
		}
		if reportEncWordSQ.MatchString(q) && name != "detail_metadata" {
			t.Fatalf("%s SQL selects share_token_enc: %s", name, q)
		}
	}
	if !reportHTMLWordSQ.MatchString(sqlite.ReportDetailSQLForTest(true)) {
		t.Fatalf("detail SQL with includeHTML must select html: %s", sqlite.ReportDetailSQLForTest(true))
	}

	ctx, sdb, repo, _, proj := openReportsTestSQLite(t)

	oldest := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "Oldest", reportHTMLSQ("a"), reportT0SQ))
	tieA := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "Tie A", reportHTMLSQ("b"), reportT0SQ.Add(time.Hour)))
	tieB := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "Tie B", reportHTMLSQ("c"), reportT0SQ.Add(time.Hour)))
	newest := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "Newest", reportHTMLSQ("d"), reportT0SQ.Add(2*time.Hour)))

	sharedAt := reportT0SQ.Add(3 * time.Hour)
	if _, err := repo.SetShare(ctx, proj, oldest.ID, reportHashASQ, "enc:v1:ciphertext", sharedAt); err != nil {
		t.Fatalf("SetShare: %v", err)
	}

	got, err := repo.List(ctx, proj, 10, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	hiTie, loTie := tieA.ID, tieB.ID
	if strings.Compare(hiTie.String(), loTie.String()) < 0 {
		hiTie, loTie = loTie, hiTie
	}
	wantOrder := []uuid.UUID{newest.ID, hiTie, loTie, oldest.ID}
	if len(got) != len(wantOrder) {
		t.Fatalf("List returned %d rows, want %d", len(got), len(wantOrder))
	}
	for i, id := range wantOrder {
		if got[i].ID != id {
			t.Fatalf("List[%d] = %s, want %s (updated_at DESC, id DESC)", i, got[i].ID, id)
		}
	}
	last := got[3]
	if !last.Shared || last.SharedAt == nil || !last.SharedAt.Equal(sharedAt) {
		t.Fatalf("shared report listed as Shared=%v SharedAt=%v, want true %v", last.Shared, last.SharedAt, sharedAt)
	}
	if !last.UpdatedAt.Equal(reportT0SQ) {
		t.Fatalf("SetShare changed updated_at to %v", last.UpdatedAt)
	}
	for _, m := range got[:3] {
		if m.Shared || m.SharedAt != nil {
			t.Fatalf("unshared report %s listed as shared", m.ID)
		}
	}

	page, err := repo.List(ctx, proj, 2, 1)
	if err != nil {
		t.Fatalf("List page: %v", err)
	}
	if len(page) != 2 || page[0].ID != hiTie || page[1].ID != loTie {
		t.Fatalf("List(limit 2, offset 1) = %+v, want [%s %s]", page, hiTie, loTie)
	}

	n, err := repo.Count(ctx, proj)
	if err != nil || n != 4 {
		t.Fatalf("Count = %d, %v; want 4", n, err)
	}

	archiveReportProjectSQ(t, ctx, sdb, proj)
	hidden, err := repo.List(ctx, proj, 10, 0)
	if err != nil {
		t.Fatalf("List archived: %v", err)
	}
	if len(hidden) != 0 {
		t.Fatalf("List on archived project returned %d rows, want 0", len(hidden))
	}
}

func TestReportRepository_RoundTripSizeBytesAndShare(t *testing.T) {
	ctx, sdb, repo, _, proj := openReportsTestSQLite(t)
	other := insertGoogleTestProjectSQ(t, ctx, sdb, "example.org", false)

	before, err := repo.SumSizeBytes(ctx)
	if err != nil {
		t.Fatalf("SumSizeBytes: %v", err)
	}

	html := reportHTMLSQ("Visibility review: caf\u00e9, \u65e5\u672c\u8a9e, \u2713 done")
	rec := newReportRecordSQ(proj, "Multi\x00byte Review", html, reportT0SQ)
	skill := "seo-report"
	builtin := uuid.MustParse(reports.BuiltinExecutiveTemplateID)
	rec.Skill = &skill
	rec.TemplateID = &builtin
	rec.CreatedBy = reports.CreatedByMCP
	meta := mustInsertReportSQ(t, ctx, repo, rec)

	if meta.SizeBytes != len([]byte(html)) || meta.SizeBytes == utf8.RuneCountInString(html) {
		t.Fatalf("SizeBytes = %d, want UTF-8 byte length %d", meta.SizeBytes, len([]byte(html)))
	}
	if meta.Title != "Multibyte Review" {
		t.Fatalf("Title = %q, want NUL removed", meta.Title)
	}
	if meta.Skill == nil || *meta.Skill != skill || meta.TemplateID == nil || *meta.TemplateID != builtin {
		t.Fatalf("skill/template not round-tripped: %+v", meta)
	}
	if meta.CreatedBy != reports.CreatedByMCP || !meta.CreatedAt.Equal(reportT0SQ) || !meta.UpdatedAt.Equal(reportT0SQ) {
		t.Fatalf("created_by/timestamps not round-tripped: %+v", meta)
	}
	var stored int
	if err := sdb.ReadDB().QueryRowContext(ctx, `SELECT length(CAST(html AS BLOB)) FROM reports WHERE id = ?`, meta.ID.String()).Scan(&stored); err != nil {
		t.Fatalf("read stored size: %v", err)
	}
	if stored != meta.SizeBytes {
		t.Fatalf("stored html bytes = %d, size_bytes = %d", stored, meta.SizeBytes)
	}

	after, err := repo.SumSizeBytes(ctx)
	if err != nil || after-before != int64(len(html)) {
		t.Fatalf("SumSizeBytes delta = %d, %v; want %d", after-before, err, len(html))
	}

	noHTML, err := repo.GetDetail(ctx, proj, meta.ID, false)
	if err != nil {
		t.Fatalf("GetDetail(false): %v", err)
	}
	if noHTML.HTML != nil || noHTML.ShareTokenEnc != nil || noHTML.ID != meta.ID {
		t.Fatalf("GetDetail(false) = %+v, want metadata only", noHTML)
	}
	withHTML, err := repo.GetDetail(ctx, proj, meta.ID, true)
	if err != nil || withHTML.HTML == nil || *withHTML.HTML != html {
		t.Fatalf("GetDetail(true) html mismatch: %v", err)
	}
	if _, err := repo.GetDetail(ctx, other, meta.ID, true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetDetail from another project = %v, want ErrNotFound", err)
	}

	t1 := reportT0SQ.Add(time.Hour)
	html2 := reportHTMLSQ("rewritten \u00fc")
	upd := rec
	upd.Title = "Rewritten Review"
	upd.Description = ""
	upd.HTML = html2
	upd.SizeBytes = len(html2)
	upd.Skill = nil
	upd.TemplateID = nil
	upd.CreatedBy = reports.CreatedByUser
	upd.CreatedAt = t1
	upd.UpdatedAt = t1
	updated, err := repo.Update(ctx, upd)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !updated.UpdatedAt.Equal(t1) || !updated.CreatedAt.Equal(reportT0SQ) || updated.CreatedBy != reports.CreatedByMCP {
		t.Fatalf("Update timestamps/created_by = %+v, want updated_at bumped, created_* kept", updated)
	}
	if updated.Title != "Rewritten Review" || updated.SizeBytes != len(html2) || updated.Skill != nil || updated.TemplateID != nil {
		t.Fatalf("Update fields not written: %+v", updated)
	}
	wrong := upd
	wrong.ProjectID = other
	if _, err := repo.Update(ctx, wrong); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Update from another project = %v, want ErrNotFound", err)
	}

	t2 := reportT0SQ.Add(2 * time.Hour)
	shared, err := repo.SetShare(ctx, proj, meta.ID, reportHashASQ, "enc:v1:first", t2)
	if err != nil {
		t.Fatalf("SetShare: %v", err)
	}
	if !shared.Shared || shared.SharedAt == nil || !shared.SharedAt.Equal(t2) || !shared.UpdatedAt.Equal(t1) {
		t.Fatalf("SetShare = %+v, want shared at %v with updated_at %v", shared, t2, t1)
	}
	detail, err := repo.GetDetail(ctx, proj, meta.ID, false)
	if err != nil || detail.ShareTokenEnc == nil || *detail.ShareTokenEnc != "enc:v1:first" {
		t.Fatalf("GetDetail share enc = %v, %v", detail.ShareTokenEnc, err)
	}
	doc, err := repo.GetByShareTokenHash(ctx, reportHashASQ)
	if err != nil || doc.ID != meta.ID || doc.ProjectID != proj || doc.HTML != html2 {
		t.Fatalf("GetByShareTokenHash = %+v, %v", doc, err)
	}
	if _, err := repo.SetShare(ctx, other, meta.ID, reportHashBSQ, "enc:v1:x", t2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SetShare from another project = %v, want ErrNotFound", err)
	}

	cleared, err := repo.ClearShare(ctx, proj, meta.ID)
	if err != nil {
		t.Fatalf("ClearShare: %v", err)
	}
	if cleared.Shared || cleared.SharedAt != nil || !cleared.UpdatedAt.Equal(t1) {
		t.Fatalf("ClearShare = %+v, want unshared with updated_at %v", cleared, t1)
	}
	var hash, enc, at *string
	if err := sdb.ReadDB().QueryRowContext(ctx, `SELECT share_token_hash, share_token_enc, shared_at FROM reports WHERE id = ?`,
		meta.ID.String()).Scan(&hash, &enc, &at); err != nil {
		t.Fatalf("read share columns: %v", err)
	}
	if hash != nil || enc != nil || at != nil {
		t.Fatalf("ClearShare left share columns: %v %v %v", hash, enc, at)
	}
	if _, err := repo.ClearShare(ctx, proj, meta.ID); err != nil {
		t.Fatalf("ClearShare is not idempotent: %v", err)
	}
	if _, err := repo.GetByShareTokenHash(ctx, reportHashASQ); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetByShareTokenHash after clear = %v, want ErrNotFound", err)
	}
	if _, err := repo.ClearShare(ctx, other, meta.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("ClearShare from another project = %v, want ErrNotFound", err)
	}

	if _, err := repo.SetShare(ctx, proj, meta.ID, reportHashBSQ, "enc:v1:second", t2); err != nil {
		t.Fatalf("re-share: %v", err)
	}
	if doc, err := repo.GetDocumentByID(ctx, meta.ID); err != nil || doc.HTML != html2 {
		t.Fatalf("GetDocumentByID = %+v, %v", doc, err)
	}
	archiveReportProjectSQ(t, ctx, sdb, proj)
	if _, err := repo.GetByShareTokenHash(ctx, reportHashBSQ); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetByShareTokenHash on archived project = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetDocumentByID(ctx, meta.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetDocumentByID on archived project = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetDetail(ctx, proj, meta.ID, true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetDetail on archived project = %v, want ErrNotFound", err)
	}

	if err := repo.Delete(ctx, other, meta.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Delete from another project = %v, want ErrNotFound", err)
	}
	if err := repo.Delete(ctx, proj, meta.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := repo.Delete(ctx, proj, meta.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second Delete = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetDocumentByID(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetDocumentByID unknown = %v, want ErrNotFound", err)
	}
}

func TestReportRepository_UniqueTitleMapsConflict(t *testing.T) {
	ctx, _, repo, _, proj := openReportsTestSQLite(t)

	first := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "Quarterly Review", reportHTMLSQ("q"), reportT0SQ))
	dup := newReportRecordSQ(proj, "  quarterly REVIEW ", reportHTMLSQ("q2"), reportT0SQ)
	if _, err := repo.Insert(ctx, dup); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate title Insert = %v, want ErrConflict", err)
	}

	id, ok, err := repo.FindIDByTitle(ctx, proj, "QUARTERLY review")
	if err != nil || !ok || id != first.ID {
		t.Fatalf("FindIDByTitle = %s, %v, %v; want %s", id, ok, err, first.ID)
	}
	if _, ok, err := repo.FindIDByTitle(ctx, proj, "Missing"); err != nil || ok {
		t.Fatalf("FindIDByTitle missing = %v, %v; want false, nil", ok, err)
	}

	second := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "Monthly Review", reportHTMLSQ("m"), reportT0SQ))
	upd := newReportRecordSQ(proj, "Quarterly Review ", reportHTMLSQ("m2"), reportT0SQ.Add(time.Minute))
	upd.ID = second.ID
	if _, err := repo.Update(ctx, upd); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate title Update = %v, want ErrConflict", err)
	}

	if _, err := repo.SetShare(ctx, proj, first.ID, reportHashASQ, "enc:v1:a", reportT0SQ); err != nil {
		t.Fatalf("SetShare: %v", err)
	}
	if _, err := repo.SetShare(ctx, proj, second.ID, reportHashASQ, "enc:v1:b", reportT0SQ); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate share hash = %v, want ErrConflict", err)
	}

	badTemplate := newReportRecordSQ(proj, "Template Miss", reportHTMLSQ("t"), reportT0SQ)
	missing := uuid.New()
	badTemplate.TemplateID = &missing
	if _, err := repo.Insert(ctx, badTemplate); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown template Insert = %v, want ErrNotFound", err)
	}
	if _, err := repo.Insert(ctx, newReportRecordSQ(uuid.New(), "Project Miss", reportHTMLSQ("p"), reportT0SQ)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown project Insert = %v, want ErrNotFound", err)
	}
}

func TestReportRepository_HTMLAtByteCapRoundTrips(t *testing.T) {
	ctx, _, repo, _, proj := openReportsTestSQLite(t)

	prefix, suffix := "<html><body>", "</body></html>"
	room := reports.MaxReportHTMLBytes - len(prefix) - len(suffix)
	body := strings.Repeat("\u65e5", room/3) + strings.Repeat("a", room%3)
	html := prefix + body + suffix
	if len(html) != reports.MaxReportHTMLBytes {
		t.Fatalf("fixture is %d bytes, want %d", len(html), reports.MaxReportHTMLBytes)
	}

	meta := mustInsertReportSQ(t, ctx, repo, newReportRecordSQ(proj, "At Cap", html, reportT0SQ))
	if meta.SizeBytes != 512000 {
		t.Fatalf("SizeBytes = %d, want 512000", meta.SizeBytes)
	}
	got, err := repo.GetDetail(ctx, proj, meta.ID, true)
	if err != nil || got.HTML == nil || *got.HTML != html {
		t.Fatalf("GetDetail at cap did not round-trip: %v", err)
	}

	over := newReportRecordSQ(proj, "Over Cap", html+"a", reportT0SQ)
	if _, err := repo.Insert(ctx, over); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("Insert over the byte cap = %v, want ErrValidation from the CHECK", err)
	}
}

func TestTemplateRepository_ListVisibleOrderAndCount(t *testing.T) {
	ctx, sdb, _, repo, proj := openReportsTestSQLite(t)
	other := insertGoogleTestProjectSQ(t, ctx, sdb, "example.net", false)

	builtins := []uuid.UUID{
		uuid.MustParse("00000000-0000-4000-8000-000000000001"),
		uuid.MustParse("00000000-0000-4000-8000-000000000002"),
		uuid.MustParse("00000000-0000-4000-8000-000000000003"),
	}

	fresh, err := repo.ListVisible(ctx, proj)
	if err != nil {
		t.Fatalf("ListVisible: %v", err)
	}
	if len(fresh) != 3 {
		t.Fatalf("ListVisible on a fresh project returned %d templates, want 3 built-ins", len(fresh))
	}
	for i, tmpl := range fresh {
		if tmpl.ID != builtins[i] || !tmpl.IsBuiltin || tmpl.ProjectID != nil || tmpl.CreatedBy != reports.CreatedBySystem {
			t.Fatalf("built-in %d = %+v, want %s", i, tmpl, builtins[i])
		}
		if tmpl.HTMLTemplate == "" || tmpl.Name == "" || tmpl.CreatedAt.IsZero() {
			t.Fatalf("built-in %d missing fields: %+v", i, tmpl)
		}
	}

	pid := proj
	newTmpl := func(name string, at time.Time) reports.ReportTemplate {
		return reports.ReportTemplate{
			ID:           uuid.New(),
			ProjectID:    &pid,
			Name:         name,
			Description:  "Description of " + name,
			Instructions: "Lead with the GEO findings.",
			HTMLTemplate: "<html><body>{{content}}</body></html>",
			CreatedBy:    reports.CreatedByUser,
			CreatedAt:    at,
			UpdatedAt:    at,
		}
	}

	older, err := repo.Insert(ctx, newTmpl("Weekly\x00 Brief", reportT0SQ))
	if err != nil {
		t.Fatalf("Insert older: %v", err)
	}
	if older.Name != "Weekly Brief" || older.IsBuiltin || older.ProjectID == nil || *older.ProjectID != proj {
		t.Fatalf("Insert = %+v, want sanitized project template", older)
	}
	newer, err := repo.Insert(ctx, newTmpl("Board Pack", reportT0SQ.Add(time.Hour)))
	if err != nil {
		t.Fatalf("Insert newer: %v", err)
	}
	if _, err := repo.Insert(ctx, newTmpl(" board PACK", reportT0SQ)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate template name = %v, want ErrConflict", err)
	}

	visible, err := repo.ListVisible(ctx, proj)
	if err != nil {
		t.Fatalf("ListVisible: %v", err)
	}
	wantOrder := append(append([]uuid.UUID{}, builtins...), newer.ID, older.ID)
	if len(visible) != len(wantOrder) {
		t.Fatalf("ListVisible returned %d templates, want %d", len(visible), len(wantOrder))
	}
	for i, id := range wantOrder {
		if visible[i].ID != id {
			t.Fatalf("ListVisible[%d] = %s, want %s", i, visible[i].ID, id)
		}
	}
	if otherVisible, err := repo.ListVisible(ctx, other); err != nil || len(otherVisible) != 3 {
		t.Fatalf("ListVisible on another project = %d, %v; want only the 3 built-ins", len(otherVisible), err)
	}

	n, err := repo.CountProject(ctx, proj)
	if err != nil || n != 2 {
		t.Fatalf("CountProject = %d, %v; want 2 (built-ins excluded)", n, err)
	}

	if id, ok, err := repo.FindIDByName(ctx, proj, "WEEKLY brief"); err != nil || !ok || id != older.ID {
		t.Fatalf("FindIDByName = %s, %v, %v; want %s", id, ok, err, older.ID)
	}
	if _, ok, err := repo.FindIDByName(ctx, proj, fresh[0].Name); err != nil || ok {
		t.Fatalf("FindIDByName matched a built-in: %v, %v", ok, err)
	}

	got, err := repo.Get(ctx, builtins[0])
	if err != nil || !got.IsBuiltin {
		t.Fatalf("Get built-in = %+v, %v", got, err)
	}
	if _, err := repo.Get(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Get unknown = %v, want ErrNotFound", err)
	}

	t2 := reportT0SQ.Add(2 * time.Hour)
	edit := older
	edit.Name = "Weekly Brief v2"
	edit.Instructions = ""
	edit.UpdatedAt = t2
	updated, err := repo.Update(ctx, edit)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "Weekly Brief v2" || updated.Instructions != "" || !updated.UpdatedAt.Equal(t2) || !updated.CreatedAt.Equal(reportT0SQ) {
		t.Fatalf("Update = %+v", updated)
	}
	builtinEdit := fresh[0]
	builtinEdit.ProjectID = &pid
	builtinEdit.UpdatedAt = t2
	if _, err := repo.Update(ctx, builtinEdit); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Update of a built-in = %v, want ErrNotFound", err)
	}

	if err := repo.Delete(ctx, proj, builtins[0]); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("project-scoped Delete of a built-in = %v, want ErrNotFound", err)
	}
	if err := repo.Delete(ctx, other, older.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Delete from another project = %v, want ErrNotFound", err)
	}
	if err := repo.Delete(ctx, proj, older.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := repo.Get(ctx, older.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
	}
	if n, err := repo.CountProject(ctx, proj); err != nil || n != 1 {
		t.Fatalf("CountProject after Delete = %d, %v; want 1", n, err)
	}
}

func TestTemplateRepository_HTMLTemplateAtRuneCapRoundTrips(t *testing.T) {
	ctx, _, _, repo, proj := openReportsTestSQLite(t)

	prefix, suffix := "<html><body>", "</body></html>"
	room := reports.MaxTemplateHTMLRunes - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix)
	html := prefix + strings.Repeat("\u00e9\u65e5", room/2) + strings.Repeat("x", room%2) + suffix
	if n := utf8.RuneCountInString(html); n != reports.MaxTemplateHTMLRunes {
		t.Fatalf("fixture is %d runes, want %d", n, reports.MaxTemplateHTMLRunes)
	}

	pid := proj
	tmpl := reports.ReportTemplate{
		ID:           uuid.New(),
		ProjectID:    &pid,
		Name:         "At Cap",
		Description:  "Template at the rune cap",
		HTMLTemplate: html,
		CreatedBy:    reports.CreatedByMCP,
		CreatedAt:    reportT0SQ,
		UpdatedAt:    reportT0SQ,
	}
	if _, err := repo.Insert(ctx, tmpl); err != nil {
		t.Fatalf("Insert at the rune cap: %v", err)
	}
	got, err := repo.Get(ctx, tmpl.ID)
	if err != nil || got.HTMLTemplate != html || got.CreatedBy != reports.CreatedByMCP {
		t.Fatalf("Get at the rune cap did not round-trip: %v", err)
	}

	over := tmpl
	over.ID = uuid.New()
	over.Name = "Over Cap"
	over.HTMLTemplate = html[:len(html)-len(suffix)] + "y" + suffix
	if _, err := repo.Insert(ctx, over); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("Insert over the rune cap = %v, want ErrValidation from the CHECK", err)
	}
}
