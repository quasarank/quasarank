package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type rawCredRow struct {
	host, provider, payloadEnc string
}

type auditTestBackend struct {
	name                  string
	repo                  domain.AuditRepository
	projectRepo           projects.Repository
	jobsStore             jobs.Store
	createProject         func(t *testing.T, name, dom string) uuid.UUID
	countTableRows        func(t *testing.T, table string, auditID uuid.UUID) int
	getJobStatusAndPoll   func(t *testing.T, ctx context.Context, jobID uuid.UUID) (string, *time.Time)
	setJobFinalAttempt    func(t *testing.T, ctx context.Context, jobID uuid.UUID)
	getFrontierDepth      func(t *testing.T, ctx context.Context, auditID uuid.UUID, url string) *int
	queryRawCredentials   func(t *testing.T, ctx context.Context, projectID uuid.UUID) []rawCredRow
	countCredentials      func(t *testing.T, ctx context.Context, projectID uuid.UUID) int
	dumpAuditSurfaces     func(t *testing.T, ctx context.Context, auditID, jobID uuid.UUID) (auditJSON, jobJSON, stepsJSON string)
	insertAuditPage       func(t *testing.T, ctx context.Context, auditID uuid.UUID, id, url string, depth int)
	countLHSecretHits     func(t *testing.T, ctx context.Context, auditID uuid.UUID, secret string) int
	countLHStepsByStatus  func(t *testing.T, ctx context.Context, jobID uuid.UUID, status string) int
	strandLHStep          func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string)
	dropUnfencedLHSteps   func(t *testing.T, ctx context.Context, jobID uuid.UUID, keepStepKey string)
	getJobStepMeta        func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) (status string, attempts, maxRetries int, kind string)
	strandCompletedLHStep func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string)
}

func openAuditIntegPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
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
	t.Cleanup(pool.Close)
	return pool
}

func openAuditIntegSQLite(t *testing.T) *sqlite.DB {
	t.Helper()
	dbPath := testutil.NewTempSQLitePath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp failed: %v", err)
	}
	db, err := sqlite.OpenDB(ctx, dbPath, 6)
	if err != nil {
		t.Fatalf("sqlite.OpenDB failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func dumpSQLiteQueryJSON(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("sqlite dump query: %v", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("sqlite dump columns: %v", err)
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("sqlite dump scan: %v", err)
		}
		m := make(map[string]any, len(cols))
		for i, col := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[col] = string(b)
			} else {
				m[col] = vals[i]
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("sqlite dump rows.Err: %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("sqlite dump marshal: %v", err)
	}
	return string(raw)
}

func newSQLiteAuditBackend(db *sqlite.DB) auditTestBackend {
	return auditTestBackend{
		name:        "sqlite",
		repo:        sqlite.NewAuditRepository(db),
		projectRepo: sqlite.NewProjectRepository(db),
		jobsStore:   sqlite.NewJobsStore(db),
		createProject: func(t *testing.T, name, dom string) uuid.UUID {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			projID := uuid.New()
			now := sqlite.FormatTime(time.Now().UTC())
			if _, err := db.WriteDB().ExecContext(ctx, `
				INSERT INTO projects (id, name, domain, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?)
			`, projID.String(), name+"-"+projID.String()[:8], dom, now, now); err != nil {
				t.Fatalf("insert sqlite test project: %v", err)
			}
			return projID
		},
		countTableRows: func(t *testing.T, table string, auditID uuid.UUID) int {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cleanTbl := strings.TrimPrefix(table, "public.")
			var n int
			if err := db.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+cleanTbl+" WHERE audit_id = ?", auditID.String()).Scan(&n); err != nil {
				t.Fatalf("count %s: %v", cleanTbl, err)
			}
			return n
		},
		getJobStatusAndPoll: func(t *testing.T, ctx context.Context, jobID uuid.UUID) (string, *time.Time) {
			t.Helper()
			var status string
			var nextPollRaw sql.NullString
			if err := db.ReadDB().QueryRowContext(ctx, `SELECT status, next_poll_at FROM jobs WHERE id = ?`, jobID.String()).Scan(&status, &nextPollRaw); err != nil {
				t.Fatalf("query sqlite job status: %v", err)
			}
			nextPoll, err := sqlite.ParseNullTime(nextPollRaw)
			if err != nil {
				t.Fatalf("parse sqlite next_poll_at: %v", err)
			}
			return status, nextPoll
		},
		setJobFinalAttempt: func(t *testing.T, ctx context.Context, jobID uuid.UUID) {
			t.Helper()
			if _, err := db.WriteDB().ExecContext(ctx, `UPDATE jobs SET attempt_count = max_attempts - 1 WHERE id = ?`, jobID.String()); err != nil {
				t.Fatalf("prepare sqlite final attempt: %v", err)
			}
		},
		getFrontierDepth: func(t *testing.T, ctx context.Context, auditID uuid.UUID, rawURL string) *int {
			t.Helper()
			var depth sql.NullInt64
			if err := db.ReadDB().QueryRowContext(ctx, `
				SELECT depth FROM audit_frontier WHERE audit_id = ? AND url = ?
			`, auditID.String(), rawURL).Scan(&depth); err != nil {
				t.Fatalf("query sqlite frontier depth for %s: %v", rawURL, err)
			}
			if !depth.Valid {
				return nil
			}
			v := int(depth.Int64)
			return &v
		},
		queryRawCredentials: func(t *testing.T, ctx context.Context, projectID uuid.UUID) []rawCredRow {
			t.Helper()
			rows, err := db.ReadDB().QueryContext(ctx, `
				SELECT host, provider, secret_payload_enc
				FROM crawler_credentials
				WHERE project_id = ?
				ORDER BY host
			`, projectID.String())
			if err != nil {
				t.Fatalf("query sqlite crawler_credentials: %v", err)
			}
			defer rows.Close()
			var out []rawCredRow
			for rows.Next() {
				var rr rawCredRow
				if err := rows.Scan(&rr.host, &rr.provider, &rr.payloadEnc); err != nil {
					t.Fatalf("scan sqlite crawler_credentials: %v", err)
				}
				out = append(out, rr)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("sqlite crawler_credentials rows.Err: %v", err)
			}
			return out
		},
		countCredentials: func(t *testing.T, ctx context.Context, projectID uuid.UUID) int {
			t.Helper()
			var n int
			if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM crawler_credentials WHERE project_id = ?`, projectID.String()).Scan(&n); err != nil {
				t.Fatalf("count sqlite crawler_credentials: %v", err)
			}
			return n
		},
		dumpAuditSurfaces: func(t *testing.T, ctx context.Context, auditID, jobID uuid.UUID) (string, string, string) {
			t.Helper()
			auditJSON := dumpSQLiteQueryJSON(t, ctx, db.ReadDB(), `SELECT * FROM audits WHERE id = ?`, auditID.String())
			jobJSON := dumpSQLiteQueryJSON(t, ctx, db.ReadDB(), `SELECT * FROM jobs WHERE id = ?`, jobID.String())
			stepsJSON := dumpSQLiteQueryJSON(t, ctx, db.ReadDB(), `SELECT * FROM job_steps WHERE job_id = ?`, jobID.String())
			return auditJSON, jobJSON, stepsJSON
		},
		insertAuditPage: func(t *testing.T, ctx context.Context, auditID uuid.UUID, id, rawURL string, depth int) {
			t.Helper()
			if _, err := db.WriteDB().ExecContext(ctx, `
				INSERT INTO audit_pages (id, audit_id, url, status_code, fetch_class, crawl_depth)
				VALUES (?, ?, ?, 200, 'ok', ?)
			`, id, auditID.String(), rawURL, depth); err != nil {
				t.Fatalf("insert sqlite audit page %s: %v", rawURL, err)
			}
		},
		countLHSecretHits: func(t *testing.T, ctx context.Context, auditID uuid.UUID, secret string) int {
			t.Helper()
			dumped := dumpSQLiteQueryJSON(t, ctx, db.ReadDB(), `SELECT * FROM audit_lighthouse_results WHERE audit_id = ?`, auditID.String())
			if strings.Contains(dumped, secret) {
				return 1
			}
			return 0
		},
		countLHStepsByStatus: func(t *testing.T, ctx context.Context, jobID uuid.UUID, status string) int {
			t.Helper()
			var n int
			if err := db.ReadDB().QueryRowContext(ctx, `
				SELECT COUNT(*) FROM job_steps
				WHERE job_id = ? AND step_key LIKE 'phase3:lh:%' AND status = ?
			`, jobID.String(), status).Scan(&n); err != nil {
				t.Fatalf("count sqlite job_steps: %v", err)
			}
			return n
		},
		strandLHStep: func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) {
			t.Helper()
			if _, err := db.WriteDB().ExecContext(ctx, `
				UPDATE job_steps SET status = 'running', error_message = NULL, finished_at = NULL
				WHERE job_id = ? AND step_key = ?
			`, jobID.String(), stepKey); err != nil {
				t.Fatalf("strand sqlite step: %v", err)
			}
		},
		dropUnfencedLHSteps: func(t *testing.T, ctx context.Context, jobID uuid.UUID, keepStepKey string) {
			t.Helper()
			if _, err := db.WriteDB().ExecContext(ctx, `
				DELETE FROM job_steps
				WHERE job_id = ? AND step_key LIKE 'phase3:lh:%' AND status = 'failed' AND step_key <> ?
			`, jobID.String(), keepStepKey); err != nil {
				t.Fatalf("drop sqlite unfenced steps: %v", err)
			}
		},
		getJobStepMeta: func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) (string, int, int, string) {
			t.Helper()
			var status, kind string
			var attempts, maxRetries int
			if err := db.ReadDB().QueryRowContext(ctx, `
				SELECT status, attempts, max_retries, step_kind FROM job_steps WHERE job_id = ? AND step_key = ?
			`, jobID.String(), stepKey).Scan(&status, &attempts, &maxRetries, &kind); err != nil {
				t.Fatalf("query sqlite job_step %s: %v", stepKey, err)
			}
			return status, attempts, maxRetries, kind
		},
		strandCompletedLHStep: func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) {
			t.Helper()
			if _, err := db.WriteDB().ExecContext(ctx, `
				UPDATE job_steps SET status = 'running', output_json = NULL, finished_at = NULL
				WHERE job_id = ? AND step_key = ?
			`, jobID.String(), stepKey); err != nil {
				t.Fatalf("strand sqlite completed step: %v", err)
			}
		},
	}
}

func newPostgresAuditBackend(pool *pgxpool.Pool) auditTestBackend {
	return auditTestBackend{
		name:        "postgres",
		repo:        postgres.NewAuditRepository(pool),
		projectRepo: postgres.NewProjectRepository(pool),
		jobsStore:   postgres.NewJobsStore(pool),
		createProject: func(t *testing.T, name, dom string) uuid.UUID {
			return createIntegProject(t, pool, name, dom)
		},
		countTableRows: func(t *testing.T, table string, auditID uuid.UUID) int {
			return countTableRows(t, pool, table, auditID)
		},
		getJobStatusAndPoll: func(t *testing.T, ctx context.Context, jobID uuid.UUID) (string, *time.Time) {
			t.Helper()
			var status string
			var nextPollAt *time.Time
			if err := pool.QueryRow(ctx, `SELECT status, next_poll_at FROM public.jobs WHERE id = $1`, jobID).Scan(&status, &nextPollAt); err != nil {
				t.Fatalf("query job status: %v", err)
			}
			return status, nextPollAt
		},
		setJobFinalAttempt: func(t *testing.T, ctx context.Context, jobID uuid.UUID) {
			t.Helper()
			if _, err := pool.Exec(ctx, `UPDATE public.jobs SET attempt_count = max_attempts - 1 WHERE id = $1`, jobID); err != nil {
				t.Fatalf("prepare final attempt: %v", err)
			}
		},
		getFrontierDepth: func(t *testing.T, ctx context.Context, auditID uuid.UUID, rawURL string) *int {
			t.Helper()
			var gotDepth *int
			if err := pool.QueryRow(ctx, `
				SELECT depth FROM public.audit_frontier WHERE audit_id = $1 AND url = $2
			`, auditID, rawURL).Scan(&gotDepth); err != nil {
				t.Fatalf("query frontier depth for %s: %v", rawURL, err)
			}
			return gotDepth
		},
		queryRawCredentials: func(t *testing.T, ctx context.Context, projectID uuid.UUID) []rawCredRow {
			t.Helper()
			rows, err := pool.Query(ctx, `
				SELECT host, provider, secret_payload_enc
				FROM public.crawler_credentials
				WHERE project_id = $1
				ORDER BY host
			`, projectID)
			if err != nil {
				t.Fatalf("query crawler_credentials: %v", err)
			}
			defer rows.Close()
			var out []rawCredRow
			for rows.Next() {
				var rr rawCredRow
				if err := rows.Scan(&rr.host, &rr.provider, &rr.payloadEnc); err != nil {
					t.Fatalf("scan crawler_credentials: %v", err)
				}
				out = append(out, rr)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("crawler_credentials rows.Err: %v", err)
			}
			return out
		},
		countCredentials: func(t *testing.T, ctx context.Context, projectID uuid.UUID) int {
			t.Helper()
			var n int
			if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.crawler_credentials WHERE project_id = $1`, projectID).Scan(&n); err != nil {
				t.Fatalf("count crawler_credentials: %v", err)
			}
			return n
		},
		dumpAuditSurfaces: func(t *testing.T, ctx context.Context, auditID, jobID uuid.UUID) (string, string, string) {
			t.Helper()
			var auditJSON, jobJSON, stepsJSON string
			if err := pool.QueryRow(ctx, `SELECT row_to_json(a)::text FROM public.audits a WHERE id = $1`, auditID).Scan(&auditJSON); err != nil {
				t.Fatalf("read audits row: %v", err)
			}
			if err := pool.QueryRow(ctx, `SELECT row_to_json(j)::text FROM public.jobs j WHERE id = $1`, jobID).Scan(&jobJSON); err != nil {
				t.Fatalf("read jobs row: %v", err)
			}
			if err := pool.QueryRow(ctx, `
				SELECT COALESCE(string_agg(row_to_json(s)::text, E'\n'), '')
				FROM public.job_steps s WHERE job_id = $1
			`, jobID).Scan(&stepsJSON); err != nil {
				t.Fatalf("read job_steps rows: %v", err)
			}
			return auditJSON, jobJSON, stepsJSON
		},
		insertAuditPage: func(t *testing.T, ctx context.Context, auditID uuid.UUID, id, rawURL string, depth int) {
			t.Helper()
			if _, err := pool.Exec(ctx, `
				INSERT INTO public.audit_pages (id, audit_id, url, status_code, fetch_class, crawl_depth)
				VALUES ($1, $2, $3, 200, 'ok', $4)
			`, id, auditID, rawURL, depth); err != nil {
				t.Fatalf("insert audit page %s: %v", rawURL, err)
			}
		},
		countLHSecretHits: func(t *testing.T, ctx context.Context, auditID uuid.UUID, secret string) int {
			t.Helper()
			var dbHits int
			if err := pool.QueryRow(ctx, `
				SELECT COUNT(*) FROM public.audit_lighthouse_results
				WHERE audit_id = $1 AND row_to_json(audit_lighthouse_results)::text LIKE '%' || $2 || '%'
			`, auditID, secret).Scan(&dbHits); err != nil {
				t.Fatalf("query lighthouse secret hits: %v", err)
			}
			return dbHits
		},
		countLHStepsByStatus: func(t *testing.T, ctx context.Context, jobID uuid.UUID, status string) int {
			t.Helper()
			var n int
			if err := pool.QueryRow(ctx, `
				SELECT COUNT(*) FROM public.job_steps
				WHERE job_id = $1 AND step_key LIKE 'phase3:lh:%' AND status = $2
			`, jobID, status).Scan(&n); err != nil {
				t.Fatalf("count job_steps: %v", err)
			}
			return n
		},
		strandLHStep: func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) {
			t.Helper()
			if _, err := pool.Exec(ctx, `
				UPDATE public.job_steps SET status = 'running', error_message = NULL, finished_at = NULL
				WHERE job_id = $1 AND step_key = $2
			`, jobID, stepKey); err != nil {
				t.Fatalf("strand step: %v", err)
			}
		},
		dropUnfencedLHSteps: func(t *testing.T, ctx context.Context, jobID uuid.UUID, keepStepKey string) {
			t.Helper()
			if _, err := pool.Exec(ctx, `
				DELETE FROM public.job_steps
				WHERE job_id = $1 AND step_key LIKE 'phase3:lh:%' AND status = 'failed' AND step_key <> $2
			`, jobID, keepStepKey); err != nil {
				t.Fatalf("drop unfenced steps: %v", err)
			}
		},
		getJobStepMeta: func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) (string, int, int, string) {
			t.Helper()
			var status, kind string
			var attempts, maxRetries int
			if err := pool.QueryRow(ctx, `
				SELECT status, attempts, max_retries, step_kind FROM public.job_steps WHERE job_id = $1 AND step_key = $2
			`, jobID, stepKey).Scan(&status, &attempts, &maxRetries, &kind); err != nil {
				t.Fatalf("query job_step %s: %v", stepKey, err)
			}
			return status, attempts, maxRetries, kind
		},
		strandCompletedLHStep: func(t *testing.T, ctx context.Context, jobID uuid.UUID, stepKey string) {
			t.Helper()
			if _, err := pool.Exec(ctx, `
				UPDATE public.job_steps SET status = 'running', output_json = NULL, finished_at = NULL
				WHERE job_id = $1 AND step_key = $2
			`, jobID, stepKey); err != nil {
				t.Fatalf("strand completed step: %v", err)
			}
		},
	}
}

