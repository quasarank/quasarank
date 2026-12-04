package embeds_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

var tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

var (
	projectA = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	projectB = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
)

type serviceHarness struct {
	svc      *embeds.Service
	repo     *fakeRepo
	data     *fakeData
	resolver *fakeResolver
	clock    *fakeclock.Clock
}

func newServiceHarness(t *testing.T) *serviceHarness {
	t.Helper()
	h := &serviceHarness{
		repo: newFakeRepo(),
		data: &fakeData{},
		resolver: &fakeResolver{snapshots: map[string]map[string]any{
			projectA.String() + "/res-1": {"query": "crm software", "results": []any{map[string]any{"rank": 1.0}}},
			projectB.String() + "/res-b": {"query": "other", "results": []any{}},
		}},
		clock: fakeclock.New(fixedStart),
	}
	h.svc = embeds.NewService(embeds.ServiceDeps{
		Repo:      h.repo,
		Projects:  &fakeProjects{active: map[uuid.UUID]bool{projectA: true, projectB: true}},
		Data:      h.data,
		Snapshots: h.resolver,
		Limiter:   embeds.NewRateLimiter(embeds.DefaultRateLimit, embeds.DefaultRateWindow, h.clock.Now),
		Now:       h.clock.Now,
		Rand:      &seqReader{},
	})
	return h
}

func (h *serviceHarness) mustCreate(t *testing.T, in embeds.CreateInput) embeds.CreateResult {
	t.Helper()
	res, err := h.svc.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("Create(%+v): %v", in, err)
	}
	return res
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

