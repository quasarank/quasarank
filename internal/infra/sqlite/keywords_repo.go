package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	sqKeywordsWriteChunkSize   = 500
	sqKeywordsMetricsChunkSize = 100
	sqKeywordsDetachChunkSize  = 250
)

// KeywordsRepository implements keywords.Repository over SQLite using dual-pool WAL isolation.
type KeywordsRepository struct {
	db *DB
}

var _ keywords.Repository = (*KeywordsRepository)(nil)

// NewKeywordsRepository constructs a SQLite-backed keywords.Repository.
func NewKeywordsRepository(db *DB) keywords.Repository {
	return &KeywordsRepository{db: db}
}

func verifyActiveProjectSQLite(ctx context.Context, q sqlQuerier, projectID uuid.UUID) error {
	if projectID == uuid.Nil {
		return fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	var id string
	if err := q.QueryRowContext(ctx, `
		SELECT id FROM projects WHERE id = ? AND archived_at IS NULL
	`, projectID.String()).Scan(&id); err != nil {
		return MapError(err, "project not found")
	}
	return nil
}

func normalizeKeywordSQLite(raw string) (string, error) {
	kw := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	n := utf8.RuneCountInString(kw)
	if n < 1 || n > 255 {
		return "", fmt.Errorf("%w: keyword must be 1..255 characters", domain.ErrValidation)
	}
	return kw, nil
}

func normalizeLanguageCodeSQLite(raw string) (string, error) {
	lang := strings.TrimSpace(domain.SanitizeNUL(raw))
	n := utf8.RuneCountInString(lang)
	if n < 2 || n > 10 {
		return "", fmt.Errorf("%w: language_code must be 2..10 characters", domain.ErrValidation)
	}
	return lang, nil
}

func normalizeTagNameSQLite(raw string) (string, string, error) {
	clean := domain.SanitizeNUL(raw)
	name := strings.Join(strings.Fields(clean), " ")
	n := utf8.RuneCountInString(name)
	if n < 1 || n > 64 {
		return "", "", fmt.Errorf("%w: tag name must be 1..64 characters", domain.ErrValidation)
	}
	return name, strings.ToLower(name), nil
}

func escapeLikeTermSQLite(raw string) string {
	s := strings.ToLower(domain.SanitizeNUL(raw))
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return "%" + s + "%"
}

func resolveKeywordsOrderBySQLite(sortField, sortOrder string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(sortField))
	if f == "" {
		f = "created_at"
	}
	o := strings.ToLower(strings.TrimSpace(sortOrder))
	if o == "" {
		o = "desc"
	}
	var dir string
	switch o {
	case "asc":
		dir = "ASC"
	case "desc":
		dir = "DESC"
	default:
		return "", fmt.Errorf("%w: unsupported sort order %q", domain.ErrValidation, sortOrder)
	}

	switch f {
	case "created_at":
		return fmt.Sprintf("sk.created_at %s, sk.id ASC", dir), nil
	case "keyword":
		return fmt.Sprintf("sk.keyword %s, sk.id ASC", dir), nil
	case "search_volume":
		return fmt.Sprintf("km.search_volume %s NULLS LAST, sk.id ASC", dir), nil
	case "cpc":
		return fmt.Sprintf("km.cpc %s NULLS LAST, sk.id ASC", dir), nil
	case "competition":
		return fmt.Sprintf("km.competition %s NULLS LAST, sk.id ASC", dir), nil
	case "keyword_difficulty":
		return fmt.Sprintf("km.keyword_difficulty %s NULLS LAST, sk.id ASC", dir), nil
	case "fetched_at":
		return fmt.Sprintf("km.fetched_at %s NULLS LAST, sk.id ASC", dir), nil
	default:
		return "", fmt.Errorf("%w: unsupported sort field %q", domain.ErrValidation, sortField)
	}
}

func parseMonthlySearchesSQLite(ns sql.NullString) ([]keywords.MonthlySearchPoint, error) {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return make([]keywords.MonthlySearchPoint, 0), nil
	}
	var pts []keywords.MonthlySearchPoint
	if err := json.Unmarshal([]byte(ns.String), &pts); err != nil {
		return nil, fmt.Errorf("%w: unmarshal monthly_searches: %v", domain.ErrDatabase, err)
	}
	if pts == nil {
		pts = make([]keywords.MonthlySearchPoint, 0)
	}
	return pts, nil
}