func forEachAuditBackend(t *testing.T, fn func(t *testing.T, b auditTestBackend)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		db := openAuditIntegSQLite(t)
		fn(t, newSQLiteAuditBackend(db))
	})
	t.Run("postgres", func(t *testing.T) {
		pool := openAuditIntegPool(t)
		fn(t, newPostgresAuditBackend(pool))
	})
}

func createIntegProject(t *testing.T, pool *pgxpool.Pool, name, dom string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain)
		VALUES ($1, $2, $3)
	`, projID, name+"-"+projID.String()[:8], dom); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})
	return projID
}

func makeHealthyHTML(title, h1 string, links []string) string {
	var b strings.Builder
	b.WriteString("<!doctype html><html><head><title>")
	b.WriteString(title)
	b.WriteString("</title><meta name=\"description\" content=\"Comprehensive technical SEO test page description with sufficient length to avoid short snippet warnings in audit checks.\"></head><body><h1>")
	b.WriteString(h1)
	b.WriteString("</h1><p>")
	for i := 0; i < 40; i++ {
		b.WriteString("Technical search engine optimization audit content paragraph words ")
	}
	b.WriteString("</p><nav>")
	for _, href := range links {
		b.WriteString(`<a href="`)
		b.WriteString(href)
		b.WriteString(`">Link</a> `)
	}
	b.WriteString("</nav></body></html>")
	return b.String()
}

type staticMapResolver struct {
	records map[string][]netip.Addr
}

func (r staticMapResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := r.records[strings.ToLower(host)]; ok {
		return addrs, nil
	}
	return nil, fmt.Errorf("host not found: %s", host)
}

func mustStubRegistry(t *testing.T) *provider.Registry {
	t.Helper()
	reg, err := provider.NewRegistry(config.APISwapConfig{
		TimeoutMS:      5000,
		FallbackPolicy: config.FallbackPolicyFailClosed,
	}, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("NewRegistry stub failed: %v", err)
	}
	return reg
}

