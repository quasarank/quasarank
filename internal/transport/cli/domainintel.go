package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	defaultCLIDomainPage             = 1
	defaultCLIDomainPageSize         = 50
	defaultCLIDomainCompetitorsLimit = 50
	maxCLIDomainCompetitorsLimit     = 100
	maxCLIDomainCompetitorsOffset    = 1000
)

func newDomainCmd(deps Deps, gf *globalFlags) *cobra.Command {
	domainCmd := &cobra.Command{
		Use:   "domain",
		Short: "Inspect domain organic overview, ranked keywords, top pages, and SERP competitors",
	}

	domainCmd.AddCommand(
		newDomainOverviewCmd(deps, gf),
		newDomainRankedCmd(deps, gf),
		newDomainPagesCmd(deps, gf),
		newDomainCompetitorsCmd(deps, gf),
	)
	return domainCmd
}

func newDomainOverviewCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		scopeFlag    string
		locationCode int
		languageCode string
	)

	cmd := &cobra.Command{
		Use:   "overview <target>",
		Short: "Fetch 12h domain-level organic traffic and keyword totals",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		scopePtr, err := parseOptionalCLIDomainScope(scopeFlag)
		if err != nil {
			return err
		}
		locPtr, langPtr, err := parseCLIDomainMarketFlags(cmd, locationCode, languageCode)
		if err != nil {
			return err
		}
		callCtx, err := costFlags.Apply(commandContext(cmd), cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(callCtx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		res, err := svcs.domainIntel.GetOverview(callCtx, domainintel.OverviewInput{
			ProjectID:    projectID,
			Domain:       args[0],
			Scope:        scopePtr,
			LocationCode: locPtr,
			LanguageCode: langPtr,
			EstimateOnly: costFlags.EstimateOnly,
			MaxCostUSD:   optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeDomainOverviewText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, subfolder, or exact_url (alias: url)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO Labs country location code (94 supported markets)")
	flags.StringVar(&languageCode, "language", "", "ISO 639-1 language code for the chosen Labs market")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newDomainRankedCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		scopeFlag    string
		locationCode int
		languageCode string
		itemTypes    []string
		includeFlag  string
		excludeFlag  string
		minVol       int
		maxRank      int
		sortFlag     string
		orderFlag    string
		pageFlag     int
		pageSize     int
	)

	cmd := &cobra.Command{
		Use:   "ranked <target>",
		Short: "List server-side scoped ranked keywords enforcing the 8-condition filter budget",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		scopePtr, err := parseOptionalCLIDomainScope(scopeFlag)
		if err != nil {
			return err
		}
		locPtr, langPtr, err := parseCLIDomainMarketFlags(cmd, locationCode, languageCode)
		if err != nil {
			return err
		}
		if err := validateCLIDomainPagination(pageFlag, pageSize); err != nil {
			return err
		}
		callCtx, err := costFlags.Apply(commandContext(cmd), cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(callCtx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		filters := domainintel.RankedKeywordsFilter{
			Include: includeFlag,
			Exclude: excludeFlag,
		}
		if cmd.Flags().Changed("min-vol") {
			v := minVol
			filters.MinVol = &v
		}
		if cmd.Flags().Changed("max-rank") {
			v := maxRank
			filters.MaxRank = &v
		}

		res, err := svcs.domainIntel.GetRankedKeywords(callCtx, domainintel.RankedKeywordsInput{
			ProjectID:    projectID,
			Domain:       args[0],
			Scope:        scopePtr,
			LocationCode: locPtr,
			LanguageCode: langPtr,
			ItemTypes:    itemTypes,
			Page:         pageFlag,
			PageSize:     pageSize,
			SortMode:     sortFlag,
			SortOrder:    orderFlag,
			Filters:      filters,
			EstimateOnly: costFlags.EstimateOnly,
			MaxCostUSD:   optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}
		if res.Keywords == nil {
			res.Keywords = []domainintel.RankedKeywordRow{}
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeDomainRankedText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, subfolder, or exact_url (alias: url)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO Labs country location code (94 supported markets)")
	flags.StringVar(&languageCode, "language", "", "ISO 639-1 language code for the chosen Labs market")
	flags.StringArrayVar(&itemTypes, "item-type", nil, "Repeatable SERP item type: organic, paid, featured_snippet, local_pack, or ai_overview_reference")
	flags.StringVar(&includeFlag, "include", "", "Include keyword filter expression (comma=OR, plus=AND)")
	flags.StringVar(&excludeFlag, "exclude", "", "Exclude keyword terms (comma or plus separated)")
	flags.IntVar(&minVol, "min-vol", 0, "Minimum monthly search volume")
	flags.IntVar(&maxRank, "max-rank", 0, "Maximum absolute SERP rank")
	flags.StringVar(&sortFlag, "sort", "traffic", "Sort mode: rank, traffic, volume, score, or cpc")
	flags.StringVar(&orderFlag, "order", "", "Sort direction: asc or desc (defaults to asc for rank, desc otherwise)")
	flags.IntVar(&pageFlag, "page", defaultCLIDomainPage, "1-based page number")
	flags.IntVar(&pageSize, "page-size", defaultCLIDomainPageSize, "Rows per page: 50, 100, or 200")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newDomainPagesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		scopeFlag    string
		locationCode int
		languageCode string
		includeFlag  string
		excludeFlag  string
		minTraffic   float64
		sortFlag     string
		orderFlag    string
		pageFlag     int
		pageSize     int
	)

	cmd := &cobra.Command{
		Use:   "pages <target>",
		Short: "List server-side scoped top organic pages from relevant_pages",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		scopePtr, err := parseOptionalCLIDomainScope(scopeFlag)
		if err != nil {
			return err
		}
		locPtr, langPtr, err := parseCLIDomainMarketFlags(cmd, locationCode, languageCode)
		if err != nil {
			return err
		}
		if err := validateCLIDomainPagination(pageFlag, pageSize); err != nil {
			return err
		}
		callCtx, err := costFlags.Apply(commandContext(cmd), cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(callCtx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		filters := domainintel.RelevantPagesFilter{
			Include: includeFlag,
			Exclude: excludeFlag,
		}
		if cmd.Flags().Changed("min-traffic") {
			v := minTraffic
			filters.MinTraffic = &v
		}

		res, err := svcs.domainIntel.GetRelevantPages(callCtx, domainintel.RelevantPagesInput{
			ProjectID:    projectID,
			Domain:       args[0],
			Scope:        scopePtr,
			LocationCode: locPtr,
			LanguageCode: langPtr,
			Page:         pageFlag,
			PageSize:     pageSize,
			SortMode:     sortFlag,
			SortOrder:    orderFlag,
			Filters:      filters,
			EstimateOnly: costFlags.EstimateOnly,
			MaxCostUSD:   optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}
		if res.Pages == nil {
			res.Pages = []domainintel.RelevantPageRow{}
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeDomainPagesText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, subfolder, or exact_url (alias: url)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO Labs country location code (94 supported markets)")
	flags.StringVar(&languageCode, "language", "", "ISO 639-1 language code for the chosen Labs market")
	flags.StringVar(&includeFlag, "include", "", "Include URL filter expression (comma=OR, plus=AND)")
	flags.StringVar(&excludeFlag, "exclude", "", "Exclude URL terms (comma or plus separated)")
	flags.Float64Var(&minTraffic, "min-traffic", 0, "Minimum estimated organic traffic (ETV)")
	flags.StringVar(&sortFlag, "sort", "traffic", "Sort mode: traffic or keywords")
	flags.StringVar(&orderFlag, "order", "desc", "Sort direction: asc or desc")
	flags.IntVar(&pageFlag, "page", defaultCLIDomainPage, "1-based page number")
	flags.IntVar(&pageSize, "page-size", defaultCLIDomainPageSize, "Rows per page: 50, 100, or 200")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newDomainCompetitorsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag    string
		locationCode   int
		languageCode   string
		itemTypes      []string
		excludeDomains []string
		noSubdomains   bool
		sortFlag       string
		limitFlag      int
		offsetFlag     int
	)

	cmd := &cobra.Command{
		Use:   "competitors <kw1> [<kw2>...]",
		Short: "Discover SERP competitors across 1..100 target keywords",
		Args:  validationArgs(cobra.MinimumNArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		locPtr, langPtr, err := parseCLIDomainMarketFlags(cmd, locationCode, languageCode)
		if err != nil {
			return err
		}
		if limitFlag < 1 || limitFlag > maxCLIDomainCompetitorsLimit {
			return fmt.Errorf("%w: --limit must be between 1 and %d", domain.ErrValidation, maxCLIDomainCompetitorsLimit)
		}
		if offsetFlag < 0 || offsetFlag > maxCLIDomainCompetitorsOffset {
			return fmt.Errorf("%w: --offset must be between 0 and %d", domain.ErrValidation, maxCLIDomainCompetitorsOffset)
		}
		callCtx, err := costFlags.Apply(commandContext(cmd), cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(callCtx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		includeSubdomains := !noSubdomains
		res, err := svcs.domainIntel.FindSerpCompetitors(callCtx, domainintel.FindSerpCompetitorsInput{
			ProjectID:         projectID,
			Keywords:          args,
			LocationCode:      locPtr,
			LanguageCode:      langPtr,
			ItemTypes:         itemTypes,
			IncludeSubdomains: &includeSubdomains,
			ExcludeDomains:    excludeDomains,
			SortBy:            sortFlag,
			Limit:             limitFlag,
			Offset:            offsetFlag,
			EstimateOnly:      costFlags.EstimateOnly,
			MaxCostUSD:        optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}
		if res.Competitors == nil {
			res.Competitors = []domainintel.SerpCompetitorRow{}
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeDomainCompetitorsText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO Labs country location code (94 supported markets)")
	flags.StringVar(&languageCode, "language", "", "ISO 639-1 language code for the chosen Labs market")
	flags.StringArrayVar(&itemTypes, "item-type", nil, "Repeatable SERP item type: organic, paid, featured_snippet, or local_pack")
	flags.StringArrayVar(&excludeDomains, "exclude-domain", nil, "Repeatable domain host to exclude (matches apex and subdomains)")
	flags.BoolVar(&noSubdomains, "no-subdomains", false, "Exclude subdomains when aggregating SERP competitors")
	flags.StringVar(&sortFlag, "sort", "visibility", "Sort metric: visibility, traffic_estimate, avg_position, or keyword_count")
	flags.IntVar(&limitFlag, "limit", defaultCLIDomainCompetitorsLimit, "Maximum competitor rows to fetch (1..100)")
	flags.IntVar(&offsetFlag, "offset", 0, "Result offset (0..1000)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func parseOptionalCLIDomainScope(raw string) (*domainintel.Scope, error) {
	scope, ok, err := domainintel.ParseScope(raw)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return &scope, nil
}

func parseCLIDomainMarketFlags(cmd *cobra.Command, locationCode int, languageCode string) (*int, *string, error) {
	flags := cmd.Flags()
	var locPtr *int
	if flags.Changed("location-code") {
		if locationCode <= 0 {
			return nil, nil, fmt.Errorf("%w: --location-code must be a positive integer", domain.ErrValidation)
		}
		v := locationCode
		locPtr = &v
	}
	var langPtr *string
	if flags.Changed("language") {
		v := strings.TrimSpace(languageCode)
		if v == "" {
			return nil, nil, fmt.Errorf("%w: --language must not be empty", domain.ErrValidation)
		}
		langPtr = &v
	}
	return locPtr, langPtr, nil
}

func validateCLIDomainPagination(page, pageSize int) error {
	if page < 1 {
		return fmt.Errorf("%w: --page must be >= 1", domain.ErrValidation)
	}
	switch pageSize {
	case 50, 100, 200:
		return nil
	default:
		return fmt.Errorf("%w: --page-size must be one of 50, 100, 200 (got %d)", domain.ErrValidation, pageSize)
	}
}

func writeDomainOverviewText(w io.Writer, res domainintel.DomainOverviewResult) error {
	tw := newTabWriter(w)
	domainVal := formatDomainTextCell(res.Domain)
	scopeVal := formatDomainTextCell(string(res.Scope))
	domainWideVal := strconv.FormatBool(res.DomainWide)
	if res.DomainWide {
		domainWideVal = "true [domain-wide]"
	}
	rows := [][2]string{
		{"DOMAIN", domainVal},
		{"SCOPE", scopeVal},
		{"DOMAIN_WIDE", domainWideVal},
		{"ORGANIC_TRAFFIC", formatDomainInt64Ptr(res.OrganicTraffic)},
		{"ORGANIC_KEYWORDS", formatDomainInt64Ptr(res.OrganicKeywords)},
		{"FETCHED_AT", res.FetchedAt.UTC().Format(time.RFC3339)},
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if res.DomainWide {
		if _, err := fmt.Fprintf(w, "\n[domain-wide] Domain overview metrics aggregate the full domain %s while narrow-scope queries filter to %s.\n",
			domainVal, formatDomainTextCell(res.DisplayTarget)); err != nil {
			return err
		}
	}
	return nil
}

func writeDomainRankedText(w io.Writer, page domainintel.RankedKeywordsPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "RANK\tKEYWORD\tVOLUME\tKD\tCPC\tTRAFFIC\tURL"); err != nil {
		return err
	}
	for _, row := range page.Keywords {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatDomainIntPtr(row.Rank),
			formatDomainTextCell(row.Keyword),
			formatDomainIntPtr(row.SearchVolume),
			formatDomainIntPtr(row.KeywordDifficulty),
			formatDomainFloat2Ptr(row.CPC),
			formatDomainFloat2Ptr(row.Traffic),
			formatDomainTextCell(row.URL),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeDomainPagesText(w io.Writer, page domainintel.RelevantPagesPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "PAGE\tTRAFFIC\tKEYWORDS"); err != nil {
		return err
	}
	for _, row := range page.Pages {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\n",
			formatDomainTextCell(row.Page),
			formatDomainInt64Ptr(row.OrganicTraffic),
			formatDomainInt64Ptr(row.Keywords),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeDomainCompetitorsText(w io.Writer, res domainintel.SerpCompetitorsResult) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "DOMAIN\tKEYWORDS\tAVG_POS\tMEDIAN_POS\tVISIBILITY\tETV"); err != nil {
		return err
	}
	for _, row := range res.Competitors {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\n",
			formatDomainTextCell(row.Domain),
			formatDomainIntPtr(row.KeywordsCount),
			formatDomainFloat2Ptr(row.AvgPosition),
			formatDomainFloat2Ptr(row.MedianPosition),
			formatDomainFloat2Ptr(row.Visibility),
			formatDomainFloat2Ptr(row.ETV),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func formatDomainIntPtr(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}

func formatDomainInt64Ptr(v *int64) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatInt(*v, 10)
}

func formatDomainFloat2Ptr(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f", *v)
}

func formatDomainTextCell(raw string) string {
	clean := strings.TrimSpace(tabCellReplacer.Replace(domain.SanitizeNUL(raw)))
	if clean == "" {
		return "-"
	}
	return clean
}