func TestEmbedService_CreateListRevokeAndTokenStorage(t *testing.T) {
	ctx := context.Background()
	h := newServiceHarness(t)
	tracker := uuid.MustParse("cccccccc-cccc-4ccc-8ccc-cccccccccccc")

	res := h.mustCreate(t, embeds.CreateInput{
		ProjectID:  projectA,
		WidgetType: embeds.WidgetRankOverview,
		Title:      "  Client Rank Overview  ",
		Config:     map[string]any{"tracker_id": tracker.String(), "device": "mobile"},
	})
	if !tokenShape.MatchString(res.Token) {
		t.Fatalf("token %q does not match %s", res.Token, tokenShape)
	}
	if res.EmbedURL != "/e/"+res.Token {
		t.Fatalf("EmbedURL = %q, want /e/<token>", res.EmbedURL)
	}
	if len(h.repo.insertHashes) != 1 || h.repo.insertHashes[0] != sha256Hex(res.Token) {
		t.Fatalf("repo hashes = %v, want only the hex SHA-256 of the token", h.repo.insertHashes)
	}
	v := res.Embed
	if v.ProjectID != projectA || v.WidgetType != embeds.WidgetRankOverview || v.Title != "Client Rank Overview" ||
		v.Status != "active" || v.RevokedAt != nil || !v.CreatedAt.Equal(fixedStart) || v.ID == uuid.Nil {
		t.Fatalf("created view = %+v", v)
	}
	if !reflect.DeepEqual(v.Config, map[string]any{"tracker_id": tracker.String(), "device": "mobile"}) {
		t.Fatalf("created config = %#v", v.Config)
	}
	viewJSON := mustJSON(t, v)
	for _, key := range []string{`"id"`, `"project_id"`, `"widget_type"`, `"title"`, `"config_json"`, `"status"`, `"revoked_at"`, `"created_at"`} {
		if !strings.Contains(viewJSON, key) {
			t.Fatalf("view JSON missing %s: %s", key, viewJSON)
		}
	}
	resultJSON := mustJSON(t, res)
	for _, key := range []string{`"embed"`, `"token"`, `"embed_url"`} {
		if !strings.Contains(resultJSON, key) {
			t.Fatalf("create result JSON missing %s: %s", key, resultJSON)
		}
	}

	// Validation failures never reach the repository.
	bigSnapshot := map[string]any{"results": []any{strings.Repeat("x", embeds.MaxConfigJSONBytes)}}
	for name, in := range map[string]embeds.CreateInput{
		"non-allowlisted key": {ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: "T", Config: map[string]any{"project_id": projectB.String()}},
		"cross-widget key":    {ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: "T", Config: map[string]any{"snapshot_key": "res-1"}},
		"config over cap":     {ProjectID: projectA, WidgetType: embeds.WidgetSerpResults, Title: "T", Config: map[string]any{"snapshot": bigSnapshot}},
		"121-rune title":      {ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: strings.Repeat("e", 121)},
		"blank title":         {ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: "   "},
		"resolver miss":       {ProjectID: projectA, WidgetType: embeds.WidgetSerpResults, Title: "T", Config: map[string]any{"snapshot_key": "missing"}},
		"other project key":   {ProjectID: projectA, WidgetType: embeds.WidgetSerpResults, Title: "T", Config: map[string]any{"snapshot_key": "res-b"}},
		"bad widget type":     {ProjectID: projectA, WidgetType: embeds.WidgetType("map_tiles"), Title: "T"},
		"bad tracker id":      {ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: "T", Config: map[string]any{"tracker_id": "nope"}},
		"bad device":          {ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: "T", Config: map[string]any{"device": "tablet"}},
		"bad date range":      {ProjectID: projectA, WidgetType: embeds.WidgetSearchConsole, Title: "T", Config: map[string]any{"date_range": "last_99_days"}},
		"snapshot not object": {ProjectID: projectA, WidgetType: embeds.WidgetSerpResults, Title: "T", Config: map[string]any{"snapshot": "x"}},
	} {
		if _, err := h.svc.Create(ctx, in); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s: Create err = %v, want ErrValidation", name, err)
		}
	}
	if len(h.repo.insertHashes) != 1 {
		t.Fatalf("invalid creates reached the repo: %d inserts", len(h.repo.insertHashes))
	}
	if _, err := h.svc.Create(ctx, embeds.CreateInput{ProjectID: uuid.New(), WidgetType: embeds.WidgetRankOverview, Title: "T"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown project: Create err = %v, want ErrNotFound", err)
	}

	// 120 multibyte runes is exactly at the cap.
	h.mustCreate(t, embeds.CreateInput{ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: strings.Repeat("\u00e9", 120)})

	// A resolver hit freezes the snapshot into the config.
	serp := h.mustCreate(t, embeds.CreateInput{
		ProjectID:  projectA,
		WidgetType: embeds.WidgetSerpResults,
		Title:      "Frozen SERP",
		Config:     map[string]any{"snapshot_key": "res-1"},
	})
	if got := h.resolver.calls[len(h.resolver.calls)-1]; got != projectA.String()+"/res-1" {
		t.Fatalf("resolver called with %q, want the embed project", got)
	}
	wantCfg := map[string]any{
		"snapshot_key": "res-1",
		"snapshot":     map[string]any{"query": "crm software", "results": []any{map[string]any{"rank": 1.0}}},
	}
	if !reflect.DeepEqual(serp.Embed.Config, wantCfg) {
		t.Fatalf("frozen config = %#v, want %#v", serp.Embed.Config, wantCfg)
	}

	// Revoke keeps the first revoked_at.
	h.clock.Advance(time.Hour)
	first, err := h.svc.Revoke(ctx, projectA, res.Embed.ID)
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if first.Status != "revoked" || first.RevokedAt == nil || !first.RevokedAt.Equal(fixedStart.Add(time.Hour)) {
		t.Fatalf("first revoke = %+v", first)
	}
	h.clock.Advance(time.Hour)
	second, err := h.svc.Revoke(ctx, projectA, res.Embed.ID)
	if err != nil {
		t.Fatalf("second Revoke: %v", err)
	}
	if second.RevokedAt == nil || !second.RevokedAt.Equal(*first.RevokedAt) {
		t.Fatalf("second revoke revoked_at = %v, want the first %v", second.RevokedAt, first.RevokedAt)
	}
	if _, err := h.svc.Revoke(ctx, projectB, res.Embed.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project Revoke err = %v, want ErrNotFound", err)
	}

	active, err := h.svc.List(ctx, projectA, false)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	all, err := h.svc.List(ctx, projectA, true)
	if err != nil {
		t.Fatalf("List(includeRevoked): %v", err)
	}
	if len(active) != 2 || len(all) != 3 {
		t.Fatalf("List = %d active, %d all; want 2 and 3", len(active), len(all))
	}
	for _, view := range active {
		if view.Status != "active" {
			t.Fatalf("active list holds %+v", view)
		}
	}
	listJSON := mustJSON(t, all)
	if strings.Contains(listJSON, res.Token) || strings.Contains(listJSON, serp.Token) || strings.Contains(viewJSON, res.Token) {
		t.Fatal("a view leaks a raw token")
	}
	if strings.Contains(listJSON, sha256Hex(res.Token)) {
		t.Fatal("a view leaks a token hash")
	}
}