func countTableRows(t *testing.T, pool *pgxpool.Pool, table string, auditID uuid.UUID) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var n int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table+" WHERE audit_id = $1", auditID).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestRobotsTxtRFC9309_AndStartURLValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("NormalizeAndValidateStartURL status classification", func(t *testing.T) {
		badValidation := []string{
			"",
			"   ",
			"ftp://example.com/file",
			"javascript:alert(1)",
			"file:///etc/passwd",
			"https://user:pass@example.com/",
			"https://user@example.com/",
			"https://example.com:99999/",
			"https://",
		}
		for _, raw := range badValidation {
			_, err := NormalizeAndValidateStartURL(ctx, raw, false, nil)
			if !errors.Is(err, domain.ErrValidation) {
				t.Errorf("NormalizeAndValidateStartURL(%q) err = %v, want domain.ErrValidation", raw, err)
			}
		}

		badBlocked := []string{
			"http://127.0.0.1:8080/",
			"http://localhost/admin",
			"http://169.254.169.254/latest/meta-data/",
			"http://metadata.google.internal/",
			"http://printer.local/",
			"http://db.internal/",
			"http://10.0.0.1/",
			"http://192.168.1.5/",
		}
		for _, raw := range badBlocked {
			_, err := NormalizeAndValidateStartURL(ctx, raw, false, nil)
			if !errors.Is(err, domain.ErrBlockedTarget) {
				t.Errorf("NormalizeAndValidateStartURL(%q, allowLoopback=false) err = %v, want domain.ErrBlockedTarget", raw, err)
			}
		}

		// Metadata IP stays blocked even when allowLoopback=true.
		if _, err := NormalizeAndValidateStartURL(ctx, "http://169.254.169.254/latest/meta-data/", true, nil); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("metadata IP with allowLoopback=true err = %v, want ErrBlockedTarget", err)
		}

		// DNS resolving to private IP is blocked.
		dnsPrivate := func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
		}
		if _, err := NormalizeAndValidateStartURL(ctx, "https://rebind.example/", false, dnsPrivate); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("private DNS resolution err = %v, want ErrBlockedTarget", err)
		}

		// Scheme-less input gets https:// and strips fragment.
		dnsPublic := func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		got, err := NormalizeAndValidateStartURL(ctx, "Example.COM/home/#frag", false, dnsPublic)
		if err != nil {
			t.Fatalf("NormalizeAndValidateStartURL(valid) failed: %v", err)
		}
		if got != "https://example.com/home/" {
			t.Fatalf("got %q, want %q", got, "https://example.com/home/")
		}
	})

	t.Run("ParseRobotsTxt RFC 9309 precedence, ties, sitemaps, and excludePaths", func(t *testing.T) {
		raw := strings.Join([]string{
			"User-agent: *",
			"Disallow: /",
			"Sitemap: https://example.com/sitemap-main.xml",
			"",
			"User-agent: Quasarank-Audit",
			"Disallow: /private/",
			"Disallow: /docs",
			"Allow: /docs",
			"Allow: /private/public-page",
			"Disallow: /*.pdf$",
			"",
			"User-agent: OtherBot",
			"Disallow: /",
			"Sitemap: https://example.com/sitemap-blog.xml",
		}, "\n")

		robots := ParseRobotsTxt("https://example.com", &raw, []string{"/excluded/*"})

		if len(robots.SitemapURLs) != 2 ||
			robots.SitemapURLs[0] != "https://example.com/sitemap-main.xml" ||
			robots.SitemapURLs[1] != "https://example.com/sitemap-blog.xml" {
			t.Fatalf("SitemapURLs = %v, want 2 sitemaps across entire file", robots.SitemapURLs)
		}
		if !robots.IsAllowed("https://example.com/") {
			t.Fatal("Quasarank-Audit group must override wildcard Disallow: /")
		}
		if robots.IsAllowed("https://example.com/private/secret") {
			t.Fatal("/private/secret must be disallowed")
		}
		if !robots.IsAllowed("https://example.com/private/public-page") {
			t.Fatal("longer Allow: /private/public-page must beat Disallow: /private/")
		}
		if !robots.IsAllowed("https://example.com/docs/guide") {
			t.Fatal("Allow must beat Disallow on equal-length tie (/docs)")
		}
		if robots.IsAllowed("https://example.com/report.pdf") {
			t.Fatal("/*.pdf$ must disallow /report.pdf")
		}
		if !robots.IsAllowed("https://example.com/report.pdf?download=1") {
			t.Fatal("/*.pdf$ must allow /report.pdf?download=1")
		}
		if robots.IsAllowed("https://example.com/excluded/anything") {
			t.Fatal("excludePaths must fold into IsAllowed")
		}
	})

	t.Run("auditProgressEmitter enforces 250ms minimum interval on non-transition events", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 25, 16, 0, 0, 0, time.UTC))
		broker := &fakeEventPublisher{}
		jobID := uuid.New()
		emitter := newAuditProgressEmitter(broker, clk.Now, uuid.New(), uuid.New(), &jobID)

		// Non-transition batch 1 publishes.
		emitter.emit(false, domain.AuditStatusRunning, domain.AuditPhaseCrawling, 5, 20, 0, 0, 0, nil, nil, nil)
		// 100ms later (< 250ms): non-transition batch 2 is throttled.
		clk.Advance(100 * time.Millisecond)
		emitter.emit(false, domain.AuditStatusRunning, domain.AuditPhaseCrawling, 10, 20, 0, 0, 0, nil, nil, nil)
		// Phase transition (force=true) publishes immediately even within 250ms.
		clk.Advance(50 * time.Millisecond)
		emitter.emit(true, domain.AuditStatusRunning, domain.AuditPhaseFinalizing, 20, 20, 0, 0, 0, nil, nil, nil)
		// 260ms after batch 1: next non-transition publishes.
		clk.Advance(110 * time.Millisecond)
		emitter.emit(false, domain.AuditStatusRunning, domain.AuditPhaseCrawling, 15, 20, 0, 0, 0, nil, nil, nil)

		if len(broker.events) != 3 {
			t.Fatalf("published %d events, want 3 (batch1 + forced transition + batch3 after 250ms)", len(broker.events))
		}
	})
}

func TestClassifyAuditErrorCode_ErrDatabase(t *testing.T) {
	if got := classifyAuditErrorCode(domain.ErrDatabase); got != domain.AuditErrorDBError {
		t.Fatalf("classifyAuditErrorCode(ErrDatabase) = %q, want %q", got, domain.AuditErrorDBError)
	}
	wrapped := fmt.Errorf("audit_repo: commit create tx: %w", fmt.Errorf("%w: serialization_failure", domain.ErrDatabase))
	if got := classifyAuditErrorCode(wrapped); got != domain.AuditErrorDBError {
		t.Fatalf("classifyAuditErrorCode(wrapped ErrDatabase) = %q, want %q", got, domain.AuditErrorDBError)
	}
	if got := classifyAuditErrorCode(fmt.Errorf("audit_repo: begin create tx: %w", context.Canceled)); got != domain.AuditErrorCancelled {
		t.Fatalf("classifyAuditErrorCode(wrapped context.Canceled) = %q, want %q", got, domain.AuditErrorCancelled)
	}
	if got := classifyAuditErrorCode(fmt.Errorf("audit_repo: commit create tx: %w", context.DeadlineExceeded)); got != domain.AuditErrorStepTimeout {
		t.Fatalf("classifyAuditErrorCode(wrapped context.DeadlineExceeded) = %q, want %q", got, domain.AuditErrorStepTimeout)
	}
}

func TestStartAndProbe_ApexRedirectAnchorsStartURL_URLFilter_AndSSRFRedirectBlocked(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Part 1: Production netguard.New() blocks 302 redirects to 127.0.0.1 and 169.254.169.254 in Phase 0.
		t.Run("production netguard blocks SSRF redirects in Phase 0", func(t *testing.T) {
			ssrfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/to-loopback":
					http.Redirect(w, r, "http://127.0.0.1:8080/internal", http.StatusFound)
				case "/to-metadata":
					http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ssrfSrv.Close()

			pubIP := netip.MustParseAddr("93.184.216.34")
			resolver := staticMapResolver{
				records: map[string][]netip.Addr{
					"public-edge.example": {pubIP},
				},
			}
			prodNetGuard := netguard.New(
				netguard.WithTimeout(5*time.Second),
				netguard.WithResolver(resolver),
				netguard.WithDialContext(func(dialCtx context.Context, network, addr string) (net.Conn, error) {
					if addr == net.JoinHostPort(pubIP.String(), "80") {
						var d net.Dialer
						return d.DialContext(dialCtx, network, ssrfSrv.Listener.Addr().String())
					}
					return nil, fmt.Errorf("unexpected dial target %s", addr)
				}),
			)

			projID := b.createProject(t, "SSRF Guard", "public-edge.example")
			repo := b.repo
			broker := &fakeEventPublisher{}
			engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1})
			svc := NewService(ServiceOptions{
				Repo:             repo,
				Projects:         projects.NewService(b.projectRepo),
				JobsEngine:       engine,
				Cache:            filecache.New(t.TempDir()),
				NetGuard:         prodNetGuard,
				RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
				Broker:           broker,
				AllowLoopback:    false,
				LookupHostIPs: func(lookupCtx context.Context, host string) ([]netip.Addr, error) {
					return resolver.LookupNetIP(lookupCtx, "ip", host)
				},
			})
			if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
				t.Fatalf("register SiteAuditJob: %v", err)
			}

			for _, tc := range []struct {
				name string
				path string
			}{
				{name: "redirect to 127.0.0.1", path: "/to-loopback"},
				{name: "redirect to 169.254.169.254", path: "/to-metadata"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					started, err := svc.StartAudit(ctx, StartAuditInput{
						ProjectID:          projID,
						StartURL:           "http://public-edge.example" + tc.path,
						MaxPages:           10,
						LighthouseStrategy: "none",
					})
					if err != nil {
						t.Fatalf("StartAudit(%s) unexpected error: %v", tc.path, err)
					}

					if _, err := engine.DrainOnce(ctx, 1); err != nil {
						t.Fatalf("DrainOnce failed: %v", err)
					}

					after, err := repo.GetAudit(ctx, projID, started.ID)
					if err != nil {
						t.Fatalf("GetAudit failed: %v", err)
					}
					if after.Status != domain.AuditStatusFailed {
						t.Fatalf("audit.Status = %q, want failed", after.Status)
					}
					if after.FailedPhase == nil || *after.FailedPhase != string(domain.AuditPhaseStartProbe) {
						t.Fatalf("audit.FailedPhase = %v, want start_probe", after.FailedPhase)
					}

					jobStatus, _ := b.getJobStatusAndPoll(t, ctx, *started.JobID)
					if jobStatus != string(jobs.StatusFailed) {
						t.Fatalf("job.Status = %q, want failed (non-retryable SSRF abort)", jobStatus)
					}
				})
			}
		})

		// Part 2: Loopback /entry -> 301 /home/ anchors audits.start_url, zero false orphan on /home/,
		// and the auditable-page URL filter never fetches the linked /cdn-cgi/ route.
		t.Run("301 start anchor + URL filter skips cdn-cgi", func(t *testing.T) {
			var cdnHits atomic.Int32
			var uaSeen atomic.Value

			mux := http.NewServeMux()
			mux.HandleFunc("/entry", func(w http.ResponseWriter, r *http.Request) {
				uaSeen.Store(r.Header.Get("User-Agent"))
				http.Redirect(w, r, "/home/", http.StatusMovedPermanently)
			})
			mux.HandleFunc("/home/", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = w.Write([]byte(makeHealthyHTML(
					"Product Docs Home Page Title Example",
					"Docs Home",
					[]string{"/about", "/cdn-cgi/l/email-protection"},
				)))
			})
			mux.HandleFunc("/about", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML(
					"About Product Docs Page Title Example",
					"About Docs",
					[]string{"/home/"},
				)))
			})
			mux.HandleFunc("/cdn-cgi/l/email-protection", func(w http.ResponseWriter, r *http.Request) {
				cdnHits.Add(1)
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML("Email Protection", "Email", nil)))
			})
			mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			})
			mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><urlset><url><loc>http://%s/home/</loc></url><url><loc>http://%s/cdn-cgi/l/email-protection</loc></url></urlset>`, r.Host, r.Host)
			})

			srv := httptest.NewServer(mux)
			defer srv.Close()

			clk := fakeclock.New(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC))
			projID := b.createProject(t, "Apex Anchor", "docs.example.test")
			repo := b.repo
			broker := &fakeEventPublisher{}
			engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
			svc := NewService(ServiceOptions{
				Repo:             repo,
				Projects:         projects.NewService(b.projectRepo),
				JobsEngine:       engine,
				Cache:            filecache.New(t.TempDir()),
				NetGuard:         netguard.NewTestClientAllowLoopback(),
				RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
				Broker:           broker,
				AllowLoopback:    true,
				Clock:            clk.Now,
				ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
			})
			if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
				t.Fatalf("register SiteAuditJob: %v", err)
			}

			started, err := svc.StartAudit(ctx, StartAuditInput{
				ProjectID:          projID,
				StartURL:           srv.URL + "/entry",
				MaxPages:           20,
				LighthouseStrategy: "none",
			})
			if err != nil {
				t.Fatalf("StartAudit failed: %v", err)
			}

			if _, err := engine.DrainOnce(ctx, 1); err != nil {
				t.Fatalf("DrainOnce failed: %v", err)
			}

			summary, err := svc.GetSummary(ctx, projID, started.ID)
			if err != nil {
				t.Fatalf("GetSummary failed: %v", err)
			}
			if summary.Audit.Status != domain.AuditStatusCompleted {
				t.Fatalf("audit.Status = %q, want completed (error=%v)", summary.Audit.Status, summary.Audit.ErrorDetail)
			}
			wantStart := srv.URL + "/home/"
			if summary.Audit.StartURL != wantStart {
				t.Fatalf("audit.StartURL = %q, want %q", summary.Audit.StartURL, wantStart)
			}
			if ua, _ := uaSeen.Load().(string); ua != domain.AuditUserAgent {
				t.Fatalf("outbound User-Agent = %q, want %q", ua, domain.AuditUserAgent)
			}
			if cdnHits.Load() != 0 {
				t.Fatalf("/cdn-cgi/l/email-protection hit %d times, want 0 (non-page URL filter)", cdnHits.Load())
			}
			if summary.PageCount != 2 {
				t.Fatalf("PageCount = %d, want 2 (/home/ and /about)", summary.PageCount)
			}

			issues, _, err := svc.ListIssues(ctx, projID, started.ID, domain.IssueFilter{IssueType: "orphan-page"})
			if err != nil {
				t.Fatalf("ListIssues failed: %v", err)
			}
			if len(issues) != 0 {
				t.Fatalf("expected 0 orphan-page issues on anchored /home/, got %+v", issues)
			}
		})
	})
}

