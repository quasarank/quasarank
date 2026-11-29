package httpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func newAuditTestSiteServer(t *testing.T) *httptest.Server {
	t.Helper()

	longBody := strings.Repeat("Technical search engine optimization audit content paragraph words for healthy indexing coverage. ", 25)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := srv.URL
		switch r.URL.Path {
		case "/robots.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprintf(w, "User-agent: *\nAllow: /\nSitemap: %s/sitemap.xml\n", origin)
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/</loc></url>
  <url><loc>%s/about</loc></url>
  <url><loc>%s/missing-alt</loc></url>
  <url><loc>%s/missing-title</loc></url>
  <url><loc>%s/blocked</loc></url>
  <url><loc>%s/private/secret</loc></url>
</urlset>`, origin, origin, origin, origin, origin, origin)
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>Audit Fixture Home Page</title>
<meta name="description" content="Primary home page for technical SEO audit API and SSE progress verification with sufficient snippet length.">
<link rel="canonical" href="%s/">
</head><body>
<h1>Audit Fixture Home</h1>
<p>%s</p>
<nav>
  <a href="/about">About</a>
  <a href="/missing-alt">Missing Alt</a>
  <a href="/missing-title">Missing Title</a>
  <a href="/blocked">Blocked</a>
  <a href="/private/secret">Private</a>
</nav>
</body></html>`, origin, longBody)
		case "/about":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Link", fmt.Sprintf(`<%s/about>; rel="canonical"`, origin))
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>About Audit Fixture</title>
<meta name="description" content="Detailed about page with Open Graph tags, JSON-LD structured data, headings, and outbound internal links.">
<meta name="robots" content="index, follow">
<meta property="og:title" content="About Audit OG Title">
<meta property="og:description" content="About Audit OG Description">
<meta property="og:image" content="%s/og-about.png">
<link rel="canonical" href="%s/about">
<script type="application/ld+json">{"@context":"https://schema.org","@type":"Organization","name":"Audit Fixture"}</script>
</head><body>
<h1>About Audit Fixture</h1>
<h2>Team Overview</h2>
<p>%s</p>
<img src="/team.png" alt="Team photo">
<a href="/">Home</a>
<a href="/missing-alt">Missing Alt</a>
<a href="https://external.example/docs">External Docs</a>
</body></html>`, origin, origin, longBody)
		case "/missing-alt":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>Gallery Missing Alt Page</title>
<meta name="description" content="Gallery page intentionally missing an alt attribute on one image for filter verification.">
</head><body>
<h1>Gallery Page</h1>
<p>Short gallery copy with an unlabeled image.</p>
<img src="/unlabeled.png">
<a href="/">Back Home</a>
</body></html>`)
		case "/missing-title":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<meta name="description" content="Page intentionally lacking a title element to trigger a critical missing-title audit issue.">
</head><body>
<h1>Untitled Page</h1>
<p>%s</p>
<a href="/">Back Home</a>
</body></html>`, longBody)
		case "/blocked":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><head><title>Access Denied</title></head><body>Forbidden</body></html>`))
		case "/private/secret":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>Private Secret Page</title>