func TestEmbedService_ResolveActiveTokenShapeGate(t *testing.T) {
	ctx := context.Background()
	h := newServiceHarness(t)
	res := h.mustCreate(t, embeds.CreateInput{ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Title: "Rank"})

	valid32 := strings.Repeat("A", 32)
	for _, raw := range []string{
		"", "abc", valid32[:31], valid32 + "A", strings.Repeat("A", 31) + "+",
		strings.Repeat("A", 31) + "=", strings.Repeat("A", 31) + "/", strings.Repeat("A", 31) + " ",
		" " + valid32[:31], "../../" + valid32[:26], strings.Repeat("\u00e9", 16),
	} {
		_, _, err := h.svc.ResolveActiveToken(ctx, raw)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("ResolveActiveToken(%q) err = %v, want ErrNotFound", raw, err)
		}
	}
	if h.repo.getCalls != 0 {
		t.Fatalf("malformed tokens made %d repo calls, want 0", h.repo.getCalls)
	}

	e, hash, err := h.svc.ResolveActiveToken(ctx, res.Token)
	if err != nil {
		t.Fatalf("ResolveActiveToken(valid): %v", err)
	}
	if e.ID != res.Embed.ID || hash != sha256Hex(res.Token) {
		t.Fatalf("resolved %s / %s", e.ID, hash)
	}

	unknown := strings.Repeat("Z", 32)
	_, _, errUnknown := h.svc.ResolveActiveToken(ctx, unknown)
	if !errors.Is(errUnknown, domain.ErrNotFound) {
		t.Fatalf("unknown token err = %v, want ErrNotFound", errUnknown)
	}
	h.repo.archived[projectA] = true
	_, _, errArchived := h.svc.ResolveActiveToken(ctx, res.Token)
	h.repo.archived[projectA] = false
	if _, err := h.svc.Revoke(ctx, projectA, res.Embed.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	_, _, errRevoked := h.svc.ResolveActiveToken(ctx, res.Token)
	_, _, errMalformed := h.svc.ResolveActiveToken(ctx, "abc")
	for name, err := range map[string]error{"archived": errArchived, "revoked": errRevoked} {
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("%s token err = %v, want ErrNotFound", name, err)
		}
	}
	msgs := map[string]bool{}
	for _, err := range []error{errUnknown, errArchived, errRevoked, errMalformed} {
		msgs[err.Error()] = true
		if strings.Contains(err.Error(), res.Token) || strings.Contains(err.Error(), unknown) {
			t.Fatalf("error %q leaks a raw token", err)
		}
	}
	if len(msgs) != 1 {
		t.Fatalf("not-found errors differ: %v", msgs)
	}

	// AllowData keys the limiter by the token hash.
	for i := 0; i < embeds.DefaultRateLimit; i++ {
		if !h.svc.AllowData(hash) {
			t.Fatalf("AllowData %d denied", i+1)
		}
	}
	if h.svc.AllowData(hash) {
		t.Fatal("AllowData over budget allowed")
	}
	if !h.svc.AllowData(sha256Hex("other")) {
		t.Fatal("AllowData for another token denied")
	}
}