func marshalMonthlySearchesSQLite(pts []keywords.MonthlySearchPoint) (string, error) {
	if len(pts) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(pts)
	if err != nil {
		return "", fmt.Errorf("%w: marshal monthly_searches: %v", domain.ErrValidation, err)
	}
	cleaned := domain.SanitizeNULJSON(raw)
	if len(cleaned) == 0 {
		return "[]", nil
	}
	return string(cleaned), nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func nullIntPtrSQLite(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func nullFloat64PtrSQLite(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

func nullableIntArgSQLite(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableFloat64ArgSQLite(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

type normalizedTagSQLite struct {
	name string
	norm string
}

func dedupeNormalizedTagsSQLite(raw []string) ([]normalizedTagSQLite, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]normalizedTagSQLite, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		name, norm, err := normalizeTagNameSQLite(r)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, normalizedTagSQLite{name: name, norm: norm})
	}
	return out, nil
}

func dedupeUUIDsSQLite(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]uuid.UUID, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if id == uuid.Nil {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func scanSavedKeywordRowSQLite(s rowScanner) (keywords.SavedKeywordRow, error) {
	var (
		idStr        string
		projIDStr    string
		kw           string
		locCode      int
		langCode     string
		createdStr   string
		searchVolume sql.NullInt64
		cpc          sql.NullFloat64
		competition  sql.NullFloat64
		kd           sql.NullInt64
		intent       sql.NullString
		monthlyRaw   sql.NullString
		fetchedRaw   sql.NullString
	)
	if err := s.Scan(
		&idStr,
		&projIDStr,
		&kw,
		&locCode,
		&langCode,
		&createdStr,
		&searchVolume,
		&cpc,
		&competition,
		&kd,
		&intent,
		&monthlyRaw,
		&fetchedRaw,
	); err != nil {
		return keywords.SavedKeywordRow{}, MapError(err, "")
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return keywords.SavedKeywordRow{}, fmt.Errorf("%w: parse saved_keyword id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return keywords.SavedKeywordRow{}, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return keywords.SavedKeywordRow{}, fmt.Errorf("%w: parse created_at: %v", domain.ErrDatabase, err)
	}
	fetchedAt, err := ParseNullTime(fetchedRaw)
	if err != nil {
		return keywords.SavedKeywordRow{}, fmt.Errorf("%w: parse fetched_at: %v", domain.ErrDatabase, err)
	}
	pts, err := parseMonthlySearchesSQLite(monthlyRaw)
	if err != nil {
		return keywords.SavedKeywordRow{}, err
	}

	return keywords.SavedKeywordRow{
		ID:                id,
		ProjectID:         projID,
		Keyword:           kw,
		LocationCode:      locCode,
		LanguageCode:      langCode,
		CreatedAt:         createdAt,
		SearchVolume:      nullIntPtrSQLite(searchVolume),
		CPC:               nullFloat64PtrSQLite(cpc),
		Competition:       nullFloat64PtrSQLite(competition),
		KeywordDifficulty: nullIntPtrSQLite(kd),
		Intent:            nullStringPtr(intent),
		MonthlySearches:   pts,
		FetchedAt:         fetchedAt,
		Tags:              make([]keywords.SavedKeywordTag, 0),
	}, nil
}

func scanSavedKeywordTagSQLite(s rowScanner) (keywords.SavedKeywordTag, error) {
	var (
		idStr      string
		projIDStr  string
		name       string
		normName   string
		color      sql.NullString
		createdStr string
	)
	if err := s.Scan(&idStr, &projIDStr, &name, &normName, &color, &createdStr); err != nil {
		return keywords.SavedKeywordTag{}, MapError(err, "tag not found")
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("%w: parse tag id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("%w: parse tag project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("%w: parse tag created_at: %v", domain.ErrDatabase, err)
	}
	return keywords.SavedKeywordTag{
		ID:             id,
		ProjectID:      projID,
		Name:           name,
		NormalizedName: normName,
		Color:          nullStringPtr(color),
		CreatedAt:      createdAt,
	}, nil
}

// ListSavedKeywords lists paginated saved keywords joined with national metrics and tags.
func (r *KeywordsRepository) ListSavedKeywords(ctx context.Context, filter keywords.SavedKeywordListFilter) (keywords.SavedKeywordListPage, error) {
	readDB := r.db.ReadDB()
	if err := verifyActiveProjectSQLite(ctx, readDB, filter.ProjectID); err != nil {
		return keywords.SavedKeywordListPage{}, err
	}

	orderBy, err := resolveKeywordsOrderBySQLite(filter.Sort, filter.Order)
	if err != nil {
		return keywords.SavedKeywordListPage{}, err
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 500 {
		pageSize = 500
	}
	offset := (page - 1) * pageSize

	whereClauses := []string{"sk.project_id = ?"}
	args := []any{filter.ProjectID.String()}

	if s := strings.TrimSpace(domain.SanitizeNUL(filter.Search)); s != "" {
		whereClauses = append(whereClauses, `LOWER(sk.keyword) LIKE ? ESCAPE '\'`)
		args = append(args, escapeLikeTermSQLite(s))
	}
	for _, term := range filter.IncludeTerms {
		t := strings.TrimSpace(domain.SanitizeNUL(term))
		if t == "" {
			continue
		}
		whereClauses = append(whereClauses, `LOWER(sk.keyword) LIKE ? ESCAPE '\'`)
		args = append(args, escapeLikeTermSQLite(t))
	}
	for _, term := range filter.ExcludeTerms {
		t := strings.TrimSpace(domain.SanitizeNUL(term))
		if t == "" {
			continue
		}
		whereClauses = append(whereClauses, `NOT (LOWER(sk.keyword) LIKE ? ESCAPE '\')`)
		args = append(args, escapeLikeTermSQLite(t))
	}
	if filter.MinVolume != nil {
		whereClauses = append(whereClauses, "km.search_volume >= ?")
		args = append(args, *filter.MinVolume)
	}
	if filter.MaxVolume != nil {
		whereClauses = append(whereClauses, "km.search_volume <= ?")
		args = append(args, *filter.MaxVolume)
	}
	if filter.MinCPC != nil {
		whereClauses = append(whereClauses, "km.cpc >= ?")
		args = append(args, *filter.MinCPC)
	}
	if filter.MaxCPC != nil {
		whereClauses = append(whereClauses, "km.cpc <= ?")
		args = append(args, *filter.MaxCPC)
	}
	if filter.MinDifficulty != nil {
		whereClauses = append(whereClauses, "km.keyword_difficulty >= ?")
		args = append(args, *filter.MinDifficulty)
	}
	if filter.MaxDifficulty != nil {
		whereClauses = append(whereClauses, "km.keyword_difficulty <= ?")
		args = append(args, *filter.MaxDifficulty)
	}

	tagIDs := dedupeUUIDsSQLite(filter.TagIDs)
	var tagNorms []string
	if len(filter.TagNames) > 0 {
		seenNorm := make(map[string]struct{}, len(filter.TagNames))
		for _, raw := range filter.TagNames {
			clean := strings.Join(strings.Fields(domain.SanitizeNUL(raw)), " ")
			if clean == "" {
				continue
			}
			norm := strings.ToLower(clean)
			if _, dup := seenNorm[norm]; dup {
				continue
			}
			seenNorm[norm] = struct{}{}
			tagNorms = append(tagNorms, norm)
		}
	}
	if len(tagIDs) > 0 || len(tagNorms) > 0 {
		var tagPreds []string
		if len(tagIDs) > 0 {
			tagPreds = append(tagPreds, "t.id IN ("+sqlPlaceholders(len(tagIDs))+")")
			for _, id := range tagIDs {
				args = append(args, id.String())
			}
		}
		if len(tagNorms) > 0 {
			tagPreds = append(tagPreds, "t.normalized_name IN ("+sqlPlaceholders(len(tagNorms))+")")
			for _, norm := range tagNorms {
				args = append(args, norm)
			}
		}
		whereClauses = append(whereClauses, `EXISTS (
			SELECT 1
			FROM saved_keyword_tag_assignments a
			JOIN saved_keyword_tags t ON t.id = a.tag_id
			WHERE a.saved_keyword_id = sk.id
			  AND t.project_id = sk.project_id
			  AND (`+strings.Join(tagPreds, " OR ")+`)
		)`)
	}

	fromJoin := `
		FROM saved_keywords sk
		LEFT JOIN keyword_metrics km
		  ON km.project_id = sk.project_id
		 AND km.keyword = sk.keyword
		 AND km.location_code = sk.location_code
		 AND km.language_code = sk.language_code
	`
	whereSQL := " WHERE " + strings.Join(whereClauses, " AND ")

	var totalCount int
	if err := readDB.QueryRowContext(ctx, `SELECT COUNT(*) `+fromJoin+whereSQL, args...).Scan(&totalCount); err != nil {
		return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: count saved keywords: %w", MapError(err, ""))
	}

	selectArgs := append(append([]any(nil), args...), pageSize, offset)
	selectSQL := `
		SELECT sk.id, sk.project_id, sk.keyword, sk.location_code, sk.language_code, sk.created_at,
		       km.search_volume, km.cpc, km.competition, km.keyword_difficulty, km.intent,
		       km.monthly_searches, km.fetched_at
	` + fromJoin + whereSQL + ` ORDER BY ` + orderBy + ` LIMIT ? OFFSET ?`

	rows, err := readDB.QueryContext(ctx, selectSQL, selectArgs...)
	if err != nil {
		return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: list saved keywords: %w", MapError(err, ""))
	}
	defer func() { _ = rows.Close() }()

	resultRows := make([]keywords.SavedKeywordRow, 0)
	rowIDStrs := make([]string, 0)
	rowIdxByID := make(map[uuid.UUID]int)

	for rows.Next() {
		row, err := scanSavedKeywordRowSQLite(rows)
		if err != nil {
			return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: scan saved keyword: %w", err)
		}
		rowIdxByID[row.ID] = len(resultRows)
		rowIDStrs = append(rowIDStrs, row.ID.String())
		resultRows = append(resultRows, row)
	}
	if err := rows.Err(); err != nil {
		return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: iterate saved keywords: %w", MapError(err, ""))
	}
	_ = rows.Close()

	if len(rowIDStrs) > 0 {
		for start := 0; start < len(rowIDStrs); start += sqKeywordsWriteChunkSize {
			end := min(start+sqKeywordsWriteChunkSize, len(rowIDStrs))
			chunk := rowIDStrs[start:end]

			tagArgs := make([]any, 0, len(chunk)+1)
			tagArgs = append(tagArgs, filter.ProjectID.String())
			for _, idStr := range chunk {
				tagArgs = append(tagArgs, idStr)
			}

			tagRows, err := readDB.QueryContext(ctx, `
				SELECT a.saved_keyword_id, t.id, t.project_id, t.name, t.normalized_name, t.color, t.created_at
				FROM saved_keyword_tag_assignments a
				JOIN saved_keyword_tags t ON t.id = a.tag_id
				WHERE t.project_id = ?
				  AND a.saved_keyword_id IN (`+sqlPlaceholders(len(chunk))+`)
				ORDER BY t.normalized_name ASC, t.id ASC
			`, tagArgs...)
			if err != nil {
				return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: load row tags: %w", MapError(err, ""))
			}
			for tagRows.Next() {
				var (
					kwIDStr    string
					idStr      string
					projIDStr  string
					name       string
					normName   string
					color      sql.NullString
					createdStr string
				)
				if err := tagRows.Scan(&kwIDStr, &idStr, &projIDStr, &name, &normName, &color, &createdStr); err != nil {
					_ = tagRows.Close()
					return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: scan row tag: %w", MapError(err, ""))
				}
				kwID, err := uuid.Parse(kwIDStr)
				if err != nil {
					_ = tagRows.Close()
					return keywords.SavedKeywordListPage{}, fmt.Errorf("%w: parse saved_keyword_id %q: %v", domain.ErrDatabase, kwIDStr, err)
				}
				tgID, err := uuid.Parse(idStr)
				if err != nil {
					_ = tagRows.Close()
					return keywords.SavedKeywordListPage{}, fmt.Errorf("%w: parse tag id %q: %v", domain.ErrDatabase, idStr, err)
				}
				tgProjID, err := uuid.Parse(projIDStr)
				if err != nil {
					_ = tagRows.Close()
					return keywords.SavedKeywordListPage{}, fmt.Errorf("%w: parse tag project_id %q: %v", domain.ErrDatabase, projIDStr, err)
				}
				tgCreated, err := ParseTime(createdStr)
				if err != nil {
					_ = tagRows.Close()
					return keywords.SavedKeywordListPage{}, fmt.Errorf("%w: parse tag created_at: %v", domain.ErrDatabase, err)
				}
				if idx, ok := rowIdxByID[kwID]; ok {
					resultRows[idx].Tags = append(resultRows[idx].Tags, keywords.SavedKeywordTag{
						ID:             tgID,
						ProjectID:      tgProjID,
						Name:           name,
						NormalizedName: normName,
						Color:          nullStringPtr(color),
						CreatedAt:      tgCreated,
					})
				}
			}
			if err := tagRows.Err(); err != nil {
				_ = tagRows.Close()
				return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: iterate row tags: %w", MapError(err, ""))
			}
			_ = tagRows.Close()
		}
	}

	tagSummaries, err := listTagsSQLite(ctx, readDB, filter.ProjectID)
	if err != nil {
		return keywords.SavedKeywordListPage{}, err
	}

	return keywords.SavedKeywordListPage{
		Rows:       resultRows,
		TotalCount: totalCount,
		Page:       page,
		PageSize:   pageSize,
		Tags:       tagSummaries,
	}, nil
}

// ListSavedKeywordsForRefresh returns saved keywords scoped to projectID (all when ids is empty, else only matching ids).
func (r *KeywordsRepository) ListSavedKeywordsForRefresh(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) ([]keywords.SavedKeywordRow, error) {
	readDB := r.db.ReadDB()
	if err := verifyActiveProjectSQLite(ctx, readDB, projectID); err != nil {
		return nil, err
	}

	baseSQL := `
		SELECT sk.id, sk.project_id, sk.keyword, sk.location_code, sk.language_code, sk.created_at,
		       km.search_volume, km.cpc, km.competition, km.keyword_difficulty, km.intent,
		       km.monthly_searches, km.fetched_at
		FROM saved_keywords sk
		LEFT JOIN keyword_metrics km
		  ON km.project_id = sk.project_id
		 AND km.keyword = sk.keyword
		 AND km.location_code = sk.location_code
		 AND km.language_code = sk.language_code
		WHERE sk.project_id = ?
	`

	out := make([]keywords.SavedKeywordRow, 0)
	if len(ids) == 0 {
		rows, err := readDB.QueryContext(ctx, baseSQL+` ORDER BY sk.created_at DESC, sk.id ASC`, projectID.String())
		if err != nil {
			return nil, fmt.Errorf("keywords: list for refresh: %w", MapError(err, ""))
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			row, err := scanSavedKeywordRowSQLite(rows)
			if err != nil {
				return nil, fmt.Errorf("keywords: scan refresh row: %w", err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("keywords: iterate refresh rows: %w", MapError(err, ""))
		}
		return out, nil
	}

	uniqueIDs := dedupeUUIDsSQLite(ids)
	if len(uniqueIDs) == 0 {
		return out, nil
	}

	for start := 0; start < len(uniqueIDs); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(uniqueIDs))
		chunk := uniqueIDs[start:end]

		args := make([]any, 0, len(chunk)+1)
		args = append(args, projectID.String())
		for _, id := range chunk {
			args = append(args, id.String())
		}
		rows, err := readDB.QueryContext(ctx, baseSQL+` AND sk.id IN (`+sqlPlaceholders(len(chunk))+`) ORDER BY sk.created_at DESC, sk.id ASC`, args...)
		if err != nil {
			return nil, fmt.Errorf("keywords: list chunk for refresh: %w", MapError(err, ""))
		}
		for rows.Next() {
			row, err := scanSavedKeywordRowSQLite(rows)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("keywords: scan refresh row: %w", err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("keywords: iterate refresh rows: %w", MapError(err, ""))
		}
		_ = rows.Close()
	}
	if len(uniqueIDs) > sqKeywordsWriteChunkSize {
		slices.SortFunc(out, func(a, b keywords.SavedKeywordRow) int {
			if a.CreatedAt.After(b.CreatedAt) {
				return -1
			}
			if a.CreatedAt.Before(b.CreatedAt) {
				return 1
			}
			return cmp.Compare(a.ID.String(), b.ID.String())
		})
	}
	return out, nil
}

// SaveKeywords persists keywords, optional tags (append or replace), and optional national metrics in one transaction.
func (r *KeywordsRepository) SaveKeywords(ctx context.Context, in keywords.SaveKeywordsBatchInput) ([]uuid.UUID, error) {
	if in.ProjectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if len(in.Keywords) == 0 {
		return nil, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	if in.LocationCode <= 0 {
		return nil, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
	}
	lang, err := normalizeLanguageCodeSQLite(in.LanguageCode)
	if err != nil {
		return nil, err
	}

	uniqueKWs := make([]string, 0, len(in.Keywords))
	seenKWs := make(map[string]struct{}, len(in.Keywords))
	for _, raw := range in.Keywords {
		kw, err := normalizeKeywordSQLite(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seenKWs[kw]; dup {
			continue
		}
		seenKWs[kw] = struct{}{}
		uniqueKWs = append(uniqueKWs, kw)
	}

	tags, err := dedupeNormalizedTagsSQLite(in.TagNames)
	if err != nil {
		return nil, err
	}

	tagMode := strings.ToLower(strings.TrimSpace(in.TagMode))
	if tagMode == "" {
		tagMode = "append"
	}
	if tagMode != "append" && tagMode != "replace" {
		return nil, fmt.Errorf("%w: unsupported tag_mode %q", domain.ErrValidation, in.TagMode)
	}
	if tagMode == "replace" && len(tags) == 0 {
		return nil, fmt.Errorf("%w: tag_mode replace requires at least one tag", domain.ErrValidation)
	}

	metrics := make([]keywords.KeywordMetricUpsert, 0, len(in.Metrics))
	for _, m := range in.Metrics {
		if m.LocationCode == 0 {
			m.LocationCode = in.LocationCode
		}
		if strings.TrimSpace(domain.SanitizeNUL(m.LanguageCode)) == "" {
			m.LanguageCode = lang
		}
		metrics = append(metrics, m)
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("keywords: begin save tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, in.ProjectID); err != nil {
		return nil, err
	}

	projIDStr := in.ProjectID.String()
	nowStr := FormatTime(time.Now().UTC())

	// Insert saved keywords in 500-row chunks.
	for start := 0; start < len(uniqueKWs); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(uniqueKWs))
		chunk := uniqueKWs[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO saved_keywords (id, project_id, keyword, location_code, language_code, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, kw := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?,?,?)")
			args = append(args, uuid.NewString(), projIDStr, kw, in.LocationCode, lang, nowStr)
		}
		b.WriteString(` ON CONFLICT (project_id, keyword, location_code, language_code) DO NOTHING`)
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return nil, fmt.Errorf("keywords: insert saved keywords: %w", MapError(err, ""))
		}
	}

	// Fetch back IDs for all requested keywords (inserted or pre-existing).
	idByKW := make(map[string]uuid.UUID, len(uniqueKWs))
	for start := 0; start < len(uniqueKWs); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(uniqueKWs))
		chunk := uniqueKWs[start:end]

		args := make([]any, 0, len(chunk)+3)
		args = append(args, projIDStr, in.LocationCode, lang)
		for _, kw := range chunk {
			args = append(args, kw)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT keyword, id
			FROM saved_keywords
			WHERE project_id = ? AND location_code = ? AND language_code = ? AND keyword IN (`+sqlPlaceholders(len(chunk))+`)
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("keywords: fetch saved keyword ids: %w", MapError(err, ""))
		}
		for rows.Next() {
			var kw, idStr string
			if err := rows.Scan(&kw, &idStr); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("keywords: scan saved keyword id: %w", MapError(err, ""))
			}
			id, err := uuid.Parse(idStr)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("%w: parse saved keyword id %q: %v", domain.ErrDatabase, idStr, err)
			}
			idByKW[kw] = id
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("keywords: iterate saved keyword ids: %w", MapError(err, ""))
		}
		_ = rows.Close()
	}

	savedIDs := make([]uuid.UUID, 0, len(uniqueKWs))
	for _, kw := range uniqueKWs {
		id, ok := idByKW[kw]
		if !ok {
			return nil, fmt.Errorf("%w: failed to resolve saved keyword id for %q", domain.ErrDatabase, kw)
		}
		savedIDs = append(savedIDs, id)
	}

	if len(tags) > 0 {
		tagByNorm, err := ensureTagsSQLite(ctx, tx, in.ProjectID, tags, nowStr)
		if err != nil {
			return nil, err
		}

		if tagMode == "replace" {
			for start := 0; start < len(savedIDs); start += sqKeywordsWriteChunkSize {
				end := min(start+sqKeywordsWriteChunkSize, len(savedIDs))
				chunk := savedIDs[start:end]
				delArgs := make([]any, 0, len(chunk))
				for _, id := range chunk {
					delArgs = append(delArgs, id.String())
				}
				if _, err := tx.ExecContext(ctx, `
					DELETE FROM saved_keyword_tag_assignments
					WHERE saved_keyword_id IN (`+sqlPlaceholders(len(chunk))+`)
				`, delArgs...); err != nil {
					return nil, fmt.Errorf("keywords: clear existing tag assignments: %w", MapError(err, ""))
				}
			}
		}

		pairs := make([]tagAssignmentPairSQLite, 0, len(savedIDs)*len(tags))
		for _, kwID := range savedIDs {
			for _, tg := range tags {
				resolved, ok := tagByNorm[tg.norm]
				if !ok || resolved.ID == uuid.Nil {
					return nil, fmt.Errorf("%w: failed to resolve tag %q", domain.ErrDatabase, tg.norm)
				}
				pairs = append(pairs, tagAssignmentPairSQLite{savedKeywordID: kwID, tagID: resolved.ID})
			}
		}
		if err := insertTagAssignmentsSQLite(ctx, tx, pairs, nowStr); err != nil {
			return nil, err
		}
	}

	if len(metrics) > 0 {
		if _, err := upsertKeywordMetricsTxSQLite(ctx, tx, in.ProjectID, metrics); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("keywords: commit save tx: %w", MapError(err, ""))
	}
	return savedIDs, nil
}

type keywordMarketKeySQLite struct {
	keyword      string
	locationCode int
	languageCode string
}

type marketGroupKeySQLite struct {
	locationCode int
	languageCode string
}

// ImportKeywordsAtomic imports saved keywords, tags, and optional metrics in one all-or-nothing transaction.
func (r *KeywordsRepository) ImportKeywordsAtomic(ctx context.Context, projectID uuid.UUID, rows []keywords.ImportKeywordRecord) ([]uuid.UUID, error) {
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("keywords: begin import tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("keywords: commit empty import tx: %w", MapError(err, ""))
		}
		return make([]uuid.UUID, 0), nil
	}

	type mergedRecord struct {
		key      keywordMarketKeySQLite
		tagNorms []string
		tagSet   map[string]struct{}
		metric   *keywords.KeywordMetricUpsert
	}

	orderedKeys := make([]keywordMarketKeySQLite, 0, len(rows))
	recordsByKey := make(map[keywordMarketKeySQLite]*mergedRecord, len(rows))
	allTags := make([]normalizedTagSQLite, 0)
	allTagSeen := make(map[string]struct{})

	for _, rec := range rows {
		kw, err := normalizeKeywordSQLite(rec.Keyword)
		if err != nil {
			return nil, err
		}
		if rec.LocationCode <= 0 {
			return nil, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
		}
		lang, err := normalizeLanguageCodeSQLite(rec.LanguageCode)
		if err != nil {
			return nil, err
		}

		recTags, err := dedupeNormalizedTagsSQLite(rec.TagNames)
		if err != nil {
			return nil, err
		}
		for _, tg := range recTags {
			if _, ok := allTagSeen[tg.norm]; !ok {
				allTagSeen[tg.norm] = struct{}{}
				allTags = append(allTags, tg)
			}
		}

		key := keywordMarketKeySQLite{keyword: kw, locationCode: rec.LocationCode, languageCode: lang}
		merged, exists := recordsByKey[key]
		if !exists {
			merged = &mergedRecord{
				key:    key,
				tagSet: make(map[string]struct{}),
			}
			recordsByKey[key] = merged
			orderedKeys = append(orderedKeys, key)
		}
		for _, tg := range recTags {
			if _, ok := merged.tagSet[tg.norm]; !ok {
				merged.tagSet[tg.norm] = struct{}{}
				merged.tagNorms = append(merged.tagNorms, tg.norm)
			}
		}
		if rec.Metric != nil {
			mCopy := *rec.Metric
			if strings.TrimSpace(domain.SanitizeNUL(mCopy.Keyword)) == "" {
				mCopy.Keyword = kw
			}
			if mCopy.LocationCode == 0 {
				mCopy.LocationCode = rec.LocationCode
			}
			if strings.TrimSpace(domain.SanitizeNUL(mCopy.LanguageCode)) == "" {
				mCopy.LanguageCode = lang
			}
			merged.metric = &mCopy
		}
	}

	projIDStr := projectID.String()
	nowStr := FormatTime(time.Now().UTC())

	// Insert saved keywords in 500-row chunks.
	for start := 0; start < len(orderedKeys); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(orderedKeys))
		chunk := orderedKeys[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO saved_keywords (id, project_id, keyword, location_code, language_code, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?,?,?)")
			args = append(args, uuid.NewString(), projIDStr, k.keyword, k.locationCode, k.languageCode, nowStr)
		}
		b.WriteString(` ON CONFLICT (project_id, keyword, location_code, language_code) DO NOTHING`)
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return nil, fmt.Errorf("keywords: import insert saved keywords: %w", MapError(err, ""))
		}
	}

	// Group by (location_code, language_code) to resolve all saved_keyword IDs.
	byMarket := make(map[marketGroupKeySQLite][]string)
	for _, k := range orderedKeys {
		mg := marketGroupKeySQLite{locationCode: k.locationCode, languageCode: k.languageCode}
		byMarket[mg] = append(byMarket[mg], k.keyword)
	}
	idByKey := make(map[keywordMarketKeySQLite]uuid.UUID, len(orderedKeys))
	for mg, kws := range byMarket {
		for start := 0; start < len(kws); start += sqKeywordsWriteChunkSize {
			end := min(start+sqKeywordsWriteChunkSize, len(kws))
			chunk := kws[start:end]

			args := make([]any, 0, len(chunk)+3)
			args = append(args, projIDStr, mg.locationCode, mg.languageCode)
			for _, kw := range chunk {
				args = append(args, kw)
			}
			qRows, err := tx.QueryContext(ctx, `
				SELECT keyword, id
				FROM saved_keywords
				WHERE project_id = ? AND location_code = ? AND language_code = ? AND keyword IN (`+sqlPlaceholders(len(chunk))+`)
			`, args...)
			if err != nil {
				return nil, fmt.Errorf("keywords: import resolve ids: %w", MapError(err, ""))
			}
			for qRows.Next() {
				var kw, idStr string
				if err := qRows.Scan(&kw, &idStr); err != nil {
					_ = qRows.Close()
					return nil, fmt.Errorf("keywords: import scan id: %w", MapError(err, ""))
				}
				id, err := uuid.Parse(idStr)
				if err != nil {
					_ = qRows.Close()
					return nil, fmt.Errorf("%w: import parse id %q: %v", domain.ErrDatabase, idStr, err)
				}
				idByKey[keywordMarketKeySQLite{keyword: kw, locationCode: mg.locationCode, languageCode: mg.languageCode}] = id
			}
			if err := qRows.Err(); err != nil {
				_ = qRows.Close()
				return nil, fmt.Errorf("keywords: import iterate ids: %w", MapError(err, ""))
			}
			_ = qRows.Close()
		}
	}

	savedIDs := make([]uuid.UUID, 0, len(orderedKeys))
	for _, k := range orderedKeys {
		id, ok := idByKey[k]
		if !ok {
			return nil, fmt.Errorf("%w: import failed to resolve id for %q", domain.ErrDatabase, k.keyword)
		}
		savedIDs = append(savedIDs, id)
	}

	if len(allTags) > 0 {
		tagByNorm, err := ensureTagsSQLite(ctx, tx, projectID, allTags, nowStr)
		if err != nil {
			return nil, err
		}
		var pairs []tagAssignmentPairSQLite
		for _, k := range orderedKeys {
			rec := recordsByKey[k]
			kwID := idByKey[k]
			for _, norm := range rec.tagNorms {
				resolved, ok := tagByNorm[norm]
				if !ok || resolved.ID == uuid.Nil {
					return nil, fmt.Errorf("%w: import failed to resolve tag %q", domain.ErrDatabase, norm)
				}
				pairs = append(pairs, tagAssignmentPairSQLite{savedKeywordID: kwID, tagID: resolved.ID})
			}
		}
		if err := insertTagAssignmentsSQLite(ctx, tx, pairs, nowStr); err != nil {
			return nil, err
		}
	}

	metrics := make([]keywords.KeywordMetricUpsert, 0)
	for _, k := range orderedKeys {
		if rec := recordsByKey[k]; rec.metric != nil {
			metrics = append(metrics, *rec.metric)
		}
	}
	if len(metrics) > 0 {
		if _, err := upsertKeywordMetricsTxSQLite(ctx, tx, projectID, metrics); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("keywords: commit import tx: %w", MapError(err, ""))
	}
	return savedIDs, nil
}

