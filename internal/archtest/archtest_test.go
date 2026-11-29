package archtest_test

import (
	"bufio"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/archtest"
	"github.com/quasarank/quasarank/internal/testutil"
)

const (
	testutilPath = "github.com/quasarank/quasarank/internal/testutil"
	modulePath   = "github.com/quasarank/quasarank"
)

var egressExemptDirs = []string{"internal/infra/netguard", "internal/testutil"}

func TestMain(m *testing.M) { os.Exit(testutil.RunMain(m)) }

// moduleRoot returns the absolute path of the quasarank module root and fails
// unless its go.mod declares the expected module path.
func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("open go.mod at module root: %v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if name, ok := strings.CutPrefix(line, "module "); ok {
			if strings.TrimSpace(name) != modulePath {
				t.Fatalf("go.mod at %s declares module %q, want %q", root, name, modulePath)
			}
			return root
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	t.Fatalf("go.mod at %s has no module directive", root)
	return ""
}

type fileLineRule struct {
	File string
	Line int
	Rule string
}

func project(vs []archtest.Violation) []fileLineRule {
	out := make([]fileLineRule, 0, len(vs))
	for _, v := range vs {
		out = append(out, fileLineRule{v.File, v.Line, v.Rule})
	}
	return out
}

func TestCheckTestMainCoverage_Fixtures(t *testing.T) {
	got, err := archtest.CheckTestMainCoverage("testdata/testmain", testutilPath)
	if err != nil {
		t.Fatalf("CheckTestMainCoverage: unexpected error: %v", err)
	}
	want := []fileLineRule{
		{"missing/x_test.go", 1, "testmain"},
		{"norunmain/x_test.go", 8, "testmain"},
	}
	if g := project(got); !reflect.DeepEqual(g, want) {
		t.Fatalf("CheckTestMainCoverage violations = %+v, want %+v", g, want)
	}
	for _, v := range got {
		if v.Msg == "" {
			t.Errorf("violation %s:%d has an empty Msg", v.File, v.Line)
		}
	}
}

func TestCheckEgressConstructors_Fixtures(t *testing.T) {
	got, err := archtest.CheckEgressConstructors("testdata/egress", egressExemptDirs)
	if err != nil {
		t.Fatalf("CheckEgressConstructors: unexpected error: %v", err)
	}
	lines := map[string][]int{}
	for _, v := range got {
		if v.File != "pkg/bad.go" && v.File != "pkg/dns.go" {
			t.Errorf("unexpected violation outside pkg/bad.go and pkg/dns.go: %s", v)
		}
		if v.Rule != "egress" {
			t.Errorf("violation %s has rule %q, want %q", v, v.Rule, "egress")
		}
		lines[v.File] = append(lines[v.File], v.Line)
	}
	if want := []int{10, 11, 12, 13, 14, 15, 19, 20, 21, 22, 23, 24}; !reflect.DeepEqual(lines["pkg/bad.go"], want) {
		t.Fatalf("CheckEgressConstructors pkg/bad.go lines = %v, want %v", lines["pkg/bad.go"], want)
	}
	if want := []int{10, 11, 12, 13, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26}; !reflect.DeepEqual(lines["pkg/dns.go"], want) {
		t.Fatalf("CheckEgressConstructors pkg/dns.go lines = %v, want %v", lines["pkg/dns.go"], want)
	}
}

func TestViolation_String(t *testing.T) {
	v := archtest.Violation{File: "a/b.go", Line: 3, Rule: "egress", Msg: "use netguard"}
	if got, want := v.String(), "a/b.go:3: [egress] use netguard"; got != want {
		t.Fatalf("Violation.String() = %q, want %q", got, want)
	}
}

func TestRepo_EveryTestPackageCallsRunMain(t *testing.T) {
	vs, err := archtest.CheckTestMainCoverage(moduleRoot(t), testutilPath)
	if err != nil {
		t.Fatalf("CheckTestMainCoverage: %v", err)
	}
	for _, v := range vs {
		t.Error(v.String())
	}
}

func TestCheckMakeTestEnv_FlagsEnvLoadingThatReachesTest(t *testing.T) {
	got, err := archtest.CheckMakeTestEnv("testdata/make/Makefile.bad")
	if err != nil {
		t.Fatalf("CheckMakeTestEnv: unexpected error: %v", err)
	}
	var lines []int
	for _, v := range got {
		if v.File != "Makefile.bad" {
			t.Errorf("violation %s has File %q, want %q", v, v.File, "Makefile.bad")
		}
		if v.Rule != "make-test-env" {
			t.Errorf("violation %s has rule %q, want %q", v, v.Rule, "make-test-env")
		}
		if v.Msg == "" {
			t.Errorf("violation %s:%d has an empty Msg", v.File, v.Line)
		}
		if !strings.Contains(v.Msg, "QUASARANK_TEST_DATABASE_URL") {
			t.Errorf("violation %s:%d Msg %q must mention QUASARANK_TEST_DATABASE_URL", v.File, v.Line, v.Msg)
		}
		if strings.Contains(v.Msg, "LAB_TEST_DATABASE_URL") {
			t.Errorf("violation %s:%d Msg %q must not mention legacy LAB_TEST_DATABASE_URL", v.File, v.Line, v.Msg)
		}
		lines = append(lines, v.Line)
	}
	if want := []int{1, 2, 9}; !reflect.DeepEqual(lines, want) {
		t.Fatalf("CheckMakeTestEnv lines = %v, want %v (line 5 is the dev recipe and must not be reported)", lines, want)
	}
}

func TestCheckMakeTestEnv_MissingFile(t *testing.T) {
	if _, err := archtest.CheckMakeTestEnv("testdata/make/does-not-exist"); err == nil {
		t.Fatal("CheckMakeTestEnv on a missing file: want an error, got nil")
	}
}

