package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	defaultCLIBacklinksPage     = 1
	defaultCLIBacklinksPageSize = 50
)

func newBacklinksCmd(deps Deps, gf *globalFlags) *cobra.Command {
	backlinksCmd := &cobra.Command{
		Use:   "backlinks",
		Short: "Inspect backlink profiles, referring domains, top linked pages, and history",
	}

	backlinksCmd.AddCommand(
		newBacklinksSummaryCmd(deps, gf),
		newBacklinksListCmd(deps, gf),
		newBacklinksDomainsCmd(deps, gf),
		newBacklinksPagesCmd(deps, gf),
		newBacklinksHistoryCmd(deps, gf),
	)
	return backlinksCmd
}

func newBacklinksSummaryCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		scopeFlag    string
		saveSnapshot bool
	)

	cmd := &cobra.Command{
		Use:   "summary <target>",
		Short: "Fetch backlinks overview KPIs and 12-month history (or subfolder totals)",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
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

		res, err := svcs.backlinks.GetSummary(callCtx, backlinks.SummaryInput{
			ProjectID:    projectID,
			Target:       args[0],
			Scope:        scopeFlag,
			SaveSnapshot: saveSnapshot,
		})
		if err != nil {
			return handleBacklinksCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeBacklinksSummaryText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, subfolder, or exact_url (aliases: host, subpath, page, url)")
	flags.BoolVar(&saveSnapshot, "save-snapshot", false, "Persist a point-in-time backlink_snapshots row for subdomains or domain scopes")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newBacklinksListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		scopeFlag   string
		modeFlag    string
		statusFlag  string
		includeSpam bool
		linkType    string
		hideLost    bool
		hideBroken  bool
		domainFrom  string
		sortFlag    string
		orderFlag   string
		pageFlag    int
		pageSize    int
	)

	cmd := &cobra.Command{
		Use:   "list <target>",
		Short: "List paginated individual backlinks with server-side anti-spam filtering",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		if err := validateCLIBacklinksPagination(cmd, pageFlag, pageSize); err != nil {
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

		hideSpam := !includeSpam
		res, err := svcs.backlinks.ListBacklinks(callCtx, backlinks.ListBacklinksInput{
			ProjectID: projectID,
			Target:    args[0],
			Scope:     scopeFlag,
			Page:      pageFlag,
			PageSize:  pageSize,
			SortField: sortFlag,
			SortOrder: orderFlag,
			Mode:      modeFlag,
			Status:    statusFlag,
			HideSpam:  &hideSpam,
			Filters: backlinks.BacklinksListFilter{
				LinkType:   linkType,
				HideLost:   hideLost,
				HideBroken: hideBroken,
				DomainFrom: domainFrom,
			},
		})
		if err != nil {
			return handleBacklinksCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeBacklinksListText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, subfolder, or exact_url (aliases: host, subpath, page, url)")
	flags.StringVar(&modeFlag, "mode", "one_per_domain", "Deduplication mode: one_per_domain or as_is")
	flags.StringVar(&statusFlag, "status", "live", "Backlink status filter: live, lost, or all")
	flags.BoolVar(&includeSpam, "include-spam", false, "Include spammy backlinks (disables default spam score < 40 pushdown)")
	flags.StringVar(&linkType, "link-type", "", "Filter by link follow attribute: dofollow or nofollow")
	flags.BoolVar(&hideLost, "hide-lost", false, "Exclude lost backlinks")
	flags.BoolVar(&hideBroken, "hide-broken", false, "Exclude broken backlinks")
	flags.StringVar(&domainFrom, "domain-from", "", "Filter to backlinks from an exact referring host")
	flags.StringVar(&sortFlag, "sort", "first_seen", "Sort column: rank, domain_rank, spam_score, or first_seen")
	flags.StringVar(&orderFlag, "order", "desc", "Sort direction: asc or desc")
	flags.IntVar(&pageFlag, "page", defaultCLIBacklinksPage, "1-based page number")
	flags.IntVar(&pageSize, "page-size", defaultCLIBacklinksPageSize, "Rows per page: 50, 100, or 200")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newBacklinksDomainsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		scopeFlag    string
		includeSpam  bool
		minRank      int
		minBacklinks int64
		sortFlag     string
		orderFlag    string
		pageFlag     int
		pageSize     int
	)

	cmd := &cobra.Command{
		Use:   "domains <target>",
		Short: "List paginated referring domains (subdomains, domain, or exact_url scopes)",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		if err := validateCLIBacklinksPagination(cmd, pageFlag, pageSize); err != nil {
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

		var filters backlinks.ReferringDomainsFilter
		if cmd.Flags().Changed("min-rank") {
			v := minRank
			filters.MinRank = &v
		}
		if cmd.Flags().Changed("min-backlinks") {
			v := minBacklinks
			filters.MinBacklinks = &v
		}

		hideSpam := !includeSpam
		res, err := svcs.backlinks.ListReferringDomains(callCtx, backlinks.ListReferringDomainsInput{
			ProjectID: projectID,
			Target:    args[0],
			Scope:     scopeFlag,
			Page:      pageFlag,
			PageSize:  pageSize,
			SortField: sortFlag,
			SortOrder: orderFlag,
			HideSpam:  &hideSpam,
			Filters:   filters,
		})
		if err != nil {
			return handleBacklinksCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeBacklinksDomainsText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, or exact_url (subfolder is unsupported)")
	flags.BoolVar(&includeSpam, "include-spam", false, "Include spammy referring domains (disables default spam score <= 40 pushdown)")
	flags.IntVar(&minRank, "min-rank", 0, "Minimum referring domain rank (0..100)")
	flags.Int64Var(&minBacklinks, "min-backlinks", 0, "Minimum backlinks count per referring domain")
	flags.StringVar(&sortFlag, "sort", "backlinks", "Sort column: domain, backlinks, referring_pages, rank, spam_score, first_seen, or broken_backlinks")
	flags.StringVar(&orderFlag, "order", "desc", "Sort direction: asc or desc")
	flags.IntVar(&pageFlag, "page", defaultCLIBacklinksPage, "1-based page number")
	flags.IntVar(&pageSize, "page-size", defaultCLIBacklinksPageSize, "Rows per page: 50, 100, or 200")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newBacklinksPagesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		scopeFlag    string
		minBacklinks int64
		sortFlag     string
		orderFlag    string
		pageFlag     int
		pageSize     int
	)

	cmd := &cobra.Command{
		Use:   "pages <target>",
		Short: "List top linked pages from domain_pages_summary",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		if err := validateCLIBacklinksPagination(cmd, pageFlag, pageSize); err != nil {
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

		var filters backlinks.TopPagesFilter
		if cmd.Flags().Changed("min-backlinks") {
			v := minBacklinks
			filters.MinBacklinks = &v
		}

		res, err := svcs.backlinks.ListTopPages(callCtx, backlinks.ListTopPagesInput{
			ProjectID: projectID,
			Target:    args[0],
			Scope:     scopeFlag,
			Page:      pageFlag,
			PageSize:  pageSize,
			SortField: sortFlag,
			SortOrder: orderFlag,
			Filters:   filters,
		})
		if err != nil {
			return handleBacklinksCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeBacklinksPagesText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains, domain, subfolder, or exact_url (aliases: host, subpath, page, url)")
	flags.Int64Var(&minBacklinks, "min-backlinks", 0, "Minimum backlinks count per linked page")
	flags.StringVar(&sortFlag, "sort", "backlinks", "Sort column: backlinks, referring_domains, rank, or broken_backlinks")
	flags.StringVar(&orderFlag, "order", "desc", "Sort direction: asc or desc")
	flags.IntVar(&pageFlag, "page", defaultCLIBacklinksPage, "1-based page number")
	flags.IntVar(&pageSize, "page-size", defaultCLIBacklinksPageSize, "Rows per page: 50, 100, or 200")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newBacklinksHistoryCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag   string
		scopeFlag     string
		fromFlag      string
		toFlag        string
		snapshotsOnly bool
	)

	cmd := &cobra.Command{
		Use:   "history <target>",
		Short: "Fetch backlinks history series or read local backlink_snapshots at zero cost",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		callCtx, err := costFlags.Apply(commandContext(cmd), cmd)
		if err != nil {
			return err
		}

		if snapshotsOnly {
			norm, normErr := backlinks.NormalizeTarget(args[0], scopeFlag)
			if normErr != nil {
				return normErr
			}
			if norm.Scope != backlinks.ScopeSubdomains && norm.Scope != backlinks.ScopeDomain {
				return fmt.Errorf("%w: backlinks history is only supported for subdomains and domain scopes", domain.ErrValidation)
			}
			normFrom, normTo, dateErr := parseOptionalHistoryDateBounds(fromFlag, toFlag)
			if dateErr != nil {
				return dateErr
			}

			svcs, err := openDBServicesWithDeps(callCtx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			if _, err := svcs.projects.Get(callCtx, projectID, false); err != nil {
				return handleBacklinksCLIError(cmd, svcs.cfg, err)
			}

			if costFlags.EstimateOnly {
				estErr := svcs.external.budgetGuard.CheckBudget(callCtx, "backlinks.snapshots", 0)
				return handleBacklinksCLIError(cmd, svcs.cfg, estErr)
			}

			snaps, err := svcs.backlinks.ListSnapshots(callCtx, projectID, norm.Host, backlinks.MaxSnapshotsLimit)
			if err != nil {
				return handleBacklinksCLIError(cmd, svcs.cfg, err)
			}
			res := snapshotsToHistoryResult(norm, snaps, normFrom, normTo)

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeBacklinksHistoryText(out, res)
		}

		svcs, err := openDBServicesWithDeps(callCtx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		res, err := svcs.backlinks.GetHistory(callCtx, backlinks.HistoryInput{
			ProjectID: projectID,
			Target:    args[0],
			Scope:     scopeFlag,
			DateFrom:  fromFlag,
			DateTo:    toFlag,
		})
		if err != nil {
			return handleBacklinksCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeBacklinksHistoryText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&scopeFlag, "scope", "", "Target scope: subdomains or domain")
	flags.StringVar(&fromFlag, "from", "", "Inclusive start date (YYYY-MM-DD)")
	flags.StringVar(&toFlag, "to", "", "Inclusive end date (YYYY-MM-DD)")
	flags.BoolVar(&snapshotsOnly, "snapshots-only", false, "Read locally stored backlink_snapshots at zero external cost")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func validateCLIBacklinksPagination(cmd *cobra.Command, page, pageSize int) error {
	if cmd.Flags().Changed("page") && page < 1 {
		return fmt.Errorf("%w: --page must be >= 1", domain.ErrValidation)
	}
	if cmd.Flags().Changed("page-size") {
		switch pageSize {
		case 50, 100, 200:
		default:
			return fmt.Errorf("%w: --page-size must be one of 50, 100, 200 (got %d)", domain.ErrValidation, pageSize)
		}
	}
	return nil
}

func parseOptionalHistoryDateBounds(rawFrom, rawTo string) (string, string, error) {
	var (
		fromStr  string
		toStr    string
		fromTime time.Time
		toTime   time.Time
		hasFrom  bool
		hasTo    bool
	)
	if trimmed := strings.TrimSpace(rawFrom); trimmed != "" {
		t, err := parseStrictCLIISODate("--from", trimmed)
		if err != nil {
			return "", "", err
		}
		fromStr = trimmed
		fromTime = t
		hasFrom = true
	}
	if trimmed := strings.TrimSpace(rawTo); trimmed != "" {
		t, err := parseStrictCLIISODate("--to", trimmed)
		if err != nil {
			return "", "", err
		}
		toStr = trimmed
		toTime = t
		hasTo = true
	}
	if hasFrom && hasTo && fromTime.After(toTime) {
		return "", "", fmt.Errorf("%w: --from (%s) must not be after --to (%s)", domain.ErrValidation, fromStr, toStr)
	}
	return fromStr, toStr, nil
}

func parseStrictCLIISODate(flagName, raw string) (time.Time, error) {
	if len(raw) != 10 {
		return time.Time{}, fmt.Errorf("%w: %s must be formatted as YYYY-MM-DD (got %q)", domain.ErrValidation, flagName, raw)
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil || t.Format("2006-01-02") != raw {
		return time.Time{}, fmt.Errorf("%w: %s must be a valid YYYY-MM-DD date (got %q)", domain.ErrValidation, flagName, raw)
	}
	return t.UTC(), nil
}

func snapshotsToHistoryResult(
	norm backlinks.NormalizedTarget,
	snaps []backlinks.BacklinkSnapshot,
	dateFrom, dateTo string,
) backlinks.BacklinksHistoryResult {
	filtered := make([]backlinks.BacklinkSnapshot, 0, len(snaps))
	for _, snap := range snaps {
		day := snap.CapturedAt.UTC().Format("2006-01-02")
		if dateFrom != "" && day < dateFrom {
			continue
		}
		if dateTo != "" && day > dateTo {
			continue
		}
		filtered = append(filtered, snap)
	}
	slices.SortStableFunc(filtered, func(a, b backlinks.BacklinkSnapshot) int {
		if cmp := a.CapturedAt.UTC().Compare(b.CapturedAt.UTC()); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	rows := make([]backlinks.BacklinksHistoryRow, 0, len(filtered))
	for _, snap := range filtered {
		rows = append(rows, backlinks.BacklinksHistoryRow{
			Date:                 snap.CapturedAt.UTC().Format("2006-01-02"),
			Rank:                 snap.Rank,
			Backlinks:            snap.Backlinks,
			ReferringDomains:     snap.ReferringDomains,
			BrokenBacklinks:      snap.BrokenBacklinks,
			NewBacklinks:         snap.NewBacklinks,
			LostBacklinks:        snap.LostBacklinks,
			NewReferringDomains:  snap.NewReferringDomains,
			LostReferringDomains: snap.LostReferringDomains,
		})
	}
	return backlinks.BacklinksHistoryResult{
		Target:    norm.APITarget,
		Scope:     norm.Scope,
		DateFrom:  dateFrom,
		DateTo:    dateTo,
		Rows:      rows,
		FetchedAt: time.Now().UTC(),
		CacheHit:  false,
	}
}

func handleBacklinksCLIError(cmd *cobra.Command, cfg config.Config, err error) error {
	if err == nil {
		return nil
	}
	if handled, outErr := HandleCostControlResult(cmd, cfg.Format, err); handled {
		return sanitizeExternalCLIError(cfg, outErr)
	}
	return sanitizeExternalCLIError(cfg, err)
}

func writeBacklinksSummaryText(w io.Writer, res backlinks.BacklinksOverviewResult) error {
	tw := newTabWriter(w)
	target := res.DisplayTarget
	if strings.TrimSpace(target) == "" {
		target = res.Target
	}
	s := res.Summary
	newLost := fmt.Sprintf("%s/%s (domains %s/%s)",
		formatBacklinksInt64Ptr(s.NewBacklinks),
		formatBacklinksInt64Ptr(s.LostBacklinks),
		formatBacklinksInt64Ptr(s.NewReferringDomains),
		formatBacklinksInt64Ptr(s.LostReferringDomains),
	)
	rows := [][2]string{
		{"TARGET", formatBacklinksTextCell(target)},
		{"SCOPE", formatBacklinksTextCell(string(res.Scope))},
		{"RANK", formatBacklinksIntPtr(s.Rank)},
		{"BACKLINKS", formatBacklinksInt64Ptr(s.Backlinks)},
		{"REFERRING_DOMAINS", formatBacklinksInt64Ptr(s.ReferringDomains)},
		{"BROKEN", formatBacklinksInt64Ptr(s.BrokenBacklinks)},
		{"SPAM_SCORE", formatBacklinksIntPtr(s.SpamScore)},
		{"NEW/LOST", newLost},
	}
	if res.SnapshotID != nil {
		rows = append(rows, [2]string{"SNAPSHOT_ID", res.SnapshotID.String()})
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeBacklinksListText(w io.Writer, page backlinks.BacklinksRowsPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "DOMAIN_FROM\tDR\tRANK\tSPAM\tDOFOLLOW\tANCHOR\tURL_FROM\tURL_TO"); err != nil {
		return err
	}
	for _, row := range page.Rows {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatBacklinksTextCell(row.DomainFrom),
			formatBacklinksIntPtr(row.DomainFromRank),
			formatBacklinksIntPtr(row.Rank),
			formatBacklinksIntPtr(row.SpamScore),
			strconv.FormatBool(row.Dofollow),
			formatBacklinksTextCell(row.Anchor),
			formatBacklinksTextCell(row.URLFrom),
			formatBacklinksTextCell(row.URLTo),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeBacklinksDomainsText(w io.Writer, page backlinks.ReferringDomainsPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "DOMAIN\tRANK\tBACKLINKS\tREFERRING_PAGES\tSPAM\tBROKEN\tFIRST_SEEN"); err != nil {
		return err
	}
	for _, row := range page.Rows {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatBacklinksTextCell(row.Domain),
			formatBacklinksIntPtr(row.Rank),
			formatBacklinksInt64Ptr(row.Backlinks),
			formatBacklinksInt64Ptr(row.ReferringPages),
			formatBacklinksIntPtr(row.SpamScore),
			formatBacklinksInt64Ptr(row.BrokenBacklinks),
			formatBacklinksStringPtr(row.FirstSeen),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeBacklinksPagesText(w io.Writer, page backlinks.TopPagesPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "PAGE\tRANK\tBACKLINKS\tREFERRING_DOMAINS\tBROKEN"); err != nil {
		return err
	}
	for _, row := range page.Rows {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\n",
			formatBacklinksTextCell(row.URL),
			formatBacklinksIntPtr(row.Rank),
			formatBacklinksInt64Ptr(row.Backlinks),
			formatBacklinksInt64Ptr(row.ReferringDomains),
			formatBacklinksInt64Ptr(row.BrokenBacklinks),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeBacklinksHistoryText(w io.Writer, res backlinks.BacklinksHistoryResult) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "DATE\tRANK\tBACKLINKS\tREFERRING_DOMAINS\tNEW_BL\tLOST_BL\tNEW_RD\tLOST_RD"); err != nil {
		return err
	}
	for _, row := range res.Rows {
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatBacklinksTextCell(row.Date),
			formatBacklinksIntPtr(row.Rank),
			formatBacklinksInt64Ptr(row.Backlinks),
			formatBacklinksInt64Ptr(row.ReferringDomains),
			formatBacklinksInt64Ptr(row.NewBacklinks),
			formatBacklinksInt64Ptr(row.LostBacklinks),
			formatBacklinksInt64Ptr(row.NewReferringDomains),
			formatBacklinksInt64Ptr(row.LostReferringDomains),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func formatBacklinksIntPtr(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}

func formatBacklinksInt64Ptr(v *int64) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatInt(*v, 10)
}

func formatBacklinksStringPtr(v *string) string {
	if v == nil {
		return "-"
	}
	return formatBacklinksTextCell(*v)
}

var tabCellReplacer = strings.NewReplacer("\t", " ", "\r", " ", "\n", " ")

func formatBacklinksTextCell(raw string) string {
	clean := strings.TrimSpace(tabCellReplacer.Replace(domain.SanitizeNUL(raw)))
	if clean == "" {
		return "-"
	}
	return clean
}
