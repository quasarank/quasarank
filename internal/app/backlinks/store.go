package backlinks

import (
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// DefaultSnapshotsLimit is the default maximum number of snapshots returned by List.
	DefaultSnapshotsLimit = domain.DefaultBacklinkSnapshotsLimit
	// MaxSnapshotsLimit is the upper bound enforced on snapshot listing queries.
	MaxSnapshotsLimit = domain.MaxBacklinkSnapshotsLimit
)

// BacklinkSnapshot represents one retained point-in-time backlink summary snapshot.
type BacklinkSnapshot = domain.BacklinkSnapshot

// SnapshotListFilter scopes backlink snapshot queries by project, optional domain, and limit.
type SnapshotListFilter = domain.BacklinkSnapshotListFilter

// SnapshotStore defines the dual-backend persistence contract for backlink_snapshots.
type SnapshotStore = domain.BacklinkSnapshotStore
