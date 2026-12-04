package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	cliRankDFSLogin    = "cli-rank-user@example.com"
	cliRankDFSPassword = "cli-rank-secret-password-552211"
)

// rankCLIFixture is an isolated CLI environment: temp SQLite, temp cache, a temp
// env file holding only the fake DataForSEO base URL (plus the optional daily limit),
// fake credentials in the process env, and a loopback vendor fake that counts calls.
type rankCLIFixture struct {
	deps      Deps
	baseFlags []string
	projectID uuid.UUID
	calls     *atomic.Int32
	posts     *atomic.Int32
}

func newRankCLIFixture(t *testing.T, dailyLimit string) *rankCLIFixture {
	t.Helper()
	isolateDomainCLIEnv(t)
	f := &rankCLIFixture{calls: &atomic.Int32{}, posts: &atomic.Int32{}}
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if strings.HasSuffix(r.URL.Path, "/task_post") {
			f.posts.Add(1)
		}
		// Every call fails upstream; the body echoes the credentials so any raw
		// vendor text that reached the CLI output would be caught.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"status_code":50000,"status_message":"internal error for %s / %s"}`, cliRankDFSLogin, cliRankDFSPassword)
	}))
	t.Cleanup(vendor.Close)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliRankDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliRankDFSPassword)

	envBody := "QUASARANK_DATAFORSEO_BASE_URL=" + vendor.URL + "\n"
	if dailyLimit != "" {
		envBody += "QUASARANK_BUDGET_DAILY_USD_LIMIT=" + dailyLimit + "\n"
	}
	envFile := filepath.Join(t.TempDir(), "rank.env")
	if err := os.WriteFile(envFile, []byte(envBody), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	f.deps = Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
	f.baseFlags = []string{
		"--db-provider", "sqlite",
		"--sqlite-path", testutil.NewTempSQLitePath(t),
		"--cache-dir", t.TempDir(),
		"--env-file", envFile,
	}
	f.projectID = seedDomainCLIProject(t, f.baseFlags)
	return f
}

func (f *rankCLIFixture) run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	return runDomainCLI(t, f.deps, append(append([]string{"rank"}, args...), f.baseFlags...)...)
}

func (f *rankCLIFixture) mustRun(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, err := f.run(t, args...)
	if err != nil {
		t.Fatalf("rank %v: %v (exit %d, stdout=%q stderr=%q)", args, err, ExitCode(err), stdout, stderr)
	}
	return stdout
}

func (f *rankCLIFixture) wantExit(t *testing.T, code int, args ...string) (string, string) {
	t.Helper()
	stdout, stderr, err := f.run(t, args...)
	if got := ExitCode(err); got != code {
		t.Fatalf("rank %v exit = %d (err=%v), want %d (stdout=%q stderr=%q)", args, got, err, code, stdout, stderr)
	}
	return stdout, stderr
}

var rankCreatedRe = regexp.MustCompile(`^Created rank config ([0-9a-f-]{36}) \(example\.com, DE/en, depth=20, schedule=weekly\)\n$`)

// createConfigWithKeywords creates the DE/en weekly tracker and adds n keywords.
func (f *rankCLIFixture) createConfigWithKeywords(t *testing.T, n int) string {
	t.Helper()
	out := f.mustRun(t, "config", "create", "--project", f.projectID.String(), "--domain", "example.com",
		"--country", "DE", "--language", "en", "--schedule", "weekly", "--timezone", "UTC")
	m := rankCreatedRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("config create output = %q, want %s", out, rankCreatedRe)
	}
	kws := make([]string, n)
	for i := range kws {
		kws[i] = fmt.Sprintf("b2b saas keyword %d", i+1)
	}
	f.mustRun(t, "keywords", "add", "--project", f.projectID.String(), "--config", m[1], "--keywords", strings.Join(kws, ","))
	return m[1]
}

func decodeRankJSON[T any](t *testing.T, label, raw string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("%s: decode %T: %v (raw=%q)", label, v, err, raw)
	}
	return v
}

