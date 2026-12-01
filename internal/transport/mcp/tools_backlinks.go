package mcptransport

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/domain"
)

// BacklinksToolDeps are the services behind the Group 3 domain_serp backlinks
// tools. Nil services are allowed for listing; handlers require a non-nil Backlinks.
type BacklinksToolDeps struct {
	Backlinks *backlinks.Service
	// ProjectLookup, when set, rejects unknown project IDs with not_found
	// before invoking the backlinks service. NewDefaultRegistry fills it from
	// ProjectToolDeps.Projects.
	ProjectLookup ProjectGetter
}

const (
	domainSerpGroup                 = "domain_serp"
	maxBacklinksTargetRunes         = 2048
	maxBacklinksFilterTermRunes     = 500
	maxBacklinksDomainFromRunes     = 255
	defaultBacklinksProfilePage     = 1
	defaultBacklinksProfilePageSize = 50
)

var (
	backlinksScopes            = []string{"subdomains", "domain", "subfolder", "exact_url", "host", "subpath", "page", "url"}
	backlinksPageSizes         = []int{50, 100, 200}
	backlinksProfileSortFields = []string{"rank", "domainRank", "spamScore", "firstSeen"}
	backlinksModes             = []string{"one_per_domain", "as_is"}
	backlinksLinkTypes         = []string{"dofollow", "nofollow"}
)

// BacklinksTools returns the Group 3 domain_serp backlinks tool definitions.
// Constructing and listing them never dereferences deps.
func BacklinksTools(deps BacklinksToolDeps) []ToolDefinition {
	return []ToolDefinition{
		getBacklinksOverviewTool(deps),
		getBacklinksProfileTool(deps),
	}
}

// ---------------------------------------------------------------------------
// Shared helpers.

func backlinksPageURL(ctx context.Context, pid string) string {
	return baseURL(ctx) + "/projects/" + pid + "/backlinks"
}

func backlinksMeta(ctx context.Context, pid string) map[string]any {
	return map[string]any{"projectId": pid, "url": backlinksPageURL(ctx, pid)}
}

func boolOr(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

func backlinksTargetProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"minLength":   1,
		"maxLength":   maxBacklinksTargetRunes,
		"description": "Domain, subdomain, subfolder path, or exact page URL to inspect (1-2048 characters). Query strings and fragments are rejected for exact_url.",
	}
}

func backlinksScopeProperty() map[string]any {
	return enumSchema(
		backlinksScopes,
		`Target scope: "subdomains" (default for bare hosts; includes subdomains), "domain" (exact host only; alias "host"), "subfolder" (default for non-root paths; alias "subpath"), or "exact_url" (single exact URL without ? or #; aliases "page", "url").`,
	)
}

func validateBacklinksTarget(issues *InputIssues, target string) {
	if target == "" {
		issues.Add("target", reasonRequired)
		return
	}
	checkRunes(issues, "target", target, 1, maxBacklinksTargetRunes)
}

// ---------------------------------------------------------------------------
// Wire DTOs (camelCase only; service snake_case tags never reach MCP).

type backlinksSummaryMetricsDTO struct {
	Rank                     *int             `json:"rank"`
	Backlinks                *int64           `json:"backlinks"`
	ReferringDomains         *int64           `json:"referringDomains"`
	ReferringMainDomains     *int64           `json:"referringMainDomains"`
	ReferringPages           *int64           `json:"referringPages"`
	ReferringIPs             *int64           `json:"referringIps"`
	ReferringSubnets         *int64           `json:"referringSubnets"`
	BrokenBacklinks          *int64           `json:"brokenBacklinks"`
	BrokenPages              *int64           `json:"brokenPages"`
	SpamScore                *int             `json:"spamScore"`
	FirstSeen                *string          `json:"firstSeen"`
	NewBacklinks             *int64           `json:"newBacklinks"`
	LostBacklinks            *int64           `json:"lostBacklinks"`
	NewReferringDomains      *int64           `json:"newReferringDomains"`
	LostReferringDomains     *int64           `json:"lostReferringDomains"`
	ReferringLinksTypes      map[string]int64 `json:"referringLinksTypes,omitempty"`
	ReferringLinksAttributes map[string]int64 `json:"referringLinksAttributes,omitempty"`
	ReferringLinksTLD        map[string]int64 `json:"referringLinksTld,omitempty"`
}

