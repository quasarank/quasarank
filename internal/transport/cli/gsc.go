package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// degradedLocalFallbackFlag marks an opportunity leaderboard scored by the local
// fallback after a remote scorer failure (Spec 5.4).
const degradedLocalFallbackFlag = "[degraded: local fallback]"

func newGSCCmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gsc",
		Short: "Read Google Search Console sites, performance, URL Inspection, seeds, and opportunities",
	}
	cmd.AddCommand(
		newGSCSitesCmd(deps, gf),
		newGSCPerfCmd(deps, gf),
		newGSCInspectCmd(deps, gf),
		newGSCSeedsCmd(deps, gf),
		newOpportunitiesCmd(deps, gf),
	)
	return cmd
}

func newGSCSitesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		bindFlag    string
		refresh     bool
	)
	cmd := &cobra.Command{
		Use:   "sites",
		Short: "List the connected account's Search Console sites, or bind one verbatim with --bind",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("bind") && strings.TrimSpace(bindFlag) == "" {
				return fmt.Errorf("%w: --bind must not be blank", domain.ErrValidation)
			}
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			jsonOut := svcs.cfg.Format == config.FormatJSON

			if bindFlag != "" {
				bound, err := svcs.gsc.BindSite(ctx, projectID, bindFlag)
				if err != nil {
					return err
				}
				if jsonOut {
					return writeIndentedJSON(out, bound)
				}
				_, err = fmt.Fprintf(out, "Bound Search Console site %s (permission=%s, account=%s)\n",
					firstPartyCell(bound.SiteURL), firstPartyCell(bound.PermissionLevel), strOrDash(bound.AccountEmail))
				return err
			}

			res, err := svcs.gsc.ListSites(ctx, projectID, refresh)
			if err != nil {
				return err
			}
			if jsonOut {
				return writeIndentedJSON(out, res)
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "SITE_URL\tPERMISSION\tSELECTED")
			for _, s := range res.Sites {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%v\n", firstPartyCell(s.SiteURL), firstPartyCell(s.PermissionLevel), s.IsSelected)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if len(res.Sites) == 0 {
				_, err = fmt.Fprintln(out, "No Search Console sites are visible to the connected account.")
			}
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&bindFlag, "bind", "", "Bind this site URL verbatim (for example sc-domain:example.com)")
	flags.BoolVar(&refresh, "refresh", false, "Bypass the cached site list")
	return cmd
}

// parseGSCFilter parses one --filter value, dimension:operator:expression. The
// expression keeps any further colons (URLs).
func parseGSCFilter(raw string) (gsc.Filter, error) {
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) != 3 {
		return gsc.Filter{}, fmt.Errorf("%w: invalid --filter %q: want dimension:operator:expression", domain.ErrValidation, raw)
	}
	return gsc.Filter{Dimension: strings.TrimSpace(parts[0]), Operator: strings.TrimSpace(parts[1]), Expression: parts[2]}, nil
}

func newGSCPerfCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		typeFlag    string
		rangeFlag   string
		startFlag   string
		endFlag     string
		dimsFlag    string
		brandFlag   string
		filterFlags []string
		limit       int
		startRow    int
		dataState   string
		refresh     bool
	)
	cmd := &cobra.Command{
		Use:   "perf",
		Short: "Run a Search Analytics query (at most 1000 rows) for the bound site",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			req := gsc.PerformanceRequest{
				Type:      typeFlag,
				DateRange: rangeFlag,
				StartDate: startFlag,
				EndDate:   endFlag,
				RowLimit:  limit,
				StartRow:  startRow,
				DataState: dataState,
				Refresh:   refresh,
			}
			if cmd.Flags().Changed("limit") && limit < 1 {
				return fmt.Errorf("%w: --limit must be between 1 and %d", domain.ErrValidation, gsc.MaxRowLimit)
			}
			for _, d := range strings.Split(dimsFlag, ",") {
				if d = strings.TrimSpace(d); d != "" {
					req.Dimensions = append(req.Dimensions, d)
				}
			}
			for _, raw := range filterFlags {
				f, err := parseGSCFilter(raw)
				if err != nil {
					return err
				}
				req.Filters = append(req.Filters, f)
			}
			if brand := strings.ToUpper(strings.TrimSpace(brandFlag)); brand != "" {
				req.Filters = append(req.Filters, gsc.Filter{
					Dimension:  gsc.DimensionBrandedClassification,
					Operator:   gsc.OperatorEquals,
					Expression: brand,
				})
			}
			if _, err := gsc.ValidatePerformanceRequest(req, gsc.MaxRowLimit); err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			res, err := svcs.gsc.QueryPerformance(ctx, projectID, req)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeGSCPerformanceText(out, res)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&typeFlag, "type", gsc.TypeWeb, "Search type: web, discover, googleNews, news, image, or video")
	flags.StringVar(&rangeFlag, "range", "", "Date range preset (default last_28_days); ignored when --start and --end are set")
	flags.StringVar(&startFlag, "start", "", "Start date YYYY-MM-DD (requires --end)")
	flags.StringVar(&endFlag, "end", "", "End date YYYY-MM-DD (requires --start)")
	flags.StringVar(&dimsFlag, "dimensions", "", "Comma-separated dimensions (default query; page for discover and googleNews)")
	flags.StringVar(&brandFlag, "brand-filter", "", "Brand filter: BRANDED or NON_BRANDED")
	flags.StringArrayVar(&filterFlags, "filter", nil, "Dimension filter dimension:operator:expression (repeatable)")
	flags.IntVar(&limit, "limit", gsc.DefaultRowLimit, fmt.Sprintf("Rows to return (1-%d)", gsc.MaxRowLimit))
	flags.IntVar(&startRow, "start-row", 0, "Zero-based upstream start row for paging")
	flags.StringVar(&dataState, "data-state", gsc.DataStateAll, "Data freshness: all or final")
	flags.BoolVar(&refresh, "refresh", false, "Bypass the cached query result")
	return cmd
}