func firstLineFields(s string) []string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.Fields(line)
}

func assertHeader(t *testing.T, label, out string, want ...string) {
	t.Helper()
	if got := firstLineFields(out); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%s header = %v, want %v (out=%q)", label, got, want, out)
	}
}

func TestCLIRank_ConfigKeywordsEstimateRunHistory(t *testing.T) {
	f := newRankCLIFixture(t, "")
	pid := f.projectID.String()

	// config create (text): exact Spec 4.3 line.
	out := f.mustRun(t, "config", "create", "--project", pid, "--domain", "example.com",
		"--country", "DE", "--language", "en", "--schedule", "weekly", "--timezone", "UTC")
	m := rankCreatedRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("config create output = %q, want %s", out, rankCreatedRe)
	}
	configID := m[1]

	// config create (json), resolving the project by name: {"config":{...}}.
	out = f.mustRun(t, "config", "create", "--project", "Domain Intel CLI Project", "--domain", "example.org",
		"--devices", "desktop", "--schedule", "manual", "--format", "json")
	created := decodeRankJSON[struct {
		Config rank.Config `json:"config"`
	}](t, "config create json", out)
	if created.Config.Domain != "example.org" || created.Config.Devices != rank.DeviceDesktop ||
		created.Config.SERPDepth != 20 || created.Config.ScheduleInterval != rank.IntervalManual {
		t.Fatalf("json config = %+v, want example.org desktop depth 20 manual", created.Config)
	}

	// config list without --project resolves the sole project.
	out = f.mustRun(t, "config", "list")
	assertHeader(t, "config list", out, "ID", "DOMAIN", "MARKET", "DEVICES", "DEPTH", "SCHEDULE", "KEYWORDS", "LAST_OK")
	if !strings.Contains(out, configID) || !strings.Contains(out, "DE/en") {
		t.Fatalf("config list = %q, want the DE/en tracker %s", out, configID)
	}
	listed := decodeRankJSON[struct {
		Configs []rank.ConfigSummary `json:"configs"`
	}](t, "config list json", f.mustRun(t, "config", "list", "--project", pid, "--format", "json"))
	if len(listed.Configs) != 2 || listed.Configs[0].Domain != "example.com" {
		t.Fatalf("config list json = %+v, want 2 configs with the project domain first", listed.Configs)
	}

	// config update: devices change, then the validation path.
	out = f.mustRun(t, "config", "update", "--project", pid, created.Config.ID.String(), "--depth", "30")
	if out != "Updated rank config "+created.Config.ID.String()+"\n" {
		t.Fatalf("config update output = %q", out)
	}
	f.wantExit(t, 2, "config", "update", "--project", pid, created.Config.ID.String(), "--depth", "7")
	f.wantExit(t, 2, "config", "update", "--project", pid, created.Config.ID.String())
	f.wantExit(t, 3, "config", "update", "--project", pid, uuid.NewString(), "--depth", "30")
	f.wantExit(t, 2, "config", "create", "--project", pid, "--domain", "example.net", "--schedule", "manual", "--timezone", "UTC")

	// keywords add (flag and file), list, remove, pin.
	if out = f.mustRun(t, "keywords", "add", "--project", pid, "--config", configID, "--keywords", "k1,k2"); out != "Added 2 keywords\n" {
		t.Fatalf("keywords add output = %q, want %q", out, "Added 2 keywords\n")
	}
	kwFile := filepath.Join(t.TempDir(), "keywords.txt")
	var fileKWs []string
	for i := 3; i <= 11; i++ {
		fileKWs = append(fileKWs, fmt.Sprintf("k%d", i))
	}
	if err := os.WriteFile(kwFile, []byte(strings.Join(fileKWs, "\n")+"\n\n"), 0o600); err != nil {
		t.Fatalf("write keywords file: %v", err)
	}
	if out = f.mustRun(t, "keywords", "add", "--project", pid, "--config", configID, "--file", kwFile); out != "Added 9 keywords\n" {
		t.Fatalf("keywords add --file output = %q", out)
	}
	f.wantExit(t, 2, "keywords", "add", "--project", pid, "--config", configID)
	f.wantExit(t, 2, "keywords", "add", "--project", pid, "--config", configID, "--keywords", "k1", "--file", kwFile)

	kwList := decodeRankJSON[struct {
		Keywords []rank.Keyword `json:"keywords"`
	}](t, "keywords list json", f.mustRun(t, "keywords", "list", "--project", pid, "--config", configID, "--format", "json"))
	if len(kwList.Keywords) != 11 {
		t.Fatalf("keywords list = %d, want 11", len(kwList.Keywords))
	}
	assertHeader(t, "keywords list", f.mustRun(t, "keywords", "list", "--project", pid, "--config", configID),
		"ID", "KEYWORD", "PINNED", "VOLUME", "KD", "CPC")

	var removeID, pinID string
	for _, k := range kwList.Keywords {
		switch k.Keyword {
		case "k11":
			removeID = k.ID.String()
		case "k1":
			pinID = k.ID.String()
		}
	}
	if out = f.mustRun(t, "keywords", "remove", "--project", pid, "--config", configID, "--ids", removeID); out != "Removed 1 keywords\n" {
		t.Fatalf("keywords remove output = %q", out)
	}
	if out = f.mustRun(t, "keywords", "pin", "--project", pid, "--config", configID, "--ids", pinID); out != "Updated 1 keywords\n" {
		t.Fatalf("keywords pin output = %q", out)
	}
	if out = f.mustRun(t, "keywords", "pin", "--project", pid, "--config", configID, "--ids", pinID, "--unpin"); out != "Updated 1 keywords\n" {
		t.Fatalf("keywords pin --unpin output = %q", out)
	}
	f.wantExit(t, 2, "keywords", "remove", "--project", pid, "--config", configID, "--ids", "not-a-uuid")
	f.wantExit(t, 3, "keywords", "pin", "--project", pid, "--config", configID, "--ids", uuid.NewString())

	// estimate: 10 keywords x both devices at depth 20.
	const wantEstimate = "Estimate: $0.0660 USD max (10 keywords x 2 devices x 2 reads, depth 20)\n"
	if out = f.mustRun(t, "estimate", "--project", pid, "--config", configID); out != wantEstimate {
		t.Fatalf("estimate output = %q, want %q", out, wantEstimate)
	}
	est := decodeRankJSON[rank.CostEstimate](t, "estimate json",
		f.mustRun(t, "estimate", "--project", pid, "--config", configID, "--additional", "x1,x2", "--format", "json"))
	if est.KeywordCount != 12 || est.EstimatedCostCredits != 80 {
		t.Fatalf("estimate json = %+v, want 12 keywords and 80 credits", est)
	}

	// run --estimate-only: the estimate with zero outbound calls and no run row.
	if out = f.mustRun(t, "run", "--project", pid, "--config", configID, "--estimate-only"); out != wantEstimate {
		t.Fatalf("run --estimate-only output = %q, want %q", out, wantEstimate)
	}
	// run --max-cost-usd below the estimate: caller ceiling refusal, exit 2.
	f.wantExit(t, 2, "run", "--project", pid, "--config", configID, "--max-cost-usd", "0.01")
	f.wantExit(t, 2, "run", "--project", pid, "--config", configID, "--max-cost-usd", "-1")
	if n := f.calls.Load(); n != 0 {
		t.Fatalf("vendor calls after estimate-only and refused runs = %d, want 0", n)
	}

	// run: enqueued, not executed.
	out = f.mustRun(t, "run", "--project", pid, "--config", configID)
	startedRe := regexp.MustCompile(`^Started rank run ([0-9a-f-]{36}) \(job=([0-9a-f-]{36}), max_est=\$0\.0660\)\n$`)
	if !startedRe.MatchString(out) {
		t.Fatalf("run output = %q, want %s", out, startedRe)
	}
	// A second trigger conflicts with the active run (exit 3).
	f.wantExit(t, 3, "run", "--project", pid, "--config", configID)

	// history: latest results table, json, matrix, keyword history, trend.
	out = f.mustRun(t, "history", "--project", pid, "--config", configID, "--compare", "7d")
	if !strings.Contains(out, "KEYWORD") {
		t.Fatalf("history output = %q", out)
	}
	tableStart := strings.Index(out, "KEYWORD")
	assertHeader(t, "history", out[tableStart:], "KEYWORD", "POS", "DELTA", "URL", "FEATURES")
	latest := decodeRankJSON[rank.LatestResultsResponse](t, "history json",
		f.mustRun(t, "history", "--project", pid, "--config", configID, "--format", "json"))
	if latest.ComparePeriod != "7d" || latest.Run == nil || latest.Run.Status != rank.RunPending || len(latest.Rows) != 20 {
		t.Fatalf("history json = compare %q run %+v rows %d, want 7d, a pending run and 20 rows", latest.ComparePeriod, latest.Run, len(latest.Rows))
	}
	f.wantExit(t, 2, "history", "--project", pid, "--config", configID, "--compare", "5d")

	matrix := decodeRankJSON[rank.PositionMatrixResponse](t, "matrix json",
		f.mustRun(t, "history", "--project", pid, "--config", configID, "--matrix", "--device", "desktop", "--runs", "12", "--format", "json"))
	if matrix.Device != rank.DeviceDesktop || matrix.Runs == nil || matrix.Cells == nil {
		t.Fatalf("matrix json = %+v, want a desktop matrix", matrix)
	}
	// Matrix defaults --runs to 12; device is required.
	f.mustRun(t, "history", "--project", pid, "--config", configID, "--matrix", "--device", "mobile")
	f.wantExit(t, 2, "history", "--project", pid, "--config", configID, "--matrix")
	f.wantExit(t, 2, "history", "--project", pid, "--config", configID, "--matrix", "--device", "desktop", "--runs", "27")

	hist := decodeRankJSON[struct {
		KeywordID uuid.UUID                  `json:"keyword_id"`
		Points    []rank.KeywordHistoryPoint `json:"points"`
	}](t, "keyword history json",
		f.mustRun(t, "history", "--project", pid, "--config", configID, "--keyword-id", pinID, "--format", "json"))
	if hist.KeywordID.String() != pinID || hist.Points == nil {
		t.Fatalf("keyword history json = %+v, want keyword %s with a points array", hist, pinID)
	}
	assertHeader(t, "keyword history", f.mustRun(t, "history", "--project", pid, "--config", configID, "--keyword-id", pinID, "--since-days", "90"),
		"DEVICE", "CHECKED_AT", "POS", "URL")
	f.wantExit(t, 2, "history", "--project", pid, "--config", configID, "--keyword-id", pinID, "--since-days", "731")

	trend := decodeRankJSON[struct {
		Points []rank.ConfigTrendPoint `json:"points"`
	}](t, "trend json", f.mustRun(t, "history", "--project", pid, "--config", configID, "--trend", "--device", "desktop", "--format", "json"))
	if trend.Points == nil {
		t.Fatalf("trend json has no points array")
	}
	f.wantExit(t, 2, "history", "--project", pid, "--config", configID, "--trend", "--matrix", "--device", "desktop")

	// config update --archive, then the archived tracker refuses estimates (exit 2).
	f.mustRun(t, "config", "update", "--project", pid, created.Config.ID.String(), "--archive")
	f.wantExit(t, 2, "estimate", "--project", pid, "--config", created.Config.ID.String())

	if n := f.calls.Load(); n != 0 {
		t.Fatalf("vendor calls = %d, want 0", n)
	}

	// Help pages end with the docs line.
	for _, args := range [][]string{
		{"rank", "--help"},
		{"rank", "config", "create", "--help"},
		{"rank", "keywords", "add", "--help"},
		{"rank", "run", "--help"},
		{"rank", "history", "--help"},
	} {
		stdout, stderr, err := runDomainCLI(t, Deps{}, args...)
		if err != nil {
			t.Fatalf("%v: %v (stderr=%s)", args, err, stderr)
		}
		if !strings.HasSuffix(stdout, "\n"+docsHelpLine+"\n") {
			t.Fatalf("%v help does not end with the docs line: %q", args, stdout)
		}
	}
}

