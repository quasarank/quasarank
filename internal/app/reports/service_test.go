package reports_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
)

const validHTML = "<html><body><p>ok</p></body></html>"

var tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

func strPtr(s string) *string { return &s }

func saveInput(projectID uuid.UUID, title string) reports.SaveReportInput {
	return reports.SaveReportInput{
		ProjectID: projectID,
		Title:     title,
		HTML:      validHTML,
		CreatedBy: reports.CreatedByUser,
	}
}

func mustSave(t *testing.T, svc *reports.Service, in reports.SaveReportInput) reports.ReportMetadata {
	t.Helper()
	meta, _, err := svc.Save(context.Background(), in)
	if err != nil {
		t.Fatalf("Save(%q) failed: %v", in.Title, err)
	}
	return meta
}

func TestReportService_SaveValidationCaps(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	expectErr := func(name string, in reports.SaveReportInput, target error, substrings ...string) {
		t.Helper()
		_, _, err := h.svc.Save(ctx, in)
		if !errors.Is(err, target) {
			t.Fatalf("%s: err = %v, want %v", name, err, target)
		}
		for _, s := range substrings {
			if !strings.Contains(err.Error(), s) {
				t.Fatalf("%s: err %q missing %q", name, err.Error(), s)
			}
		}
	}

	expectErr("empty title", saveInput(pid, "   "), domain.ErrValidation)
	expectErr("121-rune user title", saveInput(pid, strings.Repeat("t", 121)), domain.ErrValidation)

	mcp160 := saveInput(pid, strings.Repeat("m", 160))
	mcp160.CreatedBy = reports.CreatedByMCP
	if _, created, err := h.svc.Save(ctx, mcp160); err != nil || !created {
		t.Fatalf("160-rune mcp title: created=%v err=%v", created, err)
	}
	mcp161 := saveInput(pid, strings.Repeat("n", 161))
	mcp161.CreatedBy = reports.CreatedByMCP
	expectErr("161-rune mcp title", mcp161, domain.ErrValidation)

	user120 := saveInput(pid, strings.Repeat("u", 120))
	if _, _, err := h.svc.Save(ctx, user120); err != nil {
		t.Fatalf("120-rune user title: %v", err)
	}

	longDesc := saveInput(pid, "Desc cap")
	longDesc.Description = strings.Repeat("d", 2501)
	expectErr("2501-rune description", longDesc, domain.ErrValidation)

	longSkill := saveInput(pid, "Skill cap")
	longSkill.Skill = reports.Patch[string]{Set: true, Value: strPtr(strings.Repeat("s", 65))}
	expectErr("65-rune skill", longSkill, domain.ErrValidation)

	badAuthor := saveInput(pid, "Author")
	badAuthor.CreatedBy = reports.CreatedBy("system")
	expectErr("unsupported author", badAuthor, domain.ErrValidation)

	otherProject := uuid.New()
	foreignTemplate := h.templates.addProjectTemplate(otherProject, "Foreign")
	foreign := saveInput(pid, "Foreign template")
	foreign.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: &foreignTemplate}
	expectErr("template from another project", foreign, domain.ErrNotFound)

	missing := uuid.New()
	unknown := saveInput(pid, "Unknown template")
	unknown.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: &missing}
	expectErr("unknown template", unknown, domain.ErrNotFound)

	builtin := saveInput(pid, "Builtin template")
	builtin.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: &builtinAuditID}
	if _, _, err := h.svc.Save(ctx, builtin); err != nil {
		t.Fatalf("built-in template should be accepted: %v", err)
	}

	truncated := saveInput(pid, "Truncated")
	truncated.HTML = "<html><body><p>cut off"
	expectErr("missing </html>", truncated, domain.ErrValidation, "end with </html>", "template literal")

	noHTML := saveInput(pid, "No html tag")
	noHTML.HTML = "<body>hi</body></html>"
	expectErr("missing <html", noHTML, domain.ErrValidation)

	empty := saveInput(pid, "Empty html")
	empty.HTML = ""
	expectErr("empty html", empty, domain.ErrValidation)

	backticks := saveInput(pid, "Backticks")
	backticks.HTML = "<HTML><body><pre>x := `a ${b}`</pre></body></HTML>\n "
	meta, created, err := h.svc.Save(ctx, backticks)
	if err != nil || !created {
		t.Fatalf("backtick HTML: created=%v err=%v", created, err)
	}
	row, err := h.repo.GetDetail(ctx, pid, meta.ID, true)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if *row.HTML != backticks.HTML {
		t.Fatalf("stored HTML must be byte-for-byte: got %q", *row.HTML)
	}
	if meta.SizeBytes != len(backticks.HTML) {
		t.Fatalf("SizeBytes = %d, want %d", meta.SizeBytes, len(backticks.HTML))
	}
	if meta.CreatedBy != reports.CreatedByUser || !meta.CreatedAt.Equal(fixedStart) || !meta.UpdatedAt.Equal(fixedStart) {
		t.Fatalf("unexpected stamps: %+v", meta)
	}
}