type backlinksTrendPointDTO struct {
	Date             string `json:"date"`
	Backlinks        *int64 `json:"backlinks"`
	ReferringDomains *int64 `json:"referringDomains"`
	Rank             *int   `json:"rank"`
}

type backlinksNewLostPointDTO struct {
	Date                 string `json:"date"`
	NewBacklinks         *int64 `json:"newBacklinks"`
	LostBacklinks        *int64 `json:"lostBacklinks"`
	NewReferringDomains  *int64 `json:"newReferringDomains"`
	LostReferringDomains *int64 `json:"lostReferringDomains"`
}

type backlinksOverviewDetailDTO struct {
	Target            string                     `json:"target"`
	DisplayTarget     string                     `json:"displayTarget"`
	Scope             string                     `json:"scope"`
	IncludeSubdomains bool                       `json:"includeSubdomains"`
	Path              string                     `json:"path"`
	HasData           bool                       `json:"hasData"`
	Summary           backlinksSummaryMetricsDTO `json:"summary"`
	Trends            []backlinksTrendPointDTO   `json:"trends"`
	NewLostTrends     []backlinksNewLostPointDTO `json:"newLostTrends"`
	FetchedAt         string                     `json:"fetchedAt"`
	CacheHit          bool                       `json:"cacheHit"`
}

type backlinksReferringDomainRowDTO struct {
	Domain           string  `json:"domain"`
	Rank             *int    `json:"rank"`
	Backlinks        *int64  `json:"backlinks"`
	ReferringPages   *int64  `json:"referringPages"`
	ReferringIPs     *int64  `json:"referringIps,omitempty"`
	ReferringSubnets *int64  `json:"referringSubnets,omitempty"`
	SpamScore        *int    `json:"spamScore"`
	BrokenBacklinks  *int64  `json:"brokenBacklinks"`
	BrokenPages      *int64  `json:"brokenPages,omitempty"`
	FirstSeen        *string `json:"firstSeen"`
	LostDate         *string `json:"lostDate,omitempty"`
}

type backlinksReferringDomainsPageDTO struct {
	Rows       []backlinksReferringDomainRowDTO `json:"rows"`
	TotalCount *int64                           `json:"totalCount"`
	HasMore    bool                             `json:"hasMore"`
	Page       int                              `json:"page"`
	PageSize   int                              `json:"pageSize"`
	HideSpam   bool                             `json:"hideSpam"`
	FetchedAt  string                           `json:"fetchedAt"`
	CacheHit   bool                             `json:"cacheHit"`
}

type backlinksOverviewToolOutput struct {
	Target           string                            `json:"target"`
	Scope            string                            `json:"scope"`
	ScopeNote        *string                           `json:"scopeNote,omitempty"`
	Overview         backlinksOverviewDetailDTO        `json:"overview"`
	ReferringDomains *backlinksReferringDomainsPageDTO `json:"referringDomains"`
}

type backlinkRowDTO struct {
	Type           string   `json:"type,omitempty"`
	DomainFrom     string   `json:"domainFrom"`
	URLFrom        string   `json:"urlFrom"`
	URLTo          string   `json:"urlTo"`
	DomainFromRank *int     `json:"domainFromRank"`
	PageFromRank   *int     `json:"pageFromRank"`
	Rank           *int     `json:"rank"`
	SpamScore      *int     `json:"spamScore"`
	Dofollow       bool     `json:"dofollow"`
	Anchor         string   `json:"anchor"`
	PageFromTitle  string   `json:"pageFromTitle,omitempty"`
	FirstSeen      *string  `json:"firstSeen"`
	LastSeen       *string  `json:"lastSeen"`
	LostDate       *string  `json:"lostDate"`
	IsNew          bool     `json:"isNew"`
	IsLost         bool     `json:"isLost"`
	IsBroken       bool     `json:"isBroken"`
	RelAttributes  []string `json:"relAttributes"`
	LinksCount     *int     `json:"linksCount,omitempty"`
}