// RemoveSavedKeywords deletes saved keywords scoped strictly to projectID.
func (r *KeywordsRepository) RemoveSavedKeywords(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) (int, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("keywords: begin remove tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, projectID); err != nil {
		return 0, err
	}

	uniqueIDs := dedupeUUIDsSQLite(ids)
	if len(uniqueIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("keywords: commit empty remove tx: %w", MapError(err, ""))
		}
		return 0, nil
	}

	totalDeleted := 0
	projIDStr := projectID.String()
	for start := 0; start < len(uniqueIDs); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(uniqueIDs))
		chunk := uniqueIDs[start:end]

		args := make([]any, 0, len(chunk)+1)
		args = append(args, projIDStr)
		for _, id := range chunk {
			args = append(args, id.String())
		}
		res, err := tx.ExecContext(ctx, `
			DELETE FROM saved_keywords
			WHERE project_id = ? AND id IN (`+sqlPlaceholders(len(chunk))+`)
		`, args...)
		if err != nil {
			return 0, fmt.Errorf("keywords: delete saved keywords: %w", MapError(err, ""))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("keywords: rows affected on delete: %w", MapError(err, ""))
		}
		totalDeleted += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("keywords: commit remove tx: %w", MapError(err, ""))
	}
	return totalDeleted, nil
}