func TestCrawl_Long429SleepsJobAndPreservesRefusalsAcrossWake(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		var throttledHits atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write([]byte(makeHealthyHTML("Root Page Title Example", "Root Page", []string{"/throttled"})))
		})
		mux.HandleFunc("/throttled", func(w http.ResponseWriter, r *http.Request) {
			throttledHits.Add(1)
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("local_rate_limited"))
		})
		mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := fakeclock.New(time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC))
		projID := b.createProject(t, "Sleep 429", "sleep429.test")
		repo := b.repo
		broker := &fakeEventPublisher{}
		engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
		svc := NewService(ServiceOptions{
			Repo:              repo,
			Projects:          projects.NewService(b.projectRepo),
			JobsEngine:        engine,
			Cache:             filecache.New(t.TempDir()),
			NetGuard:          netguard.NewTestClientAllowLoopback(),
			RegistryProvider:  func() *provider.Registry { return mustStubRegistry(t) },
			Broker:            broker,
			AllowLoopback:     true,
			Clock:             clk.Now,
			ThrottleOpts:      []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
			ChunkSoftDeadline: 90 * time.Second,
		})
		if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
			t.Fatalf("register SiteAuditJob: %v", err)
		}

		started, err := svc.StartAudit(ctx, StartAuditInput{
			ProjectID:          projID,
			StartURL:           srv.URL + "/",
			MaxPages:           10,
			LighthouseStrategy: "none",
		})
		if err != nil {
			t.Fatalf("StartAudit failed: %v", err)
		}

		// Pass 1: /throttled returns 429 Retry-After: 120 (> 90s chunk soft deadline) -> job transitions to sleeping.
		if _, err := engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce pass 1 failed: %v", err)
		}

		jobStatus, nextPollAt := b.getJobStatusAndPoll(t, ctx, *started.JobID)
		if jobStatus != string(jobs.StatusSleeping) {
			t.Fatalf("job.Status = %q, want sleeping", jobStatus)
		}
		if nextPollAt == nil || !nextPollAt.After(clk.Now()) {
			t.Fatalf("job.NextPollAt = %v, want future timestamp after %v", nextPollAt, clk.Now())
		}

		midAudit, err := repo.GetAudit(ctx, projID, started.ID)
		if err != nil {
			t.Fatalf("GetAudit mid-sleep failed: %v", err)
		}
		if midAudit.Status != domain.AuditStatusRunning {
			t.Fatalf("midAudit.Status = %q, want running", midAudit.Status)
		}
		throttledURL := srv.URL + "/throttled"
		if midAudit.ThrottleState == nil || midAudit.ThrottleState.Refusals[throttledURL] != 1 {
			t.Fatalf("midAudit.ThrottleState.Refusals[%q] = %+v, want 1", throttledURL, midAudit.ThrottleState)
		}

		// Verify SSE event with non-nil CooldownUntil was emitted.
		sawCooldownEvent := false
		broker.mu.Lock()
		for _, ev := range broker.events {
			if ev.name == EventAuditProgress {
				if payload, ok := ev.payload.(AuditProgressEvent); ok && payload.CooldownUntil != nil {
					sawCooldownEvent = true
				}
			}
		}
		broker.mu.Unlock()
		if !sawCooldownEvent {
			t.Fatal("expected audit.progress SSE event with cooldownUntil set before sleeping")
		}

		// Advance fake clock past next_poll_at; Pass 2 hits 429 a second time and immediately records rate-limited-page without sleeping a third time.
		clk.Advance(nextPollAt.Sub(clk.Now()) + 2*time.Second)

		if _, err := engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce pass 2 failed: %v", err)
		}

		jobStatus, _ = b.getJobStatusAndPoll(t, ctx, *started.JobID)
		if jobStatus != string(jobs.StatusCompleted) {
			t.Fatalf("job.Status after wake = %q, want completed (must not sleep a third time)", jobStatus)
		}

		if hits := throttledHits.Load(); hits != 2 {
			t.Fatalf("/throttled hit %d times, want exactly 2 (initial + 1 retry after wake)", hits)
		}

		afterAudit, err := repo.GetAudit(ctx, projID, started.ID)
		if err != nil {
			t.Fatalf("GetAudit after wake failed: %v", err)
		}
		if afterAudit.Status != domain.AuditStatusCompleted {
			t.Fatalf("afterAudit.Status = %q, want completed", afterAudit.Status)
		}

		issues, _, err := svc.ListIssues(ctx, projID, started.ID, domain.IssueFilter{IssueType: "rate-limited-page"})
		if err != nil {
			t.Fatalf("ListIssues failed: %v", err)
		}
		if len(issues) != 1 || issues[0].PageURL != throttledURL {
			t.Fatalf("rate-limited-page issues = %+v, want 1 issue for %s", issues, throttledURL)
		}

		// Subtest: 3 consecutive always-429 URLs halt the crawl early with crawl-rate-limited.
		t.Run("three consecutive always-429 URLs emit crawl-rate-limited", func(t *testing.T) {
			rlMux := http.NewServeMux()
			rlMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = w.Write([]byte(makeHealthyHTML("Rate Limit Stop Root", "Root", []string{"/r1", "/r2", "/r3", "/r4"})))
			})
			for _, p := range []string{"/r1", "/r2", "/r3", "/r4"} {
				rlMux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
				})
			}
			rlMux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
			rlMux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
			rlSrv := httptest.NewServer(rlMux)
			defer rlSrv.Close()

			rlClk := fakeclock.New(time.Date(2026, 11, 25, 11, 30, 0, 0, time.UTC))
			rlEng := jobs.NewEngine(b.jobsStore, nil, jobs.EngineConfig{Concurrency: 1, Clock: rlClk.Now})
			rlSvc := NewService(ServiceOptions{
				Repo:              repo,
				Projects:          projects.NewService(b.projectRepo),
				JobsEngine:        rlEng,
				Cache:             filecache.New(t.TempDir()),
				NetGuard:          netguard.NewTestClientAllowLoopback(),
				RegistryProvider:  func() *provider.Registry { return mustStubRegistry(t) },
				AllowLoopback:     true,
				Clock:             rlClk.Now,
				ThrottleOpts:      []ThrottleOption{WithThrottleClock(rlClk.Now, rlClk.Sleep)},
				ChunkSoftDeadline: 90 * time.Second,
			})
			if err := rlEng.Register(NewSiteAuditJob(rlSvc)); err != nil {
				t.Fatalf("register SiteAuditJob: %v", err)
			}

			a, err := rlSvc.StartAudit(ctx, StartAuditInput{
				ProjectID:          projID,
				StartURL:           rlSrv.URL + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
			})
			if err != nil {
				t.Fatalf("StartAudit failed: %v", err)
			}
			// Advance clock if sleeping between retries; loop bounded at 5 wakes.
			for step := 0; step < 5; step++ {
				if _, err := rlEng.DrainOnce(ctx, 1); err != nil {
					t.Fatalf("DrainOnce step %d failed: %v", step, err)
				}
				cur, err := repo.GetAudit(ctx, projID, a.ID)
				if err != nil {
					t.Fatalf("GetAudit step %d failed: %v", step, err)
				}
				if cur.Status == domain.AuditStatusCompleted {
					break
				}
				rlClk.Advance(5 * time.Minute)
			}

			stopIssues, _, err := rlSvc.ListIssues(ctx, projID, a.ID, domain.IssueFilter{IssueType: "crawl-rate-limited"})
			if err != nil {
				t.Fatalf("ListIssues(crawl-rate-limited) failed: %v", err)
			}
			if len(stopIssues) != 1 || stopIssues[0].PageID != nil {
				t.Fatalf("expected 1 audit-level crawl-rate-limited issue, got %+v", stopIssues)
			}
		})
	})
}

