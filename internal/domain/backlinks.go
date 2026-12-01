package domain

import (
	"context"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultBacklinkSnapshotsLimit is the default maximum number of snapshots returned by List.
	DefaultBacklinkSnapshotsLimit = 100
	// MaxBacklinkSnapshotsLimit is the upper bound enforced on snapshot listing queries.
	MaxBacklinkSnapshotsLimit = 500
)

// BacklinkSnapshot represents one retained point-in-time backlink summary snapshot.
type BacklinkSnapshot struct {
	ID                   uuid.UUID `json:"id"`
	ProjectID            uuid.UUID `json:"project_id"`
	Domain               string    `json:"domain"`
	Rank                 *int      `json:"rank"`
	Backlinks            *int64    `json:"backlinks"`
	ReferringDomains     *int64    `json:"referring_domains"`
	BrokenBacklinks      *int64    `json:"broken_backlinks"`
	NewBacklinks         *int64    `json:"new_backlinks"`
	LostBacklinks        *int64    `json:"lost_backlinks"`
	NewReferringDomains  *int64    `json:"new_referring_domains"`
	LostReferringDomains *int64    `json:"lost_referring_domains"`
	CapturedAt           time.Time `json:"captured_at"`
}

// BacklinkSnapshotListFilter scopes backlink snapshot queries by project, optional domain, and limit.
type BacklinkSnapshotListFilter struct {
	ProjectID uuid.UUID
	Domain    string
	Limit     int
}

// BacklinkSnapshotStore defines the dual-backend persistence port for backlink_snapshots.
type BacklinkSnapshotStore interface {
	Insert(ctx context.Context, snap BacklinkSnapshot) (BacklinkSnapshot, error)
	List(ctx context.Context, filter BacklinkSnapshotListFilter) ([]BacklinkSnapshot, error)
}
