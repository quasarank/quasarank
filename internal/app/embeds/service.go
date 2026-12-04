package embeds

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// tokenBytes is the raw embed token size: 192 bits, 32 base64url characters.
	tokenBytes = 24

	configKeyTrackerID   = "tracker_id"
	configKeyDevice      = "device"
	configKeyDateRange   = "date_range"
	configKeyDimensions  = "dimensions"
	configKeyType        = "type"
	configKeySnapshotKey = "snapshot_key"
	configKeySnapshot    = "snapshot"

	deviceBoth = "both"
	brandedAll = "all"
)

// tokenPattern is the exact shape of a raw embed token (spec 5.2 A.1).
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

// errEmbedNotFound is the single answer for malformed, unknown, revoked and
// archived tokens, so token existence cannot be probed.
var errEmbedNotFound = fmt.Errorf("%w: embed not found", domain.ErrNotFound)

// configAllowlist lists the config keys each widget accepts (D8).
var configAllowlist = map[WidgetType][]string{
	WidgetRankOverview:  {configKeyTrackerID, configKeyDevice},
	WidgetSearchConsole: {configKeyDateRange, configKeyDimensions, configKeyType},
	WidgetSerpResults:   {configKeySnapshotKey, configKeySnapshot},
}

var (
	validDevices    = []string{"desktop", "mobile", deviceBoth}
	validDatePreset = []string{"last_7_days", "last_28_days", "last_3_months", "last_6_months", "last_12_months", "last_16_months"}
	validGSCDims    = []string{"query", "page", "country", "device", "date", "searchAppearance"}
	validGSCTypes   = []string{"web", "discover", "news", "googleNews", "image", "video"}
	// Search Console filters every listed dimension except date.
	validFilterDims  = []string{"query", "page", "country", "device", "searchAppearance"}
	validOperators   = []string{"equals", "notEquals", "contains", "notContains"}
	validBrandValues = []string{brandedAll, "branded", "non_branded"}
	writePrefixes    = []string{"create_", "update_", "delete_", "save_", "run_", "trigger_", "revoke_", "submit_", "import_"}
	writeActions     = []string{"save_keywords", "run_rank_check", "run_audit", "write"}
)

// ServiceDeps wires the embed service. Repo, Projects and Now are required.
// A nil Data reads as not configured, a nil Limiter gets the 60 per 60s
// default on Now, and a nil Rand falls back to crypto/rand.
type ServiceDeps struct {
	Repo      EmbedRepository
	Projects  ProjectGetter
	Data      EmbedDataReader
	Snapshots SnapshotResolver
	Limiter   *RateLimiter
	Now       func() time.Time
	Rand      io.Reader
}

// Service owns embed management and the read-only data dispatch.
type Service struct {
	repo      EmbedRepository
	projects  ProjectGetter
	data      EmbedDataReader
	snapshots SnapshotResolver
	limiter   *RateLimiter
	now       func() time.Time
	rand      io.Reader
}

// NewService builds an embed Service. It panics when a required dependency is
// missing, because that is a wiring bug in a composition root.
func NewService(deps ServiceDeps) *Service {
	if deps.Repo == nil || deps.Projects == nil || deps.Now == nil {
		panic("embeds: NewService requires Repo, Projects and Now")
	}
	s := &Service{
		repo:      deps.Repo,
		projects:  deps.Projects,
		data:      deps.Data,
		snapshots: deps.Snapshots,
		limiter:   deps.Limiter,
		now:       deps.Now,
		rand:      deps.Rand,
	}
	if s.data == nil {
		s.data = NewDataReader(nil, nil)
	}
	if s.limiter == nil {
		s.limiter = NewRateLimiter(DefaultRateLimit, DefaultRateWindow, deps.Now)
	}
	if s.rand == nil {
		s.rand = rand.Reader
	}
	return s
}

// hashToken returns the lowercase hex SHA-256 of a raw token. It duplicates
// reports.HashToken on purpose: sibling app packages do not import each other.
func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *Service) stamp() time.Time {
	return s.now().UTC().Truncate(time.Microsecond)
}