type backlinksProfileToolOutput struct {
	Target        string           `json:"target"`
	DisplayTarget string           `json:"displayTarget"`
	Scope         string           `json:"scope"`
	Mode          string           `json:"mode"`
	Status        string           `json:"status"`
	HideSpam      bool             `json:"hideSpam"`
	Rows          []backlinkRowDTO `json:"rows"`
	TotalCount    *int64           `json:"totalCount"`
	HasMore       bool             `json:"hasMore"`
	Page          int              `json:"page"`
	PageSize      int              `json:"pageSize"`
	FetchedAt     string           `json:"fetchedAt"`
	CacheHit      bool             `json:"cacheHit"`
}

func toBacklinksOverviewDetailDTO(ov backlinks.BacklinksOverviewResult) backlinksOverviewDetailDTO {
	trends := make([]backlinksTrendPointDTO, 0, len(ov.Trends))
	for _, pt := range ov.Trends {
		trends = append(trends, backlinksTrendPointDTO{
			Date:             pt.Date,
			Backlinks:        pt.Backlinks,
			ReferringDomains: pt.ReferringDomains,
			Rank:             pt.Rank,
		})
	}
	newLost := make([]backlinksNewLostPointDTO, 0, len(ov.NewLostTrends))
	for _, pt := range ov.NewLostTrends {
		newLost = append(newLost, backlinksNewLostPointDTO{
			Date:                 pt.Date,
			NewBacklinks:         pt.NewBacklinks,
			LostBacklinks:        pt.LostBacklinks,
			NewReferringDomains:  pt.NewReferringDomains,
			LostReferringDomains: pt.LostReferringDomains,
		})
	}
	return backlinksOverviewDetailDTO{
		Target:            ov.Target,
		DisplayTarget:     ov.DisplayTarget,
		Scope:             string(ov.Scope),
		IncludeSubdomains: ov.IncludeSubdomains,
		Path:              ov.Path,
		HasData:           ov.HasData,
		Summary: backlinksSummaryMetricsDTO{
			Rank:                     ov.Summary.Rank,
			Backlinks:                ov.Summary.Backlinks,
			ReferringDomains:         ov.Summary.ReferringDomains,
			ReferringMainDomains:     ov.Summary.ReferringMainDomains,
			ReferringPages:           ov.Summary.ReferringPages,
			ReferringIPs:             ov.Summary.ReferringIPs,
			ReferringSubnets:         ov.Summary.ReferringSubnets,
			BrokenBacklinks:          ov.Summary.BrokenBacklinks,
			BrokenPages:              ov.Summary.BrokenPages,
			SpamScore:                ov.Summary.SpamScore,
			FirstSeen:                ov.Summary.FirstSeen,
			NewBacklinks:             ov.Summary.NewBacklinks,
			LostBacklinks:            ov.Summary.LostBacklinks,
			NewReferringDomains:      ov.Summary.NewReferringDomains,
			LostReferringDomains:     ov.Summary.LostReferringDomains,
			ReferringLinksTypes:      ov.Summary.ReferringLinksTypes,
			ReferringLinksAttributes: ov.Summary.ReferringLinksAttributes,
			ReferringLinksTLD:        ov.Summary.ReferringLinksTLD,
		},
		Trends:        trends,
		NewLostTrends: newLost,
		FetchedAt:     formatTime(ov.FetchedAt),
		CacheHit:      ov.CacheHit,
	}
}

