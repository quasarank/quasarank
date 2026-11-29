package projctx

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	maxBrandNameRunes      = 120
	maxCustomSlugChars     = 60
	maxTitleRunes          = 120
	maxCompetitorNameRunes = 120
	maxNotesRunes          = 500
	maxTopicRunes          = 200
	maxKeyPageURLRunes     = 2048
	maxResearchLogRunes    = 1000
	maxBatchItemsPerOp     = 100
)

var (
	customSlugPattern    = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	schemeWithSlashesPat = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
)

// validationErr wraps domain.ErrValidation while preserving an exact user-facing message
// (such as "updates[i] was rejected (nothing in this batch was applied): ...").
type validationErr struct {
	msg string
}

func (e *validationErr) Error() string {
	return e.msg
}

func (e *validationErr) Unwrap() error {
	return domain.ErrValidation
}

func validationError(msg string) error {
	return &validationErr{msg: msg}
}

func cleanValidationReason(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimPrefix(err.Error(), domain.ErrValidation.Error()+": ")
}

// NormalizeKeyPageURL canonicalizes a key-page URL so the same page always resolves
// to one row: forces https, strips leading www. and #fragment, validates and lowercases
// the host via projects.NormalizeDomain, preserves path and query, and strips the trailing
// slash on a bare root without query.
func NormalizeKeyPageURL(raw string) (string, error) {
	sanitized := domain.SanitizeNUL(raw)
	if strings.ContainsAny(sanitized, "\r\n\t") {
		return "", validationError(fmt.Sprintf("Not a valid page URL: %s", raw))
	}

	input := strings.TrimSpace(sanitized)
	if input == "" || utf8.RuneCountInString(input) > maxKeyPageURLRunes {
		return "", validationError(fmt.Sprintf("Not a valid page URL: %s", raw))
	}

	withScheme := input
	if !schemeWithSlashesPat.MatchString(input) {
		withScheme = "https://" + input
	}

	u, err := url.Parse(withScheme)
	if err != nil || u.Opaque != "" {
		return "", validationError(fmt.Sprintf("Not a valid page URL: %s", raw))
	}

	origScheme := strings.ToLower(u.Scheme)
	if origScheme != "http" && origScheme != "https" {
		return "", validationError(fmt.Sprintf("Not a valid page URL: %s", raw))
	}
	if u.User != nil || strings.ContainsAny(u.Host, " \t\r\n") {
		return "", validationError(fmt.Sprintf("Not a valid page URL: %s", raw))
	}

	normHost, err := projects.NormalizeDomain(u.Hostname())
	if err != nil {
		return "", validationError(fmt.Sprintf("Not a valid page URL: %s (%s)", raw, cleanValidationReason(err)))
	}

	port := u.Port()
	if port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", validationError(fmt.Sprintf("Not a valid page URL: %s", raw))
		}
	}
	if port == "" || (origScheme == "http" && port == "80") || port == "443" {
		u.Host = normHost
	} else {
		u.Host = normHost + ":" + port
	}

	u.Scheme = "https"
	u.Fragment = ""
	u.RawFragment = ""

	if u.Path == "" && (u.RawQuery != "" || u.ForceQuery) {
		u.Path = "/"
	}
	if u.Path == "/" && u.RawQuery == "" && !u.ForceQuery {
		u.Path = ""
		u.RawPath = ""
	}

	out := u.String()
	if utf8.RuneCountInString(out) > maxKeyPageURLRunes {
		return "", validationError(fmt.Sprintf("Key page URL exceeds %d characters", maxKeyPageURLRunes))
	}
	return out, nil
}

// CurrentState holds the project's pre-batch sets used to enforce evolving per-project caps.
type CurrentState struct {
	CustomKeys map[string]struct{}
	Domains    map[string]struct{}
	URLs       map[string]struct{}
}

// ResolvedOpKind identifies the normalized persistence operation produced by ResolveUpdates.
type ResolvedOpKind string