func (s *Service) requireProject(ctx context.Context, projectID uuid.UUID) error {
	_, err := s.projects.Get(ctx, projectID, false)
	return err
}

func validateTitle(raw string) (string, error) {
	title := strings.TrimSpace(domain.SanitizeNUL(raw))
	n := utf8.RuneCountInString(title)
	if n == 0 {
		return "", fmt.Errorf("%w: embed title is required", domain.ErrValidation)
	}
	if n > MaxTitleRunes {
		return "", fmt.Errorf("%w: embed title is %d characters, over the %d-character limit", domain.ErrValidation, n, MaxTitleRunes)
	}
	return title, nil
}

// Create validates the input, mints a 192-bit token and stores only its hash.
// The raw token is returned once, in the result, and never stored or logged.
func (s *Service) Create(ctx context.Context, in CreateInput) (CreateResult, error) {
	w, err := ParseWidgetType(string(in.WidgetType))
	if err != nil {
		return CreateResult{}, err
	}
	title, err := validateTitle(in.Title)
	if err != nil {
		return CreateResult{}, err
	}
	if err := s.requireProject(ctx, in.ProjectID); err != nil {
		return CreateResult{}, err
	}
	cfg, err := s.buildConfig(ctx, in.ProjectID, w, in.Config)
	if err != nil {
		return CreateResult{}, err
	}

	raw := make([]byte, tokenBytes)
	if _, err := io.ReadFull(s.rand, raw); err != nil {
		return CreateResult{}, fmt.Errorf("generate embed token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	id, err := uuid.NewRandomFromReader(s.rand)
	if err != nil {
		return CreateResult{}, fmt.Errorf("generate embed id: %w", err)
	}

	stored, err := s.repo.Insert(ctx, Embed{
		ID:         id,
		ProjectID:  in.ProjectID,
		WidgetType: w,
		Title:      title,
		Config:     cfg,
		CreatedAt:  s.stamp(),
	}, hashToken(token))
	if err != nil {
		return CreateResult{}, err
	}
	return CreateResult{Embed: ViewOf(stored), Token: token, EmbedURL: "/e/" + token}, nil
}

// buildConfig enforces the per-widget allowlist and value rules, freezes a
// snapshot_key into config.snapshot, and caps the encoded size. The result is
// normalized to plain JSON values.
func (s *Service) buildConfig(ctx context.Context, projectID uuid.UUID, w WidgetType, in map[string]any) (map[string]any, error) {
	allowed := configAllowlist[w]
	cfg := make(map[string]any, len(in)+1)
	for k, v := range in {
		if !slices.Contains(allowed, k) {
			return nil, fmt.Errorf("%w: config key %q is not allowed for widget %s (allowed: %s)",
				domain.ErrValidation, k, w, strings.Join(allowed, ", "))
		}
		cfg[k] = v
	}

	switch w {
	case WidgetRankOverview:
		tracker, err := configTrackerID(cfg)
		if err != nil {
			return nil, err
		}
		if tracker != nil {
			cfg[configKeyTrackerID] = tracker.String()
		}
		device, err := configString(cfg, configKeyDevice)
		if err != nil {
			return nil, err
		}
		if device != "" && !slices.Contains(validDevices, device) {
			return nil, fmt.Errorf("%w: config device must be one of %s", domain.ErrValidation, strings.Join(validDevices, ", "))
		}
		if device != "" {
			cfg[configKeyDevice] = device
		} else {
			delete(cfg, configKeyDevice)
		}
		if tracker == nil {
			delete(cfg, configKeyTrackerID)
		}
	case WidgetSearchConsole:
		if _, err := ParseSearchConsoleQuery(url.Values{}, cfg); err != nil {
			return nil, err
		}
	case WidgetSerpResults:
		if v, ok := cfg[configKeySnapshot]; ok {
			if _, isObject := v.(map[string]any); !isObject {
				return nil, fmt.Errorf("%w: config snapshot must be an object", domain.ErrValidation)
			}
		}
		key, err := configString(cfg, configKeySnapshotKey)
		if err != nil {
			return nil, err
		}
		if _, present := cfg[configKeySnapshotKey]; present {
			if key == "" || s.snapshots == nil {
				return nil, fmt.Errorf("%w: config snapshot_key does not match a stored SERP result", domain.ErrValidation)
			}
			snap, found, err := s.snapshots.ResolveSerpSnapshot(ctx, projectID, key)
			if err != nil {
				return nil, err
			}
			if !found || snap == nil {
				return nil, fmt.Errorf("%w: config snapshot_key does not match a stored SERP result for this project (results expire after 1 hour)", domain.ErrValidation)
			}
			cfg[configKeySnapshotKey] = key
			cfg[configKeySnapshot] = snap
		}
	}

	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: config is not valid JSON: %v", domain.ErrValidation, err)
	}
	if len(b) > MaxConfigJSONBytes {
		return nil, fmt.Errorf("%w: config is %d bytes, over the %d-byte limit", domain.ErrValidation, len(b), MaxConfigJSONBytes)
	}
	out := map[string]any{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%w: config is not valid JSON: %v", domain.ErrValidation, err)
	}
	return sanitizeJSONValue(out).(map[string]any), nil
}

// sanitizeJSONValue strips NUL from every string and key of a decoded JSON
// value, so both backends store the same config (PostgreSQL jsonb rejects NUL).
func sanitizeJSONValue(v any) any {
	switch t := v.(type) {
	case string:
		return domain.SanitizeNUL(t)
	case []any:
		for i := range t {
			t[i] = sanitizeJSONValue(t[i])
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[domain.SanitizeNUL(k)] = sanitizeJSONValue(val)
		}
		return out
	default:
		return v
	}
}

// configString reads an optional string config value; any other type is invalid.
func configString(cfg map[string]any, key string) (string, error) {
	v, ok := cfg[key]
	if !ok || v == nil {
		return "", nil
	}
	str, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%w: config %s must be a string", domain.ErrValidation, key)
	}
	return strings.TrimSpace(str), nil
}