func TestReportService_ByteCapCountsUTF8Bytes(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	const shell = len("<html><body>") + len("</body></html>")
	// "é" is 2 UTF-8 bytes; pad with one ASCII byte if the remainder is odd.
	n := (reports.MaxReportHTMLBytes - shell) / 2
	pad := strings.Repeat("a", (reports.MaxReportHTMLBytes-shell)%2)
	atCap := "<html><body>" + strings.Repeat("é", n) + pad + "</body></html>"
	if len(atCap) != 512000 {
		t.Fatalf("fixture is %d bytes, want 512000", len(atCap))
	}

	in := saveInput(pid, "At cap")
	in.HTML = atCap
	meta, _, err := h.svc.Save(ctx, in)
	if err != nil {
		t.Fatalf("512,000-byte HTML rejected: %v", err)
	}
	if meta.SizeBytes != 512000 {
		t.Fatalf("SizeBytes = %d, want 512000", meta.SizeBytes)
	}

	over := saveInput(pid, "Over cap")
	over.HTML = "<html><body>" + strings.Repeat("é", n) + pad + "a</body></html>"
	_, _, err = h.svc.Save(ctx, over)
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("512,001-byte HTML: err = %v, want ErrValidation", err)
	}
	for _, want := range []string{"501 KiB", "500 KiB (512,000 bytes)"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("over-cap error %q missing %q", err.Error(), want)
		}
	}

	if size, err := reports.ValidateReportHTML(over.HTML); err == nil || size != 512001 {
		t.Fatalf("ValidateReportHTML(over) = %d, %v", size, err)
	}

	nul := saveInput(pid, "Nul byte")
	nul.HTML = "<html><body>a\x00b</body></html>"
	meta, _, err = h.svc.Save(ctx, nul)
	if err != nil {
		t.Fatalf("NUL HTML: %v", err)
	}
	clean := "<html><body>ab</body></html>"
	if meta.SizeBytes != len(clean) {
		t.Fatalf("SizeBytes = %d, want %d (after SanitizeNUL)", meta.SizeBytes, len(clean))
	}
	row, err := h.repo.GetDetail(ctx, pid, meta.ID, true)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if *row.HTML != clean {
		t.Fatalf("stored HTML = %q, want %q", *row.HTML, clean)
	}

	// A NUL byte exactly at the cap boundary is stripped before measuring.
	nulAtCap := saveInput(pid, "Nul at cap")
	nulAtCap.HTML = atCap[:20] + "\x00" + atCap[20:]
	if meta, _, err := h.svc.Save(ctx, nulAtCap); err != nil || meta.SizeBytes != 512000 {
		t.Fatalf("NUL at cap: size=%d err=%v", meta.SizeBytes, err)
	}
}