func toReferringDomainsPageDTO(p *backlinks.ReferringDomainsPage) *backlinksReferringDomainsPageDTO {
	if p == nil {
		return nil
	}
	rows := make([]backlinksReferringDomainRowDTO, 0, len(p.Rows))
	for _, r := range p.Rows {
		rows = append(rows, backlinksReferringDomainRowDTO{
			Domain:           r.Domain,
			Rank:             r.Rank,
			Backlinks:        r.Backlinks,
			ReferringPages:   r.ReferringPages,
			ReferringIPs:     r.ReferringIPs,
			ReferringSubnets: r.ReferringSubnets,
			SpamScore:        r.SpamScore,
			BrokenBacklinks:  r.BrokenBacklinks,
			BrokenPages:      r.BrokenPages,
			FirstSeen:        r.FirstSeen,
			LostDate:         r.LostDate,
		})
	}
	return &backlinksReferringDomainsPageDTO{
		Rows:       rows,
		TotalCount: p.TotalCount,
		HasMore:    p.HasMore,
		Page:       p.Page,
		PageSize:   p.PageSize,
		HideSpam:   p.HideSpam,
		FetchedAt:  formatTime(p.FetchedAt),
		CacheHit:   p.CacheHit,
	}
}

func toBacklinksOverviewToolOutput(res backlinks.BacklinksCompositeOverviewResult) backlinksOverviewToolOutput {
	return backlinksOverviewToolOutput{
		Target:           res.Target,
		Scope:            string(res.Scope),
		ScopeNote:        res.ScopeNote,
		Overview:         toBacklinksOverviewDetailDTO(res.Overview),
		ReferringDomains: toReferringDomainsPageDTO(res.ReferringDomains),
	}
}

func toBacklinksProfileToolOutput(res backlinks.BacklinksRowsPage) backlinksProfileToolOutput {
	rows := make([]backlinkRowDTO, 0, len(res.Rows))
	for _, r := range res.Rows {
		rel := make([]string, len(r.RelAttributes))
		copy(rel, r.RelAttributes)
		rows = append(rows, backlinkRowDTO{
			Type:           r.Type,
			DomainFrom:     r.DomainFrom,
			URLFrom:        r.URLFrom,
			URLTo:          r.URLTo,
			DomainFromRank: r.DomainFromRank,
			PageFromRank:   r.PageFromRank,
			Rank:           r.Rank,
			SpamScore:      r.SpamScore,
			Dofollow:       r.Dofollow,
			Anchor:         r.Anchor,
			PageFromTitle:  r.PageFromTitle,
			FirstSeen:      r.FirstSeen,
			LastSeen:       r.LastSeen,
			LostDate:       r.LostDate,
			IsNew:          r.IsNew,
			IsLost:         r.IsLost,
			IsBroken:       r.IsBroken,
			RelAttributes:  rel,
			LinksCount:     r.LinksCount,
		})
	}
	return backlinksProfileToolOutput{
		Target:        res.Target,
		DisplayTarget: res.DisplayTarget,
		Scope:         string(res.Scope),
		Mode:          res.Mode,
		Status:        res.Status,
		HideSpam:      res.HideSpam,
		Rows:          rows,
		TotalCount:    res.TotalCount,
		HasMore:       res.HasMore,
		Page:          res.Page,
		PageSize:      res.PageSize,
		FetchedAt:     formatTime(res.FetchedAt),
		CacheHit:      res.CacheHit,
	}
}

// ---------------------------------------------------------------------------
// Text formatting.

var referringDomainHeaders = []string{"domain", "rank", "backlinks", "referring pages", "spam", "broken", "first seen"}
var backlinksProfileHeaders = []string{"domain from", "dr", "rank", "spam", "dofollow", "anchor", "url from", "url to", "first seen"}