func configTrackerID(cfg map[string]any) (*uuid.UUID, error) {
	raw, err := configString(cfg, configKeyTrackerID)
	if err != nil || raw == "" {
		return nil, err
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: config tracker_id must be a UUID", domain.ErrValidation)
	}
	return &id, nil
}

// List returns the project's embeds. Views never carry a token or its hash.
func (s *Service) List(ctx context.Context, projectID uuid.UUID, includeRevoked bool) ([]EmbedView, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.repo.List(ctx, projectID, includeRevoked)
	if err != nil {
		return nil, err
	}
	out := make([]EmbedView, 0, len(rows))
	for _, e := range rows {
		out = append(out, ViewOf(e))
	}
	return out, nil
}

// Revoke disables an embed. It is idempotent and keeps the first revoked_at.
func (s *Service) Revoke(ctx context.Context, projectID, embedID uuid.UUID) (EmbedView, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return EmbedView{}, err
	}
	e, err := s.repo.Revoke(ctx, projectID, embedID, s.stamp())
	if err != nil {
		return EmbedView{}, err
	}
	return ViewOf(e), nil
}

// ResolveActiveToken shape-checks raw before any repository call and returns
// the active embed and the token hash. Malformed, unknown, revoked and
// archived tokens all answer the same domain.ErrNotFound.
func (s *Service) ResolveActiveToken(ctx context.Context, raw string) (Embed, string, error) {
	if !tokenPattern.MatchString(raw) {
		return Embed{}, "", errEmbedNotFound
	}
	hash := hashToken(raw)
	e, err := s.repo.GetActiveByTokenHash(ctx, hash)
	if errors.Is(err, domain.ErrNotFound) {
		return Embed{}, "", errEmbedNotFound
	}
	if err != nil {
		return Embed{}, "", err
	}
	return e, hash, nil
}

// AllowData applies the per-token-hash sliding-window limit to /e/{token}/data.
func (s *Service) AllowData(tokenHash string) bool {
	return s.limiter.Allow(tokenHash)
}

