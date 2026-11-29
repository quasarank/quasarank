// Package archtest holds source-level architecture gates that parse the Go
// files of a module and report rule violations. The checkers are pure
// functions over a directory tree so that each module can run them from its
// own tests. This file depends on the standard library only.
package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Violation is one rule breach found in a scanned tree.
type Violation struct {
	File string // slash-separated, relative to the scanned root
	Line int
	Rule string // "testmain" | "egress" | "make-test-env" | "env-alias" | "db-driver-isolation"
	Msg  string
}

// String renders the violation as "<File>:<Line>: [<Rule>] <Msg>".
func (v Violation) String() string {
	return fmt.Sprintf("%s:%d: [%s] %s", v.File, v.Line, v.Rule, v.Msg)
}

const (
	ruleTestMain          = "testmain"
	ruleEgress            = "egress"
	ruleMakeTestEnv       = "make-test-env"
	ruleEnvAlias          = "env-alias"
	ruleDBDriverIsolation = "db-driver-isolation"
)

// skippedDirNames are directory names never descended into below the root.
var skippedDirNames = map[string]bool{
	"web":          true,
	"bin":          true,
	"tmp":          true,
	"node_modules": true,
	"testdata":     true,
	"vendor":       true,
}

// goFile is one Go source file found by walkGoFiles.
type goFile struct {
	abs    string // OS path usable with os/go/parser
	rel    string // slash-separated path relative to the scanned root
	relDir string // slash-separated directory of rel ("." for the root)
	isTest bool   // name ends with _test.go
}

// walkGoFiles calls fn for every .go file below root in lexical order,
// skipping skippedDirNames and any directory whose name starts with "." or
// "_". The root itself is never skipped.
func walkGoFiles(root string, fn func(goFile) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == root {
				return nil
			}
			name := d.Name()
			if skippedDirNames[name] || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		return fn(goFile{
			abs:    p,
			rel:    rel,
			relDir: path.Dir(rel),
			isTest: strings.HasSuffix(d.Name(), "_test.go"),
		})
	})
}

// parseGoFile parses f with full bodies and wraps any error with its path.
func parseGoFile(fset *token.FileSet, f goFile) (*ast.File, error) {
	file, err := parser.ParseFile(fset, f.abs, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("archtest: parse %s: %w", f.rel, err)
	}
	return file, nil
}

// localImportNames returns the names under which file refers to importPath.
// The default name is the last path element; blank and dot imports are
// ignored because they cannot appear as a selector qualifier.
func localImportNames(file *ast.File, importPath string) map[string]bool {
	names := map[string]bool{}
	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil || p != importPath {
			continue
		}
		if spec.Name != nil {
			if spec.Name.Name != "_" && spec.Name.Name != "." {
				names[spec.Name.Name] = true
			}
			continue
		}
		names[path.Base(p)] = true
	}
	return names
}

// qualified reports whether expr is the selector <q>.<sel> with q in names
// and sel in sels, and returns sel.
func qualified(expr ast.Expr, names map[string]bool, sels map[string]bool) (string, bool) {
	se, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	id, ok := se.X.(*ast.Ident)
	if !ok || !names[id.Name] || !sels[se.Sel.Name] {
		return "", false
	}
	return se.Sel.Name, true
}

func sortViolations(vs []Violation) {
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].File != vs[j].File {
			return vs[i].File < vs[j].File
		}
		return vs[i].Line < vs[j].Line
	})
}

