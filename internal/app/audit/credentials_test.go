package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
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
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// --- Shared credential test fixtures ---

var credTestMasterKey = bytes.Repeat([]byte{0x5a}, 32)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type recordedCredRequest struct {
	Scheme         string
	Host           string
	Path           string
	Method         string
	Cookie         string
	Signature      string
	SignatureInput string
	SignatureAgent string
	Body           string
}

func (r recordedCredRequest) hasCredentialHeaders() bool {
	return r.Cookie != "" || r.Signature != "" || r.SignatureInput != "" || r.SignatureAgent != ""
}

type credTestEnv struct {
	pool     *pgxpool.Pool
	projID   uuid.UUID
	clk      *fakeclock.Clock
	credClk  *fakeclock.Clock
	ng       *netguard.Client
	lookup   func(ctx context.Context, host string) ([]netip.Addr, error)
	tlsPort  string
	httpPort string
	logs     *lockedBuffer
	broker   *fakeEventPublisher
	engine   *jobs.Engine
	svc      *Service
	credSvc  *CrawlerCredentialService

	mu        sync.Mutex
	records   []recordedCredRequest
	onTrigger func()
}

func (e *credTestEnv) record(r *http.Request, body string) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = append(e.records, recordedCredRequest{
		Scheme:         scheme,
		Host:           strings.ToLower(host),
		Path:           r.URL.Path,
		Method:         r.Method,
		Cookie:         r.Header.Get("Cookie"),
		Signature:      r.Header.Get("Signature"),
		SignatureInput: r.Header.Get("Signature-Input"),
		SignatureAgent: r.Header.Get("Signature-Agent"),
		Body:           body,
	})
}

func (e *credTestEnv) snapshot() []recordedCredRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]recordedCredRequest(nil), e.records...)
}

func (e *credTestEnv) resetRecords() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = nil
}

func (e *credTestEnv) find(scheme, host, path string) []recordedCredRequest {
	var out []recordedCredRequest
	for _, rec := range e.snapshot() {
		if rec.Scheme == scheme && rec.Host == host && rec.Path == path {
			out = append(out, rec)
		}
	}
	return out
}

func (e *credTestEnv) tlsURL(host, path string) string {
	return "https://" + host + ":" + e.tlsPort + path
}

func (e *credTestEnv) handler(w http.ResponseWriter, r *http.Request) {
	var body string
	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		body = string(raw)
	}
	e.record(r, body)

	writeHTML := func(title string, links []string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write([]byte(makeHealthyHTML(title, title, links)))
	}

	switch r.URL.Path {
	case "/hop-downgrade":
		http.Redirect(w, r, "http://example.com:"+e.httpPort+"/landing", http.StatusFound)
	case "/hop-www":
		http.Redirect(w, r, e.tlsURL("www.example.com", "/landing"), http.StatusFound)
	case "/hop-other":
		http.Redirect(w, r, e.tlsURL("other.example.com", "/landing"), http.StatusFound)
	case "/trigger":
		e.mu.Lock()
		fn := e.onTrigger
		e.mu.Unlock()
		if fn != nil && r.Method == http.MethodGet {
			fn()
		}
		writeHTML("Trigger Page For Credential Expiry Checks", []string{"/after-1", "/after-2"})
	case "/":
		writeHTML("Credential Replay Root Page Title", []string{"/about", "/trigger"})
	case "/about", "/landing", "/after-1", "/after-2":
		writeHTML("Credential Replay Child Page "+strings.TrimPrefix(r.URL.Path, "/"), nil)
	default:
		http.NotFound(w, r)
	}
}

