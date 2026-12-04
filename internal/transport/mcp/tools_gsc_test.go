package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

const (
	gscToolsAccount    = "gsc-tools-account-1"
	gscToolsEmail      = "owner@example.com"
	gscToolsSite       = "sc-domain:example.com"
	gscToolsUnverified = "https://unverified.example.com/"
	gscToolsBaseURL    = "http://127.0.0.1:7810"
)

var (
	gscToolsMasterKey = bytes.Repeat([]byte{0x24}, 32)
	gscToolsHexKey    = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// gscUpstream is an inline loopback stand-in for the Search Console, URL
// Inspection and OAuth token endpoints. Analytics answers are chosen by the
// bound site in the request path.
type gscUpstream struct {
	srv *httptest.Server

	mu             sync.Mutex
	sitesCalls     int
	analyticsCalls []map[string]any
	analytics      func(path string, body map[string]any) (int, string)
}

func newGSCUpstream(t *testing.T) *gscUpstream {
	t.Helper()
	u := &gscUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *gscUpstream) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/webmasters/v3/sites":
		u.mu.Lock()
		u.sitesCalls++
		u.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"siteEntry":[{"siteUrl":%q,"permissionLevel":"siteOwner"},{"siteUrl":%q,"permissionLevel":"siteUnverifiedUser"}]}`,
			gscToolsSite, gscToolsUnverified)
	case strings.HasSuffix(r.URL.Path, "/searchAnalytics/query"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		u.mu.Lock()
		u.analyticsCalls = append(u.analyticsCalls, body)
		handler := u.analytics
		u.mu.Unlock()
		status, payload := http.StatusOK, gscRowsBody(body, 3)
		if handler != nil {
			status, payload = handler(r.URL.Path, body)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	case r.URL.Path == "/v1/urlInspection/index:inspect":
		var body struct {
			InspectionURL string `json:"inspectionUrl"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.HasSuffix(body.InspectionURL, "/forbidden"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":403,"message":"You do not own this site, or the inspected URL is not part of this property.","status":"PERMISSION_DENIED"}}`)
		case strings.HasSuffix(body.InspectionURL, "/scope"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":403,"message":"Insufficient permission.","status":"PERMISSION_DENIED","errors":[{"reason":"insufficientPermissions","message":"Insufficient permission."}]}}`)
		default:
			_, _ = fmt.Fprintf(w, `{"inspectionResult":{"inspectionResultLink":"https://search.example.com/inspect","indexStatusResult":{"verdict":"PASS","coverageState":"Submitted and indexed","indexingState":"INDEXING_ALLOWED","googleCanonical":%q,"userCanonical":%q,"sitemap":[],"referringUrls":[]},"mobileUsabilityResult":{"verdict":"PASS"},"richResultsResult":{"verdict":"PASS"}}}`,
				body.InspectionURL, body.InspectionURL)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found"}}`)
	}
}

func (u *gscUpstream) setAnalytics(fn func(path string, body map[string]any) (int, string)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.analytics = fn
}

func (u *gscUpstream) counts() (sites, analytics int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sitesCalls, len(u.analyticsCalls)
}

func (u *gscUpstream) lastAnalytics(t *testing.T) map[string]any {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.analyticsCalls) == 0 {
		t.Fatal("no Search Analytics request was sent")
	}
	return u.analyticsCalls[len(u.analyticsCalls)-1]
}

// gscRowsBody returns n synthetic rows keyed by the requested dimensions.
func gscRowsBody(body map[string]any, n int) string {
	dims, _ := body["dimensions"].([]any)
	rows := make([]map[string]any, 0, n)
	for i := range n {
		keys := make([]string, 0, len(dims))
		for _, d := range dims {
			keys = append(keys, fmt.Sprintf("%v %d", d, i))
		}
		rows = append(rows, map[string]any{"keys": keys, "clicks": 10 - i, "impressions": 1000 - i, "ctr": 0.123456, "position": 3.14159})
	}
	raw, _ := json.Marshal(map[string]any{"rows": rows})
	return string(raw)
}

// indexNowUpstream serves key files under /<host>/<key>.txt (echoing the key,
// or 404 for hosts in missing) and accepts every engine submission.
type indexNowUpstream struct {
	srv         *httptest.Server
	missing     map[string]bool
	engineCalls atomic.Int32
	lastURLs    atomic.Int32
}

