package db

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/backlinks"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
)

// Bundle holds the resolved database provider and its wired persistence adapters.
// GA4Connections is the same store instance as GoogleConnections.
type Bundle struct {
	Provider          string
	Projects          projects.Repository
	Claims            projects.ClaimStore
	Context           projctx.Store
	Jobs              jobs.Store
	Audits            domain.AuditRepository
	SpendLedger       domain.SpendLedgerStore
	KeywordsRepo      keywords.Repository
	BacklinkSnapshots backlinks.SnapshotStore
	AIVisRepo         aivis.Repository
	GoogleConnections google.ConnectionStore
	GA4Connections    ga4.ConnectionRepository
	IndexNowKeys      indexnow.KeyStore
	RankRepo          rank.Repository
	Reports           reports.ReportRepository
	ReportTemplates   reports.TemplateRepository
	Embeds            embeds.EmbedRepository
	// Dashboard summary readers (spec 50 section 3.2 item 3). The search
	// connection reader is composed with the GSC and GA4 metric ports at the
	// composition root through dashboard.NewSearchSummaryReader.
	DashboardAudit             dashboard.AuditSummaryReader
	DashboardRank              dashboard.RankSummaryReader
	DashboardAIVis             dashboard.AIVisSummaryReader
	DashboardSearchConnections dashboard.SearchConnectionReader
	Ping                       func(context.Context) error
	Close                      func()
}

// Open resolves the active database backend from cfg, applies embedded migrations,
// opens the connection handle(s) bounded by maxConnsCap, and wires all persistence
// adapters into a unified Bundle.
func Open(ctx context.Context, cfg config.Config, maxConnsCap int32) (*Bundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	rawProvider := strings.ToLower(strings.TrimSpace(cfg.DBProvider))
	if rawProvider != "" && rawProvider != config.DBProviderSQLite && rawProvider != config.DBProviderPostgres {
		return nil, fmt.Errorf("%w: unsupported db_provider %q", domain.ErrValidation, cfg.DBProvider)
	}

	maxConns := cappedMaxConns(cfg.DBMaxConns, maxConnsCap)

	switch provider := cfg.EffectiveDBProvider(); provider {
	case config.DBProviderSQLite:
		path := cfg.EffectiveSQLitePath()
		if err := sqlite.MigrateUp(ctx, path); err != nil {
			return nil, fmt.Errorf("migrate database: %w", err)
		}
		sdb, err := sqlite.OpenDB(ctx, path, maxConns)
		if err != nil {
			return nil, fmt.Errorf("open database: %w", err)
		}
		googleStore := sqlite.NewGoogleConnectionStore(sdb)
		var closeOnce sync.Once
		b := &Bundle{
			Provider:          config.DBProviderSQLite,
			Projects:          sqlite.NewProjectRepository(sdb),
			Claims:            sqlite.NewClaimStore(sdb),
			Context:           sqlite.NewContextStore(sdb),
			Jobs:              sqlite.NewJobsStore(sdb),
			Audits:            sqlite.NewAuditRepository(sdb),
			SpendLedger:       sqlite.NewSpendLedgerStore(sdb),
			KeywordsRepo:      sqlite.NewKeywordsRepository(sdb),
			BacklinkSnapshots: sqlite.NewBacklinkSnapshotStore(sdb),
			AIVisRepo:         sqlite.NewAIVisRepository(sdb),
			GoogleConnections: googleStore,
			GA4Connections:    googleStore,
			IndexNowKeys:      sqlite.NewIndexNowKeyStore(sdb),
			RankRepo:          sqlite.NewRankRepository(sdb),
			Reports:           sqlite.NewReportRepository(sdb),
			ReportTemplates:   sqlite.NewReportTemplateRepository(sdb),
			Embeds:            sqlite.NewEmbedRepository(sdb),
			Ping:              sdb.Ping,
			Close: func() {
				closeOnce.Do(func() {
					_ = sdb.Close()
				})
			},
		}
		probe := sqlite.NewTableProber(sdb)
		b.DashboardAudit = sqlite.NewDashboardAuditReader(sdb)
		b.DashboardSearchConnections = sqlite.NewDashboardSearchConnectionReader(sdb)
		b.DashboardRank = NewDashboardRankReader(b.RankRepo, probe, time.Now)
		b.DashboardAIVis = NewDashboardAIVisReader(b.AIVisRepo, probe, time.Now)
		return b, nil

	case config.DBProviderPostgres:
		dsn := strings.TrimSpace(cfg.DatabaseURL)
		if dsn == "" {
			return nil, fmt.Errorf("%w: database_url is required when db_provider is %q", domain.ErrValidation, config.DBProviderPostgres)
		}
		if err := postgres.MigrateUp(ctx, dsn); err != nil {
			return nil, sanitizeDBError(fmt.Errorf("migrate database: %w", err), dsn)
		}
		pool, err := postgres.OpenPool(ctx, dsn, maxConns)
		if err != nil {
			return nil, sanitizeDBError(fmt.Errorf("open database pool: %w", err), dsn)
		}
		googleStore := postgres.NewGoogleConnectionStore(pool)
		var closeOnce sync.Once
		b := &Bundle{
			Provider:          config.DBProviderPostgres,
			Projects:          postgres.NewProjectRepository(pool),
			Claims:            postgres.NewClaimStore(pool),
			Context:           postgres.NewContextStore(pool),
			Jobs:              postgres.NewJobsStore(pool),
			Audits:            postgres.NewAuditRepository(pool),
			SpendLedger:       postgres.NewSpendLedgerStore(pool),
			KeywordsRepo:      postgres.NewKeywordsRepository(pool),
			BacklinkSnapshots: postgres.NewBacklinkSnapshotStore(pool),
			AIVisRepo:         postgres.NewAIVisRepository(pool),
			GoogleConnections: googleStore,
			GA4Connections:    googleStore,
			IndexNowKeys:      postgres.NewIndexNowKeyStore(pool),
			RankRepo:          postgres.NewRankRepository(pool),
			Reports:           postgres.NewReportRepository(pool),
			ReportTemplates:   postgres.NewReportTemplateRepository(pool),
			Embeds:            postgres.NewEmbedRepository(pool),
			Ping:              pool.Ping,
			Close: func() {
				closeOnce.Do(pool.Close)
			},
		}
		probe := postgres.NewTableProber(pool)
		b.DashboardAudit = postgres.NewDashboardAuditReader(pool)
		b.DashboardSearchConnections = postgres.NewDashboardSearchConnectionReader(pool)
		b.DashboardRank = NewDashboardRankReader(b.RankRepo, probe, time.Now)
		b.DashboardAIVis = NewDashboardAIVisReader(b.AIVisRepo, probe, time.Now)
		return b, nil

	default:
		return nil, fmt.Errorf("%w: unsupported db_provider %q", domain.ErrValidation, provider)
	}
}

