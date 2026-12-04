package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// TestRankTrackerStructuredContentPage_DelegatesToToolMapper pins the paged
// export (R50-F3): it is the get_rank_tracker mapper itself, and the list form
// does not depend on the row window.
func TestRankTrackerStructuredContentPage_DelegatesToToolMapper(t *testing.T) {
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	cfg := rank.Config{
		ID: uuid.MustParse("11111111-1111-4111-8111-111111111111"), ProjectID: uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		Domain: "example.com", CountryCode: "US", LocationCode: 2840, LanguageCode: "en", Devices: "both", SERPDepth: 20,
		ScheduleInterval: "manual", ScheduleTimezone: "UTC", IsActive: true, CreatedAt: created, UpdatedAt: created,
	}
	latest := &rank.LatestResultsResponse{Config: cfg, ComparePeriod: "7d"}
	for i := range 130 {
		latest.Rows = append(latest.Rows, rank.RankResultRow{KeywordID: uuid.New(), Keyword: fmt.Sprintf("kw %03d", i), Device: "desktop", SERPFeatures: []string{}})
	}
	marshal := func(v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return string(raw)
	}
	for _, page := range [][2]int{{0, 100}, {100, 100}, {120, 5}, {7, 200}, {500, 10}} {
		if a, b := marshal(RankTrackerStructuredContentPage(nil, latest, page[0], page[1])), marshal(rankTrackerContent(nil, latest, page[0], page[1])); a != b {
			t.Fatalf("page %v differs from the tool mapper", page)
		}
	}
	second := generic(t, RankTrackerStructuredContentPage(nil, latest, 100, 100)).(map[string]any)
	rows := arrayAt(t, "rows", second["rows"])
	if len(rows) != 30 || objectAt(t, "row", rows[0])["keyword"] != "kw 100" || second["total"] != float64(130) {
		t.Fatalf("second page = %d rows, first %v, total %v", len(rows), rows[0], second["total"])
	}
	configs := []rank.ConfigSummary{{Config: cfg, KeywordCount: 3}}
	if a, b := marshal(RankTrackerStructuredContentPage(configs, nil, 0, 0)), marshal(RankTrackerStructuredContentPage(configs, nil, 0, defaultRankReadLimit)); a != b {
		t.Fatalf("list form depends on the row window:\n%s\n%s", a, b)
	}
}

// TestGSCConnectionReason_ClassifiesConnectionStates pins the one exported
// Search Console connection classifier shared by the tools and the embeds.
func TestGSCConnectionReason_ClassifiesConnectionStates(t *testing.T) {
	cases := []struct {
		err    error
		reason string
		ok     bool
	}{
		{fmt.Errorf("wrapped: %w", domain.ErrNotConnected), "not_connected", true},
		{domain.ErrPropertyNotSelected, "property_not_selected", true},
		{fmt.Errorf("token: %w", domain.ErrRequiresReconnect), "requires_reconnect", true},
		{domain.ErrAPIDisabled, "api_disabled", true},
		{domain.ErrSiteInaccessible, "site_inaccessible", true},
		{domain.ErrAuthConfigMissing, "auth_config_missing", true},
		{errors.New("quota"), "", false},
		{nil, "", false},
	}
	for _, tc := range cases {
		reason, ok := GSCConnectionReason(tc.err)
		if reason != tc.reason || ok != tc.ok {
			t.Errorf("GSCConnectionReason(%v) = (%q, %v), want (%q, %v)", tc.err, reason, ok, tc.reason, tc.ok)
		}
	}
}

// TestWidgetStore_LookupScopesByToolAndProject proves Lookup (A50-8) returns a
// snapshot only for the exact tool and the project it was saved under, and
// never for an archived project, an unknown result or a malformed project id.
func TestWidgetStore_LookupScopesByToolAndProject(t *testing.T) {
	bundle, _ := openMCPSQLiteBundle(t)
	projSvc := projects.NewService(bundle.Projects)
	projA := createMCPTestProject(t, nil, projSvc, "Lookup A")
	projB := createMCPTestProject(t, nil, projSvc, "Lookup B")
	pidA, pidB := projA.ID.String(), projB.ID.String()

	clock := fakeclock.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clock.Now))
	store := NewWidgetStore(cache, projSvc, nil)
	ctx := context.Background()

	args := json.RawMessage(`{"projectId":"` + pidA + `","keyword":"crm"}`)
	out := store.Remember(ctx, "get_serp_results", args, ToolOutput{
		Text:              "SERP for crm",
		StructuredContent: map[string]any{"keyword": "crm", "volume": json.Number("9007199254740993")},
	})
	sc, ok := out.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("Remember structured content = %T", out.StructuredContent)
	}
	rid, _ := sc["resultId"].(string)
	if _, err := uuid.Parse(rid); err != nil {
		t.Fatalf("resultId = %q", rid)
	}

	snap, hit := store.Lookup(ctx, "get_serp_results", pidA, rid)
	if !hit {
		t.Fatal("Lookup missed the snapshot for its own tool and project")
	}
	if snap.Context.Tool != "get_serp_results" || snap.Text != "SERP for crm" {
		t.Fatalf("snapshot = %+v", snap)
	}
	raw, ok := snap.Data.(json.RawMessage)
	if !ok {
		t.Fatalf("snapshot data = %T, want json.RawMessage (exact digits)", snap.Data)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data["keyword"] != "crm" || data["resultId"] != rid {
		t.Fatalf("snapshot data = %s (err %v)", raw, err)
	}
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("snapshot data lost exact digits: %s", raw)
	}

	misses := map[string][3]string{
		"cross tool":        {"get_search_console_performance", pidA, rid},
		"cross project":     {"get_serp_results", pidB, rid},
		"unknown result":    {"get_serp_results", pidA, uuid.NewString()},
		"malformed project": {"get_serp_results", "not-a-uuid", rid},
		"blank result":      {"get_serp_results", pidA, ""},
	}
	for name, m := range misses {
		if _, hit := store.Lookup(ctx, m[0], m[1], m[2]); hit {
			t.Errorf("%s: Lookup hit, want miss", name)
		}
	}

	if _, err := projSvc.Archive(ctx, projA.ID); err != nil {
		t.Fatalf("archive project A: %v", err)
	}
	if _, hit := store.Lookup(ctx, "get_serp_results", pidA, rid); hit {
		t.Error("archived project: Lookup hit, want miss")
	}
	if _, err := store.Display(ctx, "get_serp_results", pidA, rid); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Display on archived project err = %v, want ErrNotFound", err)
	}

	var nilStore *WidgetStore
	if _, hit := nilStore.Lookup(ctx, "get_serp_results", pidB, rid); hit {
		t.Error("nil store: Lookup hit")
	}
}
