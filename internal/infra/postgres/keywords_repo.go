package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	pgKeywordsWriteChunkSize   = 500
	pgKeywordsMetricsChunkSize = 100
)

// KeywordsRepository implements keywords.Repository over PostgreSQL using pgx/v5.
type KeywordsRepository struct {
	pool *pgxpool.Pool
}

var _ keywords.Repository = (*KeywordsRepository)(nil)

// NewKeywordsRepository constructs a PostgreSQL-backed keywords.Repository.
func NewKeywordsRepository(pool *pgxpool.Pool) keywords.Repository {
	return &KeywordsRepository{pool: pool}
}

func mapKeywordsPGError(err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if msg := strings.TrimSpace(notFoundMsg); msg != "" {
			return fmt.Errorf("%w: %s", domain.ErrNotFound, msg)
		}
		return domain.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: keywords conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
		case pgCodeForeignKeyViolation:
			if msg := strings.TrimSpace(notFoundMsg); msg != "" {
				return fmt.Errorf("%w: %s", domain.ErrNotFound, msg)
			}
			return fmt.Errorf("%w: referenced record not found (%s)", domain.ErrNotFound, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: keywords constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
}

func verifyActiveProjectPG(ctx context.Context, q pgQuerier, projectID uuid.UUID) error {
	if projectID == uuid.Nil {
		return fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	var id uuid.UUID
	if err := q.QueryRow(ctx, `
		SELECT id FROM public.projects WHERE id = $1 AND archived_at IS NULL
	`, projectID).Scan(&id); err != nil {
		return mapKeywordsPGError(err, "project not found")
	}
	return nil
}

func normalizeKeywordPG(raw string) (string, error) {
	kw := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	n := utf8.RuneCountInString(kw)
	if n < 1 || n > 255 {
		return "", fmt.Errorf("%w: keyword must be 1..255 characters", domain.ErrValidation)
	}
	return kw, nil
}

func normalizeLanguageCodePG(raw string) (string, error) {
	lang := strings.TrimSpace(domain.SanitizeNUL(raw))
	n := utf8.RuneCountInString(lang)
	if n < 2 || n > 10 {
		return "", fmt.Errorf("%w: language_code must be 2..10 characters", domain.ErrValidation)
	}
	return lang, nil
}

func normalizeTagNamePG(raw string) (string, string, error) {
	clean := domain.SanitizeNUL(raw)
	name := strings.Join(strings.Fields(clean), " ")
	n := utf8.RuneCountInString(name)
	if n < 1 || n > 64 {
		return "", "", fmt.Errorf("%w: tag name must be 1..64 characters", domain.ErrValidation)
	}
	return name, strings.ToLower(name), nil
}

func escapeLikeTermPG(raw string) string {
	s := domain.SanitizeNUL(raw)
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return "%" + s + "%"
}

func resolveKeywordsOrderByPG(sortField, sortOrder string) (string, error) {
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

func parseMonthlySearchesPG(raw []byte) ([]keywords.MonthlySearchPoint, error) {
	if len(raw) == 0 {
		return make([]keywords.MonthlySearchPoint, 0), nil
	}
	var pts []keywords.MonthlySearchPoint
	if err := json.Unmarshal(raw, &pts); err != nil {
		return nil, fmt.Errorf("%w: unmarshal monthly_searches: %v", domain.ErrDatabase, err)
	}
	if pts == nil {
		pts = make([]keywords.MonthlySearchPoint, 0)
	}
	return pts, nil
}

func marshalMonthlySearchesPG(pts []keywords.MonthlySearchPoint) (string, error) {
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

type normalizedTagPG struct {
	name string
	norm string
}

func dedupeNormalizedTagsPG(raw []string) ([]normalizedTagPG, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]normalizedTagPG, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		name, norm, err := normalizeTagNamePG(r)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, normalizedTagPG{name: name, norm: norm})
	}
	return out, nil
}

func dedupeUUIDsPG(ids []uuid.UUID) []uuid.UUID {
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

// ListSavedKeywords lists paginated saved keywords joined with national metrics and tags.
func (r *KeywordsRepository) ListSavedKeywords(ctx context.Context, filter keywords.SavedKeywordListFilter) (keywords.SavedKeywordListPage, error) {
	if err := verifyActiveProjectPG(ctx, r.pool, filter.ProjectID); err != nil {
		return keywords.SavedKeywordListPage{}, err
	}

	orderBy, err := resolveKeywordsOrderByPG(filter.Sort, filter.Order)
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

	whereClauses := []string{"sk.project_id = $1"}
	args := []any{filter.ProjectID}
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if s := strings.TrimSpace(domain.SanitizeNUL(filter.Search)); s != "" {
		whereClauses = append(whereClauses, "sk.keyword ILIKE "+nextArg(escapeLikeTermPG(s))+` ESCAPE '\'`)
	}
	for _, term := range filter.IncludeTerms {
		t := strings.TrimSpace(domain.SanitizeNUL(term))
		if t == "" {
			continue
		}
		whereClauses = append(whereClauses, "sk.keyword ILIKE "+nextArg(escapeLikeTermPG(t))+` ESCAPE '\'`)
	}
	for _, term := range filter.ExcludeTerms {
		t := strings.TrimSpace(domain.SanitizeNUL(term))
		if t == "" {
			continue
		}
		whereClauses = append(whereClauses, "NOT (sk.keyword ILIKE "+nextArg(escapeLikeTermPG(t))+` ESCAPE '\')`)
	}
	if filter.MinVolume != nil {
		whereClauses = append(whereClauses, "km.search_volume >= "+nextArg(*filter.MinVolume))
	}
	if filter.MaxVolume != nil {
		whereClauses = append(whereClauses, "km.search_volume <= "+nextArg(*filter.MaxVolume))
	}
	if filter.MinCPC != nil {
		whereClauses = append(whereClauses, "km.cpc >= "+nextArg(*filter.MinCPC))
	}
	if filter.MaxCPC != nil {
		whereClauses = append(whereClauses, "km.cpc <= "+nextArg(*filter.MaxCPC))
	}
	if filter.MinDifficulty != nil {
		whereClauses = append(whereClauses, "km.keyword_difficulty >= "+nextArg(*filter.MinDifficulty))
	}
	if filter.MaxDifficulty != nil {
		whereClauses = append(whereClauses, "km.keyword_difficulty <= "+nextArg(*filter.MaxDifficulty))
	}

	tagIDs := dedupeUUIDsPG(filter.TagIDs)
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
			tagPreds = append(tagPreds, "t.id = ANY("+nextArg(tagIDs)+"::uuid[])")
		}
		if len(tagNorms) > 0 {
			tagPreds = append(tagPreds, "t.normalized_name = ANY("+nextArg(tagNorms)+"::text[])")
		}
		whereClauses = append(whereClauses, `EXISTS (
			SELECT 1
			FROM public.saved_keyword_tag_assignments a
			JOIN public.saved_keyword_tags t ON t.id = a.tag_id
			WHERE a.saved_keyword_id = sk.id
			  AND t.project_id = sk.project_id
			  AND (`+strings.Join(tagPreds, " OR ")+`)
		)`)
	}

	fromJoin := `
		FROM public.saved_keywords sk
		LEFT JOIN public.keyword_metrics km
		  ON km.project_id = sk.project_id
		 AND km.keyword = sk.keyword
		 AND km.location_code = sk.location_code
		 AND km.language_code = sk.language_code
	`
	whereSQL := " WHERE " + strings.Join(whereClauses, " AND ")

	var totalCount int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) `+fromJoin+whereSQL, args...).Scan(&totalCount); err != nil {
		return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: count saved keywords: %w", mapKeywordsPGError(err, ""))
	}

	limitArg := nextArg(pageSize)
	offsetArg := nextArg(offset)
	selectSQL := `
		SELECT sk.id, sk.project_id, sk.keyword, sk.location_code, sk.language_code, sk.created_at,
		       km.search_volume, km.cpc, km.competition, km.keyword_difficulty, km.intent,
		       km.monthly_searches, km.fetched_at
	` + fromJoin + whereSQL + ` ORDER BY ` + orderBy + ` LIMIT ` + limitArg + ` OFFSET ` + offsetArg

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: list saved keywords: %w", mapKeywordsPGError(err, ""))
	}
	defer rows.Close()

	resultRows := make([]keywords.SavedKeywordRow, 0)
	rowIDs := make([]uuid.UUID, 0)
	rowIdxByID := make(map[uuid.UUID]int)

	for rows.Next() {
		var (
			row        keywords.SavedKeywordRow
			monthlyRaw []byte
		)
		if err := rows.Scan(
			&row.ID,
			&row.ProjectID,
			&row.Keyword,
			&row.LocationCode,
			&row.LanguageCode,
			&row.CreatedAt,
			&row.SearchVolume,
			&row.CPC,
			&row.Competition,
			&row.KeywordDifficulty,
			&row.Intent,
			&monthlyRaw,
			&row.FetchedAt,
		); err != nil {
			return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: scan saved keyword: %w", mapKeywordsPGError(err, ""))
		}
		row.CreatedAt = row.CreatedAt.UTC()
		if row.FetchedAt != nil {
			ft := row.FetchedAt.UTC()
			row.FetchedAt = &ft
		}
		pts, err := parseMonthlySearchesPG(monthlyRaw)
		if err != nil {
			return keywords.SavedKeywordListPage{}, err
		}
		row.MonthlySearches = pts
		row.Tags = make([]keywords.SavedKeywordTag, 0)

		rowIdxByID[row.ID] = len(resultRows)
		rowIDs = append(rowIDs, row.ID)
		resultRows = append(resultRows, row)
	}
	if err := rows.Err(); err != nil {
		return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: iterate saved keywords: %w", mapKeywordsPGError(err, ""))
	}
	rows.Close()

	if len(rowIDs) > 0 {
		tagRows, err := r.pool.Query(ctx, `
			SELECT a.saved_keyword_id, t.id, t.project_id, t.name, t.normalized_name, t.color, t.created_at
			FROM public.saved_keyword_tag_assignments a
			JOIN public.saved_keyword_tags t ON t.id = a.tag_id
			WHERE a.saved_keyword_id = ANY($1::uuid[])
			  AND t.project_id = $2
			ORDER BY t.normalized_name ASC, t.id ASC
		`, rowIDs, filter.ProjectID)
		if err != nil {
			return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: load row tags: %w", mapKeywordsPGError(err, ""))
		}
		defer tagRows.Close()

		for tagRows.Next() {
			var (
				kwID uuid.UUID
				tg   keywords.SavedKeywordTag
			)
			if err := tagRows.Scan(&kwID, &tg.ID, &tg.ProjectID, &tg.Name, &tg.NormalizedName, &tg.Color, &tg.CreatedAt); err != nil {
				return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: scan row tag: %w", mapKeywordsPGError(err, ""))
			}
			tg.CreatedAt = tg.CreatedAt.UTC()
			if idx, ok := rowIdxByID[kwID]; ok {
				resultRows[idx].Tags = append(resultRows[idx].Tags, tg)
			}
		}
		if err := tagRows.Err(); err != nil {
			return keywords.SavedKeywordListPage{}, fmt.Errorf("keywords: iterate row tags: %w", mapKeywordsPGError(err, ""))
		}
		tagRows.Close()
	}

	tagSummaries, err := listTagsPG(ctx, r.pool, filter.ProjectID)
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
	if err := verifyActiveProjectPG(ctx, r.pool, projectID); err != nil {
		return nil, err
	}

	baseSQL := `
		SELECT sk.id, sk.project_id, sk.keyword, sk.location_code, sk.language_code, sk.created_at,
		       km.search_volume, km.cpc, km.competition, km.keyword_difficulty, km.intent,
		       km.monthly_searches, km.fetched_at
		FROM public.saved_keywords sk
		LEFT JOIN public.keyword_metrics km
		  ON km.project_id = sk.project_id
		 AND km.keyword = sk.keyword
		 AND km.location_code = sk.location_code
		 AND km.language_code = sk.language_code
		WHERE sk.project_id = $1
	`

	var (
		rows pgx.Rows
		err  error
	)
	if len(ids) > 0 {
		uniqueIDs := dedupeUUIDsPG(ids)
		if len(uniqueIDs) == 0 {
			return make([]keywords.SavedKeywordRow, 0), nil
		}
		rows, err = r.pool.Query(ctx, baseSQL+` AND sk.id = ANY($2::uuid[]) ORDER BY sk.created_at DESC, sk.id ASC`, projectID, uniqueIDs)
	} else {
		rows, err = r.pool.Query(ctx, baseSQL+` ORDER BY sk.created_at DESC, sk.id ASC`, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("keywords: list for refresh: %w", mapKeywordsPGError(err, ""))
	}
	defer rows.Close()

	out := make([]keywords.SavedKeywordRow, 0)
	for rows.Next() {
		var (
			row        keywords.SavedKeywordRow
			monthlyRaw []byte
		)
		if err := rows.Scan(
			&row.ID,
			&row.ProjectID,
			&row.Keyword,
			&row.LocationCode,
			&row.LanguageCode,
			&row.CreatedAt,
			&row.SearchVolume,
			&row.CPC,
			&row.Competition,
			&row.KeywordDifficulty,
			&row.Intent,
			&monthlyRaw,
			&row.FetchedAt,
		); err != nil {
			return nil, fmt.Errorf("keywords: scan refresh row: %w", mapKeywordsPGError(err, ""))
		}
		row.CreatedAt = row.CreatedAt.UTC()
		if row.FetchedAt != nil {
			ft := row.FetchedAt.UTC()
			row.FetchedAt = &ft
		}
		pts, err := parseMonthlySearchesPG(monthlyRaw)
		if err != nil {
			return nil, err
		}
		row.MonthlySearches = pts
		row.Tags = make([]keywords.SavedKeywordTag, 0)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("keywords: iterate refresh rows: %w", mapKeywordsPGError(err, ""))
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
	lang, err := normalizeLanguageCodePG(in.LanguageCode)
	if err != nil {
		return nil, err
	}

	uniqueKWs := make([]string, 0, len(in.Keywords))
	seenKWs := make(map[string]struct{}, len(in.Keywords))
	for _, raw := range in.Keywords {
		kw, err := normalizeKeywordPG(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seenKWs[kw]; dup {
			continue
		}
		seenKWs[kw] = struct{}{}
		uniqueKWs = append(uniqueKWs, kw)
	}

	tags, err := dedupeNormalizedTagsPG(in.TagNames)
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

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("keywords: begin save tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, in.ProjectID); err != nil {
		return nil, err
	}

	now := time.Now().UTC()

	// Insert saved keywords in 500-row chunks.
	for start := 0; start < len(uniqueKWs); start += pgKeywordsWriteChunkSize {
		end := min(start+pgKeywordsWriteChunkSize, len(uniqueKWs))
		chunk := uniqueKWs[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO public.saved_keywords (id, project_id, keyword, location_code, language_code, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, kw := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			base := i * 6
			fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4, base+5, base+6)
			args = append(args, uuid.New(), in.ProjectID, kw, in.LocationCode, lang, now)
		}
		b.WriteString(` ON CONFLICT (project_id, keyword, location_code, language_code) DO NOTHING`)
		if _, err := tx.Exec(ctx, b.String(), args...); err != nil {
			return nil, fmt.Errorf("keywords: insert saved keywords: %w", mapKeywordsPGError(err, ""))
		}
	}

	// Fetch back IDs for all requested keywords (inserted or pre-existing).
	idByKW := make(map[string]uuid.UUID, len(uniqueKWs))
	for start := 0; start < len(uniqueKWs); start += pgKeywordsWriteChunkSize {
		end := min(start+pgKeywordsWriteChunkSize, len(uniqueKWs))
		chunk := uniqueKWs[start:end]
		rows, err := tx.Query(ctx, `
			SELECT keyword, id
			FROM public.saved_keywords
			WHERE project_id = $1 AND location_code = $2 AND language_code = $3 AND keyword = ANY($4::text[])
		`, in.ProjectID, in.LocationCode, lang, chunk)
		if err != nil {
			return nil, fmt.Errorf("keywords: fetch saved keyword ids: %w", mapKeywordsPGError(err, ""))
		}
		for rows.Next() {
			var kw string
			var id uuid.UUID
			if err := rows.Scan(&kw, &id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("keywords: scan saved keyword id: %w", mapKeywordsPGError(err, ""))
			}
			idByKW[kw] = id
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("keywords: iterate saved keyword ids: %w", mapKeywordsPGError(err, ""))
		}
		rows.Close()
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
		tagByNorm, err := ensureTagsPG(ctx, tx, in.ProjectID, tags, now)
		if err != nil {
			return nil, err
		}

		if tagMode == "replace" {
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.saved_keyword_tag_assignments
				WHERE saved_keyword_id = ANY($1::uuid[])
			`, savedIDs); err != nil {
				return nil, fmt.Errorf("keywords: clear existing tag assignments: %w", mapKeywordsPGError(err, ""))
			}
		}

		pairs := make([]tagAssignmentPairPG, 0, len(savedIDs)*len(tags))
		for _, kwID := range savedIDs {
			for _, tg := range tags {
				resolved, ok := tagByNorm[tg.norm]
				if !ok || resolved.ID == uuid.Nil {
					return nil, fmt.Errorf("%w: failed to resolve tag %q", domain.ErrDatabase, tg.norm)
				}
				pairs = append(pairs, tagAssignmentPairPG{savedKeywordID: kwID, tagID: resolved.ID})
			}
		}
		if err := insertTagAssignmentsPG(ctx, tx, pairs, now); err != nil {
			return nil, err
		}
	}

	if len(metrics) > 0 {
		if _, err := upsertKeywordMetricsTxPG(ctx, tx, in.ProjectID, metrics); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("keywords: commit save tx: %w", mapKeywordsPGError(err, ""))
	}
	return savedIDs, nil
}