func TestReportService_OverwritePreservesSkillAndTemplate(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	in := saveInput(pid, "Weekly audit")
	in.CreatedBy = reports.CreatedByMCP
	in.Skill = reports.Patch[string]{Set: true, Value: strPtr("seo-audit")}
	in.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: &builtinAuditID}
	first, created, err := h.svc.Save(ctx, in)
	if err != nil || !created {
		t.Fatalf("create: created=%v err=%v", created, err)
	}

	h.clock.Advance(time.Hour)
	overwrite := reports.SaveReportInput{
		ProjectID: pid,
		ReportID:  &first.ID,
		Title:     "Weekly audit",
		HTML:      "<html><body>v2</body></html>",
		CreatedBy: reports.CreatedByUser,
	}
	second, created, err := h.svc.Save(ctx, overwrite)
	if err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if created {
		t.Fatalf("overwrite must return created=false")
	}
	if second.ID != first.ID {
		t.Fatalf("overwrite changed id: %s -> %s", first.ID, second.ID)
	}
	if second.Skill == nil || *second.Skill != "seo-audit" {
		t.Fatalf("skill not preserved: %v", second.Skill)
	}
	if second.TemplateID == nil || *second.TemplateID != builtinAuditID {
		t.Fatalf("template not preserved: %v", second.TemplateID)
	}
	if second.CreatedBy != reports.CreatedByMCP {
		t.Fatalf("created_by = %q, want mcp (kept from create)", second.CreatedBy)
	}
	if !second.CreatedAt.Equal(fixedStart) || !second.UpdatedAt.Equal(fixedStart.Add(time.Hour)) {
		t.Fatalf("timestamps: created=%v updated=%v", second.CreatedAt, second.UpdatedAt)
	}
	if second.SizeBytes != len("<html><body>v2</body></html>") {
		t.Fatalf("size not updated: %d", second.SizeBytes)
	}

	clear := overwrite
	clear.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: nil}
	third, _, err := h.svc.Save(ctx, clear)
	if err != nil {
		t.Fatalf("clear template: %v", err)
	}
	if third.TemplateID != nil {
		t.Fatalf("template not cleared: %v", third.TemplateID)
	}
	if third.Skill == nil || *third.Skill != "seo-audit" {
		t.Fatalf("skill must survive a template clear: %v", third.Skill)
	}

	missing := uuid.New()
	ghost := overwrite
	ghost.ReportID = &missing
	if _, _, err := h.svc.Save(ctx, ghost); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("overwrite unknown report: err = %v, want ErrNotFound", err)
	}
}

func TestReportService_DuplicateTitleConflictNamesExistingID(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	existing := mustSave(t, h.svc, saveInput(pid, "Weekly SEO"))

	_, _, err := h.svc.Save(ctx, saveInput(pid, " weekly seo "))
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate title: err = %v, want ErrConflict", err)
	}
	if !strings.Contains(err.Error(), existing.ID.String()) {
		t.Fatalf("conflict error %q must name existing id %s", err.Error(), existing.ID)
	}

	other := mustSave(t, h.svc, saveInput(pid, "Monthly SEO"))
	rename := saveInput(pid, "weekly SEO")
	rename.ReportID = &other.ID
	if _, _, err := h.svc.Save(ctx, rename); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("renaming onto an existing title: err = %v, want ErrConflict", err)
	}

	same := saveInput(pid, "Weekly SEO")
	same.ReportID = &existing.ID
	if _, created, err := h.svc.Save(ctx, same); err != nil || created {
		t.Fatalf("overwrite same report with same title: created=%v err=%v", created, err)
	}

	// The same title in another project is allowed.
	if _, _, err := h.svc.Save(ctx, saveInput(uuid.New(), "Weekly SEO")); err != nil {
		t.Fatalf("same title in another project: %v", err)
	}
}

