package rank

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// RankResultRow is one (keyword, device) row of the latest results.
type RankResultRow struct {
	KeywordID         uuid.UUID  `json:"keyword_id"`
	Keyword           string     `json:"keyword"`
	MatchCase         bool       `json:"match_case"`
	Device            string     `json:"device"`
	Position          *int       `json:"position"`
	PreviousPosition  *int       `json:"previous_position"`
	Delta             *int       `json:"delta"`
	URL               *string    `json:"url"`
	SERPFeatures      []string   `json:"serp_features"`
	CheckedAt         *time.Time `json:"checked_at"`
	PinnedAt          *time.Time `json:"pinned_at"`
	SearchVolume      *int       `json:"search_volume"`
	KeywordDifficulty *int       `json:"keyword_difficulty"`
	CPC               *float64   `json:"cpc"`
	GoogleSERPURL     string     `json:"google_serp_url"`
}

// LatestResultsResponse is the latest results of a tracker against a compare period.
type LatestResultsResponse struct {
	Config        Config          `json:"config"`
	ComparePeriod string          `json:"compare_period"`
	Run           *RunStatus      `json:"run"`
	Rows          []RankResultRow `json:"rows"`
}

// KeywordHistoryPoint is one finished snapshot of a keyword.
type KeywordHistoryPoint struct {
	Device    string    `json:"device"`
	CheckedAt time.Time `json:"checked_at"`
	Position  *int      `json:"position"`
	URL       *string   `json:"url"`
}

// ConfigTrendPoint holds the disjoint position buckets of one finished non-subset run.
type ConfigTrendPoint struct {
	RunID         uuid.UUID `json:"run_id"`
	CheckedAt     time.Time `json:"checked_at"`
	KeywordsTotal int       `json:"keywords_total"`
	Top3          int       `json:"top3"`
	Top4to10      int       `json:"top4to10"`
	Top11to20     int       `json:"top11to20"`
	NotRanking    int       `json:"not_ranking"`
	NotChecked    int       `json:"not_checked"`
}

// PositionMatrixResponse is the runs x keywords position matrix of one device.
type PositionMatrixResponse struct {
	Device   string          `json:"device"`
	Runs     []MatrixRun     `json:"runs"`
	Keywords []MatrixKeyword `json:"keywords"`
	Cells    []MatrixCell    `json:"cells"`
}

// MatrixRun is one matrix column.
type MatrixRun struct {
	RunID     uuid.UUID `json:"run_id"`
	CheckedAt time.Time `json:"checked_at"`
}

// MatrixKeyword is one matrix row; Removed marks a keyword that only survives in snapshots.
type MatrixKeyword struct {
	KeywordID uuid.UUID `json:"keyword_id"`
	Keyword   string    `json:"keyword"`
	Removed   bool      `json:"removed"`
}

// MatrixCell is one (run, keyword) cell; Checked is false when the run has no snapshot.
type MatrixCell struct {
	RunID     uuid.UUID `json:"run_id"`
	CheckedAt time.Time `json:"checked_at"`
	KeywordID uuid.UUID `json:"keyword_id"`
	Position  *int      `json:"position"`
	Checked   bool      `json:"checked"`
}

// comparePeriodDays maps the accepted compare periods to their look-back in days.
var comparePeriodDays = map[string]int{"1d": 1, "7d": 7, "30d": 30, "90d": 90}

// ComputeDelta returns baseline - current, so a positive delta is an improvement
// (12 -> 4 is +8), or nil when either position is nil.
func ComputeDelta(current, baseline *int) *int {
	if current == nil || baseline == nil {
		return nil
	}
	d := *baseline - *current
	return &d
}