type keywordMarketKeyPG struct {
	keyword      string
	locationCode int
	languageCode string
}

type marketGroupKeyPG struct {
	locationCode int
	languageCode string
}

// ImportKeywordsAtomic imports saved keywords, tags, and optional metrics in one all-or-nothing transaction.
func (r *KeywordsRepository) ImportKeywordsAtomic(ctx context.Context, projectID uuid.UUID, rows []keywords.ImportKeywordRecord) ([]uuid.UUID, error) {
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("keywords: begin import tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("keywords: commit empty import tx: %w", mapKeywordsPGError(err, ""))
		}
		return make([]uuid.UUID, 0), nil
	}

	type mergedRecord struct {
		key      keywordMarketKeyPG
		tagNorms []string
		tagSet   map[string]struct{}
		metric   *keywords.KeywordMetricUpsert
	}

	orderedKeys := make([]keywordMarketKeyPG, 0, len(rows))
	recordsByKey := make(map[keywordMarketKeyPG]*mergedRecord, len(rows))
	allTags := make([]normalizedTagPG, 0)
	allTagSeen := make(map[string]struct{})

	for _, rec := range rows {
		kw, err := normalizeKeywordPG(rec.Keyword)
		if err != nil {
			return nil, err
		}
		if rec.LocationCode <= 0 {
			return nil, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
		}
		lang, err := normalizeLanguageCodePG(rec.LanguageCode)
		if err != nil {
			return nil, err
		}

		recTags, err := dedupeNormalizedTagsPG(rec.TagNames)
		if err != nil {
			return nil, err
		}
		for _, tg := range recTags {
			if _, ok := allTagSeen[tg.norm]; !ok {
				allTagSeen[tg.norm] = struct{}{}
				allTags = append(allTags, tg)
			}
		}

		key := keywordMarketKeyPG{keyword: kw, locationCode: rec.LocationCode, languageCode: lang}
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

	now := time.Now().UTC()

	// Insert saved keywords in 500-row chunks.
	for start := 0; start < len(orderedKeys); start += pgKeywordsWriteChunkSize {
		end := min(start+pgKeywordsWriteChunkSize, len(orderedKeys))
		chunk := orderedKeys[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO public.saved_keywords (id, project_id, keyword, location_code, language_code, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			base := i * 6
			fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4, base+5, base+6)
			args = append(args, uuid.New(), projectID, k.keyword, k.locationCode, k.languageCode, now)
		}
		b.WriteString(` ON CONFLICT (project_id, keyword, location_code, language_code) DO NOTHING`)
		if _, err := tx.Exec(ctx, b.String(), args...); err != nil {
			return nil, fmt.Errorf("keywords: import insert saved keywords: %w", mapKeywordsPGError(err, ""))
		}
	}

	// Group by (location_code, language_code) to resolve all saved_keyword IDs.
	byMarket := make(map[marketGroupKeyPG][]string)
	for _, k := range orderedKeys {
		mg := marketGroupKeyPG{locationCode: k.locationCode, languageCode: k.languageCode}
		byMarket[mg] = append(byMarket[mg], k.keyword)
	}
	idByKey := make(map[keywordMarketKeyPG]uuid.UUID, len(orderedKeys))
	for mg, kws := range byMarket {
		for start := 0; start < len(kws); start += pgKeywordsWriteChunkSize {
			end := min(start+pgKeywordsWriteChunkSize, len(kws))
			chunk := kws[start:end]
			qRows, err := tx.Query(ctx, `
				SELECT keyword, id
				FROM public.saved_keywords
				WHERE project_id = $1 AND location_code = $2 AND language_code = $3 AND keyword = ANY($4::text[])
			`, projectID, mg.locationCode, mg.languageCode, chunk)
			if err != nil {
				return nil, fmt.Errorf("keywords: import resolve ids: %w", mapKeywordsPGError(err, ""))
			}
			for qRows.Next() {
				var kw string
				var id uuid.UUID
				if err := qRows.Scan(&kw, &id); err != nil {
					qRows.Close()
					return nil, fmt.Errorf("keywords: import scan id: %w", mapKeywordsPGError(err, ""))
				}
				idByKey[keywordMarketKeyPG{keyword: kw, locationCode: mg.locationCode, languageCode: mg.languageCode}] = id
			}
			if err := qRows.Err(); err != nil {
				qRows.Close()
				return nil, fmt.Errorf("keywords: import iterate ids: %w", mapKeywordsPGError(err, ""))
			}
			qRows.Close()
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
		tagByNorm, err := ensureTagsPG(ctx, tx, projectID, allTags, now)
		if err != nil {
			return nil, err
		}
		var pairs []tagAssignmentPairPG
		for _, k := range orderedKeys {
			rec := recordsByKey[k]
			kwID := idByKey[k]
			for _, norm := range rec.tagNorms {
				resolved, ok := tagByNorm[norm]
				if !ok || resolved.ID == uuid.Nil {
					return nil, fmt.Errorf("%w: import failed to resolve tag %q", domain.ErrDatabase, norm)
				}
				pairs = append(pairs, tagAssignmentPairPG{savedKeywordID: kwID, tagID: resolved.ID})
			}
		}
		if err := insertTagAssignmentsPG(ctx, tx, pairs, now); err != nil {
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
		if _, err := upsertKeywordMetricsTxPG(ctx, tx, projectID, metrics); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("keywords: commit import tx: %w", mapKeywordsPGError(err, ""))
	}
	return savedIDs, nil
}

// RemoveSavedKeywords deletes saved keywords scoped strictly to projectID.
func (r *KeywordsRepository) RemoveSavedKeywords(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("keywords: begin remove tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, projectID); err != nil {
		return 0, err
	}

	uniqueIDs := dedupeUUIDsPG(ids)
	if len(uniqueIDs) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("keywords: commit empty remove tx: %w", mapKeywordsPGError(err, ""))
		}
		return 0, nil
	}

	tag, err := tx.Exec(ctx, `
		DELETE FROM public.saved_keywords
		WHERE project_id = $1 AND id = ANY($2::uuid[])
	`, projectID, uniqueIDs)
	if err != nil {
		return 0, fmt.Errorf("keywords: delete saved keywords: %w", mapKeywordsPGError(err, ""))
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("keywords: commit remove tx: %w", mapKeywordsPGError(err, ""))
	}
	return int(tag.RowsAffected()), nil
}

