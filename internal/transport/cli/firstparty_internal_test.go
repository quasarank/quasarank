package cli

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
)

// openInternalTestServices opens the openDBServicesWithOptions composition root on
// the given SQLite file, data and cache directories, and closes it on cleanup.
func openInternalTestServices(t *testing.T, sqlitePath, dataDir, cacheDir string, deps Deps) *dbServices {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetErr(io.Discard)
	gf := &globalFlags{}
	flags := cmd.Flags()
	flags.StringVar(&gf.dataDir, "data-dir", "", "")
	flags.StringVar(&gf.cacheDir, "cache-dir", "", "")
	flags.StringVar(&gf.dbProvider, "db-provider", "", "")
	flags.StringVar(&gf.sqlitePath, "sqlite-path", "", "")
	flags.StringVar(&gf.format, "format", "json", "")
	for name, value := range map[string]string{
		"data-dir":    dataDir,
		"cache-dir":   cacheDir,
		"db-provider": "sqlite",
		"sqlite-path": sqlitePath,
	} {
		if err := flags.Set(name, value); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	svcs, err := openDBServicesWithOptions(ctx, cmd, gf, dbServiceOptions{deps: deps})
	if err != nil {
		t.Fatalf("openDBServicesWithOptions: %v", err)
	}
	t.Cleanup(svcs.Close)
	return svcs
}

func loopbackTestDeps() Deps {
	return Deps{
		ScraperNetGuard:  netguard.NewTestClientAllowLoopback(),
		AuditNetGuard:    netguard.NewTestClientAllowLoopback(),
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
	}
}

func TestResolveProjectRefOrSole(t *testing.T) {
	svcs := openInternalTestServices(t, testutil.NewTempSQLitePath(t), t.TempDir(), t.TempDir(), loopbackTestDeps())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("zero projects is a validation error and creates nothing", func(t *testing.T) {
		_, err := resolveProjectRefOrSole(ctx, svcs.projects, "")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want domain.ErrValidation", err)
		}
		if !strings.Contains(err.Error(), "--project") {
			t.Fatalf("err = %q, want it to name --project", err)
		}
		list, lErr := svcs.projects.List(ctx, true, false)
		if lErr != nil {
			t.Fatalf("list: %v", lErr)
		}
		if len(list) != 0 {
			t.Fatalf("resolver created %d project(s); it must never auto-create", len(list))
		}
	})

	firstDomain := "first.example.com"
	first, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "First Project", Domain: &firstDomain})
	if err != nil {
		t.Fatalf("create first project: %v", err)
	}

	t.Run("sole active project resolves without a ref", func(t *testing.T) {
		for _, raw := range []string{"", "   "} {
			got, err := resolveProjectRefOrSole(ctx, svcs.projects, raw)
			if err != nil {
				t.Fatalf("resolve(%q): %v", raw, err)
			}
			if got != first.ID {
				t.Fatalf("resolve(%q) = %s, want %s", raw, got, first.ID)
			}
		}
	})

	secondDomain := "second.example.com"
	second, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "Second Project", Domain: &secondDomain})
	if err != nil {
		t.Fatalf("create second project: %v", err)
	}

	t.Run("two projects without a ref is a validation error", func(t *testing.T) {
		_, err := resolveProjectRefOrSole(ctx, svcs.projects, "")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want domain.ErrValidation", err)
		}
		if want := "--project is required when more than one project exists"; !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want it to contain %q", err, want)
		}
	})

	t.Run("explicit refs go through resolveProjectRef", func(t *testing.T) {
		for raw, want := range map[string]uuid.UUID{
			second.ID.String():   second.ID,
			"second.example.com": second.ID,
			"First Project":      first.ID,
		} {
			got, err := resolveProjectRefOrSole(ctx, svcs.projects, raw)
			if err != nil {
				t.Fatalf("resolve(%q): %v", raw, err)
			}
			if got != want {
				t.Fatalf("resolve(%q) = %s, want %s", raw, got, want)
			}
		}
		if _, err := resolveProjectRefOrSole(ctx, svcs.projects, "missing.example.org"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown ref err = %v, want domain.ErrNotFound", err)
		}
	})
}
