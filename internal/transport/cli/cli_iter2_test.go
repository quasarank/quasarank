package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func openCLITestPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	// Acquire the shared test DB advisory lock FIRST so LIFO t.Cleanup executes
	// row cleanups -> pool.Close() -> pg_advisory_unlock + lock conn close LAST.
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp failed: %v", err)
	}

	pool, err := postgres.OpenPool(ctx, dsn, 6)
	if err != nil {
		t.Fatalf("postgres.OpenPool failed: %v", err)
	}
	// Register pool.Close FIRST so LIFO executes row cleanups before closing pool.
	t.Cleanup(pool.Close)

	cleanCLITables(t, pool)
	t.Cleanup(func() { cleanCLITables(t, pool) })
	return pool, dsn
}

func cleanCLITables(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stmts := []string{
		`DELETE FROM public.jobs`,
		`DELETE FROM public.schedules WHERE project_id IS NOT NULL`,
		`DELETE FROM public.projects`,
		`UPDATE public.schedules SET last_run_at = NULL, last_job_id = NULL, last_skip_reason = NULL WHERE project_id IS NULL`,
	}
	for _, stmt := range stmts {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("cleanup %q failed: %v", stmt, err)
		}
	}
}

func runCLI(t *testing.T, deps cli.Deps, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	deps.Out = &out
	deps.ErrOut = &errOut
	if deps.Version == "" {
		deps.Version = "dev"
	}
	cmd := cli.NewRootCmd(deps)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestCLI_ProjectLifecycleTextAndJSON(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)

	// 1. Initial empty list in text and json modes.
	stdout, stderr, err := runCLI(t, cli.Deps{}, "project", "list", "--database-url", dsn, "--format", "text")
	if err != nil {
		t.Fatalf("project list text failed: %v (stderr=%s)", err, stderr)
	}
	for _, col := range []string{"ID", "NAME", "DOMAIN", "MARKET", "STATUS", "CREATED_AT"} {
		if !strings.Contains(stdout, col) {
			t.Fatalf("expected header %q in project list output, got:\n%s", col, stdout)
		}
	}

	stdout, stderr, err = runCLI(t, cli.Deps{}, "project", "list", "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("project list json failed: %v (stderr=%s)", err, stderr)
	}
	var listResp struct {
		Projects []projects.Project `json:"projects"`
	}
	if err := json.Unmarshal([]byte(stdout), &listResp); err != nil {
		t.Fatalf("parse project list json: %v (raw=%q)", err, stdout)
	}
	if len(listResp.Projects) != 0 {
		t.Fatalf("expected 0 projects initially, got %d", len(listResp.Projects))
	}

	// 2. Create project with --country UK -> verifies market=GB/en.
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "Acme",
		"--domain", "example.com",
		"--country", "UK",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("project create failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "Created project ") || !strings.Contains(stdout, "(Acme, domain=example.com, market=GB/en)") {
		t.Fatalf("unexpected project create text output: %q", stdout)
	}

	// Fetch created project via list --format json.
	stdout, _, err = runCLI(t, cli.Deps{}, "project", "list", "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("project list after create failed: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &listResp); err != nil {
		t.Fatalf("parse list json: %v", err)
	}
	if len(listResp.Projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(listResp.Projects))
	}
	acme := listResp.Projects[0]
	if acme.DefaultCountry != "GB" || acme.DefaultLanguage != "en" {
		t.Fatalf("expected GB/en market, got %s/%s", acme.DefaultCountry, acme.DefaultLanguage)
	}
	if acme.Domain == nil || *acme.Domain != "example.com" {
		t.Fatalf("expected domain example.com, got %v", acme.Domain)
	}

	// 3. Update brand name in text and json modes.
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"project", "update", acme.ID.String(),
		"--brand-name", "Acme Corp",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("project update text failed: %v (stderr=%s)", err, stderr)
	}
	wantUpdated := fmt.Sprintf("Updated project %s (Acme)", acme.ID.String())
	if strings.TrimSpace(stdout) != wantUpdated {
		t.Fatalf("expected %q, got %q", wantUpdated, strings.TrimSpace(stdout))
	}

	stdout, _, err = runCLI(t, cli.Deps{},
		"project", "update", acme.ID.String(),
		"--name", "Acme Global",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("project update json failed: %v", err)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("parse project update json: %v (raw=%q)", err, stdout)
	}
	if projResp.Project.Name != "Acme Global" {
		t.Fatalf("expected updated name Acme Global, got %q", projResp.Project.Name)
	}
	if projResp.Project.BrandName == nil || *projResp.Project.BrandName != "Acme Corp" {
		t.Fatalf("expected preserved brand_name Acme Corp, got %v", projResp.Project.BrandName)
	}

	// Conflicting update flags (--brand-name + --clear-brand-name) map to exit code 2.
	_, _, err = runCLI(t, cli.Deps{},
		"project", "update", acme.ID.String(),
		"--brand-name", "X",
		"--clear-brand-name",
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("expected exit code 2 for conflicting brand-name flags, got %d (err=%v)", got, err)
	}

	// Missing required flag --name maps to exit code 2.
	_, _, err = runCLI(t, cli.Deps{}, "project", "create", "--database-url", dsn)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("expected exit code 2 for missing --name flag, got %d (err=%v)", got, err)
	}
	// Empty config boots default SQLite in isolated data dir; explicit --db-provider postgres without URL exits 2.
	sqliteOut, sqliteErr, err := runCLI(t, cli.Deps{}, "project", "list", "--format", "json")
	if err != nil {
		t.Fatalf("expected empty-config project list to succeed on default SQLite, got err=%v (stderr=%s)", err, sqliteErr)
	}
	var sqliteListResp struct {
		Projects []projects.Project `json:"projects"`
	}
	if err := json.Unmarshal([]byte(sqliteOut), &sqliteListResp); err != nil {
		t.Fatalf("parse default SQLite project list json: %v (raw=%q)", err, sqliteOut)
	}
	_, _, err = runCLI(t, cli.Deps{}, "project", "list", "--db-provider", "postgres")
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("expected exit code 2 when --db-provider postgres has no database_url, got %d (err=%v)", got, err)
	}

	// Clearing brand name works cleanly.
	stdout, _, err = runCLI(t, cli.Deps{},
		"project", "update", acme.ID.String(),
		"--clear-brand-name",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("project update --clear-brand-name failed: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("parse clear-brand-name json: %v", err)
	}
	if projResp.Project.BrandName != nil {
		t.Fatalf("expected nil brand_name after --clear-brand-name, got %v", *projResp.Project.BrandName)
	}

	// 4. Archiving the sole remaining active project must fail with exit code 3.
	_, _, err = runCLI(t, cli.Deps{},
		"project", "delete", acme.ID.String(),
		"--archive",
		"--database-url", dsn,
	)
	if err == nil {
		t.Fatalf("expected conflict error when archiving sole active project, got nil")
	}
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("expected exit code 3 when archiving last active project, got %d (err=%v)", got, err)
	}

	// 5. Create a second project, archive Acme, verify --include-archived, then delete both.
	stdout, _, err = runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "Beta",
		"--domain", "beta.example.com",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("create second project failed: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("parse second project json: %v", err)
	}
	beta := projResp.Project

	stdout, _, err = runCLI(t, cli.Deps{},
		"project", "delete", acme.ID.String(),
		"--archive",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("archive acme failed: %v", err)
	}
	var delResp struct {
		Deleted  bool   `json:"deleted"`
		Archived bool   `json:"archived"`
		ID       string `json:"id"`
	}
	if err := json.Unmarshal([]byte(stdout), &delResp); err != nil {
		t.Fatalf("parse archive json: %v (raw=%q)", err, stdout)
	}
	if delResp.Deleted || !delResp.Archived || delResp.ID != acme.ID.String() {
		t.Fatalf("unexpected archive json payload: %+v", delResp)
	}

	// List without --include-archived returns only Beta; with --include-archived returns both.
	stdout, _, err = runCLI(t, cli.Deps{}, "project", "list", "--database-url", dsn, "--format", "text")
	if err != nil {
		t.Fatalf("project list active failed: %v", err)
	}
	if strings.Contains(stdout, acme.ID.String()) || !strings.Contains(stdout, beta.ID.String()) {
		t.Fatalf("active list should contain Beta and omit archived Acme:\n%s", stdout)
	}

	stdout, _, err = runCLI(t, cli.Deps{}, "project", "list", "--include-archived", "--database-url", dsn, "--format", "text")
	if err != nil {
		t.Fatalf("project list --include-archived failed: %v", err)
	}
	if !strings.Contains(stdout, acme.ID.String()) || !strings.Contains(stdout, "archived") {
		t.Fatalf("include-archived list should show archived Acme:\n%s", stdout)
	}

	// Permanently delete archived Acme in text mode.
	stdout, _, err = runCLI(t, cli.Deps{},
		"project", "delete", acme.ID.String(),
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("permanent delete archived acme failed: %v", err)
	}
	if strings.TrimSpace(stdout) != fmt.Sprintf("Deleted project %s", acme.ID.String()) {
		t.Fatalf("unexpected delete text output: %q", stdout)
	}

	// Deleting last active project Beta without --force fails with exit code 3; --force succeeds.
	_, _, err = runCLI(t, cli.Deps{}, "project", "delete", beta.ID.String(), "--database-url", dsn)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("expected exit code 3 deleting last active project without --force, got %d (err=%v)", got, err)
	}

	stdout, _, err = runCLI(t, cli.Deps{},
		"project", "delete", beta.ID.String(),
		"--force",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("force delete last project failed: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &delResp); err != nil {
		t.Fatalf("parse force delete json: %v", err)
	}
	if !delResp.Deleted || delResp.Archived || delResp.ID != beta.ID.String() {
		t.Fatalf("unexpected force delete payload: %+v", delResp)
	}
}