func formatBacklinksOverviewText(out backlinksOverviewToolOutput) string {
	s := out.Overview.Summary
	lines := []string{
		fmt.Sprintf(
			"Backlinks overview for %s (scope: %s): rank %s, backlinks %s, referring domains %s, broken %s, spam score %s, new/lost backlinks %s/%s.",
			out.Overview.DisplayTarget,
			out.Scope,
			FormatCell(s.Rank),
			FormatCell(s.Backlinks),
			FormatCell(s.ReferringDomains),
			FormatCell(s.BrokenBacklinks),
			FormatCell(s.SpamScore),
			FormatCell(s.NewBacklinks),
			FormatCell(s.LostBacklinks),
		),
	}
	if out.ScopeNote != nil && strings.TrimSpace(*out.ScopeNote) != "" {
		lines = append(lines, "Note: "+*out.ScopeNote)
	}
	if out.ReferringDomains != nil {
		rd := out.ReferringDomains
		if len(rd.Rows) == 0 {
			lines = append(lines, fmt.Sprintf("Top referring domains (hideSpam=%v): none returned.", rd.HideSpam))
		} else {
			lines = append(lines, fmt.Sprintf(
				"Top referring domains (showing %d of %s, hideSpam=%v):",
				len(rd.Rows), FormatCell(rd.TotalCount), rd.HideSpam,
			))
			cells := make([][]string, len(rd.Rows))
			for i, r := range rd.Rows {
				cells[i] = []string{
					FormatCell(r.Domain),
					FormatCell(r.Rank),
					FormatCell(r.Backlinks),
					FormatCell(r.ReferringPages),
					FormatCell(r.SpamScore),
					FormatCell(r.BrokenBacklinks),
					FormatCell(r.FirstSeen),
				}
			}
			lines = append(lines, FormatTable(referringDomainHeaders, cells))
		}
	}
	return strings.Join(lines, "\n")
}

func formatBacklinksProfileText(out backlinksProfileToolOutput) string {
	header := fmt.Sprintf(
		"Backlinks profile for %s (scope: %s, mode: %s, hideSpam: %v): page %d (showing %d %s; total %s",
		out.DisplayTarget,
		out.Scope,
		out.Mode,
		out.HideSpam,
		out.Page,
		len(out.Rows),
		plural(len(out.Rows), "row"),
		FormatCell(out.TotalCount),
	)
	if out.HasMore {
		header += fmt.Sprintf("; call again with page %d for more", out.Page+1)
	}
	header += ")."
	if len(out.Rows) == 0 {
		return header + "\nNo backlinks match these filters."
	}
	cells := make([][]string, len(out.Rows))
	for i, r := range out.Rows {
		cells[i] = []string{
			FormatCell(r.DomainFrom),
			FormatCell(r.DomainFromRank),
			FormatCell(r.Rank),
			FormatCell(r.SpamScore),
			FormatCell(r.Dofollow),
			TruncateCell(r.Anchor, 60),
			TruncateCell(r.URLFrom, 80),
			TruncateCell(r.URLTo, 80),
			FormatCell(r.FirstSeen),
		}
	}
	return header + "\n" + FormatTable(backlinksProfileHeaders, cells)
}

// ---------------------------------------------------------------------------
// get_backlinks_overview

type getBacklinksOverviewArgs struct {
	ProjectID string  `json:"projectId"`
	Target    string  `json:"target"`
	Scope     *string `json:"scope"`
	HideSpam  *bool   `json:"hideSpam"`
}