<meta name="description" content="Excluded private page that should never be crawled when /private/* is excluded.">
</head><body><h1>Private</h1><p>%s</p><a href="/">Home</a></body></html>`, longBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAuditREST_LifecycleSSECapabilitiesFiltersAndErrors(t *testing.T) {
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			runAuditRESTLifecycleTest(t, backend)
		})
	}
}

func runAuditRESTLifecycleTest(t *testing.T, backend string) {
	bundle := openIter2TestBundle(t, backend)
	siteSrv := newAuditTestSiteServer(t)

	reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	broker := httpserver.NewEventBroker()
	projSvc := projects.NewService(bundle.Projects)
	jobsStore := bundle.Jobs
	jobsRepo := jobs.NewRepository(jobsStore)
	jobsEng := jobs.NewEngine(jobsStore, broker, jobs.EngineConfig{
		Concurrency:          2,
		PollInterval:         25 * time.Millisecond,
		WatchdogInterval:     time.Hour,
		ScheduleTickInterval: time.Hour,
	})
	cache := filecache.New(t.TempDir())
	auditRepo := bundle.Audits
	ngClient := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second))

	var srv *httpserver.Server
	auditSvc := audit.NewService(audit.ServiceOptions{
		Repo:       auditRepo,
		Projects:   projSvc,
		JobsEngine: jobsEng,
		Cache:      cache,
		NetGuard:   ngClient,
		RegistryProvider: func() *provider.Registry {
			if srv != nil {
				return srv.CurrentRegistry()
			}
			return reg
		},
		Broker:        broker,
		AllowLoopback: true,
	})
	if err := jobsEng.Register(audit.NewSiteAuditJob(auditSvc)); err != nil {
		t.Fatalf("register site_audit job: %v", err)
	}

	srv, err = httpserver.New(httpserver.Options{
		Version:           "0.2.0-test",
		HeartbeatInterval: 100 * time.Millisecond,
		Registry:          reg,
		DBPing:            bundle.Ping,
		EventBroker:       broker,
		Projects:          projSvc,
		JobsEngine:        jobsEng,
		JobsRepo:          jobsRepo,
		Audits:            auditSvc,
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- srv.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancelSrv()
		select {
		case err := <-srvErrCh:
			if err != nil {
				t.Errorf("Server.Serve error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("Server.Serve did not exit within 3s")
		}
	})

	engCtx, cancelEng := context.WithCancel(context.Background())
	if err := jobsEng.Start(engCtx); err != nil {
		t.Fatalf("jobsEng.Start: %v", err)
	}
	t.Cleanup(func() {
		cancelEng()
		shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShut()
		if err := jobsEng.Shutdown(shutCtx); err != nil {
			t.Errorf("jobsEng.Shutdown: %v", err)
		}
	})

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}

	// Authenticate session cookie.
	exchReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+srv.BootstrapToken()+`"}`))
	exchReq.Header.Set("Content-Type", "application/json")
	exchResp, err := client.Do(exchReq)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	_ = exchResp.Body.Close()
	if exchResp.StatusCode != http.StatusOK {
		t.Fatalf("auth exchange status = %d, want 200", exchResp.StatusCode)
	}
	sessCookie := findCookie(t, exchResp.Cookies(), httpserver.SessionCookieName)

	httpDo := func(method, targetPath string, cookie *http.Cookie, body string) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, baseURL+targetPath, r)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, targetPath, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, targetPath, err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll %s %s: %v", method, targetPath, err)
		}
		return resp.StatusCode, data
	}

	// Create a project.
	status, data := httpDo(http.MethodPost, "/api/v1/projects", sessCookie, `{"name":"Audit API Project","domain":"audit.example.com"}`)
	if status != http.StatusCreated {
		t.Fatalf("create project status = %d, want 201 (body=%q)", status, string(data))
	}
	var createProjResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal(data, &createProjResp); err != nil {
		t.Fatalf("unmarshal create project: %v", err)
	}
	projID := createProjResp.Project.ID
	auditBase := "/api/v1/projects/" + projID.String() + "/audits"

	// 1. Unauthenticated access to audit routes returns 401 UNAUTHORIZED.
	status, data = httpDo(http.MethodGet, auditBase, nil, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("unauth GET audits status = %d, want 401 (body=%q)", status, string(data))
	}

	// 2. GET /api/v1/projects/{projectId}/audits/capabilities returns exact camelCase 10/10 flags.
	status, data = httpDo(http.MethodGet, auditBase+"/capabilities", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET capabilities status = %d, want 200 (body=%q)", status, string(data))
	}
	var capMap map[string]any
	if err := json.Unmarshal(data, &capMap); err != nil {
		t.Fatalf("unmarshal capabilities: %v (raw=%q)", err, string(data))
	}
	if capMap["canRenderJavaScript"] != false ||
		capMap["canStoreCrawlerAccess"] != false ||
		capMap["canRunLighthouse"] != false ||
		capMap["lighthouseProvider"] != "none" ||
		capMap["extAnalyzerMode"] != "stub" {
		t.Fatalf("unexpected capabilities payload: %+v", capMap)
	}

	// 3. Validation & SSRF error mapping on POST .../audits.
	status, data = httpDo(http.MethodPost, auditBase, sessCookie, `{"startUrl":"ftp://example.com/file"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid scheme status = %d, want 400 (body=%q)", status, string(data))
	}
	var errEnv apiErrorEnvelope
	if err := json.Unmarshal(data, &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
		t.Fatalf("invalid scheme error envelope = %+v, want VALIDATION_ERROR", errEnv)
	}

	status, data = httpDo(http.MethodPost, auditBase, sessCookie, `{"startUrl":"http://169.254.169.254/latest/meta-data/"}`)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("SSRF status = %d, want 422 (body=%q)", status, string(data))
	}
	errEnv = apiErrorEnvelope{}
	if err := json.Unmarshal(data, &errEnv); err != nil || errEnv.Code != "CRAWL_TARGET_BLOCKED" {
		t.Fatalf("SSRF error envelope = %+v, want CRAWL_TARGET_BLOCKED", errEnv)
	}

	// Unknown JSON fields and maxPages out of bounds return 400 VALIDATION_ERROR.
	status, data = httpDo(http.MethodPost, auditBase, sessCookie, `{"startUrl":"`+siteSrv.URL+`","unknownField":true}`)
	if status != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400 (body=%q)", status, string(data))
	}
	status, data = httpDo(http.MethodPost, auditBase, sessCookie, fmt.Sprintf(`{"startUrl":%q,"maxPages":5}`, siteSrv.URL))
	if status != http.StatusBadRequest {
		t.Fatalf("maxPages=5 status = %d, want 400 (body=%q)", status, string(data))
	}

	// 4. Subscribe to GET /api/v1/events BEFORE starting the audit to capture live audit.progress frames.
	streamCtx, cancelStream := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStream()
	sseClient := &http.Client{}
	sseReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.AddCookie(sessCookie)
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events status = %d, want 200", sseResp.StatusCode)
	}

	type sseFrame struct {
		ID    uint64
		Event string
		Data  string
	}
	var (
		sseMu       sync.Mutex
		connectedCh = make(chan struct{})
		frames      []sseFrame
		sseDone     = make(chan struct{})
		sseReadErr  error
	)
	go func() {
		defer close(sseDone)
		reader := bufio.NewReader(sseResp.Body)
		var curID uint64
		var curEvent, curData string
		connectedOnce := false
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				sseMu.Lock()
				sseReadErr = err
				sseMu.Unlock()
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == ": connected":
				if !connectedOnce {
					connectedOnce = true
					close(connectedCh)
				}
			case strings.HasPrefix(trimmed, "id: "):
				curID, _ = strconv.ParseUint(strings.TrimPrefix(trimmed, "id: "), 10, 64)
			case strings.HasPrefix(trimmed, "event: "):
				curEvent = strings.TrimPrefix(trimmed, "event: ")
			case strings.HasPrefix(trimmed, "data: "):
				curData = strings.TrimPrefix(trimmed, "data: ")
			case trimmed == "":
				if curEvent != "" {
					sseMu.Lock()
					frames = append(frames, sseFrame{ID: curID, Event: curEvent, Data: curData})
					sseMu.Unlock()
					curID, curEvent, curData = 0, "", ""
				}
			}
		}
	}()

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive ': connected' on SSE stream")
	}

	// 5. POST /api/v1/projects/{projectId}/audits -> 202 Accepted with exact camelCase keys.
	status, data = httpDo(http.MethodPost, auditBase, sessCookie, fmt.Sprintf(`{
		"startUrl": %q,
		"maxPages": 20,
		"lighthouseStrategy": "auto",
		"renderJavaScript": false,
		"excludePaths": ["/private/*"]
	}`, siteSrv.URL))
	if status != http.StatusAccepted {
		t.Fatalf("POST audits status = %d, want 202 (body=%q)", status, string(data))
	}
	var startResp map[string]any
	if err := json.Unmarshal(data, &startResp); err != nil {
		t.Fatalf("unmarshal start audit response: %v (raw=%q)", err, string(data))
	}
	auditIDStr, _ := startResp["auditId"].(string)
	jobIDStr, _ := startResp["jobId"].(string)
	if _, err := uuid.Parse(auditIDStr); err != nil {
		t.Fatalf("invalid auditId %q in 202 response: %+v", auditIDStr, startResp)
	}
	if _, err := uuid.Parse(jobIDStr); err != nil {
		t.Fatalf("invalid jobId %q in 202 response: %+v", jobIDStr, startResp)
	}
	if startResp["status"] != "running" || startResp["currentPhase"] != "start_probe" {
		t.Fatalf("unexpected 202 response status/phase: %+v", startResp)
	}

	// Wait for live SSE event: audit.progress to report completed.
	var auditProgressEvents []audit.AuditProgressEvent
	deadline := time.Now().Add(10 * time.Second)
	sawCompleted := false
	for time.Now().Before(deadline) {
		sseMu.Lock()
		auditProgressEvents = auditProgressEvents[:0]
		for _, f := range frames {
			if f.Event != audit.EventAuditProgress {
				continue
			}
			var ev audit.AuditProgressEvent
			if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
				sseMu.Unlock()
				t.Fatalf("invalid audit.progress JSON %q: %v", f.Data, err)
			}
			if ev.AuditID.String() == auditIDStr {
				auditProgressEvents = append(auditProgressEvents, ev)
				if ev.Status == domain.AuditStatusCompleted && ev.CurrentPhase == domain.AuditPhaseCompleted {
					sawCompleted = true
				}
			}
		}
		sseMu.Unlock()
		if sawCompleted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancelStream()
	<-sseDone

	sseMu.Lock()
	gotSSEErr := sseReadErr
	sseMu.Unlock()
	if gotSSEErr != nil && !errors.Is(gotSSEErr, context.Canceled) && !strings.Contains(gotSSEErr.Error(), "context canceled") {
		t.Fatalf("unexpected SSE read error: %v", gotSSEErr)
	}
	if !sawCompleted || len(auditProgressEvents) < 2 {
		t.Fatalf("expected live audit.progress frames through completion, got count=%d completed=%v events=%+v",
			len(auditProgressEvents), sawCompleted, auditProgressEvents)
	}

	// 6. GET /api/v1/projects/{projectId}/audits -> lists the audit with totalCount.
	status, data = httpDo(http.MethodGet, auditBase+"?limit=10&offset=0", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET audits status = %d, want 200 (body=%q)", status, string(data))
	}
	var listAuditsResp struct {
		Audits     []domain.AuditListItem `json:"audits"`
		TotalCount int                    `json:"totalCount"`
	}
	if err := json.Unmarshal(data, &listAuditsResp); err != nil {
		t.Fatalf("unmarshal GET audits: %v (raw=%q)", err, string(data))
	}
	if listAuditsResp.TotalCount != 1 || len(listAuditsResp.Audits) != 1 || listAuditsResp.Audits[0].ID.String() != auditIDStr {
		t.Fatalf("unexpected GET audits response: %+v", listAuditsResp)
	}

	// 7. GET /api/v1/projects/{projectId}/audits/{auditId} -> exact Spec §7.1 camelCase keys.
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr, sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET audit summary status = %d, want 200 (body=%q)", status, string(data))
	}
	var summaryRaw map[string]json.RawMessage
	if err := json.Unmarshal(data, &summaryRaw); err != nil {
		t.Fatalf("unmarshal summary raw: %v", err)
	}
	for _, key := range []string{"audit", "pageCount", "issueCount", "issueGroups", "fetchClassCounts", "averageResponseMs", "canonicalHost", "lighthouse"} {
		if _, ok := summaryRaw[key]; !ok {
			t.Fatalf("summary response missing required camelCase key %q: %s", key, string(data))
		}
	}
	var summary domain.AuditSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatalf("unmarshal AuditSummary: %v", err)
	}
	if summary.Audit.Status != domain.AuditStatusCompleted || summary.PageCount != 5 || summary.IssueCount == 0 {
		t.Fatalf("unexpected audit summary: status=%s pageCount=%d issueCount=%d", summary.Audit.Status, summary.PageCount, summary.IssueCount)
	}
	if summary.FetchClassCounts.Blocked != 1 || summary.FetchClassCounts.OK != 4 {
		t.Fatalf("unexpected fetchClassCounts: %+v", summary.FetchClassCounts)
	}

	// 8. GET /api/v1/projects/{projectId}/audits/{auditId}/pages -> pagination, filters, sorting, missingTitle.
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/pages?page=1&pageSize=2&sort=wordCount&order=asc", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET pages paginated status = %d, want 200 (body=%q)", status, string(data))
	}
	var pagesResp struct {
		Rows       []domain.AuditPageRow `json:"rows"`
		TotalCount int                   `json:"totalCount"`
	}
	if err := json.Unmarshal(data, &pagesResp); err != nil {
		t.Fatalf("unmarshal pages: %v", err)
	}
	if pagesResp.TotalCount != 5 || len(pagesResp.Rows) != 2 {
		t.Fatalf("unexpected paginated pages: total=%d len=%d", pagesResp.TotalCount, len(pagesResp.Rows))
	}
	if pagesResp.Rows[0].WordCount > pagesResp.Rows[1].WordCount {
		t.Fatalf("pages not sorted by wordCount asc: %d > %d", pagesResp.Rows[0].WordCount, pagesResp.Rows[1].WordCount)
	}

	// Filter missingAlt=yes
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/pages?missingAlt=yes", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET pages?missingAlt=yes status = %d, want 200 (body=%q)", status, string(data))
	}
	pagesResp.Rows = nil
	if err := json.Unmarshal(data, &pagesResp); err != nil {
		t.Fatalf("unmarshal missingAlt pages: %v", err)
	}
	if pagesResp.TotalCount != 1 || len(pagesResp.Rows) != 1 || !strings.HasSuffix(pagesResp.Rows[0].URL, "/missing-alt") {
		t.Fatalf("unexpected missingAlt=yes result: %+v", pagesResp)
	}

	// Filter fetchClass=blocked
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/pages?fetchClass=blocked", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET pages?fetchClass=blocked status = %d, want 200 (body=%q)", status, string(data))
	}
	pagesResp.Rows = nil
	if err := json.Unmarshal(data, &pagesResp); err != nil {
		t.Fatalf("unmarshal fetchClass=blocked pages: %v", err)
	}
	if pagesResp.TotalCount != 1 || len(pagesResp.Rows) != 1 || !strings.HasSuffix(pagesResp.Rows[0].URL, "/blocked") {
		t.Fatalf("unexpected fetchClass=blocked result: %+v", pagesResp)
	}

	// Verify missingTitle computed flag and find /about page ID for Page Inspector check.
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/pages?page=1&pageSize=20", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET all pages status = %d, want 200", status)
	}
	pagesResp.Rows = nil
	if err := json.Unmarshal(data, &pagesResp); err != nil {
		t.Fatalf("unmarshal all pages: %v", err)
	}
	var aboutPageID string
	sawMissingTitleTrue := false
	for _, row := range pagesResp.Rows {
		if strings.HasSuffix(row.URL, "/private/secret") {
			t.Fatalf("excluded /private/secret should not have been crawled")
		}
		if strings.HasSuffix(row.URL, "/about") {
			aboutPageID = row.ID
		}
		if strings.HasSuffix(row.URL, "/missing-title") && row.MissingTitle {
			sawMissingTitleTrue = true
		}
	}
	if aboutPageID == "" || !sawMissingTitleTrue {
		t.Fatalf("expected aboutPageID and missingTitle=true row; about=%q missingTitle=%v", aboutPageID, sawMissingTitleTrue)
	}

	// 9. GET /api/v1/projects/{projectId}/audits/{auditId}/pages/{pageId} -> all 32 fields + cached inlinks/outlinks.
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/pages/"+url.PathEscape(aboutPageID), sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET page detail status = %d, want 200 (body=%q)", status, string(data))
	}
	var detailMap struct {
		Page        map[string]any                 `json:"page"`
		Issues      []domain.AuditIssue            `json:"issues"`
		Lighthouse  []domain.AuditLighthouseResult `json:"lighthouse"`
		Inlinks     []string                       `json:"inlinks"`
		Outlinks    []string                       `json:"outlinks"`
		LinksSource string                         `json:"linksSource"`
	}
	if err := json.Unmarshal(data, &detailMap); err != nil {
		t.Fatalf("unmarshal page detail: %v (raw=%q)", err, string(data))
	}
	wantPageKeys := []string{
		"id", "auditId", "url",
		"statusCode", "redirectUrl",
		"title", "metaDescription", "canonicalUrl", "robotsMeta",
		"ogTitle", "ogDescription", "ogImage",
		"h1Count", "h2Count", "h3Count", "h4Count", "h5Count", "h6Count",
		"wordCount", "imagesTotal", "imagesMissingAlt",
		"internalLinkCount", "externalLinkCount",
		"hasStructuredData", "isIndexable", "xRobotsTag", "headerCanonicalUrl",
		"crawlDepth", "inSitemap", "contentHash", "fetchClass", "responseTimeMs",
	}
	for _, k := range wantPageKeys {
		if _, exists := detailMap.Page[k]; !exists {
			t.Fatalf("AuditPageFull missing key %q in response: %s", k, string(data))
		}
	}
	if detailMap.LinksSource != "cache" {
		t.Fatalf("linksSource = %q, want cache", detailMap.LinksSource)
	}
	if len(detailMap.Inlinks) == 0 || len(detailMap.Outlinks) == 0 {
		t.Fatalf("expected non-empty cached inlinks and outlinks for /about, got inlinks=%v outlinks=%v", detailMap.Inlinks, detailMap.Outlinks)
	}

	// 10. GET /api/v1/projects/{projectId}/audits/{auditId}/issues -> severity sort (critical < warning < info).
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/issues?page=1&pageSize=100", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET issues status = %d, want 200 (body=%q)", status, string(data))
	}
	var issuesResp struct {
		Rows       []domain.AuditIssue `json:"rows"`
		TotalCount int                 `json:"totalCount"`
	}
	if err := json.Unmarshal(data, &issuesResp); err != nil {
		t.Fatalf("unmarshal issues: %v", err)
	}
	if issuesResp.TotalCount == 0 || len(issuesResp.Rows) != issuesResp.TotalCount {
		t.Fatalf("unexpected issues count: total=%d len=%d", issuesResp.TotalCount, len(issuesResp.Rows))
	}
	severityRank := func(s domain.IssueSeverity) int {
		switch s {
		case domain.IssueSeverityCritical:
			return 0
		case domain.IssueSeverityWarning:
			return 1
		default:
			return 2
		}
	}
	for i := 1; i < len(issuesResp.Rows); i++ {
		if severityRank(issuesResp.Rows[i].Severity) < severityRank(issuesResp.Rows[i-1].Severity) {
			t.Fatalf("issues not sorted by severity: %s before %s", issuesResp.Rows[i-1].Severity, issuesResp.Rows[i].Severity)
		}
	}

	// Filter issues by severity=critical.
	status, data = httpDo(http.MethodGet, auditBase+"/"+auditIDStr+"/issues?severity=critical", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET issues?severity=critical status = %d, want 200 (body=%q)", status, string(data))
	}
	issuesResp.Rows = nil
	if err := json.Unmarshal(data, &issuesResp); err != nil {
		t.Fatalf("unmarshal critical issues: %v", err)
	}
	if issuesResp.TotalCount < 2 {
		t.Fatalf("expected >= 2 critical issues (missing-title, blocked-page), got %d (%+v)", issuesResp.TotalCount, issuesResp.Rows)
	}
	for _, row := range issuesResp.Rows {
		if row.Severity != domain.IssueSeverityCritical {
			t.Fatalf("expected only critical severity, got %q", row.Severity)
		}
	}

	// 11. POST .../cancel on completed audit -> 409 CONFLICT.
	status, data = httpDo(http.MethodPost, auditBase+"/"+auditIDStr+"/cancel", sessCookie, `{}`)
	if status != http.StatusConflict {
		t.Fatalf("cancel completed audit status = %d, want 409 (body=%q)", status, string(data))
	}

	// 12. POST .../cancel on an active running audit -> 200 OK {auditId, status: "cancelled"}.
	gateStarted := make(chan struct{})
	gateRelease := make(chan struct{})
	var gateOnce sync.Once
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gateOnce.Do(func() { close(gateStarted) })
		select {
		case <-r.Context().Done():
		case <-gateRelease:
		}
	}))
	defer func() {
		close(gateRelease)
		slowSrv.Close()
	}()

	status, data = httpDo(http.MethodPost, auditBase, sessCookie, fmt.Sprintf(`{"startUrl":%q,"maxPages":10}`, slowSrv.URL))
	if status != http.StatusAccepted {
		t.Fatalf("POST slow audit status = %d, want 202 (body=%q)", status, string(data))
	}
	var slowStart map[string]any
	if err := json.Unmarshal(data, &slowStart); err != nil {
		t.Fatalf("unmarshal slow start: %v", err)
	}
	slowAuditID := slowStart["auditId"].(string)

	select {
	case <-gateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow audit request to start")
	}

	status, data = httpDo(http.MethodPost, auditBase+"/"+slowAuditID+"/cancel", sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("POST cancel running audit status = %d, want 200 (body=%q)", status, string(data))
	}
	var cancelResp struct {
		AuditID string             `json:"auditId"`
		Status  domain.AuditStatus `json:"status"`
	}
	if err := json.Unmarshal(data, &cancelResp); err != nil {
		t.Fatalf("unmarshal cancel response: %v (raw=%q)", err, string(data))
	}
	if cancelResp.AuditID != slowAuditID || cancelResp.Status != domain.AuditStatusCancelled {
		t.Fatalf("unexpected cancel response: %+v", cancelResp)
	}

	// 13. DELETE /api/v1/projects/{projectId}/audits/{auditId} -> 200 OK {deleted: true}, then 404.
	status, data = httpDo(http.MethodDelete, auditBase+"/"+auditIDStr, sessCookie, "")
	if status != http.StatusOK {
		t.Fatalf("DELETE audit status = %d, want 200 (body=%q)", status, string(data))
	}
	var delResp struct {
		Deleted bool `json:"deleted"`
	}
	if err := json.Unmarshal(data, &delResp); err != nil || !delResp.Deleted {
		t.Fatalf("unexpected delete audit response: err=%v resp=%+v", err, delResp)
	}

	status, _ = httpDo(http.MethodGet, auditBase+"/"+auditIDStr, sessCookie, "")
	if status != http.StatusNotFound {
		t.Fatalf("GET deleted audit status = %d, want 404", status)
	}

	// 14. Production audit service (AllowLoopback=false) blocks loopback startUrl with 422 CRAWL_TARGET_BLOCKED.
	prodAuditSvc := audit.NewService(audit.ServiceOptions{
		Repo:          auditRepo,
		Projects:      projSvc,
		JobsEngine:    jobsEng,
		Cache:         cache,
		AllowLoopback: false,
	})
	prodSrv := newTestServer(t, httpserver.Options{
		Projects: projSvc,
		Audits:   prodAuditSvc,
	})
	prodCookie := exchangeSessionCookie(t, prodSrv.Handler(), prodSrv.BootstrapToken())
	rec := doJSONRequest(t, prodSrv.Handler(), http.MethodPost, auditBase, prodCookie, fmt.Sprintf(`{"startUrl":%q}`, siteSrv.URL))
	assertErrorEnvelope(t, rec, http.StatusUnprocessableEntity, "CRAWL_TARGET_BLOCKED")
}

// --- 10/20 Gate G6: crawler credentials REST, public Web Bot Auth directory, Lighthouse exports ---

const (
	g6CookieSecret       = "session=G6_COOKIE_SECRET_7f3a"
	g6SecondCookieSecret = "sid=G6_SECOND_COOKIE_SECRET_91c2"
	g6PSIKey             = "G6_PSI_SECRET_KEY_5d10"
	g6SignatureOrigin    = "https://bot.example.com"
)

// g6LogBuffer is a goroutine-safe log sink so tests can assert secrets never reach slog.
type g6LogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *g6LogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *g6LogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// g6NoLighthouseLookPath keeps capabilities hermetic: no Chrome or lighthouse CLI is ever found,
// regardless of what is installed on the developer machine.
func g6NoLighthouseLookPath(string) (string, error) { return "", exec.ErrNotFound }

// g6Harness mirrors the `quasarank web` 10/20 wiring: an in-memory config snapshot feeds the
// WebBotAuthSigner and LighthouseRunner, and a CrawlerCredentialService encrypts credentials
// with the resolved master key.
type g6Harness struct {
	pool      *pgxpool.Pool
	cache     *filecache.Store
	auditRepo *postgres.AuditRepository
	h         http.Handler
	cookie    *http.Cookie
	logs      *g6LogBuffer
	projectID uuid.UUID
	cfg       *atomic.Pointer[config.Config]
}

func (g *g6Harness) setConfig(cfg config.Config) {
	g.cfg.Store(&cfg)
}

func newG6Harness(t *testing.T) *g6Harness {
	t.Helper()
	pool := openIter2TestPool(t)

	dataDir := t.TempDir()
	initialCfg := config.DefaultConfig()
	initialCfg.DataDir = dataDir
	masterKey, err := config.ResolveMasterKey(initialCfg)
	if err != nil {
		t.Fatalf("ResolveMasterKey: %v", err)
	}
	logs := &g6LogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var (
		srv     *httpserver.Server
		liveCfg atomic.Pointer[config.Config]
	)
	liveCfg.Store(&initialCfg)
	cfgProvider := func() config.Config { return *liveCfg.Load() }

	reg, err := provider.NewRegistry(initialCfg.APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	projSvc := projects.NewService(postgres.NewProjectRepository(pool))
	cache := filecache.New(t.TempDir())
	auditRepo := postgres.NewAuditRepository(pool)
	ng := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second))

	credSvc := audit.NewCrawlerCredentialService(audit.CrawlerCredentialOptions{
		Repo:      auditRepo,
		Projects:  projSvc,
		MasterKey: masterKey,
		Logger:    logger,
	})
	signer := audit.NewWebBotAuthSigner(audit.WebBotAuthOptions{ConfigProvider: cfgProvider, Logger: logger})
	runner := audit.NewLighthouseRunner(audit.LighthouseRunnerOptions{
		Repo:           auditRepo,
		Cache:          cache,
		ConfigProvider: cfgProvider,
		LookPath:       g6NoLighthouseLookPath,
		Logger:         logger,
	})
	auditSvc := audit.NewService(audit.ServiceOptions{
		Repo:     auditRepo,
		Projects: projSvc,
		Cache:    cache,
		NetGuard: ng,
		RegistryProvider: func() *provider.Registry {
			if srv != nil {
				return srv.CurrentRegistry()
			}
			return reg
		},
		CredentialService: credSvc,
		Signer:            signer,
		Lighthouse:        runner,
		AllowLoopback:     true,
		Logger:            logger,
	})

	srv, err = httpserver.New(httpserver.Options{
		Version:    "0.3.0-test",
		Registry:   reg,
		DBPing:     pool.Ping,
		Projects:   projSvc,
		Audits:     auditSvc,
		WebBotAuth: signer,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/projects", cookie, `{"name":"G6 Project","domain":"g6.example.com"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	var created struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal project: %v", err)
	}
	return &g6Harness{
		pool:      pool,
		cache:     cache,
		auditRepo: auditRepo,
		h:         h,
		cookie:    cookie,
		logs:      logs,
		projectID: created.Project.ID,
		cfg:       &liveCfg,
	}
}