func TestCLI_ContextGetAndUpdate(t *testing.T) {
	dir := isolateEnv(t)
	_, dsn := openCLITestPool(t)

	// Create a project first.
	stdout, _, err := runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "Acme",
		"--domain", "acme.example.com",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("create project failed: %v", err)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("parse project create json: %v", err)
	}
	projectID := projResp.Project.ID.String()

	// 1. --section + --content
	stdout, stderr, err := runCLI(t, cli.Deps{},
		"context", "update",
		"--project", projectID,
		"--section", "business_overview",
		"--content", "B2B analytics",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("context update --section failed: %v (stderr=%s)", err, stderr)
	}
	wantSummary := fmt.Sprintf("Updated context for project %s (sections=1 competitors=0 key_pages=0 log=0)", projectID)
	if strings.TrimSpace(stdout) != wantSummary {
		t.Fatalf("expected %q, got %q", wantSummary, strings.TrimSpace(stdout))
	}

	// 2. --brand-name
	_, stderr, err = runCLI(t, cli.Deps{},
		"context", "update",
		"--project", projectID,
		"--brand-name", "Acme",
		"--database-url", dsn,
	)
	if err != nil {
		t.Fatalf("context update --brand-name failed: %v (stderr=%s)", err, stderr)
	}

	// 3. --add-competitor
	_, stderr, err = runCLI(t, cli.Deps{},
		"context", "update",
		"--project", projectID,
		"--add-competitor", "rival.com",
		"--database-url", dsn,
	)
	if err != nil {
		t.Fatalf("context update --add-competitor failed: %v (stderr=%s)", err, stderr)
	}

	// 4. --append-log
	_, stderr, err = runCLI(t, cli.Deps{},
		"context", "update",
		"--project", projectID,
		"--append-log", "Checked SERP",
		"--database-url", dsn,
	)
	if err != nil {
		t.Fatalf("context update --append-log failed: %v (stderr=%s)", err, stderr)
	}

	// 5. --file patch.json
	patchPath := filepath.Join(dir, "patch.json")
	patchJSON := `{"updates":[{"op":"set_section","section":"current_goal","content":"Grow organic trials"}]}`
	if err := os.WriteFile(patchPath, []byte(patchJSON), 0o600); err != nil {
		t.Fatalf("write patch.json: %v", err)
	}
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"context", "update",
		"--project", projectID,
		"--file", patchPath,
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("context update --file failed: %v (stderr=%s)", err, stderr)
	}
	var ctxUpdateResp struct {
		Context projctx.ProjectContext `json:"context"`
	}
	if err := json.Unmarshal([]byte(stdout), &ctxUpdateResp); err != nil {
		t.Fatalf("parse context update json: %v (raw=%q)", err, stdout)
	}
	if len(ctxUpdateResp.Context.Sections) != 2 {
		t.Fatalf("expected 2 sections after --file patch, got %d", len(ctxUpdateResp.Context.Sections))
	}

	// 6. --stdin
	stdinPatch := `{"updates":[{"op":"add_key_pages","pages":[{"url":"https://acme.example.com/pricing","role":"money"}]}]}`
	_, stderr, err = runCLI(t, cli.Deps{In: strings.NewReader(stdinPatch)},
		"context", "update",
		"--project", projectID,
		"--stdin",
		"--database-url", dsn,
	)
	if err != nil {
		t.Fatalf("context update --stdin failed: %v (stderr=%s)", err, stderr)
	}

	// Mutual exclusivity & missing flag checks -> exit code 2.
	mutExCases := [][]string{
		{"context", "update", "--project", projectID, "--database-url", dsn},
		{"context", "update", "--project", projectID, "--file", patchPath, "--stdin", "--database-url", dsn},
		{"context", "update", "--project", projectID, "--file", patchPath, "--brand-name", "X", "--database-url", dsn},
		{"context", "update", "--project", projectID, "--brand-name", "X", "--append-log", "Y", "--database-url", dsn},
		{"context", "update", "--project", projectID, "--section", "positioning", "--database-url", dsn},
		{"context", "update", "--project", projectID, "--content", "orphan", "--database-url", dsn},
	}
	for _, args := range mutExCases {
		_, _, mutErr := runCLI(t, cli.Deps{In: strings.NewReader(stdinPatch)}, args...)
		if got := cli.ExitCode(mutErr); got != 2 {
			t.Fatalf("args %v: expected exit code 2, got %d (err=%v)", args, got, mutErr)
		}
	}

	// 7. context get --format text -> canonical Markdown digest.
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"context", "get",
		"--project", projectID,
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("context get text failed: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{
		"# Project context",
		"## Brand name",
		"Acme",
		"B2B analytics",
		"Grow organic trials",
		"rival.com",
		"https://acme.example.com/pricing",
		"Checked SERP",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected %q in Markdown digest, got:\n%s", want, stdout)
		}
	}

	// 8. context get --format json (without and with --markdown).
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"context", "get",
		"--project", projectID,
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("context get json failed: %v (stderr=%s)", err, stderr)
	}
	var rawGet map[string]any
	if err := json.Unmarshal([]byte(stdout), &rawGet); err != nil {
		t.Fatalf("parse context get json: %v", err)
	}
	if _, hasMD := rawGet["markdown"]; hasMD {
		t.Fatalf("expected markdown field omitted without --markdown, got:\n%s", stdout)
	}

	stdout, stderr, err = runCLI(t, cli.Deps{},
		"context", "get",
		"--project", projectID,
		"--markdown",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("context get json --markdown failed: %v (stderr=%s)", err, stderr)
	}
	var ctxGetResp struct {
		Context  projctx.ProjectContext `json:"context"`
		Markdown string                 `json:"markdown"`
	}
	if err := json.Unmarshal([]byte(stdout), &ctxGetResp); err != nil {
		t.Fatalf("parse context get json --markdown: %v (raw=%q)", err, stdout)
	}
	if !strings.HasPrefix(ctxGetResp.Markdown, "# Project context") {
		t.Fatalf("expected markdown digest prefix, got %q", ctxGetResp.Markdown)
	}
	if ctxGetResp.Context.BrandName == nil || *ctxGetResp.Context.BrandName != "Acme" {
		t.Fatalf("expected brand_name Acme, got %v", ctxGetResp.Context.BrandName)
	}
	if len(ctxGetResp.Context.Sections) != 2 || ctxGetResp.Context.Sections[0].UpdatedBy != projctx.AuthorCLI {
		t.Fatalf("expected sections authored by cli, got %+v", ctxGetResp.Context.Sections)
	}
	if len(ctxGetResp.Context.Competitors) != 1 || ctxGetResp.Context.Competitors[0].UpdatedBy != projctx.AuthorCLI {
		t.Fatalf("expected competitor authored by cli, got %+v", ctxGetResp.Context.Competitors)
	}
	if len(ctxGetResp.Context.KeyPages) != 1 || ctxGetResp.Context.KeyPages[0].UpdatedBy != projctx.AuthorCLI {
		t.Fatalf("expected key page authored by cli, got %+v", ctxGetResp.Context.KeyPages)
	}
	if len(ctxGetResp.Context.ResearchLog) != 1 || ctxGetResp.Context.ResearchLog[0].CreatedBy != projctx.AuthorCLI {
		t.Fatalf("expected research log authored by cli, got %+v", ctxGetResp.Context.ResearchLog)
	}
}