// CheckTestMainCoverage reports every directory below root that holds
// *_test.go files but has no TestMain, and every TestMain whose body does not
// call <local name of testutilImportPath>.RunMain.
func CheckTestMainCoverage(root, testutilImportPath string) ([]Violation, error) {
	type dirState struct {
		firstTest   string
		hasTestMain bool
	}
	fset := token.NewFileSet()
	dirs := map[string]*dirState{}
	var order []string
	var out []Violation
	fixHint := "func TestMain(m *testing.M) { os.Exit(testutil.RunMain(m)) }"

	err := walkGoFiles(root, func(f goFile) error {
		if !f.isTest {
			return nil
		}
		st, ok := dirs[f.relDir]
		if !ok {
			st = &dirState{firstTest: f.rel}
			dirs[f.relDir] = st
			order = append(order, f.relDir)
		} else if f.rel < st.firstTest {
			st.firstTest = f.rel
		}
		file, err := parseGoFile(fset, f)
		if err != nil {
			return err
		}
		names := localImportNames(file, testutilImportPath)
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name != "TestMain" {
				continue
			}
			st.hasTestMain = true
			if !callsRunMain(fd.Body, names) {
				out = append(out, Violation{
					File: f.rel,
					Line: fset.Position(fd.Pos()).Line,
					Rule: ruleTestMain,
					Msg: fmt.Sprintf("TestMain does not call RunMain from %s; use %s so tests run behind the egress and env guardrails",
						testutilImportPath, fixHint),
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, dir := range order {
		st := dirs[dir]
		if st.hasTestMain {
			continue
		}
		out = append(out, Violation{
			File: st.firstTest,
			Line: 1,
			Rule: ruleTestMain,
			Msg: fmt.Sprintf("test directory %s declares no TestMain; add %s (importing %s)",
				dir, fixHint, testutilImportPath),
		})
	}
	sortViolations(out)
	return out, nil
}

var runMainSel = map[string]bool{"RunMain": true}

func callsRunMain(body *ast.BlockStmt, testutilNames map[string]bool) bool {
	if body == nil || len(testutilNames) == 0 {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok {
			if _, ok := qualified(call.Fun, testutilNames, runMainSel); ok {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

var (
	httpConstructTypes = map[string]bool{"Transport": true}
	netConstructTypes  = map[string]bool{"Dialer": true, "Resolver": true}
	httpBannedCalls    = map[string]bool{"Get": true, "Post": true, "Head": true, "PostForm": true}
	netBannedCalls     = map[string]bool{
		"Dial": true, "DialTimeout": true,
		"LookupHost": true, "LookupIP": true, "LookupAddr": true, "LookupCNAME": true,
		"LookupMX": true, "LookupNS": true, "LookupSRV": true, "LookupTXT": true, "LookupPort": true,
	}
	httpBannedVars = map[string]bool{"DefaultClient": true, "DefaultTransport": true}
	netBannedVars  = map[string]bool{"DefaultResolver": true}
)

const egressFix = "route outbound network access through internal/infra/netguard (DNS through netguard.DefaultResolver())"

// CheckEgressConstructors reports, in non-test files outside exemptDirs
// (slash-separated prefixes relative to root), every http.Transport,
// net.Dialer or net.Resolver construction (literal, with or without &, or
// new), every http.Get/Post/Head/PostForm, net.Dial/DialTimeout and
// package-level net.Lookup{Host,IP,Addr,CNAME,MX,NS,SRV,TXT,Port} call, and
// every http.DefaultClient, http.DefaultTransport or net.DefaultResolver
// reference. Import aliases are honored.
func CheckEgressConstructors(root string, exemptDirs []string) ([]Violation, error) {
	fset := token.NewFileSet()
	var out []Violation
	err := walkGoFiles(root, func(f goFile) error {
		if f.isTest || underAny(f.relDir, exemptDirs) {
			return nil
		}
		file, err := parseGoFile(fset, f)
		if err != nil {
			return err
		}
		httpNames := localImportNames(file, "net/http")
		netNames := localImportNames(file, "net")
		if len(httpNames) == 0 && len(netNames) == 0 {
			return nil
		}
		report := func(n ast.Node, what string) {
			out = append(out, Violation{
				File: f.rel,
				Line: fset.Position(n.Pos()).Line,
				Rule: ruleEgress,
				Msg:  fmt.Sprintf("%s bypasses the egress guard; %s", what, egressFix),
			})
		}
		constructed := func(expr ast.Expr) (string, bool) {
			if sel, ok := qualified(expr, httpNames, httpConstructTypes); ok {
				return "http." + sel, true
			}
			if sel, ok := qualified(expr, netNames, netConstructTypes); ok {
				return "net." + sel, true
			}
			return "", false
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				if name, ok := constructed(n.Type); ok {
					report(n, name+"{} literal")
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 {
					if name, ok := constructed(n.Args[0]); ok {
						report(n, "new("+name+")")
					}
				}
				if sel, ok := qualified(n.Fun, httpNames, httpBannedCalls); ok {
					report(n, "http."+sel+" call")
				}
				if sel, ok := qualified(n.Fun, netNames, netBannedCalls); ok {
					report(n, "net."+sel+" call")
				}
			case *ast.SelectorExpr:
				if sel, ok := qualified(n, httpNames, httpBannedVars); ok {
					report(n, "http."+sel)
				}
				if sel, ok := qualified(n, netNames, netBannedVars); ok {
					report(n, "net."+sel)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortViolations(out)
	return out, nil
}

var (
	osEnvReadCalls     = map[string]bool{"Getenv": true, "LookupEnv": true}
	aliasedEnvPrefixes = []string{"QUASARANK_", "LAB_"}
)

const envAliasFix = "read QUASARANK_* variables through config.LookupEnv or config.LookupProcessEnv (LAB_* is retired)"

// CheckEnvReadsUseAlias reports, in non-test files outside internal/testutil
// and outside allowFiles (slash-separated paths relative to root), every
// os.Getenv or os.LookupEnv call whose first argument is a string literal
// starting with "QUASARANK_" or retired "LAB_". Import aliases are honored.
func CheckEnvReadsUseAlias(root string, allowFiles []string) ([]Violation, error) {
	allowed := make(map[string]bool, len(allowFiles))
	for _, f := range allowFiles {
		allowed[path.Clean(filepath.ToSlash(f))] = true
	}
	fset := token.NewFileSet()
	var out []Violation
	err := walkGoFiles(root, func(f goFile) error {
		if f.isTest || allowed[f.rel] || underAny(f.relDir, []string{"internal/testutil"}) {
			return nil
		}
		file, err := parseGoFile(fset, f)
		if err != nil {
			return err
		}
		osNames := localImportNames(file, "os")
		if len(osNames) == 0 {
			return nil
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := qualified(call.Fun, osNames, osEnvReadCalls)
			if !ok {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			name, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, prefix := range aliasedEnvPrefixes {
				if strings.HasPrefix(name, prefix) {
					out = append(out, Violation{
						File: f.rel,
						Line: fset.Position(call.Pos()).Line,
						Rule: ruleEnvAlias,
						Msg:  fmt.Sprintf("os.%s(%q) bypasses config env lookup; %s", sel, name, envAliasFix),
					})
					break
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortViolations(out)
	return out, nil
}

// underAny reports whether the slash-separated dir equals or lies below any
// of the slash-separated prefixes.
func underAny(dir string, prefixes []string) bool {
	for _, p := range prefixes {
		p = strings.TrimSuffix(path.Clean(filepath.ToSlash(p)), "/")
		if dir == p || strings.HasPrefix(dir, p+"/") {
			return true
		}
	}
	return false
}

const makeTestEnvFix = "make test must not load .env files; DB test helpers read QUASARANK_TEST_DATABASE_URL from .env.local themselves"

// CheckMakeTestEnv reports env loading in the Makefile at makefilePath that
// reaches the test target: (a) a top-level include, -include or sinclude line
// whose arguments contain ".env"; (b) a top-level bare "export" line, which
// exports every make variable; (c) any line of the "test:" recipe (the
// TAB-indented lines after the line matching ^test:) that contains ".env",
// "source " or "set -a". "export NAME" lines and other targets' recipes are
// allowed, and lines inside define ... endef blocks are never inspected.
// Blank and comment lines do not end a recipe. Violation.File is the base
// name of makefilePath (for example "Makefile").
func CheckMakeTestEnv(makefilePath string) ([]Violation, error) {
	data, err := os.ReadFile(makefilePath)
	if err != nil {
		return nil, fmt.Errorf("archtest: read makefile: %w", err)
	}
	file := filepath.Base(makefilePath)
	var out []Violation
	report := func(line int, msg string) {
		out = append(out, Violation{
			File: file,
			Line: line,
			Rule: ruleMakeTestEnv,
			Msg:  msg + "; " + makeTestEnvFix,
		})
	}
	defineDepth := 0
	inTestRecipe := false
	for i, raw := range strings.Split(string(data), "\n") {
		lineNo := i + 1
		raw = strings.TrimSuffix(raw, "\r")
		if defineDepth > 0 {
			switch makeDirective(raw) {
			case "endef":
				defineDepth--
			case "define":
				defineDepth++
			}
			continue
		}
		if strings.HasPrefix(raw, "\t") {
			if inTestRecipe && (strings.Contains(raw, ".env") ||
				strings.Contains(raw, "source ") || strings.Contains(raw, "set -a")) {
				report(lineNo, "test recipe loads environment: "+strings.TrimSpace(raw))
			}
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		inTestRecipe = false
		if makeDirective(raw) == "define" {
			defineDepth++
			continue
		}
		fields := strings.Fields(stripMakeComment(trimmed))
		switch {
		case len(fields) == 0:
		case fields[0] == "include" || fields[0] == "-include" || fields[0] == "sinclude":
			if strings.Contains(strings.Join(fields[1:], " "), ".env") {
				report(lineNo, fields[0]+" of an env file reaches every target")
			}
		case fields[0] == "export" && len(fields) == 1:
			report(lineNo, "bare export exports every make variable to every recipe")
		case strings.HasPrefix(raw, "test:") && !strings.HasPrefix(raw, "test:="):
			inTestRecipe = true
		}
	}
	return out, nil
}

// makeDirective returns "define" or "endef" when line opens or closes a make
// define block (allowing override, export and private qualifiers before
// define), and "" otherwise. TAB-indented lines are never directives.
func makeDirective(line string) string {
	if strings.HasPrefix(line, "\t") {
		return ""
	}
	fields := strings.Fields(stripMakeComment(line))
	for len(fields) > 0 && (fields[0] == "override" || fields[0] == "export" || fields[0] == "private") {
		fields = fields[1:]
	}
	if len(fields) > 0 && (fields[0] == "define" || fields[0] == "endef") {
		return fields[0]
	}
	return ""
}

// stripMakeComment drops a trailing make comment starting at the first #.
func stripMakeComment(line string) string {
	if i := strings.IndexByte(line, '#'); i >= 0 {
		return line[:i]
	}
	return line
}

var (
	dbDriverAllowedDirs = []string{
		"internal/infra/postgres",
		"internal/infra/sqlite",
		"internal/infra/db",
	}
	dbDriverBannedPrefixes = []string{
		"github.com/jackc/pgx",
		"modernc.org/sqlite",
	}
	infraDBAdapterPrefixes = []string{
		"github.com/quasarank/quasarank/internal/infra/postgres",
		"github.com/quasarank/quasarank/internal/infra/sqlite",
	}
)

// CheckDBDriverIsolation reports non-test Go files that violate database driver
// or persistence adapter isolation:
//   - importing github.com/jackc/pgx (or any subpackage) or modernc.org/sqlite
//     (or any subpackage) outside internal/infra/postgres, internal/infra/sqlite,
//     or internal/infra/db;
//   - importing internal/infra/postgres or internal/infra/sqlite from any file
//     under internal/app/.
func CheckDBDriverIsolation(root string) ([]Violation, error) {
	fset := token.NewFileSet()
	var out []Violation
	err := walkGoFiles(root, func(f goFile) error {
		if f.isTest {
			return nil
		}
		file, err := parseGoFile(fset, f)
		if err != nil {
			return err
		}
		inApp := underAny(f.relDir, []string{"internal/app"})
		inDriverDir := underAny(f.relDir, dbDriverAllowedDirs)

		for _, spec := range file.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			line := fset.Position(spec.Pos()).Line
			if !inDriverDir && matchesImportPrefix(imp, dbDriverBannedPrefixes) {
				out = append(out, Violation{
					File: f.rel,
					Line: line,
					Rule: ruleDBDriverIsolation,
					Msg:  fmt.Sprintf("imports database driver %q outside internal/infra/{postgres,sqlite,db}; depend on domain/app repository interfaces instead", imp),
				})
				continue
			}
			if inApp && matchesImportPrefix(imp, infraDBAdapterPrefixes) {
				out = append(out, Violation{
					File: f.rel,
					Line: line,
					Rule: ruleDBDriverIsolation,
					Msg:  fmt.Sprintf("imports persistence adapter %q inside internal/app; depend on domain/app interfaces and inject adapters at the composition root", imp),
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortViolations(out)
	return out, nil
}

func matchesImportPrefix(imp string, prefixes []string) bool {
	for _, p := range prefixes {
		if imp == p || strings.HasPrefix(imp, p+"/") {
			return true
		}
	}
	return false
}