// TestCLIRank_KeywordsFileSizeCap pins the --file cap: a file of exactly 4 MiB is
// read whole, and one byte more is refused instead of being silently truncated.
func TestCLIRank_KeywordsFileSizeCap(t *testing.T) {
	f := newRankCLIFixture(t, "")
	configID := f.createConfigWithKeywords(t, 1)
	pid := f.projectID.String()
	const capBytes = 4 << 20

	write := func(name string, size int) string {
		t.Helper()
		head := "padded keyword\n"
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(head+strings.Repeat("\n", size-len(head))), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}

	atCap := write("at-cap.txt", capBytes)
	if out := f.mustRun(t, "keywords", "add", "--project", pid, "--config", configID, "--file", atCap); out != "Added 1 keywords\n" {
		t.Fatalf("keywords add --file at cap output = %q", out)
	}

	overCap := write("over-cap.txt", capBytes+1)
	_, _, err := f.run(t, "keywords", "add", "--project", pid, "--config", configID, "--file", overCap)
	if code := ExitCode(err); code != 2 || err == nil || !strings.Contains(err.Error(), "--file exceeds 4 MiB") {
		t.Fatalf("over-cap = exit %d, err %v; want exit 2 with %q", code, err, "--file exceeds 4 MiB")
	}
}

