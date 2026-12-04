package cli

import (
	"crypto/rand"
	"log/slog"
	"time"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

// newReportTemplates builds the report template service. Both roots call it
// before projctx, so the project context lists report templates (m22).
func newReportTemplates(bundle *db.Bundle, projectsSvc *projects.Service) *reports.TemplateService {
	return reports.NewTemplateService(bundle.ReportTemplates, projectsSvc, time.Now)
}

// reportingRuntimeOptions carries what the Wave 50 reporting services need:
// storage, the cache, the project service, the master key, the process's one
// widget store (A50-8), the already-built template service (m22), and the
// first-party readers taken from firstPartyRuntime and the rank runtime.
type reportingRuntimeOptions struct {
	bundle    *db.Bundle
	cache     *filecache.Store
	projects  *projects.Service
	templates *reports.TemplateService
	masterKey []byte
	widgets   *mcptransport.WidgetStore
	logger    *slog.Logger
	gsc       gsc.GSCReader
	ga4       ga4.GA4Reader
	rank      rank.Service
}

// reportingRuntime holds the dashboard, reports, templates and embeds services
// shared by `quasarank web`, `quasarank mcp` and the DB-backed CLI commands.
// Every field is a non-nil pointer. widgets is the store the root also hands
// to mcptransport.ToolDeps.Widgets; snapshots resolves embed snapshot keys
// through that same store.
type reportingRuntime struct {
	dashboard *dashboard.Service
	reports   *reports.Service
	templates *reports.TemplateService
	embeds    *embeds.Service
	widgets   *mcptransport.WidgetStore
	snapshots *serpSnapshotResolver
}

// compositionWiring is what a composition root reports to Deps.wiringObserver
// (tests only) once its services are built: the MCP tool deps, the reporting
// runtime, and for `quasarank web` the HTTP options.
type compositionWiring struct {
	root      string
	toolDeps  mcptransport.ToolDeps
	reporting reportingRuntime
	http      *httpserver.Options
}

// observeWiring hands w to the test observer, if any.
func (d Deps) observeWiring(w compositionWiring) {
	if d.wiringObserver != nil {
		d.wiringObserver(w)
	}
}

// newReportingRuntime wires the reporting services (spec 50 section 1.3).
// Clocks are time.Now, random sources crypto/rand, and the embed data limiter
// allows 60 reads per 60s per token (D27).
func newReportingRuntime(o reportingRuntimeOptions) reportingRuntime {
	search := dashboard.NewSearchSummaryReader(
		o.bundle.DashboardSearchConnections,
		newGSCMetricsAdapter(o.gsc, time.Now),
		newGA4OrganicAdapter(o.ga4),
	)
	dashSvc := dashboard.NewService(dashboard.Deps{
		Projects: newDashboardProjectReader(o.projects),
		Claims:   o.bundle.Claims,
		Cache:    o.cache,
		Audit:    o.bundle.DashboardAudit,
		Search:   search,
		Rank:     o.bundle.DashboardRank,
		AIVis:    o.bundle.DashboardAIVis,
		Now:      time.Now,
		Logger:   o.logger,
	})
	reportSvc := reports.NewService(reports.ServiceDeps{
		Repo:      o.bundle.Reports,
		Templates: o.bundle.ReportTemplates,
		Projects:  o.projects,
		MasterKey: o.masterKey,
		Now:       time.Now,
		Rand:      rand.Reader,
	})
	snapshots := newSerpSnapshotResolver(o.widgets)
	embedSvc := embeds.NewService(embeds.ServiceDeps{
		Repo:      o.bundle.Embeds,
		Projects:  o.projects,
		Data:      embeds.NewDataReader(newRankEmbedSource(o.rank), newGSCEmbedSource(o.gsc)),
		Snapshots: snapshots,
		Limiter:   embeds.NewRateLimiter(embeds.DefaultRateLimit, embeds.DefaultRateWindow, time.Now),
		Now:       time.Now,
		Rand:      rand.Reader,
	})
	return reportingRuntime{
		dashboard: dashSvc,
		reports:   reportSvc,
		templates: o.templates,
		embeds:    embedSvc,
		widgets:   o.widgets,
		snapshots: snapshots,
	}
}