func getBacklinksOverviewTool(deps BacklinksToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_backlinks_overview",
		Title: "Get backlinks overview",
		Description: "Get a backlink overview for a domain, subdomain, subfolder, or exact URL: authority rank (0-100), total backlinks, referring domains, broken backlinks, spam score, 12-month history trends, and (for non-subfolder scopes) the top 100 referring domains sorted by backlink count. " +
			"For subfolder targets, referringDomains is null with an explanatory scopeNote and overview totals reflect filtered backlinks for that path prefix. " +
			"Uses paid external backlinks data with 6-hour local caching and USD budget guardrails; hideSpam defaults to true (score <= 40). For individual backlinks with anchor text and filters, use get_backlinks_profile.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"target":    backlinksTargetProperty(),
			"scope":     backlinksScopeProperty(),
			"hideSpam": map[string]any{
				"type":        "boolean",
				"description": "Filter out spammy referring domains (spam score > 40) when fetching top referring domains. Default true.",
			},
		}, "projectId", "target"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"target":    map[string]any{"type": "string"},
			"scope":     map[string]any{"type": "string"},
			"scopeNote": map[string]any{"type": "string"},
			"overview": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target":            map[string]any{"type": "string"},
					"displayTarget":     map[string]any{"type": "string"},
					"scope":             map[string]any{"type": "string"},
					"includeSubdomains": map[string]any{"type": "boolean"},
					"path":              map[string]any{"type": "string"},
					"hasData":           map[string]any{"type": "boolean"},
					"summary":           objectSchema(),
					"trends":            looseObjectArray(),
					"newLostTrends":     looseObjectArray(),
					"fetchedAt":         map[string]any{"type": "string"},
					"cacheHit":          map[string]any{"type": "boolean"},
				},
			},
			"referringDomains": map[string]any{
				"type": []any{"object", "null"},
				"properties": map[string]any{
					"rows":       looseObjectArray(),
					"totalCount": nullableInt(),
					"hasMore":    map[string]any{"type": "boolean"},
					"page":       map[string]any{"type": "integer"},
					"pageSize":   map[string]any{"type": "integer"},
					"hideSpam":   map[string]any{"type": "boolean"},
					"fetchedAt":  map[string]any{"type": "string"},
					"cacheHit":   map[string]any{"type": "boolean"},
				},
			},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getBacklinksOverviewArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			validateBacklinksTarget(&issues, in.Target)
			checkEnum(&issues, "scope", in.Scope, backlinksScopes)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, deps.ProjectLookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Backlinks == nil {
				return ToolOutput{}, fmt.Errorf("%w: backlinks service is not configured", domain.ErrExternalNotConfigured)
			}
			res, err := deps.Backlinks.GetBacklinksOverview(ctx, backlinks.OverviewCompositeInput{
				ProjectID: pid,
				Target:    in.Target,
				Scope:     strOr(in.Scope, ""),
				HideSpam:  in.HideSpam,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := toBacklinksOverviewToolOutput(res)
			return ToolOutput{
				Text:              formatBacklinksOverviewText(dto),
				StructuredContent: dto,
				Meta:              backlinksMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_backlinks_profile

type backlinksProfileFiltersArgs struct {
	Include          *string `json:"include"`
	Exclude          *string `json:"exclude"`
	MinDomainRank    *int    `json:"minDomainRank"`
	MaxDomainRank    *int    `json:"maxDomainRank"`
	MinLinkAuthority *int    `json:"minLinkAuthority"`
	MaxLinkAuthority *int    `json:"maxLinkAuthority"`
	MinSpamScore     *int    `json:"minSpamScore"`
	MaxSpamScore     *int    `json:"maxSpamScore"`
	LinkType         *string `json:"linkType"`
	HideLost         *bool   `json:"hideLost"`
	HideBroken       *bool   `json:"hideBroken"`
	DomainFrom       *string `json:"domainFrom"`
}

type getBacklinksProfileArgs struct {
	ProjectID string                       `json:"projectId"`
	Target    string                       `json:"target"`
	Scope     *string                      `json:"scope"`
	Page      *int                         `json:"page"`
	PageSize  *int                         `json:"pageSize"`
	SortField *string                      `json:"sortField"`
	SortOrder *string                      `json:"sortOrder"`
	Filters   *backlinksProfileFiltersArgs `json:"filters"`
	Mode      *string                      `json:"mode"`
	HideSpam  *bool                        `json:"hideSpam"`
}

func backlinksProfileFiltersSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"description":          "Optional server-side backlink filters. Combined conditions (subfolder = 4 slots, hideSpam = 2 slots, plus user filters) must not exceed 8.",
		"properties": map[string]any{
			"include": map[string]any{
				"type":        "string",
				"maxLength":   maxBacklinksFilterTermRunes,
				"description": "Comma-separated substrings to include in source URLs (case-insensitive OR match).",
			},
			"exclude": map[string]any{
				"type":        "string",
				"maxLength":   maxBacklinksFilterTermRunes,
				"description": "Comma-separated substrings to exclude from source URLs (case-insensitive).",
			},
			"minDomainRank":    intSchema("Minimum referring domain rank (0-100).", 0, 100),
			"maxDomainRank":    intSchema("Maximum referring domain rank (0-100).", 0, 100),
			"minLinkAuthority": intSchema("Minimum individual link authority rank (0-100).", 0, 100),
			"maxLinkAuthority": intSchema("Maximum individual link authority rank (0-100).", 0, 100),
			"minSpamScore":     intSchema("Minimum backlink spam score (0-100).", 0, 100),
			"maxSpamScore":     intSchema("Maximum backlink spam score (0-100).", 0, 100),
			"linkType":         enumSchema(backlinksLinkTypes, `Filter by link follow attribute: "dofollow" or "nofollow".`),
			"hideLost":         map[string]any{"type": "boolean", "description": "Exclude lost backlinks when true."},
			"hideBroken":       map[string]any{"type": "boolean", "description": "Exclude broken backlinks when true."},
			"domainFrom": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   maxBacklinksDomainFromRunes,
				"description": "Filter to backlinks from an exact referring domain (1-255 characters).",
			},
		},
	}
}