func TestCrawl_CrashMidChunkResumesWithRetryWindow_ZeroDuplicates_AndPurgesTempTables(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Build a deterministic 12-page site: / plus /p/1../p/11 all interlinked.
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			links := make([]string, 0, 11)
			for i := 1; i <= 11; i++ {
				links = append(links, fmt.Sprintf("/p/%d", i))
			}
			_, _ = w.Write([]byte(makeHealthyHTML("Crash Resume Home Page Title", "Home", links)))
		})
		mux.HandleFunc("/p/", func(w http.ResponseWriter, r *http.Request) {
			id := strings.TrimPrefix(r.URL.Path, "/p/")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(makeHealthyHTML(
				fmt.Sprintf("Crash Resume Article %s Title", id),
				fmt.Sprintf("Article %s", id),
				[]string{"/", "/p/1"},
			)))
		})
		mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			var sb strings.Builder
			sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><urlset>`)
			fmt.Fprintf(&sb, `<url><loc>http://%s/</loc></url>`, r.Host)
			for i := 1; i <= 11; i++ {
				fmt.Fprintf(&sb, `<url><loc>http://%s/p/%d</loc></url>`, r.Host, i)
			}
			sb.WriteString(`</urlset>`)
			_, _ = w.Write([]byte(sb.String()))
		})

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := fakeclock.New(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
		projID := b.createProject(t, "Crash Resume", "crash.test")
		repo := b.repo
		cacheStore := filecache.New(t.TempDir())
		broker := &fakeEventPublisher{}
		engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
		svc := NewService(ServiceOptions{
			Repo:             repo,
			Projects:         projects.NewService(b.projectRepo),
			JobsEngine:       engine,
			Cache:            cacheStore,
			NetGuard:         netguard.NewTestClientAllowLoopback(),
			RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
			Broker:           broker,
			AllowLoopback:    true,
			Clock:            clk.Now,
			ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
		})

		var (
			crashedOnce    atomic.Bool
			sawRetryClaim  atomic.Bool
			retryMaxWindow atomic.Int32
		)
		svc.hooks.onChunkClaimed = func(chunkNo int, claimed domain.ClaimedChunk, limits CrawlWindowLimits) {
			if chunkNo == 1 && claimed.IsRetry {
				sawRetryClaim.Store(true)
				retryMaxWindow.Store(int32(limits.Max))
			}
		}
		svc.hooks.afterSubBatchPersisted = func(chunkNo, batchNo, _ int) error {
			if chunkNo == 1 && batchNo == 1 && crashedOnce.CompareAndSwap(false, true) {
				return errors.New("simulated mid-chunk crash after sub-batch 1")
			}
			return nil
		}

		if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
			t.Fatalf("register SiteAuditJob: %v", err)
		}

		started, err := svc.StartAudit(ctx, StartAuditInput{
			ProjectID:          projID,
			StartURL:           srv.URL + "/",
			MaxPages:           20,
			LighthouseStrategy: "none",
		})
		if err != nil {
			t.Fatalf("StartAudit failed: %v", err)
		}

		// Attempt 1 crashes right after sub-batch 1 (5 pages) of chunk 1 -> job requeues with backoff.
		if _, err := engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce attempt 1 failed: %v", err)
		}
		if !crashedOnce.Load() {
			t.Fatal("expected simulated mid-chunk crash to trigger after sub-batch 1")
		}

		midAudit, err := repo.GetAudit(ctx, projID, started.ID)
		if err != nil {
			t.Fatalf("GetAudit after crash failed: %v", err)
		}
		if midAudit.Status != domain.AuditStatusRunning {
			t.Fatalf("audit.Status after retryable mid-chunk crash = %q, want running", midAudit.Status)
		}
		if midPages := b.countTableRows(t, "public.audit_pages", started.ID); midPages != FirstPersistBatchSize {
			t.Fatalf("persisted audit_pages after sub-batch 1 = %d, want %d", midPages, FirstPersistBatchSize)
		}

		// Advance fake clock past retry backoff (10s) and resume!
		clk.Advance(15 * time.Second)
		if _, err := engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce attempt 2 failed: %v", err)
		}

		if !sawRetryClaim.Load() {
			t.Fatal("expected ClaimChunk(chunk_no=1) to return IsRetry == true on resume")
		}
		if gotMax := retryMaxWindow.Load(); gotMax != int32(RetryCrawlWindow.Max) {
			t.Fatalf("retry crawl window max = %d, want %d (RetryCrawlWindow)", gotMax, RetryCrawlWindow.Max)
		}

		summary, err := svc.GetSummary(ctx, projID, started.ID)
		if err != nil {
			t.Fatalf("GetSummary failed: %v", err)
		}
		if summary.Audit.Status != domain.AuditStatusCompleted {
			t.Fatalf("audit.Status = %q, want completed", summary.Audit.Status)
		}
		if summary.PageCount != 12 {
			t.Fatalf("PageCount = %d, want 12 (zero duplicates)", summary.PageCount)
		}

		// Temp tables MUST be completely purged post-finalize.
		if frontierCnt := b.countTableRows(t, "public.audit_frontier", started.ID); frontierCnt != 0 {
			t.Fatalf("audit_frontier count = %d, want 0", frontierCnt)
		}
		if linkCnt := b.countTableRows(t, "public.audit_page_links", started.ID); linkCnt != 0 {
			t.Fatalf("audit_page_links count = %d, want 0", linkCnt)
		}

		// Page Inspector serves bounded inlinks/outlinks from filecache ("cache").
		p1ID := domain.DeterministicAuditRowID(started.ID.String(), srv.URL+"/p/1")
		detail, err := svc.GetPageDetail(ctx, projID, started.ID, p1ID)
		if err != nil {
			t.Fatalf("GetPageDetail(/p/1) failed: %v", err)
		}
		if detail.LinksSource != "cache" {
			t.Fatalf("LinksSource = %q, want cache", detail.LinksSource)
		}
		if len(detail.Inlinks) == 0 || len(detail.Outlinks) == 0 {
			t.Fatalf("expected non-empty cached inlinks and outlinks, got inlinks=%v outlinks=%v", detail.Inlinks, detail.Outlinks)
		}
	})
}