func TestEmbedService_DispatchPinsProjectAndParsesGSCQuery(t *testing.T) {
	ctx := context.Background()
	h := newServiceHarness(t)
	gscEmbed := embeds.Embed{ID: uuid.New(), ProjectID: projectA, WidgetType: embeds.WidgetSearchConsole, Title: "GSC", Config: map[string]any{}}

	webQuery := "project_id=" + projectB.String() +
		"&date_range=last_16_months&start_date=2025-09-01&end_date=2025-12-31&dimensions=query,page&type=web" +
		"&minPosition=5&maxPosition=20&minImpressions=50&page=https%3A%2F%2Facme.io%2Fa" +
		"&brandedClassification=non_branded&startRow=200&limit=500"
	q, err := url.ParseQuery(webQuery)
	if err != nil {
		t.Fatalf("ParseQuery: %v", err)
	}
	out, err := h.svc.ReadOnlyDispatch(ctx, gscEmbed, "", q)
	if err != nil {
		t.Fatalf("ReadOnlyDispatch: %v", err)
	}
	if !reflect.DeepEqual(out, embeds.SearchConsoleSnapshot{"source": "gsc"}) {
		t.Fatalf("dispatch result = %#v", out)
	}
	if len(h.data.gsc) != 1 || h.data.gsc[0].projectID != projectA {
		t.Fatalf("GSC reads = %+v, want one read pinned to the embed project", h.data.gsc)
	}
	minPos, maxPos, minImp := 5.0, 20.0, int64(50)
	wantWeb := embeds.SearchConsoleQuery{
		DateRange:             "last_16_months",
		StartDate:             "2025-09-01",
		EndDate:               "2025-12-31",
		Dimensions:            []string{"query", "page"},
		Type:                  "web",
		MinPosition:           &minPos,
		MaxPosition:           &maxPos,
		MinImpressions:        &minImp,
		Page:                  "https://acme.io/a",
		BrandedClassification: "non_branded",
		StartRow:              200,
		Limit:                 200,
	}
	if got := h.data.gsc[0].q; !reflect.DeepEqual(got, wantWeb) {
		t.Fatalf("web query = %+v, want %+v", got, wantWeb)
	}

	// m15: discover carries no query dimension and no brandedClassification.
	discover, err := embeds.ParseSearchConsoleQuery(url.Values{
		"type": {"discover"}, "dimensions": {"page,country"}, "date_range": {"last_3_months"}, "limit": {"20"},
	}, nil)
	if err != nil {
		t.Fatalf("discover query: %v", err)
	}
	wantDiscover := embeds.SearchConsoleQuery{
		DateRange:             "last_3_months",
		Dimensions:            []string{"page", "country"},
		Type:                  "discover",
		BrandedClassification: "all",
		Limit:                 20,
	}
	if !reflect.DeepEqual(discover, wantDiscover) {
		t.Fatalf("discover query = %+v, want %+v", discover, wantDiscover)
	}

	// Config values are defaults; query parameters override them.
	defaulted, err := embeds.ParseSearchConsoleQuery(url.Values{}, map[string]any{
		"date_range": "last_7_days", "dimensions": []any{"page", "date"}, "type": "news",
	})
	if err != nil {
		t.Fatalf("defaulted query: %v", err)
	}
	if defaulted.DateRange != "last_7_days" || !reflect.DeepEqual(defaulted.Dimensions, []string{"page", "date"}) ||
		defaulted.Type != "news" || defaulted.Limit != embeds.DefaultQueryLimit || defaulted.BrandedClassification != "all" {
		t.Fatalf("defaulted query = %+v", defaulted)
	}
	overridden, err := embeds.ParseSearchConsoleQuery(url.Values{"type": {"image"}, "dimensions": {"query"}},
		map[string]any{"type": "news", "dimensions": "page,date"})
	if err != nil || overridden.Type != "image" || !reflect.DeepEqual(overridden.Dimensions, []string{"query"}) {
		t.Fatalf("overridden query = %+v, %v", overridden, err)
	}
	plain, err := embeds.ParseSearchConsoleQuery(url.Values{}, nil)
	if err != nil || plain.Type != "web" || plain.Dimensions != nil || plain.Limit != embeds.DefaultQueryLimit {
		t.Fatalf("plain query = %+v, %v", plain, err)
	}

	filters := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = `{"dimension":"country","operator":"notEquals","expression":"c` + string(rune('a'+i)) + `"}`
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	five, err := embeds.ParseSearchConsoleQuery(url.Values{"filters": {filters(5)}, "brandedClassification": {"all"}}, nil)
	if err != nil || len(five.Filters) != 5 || five.Filters[0] != (embeds.DimensionFilter{Dimension: "country", Operator: "notEquals", Expression: "ca"}) {
		t.Fatalf("5 explicit filters = %+v, %v; want accepted", five.Filters, err)
	}
	if _, err := embeds.ParseSearchConsoleQuery(url.Values{"filters": {filters(4)}, "page": {"https://acme.io/a"}}, nil); err != nil {
		t.Fatalf("4 filters + page = %v, want accepted (5 total)", err)
	}

	for name, raw := range map[string]url.Values{
		"6 filters":                     {"filters": {filters(6)}},
		"4 filters + page + branded":    {"filters": {filters(4)}, "page": {"https://acme.io/a"}, "brandedClassification": {"branded"}},
		"5 filters + page":              {"filters": {filters(5)}, "page": {"https://acme.io/a"}},
		"operator regex":                {"filters": {`[{"dimension":"query","operator":"regex","expression":"a.*"}]`}},
		"filter on date":                {"filters": {`[{"dimension":"date","operator":"equals","expression":"2025-01-01"}]`}},
		"blank expression":              {"filters": {`[{"dimension":"query","operator":"equals","expression":"  "}]`}},
		"filters not JSON":              {"filters": {"query=crm"}},
		"brandedClassification=x":       {"brandedClassification": {"x"}},
		"bad date_range":                {"date_range": {"last_99_days"}},
		"bad start_date":                {"start_date": {"2025-13-01"}},
		"start after end":               {"start_date": {"2025-12-31"}, "end_date": {"2025-09-01"}},
		"bad dimension":                 {"dimensions": {"query,brandedClassification"}},
		"repeated dimension":            {"dimensions": {"page,page"}},
		"bad type":                      {"type": {"shopping"}},
		"minPosition below 1":           {"minPosition": {"0.5"}},
		"minPosition above maxPosition": {"minPosition": {"20"}, "maxPosition": {"5"}},
		"negative minImpressions":       {"minImpressions": {"-1"}},
		"negative startRow":             {"startRow": {"-1"}},
		"zero limit":                    {"limit": {"0"}},
		"limit not a number":            {"limit": {"ten"}},
		"page not absolute":             {"page": {"/a"}},
	} {
		if _, err := embeds.ParseSearchConsoleQuery(raw, nil); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s: err = %v, want ErrValidation", name, err)
		}
	}

	// Rank dispatch: the project is pinned and a config tracker cannot be overridden.
	tracker := uuid.MustParse("cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	rankEmbed := embeds.Embed{ID: uuid.New(), ProjectID: projectA, WidgetType: embeds.WidgetRankOverview,
		Config: map[string]any{"tracker_id": tracker.String(), "device": "desktop"}}
	rq := url.Values{"project_id": {projectB.String()}, "tracker_id": {uuid.NewString()}, "device": {"mobile"}, "limit": {"200"}, "offset": {"300"}}
	if _, err := h.svc.ReadOnlyDispatch(ctx, rankEmbed, "rank_overview", rq); err != nil {
		t.Fatalf("rank dispatch: %v", err)
	}
	gotRank := h.data.rank[len(h.data.rank)-1]
	if gotRank.projectID != projectA || gotRank.q.TrackerID == nil || *gotRank.q.TrackerID != tracker ||
		gotRank.q.Device != "mobile" || gotRank.q.Limit != 200 || gotRank.q.Offset != 300 {
		t.Fatalf("rank read = %+v (tracker %v)", gotRank, gotRank.q.TrackerID)
	}
	openRank := embeds.Embed{ID: uuid.New(), ProjectID: projectA, WidgetType: embeds.WidgetRankOverview, Config: map[string]any{}}
	if _, err := h.svc.ReadOnlyDispatch(ctx, openRank, "", url.Values{"tracker_id": {tracker.String()}}); err != nil {
		t.Fatalf("open rank dispatch: %v", err)
	}
	gotRank = h.data.rank[len(h.data.rank)-1]
	if gotRank.q.TrackerID == nil || *gotRank.q.TrackerID != tracker || gotRank.q.Device != "both" || gotRank.q.Limit != embeds.DefaultQueryLimit {
		t.Fatalf("open rank read = %+v", gotRank.q)
	}
	for name, raw := range map[string]url.Values{
		"limit 201":       {"limit": {"201"}},
		"limit 0":         {"limit": {"0"}},
		"negative offset": {"offset": {"-1"}},
		"bad device":      {"device": {"tablet"}},
		"bad tracker":     {"tracker_id": {"nope"}},
	} {
		if _, err := h.svc.ReadOnlyDispatch(ctx, openRank, "", raw); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("rank %s: err = %v, want ErrValidation", name, err)
		}
	}

	// SERP dispatch passes the stored config and the paging.
	serpEmbed := embeds.Embed{ID: uuid.New(), ProjectID: projectA, WidgetType: embeds.WidgetSerpResults,
		Config: map[string]any{"snapshot": map[string]any{"results": []any{}}}}
	if _, err := h.svc.ReadOnlyDispatch(ctx, serpEmbed, "", url.Values{"limit": {"5"}, "offset": {"10"}, "project_id": {projectB.String()}}); err != nil {
		t.Fatalf("serp dispatch: %v", err)
	}
	gotSerp := h.data.serp[len(h.data.serp)-1]
	if gotSerp.projectID != projectA || gotSerp.q != (embeds.SerpResultsQuery{Limit: 5, Offset: 10}) ||
		!reflect.DeepEqual(gotSerp.cfg, serpEmbed.Config) {
		t.Fatalf("serp read = %+v", gotSerp)
	}

	// Classification runs first: nothing reaches the reader.
	before := h.data.total()
	for action, want := range map[string]error{
		"save_keywords":  embeds.ErrActionForbidden,
		"run_rank_check": embeds.ErrActionForbidden,
		"serp_results":   embeds.ErrWidgetMismatch,
		"get_report":     embeds.ErrActionNotFound,
	} {
		if _, err := h.svc.ReadOnlyDispatch(ctx, rankEmbed, action, url.Values{"limit": {"9999"}}); !errors.Is(err, want) {
			t.Fatalf("action %q err = %v, want %v", action, err, want)
		}
	}
	if h.data.total() != before {
		t.Fatal("a rejected action reached the data reader")
	}
}