// UpsertKeywordMetrics upserts national keyword metrics in 100-row chunks inside one transaction.
func (r *KeywordsRepository) UpsertKeywordMetrics(ctx context.Context, projectID uuid.UUID, metrics []keywords.KeywordMetricUpsert) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("keywords: begin metrics upsert tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, projectID); err != nil {
		return 0, err
	}
	if len(metrics) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("keywords: commit empty metrics upsert tx: %w", mapKeywordsPGError(err, ""))
		}
		return 0, nil
	}

	count, err := upsertKeywordMetricsTxPG(ctx, tx, projectID, metrics)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("keywords: commit metrics upsert tx: %w", mapKeywordsPGError(err, ""))
	}
	return count, nil
}

func upsertKeywordMetricsTxPG(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, metrics []keywords.KeywordMetricUpsert) (int, error) {
	type preparedMetric struct {
		key         keywordMarketKeyPG
		volume      *int
		cpc         *float64
		competition *float64
		kd          *int
		intent      *string
		monthlyJSON string
		fetchedAt   time.Time
	}

	// Deduplicate within the batch (last write wins) to avoid PG SQLSTATE 21000 on multi-row ON CONFLICT DO UPDATE.
	orderedKeys := make([]keywordMarketKeyPG, 0, len(metrics))
	byKey := make(map[keywordMarketKeyPG]preparedMetric, len(metrics))
	now := time.Now().UTC()

	for _, m := range metrics {
		kw, err := normalizeKeywordPG(m.Keyword)
		if err != nil {
			return 0, err
		}
		if m.LocationCode <= 0 {
			return 0, fmt.Errorf("%w: metric location_code must be positive", domain.ErrValidation)
		}
		lang, err := normalizeLanguageCodePG(m.LanguageCode)
		if err != nil {
			return 0, err
		}
		monthlyJSON, err := marshalMonthlySearchesPG(m.MonthlySearches)
		if err != nil {
			return 0, err
		}
		fetchedAt := m.FetchedAt.UTC()
		if m.FetchedAt.IsZero() {
			fetchedAt = now
		}

		key := keywordMarketKeyPG{keyword: kw, locationCode: m.LocationCode, languageCode: lang}
		if _, exists := byKey[key]; !exists {
			orderedKeys = append(orderedKeys, key)
		}
		byKey[key] = preparedMetric{
			key:         key,
			volume:      m.SearchVolume,
			cpc:         m.CPC,
			competition: m.Competition,
			kd:          m.KeywordDifficulty,
			intent:      sanitizeStringPtr(m.Intent),
			monthlyJSON: monthlyJSON,
			fetchedAt:   fetchedAt,
		}
	}

	totalAffected := 0
	for start := 0; start < len(orderedKeys); start += pgKeywordsMetricsChunkSize {
		end := min(start+pgKeywordsMetricsChunkSize, len(orderedKeys))
		chunkKeys := orderedKeys[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO public.keyword_metrics (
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
			base := i * 12
			fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d::jsonb,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6,
				base+7, base+8, base+9, base+10, base+11, base+12)
			args = append(args,
				uuid.New(), projectID, pm.key.keyword, pm.key.locationCode, pm.key.languageCode,
				pm.volume, pm.cpc, pm.competition, pm.kd, pm.intent,
				pm.monthlyJSON, pm.fetchedAt,
			)
		}
		b.WriteString(`
			ON CONFLICT (project_id, keyword, location_code, language_code) DO UPDATE SET
				search_volume      = EXCLUDED.search_volume,
				cpc                = EXCLUDED.cpc,
				competition        = EXCLUDED.competition,
				keyword_difficulty = EXCLUDED.keyword_difficulty,
				intent             = EXCLUDED.intent,
				monthly_searches   = EXCLUDED.monthly_searches,
				fetched_at         = EXCLUDED.fetched_at
		`)
		tag, err := tx.Exec(ctx, b.String(), args...)
		if err != nil {
			return 0, fmt.Errorf("keywords: upsert metrics: %w", mapKeywordsPGError(err, ""))
		}
		totalAffected += int(tag.RowsAffected())
	}
	return totalAffected, nil
}