func TestReportService_ProjectAndWorkspaceCaps(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	existing := mustSave(t, h.svc, saveInput(pid, "Existing"))

	full := reports.MaxReportsPerProject
	h.repo.countOverride = &full
	if _, _, err := h.svc.Save(ctx, saveInput(pid, "One too many")); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("create at 10,000 reports: err = %v, want ErrValidation", err)
	}
	upd := saveInput(pid, "Existing")
	upd.ReportID = &existing.ID
	if _, _, err := h.svc.Save(ctx, upd); err != nil {
		t.Fatalf("update at 10,000 reports must pass: %v", err)
	}
	h.repo.countOverride = nil

	sum := int64(4_999_999_990)
	h.repo.sumOverride = &sum
	twenty := saveInput(pid, "Twenty bytes")
	twenty.HTML = "<html>1234567</html>"
	if len(twenty.HTML) != 20 {
		t.Fatalf("fixture is %d bytes, want 20", len(twenty.HTML))
	}
	if _, _, err := h.svc.Save(ctx, twenty); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("workspace cap on create: err = %v, want ErrValidation", err)
	}

	// Seed a 100-byte report, then grow it to 105 bytes at a 4,999,999,996-byte total.
	h.repo.sumOverride = nil
	hundred := saveInput(pid, "Hundred")
	hundred.HTML = "<html>" + strings.Repeat("x", 100-len("<html></html>")) + "</html>"
	base := mustSave(t, h.svc, hundred)
	if base.SizeBytes != 100 {
		t.Fatalf("fixture is %d bytes, want 100", base.SizeBytes)
	}
	sum = 4_999_999_996
	h.repo.sumOverride = &sum
	grow := hundred
	grow.ReportID = &base.ID
	grow.HTML = "<html>" + strings.Repeat("x", 105-len("<html></html>")) + "</html>"
	if _, _, err := h.svc.Save(ctx, grow); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("workspace cap on update: err = %v, want ErrValidation", err)
	}
	same := hundred
	same.ReportID = &base.ID
	if _, _, err := h.svc.Save(ctx, same); err != nil {
		t.Fatalf("same-size update under the cap must pass: %v", err)
	}
}