// GetLatestResults reconciles best-effort, then returns one row per tracked keyword
// (pinned first) and config device with the latest finished snapshot, its compare-period
// baseline and delta, plus the latest run's status. A pair with no snapshot at or before
// the compare date falls back to its earliest snapshot as the baseline.
func (s *service) GetLatestResults(ctx context.Context, projectID, configID uuid.UUID, comparePeriod string) (LatestResultsResponse, error) {
	if comparePeriod == "" {
		comparePeriod = DefaultComparePeriod
	}
	days, ok := comparePeriodDays[comparePeriod]
	if !ok {
		return LatestResultsResponse{}, fmt.Errorf("%w: compare must be one of 1d, 7d, 30d or 90d, got %q", domain.ErrValidation, comparePeriod)
	}
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return LatestResultsResponse{}, err
	}
	s.reconcileBestEffort(ctx, cfg.ID)

	kws, err := s.repo.ListKeywords(ctx, cfg.ID)
	if err != nil {
		return LatestResultsResponse{}, err
	}
	latestSnaps, err := s.repo.GetLatestSnapshots(ctx, cfg.ID)
	if err != nil {
		return LatestResultsResponse{}, err
	}
	compareSnaps, err := s.repo.GetComparisonSnapshots(ctx, cfg.ID, s.now().AddDate(0, 0, -days))
	if err != nil {
		return LatestResultsResponse{}, err
	}
	latest := snapshotsByPair(latestSnaps)
	baseline := snapshotsByPair(compareSnaps)
	if err := s.fillEarliestBaselines(ctx, cfg.ID, kws, latest, baseline); err != nil {
		return LatestResultsResponse{}, err
	}

	run, err := s.latestRunStatus(ctx, cfg)
	if err != nil {
		return LatestResultsResponse{}, err
	}

	devices := DevicesFor(cfg.Devices)
	rows := make([]RankResultRow, 0, len(kws)*len(devices))
	for _, k := range kws {
		for _, dev := range devices {
			row := RankResultRow{
				KeywordID:         k.ID,
				Keyword:           k.Keyword,
				MatchCase:         k.MatchCase,
				Device:            dev,
				SERPFeatures:      []string{},
				PinnedAt:          k.PinnedAt,
				SearchVolume:      k.SearchVolume,
				KeywordDifficulty: k.KeywordDifficulty,
				CPC:               k.CPC,
				GoogleSERPURL:     BuildGoogleSERPURL(k.Keyword, cfg.LanguageCode, cfg.CountryCode, cfg.LocationName),
			}
			key := PairKey{KeywordID: k.ID, Device: dev}
			if snap, ok := latest[key]; ok {
				checkedAt := snap.CheckedAt
				row.Position = snap.Position
				row.URL = snap.URL
				row.CheckedAt = &checkedAt
				if snap.SERPFeatures != nil {
					row.SERPFeatures = snap.SERPFeatures
				}
				if base, ok := baseline[key]; ok {
					row.PreviousPosition = base.Position
					row.Delta = ComputeDelta(row.Position, base.Position)
				}
			}
			rows = append(rows, row)
		}
	}
	return LatestResultsResponse{Config: cfg, ComparePeriod: comparePeriod, Run: run, Rows: rows}, nil
}

// fillEarliestBaselines gives every tracked (keyword, device) pair that has a latest
// snapshot but no compare-period baseline its earliest finished snapshot instead.
func (s *service) fillEarliestBaselines(ctx context.Context, configID uuid.UUID, kws []Keyword, latest, baseline map[PairKey]Snapshot) error {
	tracked := make(map[uuid.UUID]bool, len(kws))
	for _, k := range kws {
		tracked[k.ID] = true
	}
	missing := map[uuid.UUID]bool{}
	for key := range latest {
		if _, ok := baseline[key]; !ok && tracked[key.KeywordID] {
			missing[key.KeywordID] = true
		}
	}
	if len(missing) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(missing))
	for id := range missing {
		ids = append(ids, id)
	}
	earliest, err := s.repo.GetEarliestSnapshotsForKeywords(ctx, configID, ids)
	if err != nil {
		return err
	}
	for _, snap := range earliest {
		key := PairKey{KeywordID: snap.KeywordID, Device: snap.Device}
		if _, ok := baseline[key]; !ok {
			baseline[key] = snap
		}
	}
	return nil
}

func snapshotsByPair(snaps []Snapshot) map[PairKey]Snapshot {
	out := make(map[PairKey]Snapshot, len(snaps))
	for _, snap := range snaps {
		out[PairKey{KeywordID: snap.KeywordID, Device: snap.Device}] = snap
	}
	return out
}

// GetKeywordHistory returns the keyword's finished snapshots of the last sinceDays
// (1..MaxHistoryDays) oldest first. It works for removed keywords too. A keyword id that
// is neither tracked nor removed (no finished snapshot ever) in this tracker gives
// domain.ErrNotFound, matching GetPositionMatrix.
func (s *service) GetKeywordHistory(ctx context.Context, projectID, configID, keywordID uuid.UUID, sinceDays int) ([]KeywordHistoryPoint, error) {
	if err := validateSinceDays(sinceDays); err != nil {
		return nil, err
	}
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return nil, err
	}
	snaps, err := s.repo.GetKeywordHistory(ctx, cfg.ID, keywordID, s.now().AddDate(0, 0, -sinceDays))
	if err != nil {
		return nil, err
	}
	if len(snaps) == 0 {
		if err := s.requireKnownKeyword(ctx, cfg.ID, keywordID); err != nil {
			return nil, err
		}
	}
	points := make([]KeywordHistoryPoint, 0, len(snaps))
	for _, snap := range snaps {
		points = append(points, KeywordHistoryPoint{Device: snap.Device, CheckedAt: snap.CheckedAt, Position: snap.Position, URL: snap.URL})
	}
	return points, nil
}