func cappedMaxConns(configured, maxConnsCap int32) int32 {
	if maxConnsCap > 0 && configured > maxConnsCap {
		return maxConnsCap
	}
	return configured
}

var (
	dsnUserinfoPattern = regexp.MustCompile(`(?i)(postgres(?:ql)?://)[^@\s/]+@`)
	dsnPasswordPattern = regexp.MustCompile(`(?i)(password=)(?:'(?:\\.|''|[^'])*'|"(?:\\.|[^"])*"|\S+)`)
)

type scrubbedError struct {
	msg     string
	unwraps []error
}

func (e *scrubbedError) Error() string   { return e.msg }
func (e *scrubbedError) Unwrap() []error { return e.unwraps }

func sanitizeDBError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	orig := err.Error()
	msg := orig

	if dsn != "" {
		msg = strings.ReplaceAll(msg, dsn, config.RedactedValue)
		if u, parseErr := url.Parse(dsn); parseErr == nil {
			if u.User != nil {
				if userInfo := u.User.String(); userInfo != "" {
					msg = strings.ReplaceAll(msg, userInfo+"@", config.RedactedValue+"@")
				}
				if pass, hasPass := u.User.Password(); hasPass && pass != "" {
					msg = strings.ReplaceAll(msg, ":"+pass+"@", ":"+config.RedactedValue+"@")
					if len(pass) >= 4 {
						msg = strings.ReplaceAll(msg, pass, config.RedactedValue)
					}
					if esc := url.QueryEscape(pass); esc != "" && esc != pass && len(esc) >= 4 {
						msg = strings.ReplaceAll(msg, esc, config.RedactedValue)
					}
					if esc := url.PathEscape(pass); esc != "" && esc != pass && len(esc) >= 4 {
						msg = strings.ReplaceAll(msg, esc, config.RedactedValue)
					}
				}
			}
			if q, qErr := url.ParseQuery(u.RawQuery); qErr == nil {
				for k, vals := range q {
					lk := strings.ToLower(k)
					if strings.Contains(lk, "pass") || strings.Contains(lk, "secret") || strings.Contains(lk, "token") {
						for _, v := range vals {
							if len(v) >= 4 {
								msg = strings.ReplaceAll(msg, v, config.RedactedValue)
							}
						}
					}
				}
			}
		}
	}

	msg = dsnUserinfoPattern.ReplaceAllString(msg, "${1}"+config.RedactedValue+"@")
	msg = dsnPasswordPattern.ReplaceAllString(msg, "${1}"+config.RedactedValue)

	if msg == orig {
		return err
	}
	var unwraps []error
	for _, sentinel := range []error{
		domain.ErrValidation,
		domain.ErrDatabase,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		if errors.Is(err, sentinel) {
			unwraps = append(unwraps, sentinel)
		}
	}
	return &scrubbedError{msg: msg, unwraps: unwraps}
}