func TestReportService_ShareTokenEncryptedIdempotentRotateUnshare(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()
	meta := mustSave(t, h.svc, saveInput(pid, "Shared report"))

	h.clock.Advance(time.Minute)
	first, err := h.svc.ShareReport(ctx, pid, meta.ID, false)
	if err != nil {
		t.Fatalf("ShareReport: %v", err)
	}
	if first.AlreadyShared {
		t.Fatalf("first share must not be AlreadyShared")
	}
	if !tokenShape.MatchString(first.ShareToken) {
		t.Fatalf("token %q does not match %s", first.ShareToken, tokenShape)
	}
	if first.ShareURL() != "/r/share/"+first.ShareToken {
		t.Fatalf("ShareURL = %q", first.ShareURL())
	}
	if !first.Report.Shared || first.Report.SharedAt == nil || !first.Report.SharedAt.Equal(fixedStart.Add(time.Minute)) {
		t.Fatalf("share metadata: %+v", first.Report)
	}
	if len(h.repo.setShareHashes) != 1 || h.repo.setShareHashes[0] != reports.HashToken(first.ShareToken) {
		t.Fatalf("repo must receive HashToken(token), got %v", h.repo.setShareHashes)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(h.repo.setShareHashes[0]) {
		t.Fatalf("hash %q is not lowercase sha256 hex", h.repo.setShareHashes[0])
	}
	enc := h.repo.setShareEncs[0]
	if !strings.HasPrefix(enc, "enc:v1:") || strings.Contains(enc, first.ShareToken) {
		t.Fatalf("enc %q must be enc:v1: ciphertext excluding the token", enc)
	}

	again, err := h.svc.ShareReport(ctx, pid, meta.ID, false)
	if err != nil {
		t.Fatalf("repeat ShareReport: %v", err)
	}
	if !again.AlreadyShared || again.ShareToken != first.ShareToken {
		t.Fatalf("repeat share: already=%v token-equal=%v", again.AlreadyShared, again.ShareToken == first.ShareToken)
	}
	if got := h.repo.count("SetShare"); got != 1 {
		t.Fatalf("SetShare calls = %d, want 1", got)
	}

	detail, err := h.svc.GetDetail(ctx, pid, meta.ID, false)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if detail.ShareToken == nil || *detail.ShareToken != first.ShareToken {
		t.Fatalf("GetDetail must decrypt the active token")
	}
	if detail.HTML != nil {
		t.Fatalf("GetDetail(includeHTML=false) returned HTML")
	}
	if withHTML, err := h.svc.GetDetail(ctx, pid, meta.ID, true); err != nil || withHTML.HTML == nil || *withHTML.HTML != validHTML {
		t.Fatalf("GetDetail(includeHTML=true): %+v, %v", withHTML, err)
	}

	if doc, err := h.svc.DocumentByShareToken(ctx, first.ShareToken); err != nil || doc.ID != meta.ID || doc.HTML != validHTML {
		t.Fatalf("DocumentByShareToken(active): %+v, %v", doc, err)
	}

	rotated, err := h.svc.ShareReport(ctx, pid, meta.ID, true)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if rotated.AlreadyShared || rotated.ShareToken == first.ShareToken || !tokenShape.MatchString(rotated.ShareToken) {
		t.Fatalf("rotate must mint a fresh token (already=%v)", rotated.AlreadyShared)
	}
	if _, err := h.svc.DocumentByShareToken(ctx, first.ShareToken); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("old token after rotate: err = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.DocumentByShareToken(ctx, rotated.ShareToken); err != nil {
		t.Fatalf("new token after rotate: %v", err)
	}

	unshared, err := h.svc.UnshareReport(ctx, pid, meta.ID)
	if err != nil {
		t.Fatalf("UnshareReport: %v", err)
	}
	if unshared.Shared || unshared.SharedAt != nil {
		t.Fatalf("unshare metadata: %+v", unshared)
	}
	_, err = h.svc.DocumentByShareToken(ctx, rotated.ShareToken)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("token after unshare: err = %v, want ErrNotFound", err)
	}
	if strings.Contains(err.Error(), rotated.ShareToken) || strings.Contains(err.Error(), reports.HashToken(rotated.ShareToken)) {
		t.Fatalf("not-found error leaks the token or its hash: %q", err.Error())
	}
	if again, err := h.svc.UnshareReport(ctx, pid, meta.ID); err != nil || again.Shared {
		t.Fatalf("idempotent unshare: %+v, %v", again, err)
	}
	if detail, err := h.svc.GetDetail(ctx, pid, meta.ID, false); err != nil || detail.ShareToken != nil {
		t.Fatalf("GetDetail after unshare: %+v, %v", detail, err)
	}

	if _, err := h.svc.ShareReport(ctx, pid, uuid.New(), false); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("share unknown report: err = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.ShareReport(ctx, uuid.New(), meta.ID, false); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("share report via another project: err = %v, want ErrNotFound", err)
	}
}

func TestReportService_ShareTokenShapeGate(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()

	for name, raw := range map[string]string{
		"empty":    "",
		"short":    "abc",
		"33 chars": strings.Repeat("A", 33),
		"plus":     strings.Repeat("A", 30) + "+/",
		"padding":  strings.Repeat("A", 31) + "=",
	} {
		_, err := h.svc.DocumentByShareToken(ctx, raw)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", name, err)
		}
		if raw != "" && strings.Contains(err.Error(), raw) {
			t.Fatalf("%s: error leaks the raw token: %q", name, err.Error())
		}
	}
	if got := h.repo.totalCalls(); got != 0 {
		t.Fatalf("malformed tokens made %d repo calls, want 0", got)
	}

	// A well-formed but unknown token reaches the repo and gives the same error.
	_, err := h.svc.DocumentByShareToken(ctx, strings.Repeat("A", 32))
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown token: err = %v, want ErrNotFound", err)
	}
	if got := h.repo.count("GetByShareTokenHash"); got != 1 {
		t.Fatalf("GetByShareTokenHash calls = %d, want 1", got)
	}
}