// HostConfig builds the page data block. The frozen SERP snapshot stays out of
// the page; the widget reads it through data_url.
func (s *Service) HostConfig(e Embed, raw string) EmbedHostConfig {
	cfg := make(map[string]any, len(e.Config))
	for k, v := range e.Config {
		if k == configKeySnapshot {
			continue
		}
		cfg[k] = v
	}
	return EmbedHostConfig{
		Mode:       "embed",
		ReadOnly:   true,
		Token:      raw,
		EmbedID:    e.ID,
		WidgetType: e.WidgetType,
		Title:      e.Title,
		DataURL:    "/e/" + raw + "/data",
		Config:     cfg,
	}
}

// ClassifyAction gates a data action (spec 5.2 B.3): write, mutating and paid
// actions are ErrActionForbidden, another widget's action is
// ErrWidgetMismatch, and anything else outside the three widget actions is
// ErrActionNotFound.
func ClassifyAction(action string, w WidgetType) error {
	a := strings.TrimSpace(action)
	lower := strings.ToLower(a)
	if slices.Contains(writeActions, lower) {
		return ErrActionForbidden
	}
	for _, p := range writePrefixes {
		if strings.HasPrefix(lower, p) {
			return ErrActionForbidden
		}
	}
	if aw := WidgetType(a); aw.valid() {
		if aw != w {
			return ErrWidgetMismatch
		}
		return nil
	}
	return ErrActionNotFound
}

// ReadOnlyDispatch serves one data read for an active embed. Classification
// runs first; every read is pinned to e.ProjectID and the project_id query
// parameter is never read. An empty action means the embed's widget.
func (s *Service) ReadOnlyDispatch(ctx context.Context, e Embed, action string, q url.Values) (any, error) {
	action = strings.TrimSpace(action)
	if action == "" {
		action = string(e.WidgetType)
	}
	if err := ClassifyAction(action, e.WidgetType); err != nil {
		return nil, err
	}
	switch e.WidgetType {
	case WidgetRankOverview:
		rq, err := parseRankOverviewQuery(q, e.Config)
		if err != nil {
			return nil, err
		}
		return s.data.ReadRankOverview(ctx, e.ProjectID, rq)
	case WidgetSearchConsole:
		gq, err := ParseSearchConsoleQuery(q, e.Config)
		if err != nil {
			return nil, err
		}
		return s.data.ReadSearchConsolePerformance(ctx, e.ProjectID, gq)
	case WidgetSerpResults:
		limit, err := parseStrictLimit(q.Get("limit"))
		if err != nil {
			return nil, err
		}
		offset, err := parseNonNegative(q.Get("offset"), "offset")
		if err != nil {
			return nil, err
		}
		return s.data.ReadSerpResults(ctx, e.ProjectID, e.Config, SerpResultsQuery{Limit: limit, Offset: offset})
	default:
		return nil, ErrActionNotFound
	}
}

// parseRankOverviewQuery reads tracker_id, device, limit and offset. A
// tracker_id in the embed config pins the tracker; the query cannot change it.
func parseRankOverviewQuery(q url.Values, cfg map[string]any) (RankOverviewQuery, error) {
	var out RankOverviewQuery
	pinned, err := configTrackerID(cfg)
	if err != nil {
		return out, err
	}
	out.TrackerID = pinned
	if pinned == nil {
		if raw := strings.TrimSpace(q.Get("tracker_id")); raw != "" {
			id, err := uuid.Parse(raw)
			if err != nil {
				return out, fmt.Errorf("%w: tracker_id must be a UUID", domain.ErrValidation)
			}
			out.TrackerID = &id
		}
	}
	device := strings.TrimSpace(q.Get("device"))
	if device == "" {
		if device, err = configString(cfg, configKeyDevice); err != nil {
			return out, err
		}
	}
	if device == "" {
		device = deviceBoth
	}
	if !slices.Contains(validDevices, device) {
		return out, fmt.Errorf("%w: device must be one of %s", domain.ErrValidation, strings.Join(validDevices, ", "))
	}
	out.Device = device
	if out.Limit, err = parseStrictLimit(q.Get("limit")); err != nil {
		return out, err
	}
	if out.Offset, err = parseNonNegative(q.Get("offset"), "offset"); err != nil {
		return out, err
	}
	return out, nil
}