// TestCLIRank_RunZeroBudgetIsTriggerRefusal pins R30-F8: with the daily limit at 0.00,
// run (with or without --wait) exits 4 and no run row exists.
func TestCLIRank_RunZeroBudgetIsTriggerRefusal(t *testing.T) {
	f := newRankCLIFixture(t, "0.00")
	configID := f.createConfigWithKeywords(t, 3)
	pid := f.projectID.String()

	f.wantExit(t, 4, "run", "--project", pid, "--config", configID)
	f.wantExit(t, 4, "run", "--project", pid, "--config", configID, "--wait")

	latest := decodeRankJSON[rank.LatestResultsResponse](t, "history json",
		f.mustRun(t, "history", "--project", pid, "--config", configID, "--format", "json"))
	if latest.Run != nil {
		t.Fatalf("run row after budget refusals = %+v, want none", latest.Run)
	}
	if latest.Config.LastSkipReason == nil || *latest.Config.LastSkipReason != rank.SkipBudgetExceeded {
		t.Fatalf("last_skip_reason = %v, want budget_exceeded", latest.Config.LastSkipReason)
	}
	if n := f.calls.Load(); n != 0 {
		t.Fatalf("vendor calls = %d, want 0", n)
	}
}

// TestCLIRank_RunWaitReturnsOnTerminalFailure pins D19 and R30-F8: every task_post
// fails upstream, the job ends failed, and run --wait prints the run's error_message
// and exits 1 without echoing vendor text.
func TestCLIRank_RunWaitReturnsOnTerminalFailure(t *testing.T) {
	prev := rankWaitPollInterval
	rankWaitPollInterval = time.Millisecond
	t.Cleanup(func() { rankWaitPollInterval = prev })

	f := newRankCLIFixture(t, "")
	configID := f.createConfigWithKeywords(t, 2)
	pid := f.projectID.String()

	done := make(chan struct{})
	var stdout, stderr string
	var err error
	go func() {
		defer close(done)
		stdout, stderr, err = f.run(t, "run", "--project", pid, "--config", configID, "--wait")
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("run --wait did not return within 60s")
	}
	if got := ExitCode(err); got != 1 {
		t.Fatalf("run --wait exit = %d (err=%v), want 1 (stdout=%q stderr=%q)", got, err, stdout, stderr)
	}
	const wantMsg = "Our search data provider did not accept every rank check task."
	if !strings.Contains(stdout, wantMsg) {
		t.Fatalf("run --wait stdout = %q, want the run's error_message %q", stdout, wantMsg)
	}
	if !strings.Contains(stdout, "status=failed") {
		t.Fatalf("run --wait stdout = %q, want status=failed", stdout)
	}
	if f.posts.Load() == 0 {
		t.Fatalf("task_post calls = 0, want the job to reach the vendor fake")
	}
	for _, s := range []string{stdout, stderr, fmt.Sprint(err)} {
		if strings.Contains(s, cliRankDFSPassword) || strings.Contains(s, cliRankDFSLogin) {
			t.Fatalf("output leaks vendor credentials: %q", s)
		}
	}

	latest := decodeRankJSON[rank.LatestResultsResponse](t, "history json",
		f.mustRun(t, "history", "--project", pid, "--config", configID, "--format", "json"))
	if latest.Run == nil || latest.Run.Status != rank.RunFailed || latest.Run.ErrorMessage == nil || *latest.Run.ErrorMessage != wantMsg {
		t.Fatalf("latest run = %+v, want failed with %q", latest.Run, wantMsg)
	}
}