func newIndexNowUpstream(t *testing.T, missingHosts ...string) *indexNowUpstream {
	t.Helper()
	u := &indexNowUpstream{missing: map[string]bool{}}
	for _, h := range missingHosts {
		u.missing[h] = true
	}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".txt") {
			host, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
			if u.missing[host] {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, strings.TrimSuffix(file, ".txt"))
			return
		}
		var payload struct {
			URLList []string `json:"urlList"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		u.engineCalls.Add(1)
		u.lastURLs.Store(int32(len(payload.URLList)))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// gscToolsFixture wires the gsc and indexnow tool groups through
// NewDefaultRegistry over a temporary SQLite database and loopback fakes.
type gscToolsFixture struct {
	ctx      context.Context
	bundle   *db.Bundle
	projects *projects.Service
	google   *google.Service
	gsc      *gsc.Service
	indexnow *indexnow.Service
	reg      *Registry
	up       *gscUpstream
	in       *indexNowUpstream
}

func newGSCToolsFixture(t *testing.T, clientID string, missingKeyHosts ...string) *gscToolsFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	bundle, _ := openMCPSQLiteBundle(t)
	up := newGSCUpstream(t)
	in := newIndexNowUpstream(t, missingKeyHosts...)
	cache := filecache.New(t.TempDir())
	projSvc := projects.NewService(bundle.Projects)
	googleSvc := google.NewService(google.ServiceOptions{
		OAuth:     config.GoogleOAuthConfig{ClientID: clientID},
		MasterKey: gscToolsMasterKey,
		Store:     bundle.GoogleConnections,
		Projects:  projSvc,
		Cache:     cache,
		HTTP:      netguard.NewTestClientAllowLoopback(),
		Endpoints: google.ClientOptions{
			AuthURL:     "https://accounts.example.com/o/oauth2/v2/auth",
			TokenURL:    up.srv.URL + "/token",
			RevokeURL:   up.srv.URL + "/revoke",
			UserinfoURL: up.srv.URL + "/v1/userinfo",
			Timeout:     5 * time.Second,
		},
	})
	gscSvc := gsc.NewService(gsc.ServiceOptions{
		Google: googleSvc,
		Cache:  cache,
		HTTP:   netguard.NewTestClientAllowLoopback(),
		Endpoints: gsc.Endpoints{
			WebmastersBaseURL: up.srv.URL + "/webmasters/v3",
			InspectionBaseURL: up.srv.URL + "/v1",
			Timeout:           5 * time.Second,
		},
	})
	inSvc := indexnow.NewService(indexnow.ServiceOptions{
		Keys:          bundle.IndexNowKeys,
		HTTP:          netguard.NewTestClientAllowLoopback(),
		Engines:       []indexnow.Engine{{Name: "bing", Endpoint: in.srv.URL + "/indexnow"}},
		KeyFileOrigin: func(host string) string { return in.srv.URL + "/" + host },
		VerifyTimeout: 5 * time.Second,
		EngineTimeout: 5 * time.Second,
	})
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps:  ProjectToolDeps{Projects: projSvc},
		GSCToolDeps:      GSCToolDeps{GSC: gscSvc},
		IndexNowToolDeps: IndexNowToolDeps{IndexNow: inSvc},
		Logger:           discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	return &gscToolsFixture{
		ctx: ctx, bundle: bundle, projects: projSvc, google: googleSvc, gsc: gscSvc, indexnow: inSvc,
		reg: reg, up: up, in: in,
	}
}

func (f *gscToolsFixture) newProject(t *testing.T, domainName string) uuid.UUID {
	t.Helper()
	in := projects.CreateProjectInput{Name: "GSC tools " + uuid.NewString()[:8]}
	if domainName != "" {
		in.Domain = &domainName
	}
	p, err := f.projects.Create(f.ctx, in)
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return p.ID
}

// connect seeds a gsc connection whose access token expires at expiresAt.
func (f *gscToolsFixture) connect(t *testing.T, pid uuid.UUID, expiresAt time.Time) google.Connection {
	t.Helper()
	access, err := config.EncryptSecretWithAAD(gscToolsMasterKey, "gsc-tools-access", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal access: %v", err)
	}
	refresh, err := config.EncryptSecretWithAAD(gscToolsMasterKey, "gsc-tools-refresh", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal refresh: %v", err)
	}
	email := gscToolsEmail
	conn, err := f.bundle.GoogleConnections.UpsertConnection(f.ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGSC, GoogleAccountID: gscToolsAccount,
		AccountEmail: &email, AccessTokenEnc: access, RefreshTokenEnc: refresh,
		TokenExpiresAt: expiresAt, GrantedScopes: "webmasters.readonly", Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return conn
}

func (f *gscToolsFixture) connectBound(t *testing.T, pid uuid.UUID, site string) {
	t.Helper()
	f.connect(t, pid, time.Now().Add(24*time.Hour))
	if _, err := f.bundle.GoogleConnections.BindGSCSite(f.ctx, pid, site, "siteOwner", time.Now()); err != nil {
		t.Fatalf("bind site: %v", err)
	}
}

func (f *gscToolsFixture) connection(t *testing.T, pid uuid.UUID) google.Connection {
	t.Helper()
	conn, err := f.bundle.GoogleConnections.GetConnection(f.ctx, google.ProviderGSC, pid)
	if err != nil {
		t.Fatalf("get connection: %v", err)
	}
	return conn
}

func gscToolsCtx() context.Context {
	return WithCaller(context.Background(), CallerInfo{Source: "mcp_http", BaseURL: gscToolsBaseURL + "/"})
}

func (f *gscToolsFixture) invoke(t *testing.T, ctx context.Context, tool string, args map[string]any) ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := f.reg.Invoke(ctx, tool, raw)
	if err != nil {
		t.Fatalf("Invoke(%s): %v", tool, err)
	}
	return out
}

// generic re-marshals v into plain JSON values for deep comparison.
func generic(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return out
}

func genericMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := generic(t, v).(map[string]any)
	if !ok {
		t.Fatalf("value %T is not a JSON object", v)
	}
	return m
}

var gscToolNames = []string{"list_search_console_sites", "set_search_console_site", "get_search_console_performance", "inspect_urls"}

func TestGSCTools_SliceRegistrationSchemasAndAnnotations(t *testing.T) {
	slice := GSCTools(GSCToolDeps{}, nil)
	if got := defNames(slice); !slices.Equal(got, gscToolNames) {
		t.Fatalf("GSCTools order = %v, want %v", got, gscToolNames)
	}
	if got := defNames(IndexNowTools(IndexNowToolDeps{}, nil)); !slices.Equal(got, []string{"submit_indexnow_urls"}) {
		t.Fatalf("IndexNowTools = %v, want [submit_indexnow_urls]", got)
	}

	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	gscDefs := reg.List(ListOptions{Groups: []string{"gsc"}, IncludeWidgets: true})
	if len(gscDefs) != 4 {
		t.Fatalf("gsc group has %d tools, want 4: %v", len(gscDefs), defNames(gscDefs))
	}
	inDefs := reg.List(ListOptions{Groups: []string{"indexnow"}, IncludeWidgets: true})
	if len(inDefs) != 1 {
		t.Fatalf("indexnow group has %d tools, want 1: %v", len(inDefs), defNames(inDefs))
	}

	type want struct {
		ann   ToolAnnotations
		write bool
		group string
	}
	wants := map[string]want{
		"list_search_console_sites":      {ann: ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true}, group: "gsc"},
		"set_search_console_site":        {ann: ToolAnnotations{IdempotentHint: true, OpenWorldHint: true}, write: true, group: "gsc"},
		"get_search_console_performance": {ann: ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true}, group: "gsc"},
		"inspect_urls":                   {ann: ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true}, group: "gsc"},
		"submit_indexnow_urls":           {ann: ToolAnnotations{OpenWorldHint: true}, write: true, group: "indexnow"},
	}
	for _, def := range append(gscDefs, inDefs...) {
		w, ok := wants[def.Name]
		if !ok {
			t.Errorf("unexpected tool %q", def.Name)
			continue
		}
		if def.Annotations == nil || *def.Annotations != w.ann {
			t.Errorf("%s: annotations = %+v, want %+v", def.Name, def.Annotations, w.ann)
		}
		if def.IsWrite != w.write || def.Group != w.group || !def.RequiresProjectID {
			t.Errorf("%s: IsWrite=%v Group=%q RequiresProjectID=%v, want %v %q true", def.Name, def.IsWrite, def.Group, def.RequiresProjectID, w.write, w.group)
		}
		wantSource := def.Name == "get_search_console_performance"
		if def.WidgetSource != wantSource || def.IsWidget {
			t.Errorf("%s: WidgetSource=%v IsWidget=%v, want %v/false", def.Name, def.WidgetSource, def.IsWidget, wantSource)
		}
		props, _ := schemaObject(t, def.OutputSchema)["properties"].(map[string]any)
		if _, has := props["resultId"]; has != wantSource {
			t.Errorf("%s: Apps output schema resultId present = %v, want %v", def.Name, has, wantSource)
		}
		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: %v", def.Name, err)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", def.Name)
		}
		in := schemaObject(t, def.InputSchema)
		if req, _ := in["required"].([]any); !slices.Contains(req, any("projectId")) {
			t.Errorf("%s: projectId is not required: %v", def.Name, in["required"])
		}
	}

	for _, def := range reg.List(ListOptions{Groups: []string{"gsc"}}) {
		if strings.Contains(string(def.OutputSchema), "resultId") {
			t.Errorf("%s: plain output schema has resultId: %s", def.Name, def.OutputSchema)
		}
	}
	if props, _ := schemaObject(t, findDef(t, gscDefs, "get_search_console_performance").OutputSchema)["properties"].(map[string]any); !reflect.DeepEqual(props["resultId"], map[string]any{"type": "string"}) {
		t.Errorf("get_search_console_performance Apps resultId = %v, want {type:string}", props["resultId"])
	}

	perf := schemaObject(t, findDef(t, gscDefs, "get_search_console_performance").InputSchema)
	props := perf["properties"].(map[string]any)
	rowLimit := props["rowLimit"].(map[string]any)
	if rowLimit["minimum"] != float64(1) || rowLimit["maximum"] != float64(1000) {
		t.Errorf("rowLimit bounds = %v..%v, want 1..1000", rowLimit["minimum"], rowLimit["maximum"])
	}
	dims := props["dimensions"].(map[string]any)
	if dims["minItems"] != float64(1) || dims["maxItems"] != float64(4) {
		t.Errorf("dimensions items = %v..%v, want 1..4", dims["minItems"], dims["maxItems"])
	}
	wantDims := []any{"query", "page", "country", "device", "date", "searchAppearance", "brandedClassification"}
	if got := dims["items"].(map[string]any)["enum"]; !reflect.DeepEqual(got, wantDims) {
		t.Errorf("dimensions enum = %v, want %v", got, wantDims)
	}
	if filters := props["filters"].(map[string]any); filters["maxItems"] != float64(5) {
		t.Errorf("filters maxItems = %v, want 5", filters["maxItems"])
	}
	for _, name := range []string{"projectId", "dimensions", "dateRange", "startDate", "endDate", "filters", "rowLimit", "startRow",
		"minPosition", "maxPosition", "minImpressions", "type", "dataState"} {
		if _, ok := props[name]; !ok {
			t.Errorf("get_search_console_performance input lacks %q", name)
		}
	}
	inspect := schemaObject(t, findDef(t, gscDefs, "inspect_urls").InputSchema)["properties"].(map[string]any)
	if lang := inspect["languageCode"].(map[string]any); lang["maxLength"] != float64(35) || !strings.Contains(lang["description"].(string), "BCP-47") {
		t.Errorf("languageCode schema = %v, want a BCP-47 string of at most 35 bytes", lang)
	}

	sam := reg.List(ListOptions{Groups: []string{"gsc", "indexnow"}, StripProjectID: true})
	for _, def := range sam {
		if strings.Contains(string(def.InputSchema), "projectId") {
			t.Errorf("%s: SAM input schema still mentions projectId", def.Name)
		}
	}

	assertSchemaAgreement(t, reg, "get_search_console_performance", []schemaCase{
		{Name: "minimal", Args: `{"projectId":"00000000-0000-4000-8000-000000000001"}`, Valid: true},
		{Name: "row limit 1", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","rowLimit":1}`, Valid: true},
		{Name: "row limit 1000", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","rowLimit":1000}`, Valid: true},
		{Name: "row limit 0", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","rowLimit":0}`, Valid: false},
		{Name: "row limit 1001", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","rowLimit":1001}`, Valid: false},
		{Name: "negative start row", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","startRow":-1}`, Valid: false},
		{Name: "empty dimensions", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","dimensions":[]}`, Valid: false},
		{Name: "five dimensions", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","dimensions":["query","page","country","device","date"]}`, Valid: false},
		{Name: "unknown dimension", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","dimensions":["keyword"]}`, Valid: false},
		{Name: "branded dimension", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","dimensions":["brandedClassification"]}`, Valid: true},
		{Name: "six filters", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","filters":[` +
			strings.TrimSuffix(strings.Repeat(`{"dimension":"page","operator":"contains","expression":"x"},`, 6), ",") + `]}`, Valid: false},
		{Name: "bad operator", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","filters":[{"dimension":"page","operator":"like","expression":"x"}]}`, Valid: false},
		{Name: "filter extra key", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","filters":[{"dimension":"page","operator":"contains","expression":"x","z":1}]}`, Valid: false},
		{Name: "bad type", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","type":"shopping"}`, Valid: false},
		{Name: "bad data state", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","dataState":"fresh"}`, Valid: false},
		{Name: "bad preset", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","dateRange":"last_2_days"}`, Valid: false},
		{Name: "bad date shape", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","startDate":"2026/11/01","endDate":"2026-11-02"}`, Valid: false},
		{Name: "min position 0", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","minPosition":0}`, Valid: false},
		{Name: "negative impressions", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","minImpressions":-1}`, Valid: false},
		{Name: "unknown key", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","site":"x"}`, Valid: false},
	})
	assertSchemaAgreement(t, reg, "inspect_urls", []schemaCase{
		{Name: "one url", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":["https://example.com/"]}`, Valid: true},
		{Name: "language", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":["https://example.com/"],"languageCode":"en-US"}`, Valid: true},
		{Name: "language colon", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":["https://example.com/"],"languageCode":"en:US"}`, Valid: false},
		{Name: "language too long", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":["https://example.com/"],"languageCode":"` + strings.Repeat("a", 36) + `"}`, Valid: false},
		{Name: "no urls", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":[]}`, Valid: false},
		{Name: "eleven urls", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":[` + strings.TrimSuffix(strings.Repeat(`"https://example.com/",`, 11), ",") + `]}`, Valid: false},
		{Name: "missing urls", Args: `{"projectId":"00000000-0000-4000-8000-000000000001"}`, Valid: false},
	})
	assertSchemaAgreement(t, reg, "set_search_console_site", []schemaCase{
		{Name: "site", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","siteUrl":"sc-domain:example.com"}`, Valid: true},
		{Name: "site and account", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","siteUrl":"sc-domain:example.com","gscAccountId":"123"}`, Valid: true},
		{Name: "empty site", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","siteUrl":""}`, Valid: false},
		{Name: "missing site", Args: `{"projectId":"00000000-0000-4000-8000-000000000001"}`, Valid: false},
	})
	assertSchemaAgreement(t, reg, "submit_indexnow_urls", []schemaCase{
		{Name: "one url", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":["https://example.com/a"]}`, Valid: true},
		{Name: "no urls", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":[]}`, Valid: false},
		{Name: "url too long", Args: `{"projectId":"00000000-0000-4000-8000-000000000001","urls":["https://example.com/` + strings.Repeat("a", 2048) + `"]}`, Valid: false},
	})
}

// wantPrompt asserts the D16 connection prompt: a non-error result whose
// structured content is exactly {ok:false, reason, connectionRequired:true, connectUrl}.
func wantPrompt(t *testing.T, label string, out ToolOutput, pid uuid.UUID, reason string) {
	t.Helper()
	if out.IsError {
		t.Fatalf("%s: IsError = true (%q), want a non-error connection prompt", label, out.Text)
	}
	want := map[string]any{
		"ok":                 false,
		"reason":             reason,
		"connectionRequired": true,
		"connectUrl":         gscToolsBaseURL + "/projects/" + pid.String() + "/integrations",
	}
	if got := genericMap(t, out.StructuredContent); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: structured = %v, want %v", label, got, want)
	}
	if !strings.Contains(out.Text, want["connectUrl"].(string)) {
		t.Fatalf("%s: text %q does not name the connect URL", label, out.Text)
	}
}

func TestGSCTools_ConnectionStatesAreNonErrorAndSchemasOmitProjectID(t *testing.T) {
	f := newGSCToolsFixture(t, "gsc-tools-client")
	ctx := gscToolsCtx()

	for _, def := range f.reg.List(ListOptions{Groups: []string{"gsc", "indexnow"}, IncludeWidgets: true}) {
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", def.Name)
		}
	}

	argsFor := func(pid uuid.UUID) map[string]map[string]any {
		p := pid.String()
		return map[string]map[string]any{
			"list_search_console_sites":      {"projectId": p},
			"set_search_console_site":        {"projectId": p, "siteUrl": gscToolsSite},
			"get_search_console_performance": {"projectId": p},
			"inspect_urls":                   {"projectId": p, "urls": []string{"https://example.com/a"}},
		}
	}

	t.Run("not_connected", func(t *testing.T) {
		pid := f.newProject(t, "")
		for _, name := range gscToolNames {
			wantPrompt(t, name, f.invoke(t, ctx, name, argsFor(pid)[name]), pid, "not_connected")
		}
	})

	t.Run("property_not_selected", func(t *testing.T) {
		pid := f.newProject(t, "")
		f.connect(t, pid, time.Now().Add(24*time.Hour))
		args := argsFor(pid)
		for _, name := range []string{"get_search_console_performance", "inspect_urls"} {
			wantPrompt(t, name, f.invoke(t, ctx, name, args[name]), pid, "property_not_selected")
		}
		out := f.invoke(t, ctx, "list_search_console_sites", args["list_search_console_sites"])
		sc := genericMap(t, out.StructuredContent)
		if out.IsError || sc["ok"] != true || sc["selectedSiteUrl"] != nil {
			t.Fatalf("list without a bound site = %v (%q), want ok with selectedSiteUrl null", sc, out.Text)
		}
	})

	upstreamCases := []struct {
		reason string
		site   string
		status int
		body   string
	}{
		{"requires_reconnect", "https://reconnect.example.com/", http.StatusUnauthorized, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`},
		{"api_disabled", "https://disabled.example.com/", http.StatusForbidden, `{"error":{"code":403,"message":"Search Console API has not been used in project 1 before or it is disabled.","status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`},
		{"site_inaccessible", "https://inaccessible.example.com/", http.StatusForbidden, `{"error":{"code":403,"message":"User does not have sufficient permission for site.","status":"PERMISSION_DENIED"}}`},
	}
	f.up.setAnalytics(func(path string, body map[string]any) (int, string) {
		for _, c := range upstreamCases {
			if strings.Contains(path, strings.TrimSuffix(strings.TrimPrefix(c.site, "https://"), "/")) {
				return c.status, c.body
			}
		}
		return http.StatusOK, gscRowsBody(body, 3)
	})
	for _, c := range upstreamCases {
		t.Run(c.reason, func(t *testing.T) {
			pid := f.newProject(t, "")
			f.connectBound(t, pid, c.site)
			out := f.invoke(t, ctx, "get_search_console_performance", map[string]any{"projectId": pid.String()})
			wantPrompt(t, c.reason, out, pid, c.reason)
		})
	}

	t.Run("auth_config_missing", func(t *testing.T) {
		g := newGSCToolsFixture(t, "")
		pid := g.newProject(t, "")
		g.connect(t, pid, time.Now().Add(-time.Hour))
		if _, err := g.bundle.GoogleConnections.BindGSCSite(g.ctx, pid, gscToolsSite, "siteOwner", time.Now()); err != nil {
			t.Fatalf("bind: %v", err)
		}
		out := g.invoke(t, ctx, "get_search_console_performance", map[string]any{"projectId": pid.String()})
		wantPrompt(t, "auth_config_missing", out, pid, "auth_config_missing")
	})

	t.Run("half date range is an error", func(t *testing.T) {
		pid := f.newProject(t, "")
		f.connectBound(t, pid, gscToolsSite)
		_, before := f.up.counts()
		for _, args := range []map[string]any{
			{"projectId": pid.String(), "startDate": "2026-11-01"},
			{"projectId": pid.String(), "endDate": "2026-11-01"},
		} {
			out := f.invoke(t, ctx, "get_search_console_performance", args)
			if code := errorCode(t, out); code != "validation_error" {
				t.Fatalf("half date range code = %q, want validation_error (%q)", code, out.Text)
			}
		}
		if _, after := f.up.counts(); after != before {
			t.Fatalf("half date range sent %d upstream queries, want 0", after-before)
		}
	})
}

func TestGSCTools_PerformanceRoundingPaginationAndInspection(t *testing.T) {
	f := newGSCToolsFixture(t, "gsc-tools-client")
	ctx := gscToolsCtx()
	pid := f.newProject(t, "example.com")
	f.connectBound(t, pid, gscToolsSite)

	t.Run("plain page fetches rowLimit+1 and rounds metrics", func(t *testing.T) {
		out := f.invoke(t, ctx, "get_search_console_performance", map[string]any{
			"projectId": pid.String(), "dimensions": []string{"query", "page"}, "rowLimit": 2, "dateRange": "last_7_days",
		})
		if out.IsError {
			t.Fatalf("performance IsError: %q", out.Text)
		}
		if sent := f.up.lastAnalytics(t); sent["rowLimit"] != float64(3) || sent["startRow"] != float64(0) {
			t.Fatalf("upstream rowLimit/startRow = %v/%v, want 3/0", sent["rowLimit"], sent["startRow"])
		}
		sc := genericMap(t, out.StructuredContent)
		for _, key := range []string{"ok", "siteUrl", "startDate", "endDate", "dimensions", "rowCount", "rows", "hasMore", "nextStartRow"} {
			if _, ok := sc[key]; !ok {
				t.Fatalf("structured lacks %q: %v", key, sc)
			}
		}
		if sc["ok"] != true || sc["siteUrl"] != gscToolsSite || sc["rowCount"] != float64(2) || sc["hasMore"] != true || sc["nextStartRow"] != float64(2) {
			t.Fatalf("structured = %v, want ok, site, 2 rows, hasMore, nextStartRow 2", sc)
		}
		if !reflect.DeepEqual(sc["dimensions"], []any{"query", "page"}) {
			t.Fatalf("dimensions = %v", sc["dimensions"])
		}
		row := sc["rows"].([]any)[0].(map[string]any)
		want := map[string]any{"query": "query 0", "page": "page 0", "clicks": float64(10), "impressions": float64(1000), "ctr": 0.1235, "position": 3.1}
		if !reflect.DeepEqual(row, want) {
			t.Fatalf("row = %v, want flat %v", row, want)
		}
		for key := range sc {
			if strings.Contains(strings.ToLower(key), "_") {
				t.Fatalf("structured key %q is not camelCase", key)
			}
		}
	})

	t.Run("metric filters paginate in Google row space", func(t *testing.T) {
		f.up.setAnalytics(func(_ string, body map[string]any) (int, string) {
			impressions := []int{50, 150, 20, 200, 300}
			rows := make([]map[string]any, 0, len(impressions))
			for i, imp := range impressions {
				rows = append(rows, map[string]any{"keys": []string{fmt.Sprintf("q%d", i)}, "clicks": 1, "impressions": imp, "ctr": 0.5, "position": 12.04})
			}
			raw, _ := json.Marshal(map[string]any{"rows": rows})
			return http.StatusOK, string(raw)
		})
		defer f.up.setAnalytics(nil)
		out := f.invoke(t, ctx, "get_search_console_performance", map[string]any{
			"projectId": pid.String(), "rowLimit": 2, "startRow": 10, "minImpressions": 100,
		})
		if out.IsError {
			t.Fatalf("performance IsError: %q", out.Text)
		}
		if sent := f.up.lastAnalytics(t); sent["rowLimit"] != float64(1000) || sent["startRow"] != float64(10) {
			t.Fatalf("upstream rowLimit/startRow = %v/%v, want 1000/10", sent["rowLimit"], sent["startRow"])
		}
		sc := genericMap(t, out.StructuredContent)
		rows := sc["rows"].([]any)
		if len(rows) != 2 || rows[0].(map[string]any)["query"] != "q1" || rows[1].(map[string]any)["query"] != "q3" {
			t.Fatalf("rows = %v, want q1 and q3", rows)
		}
		if sc["hasMore"] != true || sc["nextStartRow"] != float64(14) {
			t.Fatalf("hasMore/nextStartRow = %v/%v, want true/14 (startRow + index of last returned + 1)", sc["hasMore"], sc["nextStartRow"])
		}
		if pos := rows[0].(map[string]any)["position"]; pos != 12.0 {
			t.Fatalf("position = %v, want 12", pos)
		}
	})

	t.Run("explicit rowLimit 0 is rejected", func(t *testing.T) {
		out := f.invoke(t, ctx, "get_search_console_performance", map[string]any{"projectId": pid.String(), "rowLimit": 0})
		if code := errorCode(t, out); code != "input_validation" {
			t.Fatalf("rowLimit 0 code = %q, want input_validation", code)
		}
	})

	t.Run("sites list and bind", func(t *testing.T) {
		out := f.invoke(t, ctx, "list_search_console_sites", map[string]any{"projectId": pid.String()})
		if out.IsError {
			t.Fatalf("list IsError: %q", out.Text)
		}
		want := map[string]any{
			"ok": true,
			"sites": []any{
				map[string]any{"siteUrl": gscToolsSite, "permissionLevel": "siteOwner", "isSelected": true},
				map[string]any{"siteUrl": gscToolsUnverified, "permissionLevel": "siteUnverifiedUser", "isSelected": false},
			},
			"selectedSiteUrl": gscToolsSite,
			"connectUrl":      gscToolsBaseURL + "/projects/" + pid.String() + "/integrations",
		}
		if got := genericMap(t, out.StructuredContent); !reflect.DeepEqual(got, want) {
			t.Fatalf("list = %v, want %v", got, want)
		}

		before := f.connection(t, pid)
		sitesBefore, _ := f.up.counts()
		mismatch := f.invoke(t, ctx, "set_search_console_site", map[string]any{
			"projectId": pid.String(), "siteUrl": gscToolsSite, "gscAccountId": "another-account",
		})
		if code := errorCode(t, mismatch); code != "validation_error" {
			t.Fatalf("mismatched account code = %q, want validation_error", code)
		}
		if sitesAfter, _ := f.up.counts(); sitesAfter != sitesBefore {
			t.Fatalf("mismatched account fetched the site list %d times, want 0", sitesAfter-sitesBefore)
		}
		if after := f.connection(t, pid); !after.UpdatedAt.Equal(before.UpdatedAt) || *after.SiteURL != *before.SiteURL {
			t.Fatalf("mismatched account mutated the connection: %v -> %v", before.UpdatedAt, after.UpdatedAt)
		}

		bound := f.invoke(t, ctx, "set_search_console_site", map[string]any{
			"projectId": pid.String(), "siteUrl": gscToolsSite, "gscAccountId": gscToolsAccount,
		})
		wantBound := map[string]any{"ok": true, "siteUrl": gscToolsSite, "permissionLevel": "siteOwner", "accountEmail": gscToolsEmail}
		if got := genericMap(t, bound.StructuredContent); bound.IsError || !reflect.DeepEqual(got, wantBound) {
			t.Fatalf("bind = %v (%q), want %v", got, bound.Text, wantBound)
		}
		if code := errorCode(t, f.invoke(t, ctx, "set_search_console_site", map[string]any{"projectId": pid.String(), "siteUrl": gscToolsUnverified})); code != "forbidden" {
			t.Fatalf("unverified bind code = %q, want forbidden", code)
		}
		if code := errorCode(t, f.invoke(t, ctx, "set_search_console_site", map[string]any{"projectId": pid.String(), "siteUrl": "https://unlisted.example.com/"})); code != "not_found" {
			t.Fatalf("unlisted bind code = %q, want not_found", code)
		}
	})

	t.Run("inspection isolates per-URL errors inline", func(t *testing.T) {
		out := f.invoke(t, ctx, "inspect_urls", map[string]any{
			"projectId": pid.String(),
			"urls":      []string{"https://example.com/ok", "https://example.com/forbidden", "https://example.com/scope"},
		})
		if out.IsError {
			t.Fatalf("inspect IsError: %q", out.Text)
		}
		sc := genericMap(t, out.StructuredContent)
		if sc["ok"] != true || sc["siteUrl"] != gscToolsSite {
			t.Fatalf("inspect = %v", sc)
		}
		results := sc["results"].([]any)
		if len(results) != 3 {
			t.Fatalf("results = %v, want 3", results)
		}
		first := results[0].(map[string]any)
		if first["url"] != "https://example.com/ok" || first["error"] != nil || first["result"].(map[string]any)["verdict"] != "PASS" {
			t.Fatalf("first result = %v", first)
		}
		for i, wantCode := range map[int]string{1: "site_inaccessible", 2: "requires_reconnect"} {
			item := results[i].(map[string]any)
			itemErr, _ := item["error"].(map[string]any)
			if item["result"] != nil || itemErr == nil || itemErr["code"] != wantCode || itemErr["httpStatus"] != float64(403) {
				t.Fatalf("result %d = %v, want inline %s with httpStatus 403", i, item, wantCode)
			}
		}
		if conn := f.connection(t, pid); conn.AuthStatus != google.AuthStatusActive {
			t.Fatalf("auth_status = %q after isolated per-URL errors, want active", conn.AuthStatus)
		}
		if code := errorCode(t, f.invoke(t, ctx, "inspect_urls", map[string]any{
			"projectId": pid.String(), "urls": []string{"https://example.com/"}, "languageCode": "en:US",
		})); code != "input_validation" {
			t.Fatalf("languageCode with a colon code = %q, want input_validation", code)
		}
	})
}

func TestGSCTools_UnknownProjectNotFound(t *testing.T) {
	f := newGSCToolsFixture(t, "gsc-tools-client")
	ctx := gscToolsCtx()
	unknown := uuid.NewString()
	for name, args := range map[string]map[string]any{
		"list_search_console_sites":      {"projectId": unknown},
		"set_search_console_site":        {"projectId": unknown, "siteUrl": gscToolsSite},
		"get_search_console_performance": {"projectId": unknown},
		"inspect_urls":                   {"projectId": unknown, "urls": []string{"https://example.com/"}},
		"submit_indexnow_urls":           {"projectId": unknown, "urls": []string{"https://example.com/"}},
	} {
		if code := errorCode(t, f.invoke(t, ctx, name, args)); code != "not_found" {
			t.Errorf("%s: unknown project code = %q, want not_found", name, code)
		}
	}
	if sites, analytics := f.up.counts(); sites+analytics != 0 {
		t.Fatalf("unknown project reached Search Console %d times, want 0", sites+analytics)
	}
	if n := f.in.engineCalls.Load(); n != 0 {
		t.Fatalf("unknown project reached IndexNow %d times, want 0", n)
	}
}

func TestSearchConsoleStructuredContent_NotConnectedAndRows(t *testing.T) {
	const connectURL = "http://127.0.0.1:7810/projects/p/integrations"
	got := generic(t, SearchConsoleStructuredContent(gsc.PerformanceResult{}, connectURL))
	want := map[string]any{"ok": false, "reason": "not_connected", "connectionRequired": true, "connectUrl": connectURL}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("not connected = %v, want %v", got, want)
	}
	got = generic(t, SearchConsoleStructuredContent(gsc.PerformanceResult{}, ""))
	delete(want, "connectUrl")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("not connected without a URL = %v, want %v", got, want)
	}

	pos := 7.25
	next := 25
	res := gsc.PerformanceResult{
		SiteURL:    gscToolsSite,
		StartDate:  "2026-11-02",
		EndDate:    "2026-11-29",
		Dimensions: []string{"query"},
		RowCount:   2,
		Rows: []gsc.PerformanceRow{
			{Dimensions: map[string]string{"query": "b2b crm"}, Clicks: 4, Impressions: 90, CTR: 0.0444444, Position: &pos},
			{Dimensions: map[string]string{"query": "crm api"}, Clicks: 0, Impressions: 3, CTR: 0},
		},
		HasMore:      true,
		NextStartRow: &next,
		Cached:       true,
	}
	got = generic(t, SearchConsoleStructuredContent(res, connectURL))
	want = map[string]any{
		"ok":         true,
		"siteUrl":    gscToolsSite,
		"startDate":  "2026-11-02",
		"endDate":    "2026-11-29",
		"dimensions": []any{"query"},
		"rowCount":   float64(2),
		"rows": []any{
			map[string]any{"query": "b2b crm", "clicks": float64(4), "impressions": float64(90), "ctr": 0.0444, "position": 7.3},
			map[string]any{"query": "crm api", "clicks": float64(0), "impressions": float64(3), "ctr": float64(0), "position": nil},
		},
		"hasMore":      true,
		"nextStartRow": float64(25),
	}
	if !reflect.DeepEqual(got, want) {
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(want)
		t.Fatalf("rows shape = %s\nwant %s", gj, wj)
	}
	res.HasMore, res.NextStartRow, res.Rows, res.RowCount = false, nil, nil, 0
	got = generic(t, SearchConsoleStructuredContent(res, connectURL))
	if m := got.(map[string]any); m["nextStartRow"] != nil || !reflect.DeepEqual(m["rows"], []any{}) {
		t.Fatalf("empty page = %v, want rows [] and nextStartRow null", m)
	}
}

// gscParityScenario calls all five Group 7 and Group 10 tools over one session
// and returns their structured content and error flags.
func gscParityScenario(t *testing.T, label string, cs *mcp.ClientSession, pid string) []any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("%s: tools/list: %v", label, err)
	}
	listed := map[string]bool{}
	for _, tool := range list.Tools {
		listed[tool.Name] = true
	}
	calls := []struct {
		name string
		args map[string]any
	}{
		{"list_search_console_sites", map[string]any{"projectId": pid}},
		{"set_search_console_site", map[string]any{"projectId": pid, "siteUrl": gscToolsSite, "gscAccountId": gscToolsAccount}},
		{"get_search_console_performance", map[string]any{"projectId": pid, "dimensions": []string{"query"}, "rowLimit": 2}},
		{"inspect_urls", map[string]any{"projectId": pid, "urls": []string{"https://example.com/ok", "https://example.com/forbidden"}, "languageCode": "en-US"}},
		{"submit_indexnow_urls", map[string]any{"projectId": pid, "urls": []string{"https://example.com/a", "https://www.example.com/b", "https://other.example.org/c"}}},
	}
	out := make([]any, 0, len(calls))
	for _, c := range calls {
		if !listed[c.name] {
			t.Fatalf("%s: tools/list lacks %s", label, c.name)
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: c.name, Arguments: c.args})
		if err != nil {
			t.Fatalf("%s: CallTool(%s): %v", label, c.name, err)
		}
		if res.IsError {
			t.Fatalf("%s: CallTool(%s) IsError: %v", label, c.name, res.StructuredContent)
		}
		out = append(out, map[string]any{"tool": c.name, "structured": generic(t, res.StructuredContent)})
	}
	return out
}

type gscNopWriteCloser struct{ io.Writer }

func (gscNopWriteCloser) Close() error { return nil }

func TestGSCAndIndexNowTools_StdioAndHTTPTransportParity(t *testing.T) {
	f := newGSCToolsFixture(t, "gsc-tools-client", "www.example.com")
	pid := f.newProject(t, "example.com")
	f.connectBound(t, pid, gscToolsSite)
	// Create the key up front so every transport sees key_created false.
	if _, err := f.indexnow.EnsureKey(f.ctx, pid); err != nil {
		t.Fatalf("EnsureKey: %v", err)
	}
	clientInfo := &mcp.Implementation{Name: "gsc-parity-client", Version: "1"}
	newServer := func(source string) *mcp.Server {
		return NewServer(f.reg, ServerOptions{Version: "0.7.0-parity", Source: source, BaseURL: gscToolsBaseURL, Logger: discardLogger()})
	}
	runs := map[string][]any{}

	runs["inmem"] = gscParityScenario(t, "inmem", connectInMemory(t, newServer(SourceStdio), mcp.NewClient(clientInfo, nil)), pid.String())

	{
		srv := newServer(SourceStdio)
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return srv.Run(context.Background(), &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: gscNopWriteCloser{stdout}})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			stdio.CloseStdin()
			cancel()
			t.Fatalf("stdio connect: %v", err)
		}
		runs["stdio"] = gscParityScenario(t, "stdio", cs, pid.String())
		stdio.CloseStdin()
		if err := stdio.Wait(10 * time.Second); err != nil {
			cancel()
			t.Fatalf("stdio wait: %v", err)
		}
		_ = cs.Close()
		cancel()
	}

	{
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newServer(SourceHTTP) },
			&mcp.StreamableHTTPOptions{JSONResponse: true, Logger: discardLogger()})
		mux := http.NewServeMux()
		mux.Handle("/mcp", handler)
		ts := httptest.NewServer(mux)
		defer ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: ts.Client()}, nil)
		if err != nil {
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		runs["http"] = gscParityScenario(t, "http", cs, pid.String())
		_ = cs.Close()
	}

	want := runs["inmem"]
	submit := want[4].(map[string]any)["structured"].(map[string]any)
	if submit["keyCreated"] != false || !gscToolsHexKey.MatchString(submit["key"].(string)) {
		t.Fatalf("submit = %v, want an existing 32-hex key", submit)
	}
	for _, label := range []string{"stdio", "http"} {
		if !reflect.DeepEqual(want, runs[label]) {
			w, _ := json.MarshalIndent(want, "", "  ")
			g, _ := json.MarshalIndent(runs[label], "", "  ")
			t.Fatalf("structured content differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
	}
}