func newCredTestEnv(t *testing.T) *credTestEnv {
	t.Helper()
	env := &credTestEnv{
		pool:    openAuditIntegPool(t),
		clk:     fakeclock.New(time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC)),
		credClk: fakeclock.New(time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC)),
		logs:    &lockedBuffer{},
		broker:  &fakeEventPublisher{},
	}
	env.projID = createIntegProject(t, env.pool, "Crawler Creds", "example.com")

	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(env.handler))
	plainSrv := httptest.NewUnstartedServer(http.HandlerFunc(env.handler))
	_, env.tlsPort, _ = net.SplitHostPort(tlsSrv.Listener.Addr().String())
	_, env.httpPort, _ = net.SplitHostPort(plainSrv.Listener.Addr().String())
	tlsSrv.StartTLS()
	plainSrv.Start()
	t.Cleanup(tlsSrv.Close)
	t.Cleanup(plainSrv.Close)

	loop := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	resolver := staticMapResolver{records: map[string][]netip.Addr{
		"example.com":       loop,
		"www.example.com":   loop,
		"other.example.com": loop,
		"app.example.com":   loop,
	}}
	env.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return resolver.LookupNetIP(ctx, "ip", host)
	}
	env.ng = netguard.NewTestClientAllowLoopback(
		netguard.WithTimeout(10*time.Second),
		netguard.WithResolver(resolver),
		netguard.WithTestTLSConfig(tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig),
	)

	logger := slog.New(slog.NewTextHandler(env.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prevDefault := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	repo := postgres.NewAuditRepository(env.pool)
	projSvc := projects.NewService(projects.NewPostgresRepository(env.pool))
	env.credSvc = NewCrawlerCredentialService(CrawlerCredentialOptions{
		Repo:      repo,
		Projects:  projSvc,
		MasterKey: credTestMasterKey,
		Clock:     env.credClk.Now,
		Logger:    logger,
	})
	env.engine = jobs.NewEngine(env.pool, env.broker, jobs.EngineConfig{Concurrency: 1, Clock: env.clk.Now})
	env.svc = NewService(ServiceOptions{
		Repo:              repo,
		Projects:          projSvc,
		JobsEngine:        env.engine,
		Cache:             filecache.New(t.TempDir()),
		NetGuard:          env.ng,
		RegistryProvider:  func() *provider.Registry { return mustStubRegistry(t) },
		Broker:            env.broker,
		CredentialService: env.credSvc,
		LookupHostIPs:     env.lookup,
		AllowLoopback:     true,
		Clock:             env.clk.Now,
		ThrottleOpts:      []ThrottleOption{WithThrottleClock(env.clk.Now, env.clk.Sleep)},
		Logger:            logger,
	})
	if err := env.engine.Register(NewSiteAuditJob(env.svc)); err != nil {
		t.Fatalf("register SiteAuditJob: %v", err)
	}
	return env
}

func (e *credTestEnv) runAudit(t *testing.T, ctx context.Context, startURL string) domain.Audit {
	t.Helper()
	started, err := e.svc.StartAudit(ctx, StartAuditInput{
		ProjectID:          e.projID,
		StartURL:           startURL,
		MaxPages:           20,
		LighthouseStrategy: "none",
	})
	if err != nil {
		t.Fatalf("StartAudit(%s) failed: %v", startURL, err)
	}
	if _, err := e.engine.DrainOnce(ctx, 1); err != nil {
		t.Fatalf("DrainOnce failed: %v", err)
	}
	got, err := e.svc.repo.GetAudit(ctx, e.projID, started.ID)
	if err != nil {
		t.Fatalf("GetAudit failed: %v", err)
	}
	if got.Status != domain.AuditStatusCompleted {
		t.Fatalf("audit %s status = %q (detail=%v), want completed", startURL, got.Status, got.ErrorDetail)
	}
	return got
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(raw)
}

// --- Gate G2: AAD encryption & zero secret leakage ---

func TestCrawlerCredentials_AADEncryptionAndZeroSecretLeakage(t *testing.T) {
	env := newCredTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	caps, err := env.svc.GetCapabilities(ctx, env.projID)
	if err != nil {
		t.Fatalf("GetCapabilities failed: %v", err)
	}
	if !caps.CanStoreCrawlerAccess {
		t.Fatalf("CanStoreCrawlerAccess = false with CredentialService configured: %+v", caps)
	}

	// One distinct cookie per host, keyed by the normalized stored host.
	appSecret := "APP-COOKIE-SECRET-" + uuid.NewString()[:8]
	otherSecret := "OTHER-COOKIE-SECRET-" + uuid.NewString()[:8]
	rootSecret := "COOKIE-SECRET-" + uuid.NewString()[:8]
	cookies := map[string]string{
		"app.example.com":   "session=" + appSecret,
		"other.example.com": "sid=" + otherSecret + "; theme=dark",
		"example.com":       "session=" + rootSecret,
	}
	secrets := []string{appSecret, otherSecret, rootSecret}

	inputs := []SaveCrawlerCredentialInput{
		{ProjectID: env.projID, Host: "app.example.com", Provider: "cookie", SecretPayload: cookies["app.example.com"]},
		{ProjectID: env.projID, Host: "https://other.example.com/login", Provider: "cookie", SecretPayload: cookies["other.example.com"]},
		{ProjectID: env.projID, Host: "Example.com", Provider: "cookie", SecretPayload: cookies["example.com"]},
	}
	var restOutputs []string
	for _, in := range inputs {
		summary, problem, err := env.svc.SaveCrawlerCredential(ctx, in)
		if err != nil || problem != nil {
			t.Fatalf("SaveCrawlerCredential(%s) = (%+v, %+v, %v)", in.Host, summary, problem, err)
		}
		if summary.ID == uuid.Nil || summary.ProjectID != env.projID || summary.Provider != CrawlerProviderCookie {
			t.Fatalf("unexpected summary: %+v", summary)
		}
		restOutputs = append(restOutputs, mustJSON(t, summary))
	}

	// Raw rows hold enc:v1: ciphertexts bound to CrawlerAccessAAD (nil-AAD decrypt must fail).
	rows, err := env.pool.Query(ctx, `
		SELECT host, provider, secret_payload_enc
		FROM public.crawler_credentials
		WHERE project_id = $1
		ORDER BY host
	`, env.projID)
	if err != nil {
		t.Fatalf("query crawler_credentials: %v", err)
	}
	type rawRow struct {
		host, provider, payloadEnc string
	}
	var raws []rawRow
	for rows.Next() {
		var rr rawRow
		if err := rows.Scan(&rr.host, &rr.provider, &rr.payloadEnc); err != nil {
			t.Fatalf("scan crawler_credentials: %v", err)
		}
		raws = append(raws, rr)
	}
	rows.Close()
	if len(raws) != 3 {
		t.Fatalf("crawler_credentials rows = %d, want 3", len(raws))
	}
	for _, rr := range raws {
		want, ok := cookies[rr.host]
		if !ok {
			t.Fatalf("unexpected stored host %q", rr.host)
		}
		if rr.provider != CrawlerProviderCookie {
			t.Fatalf("stored provider for %s = %q, want cookie", rr.host, rr.provider)
		}
		if !strings.HasPrefix(rr.payloadEnc, "enc:v1:") || strings.Contains(rr.payloadEnc, want) {
			t.Fatalf("%s secret_payload_enc is not an enc:v1: ciphertext", rr.host)
		}
		if _, err := config.DecryptSecret(credTestMasterKey, rr.payloadEnc); err == nil {
			t.Fatalf("%s secret_payload_enc decrypted with nil AAD; want AAD isolation failure", rr.host)
		}
		got, err := config.DecryptSecretWithAAD(credTestMasterKey, rr.payloadEnc, []byte(config.CrawlerAccessAAD))
		if err != nil || got != want {
			t.Fatalf("%s DecryptSecretWithAAD mismatch (err=%v)", rr.host, err)
		}
	}

	// Full SiteAuditJob over loopback TLS for each credential host.
	var audits []domain.Audit
	for _, host := range []string{"app.example.com", "other.example.com", "example.com"} {
		audits = append(audits, env.runAudit(t, ctx, env.tlsURL(host, "/")))
	}
	for host, cookie := range cookies {
		about := env.find("https", host, "/about")
		if len(about) == 0 || about[0].Cookie != cookie {
			t.Fatalf("cookie credential not replayed on %s: %+v", host, about)
		}
	}

	// Collect every persisted and emitted surface and scan for raw secrets.
	surfaces := map[string]string{}
	for i, a := range audits {
		var auditJSON, jobJSON, stepsJSON string
		if err := env.pool.QueryRow(ctx, `SELECT row_to_json(a)::text FROM public.audits a WHERE id = $1`, a.ID).Scan(&auditJSON); err != nil {
			t.Fatalf("read audits row: %v", err)
		}
		if a.JobID == nil {
			t.Fatalf("audit %s has no job id", a.ID)
		}
		if err := env.pool.QueryRow(ctx, `SELECT row_to_json(j)::text FROM public.jobs j WHERE id = $1`, *a.JobID).Scan(&jobJSON); err != nil {
			t.Fatalf("read jobs row: %v", err)
		}
		if err := env.pool.QueryRow(ctx, `
			SELECT COALESCE(string_agg(row_to_json(s)::text, E'\n'), '')
			FROM public.job_steps s WHERE job_id = $1
		`, *a.JobID).Scan(&stepsJSON); err != nil {
			t.Fatalf("read job_steps rows: %v", err)
		}
		if !strings.Contains(stepsJSON, "phase0:start_probe") {
			t.Fatalf("job_steps missing phase0 checkpoint: %s", stepsJSON)
		}
		if a.Config.CrawlerCredentialID == "" {
			t.Fatalf("audit %d config_json missing crawlerCredentialId", i)
		}
		summary, err := env.svc.GetSummary(ctx, env.projID, a.ID)
		if err != nil {
			t.Fatalf("GetSummary failed: %v", err)
		}
		surfaces[fmt.Sprintf("audits[%d]", i)] = auditJSON
		surfaces[fmt.Sprintf("jobs[%d]", i)] = jobJSON
		surfaces[fmt.Sprintf("job_steps[%d]", i)] = stepsJSON
		surfaces[fmt.Sprintf("summary[%d]", i)] = mustJSON(t, summary)
	}
	list, err := env.svc.ListCrawlerCredentials(ctx, env.projID)
	if err != nil {
		t.Fatalf("ListCrawlerCredentials failed: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListCrawlerCredentials = %d rows, want 3", len(list))
	}
	surfaces["credentials.list"] = mustJSON(t, list)
	surfaces["credentials.save"] = strings.Join(restOutputs, "\n")

	env.broker.mu.Lock()
	var sse strings.Builder
	progressFrames := 0
	for _, ev := range env.broker.events {
		if ev.name == "audit.progress" {
			progressFrames++
		}
		raw, _ := json.Marshal(ev.payload)
		sse.WriteString(ev.name + " " + string(raw) + "\n")
	}
	env.broker.mu.Unlock()
	if progressFrames == 0 {
		t.Fatal("expected audit.progress SSE frames")
	}
	surfaces["sse"] = sse.String()
	surfaces["slog"] = env.logs.String()

	for name, text := range surfaces {
		if strings.Contains(text, "enc:v1:") {
			t.Fatalf("%s leaked credential ciphertext", name)
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Fatalf("%s leaked a raw credential secret", name)
			}
		}
	}
}