const (
	OpKindSetBrandName      ResolvedOpKind = "setBrandName"
	OpKindUpsertSection     ResolvedOpKind = "upsertSection"
	OpKindDeleteSection     ResolvedOpKind = "deleteSection"
	OpKindUpsertCompetitors ResolvedOpKind = "upsertCompetitors"
	OpKindDeleteCompetitors ResolvedOpKind = "deleteCompetitors"
	OpKindUpsertKeyPages    ResolvedOpKind = "upsertKeyPages"
	OpKindDeleteKeyPages    ResolvedOpKind = "deleteKeyPages"
	OpKindAppendResearchLog ResolvedOpKind = "appendResearchLog"
	OpKindDeleteResearchLog ResolvedOpKind = "deleteResearchLog"
)

// ResolvedCompetitorRow is one validated, normalized competitor upsert entry.
type ResolvedCompetitorRow struct {
	Domain string
	Name   *string
	Notes  *string
}

// ResolvedKeyPageRow is one validated, normalized key page upsert entry.
type ResolvedKeyPageRow struct {
	URL   string
	Role  *string // nil preserves stored role on update and defaults to "other" on insert.
	Topic *string
	Notes *string
}

// ResolvedOp is one validated, normalized write operation ready to execute inside a transaction.
type ResolvedOp struct {
	Kind        ResolvedOpKind
	BrandName   *string
	Key         string
	Title       *string
	Content     string
	Competitors []ResolvedCompetitorRow
	Domains     []string
	KeyPages    []ResolvedKeyPageRow
	URLs        []string
	Summary     string
	IDs         []uuid.UUID
}

// ResolveUpdates validates and normalizes an atomic batch of PatchOps against evolving project state.
// No storage writes occur here; any rejection at index i fails the entire batch cleanly.
func ResolveUpdates(ops []PatchOp, state CurrentState) ([]ResolvedOp, error) {
	if len(ops) < 1 || len(ops) > MaxUpdatesPerBatch {
		return nil, validationError(fmt.Sprintf("updates must contain between 1 and %d operations", MaxUpdatesPerBatch))
	}

	customKeys := make(map[string]struct{}, len(state.CustomKeys))
	maps.Copy(customKeys, state.CustomKeys)
	domains := make(map[string]struct{}, len(state.Domains))
	maps.Copy(domains, state.Domains)
	urls := make(map[string]struct{}, len(state.URLs))
	maps.Copy(urls, state.URLs)

	resolved := make([]ResolvedOp, 0, len(ops))
	for i, op := range ops {
		r, err := resolveOne(op, customKeys, domains, urls)
		if err != nil {
			return nil, validationError(
				fmt.Sprintf("updates[%d] was rejected (nothing in this batch was applied): %s", i, cleanValidationReason(err)),
			)
		}
		resolved = append(resolved, r)
	}
	return resolved, nil
}

