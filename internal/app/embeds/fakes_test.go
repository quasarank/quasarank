package embeds_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

var fixedStart = time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)

// seqReader is a deterministic io.Reader that yields an incrementing byte sequence.
type seqReader struct {
	mu   sync.Mutex
	next byte
}

func (r *seqReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range p {
		p[i] = r.next
		r.next++
	}
	return len(p), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type fakeProjects struct {
	active map[uuid.UUID]bool
}

func (f *fakeProjects) Get(_ context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error) {
	if f.active[id] {
		return projects.Project{ID: id, Name: "Acme"}, nil
	}
	return projects.Project{}, fmt.Errorf("%w: project not found", domain.ErrNotFound)
}

type storedEmbed struct {
	embed embeds.Embed
	hash  string
}

type fakeRepo struct {
	mu           sync.Mutex
	rows         []storedEmbed
	insertHashes []string
	getCalls     int
	archived     map[uuid.UUID]bool
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{archived: map[uuid.UUID]bool{}}
}

func (f *fakeRepo) Insert(_ context.Context, e embeds.Embed, tokenHash string) (embeds.Embed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insertHashes = append(f.insertHashes, tokenHash)
	f.rows = append(f.rows, storedEmbed{embed: e, hash: tokenHash})
	return e, nil
}

func (f *fakeRepo) List(_ context.Context, projectID uuid.UUID, includeRevoked bool) ([]embeds.Embed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []embeds.Embed{}
	for _, r := range f.rows {
		if r.embed.ProjectID != projectID || (!includeRevoked && r.embed.RevokedAt != nil) {
			continue
		}
		out = append(out, r.embed)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (f *fakeRepo) Revoke(_ context.Context, projectID, embedID uuid.UUID, at time.Time) (embeds.Embed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rows {
		e := &f.rows[i].embed
		if e.ID == embedID && e.ProjectID == projectID {
			if e.RevokedAt == nil {
				v := at
				e.RevokedAt = &v
			}
			return *e, nil
		}
	}
	return embeds.Embed{}, fmt.Errorf("%w: embed not found", domain.ErrNotFound)
}

func (f *fakeRepo) GetActiveByTokenHash(_ context.Context, hash string) (embeds.Embed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	for _, r := range f.rows {
		if r.hash == hash && r.embed.RevokedAt == nil && !f.archived[r.embed.ProjectID] {
			return r.embed, nil
		}
	}
	return embeds.Embed{}, fmt.Errorf("%w: embed not found", domain.ErrNotFound)
}

type fakeResolver struct {
	snapshots map[string]map[string]any // projectID + "/" + key
	calls     []string
}

func (f *fakeResolver) ResolveSerpSnapshot(_ context.Context, projectID uuid.UUID, key string) (map[string]any, bool, error) {
	f.calls = append(f.calls, projectID.String()+"/"+key)
	s, ok := f.snapshots[projectID.String()+"/"+key]
	return s, ok, nil
}

type rankCall struct {
	projectID uuid.UUID
	q         embeds.RankOverviewQuery
}

type gscCall struct {
	projectID uuid.UUID
	q         embeds.SearchConsoleQuery
}

type serpCall struct {
	projectID uuid.UUID
	cfg       map[string]any
	q         embeds.SerpResultsQuery
}

type fakeData struct {
	rank []rankCall
	gsc  []gscCall
	serp []serpCall
}

func (f *fakeData) ReadRankOverview(_ context.Context, projectID uuid.UUID, q embeds.RankOverviewQuery) (embeds.RankOverviewSnapshot, error) {
	f.rank = append(f.rank, rankCall{projectID, q})
	return embeds.RankOverviewSnapshot{"source": "rank"}, nil
}

func (f *fakeData) ReadSearchConsolePerformance(_ context.Context, projectID uuid.UUID, q embeds.SearchConsoleQuery) (embeds.SearchConsoleSnapshot, error) {
	f.gsc = append(f.gsc, gscCall{projectID, q})
	return embeds.SearchConsoleSnapshot{"source": "gsc"}, nil
}

func (f *fakeData) ReadSerpResults(_ context.Context, projectID uuid.UUID, cfg map[string]any, q embeds.SerpResultsQuery) (embeds.SerpResultsSnapshot, error) {
	f.serp = append(f.serp, serpCall{projectID, cfg, q})
	return embeds.SerpResultsSnapshot{"source": "serp"}, nil
}

func (f *fakeData) total() int { return len(f.rank) + len(f.gsc) + len(f.serp) }