func TestCLI_CronTickAndJobsCommands(t *testing.T) {
	isolateEnv(t)
	pool, dsn := openCLITestPool(t)
	ctx := context.Background()

	// Seed a project and a due maintenance_prune interval schedule.
	projSvc := projects.NewService(postgres.NewProjectRepository(pool))
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "CronProj"})
	if err != nil {
		t.Fatalf("seed project: %v", err)
	}

	jobsRepo := jobs.NewRepository(postgres.NewJobsStore(pool))
	interval := 3600
	pastDue := time.Now().UTC().Add(-5 * time.Minute)
	_, err = jobsRepo.CreateSchedule(ctx, jobs.CreateScheduleInput{
		ProjectID:       &proj.ID,
		Name:            "cli-due-maintenance",
		JobType:         jobs.JobTypeMaintenancePrune,
		ScheduleKind:    jobs.ScheduleKindInterval,
		IntervalSeconds: &interval,
		NextRunAt:       &pastDue,
	})
	if err != nil {
		t.Fatalf("seed due schedule: %v", err)
	}

	// 1. lab cron tick --drain --drain-timeout 5s --format json
	stdout, stderr, err := runCLI(t, cli.Deps{},
		"cron", "tick",
		"--drain",
		"--drain-timeout", "5s",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("cron tick --drain failed: %v (stderr=%s)", err, stderr)
	}
	var tickResp struct {
		Watchdog    jobs.WatchdogReport      `json:"watchdog"`
		Scheduler   jobs.SchedulerTickReport `json:"scheduler"`
		DrainedJobs int                      `json:"drained_jobs"`
	}
	if err := json.Unmarshal([]byte(stdout), &tickResp); err != nil {
		t.Fatalf("parse cron tick json: %v (raw=%q)", err, stdout)
	}
	if tickResp.Scheduler.Enqueued < 1 {
		t.Fatalf("expected scheduler.enqueued >= 1, got %+v", tickResp.Scheduler)
	}
	if tickResp.DrainedJobs < 1 {
		t.Fatalf("expected drained_jobs >= 1, got %d", tickResp.DrainedJobs)
	}

	// Second tick in text format should report 0 due/enqueued/drained.
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"cron", "tick",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("cron tick text failed: %v (stderr=%s)", err, stderr)
	}
	wantTickText := "cron tick: reclaimed=0 schedules_due=0 enqueued=0 skipped=0 drained=0"
	if strings.TrimSpace(stdout) != wantTickText {
		t.Fatalf("expected %q, got %q", wantTickText, strings.TrimSpace(stdout))
	}

	// 2. lab jobs list (json and text)
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"jobs", "list",
		"--project", proj.ID.String(),
		"--type", jobs.JobTypeMaintenancePrune,
		"--status", string(jobs.StatusCompleted),
		"--limit", "10",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("jobs list json failed: %v (stderr=%s)", err, stderr)
	}
	var jobsListResp struct {
		Jobs  []jobs.Job `json:"jobs"`
		Total int        `json:"total"`
	}
	if err := json.Unmarshal([]byte(stdout), &jobsListResp); err != nil {
		t.Fatalf("parse jobs list json: %v (raw=%q)", err, stdout)
	}
	if jobsListResp.Total < 1 || len(jobsListResp.Jobs) < 1 {
		t.Fatalf("expected >= 1 completed job, got total=%d len=%d", jobsListResp.Total, len(jobsListResp.Jobs))
	}
	completedJobID := jobsListResp.Jobs[0].ID.String()

	stdout, stderr, err = runCLI(t, cli.Deps{},
		"jobs", "list",
		"--project", proj.ID.String(),
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("jobs list text failed: %v (stderr=%s)", err, stderr)
	}
	for _, col := range []string{"ID", "TYPE", "STATUS", "PROJECT_ID", "ATTEMPTS", "NEXT_POLL_AT", "CREATED_AT", completedJobID} {
		if !strings.Contains(stdout, col) {
			t.Fatalf("expected %q in jobs list text output:\n%s", col, stdout)
		}
	}

	// 3. Seed a queued job + step ledger row to verify lab jobs status --steps and lab jobs cancel.
	eng := jobs.NewEngine(postgres.NewJobsStore(pool), nil, jobs.EngineConfig{})
	queuedJob, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &proj.ID,
		JobType:   "custom_test_job",
	})
	if err != nil {
		t.Fatalf("enqueue test job: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.job_steps (id, job_id, step_key, step_kind, status, attempts, max_retries)
		VALUES ($1, $2, 'fetch_sitemap', 'general', 'completed', 1, 3)
	`, uuid.New(), queuedJob.ID); err != nil {
		t.Fatalf("seed job step: %v", err)
	}

	stdout, stderr, err = runCLI(t, cli.Deps{},
		"jobs", "status", queuedJob.ID.String(),
		"--steps",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("jobs status text failed: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{queuedJob.ID.String(), "custom_test_job", "STEP_KEY", "KIND", "STATUS", "ATTEMPTS/MAX", "fetch_sitemap", "1/3"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected %q in jobs status output:\n%s", want, stdout)
		}
	}

	stdout, stderr, err = runCLI(t, cli.Deps{},
		"jobs", "status", queuedJob.ID.String(),
		"--steps",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("jobs status json failed: %v (stderr=%s)", err, stderr)
	}
	var statusResp struct {
		Job   jobs.Job       `json:"job"`
		Steps []jobs.JobStep `json:"steps"`
	}
	if err := json.Unmarshal([]byte(stdout), &statusResp); err != nil {
		t.Fatalf("parse jobs status json: %v (raw=%q)", err, stdout)
	}
	if statusResp.Job.ID != queuedJob.ID || len(statusResp.Steps) != 1 || statusResp.Steps[0].StepKey != "fetch_sitemap" {
		t.Fatalf("unexpected jobs status json: %+v", statusResp)
	}

	// 4. lab jobs cancel (text + conflict on already-cancelled terminal job)
	stdout, stderr, err = runCLI(t, cli.Deps{},
		"jobs", "cancel", queuedJob.ID.String(),
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("jobs cancel text failed: %v (stderr=%s)", err, stderr)
	}
	wantPrefix := fmt.Sprintf("Job %s -> cancelled (cancel_requested_at=", queuedJob.ID.String())
	if !strings.HasPrefix(strings.TrimSpace(stdout), wantPrefix) {
		t.Fatalf("expected prefix %q, got %q", wantPrefix, stdout)
	}

	// Re-cancelling terminal job returns exit code 3.
	_, _, err = runCLI(t, cli.Deps{}, "jobs", "cancel", queuedJob.ID.String(), "--database-url", dsn)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("expected exit code 3 cancelling terminal job, got %d (err=%v)", got, err)
	}
}

func TestCLI_ScrapeModesAndExitCodes(t *testing.T) {
	isolateEnv(t)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/about</loc></url>
  <url><loc>%s/pricing</loc></url>
</urlset>`, srvURL, srvURL)
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Home Page</title></head><body><h1>Welcome to Acme</h1><p>Analytics platform for SaaS teams.</p></body></html>`))
		case "/about":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>About Acme</title></head><body><p>Founded to automate SEO workflows.</p></body></html>`))
		case "/pricing":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Pricing</title></head><body><p>Transparent local pricing tiers.</p></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	loopbackDeps := cli.Deps{
		ScraperNetGuard: netguard.NewTestClientAllowLoopback(),
	}

	// 1. --mode onboarding (--format json and --format text)
	stdout, stderr, err := runCLI(t, loopbackDeps,
		"scrape", srvURL,
		"--mode", "onboarding",
		"--max-pages", "5",
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("scrape onboarding json failed: %v (stderr=%s)", err, stderr)
	}
	var readRes scrape.SiteReadResult
	if err := json.Unmarshal([]byte(stdout), &readRes); err != nil {
		t.Fatalf("parse scrape onboarding json: %v (raw=%q)", err, stdout)
	}
	if readRes.Blocked || len(readRes.Pages) != 3 {
		t.Fatalf("expected blocked=false and 3 pages, got blocked=%v pages=%d", readRes.Blocked, len(readRes.Pages))
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"scrape", srvURL,
		"--mode", "onboarding",
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("scrape onboarding text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "Home Page") || !strings.Contains(stdout, srvURL+"/about") {
		t.Fatalf("unexpected scrape onboarding text output:\n%s", stdout)
	}

	// 2. --mode map-links (--format json and --format text)
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"scrape", srvURL,
		"--mode", "map-links",
		"--max-urls", "60",
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("scrape map-links json failed: %v (stderr=%s)", err, stderr)
	}
	var mapRes scrape.MapLinksResult
	if err := json.Unmarshal([]byte(stdout), &mapRes); err != nil {
		t.Fatalf("parse map-links json: %v (raw=%q)", err, stdout)
	}
	if mapRes.Blocked || len(mapRes.URLs) != 3 {
		t.Fatalf("expected 3 mapped URLs, got %+v", mapRes)
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"scrape", srvURL,
		"--mode", "map-links",
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("scrape map-links text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, srvURL+"/pricing") {
		t.Fatalf("expected pricing URL in map-links text output:\n%s", stdout)
	}

	// 3. --mode read-pages with multiple positional URLs
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"scrape", srvURL+"/about", srvURL+"/pricing",
		"--mode", "read-pages",
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("scrape read-pages json failed: %v (stderr=%s)", err, stderr)
	}
	var pagesRes scrape.SiteReadResult
	if err := json.Unmarshal([]byte(stdout), &pagesRes); err != nil {
		t.Fatalf("parse read-pages json: %v (raw=%q)", err, stdout)
	}
	if pagesRes.Blocked || len(pagesRes.Pages) != 2 {
		t.Fatalf("expected 2 read pages, got %+v", pagesRes)
	}

	// 4. SSRF-blocked target -> exit code 3 (metadata IP and loopback with production netguard)
	_, _, err = runCLI(t, loopbackDeps, "scrape", "http://169.254.169.254/latest/meta-data", "--mode", "onboarding")
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("expected exit code 3 for metadata SSRF target, got %d (err=%v)", got, err)
	}

	_, _, err = runCLI(t, cli.Deps{}, "scrape", srvURL, "--mode", "onboarding")
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("expected exit code 3 for loopback target with default production netguard, got %d (err=%v)", got, err)
	}

	// 5. Invalid flags / invalid mode / invalid domain -> exit code 2
	_, _, err = runCLI(t, loopbackDeps, "scrape", srvURL, "--mode", "unknown-mode")
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("expected exit code 2 for invalid --mode, got %d (err=%v)", got, err)
	}

	_, _, err = runCLI(t, loopbackDeps, "scrape", "--nonexistent-flag")
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("expected exit code 2 for unknown Cobra flag, got %d (err=%v)", got, err)
	}

	_, dsn := openCLITestPool(t)
	_, _, err = runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "BadDomain",
		"--domain", "example.por",
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("expected exit code 2 for invalid domain example.por, got %d (err=%v)", got, err)
	}
}