// do issues a request with an explicit Host header; cookie may be nil.
func (g *g6Harness) do(t *testing.T, method, host, target string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://"+host+target, r)
	req.Host = host
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, req)
	return rec
}

func (g *g6Harness) api(t *testing.T, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return g.do(t, method, "127.0.0.1:7810", target, g.cookie, body)
}

func assertNoG6Secrets(t *testing.T, label, s string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(s, secret) {
			t.Fatalf("%s leaks secret %q: %s", label, secret, s)
		}
	}
}

type g6ProblemEnvelope struct {
	Error   string `json:"error"`
	Code    string `json:"code"`
	Problem struct {
		Reason string `json:"reason"`
		Host   string `json:"host"`
	} `json:"problem"`
}

func TestAuditAPI_CrawlerCredentialsCRUD_And422ProblemShapes(t *testing.T) {
	g := newG6Harness(t)
	credBase := "/api/v1/projects/" + g.projectID.String() + "/crawler-credentials"

	future := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	allSecrets := []string{g6CookieSecret, g6SecondCookieSecret}

	// 0. Session auth is required.
	rec := g.do(t, http.MethodGet, "127.0.0.1:7810", credBase, nil, "")
	assertErrorEnvelope(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")

	// 1. Empty list is a JSON array, never null.
	rec = g.api(t, http.MethodGet, credBase, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"credentials":[]}` {
		t.Fatalf("empty list = %d %q, want 200 {\"credentials\":[]}", rec.Code, rec.Body.String())
	}

	// 2. PUT each cookie credential returns a masked summary with exactly the six public fields.
	putCases := []struct {
		name, body, wantHost string
		wantExpires          bool
	}{
		{"cookie", fmt.Sprintf(`{"host":"https://App.Example.com/","provider":"cookie","secretPayload":%q}`, g6CookieSecret), "app.example.com", false},
		{"cookie with expiry", fmt.Sprintf(`{"host":"portal.example.com","provider":"cookie","secretPayload":%q,"expiresAt":%q}`, g6SecondCookieSecret, future.Format(time.RFC3339)), "portal.example.com", true},
	}
	ids := map[string]string{}
	for _, tc := range putCases {
		rec = g.api(t, http.MethodPut, credBase, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("[%s] PUT status = %d, want 200 (body=%q)", tc.name, rec.Code, rec.Body.String())
		}
		assertNoG6Secrets(t, "PUT "+tc.name+" response", rec.Body.String(), allSecrets...)
		var resp struct {
			Credential map[string]any `json:"credential"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("[%s] unmarshal PUT: %v (%s)", tc.name, err, rec.Body.String())
		}
		c := resp.Credential
		if len(c) != 6 {
			t.Fatalf("[%s] credential keys = %v, want exactly id/projectId/host/provider/createdAt/expiresAt", tc.name, c)
		}
		for _, k := range []string{"id", "projectId", "host", "provider", "createdAt", "expiresAt"} {
			if _, ok := c[k]; !ok {
				t.Fatalf("[%s] credential missing %q: %v", tc.name, k, c)
			}
		}
		if c["host"] != tc.wantHost || c["provider"] != "cookie" || c["projectId"] != g.projectID.String() {
			t.Fatalf("[%s] credential = %v, want host=%s provider=cookie", tc.name, c, tc.wantHost)
		}
		if tc.wantExpires {
			exp, _ := c["expiresAt"].(string)
			parsed, err := time.Parse(time.RFC3339, exp)
			if err != nil || !parsed.Equal(future) {
				t.Fatalf("[%s] expiresAt = %v, want %s", tc.name, c["expiresAt"], future.Format(time.RFC3339))
			}
		} else if c["expiresAt"] != nil {
			t.Fatalf("[%s] expiresAt = %v, want null", tc.name, c["expiresAt"])
		}
		ids[tc.name] = c["id"].(string)
	}

	// 3. GET lists both summaries with zero secret material.
	rec = g.api(t, http.MethodGet, credBase, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	assertNoG6Secrets(t, "GET credentials", rec.Body.String(), allSecrets...)
	for _, forbidden := range []string{"secretPayload", "enc:v1:", "Enc"} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Fatalf("GET credentials exposes %q: %s", forbidden, rec.Body.String())
		}
	}
	var listResp struct {
		Credentials []domain.CrawlerCredentialSummary `json:"credentials"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Credentials) != 2 {
		t.Fatalf("GET credentials = %v (err=%v), want 2", rec.Body.String(), err)
	}

	// 4. 422 problem shape: a past expiresAt yields {reason:"expired", host} and nothing else.
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	rec = g.api(t, http.MethodPut, credBase, fmt.Sprintf(`{"host":"app.example.com","provider":"cookie","secretPayload":%q,"expiresAt":%q}`, g6CookieSecret, past))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expired PUT status = %d, want 422 (body=%q)", rec.Code, rec.Body.String())
	}
	assertNoG6Secrets(t, "422 expired", rec.Body.String(), allSecrets...)
	var problemEnv g6ProblemEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &problemEnv); err != nil {
		t.Fatalf("unmarshal 422: %v (%s)", err, rec.Body.String())
	}
	if problemEnv.Code != "CRAWLER_CREDENTIAL_INVALID" || !strings.Contains(problemEnv.Error, "already expired") ||
		problemEnv.Problem.Reason != "expired" || problemEnv.Problem.Host != "app.example.com" {
		t.Fatalf("422 envelope = %+v (body=%s)", problemEnv, rec.Body.String())
	}
	var rawProblem struct {
		Problem map[string]any `json:"problem"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rawProblem); err != nil || len(rawProblem.Problem) != 2 {
		t.Fatalf("422 problem keys = %v (err=%v), want exactly reason/host", rawProblem.Problem, err)
	}

	// 5. Malformed input (including IP-literal hosts) is a secret-free 400.
	badCases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"unknown provider", `{"host":"app.example.com","provider":"basic","secretPayload":"x"}`, http.StatusBadRequest, "VALIDATION_ERROR"},
		{"cookie header injection", fmt.Sprintf(`{"host":"app.example.com","provider":"cookie","secretPayload":%q}`, g6CookieSecret+"\r\nX-Evil: 1"), http.StatusBadRequest, "VALIDATION_ERROR"},
		{"empty cookie", `{"host":"app.example.com","provider":"cookie","secretPayload":""}`, http.StatusBadRequest, "VALIDATION_ERROR"},
		{"unknown password field", fmt.Sprintf(`{"host":"app.example.com","provider":"cookie","password":%q}`, g6SecondCookieSecret), http.StatusBadRequest, "VALIDATION_ERROR"},
		{"removed signature fields", fmt.Sprintf(`{"host":"app.example.com","provider":"cookie","secretPayload":%q,"signatureInput":"sig1=()","signature":"sig1=:AAAA:"}`, g6CookieSecret), http.StatusBadRequest, "VALIDATION_ERROR"},
		{"ip literal host", `{"host":"169.254.169.254","provider":"cookie","secretPayload":"a=b"}`, http.StatusBadRequest, "VALIDATION_ERROR"},
	}
	for _, tc := range badCases {
		rec = g.api(t, http.MethodPut, credBase, tc.body)
		assertErrorEnvelope(t, rec, tc.status, tc.code)
		assertNoG6Secrets(t, tc.name, rec.Body.String(), allSecrets...)
	}

	// 6. DELETE returns {deleted:true}, then 404 on repeat; bad UUID is 400.
	rec = g.api(t, http.MethodDelete, credBase+"/"+ids["cookie"], "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"deleted":true}` {
		t.Fatalf("DELETE = %d %q, want 200 {\"deleted\":true}", rec.Code, rec.Body.String())
	}
	rec = g.api(t, http.MethodDelete, credBase+"/"+ids["cookie"], "")
	assertErrorEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")
	rec = g.api(t, http.MethodDelete, credBase+"/not-a-uuid", "")
	assertErrorEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	rec = g.api(t, http.MethodGet, "/api/v1/projects/"+uuid.NewString()+"/crawler-credentials", "")
	assertErrorEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")

	rec = g.api(t, http.MethodGet, credBase, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Credentials) != 1 {
		t.Fatalf("GET after delete = %s (err=%v), want 1 credential", rec.Body.String(), err)
	}
	for _, c := range listResp.Credentials {
		if c.ID.String() == ids["cookie"] {
			t.Fatalf("deleted credential still listed: %+v", c)
		}
	}

	assertNoG6Secrets(t, "server logs", g.logs.String(), allSecrets...)
}