// UpsertKeywordMetrics upserts national keyword metrics in 100-row chunks inside one transaction.
func (r *KeywordsRepository) UpsertKeywordMetrics(ctx context.Context, projectID uuid.UUID, metrics []keywords.KeywordMetricUpsert) (int, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("keywords: begin metrics upsert tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, projectID); err != nil {
		return 0, err
	}
	if len(metrics) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("keywords: commit empty metrics upsert tx: %w", MapError(err, ""))
		}
		return 0, nil
	}

	count, err := upsertKeywordMetricsTxSQLite(ctx, tx, projectID, metrics)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("keywords: commit metrics upsert tx: %w", MapError(err, ""))
	}
	return count, nil
}

func upsertKeywordMetricsTxSQLite(ctx context.Context, tx *sql.Tx, projectID uuid.UUID, metrics []keywords.KeywordMetricUpsert) (int, error) {
	type preparedMetric struct {
		key         keywordMarketKeySQLite
		volume      any
		cpc         any
		competition any
		kd          any
		intent      any
		monthlyJSON string
		fetchedAt   string
	}

	// Deduplicate within the batch (last write wins) for parity with PostgreSQL.
	orderedKeys := make([]keywordMarketKeySQLite, 0, len(metrics))
	byKey := make(map[keywordMarketKeySQLite]preparedMetric, len(metrics))
	now := time.Now().UTC()

	for _, m := range metrics {
		kw, err := normalizeKeywordSQLite(m.Keyword)
		if err != nil {
			return 0, err
		}
		if m.LocationCode <= 0 {
			return 0, fmt.Errorf("%w: metric location_code must be positive", domain.ErrValidation)
		}
		lang, err := normalizeLanguageCodeSQLite(m.LanguageCode)
		if err != nil {
			return 0, err
		}
		monthlyJSON, err := marshalMonthlySearchesSQLite(m.MonthlySearches)
		if err != nil {
			return 0, err
		}
		fetchedAt := m.FetchedAt.UTC()
		if m.FetchedAt.IsZero() {
			fetchedAt = now
		}

		key := keywordMarketKeySQLite{keyword: kw, locationCode: m.LocationCode, languageCode: lang}
		if _, exists := byKey[key]; !exists {
			orderedKeys = append(orderedKeys, key)
		}
		byKey[key] = preparedMetric{
			key:         key,
			volume:      nullableIntArgSQLite(m.SearchVolume),
			cpc:         nullableFloat64ArgSQLite(m.CPC),
			competition: nullableFloat64ArgSQLite(m.Competition),
			kd:          nullableIntArgSQLite(m.KeywordDifficulty),
			intent:      sanitizeNullableString(m.Intent),
			monthlyJSON: monthlyJSON,
			fetchedAt:   FormatTime(fetchedAt),
		}
	}

	projIDStr := projectID.String()
	totalAffected := 0
	for start := 0; start < len(orderedKeys); start += sqKeywordsMetricsChunkSize {
		end := min(start+sqKeywordsMetricsChunkSize, len(orderedKeys))
		chunkKeys := orderedKeys[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO keyword_metrics (
			id, project_id, keyword, location_code, language_code,
			search_volume, cpc, competition, keyword_difficulty, intent,
			monthly_searches, fetched_at
		) VALUES `)
		args := make([]any, 0, len(chunkKeys)*12)
		for i, k := range chunkKeys {
			pm := byKey[k]
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?)")
			args = append(args,
				uuid.NewString(), projIDStr, pm.key.keyword, pm.key.locationCode, pm.key.languageCode,
				pm.volume, pm.cpc, pm.competition, pm.kd, pm.intent,
				pm.monthlyJSON, pm.fetchedAt,
			)
		}
		b.WriteString(`
			ON CONFLICT (project_id, keyword, location_code, language_code) DO UPDATE SET
				search_volume      = excluded.search_volume,
				cpc                = excluded.cpc,
				competition        = excluded.competition,
				keyword_difficulty = excluded.keyword_difficulty,
				intent             = excluded.intent,
				monthly_searches   = excluded.monthly_searches,
				fetched_at         = excluded.fetched_at
		`)
		res, err := tx.ExecContext(ctx, b.String(), args...)
		if err != nil {
			return 0, fmt.Errorf("keywords: upsert metrics: %w", MapError(err, ""))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("keywords: rows affected on metrics upsert: %w", MapError(err, ""))
		}
		totalAffected += int(n)
	}
	return totalAffected, nil
}

// GetCachedKeywordMetrics reads stored national keyword_metrics on the read pool in 500-key chunks, keyed by
// keywords.NormalizeKeyword. It never calls a vendor; misses are absent from the non-nil result map.
func (r *KeywordsRepository) GetCachedKeywordMetrics(ctx context.Context, projectID uuid.UUID, locationCode int, languageCode string, kws []string) (map[string]keywords.CachedKeywordMetric, error) {
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	out := make(map[string]keywords.CachedKeywordMetric)
	keys := keywords.CachedMetricLookupKeys(kws)
	if len(keys) == 0 {
		return out, nil
	}
	lang := strings.TrimSpace(domain.SanitizeNUL(languageCode))
	readDB := r.db.ReadDB()

	for start := 0; start < len(keys); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(keys))
		chunk := keys[start:end]

		args := make([]any, 0, len(chunk)+3)
		args = append(args, projectID.String(), locationCode, lang)
		for _, k := range chunk {
			args = append(args, k)
		}
		if err := scanCachedKeywordMetricsSQLite(ctx, readDB, `
			SELECT keyword, search_volume, keyword_difficulty, cpc, fetched_at
			FROM keyword_metrics
			WHERE project_id = ? AND location_code = ? AND language_code = ? AND keyword IN (`+sqlPlaceholders(len(chunk))+`)
		`, args, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func scanCachedKeywordMetricsSQLite(ctx context.Context, q sqlQuerier, query string, args []any, out map[string]keywords.CachedKeywordMetric) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("keywords: query cached metrics: %w", MapError(err, ""))
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			kw         string
			volume     sql.NullInt64
			kd         sql.NullInt64
			cpc        sql.NullFloat64
			fetchedRaw string
		)
		if err := rows.Scan(&kw, &volume, &kd, &cpc, &fetchedRaw); err != nil {
			return fmt.Errorf("keywords: scan cached metric: %w", MapError(err, ""))
		}
		fetchedAt, err := ParseTime(fetchedRaw)
		if err != nil {
			return fmt.Errorf("%w: parse cached metric fetched_at: %v", domain.ErrDatabase, err)
		}
		out[kw] = keywords.CachedKeywordMetric{
			SearchVolume:      nullIntPtrSQLite(volume),
			KeywordDifficulty: nullIntPtrSQLite(kd),
			CPC:               nullFloat64PtrSQLite(cpc),
			FetchedAt:         fetchedAt,
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("keywords: iterate cached metrics: %w", MapError(err, ""))
	}
	return nil
}

// ListTags returns all tags for an active project with their assigned saved keyword counts.
func (r *KeywordsRepository) ListTags(ctx context.Context, projectID uuid.UUID) ([]keywords.SavedKeywordTagSummary, error) {
	readDB := r.db.ReadDB()
	if err := verifyActiveProjectSQLite(ctx, readDB, projectID); err != nil {
		return nil, err
	}
	return listTagsSQLite(ctx, readDB, projectID)
}

func listTagsSQLite(ctx context.Context, q sqlQuerier, projectID uuid.UUID) ([]keywords.SavedKeywordTagSummary, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT t.id, t.name, t.normalized_name, t.color, COUNT(a.saved_keyword_id) AS keyword_count
		FROM saved_keyword_tags t
		LEFT JOIN saved_keyword_tag_assignments a ON a.tag_id = t.id
		WHERE t.project_id = ?
		GROUP BY t.id, t.name, t.normalized_name, t.color
		ORDER BY t.normalized_name ASC, t.id ASC
	`, projectID.String())
	if err != nil {
		return nil, fmt.Errorf("keywords: list tags: %w", MapError(err, ""))
	}
	defer func() { _ = rows.Close() }()

	out := make([]keywords.SavedKeywordTagSummary, 0)
	for rows.Next() {
		var (
			idStr    string
			name     string
			normName string
			color    sql.NullString
			count    int
		)
		if err := rows.Scan(&idStr, &name, &normName, &color, &count); err != nil {
			return nil, fmt.Errorf("keywords: scan tag summary: %w", MapError(err, ""))
		}
		id, err := uuid.Parse(idStr)
		if err != nil {
			return nil, fmt.Errorf("%w: parse tag id %q: %v", domain.ErrDatabase, idStr, err)
		}
		out = append(out, keywords.SavedKeywordTagSummary{
			ID:             id,
			Name:           name,
			NormalizedName: normName,
			Color:          nullStringPtr(color),
			KeywordCount:   count,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("keywords: iterate tag summaries: %w", MapError(err, ""))
	}
	return out, nil
}

// ManageSavedKeywordTags adds tags by name and/or detaches tags by ID across project-owned saved keywords.
func (r *KeywordsRepository) ManageSavedKeywordTags(ctx context.Context, in keywords.ManageTagsInput) (keywords.ManageTagsResult, error) {
	if in.ProjectID == uuid.Nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	addTags, err := dedupeNormalizedTagsSQLite(in.AddTagNames)
	if err != nil {
		return keywords.ManageTagsResult{}, err
	}
	uniqueKWIDs := dedupeUUIDsSQLite(in.SavedKeywordIDs)
	uniqueRemoveTagIDs := dedupeUUIDsSQLite(in.RemoveTagIDs)

	res := keywords.ManageTagsResult{
		AddedTags:     make([]keywords.SavedKeywordTag, 0),
		RemovedTagIDs: make([]uuid.UUID, 0),
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("keywords: begin manage tags tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, in.ProjectID); err != nil {
		return keywords.ManageTagsResult{}, err
	}

	if len(uniqueKWIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: commit empty manage tags tx: %w", MapError(err, ""))
		}
		return res, nil
	}

	projIDStr := in.ProjectID.String()

	// Strictly filter target saved keywords to those owned by in.ProjectID.
	ownedKWIDs := make([]uuid.UUID, 0, len(uniqueKWIDs))
	for start := 0; start < len(uniqueKWIDs); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(uniqueKWIDs))
		chunk := uniqueKWIDs[start:end]

		args := make([]any, 0, len(chunk)+1)
		args = append(args, projIDStr)
		for _, id := range chunk {
			args = append(args, id.String())
		}
		kwRows, err := tx.QueryContext(ctx, `
			SELECT id FROM saved_keywords
			WHERE project_id = ? AND id IN (`+sqlPlaceholders(len(chunk))+`)
			ORDER BY id ASC
		`, args...)
		if err != nil {
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: verify owned keywords: %w", MapError(err, ""))
		}
		for kwRows.Next() {
			var idStr string
			if err := kwRows.Scan(&idStr); err != nil {
				_ = kwRows.Close()
				return keywords.ManageTagsResult{}, fmt.Errorf("keywords: scan owned keyword id: %w", MapError(err, ""))
			}
			id, err := uuid.Parse(idStr)
			if err != nil {
				_ = kwRows.Close()
				return keywords.ManageTagsResult{}, fmt.Errorf("%w: parse owned keyword id %q: %v", domain.ErrDatabase, idStr, err)
			}
			ownedKWIDs = append(ownedKWIDs, id)
		}
		if err := kwRows.Err(); err != nil {
			_ = kwRows.Close()
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: iterate owned keyword ids: %w", MapError(err, ""))
		}
		_ = kwRows.Close()
	}

	if len(ownedKWIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: commit noop manage tags tx: %w", MapError(err, ""))
		}
		return res, nil
	}

	nowStr := FormatTime(time.Now().UTC())

	if len(addTags) > 0 {
		tagByNorm, err := ensureTagsSQLite(ctx, tx, in.ProjectID, addTags, nowStr)
		if err != nil {
			return keywords.ManageTagsResult{}, err
		}

		added := make([]keywords.SavedKeywordTag, 0, len(addTags))
		pairs := make([]tagAssignmentPairSQLite, 0, len(ownedKWIDs)*len(addTags))
		for _, tg := range addTags {
			fullTag, ok := tagByNorm[tg.norm]
			if !ok || fullTag.ID == uuid.Nil {
				return keywords.ManageTagsResult{}, fmt.Errorf("%w: failed to resolve tag %q", domain.ErrDatabase, tg.norm)
			}
			added = append(added, fullTag)
			for _, kwID := range ownedKWIDs {
				pairs = append(pairs, tagAssignmentPairSQLite{savedKeywordID: kwID, tagID: fullTag.ID})
			}
		}
		if err := insertTagAssignmentsSQLite(ctx, tx, pairs, nowStr); err != nil {
			return keywords.ManageTagsResult{}, err
		}
		res.AddedTags = added
		res.TaggedCount = len(ownedKWIDs)
	}

	if len(uniqueRemoveTagIDs) > 0 {
		// Strictly filter tag IDs to those owned by in.ProjectID.
		ownedRemoveTagIDs := make([]uuid.UUID, 0, len(uniqueRemoveTagIDs))
		for start := 0; start < len(uniqueRemoveTagIDs); start += sqKeywordsWriteChunkSize {
			end := min(start+sqKeywordsWriteChunkSize, len(uniqueRemoveTagIDs))
			chunk := uniqueRemoveTagIDs[start:end]

			args := make([]any, 0, len(chunk)+1)
			args = append(args, projIDStr)
			for _, id := range chunk {
				args = append(args, id.String())
			}
			tRows, err := tx.QueryContext(ctx, `
				SELECT id FROM saved_keyword_tags
				WHERE project_id = ? AND id IN (`+sqlPlaceholders(len(chunk))+`)
				ORDER BY id ASC
			`, args...)
			if err != nil {
				return keywords.ManageTagsResult{}, fmt.Errorf("keywords: verify owned remove tags: %w", MapError(err, ""))
			}
			for tRows.Next() {
				var idStr string
				if err := tRows.Scan(&idStr); err != nil {
					_ = tRows.Close()
					return keywords.ManageTagsResult{}, fmt.Errorf("keywords: scan owned remove tag id: %w", MapError(err, ""))
				}
				id, err := uuid.Parse(idStr)
				if err != nil {
					_ = tRows.Close()
					return keywords.ManageTagsResult{}, fmt.Errorf("%w: parse owned remove tag id %q: %v", domain.ErrDatabase, idStr, err)
				}
				ownedRemoveTagIDs = append(ownedRemoveTagIDs, id)
			}
			if err := tRows.Err(); err != nil {
				_ = tRows.Close()
				return keywords.ManageTagsResult{}, fmt.Errorf("keywords: iterate owned remove tag ids: %w", MapError(err, ""))
			}
			_ = tRows.Close()
		}
		if len(uniqueRemoveTagIDs) > sqKeywordsWriteChunkSize {
			slices.SortFunc(ownedRemoveTagIDs, func(a, b uuid.UUID) int {
				return cmp.Compare(a.String(), b.String())
			})
		}

		if len(ownedRemoveTagIDs) > 0 {
			removedSet := make(map[uuid.UUID]struct{})
			for kwStart := 0; kwStart < len(ownedKWIDs); kwStart += sqKeywordsDetachChunkSize {
				kwEnd := min(kwStart+sqKeywordsDetachChunkSize, len(ownedKWIDs))
				kwChunk := ownedKWIDs[kwStart:kwEnd]

				for tgStart := 0; tgStart < len(ownedRemoveTagIDs); tgStart += sqKeywordsDetachChunkSize {
					tgEnd := min(tgStart+sqKeywordsDetachChunkSize, len(ownedRemoveTagIDs))
					tgChunk := ownedRemoveTagIDs[tgStart:tgEnd]

					delArgs := make([]any, 0, len(kwChunk)+len(tgChunk))
					for _, id := range kwChunk {
						delArgs = append(delArgs, id.String())
					}
					for _, id := range tgChunk {
						delArgs = append(delArgs, id.String())
					}
					delRows, err := tx.QueryContext(ctx, `
						DELETE FROM saved_keyword_tag_assignments
						WHERE saved_keyword_id IN (`+sqlPlaceholders(len(kwChunk))+`)
						  AND tag_id IN (`+sqlPlaceholders(len(tgChunk))+`)
						RETURNING tag_id
					`, delArgs...)
					if err != nil {
						return keywords.ManageTagsResult{}, fmt.Errorf("keywords: remove tag assignments: %w", MapError(err, ""))
					}
					for delRows.Next() {
						var tidStr string
						if err := delRows.Scan(&tidStr); err != nil {
							_ = delRows.Close()
							return keywords.ManageTagsResult{}, fmt.Errorf("keywords: scan removed tag id: %w", MapError(err, ""))
						}
						tid, err := uuid.Parse(tidStr)
						if err != nil {
							_ = delRows.Close()
							return keywords.ManageTagsResult{}, fmt.Errorf("%w: parse removed tag id %q: %v", domain.ErrDatabase, tidStr, err)
						}
						res.RemovedAssignments++
						removedSet[tid] = struct{}{}
					}
					if err := delRows.Err(); err != nil {
						_ = delRows.Close()
						return keywords.ManageTagsResult{}, fmt.Errorf("keywords: iterate removed tag ids: %w", MapError(err, ""))
					}
					_ = delRows.Close()
				}
			}

			for _, tid := range ownedRemoveTagIDs {
				if _, ok := removedSet[tid]; ok {
					res.RemovedTagIDs = append(res.RemovedTagIDs, tid)
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("keywords: commit manage tags tx: %w", MapError(err, ""))
	}
	return res, nil
}

// UpdateTag renames a tag and/or updates its color, strictly scoped to projectID.
func (r *KeywordsRepository) UpdateTag(ctx context.Context, projectID, tagID uuid.UUID, patch keywords.UpdateTagInput) (keywords.SavedKeywordTag, error) {
	if projectID == uuid.Nil || tagID == uuid.Nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("%w: project_id and tag_id are required", domain.ErrValidation)
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("keywords: begin update tag tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, projectID); err != nil {
		return keywords.SavedKeywordTag{}, err
	}

	setClauses := make([]string, 0, 3)
	args := make([]any, 0, 5)

	if patch.Name != nil {
		name, norm, err := normalizeTagNameSQLite(*patch.Name)
		if err != nil {
			return keywords.SavedKeywordTag{}, err
		}
		setClauses = append(setClauses, "name = ?", "normalized_name = ?")
		args = append(args, name, norm)
	}
	if patch.ColorSet {
		setClauses = append(setClauses, "color = ?")
		args = append(args, sanitizeNullableString(patch.Color))
	}

	var out keywords.SavedKeywordTag
	if len(setClauses) == 0 {
		out, err = scanSavedKeywordTagSQLite(tx.QueryRowContext(ctx, `
			SELECT id, project_id, name, normalized_name, color, created_at
			FROM saved_keyword_tags
			WHERE id = ? AND project_id = ?
		`, tagID.String(), projectID.String()))
	} else {
		args = append(args, tagID.String(), projectID.String())
		query := `UPDATE saved_keyword_tags SET ` + strings.Join(setClauses, ", ") +
			` WHERE id = ? AND project_id = ?` +
			` RETURNING id, project_id, name, normalized_name, color, created_at`
		out, err = scanSavedKeywordTagSQLite(tx.QueryRowContext(ctx, query, args...))
	}
	if err != nil {
		return keywords.SavedKeywordTag{}, err
	}

	if err := tx.Commit(); err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("keywords: commit update tag tx: %w", MapError(err, ""))
	}
	return out, nil
}

// DeleteTag removes an unassigned tag strictly scoped to projectID, rejecting with domain.ErrTagInUse if assignments exist.
func (r *KeywordsRepository) DeleteTag(ctx context.Context, projectID, tagID uuid.UUID) error {
	if projectID == uuid.Nil || tagID == uuid.Nil {
		return fmt.Errorf("%w: project_id and tag_id are required", domain.ErrValidation)
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("keywords: begin delete tag tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveProjectSQLite(ctx, tx, projectID); err != nil {
		return err
	}

	var existingID string
	if err := tx.QueryRowContext(ctx, `
		SELECT id FROM saved_keyword_tags
		WHERE id = ? AND project_id = ?
	`, tagID.String(), projectID.String()).Scan(&existingID); err != nil {
		return MapError(err, "tag not found")
	}

	var assignedCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM saved_keyword_tag_assignments WHERE tag_id = ?
	`, tagID.String()).Scan(&assignedCount); err != nil {
		return fmt.Errorf("keywords: count tag assignments: %w", MapError(err, ""))
	}
	if assignedCount > 0 {
		return fmt.Errorf("%w: tag is assigned to %d saved keyword(s)", domain.ErrTagInUse, assignedCount)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM saved_keyword_tags WHERE id = ? AND project_id = ?
	`, tagID.String(), projectID.String()); err != nil {
		return fmt.Errorf("keywords: delete tag: %w", MapError(err, ""))
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("keywords: commit delete tag tx: %w", MapError(err, ""))
	}
	return nil
}

func ensureTagsSQLite(ctx context.Context, tx *sql.Tx, projectID uuid.UUID, tags []normalizedTagSQLite, nowStr string) (map[string]keywords.SavedKeywordTag, error) {
	projIDStr := projectID.String()
	for start := 0; start < len(tags); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(tags))
		chunk := tags[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO saved_keyword_tags (id, project_id, name, normalized_name, color, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, tg := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?,?,?)")
			args = append(args, uuid.NewString(), projIDStr, tg.name, tg.norm, nil, nowStr)
		}
		b.WriteString(` ON CONFLICT (project_id, normalized_name) DO NOTHING`)
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return nil, fmt.Errorf("keywords: ensure tags: %w", MapError(err, ""))
		}
	}

	out := make(map[string]keywords.SavedKeywordTag, len(tags))
	for start := 0; start < len(tags); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(tags))
		chunk := tags[start:end]

		args := make([]any, 0, len(chunk)+1)
		args = append(args, projIDStr)
		for _, tg := range chunk {
			args = append(args, tg.norm)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, project_id, name, normalized_name, color, created_at
			FROM saved_keyword_tags
			WHERE project_id = ? AND normalized_name IN (`+sqlPlaceholders(len(chunk))+`)
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("keywords: fetch tags: %w", MapError(err, ""))
		}
		for rows.Next() {
			tg, err := scanSavedKeywordTagSQLite(rows)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("keywords: scan tag: %w", err)
			}
			out[tg.NormalizedName] = tg
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("keywords: iterate tags: %w", MapError(err, ""))
		}
		_ = rows.Close()
	}

	for _, tg := range tags {
		resolved, ok := out[tg.norm]
		if !ok || resolved.ID == uuid.Nil {
			return nil, fmt.Errorf("%w: failed to resolve tag %q", domain.ErrDatabase, tg.norm)
		}
	}
	return out, nil
}

type tagAssignmentPairSQLite struct {
	savedKeywordID uuid.UUID
	tagID          uuid.UUID
}

func insertTagAssignmentsSQLite(ctx context.Context, tx *sql.Tx, pairs []tagAssignmentPairSQLite, nowStr string) error {
	if len(pairs) == 0 {
		return nil
	}
	for start := 0; start < len(pairs); start += sqKeywordsWriteChunkSize {
		end := min(start+sqKeywordsWriteChunkSize, len(pairs))
		chunk := pairs[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO saved_keyword_tag_assignments (id, saved_keyword_id, tag_id, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*4)
		for i, p := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,?,?)")
			args = append(args, uuid.NewString(), p.savedKeywordID.String(), p.tagID.String(), nowStr)
		}
		b.WriteString(` ON CONFLICT (saved_keyword_id, tag_id) DO NOTHING`)
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("keywords: insert tag assignments: %w", MapError(err, ""))
		}
	}
	return nil
}