func TestCLI_WebWithDatabaseStartsAndShutsDownEngineCleanly(t *testing.T) {
	isolateEnv(t)
	pool, dsn := openCLITestPool(t)

	// Enqueue one maintenance_prune job beforehand to verify lab web's Engine starts and drains it.
	seedEng := jobs.NewEngine(postgres.NewJobsStore(pool), nil, jobs.EngineConfig{})
	seededJob, err := seedEng.Enqueue(context.Background(), jobs.EnqueueRequest{
		JobType: jobs.JobTypeMaintenancePrune,
	})
	if err != nil {
		t.Fatalf("enqueue seeded job: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		probeErr            error
		projectsStatus      int
		settingsStatus      int
		settingsPatchStatus int
		jobsStatus          int
		projectCount        int
		jobCompleted        bool
	)

	var out, errOut bytes.Buffer
	cmd := cli.NewRootCmd(cli.Deps{
		Version: "dev",
		OpenBrowser: func(launchURL string) error {
			defer cancel()

			client := &http.Client{
				Timeout: 3 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}

			// 1. Exchange bootstrap token via launch URL and capture lab_session cookie.
			resp, err := client.Get(launchURL)
			if err != nil {
				probeErr = fmt.Errorf("bootstrap GET failed: %w", err)
				return nil
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusFound {
				probeErr = fmt.Errorf("bootstrap status = %d, want 302", resp.StatusCode)
				return nil
			}

			var sessionCookie *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == httpserver.SessionCookieName {
					sessionCookie = c
					break
				}
			}
			if sessionCookie == nil {
				probeErr = fmt.Errorf("missing %s cookie", httpserver.SessionCookieName)
				return nil
			}

			parsed, err := url.Parse(launchURL)
			if err != nil {
				probeErr = fmt.Errorf("parse launch URL: %w", err)
				return nil
			}
			base := parsed.Scheme + "://" + parsed.Host

			// 2. Probe /api/v1/projects.
			req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/projects", nil)
			req.AddCookie(sessionCookie)
			pResp, err := client.Do(req)
			if err != nil {
				probeErr = fmt.Errorf("GET /api/v1/projects: %w", err)
				return nil
			}
			projectsStatus = pResp.StatusCode
			var pBody struct {
				Projects []projects.Project `json:"projects"`
			}
			_ = json.NewDecoder(pResp.Body).Decode(&pBody)
			_ = pResp.Body.Close()
			projectCount = len(pBody.Projects)

			// 3. Probe retired /api/v1/settings (GET + PATCH must return 404) and /api/v1/jobs.
			sReq, _ := http.NewRequest(http.MethodGet, base+"/api/v1/settings", nil)
			sReq.AddCookie(sessionCookie)
			if sResp, err := client.Do(sReq); err == nil {
				settingsStatus = sResp.StatusCode
				_ = sResp.Body.Close()
			} else {
				probeErr = fmt.Errorf("GET /api/v1/settings: %w", err)
				return nil
			}

			spReq, _ := http.NewRequest(http.MethodPatch, base+"/api/v1/settings", strings.NewReader(`{"values":{"budget.daily_usd_limit":25}}`))
			spReq.Header.Set("Content-Type", "application/json")
			spReq.Header.Set("Origin", base)
			spReq.AddCookie(sessionCookie)
			if spResp, err := client.Do(spReq); err == nil {
				settingsPatchStatus = spResp.StatusCode
				_ = spResp.Body.Close()
			} else {
				probeErr = fmt.Errorf("PATCH /api/v1/settings: %w", err)
				return nil
			}

			jReq, _ := http.NewRequest(http.MethodGet, base+"/api/v1/jobs", nil)
			jReq.AddCookie(sessionCookie)
			if jResp, err := client.Do(jReq); err == nil {
				jobsStatus = jResp.StatusCode
				_ = jResp.Body.Close()
			} else {
				probeErr = fmt.Errorf("GET /api/v1/jobs: %w", err)
				return nil
			}

			// 4. Wait briefly for the live Engine worker pool to process the seeded maintenance_prune job.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				stReq, _ := http.NewRequest(http.MethodGet, base+"/api/v1/jobs/"+seededJob.ID.String(), nil)
				stReq.AddCookie(sessionCookie)
				stResp, err := client.Do(stReq)
				if err == nil {
					var stBody struct {
						Job jobs.Job `json:"job"`
					}
					_ = json.NewDecoder(stResp.Body).Decode(&stBody)
					_ = stResp.Body.Close()
					if stBody.Job.Status == jobs.StatusCompleted {
						jobCompleted = true
						break
					}
				}
				time.Sleep(50 * time.Millisecond)
			}

			return nil
		},
		Out:    &out,
		ErrOut: &errOut,
	})
	cmd.SetArgs([]string{"web", "--port", "0", "--database-url", dsn})

	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("lab web with database failed: %v (stderr=%s)", err, errOut.String())
	}
	if probeErr != nil {
		t.Fatalf("live probe failed: %v", probeErr)
	}
	if projectsStatus != http.StatusOK || projectCount < 1 {
		t.Fatalf("GET /api/v1/projects status=%d count=%d, want 200 and >=1", projectsStatus, projectCount)
	}
	if settingsStatus != http.StatusNotFound || settingsPatchStatus != http.StatusNotFound {
		t.Fatalf("retired settings status GET=%d PATCH=%d, want 404/404", settingsStatus, settingsPatchStatus)
	}
	if jobsStatus != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs status=%d, want 200", jobsStatus)
	}
	if !jobCompleted {
		t.Fatalf("expected seeded maintenance_prune job %s to be executed by lab web engine", seededJob.ID)
	}

	// Verify zero lingering leased jobs remain after clean shutdown.
	var leasedCount int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM public.jobs WHERE lease_owner IS NOT NULL`).Scan(&leasedCount); err != nil {
		t.Fatalf("query leased jobs count: %v", err)
	}
	if leasedCount != 0 {
		t.Fatalf("expected 0 leased jobs after lab web shutdown, got %d", leasedCount)
	}
}