// GetCachedKeywordMetrics reads stored national keyword_metrics in 500-key chunks, keyed by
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

	for start := 0; start < len(keys); start += pgKeywordsWriteChunkSize {
		end := min(start+pgKeywordsWriteChunkSize, len(keys))
		if err := r.scanCachedKeywordMetricsPG(ctx, projectID, locationCode, lang, keys[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r *KeywordsRepository) scanCachedKeywordMetricsPG(ctx context.Context, projectID uuid.UUID, locationCode int, lang string, chunk []string, out map[string]keywords.CachedKeywordMetric) error {
	rows, err := r.pool.Query(ctx, `
		SELECT keyword, search_volume, keyword_difficulty, cpc, fetched_at
		FROM public.keyword_metrics
		WHERE project_id = $1 AND location_code = $2 AND language_code = $3 AND keyword = ANY($4::text[])
	`, projectID, locationCode, lang, chunk)
	if err != nil {
		return fmt.Errorf("keywords: query cached metrics: %w", mapKeywordsPGError(err, ""))
	}
	defer rows.Close()
	for rows.Next() {
		var (
			kw string
			m  keywords.CachedKeywordMetric
		)
		if err := rows.Scan(&kw, &m.SearchVolume, &m.KeywordDifficulty, &m.CPC, &m.FetchedAt); err != nil {
			return fmt.Errorf("keywords: scan cached metric: %w", mapKeywordsPGError(err, ""))
		}
		m.FetchedAt = m.FetchedAt.UTC()
		out[kw] = m
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("keywords: iterate cached metrics: %w", mapKeywordsPGError(err, ""))
	}
	return nil
}

// ListTags returns all tags for an active project with their assigned saved keyword counts.
func (r *KeywordsRepository) ListTags(ctx context.Context, projectID uuid.UUID) ([]keywords.SavedKeywordTagSummary, error) {
	if err := verifyActiveProjectPG(ctx, r.pool, projectID); err != nil {
		return nil, err
	}
	return listTagsPG(ctx, r.pool, projectID)
}

func listTagsPG(ctx context.Context, q pgQuerier, projectID uuid.UUID) ([]keywords.SavedKeywordTagSummary, error) {
	rows, err := q.Query(ctx, `
		SELECT t.id, t.name, t.normalized_name, t.color, COUNT(a.saved_keyword_id) AS keyword_count
		FROM public.saved_keyword_tags t
		LEFT JOIN public.saved_keyword_tag_assignments a ON a.tag_id = t.id
		WHERE t.project_id = $1
		GROUP BY t.id, t.name, t.normalized_name, t.color
		ORDER BY t.normalized_name ASC, t.id ASC
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("keywords: list tags: %w", mapKeywordsPGError(err, ""))
	}
	defer rows.Close()

	out := make([]keywords.SavedKeywordTagSummary, 0)
	for rows.Next() {
		var s keywords.SavedKeywordTagSummary
		if err := rows.Scan(&s.ID, &s.Name, &s.NormalizedName, &s.Color, &s.KeywordCount); err != nil {
			return nil, fmt.Errorf("keywords: scan tag summary: %w", mapKeywordsPGError(err, ""))
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("keywords: iterate tag summaries: %w", mapKeywordsPGError(err, ""))
	}
	return out, nil
}

// ManageSavedKeywordTags adds tags by name and/or detaches tags by ID across project-owned saved keywords.
func (r *KeywordsRepository) ManageSavedKeywordTags(ctx context.Context, in keywords.ManageTagsInput) (keywords.ManageTagsResult, error) {
	if in.ProjectID == uuid.Nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	addTags, err := dedupeNormalizedTagsPG(in.AddTagNames)
	if err != nil {
		return keywords.ManageTagsResult{}, err
	}
	uniqueKWIDs := dedupeUUIDsPG(in.SavedKeywordIDs)
	uniqueRemoveTagIDs := dedupeUUIDsPG(in.RemoveTagIDs)

	res := keywords.ManageTagsResult{
		AddedTags:     make([]keywords.SavedKeywordTag, 0),
		RemovedTagIDs: make([]uuid.UUID, 0),
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("keywords: begin manage tags tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, in.ProjectID); err != nil {
		return keywords.ManageTagsResult{}, err
	}

	if len(uniqueKWIDs) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: commit empty manage tags tx: %w", mapKeywordsPGError(err, ""))
		}
		return res, nil
	}

	// Strictly filter target saved keywords to those owned by in.ProjectID.
	kwRows, err := tx.Query(ctx, `
		SELECT id FROM public.saved_keywords
		WHERE project_id = $1 AND id = ANY($2::uuid[])
		ORDER BY id ASC
	`, in.ProjectID, uniqueKWIDs)
	if err != nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("keywords: verify owned keywords: %w", mapKeywordsPGError(err, ""))
	}
	ownedKWIDs := make([]uuid.UUID, 0, len(uniqueKWIDs))
	for kwRows.Next() {
		var id uuid.UUID
		if err := kwRows.Scan(&id); err != nil {
			kwRows.Close()
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: scan owned keyword id: %w", mapKeywordsPGError(err, ""))
		}
		ownedKWIDs = append(ownedKWIDs, id)
	}
	if err := kwRows.Err(); err != nil {
		kwRows.Close()
		return keywords.ManageTagsResult{}, fmt.Errorf("keywords: iterate owned keyword ids: %w", mapKeywordsPGError(err, ""))
	}
	kwRows.Close()

	if len(ownedKWIDs) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: commit noop manage tags tx: %w", mapKeywordsPGError(err, ""))
		}
		return res, nil
	}

	now := time.Now().UTC()

	if len(addTags) > 0 {
		tagByNorm, err := ensureTagsPG(ctx, tx, in.ProjectID, addTags, now)
		if err != nil {
			return keywords.ManageTagsResult{}, err
		}

		added := make([]keywords.SavedKeywordTag, 0, len(addTags))
		pairs := make([]tagAssignmentPairPG, 0, len(ownedKWIDs)*len(addTags))
		for _, tg := range addTags {
			fullTag, ok := tagByNorm[tg.norm]
			if !ok || fullTag.ID == uuid.Nil {
				return keywords.ManageTagsResult{}, fmt.Errorf("%w: failed to resolve tag %q", domain.ErrDatabase, tg.norm)
			}
			added = append(added, fullTag)
			for _, kwID := range ownedKWIDs {
				pairs = append(pairs, tagAssignmentPairPG{savedKeywordID: kwID, tagID: fullTag.ID})
			}
		}
		if err := insertTagAssignmentsPG(ctx, tx, pairs, now); err != nil {
			return keywords.ManageTagsResult{}, err
		}
		res.AddedTags = added
		res.TaggedCount = len(ownedKWIDs)
	}

	if len(uniqueRemoveTagIDs) > 0 {
		// Strictly filter tag IDs to those owned by in.ProjectID.
		tRows, err := tx.Query(ctx, `
			SELECT id FROM public.saved_keyword_tags
			WHERE project_id = $1 AND id = ANY($2::uuid[])
			ORDER BY id ASC
		`, in.ProjectID, uniqueRemoveTagIDs)
		if err != nil {
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: verify owned remove tags: %w", mapKeywordsPGError(err, ""))
		}
		ownedRemoveTagIDs := make([]uuid.UUID, 0, len(uniqueRemoveTagIDs))
		for tRows.Next() {
			var id uuid.UUID
			if err := tRows.Scan(&id); err != nil {
				tRows.Close()
				return keywords.ManageTagsResult{}, fmt.Errorf("keywords: scan owned remove tag id: %w", mapKeywordsPGError(err, ""))
			}
			ownedRemoveTagIDs = append(ownedRemoveTagIDs, id)
		}
		if err := tRows.Err(); err != nil {
			tRows.Close()
			return keywords.ManageTagsResult{}, fmt.Errorf("keywords: iterate owned remove tag ids: %w", mapKeywordsPGError(err, ""))
		}
		tRows.Close()

		if len(ownedRemoveTagIDs) > 0 {
			delRows, err := tx.Query(ctx, `
				DELETE FROM public.saved_keyword_tag_assignments
				WHERE saved_keyword_id = ANY($1::uuid[])
				  AND tag_id = ANY($2::uuid[])
				RETURNING tag_id
			`, ownedKWIDs, ownedRemoveTagIDs)
			if err != nil {
				return keywords.ManageTagsResult{}, fmt.Errorf("keywords: remove tag assignments: %w", mapKeywordsPGError(err, ""))
			}
			removedSet := make(map[uuid.UUID]struct{})
			for delRows.Next() {
				var tid uuid.UUID
				if err := delRows.Scan(&tid); err != nil {
					delRows.Close()
					return keywords.ManageTagsResult{}, fmt.Errorf("keywords: scan removed tag id: %w", mapKeywordsPGError(err, ""))
				}
				res.RemovedAssignments++
				removedSet[tid] = struct{}{}
			}
			if err := delRows.Err(); err != nil {
				delRows.Close()
				return keywords.ManageTagsResult{}, fmt.Errorf("keywords: iterate removed tag ids: %w", mapKeywordsPGError(err, ""))
			}
			delRows.Close()

			for _, tid := range ownedRemoveTagIDs {
				if _, ok := removedSet[tid]; ok {
					res.RemovedTagIDs = append(res.RemovedTagIDs, tid)
				}
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return keywords.ManageTagsResult{}, fmt.Errorf("keywords: commit manage tags tx: %w", mapKeywordsPGError(err, ""))
	}
	return res, nil
}

// UpdateTag renames a tag and/or updates its color, strictly scoped to projectID.
func (r *KeywordsRepository) UpdateTag(ctx context.Context, projectID, tagID uuid.UUID, patch keywords.UpdateTagInput) (keywords.SavedKeywordTag, error) {
	if projectID == uuid.Nil || tagID == uuid.Nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("%w: project_id and tag_id are required", domain.ErrValidation)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("keywords: begin update tag tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, projectID); err != nil {
		return keywords.SavedKeywordTag{}, err
	}

	setClauses := make([]string, 0, 3)
	args := make([]any, 0, 5)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if patch.Name != nil {
		name, norm, err := normalizeTagNamePG(*patch.Name)
		if err != nil {
			return keywords.SavedKeywordTag{}, err
		}
		setClauses = append(setClauses,
			"name = "+nextArg(name),
			"normalized_name = "+nextArg(norm),
		)
	}
	if patch.ColorSet {
		setClauses = append(setClauses, "color = "+nextArg(sanitizeStringPtr(patch.Color)))
	}

	var out keywords.SavedKeywordTag
	if len(setClauses) == 0 {
		err = tx.QueryRow(ctx, `
			SELECT id, project_id, name, normalized_name, color, created_at
			FROM public.saved_keyword_tags
			WHERE id = $1 AND project_id = $2
		`, tagID, projectID).Scan(&out.ID, &out.ProjectID, &out.Name, &out.NormalizedName, &out.Color, &out.CreatedAt)
	} else {
		tagIDArg := nextArg(tagID)
		projIDArg := nextArg(projectID)
		query := `UPDATE public.saved_keyword_tags SET ` + strings.Join(setClauses, ", ") +
			` WHERE id = ` + tagIDArg + ` AND project_id = ` + projIDArg +
			` RETURNING id, project_id, name, normalized_name, color, created_at`
		err = tx.QueryRow(ctx, query, args...).Scan(&out.ID, &out.ProjectID, &out.Name, &out.NormalizedName, &out.Color, &out.CreatedAt)
	}
	if err != nil {
		return keywords.SavedKeywordTag{}, mapKeywordsPGError(err, "tag not found")
	}
	out.CreatedAt = out.CreatedAt.UTC()

	if err := tx.Commit(ctx); err != nil {
		return keywords.SavedKeywordTag{}, fmt.Errorf("keywords: commit update tag tx: %w", mapKeywordsPGError(err, ""))
	}
	return out, nil
}

// DeleteTag removes an unassigned tag strictly scoped to projectID, rejecting with domain.ErrTagInUse if assignments exist.
func (r *KeywordsRepository) DeleteTag(ctx context.Context, projectID, tagID uuid.UUID) error {
	if projectID == uuid.Nil || tagID == uuid.Nil {
		return fmt.Errorf("%w: project_id and tag_id are required", domain.ErrValidation)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("keywords: begin delete tag tx: %w", mapKeywordsPGError(err, ""))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := verifyActiveProjectPG(ctx, tx, projectID); err != nil {
		return err
	}

	var existingID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT id FROM public.saved_keyword_tags
		WHERE id = $1 AND project_id = $2
		FOR UPDATE
	`, tagID, projectID).Scan(&existingID); err != nil {
		return mapKeywordsPGError(err, "tag not found")
	}

	var assignedCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.saved_keyword_tag_assignments WHERE tag_id = $1
	`, tagID).Scan(&assignedCount); err != nil {
		return fmt.Errorf("keywords: count tag assignments: %w", mapKeywordsPGError(err, ""))
	}
	if assignedCount > 0 {
		return fmt.Errorf("%w: tag is assigned to %d saved keyword(s)", domain.ErrTagInUse, assignedCount)
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM public.saved_keyword_tags WHERE id = $1 AND project_id = $2
	`, tagID, projectID); err != nil {
		return fmt.Errorf("keywords: delete tag: %w", mapKeywordsPGError(err, ""))
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("keywords: commit delete tag tx: %w", mapKeywordsPGError(err, ""))
	}
	return nil
}

func ensureTagsPG(ctx context.Context, tx pgx.Tx, projectID uuid.UUID, tags []normalizedTagPG, now time.Time) (map[string]keywords.SavedKeywordTag, error) {
	sorted := make([]normalizedTagPG, len(tags))
	copy(sorted, tags)
	slices.SortFunc(sorted, func(a, b normalizedTagPG) int {
		return cmp.Compare(a.norm, b.norm)
	})

	out := make(map[string]keywords.SavedKeywordTag, len(sorted))
	for start := 0; start < len(sorted); start += pgKeywordsWriteChunkSize {
		end := min(start+pgKeywordsWriteChunkSize, len(sorted))
		chunk := sorted[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO public.saved_keyword_tags (id, project_id, name, normalized_name, color, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, tg := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			base := i * 6
			fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4, base+5, base+6)
			args = append(args, uuid.New(), projectID, tg.name, tg.norm, nil, now)
		}
		// Lock existing conflicting tags atomically (FOR NO KEY UPDATE) while preserving
		// existing name/color untouched so concurrent DeleteTag (FOR UPDATE) cannot delete
		// a tag between ensureTagsPG and insertTagAssignmentsPG under READ COMMITTED.
		b.WriteString(` ON CONFLICT (project_id, normalized_name) DO UPDATE SET name = public.saved_keyword_tags.name RETURNING id, project_id, name, normalized_name, color, created_at`)
		rows, err := tx.Query(ctx, b.String(), args...)
		if err != nil {
			return nil, fmt.Errorf("keywords: ensure tags: %w", mapKeywordsPGError(err, ""))
		}
		for rows.Next() {
			var tg keywords.SavedKeywordTag
			if err := rows.Scan(&tg.ID, &tg.ProjectID, &tg.Name, &tg.NormalizedName, &tg.Color, &tg.CreatedAt); err != nil {
				rows.Close()
				return nil, fmt.Errorf("keywords: scan ensured tag: %w", mapKeywordsPGError(err, ""))
			}
			tg.CreatedAt = tg.CreatedAt.UTC()
			out[tg.NormalizedName] = tg
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("keywords: iterate ensured tags: %w", mapKeywordsPGError(err, ""))
		}
		rows.Close()
	}

	for _, tg := range tags {
		resolved, ok := out[tg.norm]
		if !ok || resolved.ID == uuid.Nil {
			return nil, fmt.Errorf("%w: failed to resolve tag %q", domain.ErrDatabase, tg.norm)
		}
	}
	return out, nil
}

type tagAssignmentPairPG struct {
	savedKeywordID uuid.UUID
	tagID          uuid.UUID
}

func insertTagAssignmentsPG(ctx context.Context, tx pgx.Tx, pairs []tagAssignmentPairPG, now time.Time) error {
	if len(pairs) == 0 {
		return nil
	}
	for start := 0; start < len(pairs); start += pgKeywordsWriteChunkSize {
		end := min(start+pgKeywordsWriteChunkSize, len(pairs))
		chunk := pairs[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO public.saved_keyword_tag_assignments (id, saved_keyword_id, tag_id, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*4)
		for i, p := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			base := i * 4
			fmt.Fprintf(&b, "($%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4)
			args = append(args, uuid.New(), p.savedKeywordID, p.tagID, now)
		}
		b.WriteString(` ON CONFLICT (saved_keyword_id, tag_id) DO NOTHING`)
		if _, err := tx.Exec(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("keywords: insert tag assignments: %w", mapKeywordsPGError(err, ""))
		}
	}
	return nil
}