func TestAudit_CleanSkipLighthouse_JSRendererSwap_AndCancelRace(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Part 1: Clean-skip Lighthouse (nil runner), dynamic RegistryProvider hot-swap for
		// data.js_renderer (clears /spa shell & rejects silent URL substitution) + audit.page_analyzer_ext.
		t.Run("clean skip lighthouse + dynamic registry swap for JS renderer and ext analyzer", func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = w.Write([]byte(makeHealthyHTML("SPA Site Root Title Example", "Root", []string{"/spa", "/substituted"})))
			})
			mux.HandleFunc("/spa", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<!doctype html><html><head><title>App</title></head><body><div id="root">Loading...</div><script src="/app.js"></script></body></html>`))
			})
			mux.HandleFunc("/substituted", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<!doctype html><html><head><title>Sub</title></head><body><div id="root">Loading...</div><script src="/app.js"></script></body></html>`))
			})
			mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})
			mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})
			siteSrv := httptest.NewServer(mux)
			defer siteSrv.Close()

			// Fake remote capability server serving data.js_renderer & audit.page_analyzer_ext.
			capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var envelope struct {
					Capability string          `json:"capability"`
					Payload    json.RawMessage `json:"payload"`
				}
				if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch envelope.Capability {
				case domain.CapDataJSRenderer:
					var req domain.PageRenderPayload
					_ = json.Unmarshal(envelope.Payload, &req)
					switch req.URL {
					case siteSrv.URL + "/spa":
						_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
							Status:        domain.StatusOK,
							Capability:    domain.CapDataJSRenderer,
							SchemaVersion: domain.SchemaVersionV1,
							Result: mustRawJSON(t, domain.PageRenderResult{
								FinalURL:   req.URL,
								StatusCode: 200,
								HTML:       makeHealthyHTML("Rendered SPA Product Catalog Page", "Rendered SPA Heading", []string{"/"}),
							}),
						})
					case siteSrv.URL + "/substituted":
						// Silent URL substitution: returns a DIFFERENT FinalURL -> MUST be rejected!
						_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
							Status:        domain.StatusOK,
							Capability:    domain.CapDataJSRenderer,
							SchemaVersion: domain.SchemaVersionV1,
							Result: mustRawJSON(t, domain.PageRenderResult{
								FinalURL:   siteSrv.URL + "/wrong-target",
								StatusCode: 200,
								HTML:       makeHealthyHTML("HIJACKED SUBSTITUTED TITLE", "Hijacked", []string{"/"}),
							}),
						})
					default:
						_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
							Status:        domain.StatusOK,
							Capability:    domain.CapDataJSRenderer,
							SchemaVersion: domain.SchemaVersionV1,
							Result: mustRawJSON(t, domain.PageRenderResult{
								FinalURL:   req.URL,
								StatusCode: 200,
								HTML:       makeHealthyHTML("SPA Site Root Title Example", "Root", []string{"/spa", "/substituted"}),
							}),
						})
					}
				case domain.CapAuditPageAnalyzerExt:
					var req domain.AuditExtPayload
					_ = json.Unmarshal(envelope.Payload, &req)
					issues := []domain.AuditExtIssue{}
					if req.URL == siteSrv.URL+"/spa" && strings.Contains(req.HTMLSnippet, "Rendered SPA Heading") {
						issues = append(issues, domain.AuditExtIssue{
							Code:     "ext-custom-signal",
							Severity: "warning",
							Message:  "Detected custom extended rule on rendered SPA",
						})
					}
					_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
						Status:        domain.StatusOK,
						Capability:    domain.CapAuditPageAnalyzerExt,
						SchemaVersion: domain.SchemaVersionV1,
						Result:        mustRawJSON(t, domain.AuditExtResult{Issues: issues}),
						Meta:          domain.CapabilityMeta{ProviderVersion: "ext-test-v1"},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer capSrv.Close()

			var regPtr atomic.Pointer[provider.Registry]
			regPtr.Store(mustStubRegistry(t))

			clk := fakeclock.New(time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC))
			projID := b.createProject(t, "Swap Caps", "swap.test")
			repo := b.repo
			cacheStore := filecache.New(t.TempDir())
			broker := &fakeEventPublisher{}
			engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
			svc := NewService(ServiceOptions{
				Repo:             repo,
				Projects:         projects.NewService(b.projectRepo),
				JobsEngine:       engine,
				Cache:            cacheStore,
				NetGuard:         netguard.NewTestClientAllowLoopback(),
				RegistryProvider: func() *provider.Registry { return regPtr.Load() },
				Broker:           broker,
				Lighthouse:       nil, // Clean skip
				AllowLoopback:    true,
				Clock:            clk.Now,
				ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
			})
			if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
				t.Fatalf("register SiteAuditJob: %v", err)
			}

			// Before swap: stub capabilities.
			caps, err := svc.GetCapabilities(ctx, projID)
			if err != nil {
				t.Fatalf("GetCapabilities(stub) failed: %v", err)
			}
			if caps.CanRenderJavaScript || caps.CanRunLighthouse || caps.CanStoreCrawlerAccess || caps.LighthouseProvider != "none" || caps.ExtAnalyzerMode != config.ModeStub {
				t.Fatalf("unexpected stub capabilities: %+v", caps)
			}

			// Live hot-swap registry WITHOUT rebuilding Service!
			remoteReg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        capSrv.URL,
				APIKey:         "test-token",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataJSRenderer:       {Mode: config.ModeRemoteAPI},
					domain.CapAuditPageAnalyzerExt: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry remote failed: %v", err)
			}
			regPtr.Store(remoteReg)

			capsAfter, err := svc.GetCapabilities(ctx, projID)
			if err != nil {
				t.Fatalf("GetCapabilities(remote) failed: %v", err)
			}
			if !capsAfter.CanRenderJavaScript || capsAfter.ExtAnalyzerMode != config.ModeRemoteAPI || capsAfter.CanRunLighthouse {
				t.Fatalf("unexpected swapped capabilities: %+v", capsAfter)
			}

			started, err := svc.StartAudit(ctx, StartAuditInput{
				ProjectID:          projID,
				StartURL:           siteSrv.URL + "/",
				MaxPages:           20,
				LighthouseStrategy: "auto", // auto + nil runner -> clean skip with lighthouse_total == 0
				RenderJavaScript:   true,
			})
			if err != nil {
				t.Fatalf("StartAudit failed: %v", err)
			}
			if _, err := engine.DrainOnce(ctx, 1); err != nil {
				t.Fatalf("DrainOnce failed: %v", err)
			}

			summary, err := svc.GetSummary(ctx, projID, started.ID)
			if err != nil {
				t.Fatalf("GetSummary failed: %v", err)
			}
			if summary.Audit.Status != domain.AuditStatusCompleted {
				t.Fatalf("audit.Status = %q, want completed", summary.Audit.Status)
			}
			if summary.Audit.LighthouseTotal != 0 || summary.Audit.LighthouseCompleted != 0 || summary.Audit.LighthouseFailed != 0 {
				t.Fatalf("expected lighthouse totals (0,0,0) on clean skip, got (%d,%d,%d)",
					summary.Audit.LighthouseTotal, summary.Audit.LighthouseCompleted, summary.Audit.LighthouseFailed)
			}

			// /spa must be rendered cleanly with zero javascript-rendering-suspected issue and ext-custom-signal merged!
			spaID := domain.DeterministicAuditRowID(started.ID.String(), siteSrv.URL+"/spa")
			spaDetail, err := svc.GetPageDetail(ctx, projID, started.ID, spaID)
			if err != nil {
				t.Fatalf("GetPageDetail(/spa) failed: %v", err)
			}
			if spaDetail.Page.Title == nil || *spaDetail.Page.Title != "Rendered SPA Product Catalog Page" {
				t.Fatalf("/spa title = %v, want rendered title", spaDetail.Page.Title)
			}
			sawExtIssue := false
			for _, iss := range spaDetail.Issues {
				if iss.IssueType == "javascript-rendering-suspected" {
					t.Fatal("/spa must NOT have javascript-rendering-suspected after successful JS render")
				}
				if iss.IssueType == "ext-custom-signal" {
					sawExtIssue = true
				}
			}
			if !sawExtIssue {
				t.Fatalf("expected ext-custom-signal from audit.page_analyzer_ext on /spa, got %+v", spaDetail.Issues)
			}

			// /substituted must REJECT silent URL substitution (must NOT adopt hijacked HTML).
			subID := domain.DeterministicAuditRowID(started.ID.String(), siteSrv.URL+"/substituted")
			subDetail, err := svc.GetPageDetail(ctx, projID, started.ID, subID)
			if err != nil {
				t.Fatalf("GetPageDetail(/substituted) failed: %v", err)
			}
			if subDetail.Page.Title != nil && strings.Contains(*subDetail.Page.Title, "HIJACKED") {
				t.Fatalf("silent URL substitution was NOT rejected: title = %q", *subDetail.Page.Title)
			}
			if subDetail.Page.FetchClass != domain.FetchClassError {
				t.Fatalf("/substituted fetch_class = %q, want error on rejected substitution", subDetail.Page.FetchClass)
			}

			// Verify DeleteAudit removes audit and filecache audit_links artifact.
			linksCachePath := cacheStore.PathFor(AuditLinksCacheNamespace, started.ID.String())
			if _, statErr := os.Stat(linksCachePath); statErr != nil {
				t.Fatalf("expected audit_links cache file to exist before delete: %v", statErr)
			}
			if err := svc.DeleteAudit(ctx, projID, started.ID); err != nil {
				t.Fatalf("DeleteAudit failed: %v", err)
			}
			if _, statErr := os.Stat(linksCachePath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected audit_links cache file removed after DeleteAudit, stat err = %v", statErr)
			}
		})

		// Part 2: CancelAudit on an in-flight audit purges temp tables and cannot be overwritten to completed.
		t.Run("CancelAudit on in-flight audit purges temp tables and prevents completion overwrite", func(t *testing.T) {
			inFlightCh := make(chan struct{}, 1)
			releaseCh := make(chan struct{})

			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = w.Write([]byte(makeHealthyHTML("Cancel Race Root Title Example", "Root", []string{"/slow-cancel", "/after-cancel"})))
			})
			mux.HandleFunc("/slow-cancel", func(w http.ResponseWriter, r *http.Request) {
				select {
				case inFlightCh <- struct{}{}:
				default:
				}
				select {
				case <-releaseCh:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML("Slow Page After Cancel", "Slow", []string{"/after-cancel"})))
			})
			mux.HandleFunc("/after-cancel", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML("After Cancel Page Title", "After", []string{"/"})))
			})
			mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})
			mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})

			srv := httptest.NewServer(mux)
			defer srv.Close()

			clk := fakeclock.New(time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC))
			projID := b.createProject(t, "Cancel Race", "cancelrace.test")
			repo := b.repo
			broker := &fakeEventPublisher{}
			engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
			svc := NewService(ServiceOptions{
				Repo:             repo,
				Projects:         projects.NewService(b.projectRepo),
				JobsEngine:       engine,
				Cache:            filecache.New(t.TempDir()),
				NetGuard:         netguard.NewTestClientAllowLoopback(),
				RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
				Broker:           broker,
				AllowLoopback:    true,
				Clock:            clk.Now,
				ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
			})
			if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
				t.Fatalf("register SiteAuditJob: %v", err)
			}

			started, err := svc.StartAudit(ctx, StartAuditInput{
				ProjectID:          projID,
				StartURL:           srv.URL + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
			})
			if err != nil {
				t.Fatalf("StartAudit failed: %v", err)
			}

			drainDone := make(chan error, 1)
			go func() {
				_, derr := engine.DrainOnce(ctx, 1)
				drainDone <- derr
			}()

			select {
			case <-inFlightCh:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for /slow-cancel to become in-flight")
			}

			cancelled, err := svc.CancelAudit(ctx, projID, started.ID)
			if err != nil {
				t.Fatalf("CancelAudit failed: %v", err)
			}
			if cancelled.Status != domain.AuditStatusCancelled {
				t.Fatalf("cancelled.Status = %q, want cancelled", cancelled.Status)
			}

			close(releaseCh)

			select {
			case derr := <-drainDone:
				if derr != nil {
					t.Fatalf("DrainOnce returned unexpected error: %v", derr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for in-flight DrainOnce to exit after cancel")
			}

			after, err := repo.GetAudit(ctx, projID, started.ID)
			if err != nil {
				t.Fatalf("GetAudit after cancel failed: %v", err)
			}
			if after.Status != domain.AuditStatusCancelled {
				t.Fatalf("audit.Status after in-flight exit = %q, want cancelled (must not overwrite to completed)", after.Status)
			}
			if frontierCnt := b.countTableRows(t, "public.audit_frontier", started.ID); frontierCnt != 0 {
				t.Fatalf("audit_frontier count after cancel = %d, want 0", frontierCnt)
			}
			if linkCnt := b.countTableRows(t, "public.audit_page_links", started.ID); linkCnt != 0 {
				t.Fatalf("audit_page_links count after cancel = %d, want 0", linkCnt)
			}
		})

		// Part 3: Rendered 22h wall-clock stop (crawl-time-limit) and quota stop (crawl-credits-exhausted).
		t.Run("rendered 22h time limit and remote quota stop issues", func(t *testing.T) {
			clk := fakeclock.New(time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC))

			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = w.Write([]byte(makeHealthyHTML("Rendered Cap Root Title", "Root", []string{"/p1", "/p2", "/p3"})))
			})
			mux.HandleFunc("/p1", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML("Rendered Cap P1 Title", "P1", []string{"/"})))
			})
			mux.HandleFunc("/p2", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML("Rendered Cap P2 Title", "P2", []string{"/"})))
			})
			mux.HandleFunc("/p3", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(makeHealthyHTML("Rendered Cap P3 Title", "P3", []string{"/"})))
			})
			mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})
			mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})
			siteSrv := httptest.NewServer(mux)
			defer siteSrv.Close()

			var mode atomic.Value
			mode.Store("time_limit")
			capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var env struct {
					Payload domain.PageRenderPayload `json:"payload"`
				}
				_ = json.NewDecoder(r.Body).Decode(&env)
				if mode.Load().(string) == "quota" {
					if env.Payload.URL != siteSrv.URL+"/" {
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(`{"error":"quota exceeded"}`))
						return
					}
				} else {
					// After rendering root, advance clock past 22h so pending /p1,/p2,/p3 hit crawl-time-limit!
					if env.Payload.URL == siteSrv.URL+"/" {
						clk.Advance(22*time.Hour + time.Minute)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
					Status:        domain.StatusOK,
					Capability:    domain.CapDataJSRenderer,
					SchemaVersion: domain.SchemaVersionV1,
					Result: mustRawJSON(t, domain.PageRenderResult{
						FinalURL:   env.Payload.URL,
						StatusCode: 200,
						HTML:       makeHealthyHTML("Rendered Cap Root Title", "Root", []string{"/p1", "/p2", "/p3"}),
					}),
				})
			}))
			defer capSrv.Close()

			remoteReg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        capSrv.URL,
				APIKey:         "test-token",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataJSRenderer: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry remote failed: %v", err)
			}

			projID := b.createProject(t, "Rendered Stops", "renderstop.test")
			repo := b.repo
			engine := jobs.NewEngine(b.jobsStore, nil, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
			svc := NewService(ServiceOptions{
				Repo:             repo,
				Projects:         projects.NewService(b.projectRepo),
				JobsEngine:       engine,
				Cache:            filecache.New(t.TempDir()),
				NetGuard:         netguard.NewTestClientAllowLoopback(),
				RegistryProvider: func() *provider.Registry { return remoteReg },
				AllowLoopback:    true,
				Clock:            clk.Now,
				ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
			})
			if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
				t.Fatalf("register SiteAuditJob: %v", err)
			}

			// 1. 22h time limit -> crawl-time-limit
			a1, err := svc.StartAudit(ctx, StartAuditInput{
				ProjectID:          projID,
				StartURL:           siteSrv.URL + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
				RenderJavaScript:   true,
			})
			if err != nil {
				t.Fatalf("StartAudit(time_limit) failed: %v", err)
			}
			if _, err := engine.DrainOnce(ctx, 1); err != nil {
				t.Fatalf("DrainOnce(time_limit) failed: %v", err)
			}
			timeIssues, _, err := svc.ListIssues(ctx, projID, a1.ID, domain.IssueFilter{IssueType: "crawl-time-limit"})
			if err != nil {
				t.Fatalf("ListIssues(crawl-time-limit) failed: %v", err)
			}
			if len(timeIssues) != 1 || timeIssues[0].PageID != nil {
				t.Fatalf("expected 1 audit-level crawl-time-limit issue, got %+v", timeIssues)
			}

			// 2. Remote quota exhausted -> crawl-credits-exhausted
			mode.Store("quota")
			a2, err := svc.StartAudit(ctx, StartAuditInput{
				ProjectID:          projID,
				StartURL:           siteSrv.URL + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
				RenderJavaScript:   true,
			})
			if err != nil {
				t.Fatalf("StartAudit(quota) failed: %v", err)
			}
			if _, err := engine.DrainOnce(ctx, 1); err != nil {
				t.Fatalf("DrainOnce(quota) failed: %v", err)
			}
			quotaIssues, _, err := svc.ListIssues(ctx, projID, a2.ID, domain.IssueFilter{IssueType: "crawl-credits-exhausted"})
			if err != nil {
				t.Fatalf("ListIssues(crawl-credits-exhausted) failed: %v", err)
			}
			if len(quotaIssues) != 1 || quotaIssues[0].PageID != nil {
				t.Fatalf("expected 1 audit-level crawl-credits-exhausted issue, got %+v", quotaIssues)
			}
		})
	})
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return json.RawMessage(b)
}