// parseStrictLimit accepts 1..MaxQueryLimit and defaults to DefaultQueryLimit.
func parseStrictLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultQueryLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > MaxQueryLimit {
		return 0, fmt.Errorf("%w: limit must be between 1 and %d", domain.ErrValidation, MaxQueryLimit)
	}
	return n, nil
}

func parseNonNegative(raw, name string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", domain.ErrValidation, name)
	}
	return n, nil
}

// ParseSearchConsoleQuery parses the read-only SearchConsoleWidget query
// (spec 5.2 B.4, D26). defaults supplies date_range, dimensions and type when
// the query omits them. filters is URL-encoded JSON; dimensions is
// comma-separated; limit defaults to DefaultQueryLimit and is clamped to
// MaxQueryLimit. The combined dimension filter count (explicit filters plus
// the page and brandedClassification filters they imply) is capped at
// MaxGSCFilters. Position and impression bounds are post-query metric filters
// in the GSC reader, not Search Console dimension filters, so they do not
// count. Violations answer domain.ErrValidation.
func ParseSearchConsoleQuery(q url.Values, defaults map[string]any) (SearchConsoleQuery, error) {
	var out SearchConsoleQuery
	invalid := func(format string, args ...any) (SearchConsoleQuery, error) {
		return SearchConsoleQuery{}, fmt.Errorf("%w: "+format, append([]any{domain.ErrValidation}, args...)...)
	}

	var err error
	if out.DateRange, err = queryOrDefault(q, defaults, configKeyDateRange); err != nil {
		return SearchConsoleQuery{}, err
	}
	if out.DateRange != "" && !slices.Contains(validDatePreset, out.DateRange) {
		return invalid("date_range must be one of %s", strings.Join(validDatePreset, ", "))
	}
	out.StartDate = strings.TrimSpace(q.Get("start_date"))
	out.EndDate = strings.TrimSpace(q.Get("end_date"))
	var start, end time.Time
	if out.StartDate != "" {
		if start, err = time.Parse(time.DateOnly, out.StartDate); err != nil {
			return invalid("start_date must be YYYY-MM-DD")
		}
	}
	if out.EndDate != "" {
		if end, err = time.Parse(time.DateOnly, out.EndDate); err != nil {
			return invalid("end_date must be YYYY-MM-DD")
		}
	}
	if !start.IsZero() && !end.IsZero() && start.After(end) {
		return invalid("start_date must not be after end_date")
	}

	dims, err := dimensionsOrDefault(q, defaults)
	if err != nil {
		return SearchConsoleQuery{}, err
	}
	for _, d := range dims {
		if !slices.Contains(validGSCDims, d) {
			return invalid("dimension %q is not one of %s", d, strings.Join(validGSCDims, ", "))
		}
		if slices.Contains(out.Dimensions, d) {
			return invalid("dimension %q is repeated", d)
		}
		out.Dimensions = append(out.Dimensions, d)
	}

	if out.Type, err = queryOrDefault(q, defaults, configKeyType); err != nil {
		return SearchConsoleQuery{}, err
	}
	if out.Type == "" {
		out.Type = "web"
	}
	if !slices.Contains(validGSCTypes, out.Type) {
		return invalid("type must be one of %s", strings.Join(validGSCTypes, ", "))
	}

	if raw := strings.TrimSpace(q.Get("minPosition")); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 1 {
			return invalid("minPosition must be a number of at least 1")
		}
		out.MinPosition = &v
	}
	if raw := strings.TrimSpace(q.Get("maxPosition")); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 1 {
			return invalid("maxPosition must be a number of at least 1")
		}
		out.MaxPosition = &v
	}
	if out.MinPosition != nil && out.MaxPosition != nil && *out.MinPosition > *out.MaxPosition {
		return invalid("minPosition must not exceed maxPosition")
	}
	if raw := strings.TrimSpace(q.Get("minImpressions")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			return invalid("minImpressions must be a non-negative integer")
		}
		out.MinImpressions = &v
	}

	if out.Page = strings.TrimSpace(domain.SanitizeNUL(q.Get("page"))); out.Page != "" {
		u, err := url.Parse(out.Page)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return invalid("page must be an absolute http or https URL")
		}
	}

	if raw := strings.TrimSpace(q.Get("filters")); raw != "" {
		var filters []DimensionFilter
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&filters); err != nil {
			return invalid("filters must be a JSON array of {dimension, operator, expression}")
		}
		if len(filters) > MaxGSCFilters {
			return invalid("at most %d filters are allowed", MaxGSCFilters)
		}
		for _, f := range filters {
			nf := DimensionFilter{
				Dimension:  strings.TrimSpace(f.Dimension),
				Operator:   strings.TrimSpace(f.Operator),
				Expression: domain.SanitizeNUL(f.Expression),
			}
			if !slices.Contains(validFilterDims, nf.Dimension) {
				return invalid("filter dimension %q is not one of %s", nf.Dimension, strings.Join(validFilterDims, ", "))
			}
			if !slices.Contains(validOperators, nf.Operator) {
				return invalid("filter operator %q is not one of %s", nf.Operator, strings.Join(validOperators, ", "))
			}
			if strings.TrimSpace(nf.Expression) == "" {
				return invalid("filter expression for %s must not be blank", nf.Dimension)
			}
			out.Filters = append(out.Filters, nf)
		}
	}

	out.BrandedClassification = strings.TrimSpace(q.Get("brandedClassification"))
	if out.BrandedClassification == "" {
		out.BrandedClassification = brandedAll
	}
	if !slices.Contains(validBrandValues, out.BrandedClassification) {
		return invalid("brandedClassification must be one of %s", strings.Join(validBrandValues, ", "))
	}

	total := len(out.Filters)
	if out.Page != "" {
		total++
	}
	if out.BrandedClassification != brandedAll {
		total++
	}
	if total > MaxGSCFilters {
		return invalid("%d Search Console filters requested (filters, page and brandedClassification combined); at most %d are allowed", total, MaxGSCFilters)
	}

	if out.StartRow, err = parseNonNegative(q.Get("startRow"), "startRow"); err != nil {
		return SearchConsoleQuery{}, err
	}
	out.Limit = DefaultQueryLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return invalid("limit must be a positive integer")
		}
		out.Limit = min(n, MaxQueryLimit)
	}
	return out, nil
}