func TestRepo_MakeTestDoesNotLoadEnvLocal(t *testing.T) {
	got, err := archtest.CheckMakeTestEnv(filepath.Join(moduleRoot(t), "Makefile"))
	if err != nil {
		t.Fatalf("CheckMakeTestEnv: %v", err)
	}
	for _, v := range got {
		t.Error(v.String())
	}
}

func TestRepo_ProductionEgressGoesThroughNetguard(t *testing.T) {
	vs, err := archtest.CheckEgressConstructors(moduleRoot(t), egressExemptDirs)
	if err != nil {
		t.Fatalf("CheckEgressConstructors: %v", err)
	}
	for _, v := range vs {
		t.Error(v.String())
	}
}

func TestCheckEnvReadsUseAlias_Fixtures(t *testing.T) {
	got, err := archtest.CheckEnvReadsUseAlias("testdata/envread", nil)
	if err != nil {
		t.Fatalf("CheckEnvReadsUseAlias: unexpected error: %v", err)
	}
	var lines []int
	for _, v := range got {
		if v.File != "pkg/read.go" {
			t.Errorf("violation %s has File %q, want %q", v, v.File, "pkg/read.go")
		}
		if v.Rule != "env-alias" {
			t.Errorf("violation %s has rule %q, want %q", v, v.Rule, "env-alias")
		}
		if v.Msg == "" {
			t.Errorf("violation %s:%d has an empty Msg", v.File, v.Line)
		}
		if !strings.Contains(v.Msg, "QUASARANK_*") {
			t.Errorf("violation %s:%d Msg %q must mention QUASARANK_*", v.File, v.Line, v.Msg)
		}
		if strings.Contains(v.Msg, `config.LookupEnv("LAB_...")`) {
			t.Errorf("violation %s:%d Msg %q must not recommend legacy config.LookupEnv(\"LAB_...\")", v.File, v.Line, v.Msg)
		}
		lines = append(lines, v.Line)
	}
	if want := []int{6, 7}; !reflect.DeepEqual(lines, want) {
		t.Fatalf("CheckEnvReadsUseAlias lines = %v, want %v (line 8 reads HOME and must not be reported)", lines, want)
	}
}

func TestRepo_EnvReadsUseConfigLookupEnv(t *testing.T) {
	vs, err := archtest.CheckEnvReadsUseAlias(moduleRoot(t), []string{"internal/config/envalias.go"})
	if err != nil {
		t.Fatalf("CheckEnvReadsUseAlias: %v", err)
	}
	for _, v := range vs {
		t.Error(v.String())
	}
}

func TestRepo_DBDriverIsolation(t *testing.T) {
	vs, err := archtest.CheckDBDriverIsolation(moduleRoot(t))
	if err != nil {
		t.Fatalf("CheckDBDriverIsolation: %v", err)
	}
	for _, v := range vs {
		t.Error(v.String())
	}
}

func TestCheckDBDriverIsolation(t *testing.T) {
	root := t.TempDir()
	writeFixture := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	// Disallowed: pgx in internal/app/foo/bar.go
	writeFixture("internal/app/foo/bar.go", `package foo

import (
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

var _ *pgconn.PgError
var _ = postgres.SanitizeNUL
`)

	// Disallowed: internal/infra/sqlite in internal/app/foo/baz.go
	writeFixture("internal/app/foo/baz.go", `package foo

import (
	"github.com/quasarank/quasarank/internal/infra/sqlite"
)

var _ *sqlite.DB
`)

	// Disallowed: modernc.org/sqlite in internal/transport/cli/x.go
	writeFixture("internal/transport/cli/x.go", `package cli

import (
	_ "modernc.org/sqlite"
	"modernc.org/sqlite/lib"
)

var _ = sqlite3.SQLITE_OK
`)

	// Allowed: drivers in internal/infra/{postgres,sqlite,db}
	writeFixture("internal/infra/postgres/ok.go", `package postgres

import "github.com/jackc/pgx/v5/pgxpool"

var _ *pgxpool.Pool
`)
	writeFixture("internal/infra/sqlite/ok.go", `package sqlite

import (
	_ "modernc.org/sqlite"
	"modernc.org/sqlite/lib"
)

var _ = sqlite3.SQLITE_OK
`)
	writeFixture("internal/infra/db/ok.go", `package db

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	_ "modernc.org/sqlite"
)

var _ *pgxpool.Pool
var _ *postgres.AuditRepository
var _ *sqlite.DB
`)

	// Allowed: *_test.go files anywhere may import drivers and infra adapters.
	writeFixture("internal/app/foo/bar_test.go", `package foo_test

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	_ "modernc.org/sqlite"
)

var _ *pgxpool.Pool
var _ *postgres.AuditRepository
var _ *sqlite.DB
`)

	got, err := archtest.CheckDBDriverIsolation(root)
	if err != nil {
		t.Fatalf("CheckDBDriverIsolation: unexpected error: %v", err)
	}
	want := []fileLineRule{
		{"internal/app/foo/bar.go", 4, "db-driver-isolation"},
		{"internal/app/foo/bar.go", 5, "db-driver-isolation"},
		{"internal/app/foo/baz.go", 4, "db-driver-isolation"},
		{"internal/transport/cli/x.go", 4, "db-driver-isolation"},
		{"internal/transport/cli/x.go", 5, "db-driver-isolation"},
	}
	if g := project(got); !reflect.DeepEqual(g, want) {
		t.Fatalf("CheckDBDriverIsolation violations = %+v, want %+v", g, want)
	}
	for _, v := range got {
		if v.Msg == "" {
			t.Errorf("violation %s:%d has empty Msg", v.File, v.Line)
		}
	}
}