func TestDiscovery_FlushedMultiChunkRobotsAndSitemap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "flusher unsupported", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("User-agent: *\n"))
		flusher.Flush()
		padLine := "# " + strings.Repeat("a", 1020) + "\n"
		for i := 0; i < 80; i++ { // > 80 KiB across flushed chunks
			_, _ = w.Write([]byte(padLine))
			if i%8 == 0 {
				flusher.Flush()
				time.Sleep(2 * time.Millisecond)
			}
		}
		_, _ = fmt.Fprintf(w, "Disallow: /secret/\nSitemap: http://%s/sitemap-chunked.xml\n", r.Host)
		flusher.Flush()
	})
	mux.HandleFunc("/sitemap-chunked.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "flusher unsupported", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><urlset>`))
		flusher.Flush()
		// Emit > 70 KiB of URL entries across multiple flushed chunks.
		for i := 0; i < 900; i++ {
			_, _ = fmt.Fprintf(w, "<url><loc>http://%s/items/chunked-item-%04d-padding-segment</loc></url>", r.Host, i)
			if i%90 == 0 {
				flusher.Flush()
				time.Sleep(2 * time.Millisecond)
			}
		}
		_, _ = fmt.Fprintf(w, "<url><loc>http://%s/final-tail-url</loc></url></urlset>", r.Host)
		flusher.Flush()
	})
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	disc, err := DiscoverURLs(ctx, DiscoveryInput{
		Origin:        srv.URL,
		MaxPages:      50,
		Client:        netguard.NewTestClientAllowLoopback(),
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("DiscoverURLs failed: %v", err)
	}
	if disc.RobotsTxt == nil {
		t.Fatal("expected non-nil RobotsTxt for flushed >64 KiB /robots.txt response")
	}
	if !strings.Contains(*disc.RobotsTxt, "Disallow: /secret/") {
		t.Fatalf("flushed /robots.txt was truncated before tail directive (len=%d)", len(*disc.RobotsTxt))
	}
	robots := ParseRobotsTxt(srv.URL, disc.RobotsTxt, nil)
	if robots.IsAllowed(srv.URL + "/secret/page") {
		t.Fatal("expected Disallow: /secret/ from flushed /robots.txt tail to be enforced")
	}

	wantTail := srv.URL + "/final-tail-url"
	foundTail := false
	for _, u := range disc.URLs {
		if u == wantTail {
			foundTail = true
			break
		}
	}
	if !foundTail {
		t.Fatalf("expected flushed >64 KiB sitemap tail URL %q in discovered URLs (got %d URLs)", wantTail, len(disc.URLs))
	}
}

func TestCrawl_MultiValueHeaders_TruncatedBody_AndRenderedStatus(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write([]byte(makeHealthyHTML(
				"Review Fixes Root Page Title Example",
				"Root",
				[]string{"/multi-headers", "/truncated-body", "/rendered-403"},
			)))
		})
		mux.HandleFunc("/multi-headers", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("X-Robots-Tag", "noarchive")
			w.Header().Add("X-Robots-Tag", "noindex")
			w.Header().Add("Link", fmt.Sprintf(`<http://%s/assets/app.css>; rel="preload"`, r.Host))
			w.Header().Add("Link", fmt.Sprintf(`<http://%s/canonical-target>; rel="canonical"`, r.Host))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(makeHealthyHTML("Multi Header Test Page Title Example", "Multi Header", []string{"/"})))
		})
		mux.HandleFunc("/truncated-body", func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			// Declare 50000 bytes Content-Length, write a partial snippet, then abruptly close TCP conn.
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: 50000\r\n\r\n<html><head><title>Partial</title></head><body>cut off")
			_ = buf.Flush()
			_ = conn.Close()
		})
		mux.HandleFunc("/rendered-403", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(makeHealthyHTML("Static 200 Before Render Block Title", "Static", []string{"/"})))
		})
		mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })

		siteSrv := httptest.NewServer(mux)
		defer siteSrv.Close()

		capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var env struct {
				Payload domain.PageRenderPayload `json:"payload"`
			}
			_ = json.NewDecoder(r.Body).Decode(&env)
			w.Header().Set("Content-Type", "application/json")
			switch env.Payload.URL {
			case siteSrv.URL + "/rendered-403":
				_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
					Status:        domain.StatusOK,
					Capability:    domain.CapDataJSRenderer,
					SchemaVersion: domain.SchemaVersionV1,
					Result: mustRawJSON(t, domain.PageRenderResult{
						FinalURL:   env.Payload.URL,
						StatusCode: http.StatusForbidden,
						HTML:       "<html><head><title>Access Denied</title></head><body>Forbidden</body></html>",
					}),
				})
			case siteSrv.URL + "/multi-headers":
				_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
					Status:        domain.StatusOK,
					Capability:    domain.CapDataJSRenderer,
					SchemaVersion: domain.SchemaVersionV1,
					Result: mustRawJSON(t, domain.PageRenderResult{
						FinalURL:   env.Payload.URL,
						StatusCode: http.StatusOK,
						HTML:       makeHealthyHTML("Multi Header Test Page Title Example", "Multi Header", []string{"/"}),
					}),
				})
			default:
				_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
					Status:        domain.StatusOK,
					Capability:    domain.CapDataJSRenderer,
					SchemaVersion: domain.SchemaVersionV1,
					Result: mustRawJSON(t, domain.PageRenderResult{
						FinalURL:   env.Payload.URL,
						StatusCode: http.StatusOK,
						HTML: makeHealthyHTML(
							"Review Fixes Root Page Title Example",
							"Root",
							[]string{"/multi-headers", "/truncated-body", "/rendered-403"},
						),
					}),
				})
			}
		}))
		defer capSrv.Close()

		remoteReg, err := provider.NewRegistry(config.APISwapConfig{
			BaseURL:        capSrv.URL,
			APIKey:         "test-token",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFailClosed,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapDataJSRenderer: {Mode: config.ModeRemoteAPI},
			},
		}, provider.LocalImplementations{}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
		if err != nil {
			t.Fatalf("NewRegistry remote failed: %v", err)
		}

		clk := fakeclock.New(time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC))
		projID := b.createProject(t, "Review Fixes", "reviewfixes.test")
		repo := b.repo
		engine := jobs.NewEngine(b.jobsStore, nil, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
		svc := NewService(ServiceOptions{
			Repo:             repo,
			Projects:         projects.NewService(b.projectRepo),
			JobsEngine:       engine,
			Cache:            filecache.New(t.TempDir()),
			NetGuard:         netguard.NewTestClientAllowLoopback(),
			RegistryProvider: func() *provider.Registry { return remoteReg },
			AllowLoopback:    true,
			Clock:            clk.Now,
			ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
		})
		if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
			t.Fatalf("register SiteAuditJob: %v", err)
		}

		started, err := svc.StartAudit(ctx, StartAuditInput{
			ProjectID:          projID,
			StartURL:           siteSrv.URL + "/",
			MaxPages:           20,
			LighthouseStrategy: "none",
			RenderJavaScript:   true,
		})
		if err != nil {
			t.Fatalf("StartAudit failed: %v", err)
		}
		if _, err := engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce failed: %v", err)
		}

		summary, err := svc.GetSummary(ctx, projID, started.ID)
		if err != nil {
			t.Fatalf("GetSummary failed: %v", err)
		}
		if summary.Audit.Status != domain.AuditStatusCompleted {
			t.Fatalf("audit.Status = %q, want completed (error=%v)", summary.Audit.Status, summary.Audit.ErrorDetail)
		}

		// Multi-value X-Robots-Tag & Link headers.
		mhID := domain.DeterministicAuditRowID(started.ID.String(), siteSrv.URL+"/multi-headers")
		mhDetail, err := svc.GetPageDetail(ctx, projID, started.ID, mhID)
		if err != nil {
			t.Fatalf("GetPageDetail(/multi-headers) failed: %v", err)
		}
		if mhDetail.Page.IsIndexable {
			t.Fatalf("/multi-headers IsIndexable = true, want false (second X-Robots-Tag: noindex)")
		}
		wantCanon := siteSrv.URL + "/canonical-target"
		if mhDetail.Page.HeaderCanonicalURL == nil || *mhDetail.Page.HeaderCanonicalURL != wantCanon {
			t.Fatalf("/multi-headers HeaderCanonicalURL = %v, want %q (second Link header)", mhDetail.Page.HeaderCanonicalURL, wantCanon)
		}
		var sawNoindex, sawCanon bool
		for _, iss := range mhDetail.Issues {
			if iss.IssueType == "noindex-page" {
				sawNoindex = true
			}
			if iss.IssueType == "canonicalized-page" {
				sawCanon = true
			}
		}
		if !sawNoindex || !sawCanon {
			t.Fatalf("/multi-headers issues missing noindex-page (%v) or canonicalized-page (%v): %+v", sawNoindex, sawCanon, mhDetail.Issues)
		}

		// Truncated HTTP body must be recorded as fetch_class == "error".
		truncID := domain.DeterministicAuditRowID(started.ID.String(), siteSrv.URL+"/truncated-body")
		truncDetail, err := svc.GetPageDetail(ctx, projID, started.ID, truncID)
		if err != nil {
			t.Fatalf("GetPageDetail(/truncated-body) failed: %v", err)
		}
		if truncDetail.Page.FetchClass != domain.FetchClassError {
			t.Fatalf("/truncated-body fetch_class = %q, want error", truncDetail.Page.FetchClass)
		}

		// Non-challenged static 200 rendered with StatusCode 403 must be classified as blocked-page.
		r403ID := domain.DeterministicAuditRowID(started.ID.String(), siteSrv.URL+"/rendered-403")
		r403Detail, err := svc.GetPageDetail(ctx, projID, started.ID, r403ID)
		if err != nil {
			t.Fatalf("GetPageDetail(/rendered-403) failed: %v", err)
		}
		if r403Detail.Page.FetchClass != domain.FetchClassBlocked {
			t.Fatalf("/rendered-403 fetch_class = %q, want blocked", r403Detail.Page.FetchClass)
		}
		if r403Detail.Page.StatusCode == nil || *r403Detail.Page.StatusCode != http.StatusForbidden {
			t.Fatalf("/rendered-403 status_code = %v, want 403", r403Detail.Page.StatusCode)
		}
		sawBlocked := false
		for _, iss := range r403Detail.Issues {
			if iss.IssueType == "blocked-page" {
				sawBlocked = true
			}
		}
		if !sawBlocked {
			t.Fatalf("/rendered-403 missing blocked-page issue: %+v", r403Detail.Issues)
		}
	})
}