func TestReportService_ArchivedProjectNotFound(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()
	meta := mustSave(t, h.svc, saveInput(pid, "Before archive"))

	h.projects.err = domain.ErrNotFound
	if _, _, err := h.svc.Save(ctx, saveInput(pid, "After archive")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Save: err = %v, want ErrNotFound", err)
	}
	if _, _, err := h.svc.List(ctx, pid, 20, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("List: err = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.GetDetail(ctx, pid, meta.ID, true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetDetail: err = %v, want ErrNotFound", err)
	}
	if err := h.svc.Delete(ctx, pid, meta.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Delete: err = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.ShareReport(ctx, pid, meta.ID, false); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("ShareReport: err = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.UnshareReport(ctx, pid, meta.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UnshareReport: err = %v, want ErrNotFound", err)
	}
}

func TestReportService_ListDeleteAndDocumentByID(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	a := mustSave(t, h.svc, saveInput(pid, "A"))
	h.clock.Advance(time.Second)
	b := mustSave(t, h.svc, saveInput(pid, "B"))
	mustSave(t, h.svc, saveInput(uuid.New(), "Elsewhere"))

	list, total, err := h.svc.List(ctx, pid, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 || len(list) != 2 || list[0].ID != b.ID || list[1].ID != a.ID {
		t.Fatalf("List = %d items, total %d", len(list), total)
	}
	for _, bad := range [][2]int{{0, 0}, {101, 0}, {20, -1}} {
		if _, _, err := h.svc.List(ctx, pid, bad[0], bad[1]); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("List(%d,%d): err = %v, want ErrValidation", bad[0], bad[1], err)
		}
	}

	doc, err := h.svc.DocumentByID(ctx, a.ID)
	if err != nil || doc.ID != a.ID || doc.ProjectID != pid || doc.HTML != validHTML {
		t.Fatalf("DocumentByID: %+v, %v", doc, err)
	}

	if err := h.svc.Delete(ctx, pid, a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := h.svc.DocumentByID(ctx, a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DocumentByID after delete: err = %v, want ErrNotFound", err)
	}
	if err := h.svc.Delete(ctx, pid, a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second Delete: err = %v, want ErrNotFound", err)
	}
}

func TestHashToken_LowercaseSHA256Hex(t *testing.T) {
	// sha256("abc")
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := reports.HashToken("abc"); got != want {
		t.Fatalf("HashToken(abc) = %s, want %s", got, want)
	}
}

// TestReportService_TrimmedFieldsStoredAsMeasured is the fix-round-1 audit:
// title, description and skill are measured and stored after the same Go trim,
// so the stored value never exceeds what the 00010 CHECK allows.
func TestReportService_TrimmedFieldsStoredAsMeasured(t *testing.T) {
	ctx := context.Background()
	h := newReportHarness()
	pid := uuid.New()

	in := saveInput(pid, "\n"+strings.Repeat("t", reports.MaxReportTitleRunesREST)+" ")
	in.Description = "\t" + strings.Repeat("d", reports.MaxReportDescriptionRunes) + "\n"
	in.Skill = reports.Patch[string]{Set: true, Value: strPtr(" " + strings.Repeat("s", reports.MaxSkillRunes) + "\n")}
	meta, _, err := h.svc.Save(ctx, in)
	if err != nil {
		t.Fatalf("padded boundary fields: %v", err)
	}
	if len(meta.Title) != reports.MaxReportTitleRunesREST || len(meta.Description) != reports.MaxReportDescriptionRunes ||
		meta.Skill == nil || len(*meta.Skill) != reports.MaxSkillRunes {
		t.Fatalf("stored values must be the trimmed, measured values: %+v", meta)
	}
}