func resolveOne(
	op PatchOp,
	customKeys map[string]struct{},
	domains map[string]struct{},
	urls map[string]struct{},
) (ResolvedOp, error) {
	if err := checkDisjointFields(op); err != nil {
		return ResolvedOp{}, err
	}

	switch op.Op {
	case OpSetBrandName:
		if op.BrandName == nil {
			return ResolvedOp{}, fmt.Errorf("brand_name is required")
		}
		clean := strings.TrimSpace(domain.SanitizeNUL(*op.BrandName))
		if utf8.RuneCountInString(clean) > maxBrandNameRunes {
			return ResolvedOp{}, fmt.Errorf("brand_name must not exceed %d characters", maxBrandNameRunes)
		}
		var bn *string
		if clean != "" {
			bn = &clean
		}
		return ResolvedOp{Kind: OpKindSetBrandName, BrandName: bn}, nil

	case OpSetSection:
		if op.Section == nil {
			return ResolvedOp{}, fmt.Errorf("section is required")
		}
		if op.Content == nil {
			return ResolvedOp{}, fmt.Errorf("content is required")
		}
		secKey := strings.TrimSpace(domain.SanitizeNUL(*op.Section))
		if !isCanonicalSectionKey(secKey) {
			return ResolvedOp{}, fmt.Errorf("unsupported section key %q", *op.Section)
		}
		content := strings.TrimSpace(domain.SanitizeNUL(*op.Content))
		if err := assertProseFits(content); err != nil {
			return ResolvedOp{}, err
		}
		if content == "" {
			return ResolvedOp{Kind: OpKindDeleteSection, Key: secKey}, nil
		}
		return ResolvedOp{
			Kind:    OpKindUpsertSection,
			Key:     secKey,
			Title:   nil,
			Content: content,
		}, nil

	case OpSetCustomSection:
		if op.Slug == nil {
			return ResolvedOp{}, fmt.Errorf("slug is required")
		}
		if op.Content == nil {
			return ResolvedOp{}, fmt.Errorf("content is required")
		}
		slug, err := validateCustomSlug(*op.Slug)
		if err != nil {
			return ResolvedOp{}, err
		}
		var titlePtr *string
		if op.Title != nil {
			t := strings.TrimSpace(domain.SanitizeNUL(*op.Title))
			n := utf8.RuneCountInString(t)
			if n < 1 || n > maxTitleRunes {
				return ResolvedOp{}, fmt.Errorf("title must be between 1 and %d characters", maxTitleRunes)
			}
			titlePtr = &t
		}
		content := strings.TrimSpace(domain.SanitizeNUL(*op.Content))
		if err := assertProseFits(content); err != nil {
			return ResolvedOp{}, err
		}
		key := CustomSectionKeyPrefix + slug
		if content == "" {
			delete(customKeys, key)
			return ResolvedOp{Kind: OpKindDeleteSection, Key: key}, nil
		}
		if _, exists := customKeys[key]; !exists && len(customKeys) >= MaxCustomSections {
			return ResolvedOp{}, fmt.Errorf("A project can hold %d custom sections. Delete one first.", MaxCustomSections)
		}
		customKeys[key] = struct{}{}
		return ResolvedOp{
			Kind:    OpKindUpsertSection,
			Key:     key,
			Title:   titlePtr,
			Content: content,
		}, nil

	case OpDeleteCustomSection:
		if op.Slug == nil {
			return ResolvedOp{}, fmt.Errorf("slug is required")
		}
		slug, err := validateCustomSlug(*op.Slug)
		if err != nil {
			return ResolvedOp{}, err
		}
		key := CustomSectionKeyPrefix + slug
		delete(customKeys, key)
		return ResolvedOp{Kind: OpKindDeleteSection, Key: key}, nil

	case OpAddCompetitors:
		if len(op.Competitors) < 1 || len(op.Competitors) > maxBatchItemsPerOp {
			return ResolvedOp{}, fmt.Errorf("competitors must contain between 1 and %d entries", maxBatchItemsPerOp)
		}
		rawRows := make([]ResolvedCompetitorRow, 0, len(op.Competitors))
		for _, c := range op.Competitors {
			rawDom := strings.TrimSpace(domain.SanitizeNUL(c.Domain))
			if rawDom == "" || utf8.RuneCountInString(rawDom) > 255 {
				return ResolvedOp{}, fmt.Errorf("competitor domain must be between 1 and 255 characters")
			}
			normDom, err := projects.NormalizeDomain(rawDom)
			if err != nil {
				return ResolvedOp{}, err
			}
			namePtr, err := normalizeOptionalText(c.Name, maxCompetitorNameRunes, "competitor name")
			if err != nil {
				return ResolvedOp{}, err
			}
			notesPtr, err := normalizeOptionalText(c.Notes, maxNotesRunes, "competitor notes")
			if err != nil {
				return ResolvedOp{}, err
			}
			rawRows = append(rawRows, ResolvedCompetitorRow{
				Domain: normDom,
				Name:   namePtr,
				Notes:  notesPtr,
			})
		}
		rows := dedupeLastWins(rawRows, func(r ResolvedCompetitorRow) string { return r.Domain })
		additions := 0
		for _, r := range rows {
			if _, exists := domains[r.Domain]; !exists {
				additions++
			}
		}
		if len(domains)+additions > MaxCompetitors {
			return ResolvedOp{}, fmt.Errorf("A project can track %d competitors. Remove some first.", MaxCompetitors)
		}
		for _, r := range rows {
			domains[r.Domain] = struct{}{}
		}
		return ResolvedOp{Kind: OpKindUpsertCompetitors, Competitors: rows}, nil

	case OpRemoveCompetitors:
		if len(op.Domains) < 1 || len(op.Domains) > maxBatchItemsPerOp {
			return ResolvedOp{}, fmt.Errorf("domains must contain between 1 and %d entries", maxBatchItemsPerOp)
		}
		removed := make([]string, 0, len(op.Domains))
		for _, rawDom := range op.Domains {
			clean := strings.TrimSpace(domain.SanitizeNUL(rawDom))
			normDom, err := projects.NormalizeDomain(clean)
			if err != nil {
				return ResolvedOp{}, err
			}
			removed = append(removed, normDom)
		}
		removed = dedupeStrings(removed)
		for _, d := range removed {
			delete(domains, d)
		}
		return ResolvedOp{Kind: OpKindDeleteCompetitors, Domains: removed}, nil

	case OpAddKeyPages:
		if len(op.Pages) < 1 || len(op.Pages) > maxBatchItemsPerOp {
			return ResolvedOp{}, fmt.Errorf("pages must contain between 1 and %d entries", maxBatchItemsPerOp)
		}
		rawRows := make([]ResolvedKeyPageRow, 0, len(op.Pages))
		for _, p := range op.Pages {
			normURL, err := NormalizeKeyPageURL(p.URL)
			if err != nil {
				return ResolvedOp{}, err
			}
			var rolePtr *string
			if p.Role != nil {
				r := strings.TrimSpace(domain.SanitizeNUL(*p.Role))
				if !isValidKeyPageRole(r) {
					return ResolvedOp{}, fmt.Errorf("unsupported key page role %q", *p.Role)
				}
				rolePtr = &r
			}
			topicPtr, err := normalizeOptionalText(p.Topic, maxTopicRunes, "key page topic")
			if err != nil {
				return ResolvedOp{}, err
			}
			notesPtr, err := normalizeOptionalText(p.Notes, maxNotesRunes, "key page notes")
			if err != nil {
				return ResolvedOp{}, err
			}
			rawRows = append(rawRows, ResolvedKeyPageRow{
				URL:   normURL,
				Role:  rolePtr,
				Topic: topicPtr,
				Notes: notesPtr,
			})
		}
		rows := dedupeLastWins(rawRows, func(r ResolvedKeyPageRow) string { return r.URL })
		additions := 0
		for _, r := range rows {
			if _, exists := urls[r.URL]; !exists {
				additions++
			}
		}
		if len(urls)+additions > MaxKeyPages {
			return ResolvedOp{}, fmt.Errorf("A project can hold %d key pages. This is a shortlist, not a page inventory.", MaxKeyPages)
		}
		for _, r := range rows {
			urls[r.URL] = struct{}{}
		}
		return ResolvedOp{Kind: OpKindUpsertKeyPages, KeyPages: rows}, nil

	case OpRemoveKeyPages:
		if len(op.URLs) < 1 || len(op.URLs) > maxBatchItemsPerOp {
			return ResolvedOp{}, fmt.Errorf("urls must contain between 1 and %d entries", maxBatchItemsPerOp)
		}
		removed := make([]string, 0, len(op.URLs))
		for _, rawURL := range op.URLs {
			normURL, err := NormalizeKeyPageURL(rawURL)
			if err != nil {
				return ResolvedOp{}, err
			}
			removed = append(removed, normURL)
		}
		removed = dedupeStrings(removed)
		for _, u := range removed {
			delete(urls, u)
		}
		return ResolvedOp{Kind: OpKindDeleteKeyPages, URLs: removed}, nil

	case OpAppendResearchLog:
		if op.Summary == nil {
			return ResolvedOp{}, fmt.Errorf("summary is required")
		}
		summary := strings.TrimSpace(domain.SanitizeNUL(*op.Summary))
		n := utf8.RuneCountInString(summary)
		if n < 1 || n > maxResearchLogRunes {
			return ResolvedOp{}, fmt.Errorf("summary must be between 1 and %d characters", maxResearchLogRunes)
		}
		return ResolvedOp{Kind: OpKindAppendResearchLog, Summary: summary}, nil

	case OpRemoveResearchLog:
		if len(op.IDs) < 1 || len(op.IDs) > maxBatchItemsPerOp {
			return ResolvedOp{}, fmt.Errorf("ids must contain between 1 and %d entries", maxBatchItemsPerOp)
		}
		seen := make(map[uuid.UUID]struct{}, len(op.IDs))
		ids := make([]uuid.UUID, 0, len(op.IDs))
		for _, id := range op.IDs {
			if id == uuid.Nil {
				return ResolvedOp{}, fmt.Errorf("research log id must be a non-nil UUID")
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		return ResolvedOp{Kind: OpKindDeleteResearchLog, IDs: ids}, nil

	default:
		return ResolvedOp{}, fmt.Errorf("unsupported patch op %q", op.Op)
	}
}

func checkDisjointFields(op PatchOp) error {
	hasBrand := op.BrandName != nil
	hasSection := op.Section != nil
	hasSlug := op.Slug != nil
	hasTitle := op.Title != nil
	hasContent := op.Content != nil
	hasCompetitors := len(op.Competitors) > 0
	hasDomains := len(op.Domains) > 0
	hasPages := len(op.Pages) > 0
	hasURLs := len(op.URLs) > 0
	hasSummary := op.Summary != nil
	hasIDs := len(op.IDs) > 0

	switch op.Op {
	case OpSetBrandName:
		if hasSection || hasSlug || hasTitle || hasContent || hasCompetitors || hasDomains || hasPages || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpSetSection:
		if hasBrand || hasSlug || hasTitle || hasCompetitors || hasDomains || hasPages || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpSetCustomSection:
		if hasBrand || hasSection || hasCompetitors || hasDomains || hasPages || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpDeleteCustomSection:
		if hasBrand || hasSection || hasTitle || hasContent || hasCompetitors || hasDomains || hasPages || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpAddCompetitors:
		if hasBrand || hasSection || hasSlug || hasTitle || hasContent || hasDomains || hasPages || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpRemoveCompetitors:
		if hasBrand || hasSection || hasSlug || hasTitle || hasContent || hasCompetitors || hasPages || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpAddKeyPages:
		if hasBrand || hasSection || hasSlug || hasTitle || hasContent || hasCompetitors || hasDomains || hasURLs || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpRemoveKeyPages:
		if hasBrand || hasSection || hasSlug || hasTitle || hasContent || hasCompetitors || hasDomains || hasPages || hasSummary || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpAppendResearchLog:
		if hasBrand || hasSection || hasSlug || hasTitle || hasContent || hasCompetitors || hasDomains || hasPages || hasURLs || hasIDs {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	case OpRemoveResearchLog:
		if hasBrand || hasSection || hasSlug || hasTitle || hasContent || hasCompetitors || hasDomains || hasPages || hasURLs || hasSummary {
			return fmt.Errorf("%s does not accept fields from other operations", op.Op)
		}
	}
	return nil
}

func assertProseFits(content string) error {
	if utf8.RuneCountInString(content) > ProseMaxChars {
		return fmt.Errorf("Sections are capped at %d characters. Summarize instead of pasting.", ProseMaxChars)
	}
	return nil
}

func validateCustomSlug(raw string) (string, error) {
	slug := strings.TrimSpace(domain.SanitizeNUL(raw))
	if len(slug) == 0 || len(slug) > maxCustomSlugChars || !customSlugPattern.MatchString(slug) {
		return "", fmt.Errorf("Use a lowercase slug like 'launch-plan' (max %d characters)", maxCustomSlugChars)
	}
	return slug, nil
}

func normalizeOptionalText(raw *string, maxRunes int, fieldName string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	clean := strings.TrimSpace(domain.SanitizeNUL(*raw))
	if clean == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(clean) > maxRunes {
		return nil, fmt.Errorf("%s must not exceed %d characters", fieldName, maxRunes)
	}
	return &clean, nil
}

func isCanonicalSectionKey(key string) bool {
	_, ok := CanonicalSectionLabels[key]
	return ok
}

func isValidKeyPageRole(role string) bool {
	switch role {
	case RoleHub, RoleSpoke, RoleMoney, RoleOther:
		return true
	default:
		return false
	}
}

func isValidAuthor(author string) bool {
	switch author {
	case AuthorUser, AuthorCLI, AuthorSAM, AuthorMCP:
		return true
	default:
		return false
	}
}

// dedupeLastWins collapses duplicate keys to their last occurrence while preserving
// the original first-seen order (matching JS Map insertion semantics).
func dedupeLastWins[T any](rows []T, key func(T) string) []T {
	indexByKey := make(map[string]int, len(rows))
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		k := key(r)
		if idx, exists := indexByKey[k]; exists {
			out[idx] = r
		} else {
			indexByKey[k] = len(out)
			out = append(out, r)
		}
	}
	return out
}

func dedupeStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}