// GetConfigTrend returns the disjoint position buckets of every finished non-subset run
// started in the last sinceDays (1..MaxHistoryDays), oldest first, for one device.
//
// Units: every count is keywords on this device. A run stores at most one snapshot per
// (keyword, device), so TrendRow.Total (the device's snapshots, NULL positions
// included) is the number of keywords checked on the device, and keywords_total (the
// run's keyword target) is the number it set out to check there. Hence
// not_ranking = Total - top3 - top4to10 - top11to20 and
// not_checked = max(0, keywords_total - Total).
func (s *service) GetConfigTrend(ctx context.Context, projectID, configID uuid.UUID, device string, sinceDays int) ([]ConfigTrendPoint, error) {
	if err := validateReadDevice(device); err != nil {
		return nil, err
	}
	if err := validateSinceDays(sinceDays); err != nil {
		return nil, err
	}
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.GetConfigTrend(ctx, cfg.ID, device, s.now().AddDate(0, 0, -sinceDays))
	if err != nil {
		return nil, err
	}
	points := make([]ConfigTrendPoint, 0, len(rows))
	for _, r := range rows {
		points = append(points, ConfigTrendPoint{
			RunID:         r.RunID,
			CheckedAt:     r.StartedAt,
			KeywordsTotal: r.KeywordsTotal,
			Top3:          r.Top3,
			Top4to10:      r.Top4to10,
			Top11to20:     r.Top11to20,
			NotRanking:    r.Total - r.Top3 - r.Top4to10 - r.Top11to20,
			NotChecked:    max(0, r.KeywordsTotal-r.Total),
		})
	}
	return points, nil
}

// GetPositionMatrix returns the newest runLimit (1..MaxMatrixRuns) finished non-subset
// runs, oldest first, against the tracked keywords or the single trackingKeywordID
// (a removed keyword included). A snapshot gives a checked cell at its checked_at; a
// keyword created at or before the run's start without a snapshot gives an unchecked
// cell at the run's start; a keyword created after the run gets no cell for it. An
// unknown trackingKeywordID gives domain.ErrNotFound.
func (s *service) GetPositionMatrix(ctx context.Context, projectID, configID uuid.UUID, device string, runLimit int, trackingKeywordID *uuid.UUID) (PositionMatrixResponse, error) {
	if err := validateReadDevice(device); err != nil {
		return PositionMatrixResponse{}, err
	}
	if runLimit < 1 || runLimit > MaxMatrixRuns {
		return PositionMatrixResponse{}, fmt.Errorf("%w: run_limit must be 1..%d, got %d", domain.ErrValidation, MaxMatrixRuns, runLimit)
	}
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return PositionMatrixResponse{}, err
	}
	data, err := s.repo.GetPositionMatrix(ctx, cfg.ID, device, runLimit, trackingKeywordID)
	if err != nil {
		return PositionMatrixResponse{}, err
	}
	if trackingKeywordID != nil && len(data.Keywords) == 0 {
		return PositionMatrixResponse{}, fmt.Errorf("%w: keyword not found in this rank tracker", domain.ErrNotFound)
	}

	type cellKey struct{ run, keyword uuid.UUID }
	snaps := make(map[cellKey]Snapshot, len(data.Snapshots))
	for _, snap := range data.Snapshots {
		snaps[cellKey{snap.RunID, snap.KeywordID}] = snap
	}
	out := PositionMatrixResponse{
		Device:   device,
		Runs:     make([]MatrixRun, 0, len(data.Runs)),
		Keywords: make([]MatrixKeyword, 0, len(data.Keywords)),
		Cells:    []MatrixCell{},
	}
	for _, k := range data.Keywords {
		out.Keywords = append(out.Keywords, MatrixKeyword{KeywordID: k.ID, Keyword: k.Keyword, Removed: data.Removed[k.ID]})
	}
	for _, run := range data.Runs {
		out.Runs = append(out.Runs, MatrixRun{RunID: run.ID, CheckedAt: run.StartedAt})
		for _, k := range data.Keywords {
			if snap, ok := snaps[cellKey{run.ID, k.ID}]; ok {
				out.Cells = append(out.Cells, MatrixCell{RunID: run.ID, CheckedAt: snap.CheckedAt, KeywordID: k.ID, Position: snap.Position, Checked: true})
			} else if !k.CreatedAt.After(run.StartedAt) {
				out.Cells = append(out.Cells, MatrixCell{RunID: run.ID, CheckedAt: run.StartedAt, KeywordID: k.ID})
			}
		}
	}
	return out, nil
}

// requireKnownKeyword gives domain.ErrNotFound unless keywordID is tracked by the config
// or survives (removed) in its finished snapshots.
func (s *service) requireKnownKeyword(ctx context.Context, configID, keywordID uuid.UUID) error {
	tracked, err := s.repo.GetKeywordsByIDs(ctx, configID, []uuid.UUID{keywordID})
	if err != nil || len(tracked) > 0 {
		return err
	}
	snaps, err := s.repo.GetEarliestSnapshotsForKeywords(ctx, configID, []uuid.UUID{keywordID})
	if err != nil || len(snaps) > 0 {
		return err
	}
	return fmt.Errorf("%w: keyword not found in this rank tracker", domain.ErrNotFound)
}

func validateSinceDays(days int) error {
	if days < 1 || days > MaxHistoryDays {
		return fmt.Errorf("%w: since_days must be 1..%d, got %d", domain.ErrValidation, MaxHistoryDays, days)
	}
	return nil
}

// validateReadDevice accepts the single device a trend or matrix is drawn for.
func validateReadDevice(device string) error {
	if device != DeviceDesktop && device != DeviceMobile {
		return fmt.Errorf("%w: device must be desktop or mobile, got %q", domain.ErrValidation, device)
	}
	return nil
}