// queryOrDefault returns the trimmed query value for key, else the config default.
func queryOrDefault(q url.Values, defaults map[string]any, key string) (string, error) {
	if v := strings.TrimSpace(q.Get(key)); v != "" {
		return v, nil
	}
	return configString(defaults, key)
}

// dimensionsOrDefault splits the comma-separated dimensions query value, else
// reads the config default (a comma-separated string or a string array).
func dimensionsOrDefault(q url.Values, defaults map[string]any) ([]string, error) {
	if raw := strings.TrimSpace(q.Get(configKeyDimensions)); raw != "" {
		return splitDimensions(raw)
	}
	switch v := defaults[configKeyDimensions].(type) {
	case nil:
		return nil, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		return splitDimensions(v)
	case []string:
		return trimDimensions(v)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: config dimensions must be strings", domain.ErrValidation)
			}
			out = append(out, str)
		}
		return trimDimensions(out)
	default:
		return nil, fmt.Errorf("%w: config dimensions must be a string array", domain.ErrValidation)
	}
}

func splitDimensions(raw string) ([]string, error) {
	return trimDimensions(strings.Split(raw, ","))
}

func trimDimensions(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, d := range in {
		d = strings.TrimSpace(d)
		if d == "" {
			return nil, fmt.Errorf("%w: dimensions must not contain a blank entry", domain.ErrValidation)
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