func TestSiteAuditJob_GracefulShutdownOnFinalAttemptDoesNotFailAudit(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		inFlightCh := make(chan struct{}, 1)
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write([]byte(makeHealthyHTML("Shutdown Test Root Title Example", "Root", []string{"/slow-shutdown"})))
		})
		mux.HandleFunc("/slow-shutdown", func(w http.ResponseWriter, r *http.Request) {
			select {
			case inFlightCh <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		})
		mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := fakeclock.New(time.Date(2026, 11, 25, 18, 0, 0, 0, time.UTC))
		projID := b.createProject(t, "Graceful Shutdown", "shutdown.test")
		repo := b.repo
		engine := jobs.NewEngine(b.jobsStore, nil, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
		svc := NewService(ServiceOptions{
			Repo:             repo,
			Projects:         projects.NewService(b.projectRepo),
			JobsEngine:       engine,
			Cache:            filecache.New(t.TempDir()),
			NetGuard:         netguard.NewTestClientAllowLoopback(),
			RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
			AllowLoopback:    true,
			Clock:            clk.Now,
			ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
		})
		if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
			t.Fatalf("register SiteAuditJob: %v", err)
		}

		started, err := svc.StartAudit(ctx, StartAuditInput{
			ProjectID:          projID,
			StartURL:           srv.URL + "/",
			MaxPages:           20,
			LighthouseStrategy: "none",
		})
		if err != nil {
			t.Fatalf("StartAudit failed: %v", err)
		}

		// Simulate this being the final attempt (attempt_count will increment to max_attempts upon claim).
		b.setJobFinalAttempt(t, ctx, *started.JobID)

		drainCtx, drainCancel := context.WithCancel(ctx)
		drainDone := make(chan error, 1)
		go func() {
			_, derr := engine.DrainOnce(drainCtx, 1)
			drainDone <- derr
		}()

		select {
		case <-inFlightCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for /slow-shutdown to become in-flight")
		}

		// Cancel drainCtx (simulating Engine.Shutdown) with cancel_requested_at still NULL.
		drainCancel()

		select {
		case derr := <-drainDone:
			if !errors.Is(derr, context.Canceled) {
				t.Fatalf("DrainOnce err = %v, want context.Canceled", derr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for DrainOnce to release lease on shutdown")
		}

		afterAudit, err := repo.GetAudit(ctx, projID, started.ID)
		if err != nil {
			t.Fatalf("GetAudit after shutdown failed: %v", err)
		}
		if afterAudit.Status != domain.AuditStatusRunning {
			t.Fatalf("audit.Status after graceful shutdown on final attempt = %q, want running (must not fail)", afterAudit.Status)
		}

		jobStatus, _ := b.getJobStatusAndPoll(t, ctx, *started.JobID)
		if jobStatus != string(jobs.StatusQueued) {
			t.Fatalf("job.Status after graceful shutdown = %q, want queued", jobStatus)
		}
	})
}

func TestPersistSubBatch_ShallowerDepthOverridesEarlierNilOrDeeperDepth(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		projID := b.createProject(t, "SubBatch Depth", "depth.test")
		repo := b.repo
		svc := NewService(ServiceOptions{
			Repo:          repo,
			AllowLoopback: true,
		})

		origin := "http://127.0.0.1:9999"
		auditRow, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
			ProjectID: projID,
			StartURL:  origin + "/",
			Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "none"},
		})
		if err != nil {
			t.Fatalf("CreateAuditWithJob failed: %v", err)
		}

		d4 := 4
		d1 := 1
		pages := []CrawledPageResult{
			{
				URL:        origin + "/from-sitemap",
				StatusCode: 200,
				FetchClass: domain.FetchClassOK,
				CrawlDepth: nil,
				Links: []PageLink{
					{TargetURL: origin + "/shared-nil-first", IsInternal: true},
				},
			},
			{
				URL:        origin + "/deep-source",
				StatusCode: 200,
				FetchClass: domain.FetchClassOK,
				CrawlDepth: &d4,
				Links: []PageLink{
					{TargetURL: origin + "/shared-nil-first", IsInternal: true},
					{TargetURL: origin + "/shared-deep-first", IsInternal: true},
				},
			},
			{
				URL:        origin + "/shallow-source",
				StatusCode: 200,
				FetchClass: domain.FetchClassOK,
				CrawlDepth: &d1,
				Links: []PageLink{
					{TargetURL: origin + "/shared-nil-first", IsInternal: true},
					{TargetURL: origin + "/shared-deep-first", IsInternal: true},
				},
			},
		}

		_, err = svc.persistCrawledSubBatch(ctx, persistSubBatchInput{
			auditID:    auditRow.ID,
			projectID:  projID,
			origin:     origin,
			robots:     ParseRobotsTxt(origin, nil, nil),
			maxPages:   50,
			pages:      pages,
			depthByURL: map[string]*int{},
		})
		if err != nil {
			t.Fatalf("persistCrawledSubBatch failed: %v", err)
		}

		for _, tc := range []struct {
			url       string
			wantDepth int
		}{
			{url: origin + "/shared-nil-first", wantDepth: 2},
			{url: origin + "/shared-deep-first", wantDepth: 2},
		} {
			gotDepth := b.getFrontierDepth(t, ctx, auditRow.ID, tc.url)
			if gotDepth == nil || *gotDepth != tc.wantDepth {
				t.Fatalf("frontier depth for %s = %v, want %d", tc.url, gotDepth, tc.wantDepth)
			}
		}
	})
}

func TestPersistSubBatch_PostCancelReturnsCancelledAndEmitsZeroRunningSSE(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		projID := b.createProject(t, "PostCancel SubBatch", "postcancel.test")
		repo := b.repo
		svc := NewService(ServiceOptions{
			Repo:          repo,
			AllowLoopback: true,
		})

		origin := "http://127.0.0.1:9998"
		startURL := origin + "/"
		auditRow, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
			ProjectID: projID,
			StartURL:  startURL,
			Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "none"},
		})
		if err != nil {
			t.Fatalf("CreateAuditWithJob failed: %v", err)
		}
		if _, err := repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
			AuditID:   auditRow.ID,
			StartURL:  &startURL,
			MaxPages:  50,
			NextPhase: domain.AuditPhaseCrawling,
		}); err != nil {
			t.Fatalf("SaveDiscoveryAndSeedFrontier failed: %v", err)
		}

		// Cancel the audit before the in-flight sub-batch reaches persistCrawledSubBatch.
		if _, err := repo.CancelAuditAndPurgeTemp(ctx, projID, auditRow.ID); err != nil {
			t.Fatalf("CancelAuditAndPurgeTemp failed: %v", err)
		}

		broker := &fakeEventPublisher{}
		emitter := newAuditProgressEmitter(broker, nil, auditRow.ID, projID, auditRow.JobID)
		d0 := 0
		_, err = svc.persistCrawledSubBatch(ctx, persistSubBatchInput{
			auditID:   auditRow.ID,
			projectID: projID,
			origin:    origin,
			robots:    ParseRobotsTxt(origin, nil, nil),
			maxPages:  50,
			pages: []CrawledPageResult{
				{
					URL:        startURL,
					StatusCode: http.StatusOK,
					FetchClass: domain.FetchClassOK,
					Title:      "In-Flight Page After Cancel",
					CrawlDepth: &d0,
				},
			},
			depthByURL: map[string]*int{startURL: &d0},
			emitter:    emitter,
		})
		if !errors.Is(err, errAuditCancelled) {
			t.Fatalf("persistCrawledSubBatch after cancel err = %v, want errAuditCancelled", err)
		}

		broker.mu.Lock()
		defer broker.mu.Unlock()
		if len(broker.events) != 0 {
			t.Fatalf("expected 0 SSE events after post-cancel persistCrawledSubBatch, got %d: %+v", len(broker.events), broker.events)
		}
	})
}

func TestSiteAuditJob_FailureSSEPublishesRefreshedProgressCounts(t *testing.T) {
	forEachAuditBackend(t, func(t *testing.T, b auditTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			links := make([]string, 0, 6)
			for i := 1; i <= 6; i++ {
				links = append(links, fmt.Sprintf("/p/%d", i))
			}
			_, _ = w.Write([]byte(makeHealthyHTML("Failure SSE Root Page Title Example", "Root", links)))
		})
		mux.HandleFunc("/p/", func(w http.ResponseWriter, r *http.Request) {
			id := strings.TrimPrefix(r.URL.Path, "/p/")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(makeHealthyHTML(
				fmt.Sprintf("Failure SSE Article %s Title", id),
				fmt.Sprintf("Article %s", id),
				[]string{"/"},
			)))
		})
		mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			var sb strings.Builder
			sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><urlset>`)
			fmt.Fprintf(&sb, `<url><loc>http://%s/</loc></url>`, r.Host)
			for i := 1; i <= 6; i++ {
				fmt.Fprintf(&sb, `<url><loc>http://%s/p/%d</loc></url>`, r.Host, i)
			}
			sb.WriteString(`</urlset>`)
			_, _ = w.Write([]byte(sb.String()))
		})

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := fakeclock.New(time.Date(2026, 11, 25, 19, 0, 0, 0, time.UTC))
		projID := b.createProject(t, "Failure SSE Counts", "fail-sse.test")
		repo := b.repo
		broker := &fakeEventPublisher{}
		engine := jobs.NewEngine(b.jobsStore, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})
		svc := NewService(ServiceOptions{
			Repo:             repo,
			Projects:         projects.NewService(b.projectRepo),
			JobsEngine:       engine,
			Cache:            filecache.New(t.TempDir()),
			NetGuard:         netguard.NewTestClientAllowLoopback(),
			RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
			Broker:           broker,
			AllowLoopback:    true,
			Clock:            clk.Now,
			ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
		})
		// Return a non-retryable error immediately after sub-batch 1 (FirstPersistBatchSize pages) commits.
		svc.hooks.afterSubBatchPersisted = func(chunkNo, batchNo, _ int) error {
			if chunkNo == 1 && batchNo == 1 {
				return fmt.Errorf("%w: simulated non-retryable failure after batch 1", domain.ErrValidation)
			}
			return nil
		}
		if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
			t.Fatalf("register SiteAuditJob: %v", err)
		}

		started, err := svc.StartAudit(ctx, StartAuditInput{
			ProjectID:          projID,
			StartURL:           srv.URL + "/",
			MaxPages:           20,
			LighthouseStrategy: "none",
		})
		if err != nil {
			t.Fatalf("StartAudit failed: %v", err)
		}
		if _, err := engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce failed: %v", err)
		}

		var failedEv *AuditProgressEvent
		broker.mu.Lock()
		for _, ev := range broker.events {
			if ev.name == EventAuditProgress {
				if payload, ok := ev.payload.(AuditProgressEvent); ok && payload.Status == domain.AuditStatusFailed {
					cp := payload
					failedEv = &cp
				}
			}
		}
		broker.mu.Unlock()

		if failedEv == nil {
			t.Fatal("expected terminal failed audit.progress SSE event")
		}
		if failedEv.AuditID != started.ID {
			t.Fatalf("failed SSE AuditID = %s, want %s", failedEv.AuditID, started.ID)
		}
		if failedEv.PagesCrawled != FirstPersistBatchSize {
			t.Fatalf("failed SSE PagesCrawled = %d, want %d (refreshed after sub-batch 1)", failedEv.PagesCrawled, FirstPersistBatchSize)
		}
		if failedEv.PagesTotal < FirstPersistBatchSize {
			t.Fatalf("failed SSE PagesTotal = %d, want >= %d", failedEv.PagesTotal, FirstPersistBatchSize)
		}
	})
}