func TestEmbedService_HostConfig(t *testing.T) {
	h := newServiceHarness(t)
	const token = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	id := uuid.New()
	cfg := h.svc.HostConfig(embeds.Embed{
		ID: id, ProjectID: projectA, WidgetType: embeds.WidgetSerpResults, Title: "SERP",
		Config: map[string]any{"snapshot_key": "res-1", "snapshot": map[string]any{"results": []any{}}},
	}, token)
	want := embeds.EmbedHostConfig{
		Mode: "embed", ReadOnly: true, Token: token, EmbedID: id, WidgetType: embeds.WidgetSerpResults,
		Title: "SERP", DataURL: "/e/" + token + "/data", Config: map[string]any{"snapshot_key": "res-1"},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("HostConfig = %+v, want %+v", cfg, want)
	}
	got := mustJSON(t, h.svc.HostConfig(embeds.Embed{ID: id, WidgetType: embeds.WidgetRankOverview, Title: "R"}, token))
	for _, key := range []string{`"mode":"embed"`, `"read_only":true`, `"token":`, `"embed_id":`, `"widget_type":"rank_overview"`, `"title":"R"`, `"data_url":`, `"config":{}`} {
		if !strings.Contains(got, key) {
			t.Fatalf("host config JSON missing %s: %s", key, got)
		}
	}
}