func writeGSCPerformanceText(w io.Writer, res gsc.PerformanceResult) error {
	if _, err := fmt.Fprintf(w, "site: %s  window: %s..%s  rows: %d\n", firstPartyCell(res.SiteURL), res.StartDate, res.EndDate, res.RowCount); err != nil {
		return err
	}
	tw := newTabWriter(w)
	header := make([]string, 0, len(res.Dimensions)+4)
	for _, d := range res.Dimensions {
		header = append(header, strings.ToUpper(d))
	}
	header = append(header, "CLICKS", "IMPRESSIONS", "CTR", "POSITION")
	_, _ = fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, row := range res.Rows {
		cells := make([]string, 0, len(header))
		for _, d := range res.Dimensions {
			cells = append(cells, firstPartyCell(row.Dimensions[d]))
		}
		cells = append(cells,
			strconv.FormatInt(row.Clicks, 10),
			strconv.FormatInt(row.Impressions, 10),
			strconv.FormatFloat(row.CTR*100, 'f', 2, 64)+"%",
			formatPosition(row.Position),
		)
		_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if res.HasMore && res.NextStartRow != nil {
		_, err := fmt.Fprintf(w, "has_more: true (next page: --start-row %d)\n", *res.NextStartRow)
		return err
	}
	return nil
}

func newGSCInspectCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		langFlag    string
		refresh     bool
	)
	cmd := &cobra.Command{
		Use:   "inspect <url...>",
		Short: "Run batch URL Inspection (1-10 URLs) with isolated per-URL errors",
		Args:  validationArgs(cobra.RangeArgs(1, gsc.MaxInspectURLs)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			res, err := svcs.gsc.InspectURLs(ctx, projectID, gsc.InspectRequest{URLs: args, LanguageCode: langFlag, Refresh: refresh})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "URL\tVERDICT\tINDEXING_STATE\tCOVERAGE\tCANONICAL\tERROR")
			for _, item := range res.Results {
				verdict, indexing, coverage, canonical, errText := "-", "-", "-", "-", "-"
				if r := item.Result; r != nil {
					verdict = firstPartyCell(r.Verdict)
					indexing = firstPartyCell(r.IndexingState)
					coverage = firstPartyCell(r.CoverageState)
					canonical = canonicalComparison(item.URL, r.GoogleCanonical, r.UserCanonical)
				}
				if e := item.Error; e != nil {
					errText = firstPartyCell(e.Code + ": " + e.Message)
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", firstPartyCell(item.URL), verdict, indexing, coverage, canonical, errText)
			}
			return tw.Flush()
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&langFlag, "lang", "", "BCP-47 language code for translated issue text (for example en)")
	flags.BoolVar(&refresh, "refresh", false, "Bypass cached inspection results")
	return cmd
}

// canonicalComparison summarizes Google's canonical against the declared one.
func canonicalComparison(target, googleCanonical, userCanonical string) string {
	switch {
	case googleCanonical == "":
		return "-"
	case userCanonical != "" && userCanonical != googleCanonical:
		return firstPartyCell("mismatch google=" + googleCanonical + " user=" + userCanonical)
	case userCanonical == "" && googleCanonical != target:
		return firstPartyCell("google=" + googleCanonical)
	default:
		return "match"
	}
}

func newGSCSeedsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		refresh     bool
	)
	cmd := &cobra.Command{
		Use:   "seeds",
		Short: "Extract free 28-day striking-distance seed keywords (ranks 4-6 and 11-20)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			res, err := svcs.gsc.ExtractSeeds(ctx, projectID, refresh)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			if _, err := fmt.Fprintf(out, "site: %s  window: %s..%s\n", firstPartyCell(res.SiteURL), res.DateRange.StartDate, res.DateRange.EndDate); err != nil {
				return err
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "KEYWORD\tREASON\tPOSITION\tIMPRESSIONS\tCLICKS\tPAGE")
			for _, s := range res.Seeds {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", firstPartyCell(s.Keyword), s.Reason,
					strconv.FormatFloat(s.Position, 'f', 1, 64), s.Impressions, s.Clicks, firstPartyCell(s.Page))
			}
			return tw.Flush()
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.BoolVar(&refresh, "refresh", false, "Bypass cached seeds and Search Analytics rows")
	return cmd
}

// newOpportunitiesCmd is the one opportunities runner behind both
// `gsc opportunities` and `ga4 opportunities` (D6): the same flags, the same
// service call and the same output.
func newOpportunitiesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		startFlag   string
		endFlag     string
		limit       int
		requireGA4  bool
		refresh     bool
	)
	cmd := &cobra.Command{
		Use:   "opportunities",
		Short: "Rank page opportunities with the 50/30/20 search.opportunity_scorer (GSC x GA4 once a GA4 property is bound)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > opportunities.MaxLimit {
				return fmt.Errorf("%w: --limit must be between 1 and %d", domain.ErrValidation, opportunities.MaxLimit)
			}
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			res, err := svcs.opportunities.GetOpportunities(ctx, projectID, opportunities.Request{
				StartDate:  strings.TrimSpace(startFlag),
				EndDate:    strings.TrimSpace(endFlag),
				Limit:      limit,
				RequireGA4: requireGA4,
				Refresh:    refresh,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeOpportunitiesText(out, res)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&startFlag, "start", "", "Start date YYYY-MM-DD (requires --end; default window T-30..T-3)")
	flags.StringVar(&endFlag, "end", "", "End date YYYY-MM-DD (requires --start)")
	flags.IntVar(&limit, "limit", opportunities.DefaultLimit, fmt.Sprintf("Rows to return (1-%d)", opportunities.MaxLimit))
	flags.BoolVar(&requireGA4, "require-ga4", false, "Fail instead of falling back to Search Console only when GA4 is not connected or no property is bound")
	flags.BoolVar(&refresh, "refresh", false, "Bypass the cached leaderboard")
	return cmd
}

func writeOpportunitiesText(w io.Writer, res opportunities.Result) error {
	if res.Meta.Degraded {
		if _, err := fmt.Fprintln(w, degradedLocalFallbackFlag); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "site: %s  window: %s..%s  scorer: %s  rows: %d of %d\n",
		firstPartyCell(res.Request.SiteURL), res.Request.StartDate, res.Request.EndDate,
		firstPartyCell(res.Meta.ProviderVersion), res.RowCount, res.TotalCandidateRows); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "gsc_time_zone: %s  ga4_time_zone: %s  ga4_connected: %v  score_data_limited: %v\n",
		firstPartyCell(res.Request.GSCTimeZone), firstPartyCell(strOrDash(res.Request.GA4TimeZone)),
		res.Scoring.GA4Connected, res.Scoring.ScoreDataLimited); err != nil {
		return err
	}
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "SCORE\tURL\tPOSITION\tIMPRESSIONS\tCLICKS\tACTION")
	for _, row := range res.Rows {
		score := "-"
		if row.Score != nil {
			score = strconv.FormatFloat(*row.Score, 'f', 0, 64)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", score, firstPartyCell(row.URL),
			strconv.FormatFloat(row.Position, 'f', 1, 64), row.Impressions, row.Clicks, firstPartyCell(row.Action))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(res.Warnings) > 0 {
		_, err := fmt.Fprintf(w, "warnings: %s\n", firstPartyCell(strings.Join(res.Warnings, ", ")))
		return err
	}
	return nil
}

func formatPosition(p *float64) string {
	if p == nil {
		return "-"
	}
	return strconv.FormatFloat(*p, 'f', 1, 64)
}

// firstPartyCell renders upstream text inertly in a terminal table: NUL bytes
// are removed and every control character (tabs, newlines, escape sequences)
// becomes a space. Blank values render as "-".
func firstPartyCell(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, domain.SanitizeNUL(raw))
	if clean = strings.TrimSpace(clean); clean == "" {
		return "-"
	}
	return clean
}
