package dashboard

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

// Deps wires the dashboard service. Projects, Claims and Cache are required.
// A nil card reader renders that card as not_configured. Now defaults to
// time.Now, CardTimeout to DefaultCardTimeout and Logger to a discard logger.
type Deps struct {
	Projects    ProjectReader
	Claims      RefreshClaimer
	Cache       CacheStore
	Audit       AuditSummaryReader
	Search      SearchSummaryReader
	Rank        RankSummaryReader
	AIVis       AIVisSummaryReader
	Now         func() time.Time
	CardTimeout time.Duration
	Logger      *slog.Logger
}

// Service aggregates the four dashboard cards.
type Service struct {
	d Deps
}

// NewService builds a Service. It panics when a required dependency is nil,
// which is a composition-root bug.
func NewService(d Deps) *Service {
	if d.Projects == nil || d.Claims == nil || d.Cache == nil {
		panic("dashboard: NewService requires Projects, Claims and Cache")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.CardTimeout <= 0 {
		d.CardTimeout = DefaultCardTimeout
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{d: d}
}

// GetOverview resolves the active project and loads all four cards
// concurrently. Each card runs in its own goroutine under its own
// CardTimeout; a failing card never cancels its siblings. A missing or
// archived project returns the project reader's error (domain.ErrNotFound).
func (s *Service) GetOverview(ctx context.Context, projectID uuid.UUID, opts Options) (DashboardResponse, error) {
	project, err := s.d.Projects.GetActiveProject(ctx, projectID)
	if err != nil {
		return DashboardResponse{}, fmt.Errorf("dashboard: resolve project: %w", err)
	}

	forced := map[Section]bool{}
	if opts.ForceRefresh {
		sections := opts.Sections
		if len(sections) == 0 {
			sections = AllSections
		}
		for _, sec := range sections {
			forced[sec] = true
		}
	}

	var cards Cards
	var g errgroup.Group
	g.Go(func() error {
		cards.Audit = runCard(ctx, s, SectionAudit, project, forced[SectionAudit], LocalMaxAge, nilIfAbsent(s.d.Audit == nil, func(ctx context.Context, p ProjectMeta) (CardStatus, *AuditSummary, error) {
			return s.d.Audit.ReadAuditSummary(ctx, p)
		}), nil)
		return nil
	})
	g.Go(func() error {
		key, err := s.searchKey(ctx, project)
		if err != nil {
			s.d.Logger.Warn("dashboard search connection read failed", "card", string(SectionSearch), "error", err)
			msg := MsgRefreshFailed
			cards.Search = CardEnvelope[SearchSummary]{Status: CardStatusError, RefreshError: &msg}
			return nil
		}
		cards.Search = runCardKey(ctx, s, SectionSearch, key, project, forced[SectionSearch], SearchMaxAge, nilIfAbsent(s.d.Search == nil, func(ctx context.Context, p ProjectMeta) (CardStatus, *SearchSummary, error) {
			return s.d.Search.ReadSearchSummary(ctx, p)
		}), shouldCacheSearch)
		return nil
	})
	g.Go(func() error {
		cards.Rank = runCard(ctx, s, SectionRank, project, forced[SectionRank], LocalMaxAge, nilIfAbsent(s.d.Rank == nil, func(ctx context.Context, p ProjectMeta) (CardStatus, *RankSummary, error) {
			return s.d.Rank.ReadRankSummary(ctx, p)
		}), nil)
		return nil
	})
	g.Go(func() error {
		cards.AIVis = runCard(ctx, s, SectionAIVis, project, forced[SectionAIVis], LocalMaxAge, nilIfAbsent(s.d.AIVis == nil, func(ctx context.Context, p ProjectMeta) (CardStatus, *AIVisSummary, error) {
			return s.d.AIVis.ReadAIVisSummary(ctx, p)
		}), nil)
		return nil
	})
	_ = g.Wait() // card goroutines never return an error

	// Enforce the coverage gate on every path (fresh load, cache, stale).
	GateAIVisChanges(cards.AIVis.Data)
	return DashboardResponse{Project: project, Cards: cards, GeneratedAt: s.d.Now()}, nil
}

// Refresh validates the section names and force-refreshes those sections
// (every section when empty). The other cards are served normally.
func (s *Service) Refresh(ctx context.Context, projectID uuid.UUID, sections []string) (DashboardResponse, error) {
	parsed, err := ParseSections(sections)
	if err != nil {
		return DashboardResponse{}, err
	}
	return s.GetOverview(ctx, projectID, Options{ForceRefresh: true, Sections: parsed})
}

type cardLoader[T any] func(ctx context.Context, p ProjectMeta) (CardStatus, *T, error)

func nilIfAbsent[T any](absent bool, f cardLoader[T]) cardLoader[T] {
	if absent {
		return nil
	}
	return f
}

// shouldCacheSearch never pins a disconnected or unconfigured search state,
// so connecting Google surfaces live metrics on the next load.
func shouldCacheSearch(_ CardStatus, v *SearchSummary) bool {
	return v != nil && (v.GSC.Connected || v.GA4.Connected)
}

// searchKey resolves the search card cache key. When the search reader also
// reads the connection rows (SearchConnectionReader), the current connection
// identity is folded into the key (SearchCacheKey), so a disconnect, a
// reconnect-required state or a rebind misses the cache instead of serving the
// previous connection's metrics for up to SearchMaxAge.
func (s *Service) searchKey(ctx context.Context, project ProjectMeta) (string, error) {
	cr, ok := s.d.Search.(SearchConnectionReader)
	if !ok {
		return CacheKey(SectionSearch, project), nil
	}
	readCtx, cancel := context.WithTimeout(ctx, s.d.CardTimeout)
	defer cancel()
	conns, _, err := cr.ReadSearchConnections(readCtx, project.ID)
	if err != nil {
		return "", fmt.Errorf("dashboard: read search connections for cache key: %w", err)
	}
	return SearchCacheKey(project, conns), nil
}

func runCard[T any](ctx context.Context, s *Service, section Section, project ProjectMeta, force bool, maxAge time.Duration, load cardLoader[T], shouldCache func(CardStatus, *T) bool) CardEnvelope[T] {
	return runCardKey(ctx, s, section, CacheKey(section, project), project, force, maxAge, load, shouldCache)
}

func runCardKey[T any](ctx context.Context, s *Service, section Section, key string, project ProjectMeta, force bool, maxAge time.Duration, load cardLoader[T], shouldCache func(CardStatus, *T) bool) CardEnvelope[T] {
	if load == nil {
		return CardEnvelope[T]{Status: CardStatusNotConfigured}
	}
	cardCtx, cancel := context.WithTimeout(ctx, s.d.CardTimeout)
	defer cancel()
	return ReadThrough(cardCtx, s.d.Claims, s.d.Cache, s.d.Now, ReadThroughOptions[T]{
		Key:          key,
		ProjectID:    project.ID,
		MaxAge:       maxAge,
		ForceRefresh: force,
		ShouldCache:  shouldCache,
		Load: func(ctx context.Context) (CardStatus, *T, error) {
			return load(ctx, project)
		},
		Logger: s.d.Logger.With("card", string(section)),
	})
}