// Review Focus #1: legacy Shopify providers are rejected with a secret-free 400 naming
// cookie as the only provider, and write zero rows.
func TestHTTP_PutCrawlerCredential_RejectsShopifyProvider(t *testing.T) {
	g := newG6Harness(t)
	credBase := "/api/v1/projects/" + g.projectID.String() + "/crawler-credentials"
	const secret = "tok-secret-123"

	for _, provider := range []string{"shopify", "shopify_password"} {
		body := fmt.Sprintf(`{"host":"app.example.com","provider":%q,"secretPayload":%q}`, provider, secret)
		rec := g.api(t, http.MethodPut, credBase, body)
		env := assertErrorEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("provider=%q 400 body echoed the secret: %s", provider, rec.Body.String())
		}
		if !strings.Contains(env.Error, "cookie") {
			t.Fatalf("provider=%q 400 error = %q, want it to name cookie", provider, env.Error)
		}
	}

	rec := g.api(t, http.MethodGet, credBase, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"credentials":[]}` {
		t.Fatalf("list after rejected PUTs = %d %q, want 200 {\"credentials\":[]}", rec.Code, rec.Body.String())
	}
	assertNoG6Secrets(t, "server logs", g.logs.String(), secret)
}

func TestAuditAPI_WellKnownDirectory_LiveSettingsHotReload_AndHostGuard(t *testing.T) {
	g := newG6Harness(t)
	const loopback = "127.0.0.1:7810"
	const dirPath = "/.well-known/http-message-signatures-directory"
	capsPath := "/api/v1/projects/" + g.projectID.String() + "/audits/capabilities"

	getCaps := func() map[string]any {
		t.Helper()
		rec := g.api(t, http.MethodGet, capsPath, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET capabilities = %d (body=%q)", rec.Code, rec.Body.String())
		}
		var caps map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
			t.Fatalf("unmarshal capabilities: %v", err)
		}
		return caps
	}

	// 1. Empty settings: directory 404 on loopback, origin host not yet admitted, Lighthouse off.
	if rec := g.do(t, http.MethodGet, loopback, dirPath, nil, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured directory status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
	if rec := g.do(t, http.MethodGet, "bot.example.com", dirPath, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("unconfigured origin host directory status = %d, want 403", rec.Code)
	}
	caps := getCaps()
	if caps["canStoreCrawlerAccess"] != true || caps["canRunLighthouse"] != false || caps["lighthouseProvider"] != "none" {
		t.Fatalf("initial capabilities = %v, want canStoreCrawlerAccess=true canRunLighthouse=false provider=none", caps)
	}

	// 2. Configure the PSI key, a private JWK, and the signature agent origin via ConfigProvider.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	x := base64.RawURLEncoding.EncodeToString(pub)
	d := base64.RawURLEncoding.EncodeToString(priv.Seed())
	jwk := fmt.Sprintf(`{"kty":"OKP","crv":"Ed25519","x":"%s","d":"%s"}`, x, d)

	// Verify retired /api/v1/settings returns 404.
	if rec := g.api(t, http.MethodPatch, "/api/v1/settings", `{"values":{}}`); rec.Code != http.StatusNotFound {
		t.Fatalf("retired PATCH /api/v1/settings = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}

	configured := config.DefaultConfig()
	configured.External.PageSpeed.APIKey = g6PSIKey
	configured.Crawler.WebBotAuthJWK = jwk
	configured.Crawler.SignatureAgentOrigin = g6SignatureOrigin
	g.setConfig(configured)

	// 3. Capabilities reflect the configured PSI key.
	caps = getCaps()
	if caps["canStoreCrawlerAccess"] != true || caps["canRunLighthouse"] != true || caps["lighthouseProvider"] != "pagespeed" {
		t.Fatalf("capabilities after config update = %v, want canRunLighthouse=true provider=pagespeed", caps)
	}

	// 4. Reverse-proxied verifier: Host: bot.example.com, no session cookie, signed binding0.
	rec := g.do(t, http.MethodGet, "bot.example.com", dirPath, nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("directory via origin host = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	res := rec.Result()
	if got := res.Header.Get("Content-Type"); got != "application/http-message-signatures-directory+json" {
		t.Fatalf("directory Content-Type = %q", got)
	}
	body := rec.Body.String()
	assertNoG6Secrets(t, "directory body", body, d, `"d"`)
	var dir struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dir); err != nil || len(dir.Keys) != 1 || dir.Keys[0]["x"] != x || len(dir.Keys[0]) != 3 {
		t.Fatalf("directory body = %s (err=%v), want exactly one {kty,crv,x} key", body, err)
	}
	sigInput := res.Header.Get("Signature-Input")
	label, params, ok := strings.Cut(sigInput, "=")
	if !ok || label != "binding0" || !strings.HasPrefix(params, `("@authority";req);`) ||
		!strings.Contains(params, `tag="http-message-signatures-directory"`) {
		t.Fatalf("directory Signature-Input = %q, want binding0 over (\"@authority\";req)", sigInput)
	}
	sigLabel, sigVal, ok := strings.Cut(res.Header.Get("Signature"), "=")
	if !ok || sigLabel != "binding0" || len(sigVal) < 2 || sigVal[0] != ':' || sigVal[len(sigVal)-1] != ':' {
		t.Fatalf("directory Signature = %q, want binding0=:<b64>:", res.Header.Get("Signature"))
	}
	rawSig, err := base64.StdEncoding.DecodeString(sigVal[1 : len(sigVal)-1])
	if err != nil {
		t.Fatalf("decode binding0: %v", err)
	}
	dirPub, _ := base64.RawURLEncoding.DecodeString(dir.Keys[0]["x"])
	verify := func(authority string) bool {
		base := `"@authority";req: ` + authority + "\n" + `"@signature-params": ` + params
		return ed25519.Verify(ed25519.PublicKey(dirPub), []byte(base), rawSig)
	}
	if !verify("bot.example.com") {
		t.Fatalf("binding0 does not verify for authority bot.example.com (Signature-Input=%q)", sigInput)
	}
	if verify("attacker.example.com") {
		t.Fatal("binding0 must not verify for a different authority")
	}
	if rec := g.do(t, http.MethodHead, "bot.example.com", dirPath, nil, ""); rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Signature") == "" {
		t.Fatalf("HEAD directory = %d body=%d sig=%q, want signed 200 with empty body", rec.Code, rec.Body.Len(), rec.Header().Get("Signature"))
	}
	if rec := g.do(t, http.MethodGet, loopback, dirPath, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("directory via loopback = %d, want 200", rec.Code)
	}

	// 5. Host guard: only the exact public route admits the origin host.
	forbidden := []struct {
		method, host, target string
		cookie               *http.Cookie
	}{
		{http.MethodGet, "attacker.example.com", dirPath, nil},
		{http.MethodGet, "bot.example.com.attacker.example", dirPath, nil},
		{http.MethodGet, "bot.example.com", "/api/v1/health", nil},
		{http.MethodGet, "bot.example.com", "/api/v1/projects", g.cookie},
		{http.MethodGet, "bot.example.com", capsPath, g.cookie},
		{http.MethodGet, "bot.example.com", "/", nil},
		{http.MethodGet, "bot.example.com", "/.well-known/http-message-signatures-directory/", nil},
		{http.MethodGet, "bot.example.com", "/.well-known/http-message-signatures%2Ddirectory", nil},
		{http.MethodPost, "bot.example.com", dirPath, nil},
	}
	for _, tc := range forbidden {
		rec := g.do(t, tc.method, tc.host, tc.target, tc.cookie, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s Host=%s status = %d, want 403 (body=%q)", tc.method, tc.target, tc.host, rec.Code, rec.Body.String())
		}
	}

	// 6. Clearing the key and the PSI key flips both back.
	cleared := config.DefaultConfig()
	cleared.Crawler.SignatureAgentOrigin = g6SignatureOrigin
	g.setConfig(cleared)
	if rec := g.do(t, http.MethodGet, "bot.example.com", dirPath, nil, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("directory after clearing JWK = %d, want 404", rec.Code)
	}
	caps = getCaps()
	if caps["canRunLighthouse"] != false || caps["lighthouseProvider"] != "none" {
		t.Fatalf("capabilities after clearing PSI key = %v, want none", caps)
	}

	assertNoG6Secrets(t, "server logs", g.logs.String(), g6PSIKey, d)
}

// g6LighthouseReport is a compact Lighthouse report: performance 0.42 with one failing
// audit (render-blocking-resources 0.45) and one passing audit; accessibility 0.88 with image-alt 0.
func g6LighthouseReport(t *testing.T) []byte {
	t.Helper()
	doc := map[string]any{
		"lighthouseVersion": "12.0.0",
		"requestedUrl":      "https://g6.example.com/",
		"categories": map[string]any{
			"performance":    map[string]any{"score": 0.42, "auditRefs": []any{map[string]any{"id": "render-blocking-resources"}, map[string]any{"id": "server-response-time"}}},
			"accessibility":  map[string]any{"score": 0.88, "auditRefs": []any{map[string]any{"id": "image-alt"}}},
			"best-practices": map[string]any{"score": 0.95, "auditRefs": []any{}},
			"seo":            map[string]any{"score": 0.9, "auditRefs": []any{}},
		},
		"audits": map[string]any{
			"render-blocking-resources": map[string]any{
				"title": "Eliminate render-blocking resources", "score": 0.45, "scoreDisplayMode": "metricSavings",
				"details": map[string]any{"overallSavingsMs": 600, "items": []any{}},
			},
			"server-response-time": map[string]any{"title": "Server response time", "score": 1, "scoreDisplayMode": "metricSavings"},
			"image-alt":            map[string]any{"title": "Image elements have [alt] attributes", "score": 0, "scoreDisplayMode": "binary"},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	return raw
}

func TestAuditAPI_LighthouseExportModes_And404CacheExpired(t *testing.T) {
	g := newG6Harness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Seed one audit, one crawled page, a cached mobile result, and a failed desktop result.
	a, err := g.auditRepo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: g.projectID,
		StartURL:  "https://g6.example.com/",
		Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "auto"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob: %v", err)
	}
	pageURL := "https://g6.example.com/"
	pageID := domain.DeterministicAuditRowID(a.ID.String(), pageURL)
	if _, err := g.pool.Exec(ctx, `
		INSERT INTO public.audit_pages (id, audit_id, url, status_code, fetch_class, crawl_depth)
		VALUES ($1, $2, $3, 200, 'ok', 0)
	`, pageID, a.ID, pageURL); err != nil {
		t.Fatalf("insert audit page: %v", err)
	}
	report := g6LighthouseReport(t)
	cacheKey := fmt.Sprintf("site-audit/%s/%s/%s-mobile.json", g.projectID, a.ID, pageID)
	if err := g.cache.Set(audit.LighthouseCacheNamespace, cacheKey, audit.LighthouseCacheSchemaVersion, audit.LighthouseCacheTTL, json.RawMessage(report)); err != nil {
		t.Fatalf("cache.Set: %v", err)
	}
	mobileID := domain.DeterministicAuditRowID(a.ID.String(), pageID, "mobile")
	desktopID := domain.DeterministicAuditRowID(a.ID.String(), pageID, "desktop")
	if _, err := g.pool.Exec(ctx, `
		INSERT INTO public.audit_lighthouse_results
			(id, audit_id, page_id, strategy, performance_score, accessibility_score, best_practices_score, seo_score,
			 lcp_ms, cls, inp_ms, ttfb_ms, error_message, cache_key, payload_size_bytes)
		VALUES ($1, $2, $3, 'mobile', 42, 88, 95, 90, 2450, 0.12, 150, 320, NULL, $4, $5),
		       ($6, $2, $3, 'desktop', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, 'pagespeed: HTTP 500', NULL, NULL)
	`, mobileID, a.ID, pageID, cacheKey, len(report), desktopID); err != nil {
		t.Fatalf("insert lighthouse results: %v", err)
	}
	lhBase := "/api/v1/projects/" + g.projectID.String() + "/audits/" + a.ID.String() + "/lighthouse/"

	type exportResp struct {
		Result        domain.AuditLighthouseResult  `json:"result"`
		Export        string                        `json:"export"`
		Category      string                        `json:"category"`
		CategoryScore *int                          `json:"categoryScore"`
		Report        json.RawMessage               `json:"report"`
		Audits        map[string]json.RawMessage    `json:"audits"`
		Issues        []audit.LighthouseExportIssue `json:"issues"`
	}
	get := func(query string) (int, exportResp, string) {
		t.Helper()
		rec := g.api(t, http.MethodGet, lhBase+query, "")
		var out exportResp
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("unmarshal %s: %v", query, err)
			}
		}
		return rec.Code, out, rec.Body.String()
	}

	// 1. Session auth required.
	if rec := g.do(t, http.MethodGet, "127.0.0.1:7810", lhBase+mobileID, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated export = %d, want 401", rec.Code)
	}

	// 2. full (explicit and default) returns the raw report and summary row.
	for _, q := range []string{mobileID, mobileID + "?export=full"} {
		status, out, raw := get(q)
		if status != http.StatusOK || out.Export != "full" || out.Result.ID != mobileID || out.Result.PageURL != pageURL ||
			out.Result.PerformanceScore == nil || *out.Result.PerformanceScore != 42 || len(out.Issues) != 0 || len(out.Audits) != 0 {
			t.Fatalf("export full %q = %d %s", q, status, raw)
		}
		var got, want any
		_ = json.Unmarshal(out.Report, &got)
		_ = json.Unmarshal(report, &want)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("export full report mismatch:\n got=%s\nwant=%s", out.Report, report)
		}
	}

	// 3. issues returns failing audits only (score < 0.9), no raw report.
	status, out, raw := get(mobileID + "?export=issues")
	if status != http.StatusOK || out.Export != "issues" || len(out.Report) != 0 || len(out.Issues) != 2 {
		t.Fatalf("export issues = %d %s", status, raw)
	}
	keys := []string{out.Issues[0].AuditKey, out.Issues[1].AuditKey}
	if keys[0] != "render-blocking-resources" || keys[1] != "image-alt" {
		t.Fatalf("export issues keys = %v, want [render-blocking-resources image-alt]", keys)
	}

	// 4. category=performance returns the category score and its referenced audits.
	status, out, raw = get(mobileID + "?export=category&category=performance")
	if status != http.StatusOK || out.Export != "category" || out.Category != "performance" ||
		out.CategoryScore == nil || *out.CategoryScore != 42 || len(out.Audits) != 2 ||
		out.Audits["render-blocking-resources"] == nil || out.Audits["server-response-time"] == nil {
		t.Fatalf("export category = %d %s", status, raw)
	}

	// 5. Invalid export parameters are 400; unknown result is 404 NOT_FOUND.
	for _, q := range []string{"?export=category&category=pwa", "?export=category", "?export=everything", "?export=issues&category=pwa"} {
		rec := g.api(t, http.MethodGet, lhBase+mobileID+q, "")
		assertErrorEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	}
	assertErrorEnvelope(t, g.api(t, http.MethodGet, lhBase+"missing-result-id", ""), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, g.api(t, http.MethodGet, "/api/v1/projects/"+g.projectID.String()+"/audits/not-a-uuid/lighthouse/"+mobileID, ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, g.api(t, http.MethodGet, "/api/v1/projects/"+g.projectID.String()+"/audits/"+uuid.NewString()+"/lighthouse/"+mobileID, ""), http.StatusNotFound, "NOT_FOUND")

	// 6. Evicted cache file: 404 CACHE_EXPIRED with the populated summary row.
	type expiredEnvelope struct {
		Error  string                        `json:"error"`
		Code   string                        `json:"code"`
		Result *domain.AuditLighthouseResult `json:"result"`
	}
	checkExpired := func(resultID string) expiredEnvelope {
		t.Helper()
		rec := g.api(t, http.MethodGet, lhBase+resultID+"?export=issues", "")
		var env expiredEnvelope
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expired %s status = %d, want 404 (body=%q)", resultID, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Code != "CACHE_EXPIRED" || strings.TrimSpace(env.Error) == "" || env.Result == nil {
			t.Fatalf("expired %s envelope = %s (err=%v)", resultID, rec.Body.String(), err)
		}
		return env
	}
	if err := os.Remove(g.cache.PathFor(audit.LighthouseCacheNamespace, cacheKey)); err != nil {
		t.Fatalf("remove cache file: %v", err)
	}
	env := checkExpired(mobileID)
	if env.Result.ID != mobileID || env.Result.Strategy != "mobile" || env.Result.PageURL != pageURL ||
		env.Result.PerformanceScore == nil || *env.Result.PerformanceScore != 42 || env.Result.CacheKey == nil {
		t.Fatalf("expired summary = %+v, want populated mobile row", *env.Result)
	}

	// A failed row that never stored a report keeps the same 404 CACHE_EXPIRED mapping.
	env = checkExpired(desktopID)
	if env.Result.ID != desktopID || env.Result.ErrorMessage == nil || *env.Result.ErrorMessage != "pagespeed: HTTP 500" {
		t.Fatalf("failed-row summary = %+v", *env.Result)
	}
}