// waitFakeRankService serves scripted GetLatestRun statuses for waitForRankRunTerminal.
type waitFakeRankService struct {
	rank.Service
	statuses []string
	calls    atomic.Int32
	runID    uuid.UUID
}

func (s *waitFakeRankService) GetLatestRun(context.Context, uuid.UUID, uuid.UUID) (*rank.RunStatus, error) {
	i := int(s.calls.Add(1)) - 1
	st := s.statuses[min(i, len(s.statuses)-1)]
	return &rank.RunStatus{ID: s.runID, Status: st}, nil
}

func (s *waitFakeRankService) ListRuns(context.Context, uuid.UUID, uuid.UUID, int) ([]rank.RunStatus, error) {
	return nil, nil
}

func TestWaitForRankRunTerminal(t *testing.T) {
	prev := rankWaitPollInterval
	rankWaitPollInterval = time.Millisecond
	t.Cleanup(func() { rankWaitPollInterval = prev })
	pid, cid, rid := uuid.New(), uuid.New(), uuid.New()

	t.Run("polls until terminal", func(t *testing.T) {
		svc := &waitFakeRankService{runID: rid, statuses: []string{rank.RunPending, rank.RunRunning, rank.RunRunning, rank.RunPartial}}
		st, err := waitForRankRunTerminal(context.Background(), svc, pid, cid, rid, nil)
		if err != nil || st == nil || st.Status != rank.RunPartial {
			t.Fatalf("wait = %+v, %v; want partial", st, err)
		}
	})

	t.Run("returns when doneCh closes", func(t *testing.T) {
		prevPoll := rankWaitPollInterval
		rankWaitPollInterval = time.Hour
		defer func() { rankWaitPollInterval = prevPoll }()
		svc := &waitFakeRankService{runID: rid, statuses: []string{rank.RunRunning}}
		doneCh := make(chan struct{})
		close(doneCh)
		st, err := waitForRankRunTerminal(context.Background(), svc, pid, cid, rid, doneCh)
		if err != nil || st == nil || st.Status != rank.RunRunning {
			t.Fatalf("wait after doneCh = %+v, %v; want the current running status", st, err)
		}
	})

	t.Run("returns when ctx is cancelled", func(t *testing.T) {
		prevPoll := rankWaitPollInterval
		rankWaitPollInterval = time.Hour
		defer func() { rankWaitPollInterval = prevPoll }()
		svc := &waitFakeRankService{runID: rid, statuses: []string{rank.RunRunning}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := waitForRankRunTerminal(ctx, svc, pid, cid, rid, nil); err == nil {
			t.Fatal("wait with a cancelled ctx returned nil error")
		}
	})

	t.Run("an unknown run is not found", func(t *testing.T) {
		svc := &waitFakeRankService{runID: uuid.New(), statuses: []string{rank.RunRunning}}
		if _, err := waitForRankRunTerminal(context.Background(), svc, pid, cid, rid, nil); ExitCode(err) != 3 {
			t.Fatalf("wait for an unknown run = %v (exit %d), want not found (exit 3)", err, ExitCode(err))
		}
	})
}

// TestCompositionRoots_RankWired pins that openDBServicesWithOptions exposes the rank
// service and registers rank_check, and that quasarank web mounts the rank routes.
func TestCompositionRoots_RankWired(t *testing.T) {
	isolateDomainCLIEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	dataDir, cacheDir := t.TempDir(), t.TempDir()

	svcs := openInternalTestServices(t, sqlitePath, dataDir, cacheDir, loopbackTestDeps())
	if svcs.rank == nil {
		t.Fatal("openDBServicesWithOptions left dbServices.rank nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dom := "example.com"
	proj, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "Rank Wiring", Domain: &dom})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := svcs.rank.ListConfigs(ctx, proj.ID); err != nil {
		t.Fatalf("svcs.rank.ListConfigs: %v", err)
	}
	job, err := svcs.jobsEngine.Enqueue(ctx, jobs.EnqueueRequest{ProjectID: &proj.ID, JobType: rank.JobTypeRankCheck, Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("enqueue rank_check: %v", err)
	}
	n, err := svcs.jobsEngine.DrainOnce(ctx, 1)
	if err != nil || n != 1 {
		t.Fatalf("DrainOnce = %d, %v; want the rank_check handler to run 1 job", n, err)
	}
	got, err := svcs.jobsRepo.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.Status != jobs.StatusFailed || got.ErrorMessage == nil || !strings.Contains(*got.ErrorMessage, "invalid rank_check payload") {
		t.Fatalf("rank_check job = %s %v, want failed by the rank handler", got.Status, got.ErrorMessage)
	}

	// quasarank web mounts GET /api/v1/projects/{id}/rank/configs.
	webCtx, webCancel := context.WithCancel(context.Background())
	defer webCancel()
	var probeErr error
	var webOut, webErr bytes.Buffer
	deps := loopbackTestDeps()
	deps.Version = "dev"
	deps.Out = &webOut
	deps.ErrOut = &webErr
	deps.LighthouseLookPath = func(string) (string, error) { return "", io.EOF }
	deps.OpenBrowser = func(launchURL string) error {
		defer webCancel()
		client := &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		resp, err := client.Get(launchURL)
		if err != nil {
			probeErr = err
			return nil
		}
		_ = resp.Body.Close()
		var sess *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == httpserver.SessionCookieName {
				sess = c
			}
		}
		parsed, err := url.Parse(launchURL)
		if err != nil || sess == nil {
			probeErr = fmt.Errorf("missing session cookie (err=%v)", err)
			return nil
		}
		req, _ := http.NewRequest(http.MethodGet, parsed.Scheme+"://"+parsed.Host+"/api/v1/projects/"+proj.ID.String()+"/rank/configs", nil)
		req.AddCookie(sess)
		r, err := client.Do(req)
		if err != nil {
			probeErr = err
			return nil
		}
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			probeErr = fmt.Errorf("GET rank/configs status = %d, want 200 (body=%s)", r.StatusCode, body)
			return nil
		}
		var payload struct {
			Configs []rank.ConfigSummary `json:"configs"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || payload.Configs == nil {
			probeErr = fmt.Errorf("GET rank/configs body = %s (err=%v), want a configs array", body, err)
		}
		return nil
	}
	root := NewRootCmd(deps)
	root.SetArgs([]string{
		"web", "--port", "0",
		"--data-dir", dataDir, "--cache-dir", cacheDir,
		"--db-provider", "sqlite", "--sqlite-path", sqlitePath,
	})
	if err := root.ExecuteContext(webCtx); err != nil {
		t.Fatalf("quasarank web failed: %v (stderr=%s)", err, webErr.String())
	}
	if probeErr != nil {
		t.Fatalf("quasarank web probe failed: %v", probeErr)
	}
}
