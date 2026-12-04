package postgres_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	embedHashAPG = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	embedHashBPG = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	embedHashCPG = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

func TestEmbedRepository_ActiveLookupRevokedArchived(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	proj := insertGoogleTestProjectPG(t, ctx, pool, "example.com", false)
	other := insertGoogleTestProjectPG(t, ctx, pool, "example.org", false)
	repo := postgres.NewEmbedRepository(pool)
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 123456000, time.UTC)

	first := embeds.Embed{
		ID: uuid.New(), ProjectID: proj, WidgetType: embeds.WidgetRankOverview, Title: "Rank\x00 Board",
		Config:    map[string]any{"device": "mobile", "tracker_id": "cccccccc-cccc-4ccc-8ccc-cccccccccccc"},
		CreatedAt: t0,
	}
	got, err := repo.Insert(ctx, first, embedHashAPG)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if got.ID != first.ID || got.ProjectID != proj || got.WidgetType != embeds.WidgetRankOverview ||
		got.Title != "Rank Board" || got.RevokedAt != nil || !got.CreatedAt.Equal(t0) ||
		!reflect.DeepEqual(got.Config, first.Config) {
		t.Fatalf("Insert returned %+v", got)
	}
	second := embeds.Embed{
		ID: uuid.New(), ProjectID: proj, WidgetType: embeds.WidgetSerpResults, Title: "SERP",
		Config:    map[string]any{"snapshot": map[string]any{"results": []any{map[string]any{"rank": 1.0}}}},
		CreatedAt: t0.Add(time.Minute),
	}
	if _, err := repo.Insert(ctx, second, embedHashBPG); err != nil {
		t.Fatalf("Insert second: %v", err)
	}
	nilCfg := embeds.Embed{ID: uuid.New(), ProjectID: other, WidgetType: embeds.WidgetSearchConsole, Title: "GSC", CreatedAt: t0}
	stored, err := repo.Insert(ctx, nilCfg, embedHashCPG)
	if err != nil || !reflect.DeepEqual(stored.Config, map[string]any{}) {
		t.Fatalf("Insert(nil config) = %+v, %v; want an empty object", stored.Config, err)
	}

	active, err := repo.GetActiveByTokenHash(ctx, embedHashAPG)
	if err != nil || active.ID != first.ID || !reflect.DeepEqual(active.Config, first.Config) {
		t.Fatalf("GetActiveByTokenHash = %+v, %v", active, err)
	}
	if _, err := repo.GetActiveByTokenHash(ctx, embedHashAPG[:63]+"0"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown hash err = %v, want ErrNotFound", err)
	}

	list, err := repo.List(ctx, proj, false)
	if err != nil || len(list) != 2 || list[0].ID != second.ID || list[1].ID != first.ID {
		t.Fatalf("List = %+v, %v; want newest first", list, err)
	}
	if !reflect.DeepEqual(list[0].Config, second.Config) {
		t.Fatalf("listed SERP config = %#v", list[0].Config)
	}

	revokedAt := t0.Add(time.Hour)
	rev, err := repo.Revoke(ctx, proj, first.ID, revokedAt)
	if err != nil || rev.RevokedAt == nil || !rev.RevokedAt.Equal(revokedAt) {
		t.Fatalf("Revoke = %+v, %v", rev, err)
	}
	again, err := repo.Revoke(ctx, proj, first.ID, revokedAt.Add(time.Hour))
	if err != nil || again.RevokedAt == nil || !again.RevokedAt.Equal(revokedAt) {
		t.Fatalf("second Revoke = %+v, %v; want the first revoked_at kept", again, err)
	}
	if _, err := repo.Revoke(ctx, other, first.ID, revokedAt); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project Revoke err = %v, want ErrNotFound", err)
	}
	if _, err := repo.Revoke(ctx, proj, uuid.New(), revokedAt); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown Revoke err = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetActiveByTokenHash(ctx, embedHashAPG); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("revoked lookup err = %v, want ErrNotFound", err)
	}
	if list, err := repo.List(ctx, proj, false); err != nil || len(list) != 1 || list[0].ID != second.ID {
		t.Fatalf("List(active) = %+v, %v; want only the unrevoked embed", list, err)
	}
	if list, err := repo.List(ctx, proj, true); err != nil || len(list) != 2 || list[1].RevokedAt == nil {
		t.Fatalf("List(includeRevoked) = %+v, %v", list, err)
	}

	archiveReportProjectPG(t, ctx, pool, proj)
	if _, err := repo.GetActiveByTokenHash(ctx, embedHashBPG); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("archived-project lookup err = %v, want ErrNotFound", err)
	}

	bad := embeds.Embed{ID: uuid.New(), ProjectID: other, WidgetType: embeds.WidgetType("map_tiles"), Title: "Bad", CreatedAt: t0}
	if _, err := repo.Insert(ctx, bad, "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("bad widget_type err = %v, want ErrValidation", err)
	}
	dup := embeds.Embed{ID: uuid.New(), ProjectID: other, WidgetType: embeds.WidgetRankOverview, Title: "Dup", CreatedAt: t0}
	if _, err := repo.Insert(ctx, dup, embedHashCPG); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate hash err = %v, want ErrConflict", err)
	}
	orphan := embeds.Embed{ID: uuid.New(), ProjectID: uuid.New(), WidgetType: embeds.WidgetRankOverview, Title: "Orphan", CreatedAt: t0}
	if _, err := repo.Insert(ctx, orphan, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown project err = %v, want ErrNotFound", err)
	}
	if _, err := repo.Insert(ctx, embeds.Embed{ID: uuid.New(), ProjectID: other, WidgetType: embeds.WidgetRankOverview, Title: "No time"},
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("zero created_at err = %v, want ErrValidation", err)
	}
}