func TestCrawlerCredentials_NormalizeHostAndInputValidation(t *testing.T) {
	for raw, want := range map[string]string{
		"Example.COM.":                     "example.com",
		"https://WWW.Example.com:8443/x?y": "www.example.com",
		"http://app.example.com/path":      "app.example.com",
		"  app.example.com  ":              "app.example.com",
	} {
		got, err := NormalizeCrawlerHost(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeCrawlerHost(%q) = (%q, %v), want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "127.0.0.1", "https://[::1]/", "localhost", "metadata.google.internal", "printer.local", "ftp://example.com", "bad host.com"} {
		if got, err := NormalizeCrawlerHost(raw); err == nil {
			t.Fatalf("NormalizeCrawlerHost(%q) = %q, want error", raw, got)
		}
	}

	env := newCredTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	secret := "HEADER-INJECTION-SECRET"
	cases := []SaveCrawlerCredentialInput{
		{ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: "a=" + secret + "\r\nX-Evil: 1"},
		{ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: "a=" + secret + "\x00"},
		{ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: "a=" + secret + "\u00e9"},
		{ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: strings.Repeat("c", 4097)},
		{ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: ""},
		{ProjectID: env.projID, Host: "example.com", Provider: "basic", SecretPayload: secret},
		{ProjectID: env.projID, Host: "127.0.0.1", Provider: "cookie", SecretPayload: "a=b"},
		{ProjectID: uuid.Nil, Host: "example.com", Provider: "cookie", SecretPayload: "a=b"},
	}
	for i, in := range cases {
		_, problem, err := env.credSvc.Save(ctx, in)
		if err == nil || problem != nil {
			t.Fatalf("case %d: Save = (%+v, %v), want validation error", i, problem, err)
		}
		if !errors.Is(err, domain.ErrValidation) && !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("case %d: error = %v, want ErrValidation or ErrBlockedTarget", i, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("case %d: error echoed the secret value", i)
		}
	}
	if _, _, err := env.credSvc.Save(ctx, SaveCrawlerCredentialInput{
		ProjectID: uuid.New(), Host: "example.com", Provider: "cookie", SecretPayload: "a=b",
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Save(unknown project) error = %v, want ErrNotFound", err)
	}

	past := env.credClk.Now().Add(-time.Minute)
	if _, problem, err := env.credSvc.Save(ctx, SaveCrawlerCredentialInput{
		ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: "a=b", ExpiresAt: &past,
	}); err != nil || problem == nil || problem.Reason != "expired" {
		t.Fatalf("Save(past ExpiresAt) = (%+v, %v), want expired problem", problem, err)
	}

	noKey := NewCrawlerCredentialService(CrawlerCredentialOptions{Repo: postgres.NewAuditRepository(env.pool)})
	if noKey.CanStoreCredentials() {
		t.Fatal("CanStoreCredentials() = true without a master key")
	}
	if _, _, err := noKey.Save(ctx, SaveCrawlerCredentialInput{
		ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: "a=b",
	}); !errors.Is(err, domain.ErrNotConfigured) {
		t.Fatalf("Save(no master key) error = %v, want ErrNotConfigured", err)
	}

	saved, _, err := env.credSvc.Save(ctx, SaveCrawlerCredentialInput{
		ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: "a=b",
	})
	if err != nil {
		t.Fatalf("Save(cookie) failed: %v", err)
	}
	if err := env.svc.DeleteCrawlerCredential(ctx, uuid.New(), saved.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteCrawlerCredential(wrong project) error = %v, want ErrNotFound", err)
	}
	if err := env.svc.DeleteCrawlerCredential(ctx, env.projID, saved.ID); err != nil {
		t.Fatalf("DeleteCrawlerCredential failed: %v", err)
	}
	if cred, err := env.credSvc.ResolveForHost(ctx, env.projID, "https://example.com/"); err != nil || cred != nil {
		t.Fatalf("ResolveForHost after delete = (%v, %v), want (nil, nil)", cred, err)
	}
}

// --- Gate G3 & Review Focus #4: HTTPS/host replay boundary and mid-crawl expiry ---

func TestCrawlerCredentials_HTTPSHostReplayBoundary_AndMidCrawlExpiry(t *testing.T) {
	env := newCredTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	now := env.credClk.Now()
	cookie := "sid=BOUNDARY-COOKIE-" + uuid.NewString()[:8]
	isCookieReplay := func(rec recordedCredRequest) bool {
		return rec.Cookie == cookie && rec.Signature == ""
	}

	t.Run("cookie", func(t *testing.T) {
		env.resetRecords()
		expiresAt := now.Add(time.Hour)
		if _, problem, err := env.credSvc.Save(ctx, SaveCrawlerCredentialInput{
			ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: cookie, ExpiresAt: &expiresAt,
		}); err != nil || problem != nil {
			t.Fatalf("Save(cookie) = (%+v, %v)", problem, err)
		}

		cred, err := env.credSvc.ResolveForHost(ctx, env.projID, env.tlsURL("example.com", "/"))
		if err != nil || cred == nil {
			t.Fatalf("ResolveForHost = (%v, %v), want credential", cred, err)
		}
		if cred.Host != "example.com" || cred.Provider != CrawlerProviderCookie || cred.CredentialID == uuid.Nil {
			t.Fatalf("unexpected resolved credential metadata: host=%q provider=%q", cred.Host, cred.Provider)
		}
		if raw, _ := json.Marshal(cred); string(raw) != "{}" {
			t.Fatalf("ResolvedCrawlerCredential JSON = %s, want {}", raw)
		}
		if again, err := env.credSvc.ResolveForHost(ctx, env.projID, "EXAMPLE.com"); err != nil || again == nil {
			t.Fatalf("ResolveForHost(bare uppercase host) = (%v, %v), want credential", again, err)
		}
		if other, err := env.credSvc.ResolveForHost(ctx, env.projID, env.tlsURL("www.example.com", "/")); err != nil || other != nil {
			t.Fatalf("ResolveForHost(www twin) = (%v, %v), want (nil, nil)", other, err)
		}

		// Direct boundary checks on ApplyToRequest.
		for target, want := range map[string]bool{
			env.tlsURL("example.com", "/page"):       true,
			env.tlsURL("EXAMPLE.com", "/page"):       true,
			"http://example.com:" + env.httpPort:     false,
			env.tlsURL("www.example.com", "/page"):   false,
			env.tlsURL("other.example.com", "/page"): false,
			env.tlsURL("example.com.evil.net", "/"):  false,
		} {
			req, _ := http.NewRequest(http.MethodGet, target, nil)
			if got := cred.ApplyToRequest(req); got != want {
				t.Fatalf("ApplyToRequest(%s) = %v, want %v", target, got, want)
			}
			if !want && req.Header.Get("Cookie") != "" {
				t.Fatalf("ApplyToRequest(%s) set the Cookie header on a rejected request", target)
			}
			if want && req.Header.Get("Cookie") != cookie {
				t.Fatalf("ApplyToRequest(%s) Cookie header mismatch", target)
			}
		}

		// Redirect hops: scheme downgrade, subdomain mismatch, cross-host.
		for _, hop := range []struct{ path, scheme, host string }{
			{"/hop-downgrade", "http", "example.com"},
			{"/hop-www", "https", "www.example.com"},
			{"/hop-other", "https", "other.example.com"},
		} {
			res, err := ResolveStartURLRedirects(ctx, env.ng, env.tlsURL("example.com", hop.path), true, env.lookup, cred, nil)
			if err != nil {
				t.Fatalf("ResolveStartURLRedirects(%s) failed: %v", hop.path, err)
			}
			if !strings.HasSuffix(res.URL, "/landing") {
				t.Fatalf("ResolveStartURLRedirects(%s) ended at %s, want /landing", hop.path, res.URL)
			}
			origin := env.find("https", "example.com", hop.path)
			if len(origin) != 1 || !isCookieReplay(origin[0]) {
				t.Fatalf("credential not replayed on https://example.com%s: %+v", hop.path, origin)
			}
			landing := env.find(hop.scheme, hop.host, "/landing")
			if len(landing) == 0 {
				t.Fatalf("redirect target %s://%s/landing never reached", hop.scheme, hop.host)
			}
			for _, rec := range landing {
				if rec.hasCredentialHeaders() {
					t.Fatalf("credential headers leaked across %s redirect to %s://%s: %+v", hop.path, hop.scheme, hop.host, rec)
				}
			}
			env.resetRecords()
		}

		// Mid-request expiry: advancing the clock stops replay immediately.
		expiredClk := fakeclock.New(now)
		expiring := NewCrawlerCredentialService(CrawlerCredentialOptions{
			Repo:      postgres.NewAuditRepository(env.pool),
			MasterKey: credTestMasterKey,
			Clock:     expiredClk.Now,
		})
		shortCred, err := expiring.ResolveForHost(ctx, env.projID, "example.com")
		if err != nil || shortCred == nil {
			t.Fatalf("ResolveForHost(cookie) = (%v, %v)", shortCred, err)
		}
		expiredClk.Advance(2 * time.Hour)
		req, _ := http.NewRequest(http.MethodGet, env.tlsURL("example.com", "/"), nil)
		if shortCred.ApplyToRequest(req) || req.Header.Get("Cookie") != "" {
			t.Fatal("expired cookie still applied after clock advanced past expires_at")
		}
		if again, err := expiring.ResolveForHost(ctx, env.projID, "example.com"); err != nil || again != nil {
			t.Fatalf("ResolveForHost(expired) = (%v, %v), want (nil, nil)", again, err)
		}
	})

	t.Run("mid-crawl expiry stops replay without failing the crawl", func(t *testing.T) {
		env.resetRecords()
		expiresAt := env.credClk.Now().Add(time.Hour)
		if _, problem, err := env.credSvc.Save(ctx, SaveCrawlerCredentialInput{
			ProjectID: env.projID, Host: "example.com", Provider: "cookie", SecretPayload: cookie, ExpiresAt: &expiresAt,
		}); err != nil || problem != nil {
			t.Fatalf("Save(cookie with expiry) = (%+v, %v)", problem, err)
		}
		env.mu.Lock()
		env.onTrigger = func() { env.credClk.Advance(2 * time.Hour) }
		env.mu.Unlock()
		defer func() {
			env.mu.Lock()
			env.onTrigger = nil
			env.mu.Unlock()
		}()

		a := env.runAudit(t, ctx, env.tlsURL("example.com", "/"))
		if a.PagesCrawled < 5 {
			t.Fatalf("pages_crawled = %d, want >= 5 (/, /about, /trigger, /after-1, /after-2)", a.PagesCrawled)
		}

		roots := env.find("https", "example.com", "/")
		if len(roots) == 0 {
			t.Fatal("root never requested")
		}
		for _, rec := range roots {
			if rec.Cookie != cookie {
				t.Fatalf("root request %s missing cookie before expiry", rec.Method)
			}
		}
		trigger := env.find("https", "example.com", "/trigger")
		if len(trigger) == 0 || trigger[0].Cookie != cookie {
			t.Fatalf("trigger request missing cookie before expiry: %+v", trigger)
		}
		for _, p := range []string{"/after-1", "/after-2"} {
			recs := env.find("https", "example.com", p)
			if len(recs) == 0 {
				t.Fatalf("%s never crawled after mid-crawl expiry", p)
			}
			for _, rec := range recs {
				if rec.hasCredentialHeaders() {
					t.Fatalf("%s still carried credential headers after expires_at elapsed", p)
				}
			}
		}
	})
}

// --- Review Focus #1: removed Shopify providers are rejected fail-closed ---

func TestCrawlerCredentials_RejectsRemovedShopifyProviders(t *testing.T) {
	env := newCredTestEnv(t)
	secret := "SHOPIFY-SECRET-DO-NOT-ECHO-999"
	for _, provider := range []string{"shopify", "shopify_password", "basic", ""} {
		_, problem, err := env.credSvc.Save(context.Background(), SaveCrawlerCredentialInput{
			ProjectID:     env.projID,
			Host:          "app.example.com",
			Provider:      provider,
			SecretPayload: secret,
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("provider=%q err=%v, want domain.ErrValidation", provider, err)
		}
		if problem != nil {
			t.Fatalf("provider=%q problem=%+v, want nil", provider, problem)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("provider=%q error echoed secret", provider)
		}
		if !strings.Contains(err.Error(), "provider must be cookie") {
			t.Fatalf("provider=%q error = %q, want it to name cookie as the only provider", provider, err.Error())
		}
	}
	var rows int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM public.crawler_credentials WHERE project_id = $1`, env.projID).Scan(&rows); err != nil {
		t.Fatalf("count crawler_credentials: %v", err)
	}
	if rows != 0 {
		t.Fatalf("crawler_credentials rows after rejected saves = %d, want 0", rows)
	}
}

// --- Legacy provider rows left over from the removed Shopify flows fail closed ---

type fakeLegacyCredentialRepo struct {
	domain.AuditRepository
	stored domain.StoredCrawlerCredential
	calls  int
}

func (f *fakeLegacyCredentialRepo) GetCrawlerCredentialByHost(_ context.Context, projectID uuid.UUID, host string) (domain.StoredCrawlerCredential, error) {
	f.calls++
	if projectID != f.stored.ProjectID || host != f.stored.Host {
		return domain.StoredCrawlerCredential{}, domain.ErrNotFound
	}
	return f.stored, nil
}

func TestCrawlerCredentials_ResolveForHostRejectsLegacyProviderRow(t *testing.T) {
	const cookie = "session=LEGACY-SECRET-DO-NOT-ECHO-777"
	enc, err := config.EncryptSecretWithAAD(credTestMasterKey, cookie, []byte(config.CrawlerAccessAAD))
	if err != nil {
		t.Fatalf("EncryptSecretWithAAD: %v", err)
	}
	projectID := uuid.New()
	repo := &fakeLegacyCredentialRepo{stored: domain.StoredCrawlerCredential{
		ID:               uuid.New(),
		ProjectID:        projectID,
		Host:             "app.example.com",
		Provider:         "shopify",
		SecretPayloadEnc: &enc,
	}}
	svc := NewCrawlerCredentialService(CrawlerCredentialOptions{
		Repo:      repo,
		MasterKey: credTestMasterKey,
		Clock:     fakeclock.New(time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC)).Now,
	})

	resolved, err := svc.ResolveForHost(context.Background(), projectID, "https://app.example.com/login")
	if err == nil {
		t.Fatalf("ResolveForHost error = nil (resolved=%v), want unsupported provider error", resolved != nil)
	}
	if resolved != nil {
		req := httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
		t.Fatalf("ResolveForHost returned a credential for a legacy provider (applied=%v cookie=%q)",
			resolved.ApplyToRequest(req), req.Header.Get("Cookie"))
	}
	if repo.calls != 1 {
		t.Fatalf("GetCrawlerCredentialByHost calls = %d, want 1", repo.calls)
	}
	msg := err.Error()
	if !strings.Contains(msg, "unsupported provider") {
		t.Fatalf("error = %q, want it to name the unsupported provider", msg)
	}
	if strings.Contains(msg, "decrypt") || strings.Contains(msg, "ciphertext") {
		t.Fatalf("error = %q, want the provider check to fail before any decryption", msg)
	}
	for _, secret := range []string{cookie, "LEGACY-SECRET", enc} {
		if strings.Contains(msg, secret) {
			t.Fatalf("error echoed secret material: %q", msg)
		}
	}
}