func validateBacklinksProfileFilters(issues *InputIssues, f *backlinksProfileFiltersArgs) {
	if f == nil {
		return
	}
	checkOptionalRunes(issues, "filters.include", f.Include, maxBacklinksFilterTermRunes)
	checkOptionalRunes(issues, "filters.exclude", f.Exclude, maxBacklinksFilterTermRunes)
	checkIntRange(issues, "filters.minDomainRank", f.MinDomainRank, 0, 100)
	checkIntRange(issues, "filters.maxDomainRank", f.MaxDomainRank, 0, 100)
	checkIntRange(issues, "filters.minLinkAuthority", f.MinLinkAuthority, 0, 100)
	checkIntRange(issues, "filters.maxLinkAuthority", f.MaxLinkAuthority, 0, 100)
	checkIntRange(issues, "filters.minSpamScore", f.MinSpamScore, 0, 100)
	checkIntRange(issues, "filters.maxSpamScore", f.MaxSpamScore, 0, 100)
	checkEnum(issues, "filters.linkType", f.LinkType, backlinksLinkTypes)
	if f.DomainFrom != nil {
		checkRunes(issues, "filters.domainFrom", *f.DomainFrom, 1, maxBacklinksDomainFromRunes)
	}
}

func getBacklinksProfileTool(deps BacklinksToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_backlinks_profile",
		Title: "Get backlinks profile",
		Description: "List paginated individual backlinks pointing to a domain, subdomain, subfolder, or exact URL, including source URL, referring domain, domain rank, link rank, spam score, dofollow flag, anchor text, rel attributes, and first/last seen dates. " +
			"Supports server-side anti-spam filtering (hideSpam defaults to true: spam score < 40 or null; uses 2 of 8 filter slots), sorting, and mode (one_per_domain default or as_is). " +
			"Uses paid external backlinks data with 6-hour local caching and USD budget guardrails. For high-level KPIs, trends, and top referring domains, use get_backlinks_overview.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"target":    backlinksTargetProperty(),
			"scope":     backlinksScopeProperty(),
			"page":      intSchema("1-based result page (default 1).", 1),
			"pageSize": map[string]any{
				"type":        "integer",
				"enum":        []any{50, 100, 200},
				"description": "Rows per page: 50, 100, or 200 (default 50).",
			},
			"sortField": enumSchema(backlinksProfileSortFields, `Sort column: "rank", "domainRank", "spamScore", or "firstSeen" (default "firstSeen").`),
			"sortOrder": enumSchema(sortOrders, `Sort direction: "asc" or "desc" (default "desc").`),
			"filters":   backlinksProfileFiltersSchema(),
			"mode":      enumSchema(backlinksModes, `Deduplication mode: "one_per_domain" (default) or "as_is" (all individual links).`),
			"hideSpam": map[string]any{
				"type":        "boolean",
				"description": "Push server-side anti-spam filter (spam score < 40 or null; uses 2 of 8 filter slots). Default true.",
			},
		}, "projectId", "target"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"target":        map[string]any{"type": "string"},
			"displayTarget": map[string]any{"type": "string"},
			"scope":         map[string]any{"type": "string"},
			"mode":          map[string]any{"type": "string"},
			"status":        map[string]any{"type": "string"},
			"hideSpam":      map[string]any{"type": "boolean"},
			"rows":          looseObjectArray(),
			"totalCount":    nullableInt(),
			"hasMore":       map[string]any{"type": "boolean"},
			"page":          map[string]any{"type": "integer"},
			"pageSize":      map[string]any{"type": "integer"},
			"fetchedAt":     map[string]any{"type": "string"},
			"cacheHit":      map[string]any{"type": "boolean"},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getBacklinksProfileArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			validateBacklinksTarget(&issues, in.Target)
			checkEnum(&issues, "scope", in.Scope, backlinksScopes)
			checkMinInt(&issues, "page", in.Page, 1)
			if in.PageSize != nil && !slices.Contains(backlinksPageSizes, *in.PageSize) {
				issues.Add("pageSize", "must be one of 50, 100, 200")
			}
			checkEnum(&issues, "sortField", in.SortField, backlinksProfileSortFields)
			checkEnum(&issues, "sortOrder", in.SortOrder, sortOrders)
			checkEnum(&issues, "mode", in.Mode, backlinksModes)
			validateBacklinksProfileFilters(&issues, in.Filters)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, deps.ProjectLookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Backlinks == nil {
				return ToolOutput{}, fmt.Errorf("%w: backlinks service is not configured", domain.ErrExternalNotConfigured)
			}
			var filters backlinks.BacklinksListFilter
			if in.Filters != nil {
				filters = backlinks.BacklinksListFilter{
					Include:          strOr(in.Filters.Include, ""),
					Exclude:          strOr(in.Filters.Exclude, ""),
					MinDomainRank:    in.Filters.MinDomainRank,
					MaxDomainRank:    in.Filters.MaxDomainRank,
					MinLinkAuthority: in.Filters.MinLinkAuthority,
					MaxLinkAuthority: in.Filters.MaxLinkAuthority,
					MinSpamScore:     in.Filters.MinSpamScore,
					MaxSpamScore:     in.Filters.MaxSpamScore,
					LinkType:         strOr(in.Filters.LinkType, ""),
					HideLost:         boolOr(in.Filters.HideLost, false),
					HideBroken:       boolOr(in.Filters.HideBroken, false),
					DomainFrom:       strOr(in.Filters.DomainFrom, ""),
				}
			}
			res, err := deps.Backlinks.ListBacklinks(ctx, backlinks.ListBacklinksInput{
				ProjectID: pid,
				Target:    in.Target,
				Scope:     strOr(in.Scope, ""),
				Page:      intOr(in.Page, defaultBacklinksProfilePage),
				PageSize:  intOr(in.PageSize, defaultBacklinksProfilePageSize),
				SortField: strOr(in.SortField, ""),
				SortOrder: strOr(in.SortOrder, ""),
				Mode:      strOr(in.Mode, ""),
				HideSpam:  in.HideSpam,
				Filters:   filters,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := toBacklinksProfileToolOutput(res)
			return ToolOutput{
				Text:              formatBacklinksProfileText(dto),
				StructuredContent: dto,
				Meta:              backlinksMeta(ctx, pid.String()),
			}, nil
		},
	}
}
