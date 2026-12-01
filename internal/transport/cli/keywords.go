package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

func optionalMaxCostUSD(cmd *cobra.Command, costFlags *CostControlFlags) *float64 {
	if cmd == nil || costFlags == nil || !cmd.Flags().Changed("max-cost-usd") {
		return nil
	}
	v := costFlags.MaxCostUSD
	return &v
}

func handlePaidCLIError(cmd *cobra.Command, cfg config.Config, err error) error {
	if err == nil {
		return nil
	}
	if handled, outErr := HandleCostControlResult(cmd, cfg.Format, err); handled {
		return sanitizeExternalCLIError(cfg, outErr)
	}
	return sanitizeExternalCLIError(cfg, err)
}

func displayOrDash(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "-"
	}
	return trimmed
}

func formatSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func formatIntPtrDash(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}

func formatFloat2PtrDash(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f", *v)
}

func formatStrPtrDash(v *string) string {
	if v == nil {
		return "-"
	}
	return displayOrDash(*v)
}

func newKeywordsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	kwCmd := &cobra.Command{
		Use:   "keywords",
		Short: "Research keywords across 211 markets, manage saved keywords and tags, and import/export CSV",
	}

	kwCmd.AddCommand(
		newKeywordsSuggestCmd(deps, gf),
		newKeywordsResearchCmd(deps, gf),
		newKeywordsSavedCmd(deps, gf),
		newKeywordsImportCmd(deps, gf),
		newKeywordsExportCmd(deps, gf),
	)
	return kwCmd
}

func newKeywordsSuggestCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		generateFlag bool
	)

	cmd := &cobra.Command{
		Use:   "suggest",
		Short: "List zero-cost seed keyword suggestions or generate initial site topics",
		Args:  validationArgs(cobra.NoArgs),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}

		ctx := commandContext(cmd)
		callCtx, err := costFlags.Apply(ctx, cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		out := cmd.OutOrStdout()

		if generateFlag {
			genRes, err := svcs.keywords.GenerateSuggested(callCtx, projectID, keywords.GenerateSuggestedOptions{
				EstimateOnly: costFlags.EstimateOnly,
				MaxCostUSD:   optionalMaxCostUSD(cmd, costFlags),
			})
			if err != nil {
				return handlePaidCLIError(cmd, svcs.cfg, err)
			}
			// Fetch zero-cost metadata so search_console_connected and can_generate are current.
			suggested, err := svcs.keywords.GetSuggested(ctx, projectID)
			if err != nil {
				return sanitizeExternalCLIError(svcs.cfg, err)
			}
			if suggested.Suggestions == nil {
				suggested.Suggestions = []keywords.SuggestedKeyword{}
			}
			if len(suggested.Suggestions) == 0 && len(genRes.Suggestions) > 0 {
				suggested.Suggestions = genRes.Suggestions
			}

			if svcs.cfg.Format == config.FormatJSON {
				type suggestGeneratedJSON struct {
					keywords.SuggestedKeywordsResponse
					Generated bool `json:"generated"`
				}
				return writeIndentedJSON(out, suggestGeneratedJSON{
					SuggestedKeywordsResponse: suggested,
					Generated:                 genRes.Generated,
				})
			}
			return writeKeywordsSuggestText(out, suggested, &genRes.Generated)
		}

		if costFlags.EstimateOnly {
			if _, err := svcs.projects.Get(ctx, projectID, false); err != nil {
				return err
			}
			estErr := svcs.external.budgetGuard.CheckBudget(callCtx, "keywords.suggest", 0)
			return handlePaidCLIError(cmd, svcs.cfg, estErr)
		}

		suggested, err := svcs.keywords.GetSuggested(ctx, projectID)
		if err != nil {
			return sanitizeExternalCLIError(svcs.cfg, err)
		}
		if suggested.Suggestions == nil {
			suggested.Suggestions = []keywords.SuggestedKeyword{}
		}

		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, suggested)
		}
		return writeKeywordsSuggestText(out, suggested, nil)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.BoolVar(&generateFlag, "generate", false, "Generate initial site topics via website research when none exist")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func writeKeywordsSuggestText(w io.Writer, res keywords.SuggestedKeywordsResponse, generated *bool) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "KEYWORD\tREASON"); err != nil {
		return err
	}
	for _, s := range res.Suggestions {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", s.Keyword, string(s.Reason)); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	genPart := ""
	if generated != nil {
		genPart = fmt.Sprintf(" generated=%t", *generated)
	}
	_, err := fmt.Fprintf(w, "\nsearch_console_connected=%t can_generate=%t%s\n",
		res.SearchConsoleConnected, res.CanGenerate, genPart)
	return err
}

func newKeywordsResearchCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag   string
		locationCode  int
		languageCode  string
		locationName  string
		limitFlag     int
		modeFlag      string
		clickstream   bool
		groupKeywords bool
	)

	cmd := &cobra.Command{
		Use:   "research <seed>",
		Short: "Run 94-country Labs or 211-country Google Ads keyword research with optional city/county override",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		seed := strings.TrimSpace(args[0])
		if seed == "" {
			return fmt.Errorf("%w: seed keyword must not be empty", domain.ErrValidation)
		}

		flags := cmd.Flags()
		var locPtr *int
		if flags.Changed("location-code") {
			if locationCode <= 0 {
				return fmt.Errorf("%w: --location-code must be a positive integer", domain.ErrValidation)
			}
			v := locationCode
			locPtr = &v
		}
		var langPtr *string
		if flags.Changed("language") {
			v := strings.TrimSpace(languageCode)
			if v == "" {
				return fmt.Errorf("%w: --language must not be empty", domain.ErrValidation)
			}
			langPtr = &v
		}

		ctx := commandContext(cmd)
		callCtx, err := costFlags.Apply(ctx, cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		if clickstream {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Notice: --clickstream enabled (2x cost for DataForSEO Labs calls).")
		}

		res, err := svcs.keywords.Research(callCtx, keywords.ResearchInput{
			ProjectID:          projectID,
			Keywords:           []string{seed},
			LocationCode:       locPtr,
			LanguageCode:       langPtr,
			LocationName:       strings.TrimSpace(locationName),
			ResultLimit:        limitFlag,
			Mode:               keywords.ResearchMode(strings.TrimSpace(modeFlag)),
			IncludeClickstream: clickstream,
			GroupKeywords:      groupKeywords,
			EstimateOnly:       costFlags.EstimateOnly,
			MaxCostUSD:         optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}

		if res.Rows == nil {
			res.Rows = []keywords.KeywordResearchRow{}
		}
		for i := range res.Rows {
			if res.Rows[i].Trend == nil {
				res.Rows[i].Trend = []keywords.MonthlySearchPoint{}
			}
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeKeywordsResearchText(out, res)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO numeric country location_code (defaults to project market)")
	flags.StringVar(&languageCode, "language", "", "Language code (defaults to market language)")
	flags.StringVar(&locationName, "location-name", "", "Sub-country city/county location_name for local Ads volume override")
	flags.IntVar(&limitFlag, "limit", 150, "Result limit: 150, 300, or 500")
	flags.StringVar(&modeFlag, "mode", string(keywords.ModeAuto), "Research mode: auto, suggestions, ideas, or related")
	flags.BoolVar(&clickstream, "clickstream", false, "Include DataForSEO Labs clickstream volume data (2x cost)")
	flags.BoolVar(&groupKeywords, "group-keywords", false, "Group close keyword variants (Labs ignore_synonyms=false)")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func writeKeywordsResearchText(w io.Writer, res keywords.ResearchResult) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "KEYWORD\tVOLUME\tCPC\tCOMP\tKD\tINTENT"); err != nil {
		return err
	}
	for _, row := range res.Rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			row.Keyword,
			formatIntPtrDash(row.SearchVolume),
			formatFloat2PtrDash(row.CPC),
			formatFloat2PtrDash(row.Competition),
			formatIntPtrDash(row.KeywordDifficulty),
			displayOrDash(row.Intent),
		); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	locPart := ""
	if res.Localized && res.LocationName != "" {
		locPart = fmt.Sprintf(" location_name=%q", res.LocationName)
	}
	_, err := fmt.Fprintf(w, "\nsource=%s provider=%s localized=%t%s cache_hit=%t cost_usd=%.6f\n",
		res.Source, string(res.Provider), res.Localized, locPart, res.CacheHit, res.EstimatedCostUSD)
	return err
}

func newKeywordsSavedCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		searchFlag  string
		tagFlags    []string
		minVol      int
		maxKD       int
		sortFlag    string
		orderFlag   string
		pageFlag    int
		pageSize    int
	)

	cmd := &cobra.Command{
		Use:   "saved",
		Short: "Inspect and manage project saved keywords, national metrics, and color tags",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			if flags.Changed("page") && pageFlag < 1 {
				return fmt.Errorf("%w: --page must be >= 1", domain.ErrValidation)
			}
			if flags.Changed("page-size") && (pageSize < 1 || pageSize > 500) {
				return fmt.Errorf("%w: --page-size must be between 1 and 500", domain.ErrValidation)
			}

			filter := keywords.SavedKeywordListFilter{
				ProjectID: projectID,
				Search:    strings.TrimSpace(searchFlag),
				TagNames:  tagFlags,
				Sort:      strings.TrimSpace(sortFlag),
				Order:     strings.TrimSpace(orderFlag),
				Page:      pageFlag,
				PageSize:  pageSize,
			}
			if flags.Changed("min-vol") {
				v := minVol
				filter.MinVolume = &v
			}
			if flags.Changed("max-kd") {
				v := maxKD
				filter.MaxDifficulty = &v
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			page, err := svcs.keywords.ListSaved(ctx, filter)
			if err != nil {
				return err
			}
			if page.Rows == nil {
				page.Rows = []keywords.SavedKeywordRow{}
			}
			for i := range page.Rows {
				if page.Rows[i].Tags == nil {
					page.Rows[i].Tags = []keywords.SavedKeywordTag{}
				}
				if page.Rows[i].MonthlySearches == nil {
					page.Rows[i].MonthlySearches = []keywords.MonthlySearchPoint{}
				}
			}
			if page.Tags == nil {
				page.Tags = []keywords.SavedKeywordTagSummary{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, page)
			}
			return writeKeywordsSavedText(out, page)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&searchFlag, "search", "", "Case-insensitive keyword substring filter")
	flags.StringArrayVar(&tagFlags, "tag", nil, "Filter by tag name (repeatable, matches any)")
	flags.IntVar(&minVol, "min-vol", 0, "Minimum national search volume")
	flags.IntVar(&maxKD, "max-kd", 100, "Maximum keyword difficulty (0..100)")
	flags.StringVar(&sortFlag, "sort", "", "Sort column: created_at, keyword, search_volume, cpc, competition, keyword_difficulty, or fetched_at")
	flags.StringVar(&orderFlag, "order", "", "Sort order: asc or desc")
	flags.IntVar(&pageFlag, "page", 1, "1-based page number")
	flags.IntVar(&pageSize, "page-size", 50, "Rows per page (1..500)")
	_ = cmd.MarkFlagRequired("project")

	cmd.AddCommand(
		newKeywordsSavedAddCmd(deps, gf),
		newKeywordsSavedRemoveCmd(deps, gf),
		newKeywordsSavedRefreshCmd(deps, gf),
		newKeywordsSavedTagsCmd(deps, gf),
	)
	return cmd
}

func writeKeywordsSavedText(w io.Writer, page keywords.SavedKeywordListPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "ID\tKEYWORD\tVOLUME\tCPC\tKD\tINTENT\tTAGS\tFETCHED_AT"); err != nil {
		return err
	}
	for _, row := range page.Rows {
		tagStr := "-"
		if len(row.Tags) > 0 {
			names := make([]string, 0, len(row.Tags))
			for _, t := range row.Tags {
				if trimmed := strings.TrimSpace(t.Name); trimmed != "" {
					names = append(names, trimmed)
				}
			}
			if len(names) > 0 {
				tagStr = strings.Join(names, ", ")
			}
		}
		fetchedStr := "-"
		if row.FetchedAt != nil && !row.FetchedAt.IsZero() {
			fetchedStr = row.FetchedAt.UTC().Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			row.ID.String(),
			row.Keyword,
			formatIntPtrDash(row.SearchVolume),
			formatFloat2PtrDash(row.CPC),
			formatIntPtrDash(row.KeywordDifficulty),
			formatStrPtrDash(row.Intent),
			tagStr,
			fetchedStr,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func newKeywordsSavedAddCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		keywordFlags []string
		tagFlags     []string
		tagMode      string
		locationCode int
		languageCode string
	)

	cmd := &cobra.Command{
		Use:   "add",
		Short: "Save one or more keywords with optional tags to the project",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("location-code") && locationCode <= 0 {
				return fmt.Errorf("%w: --location-code must be a positive integer", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			ids, err := svcs.keywords.Save(ctx, keywords.SaveKeywordsBatchInput{
				ProjectID:    projectID,
				Keywords:     keywordFlags,
				LocationCode: locationCode,
				LanguageCode: strings.TrimSpace(languageCode),
				TagNames:     tagFlags,
				TagMode:      strings.TrimSpace(tagMode),
			})
			if err != nil {
				return err
			}
			if ids == nil {
				ids = []uuid.UUID{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"saved_keyword_ids": ids,
				})
			}
			if _, err := fmt.Fprintf(out, "Saved %d keywords\n", len(ids)); err != nil {
				return err
			}
			for _, id := range ids {
				if _, err := fmt.Fprintln(out, id.String()); err != nil {
					return err
				}
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringArrayVar(&keywordFlags, "keyword", nil, "Keyword to save (repeatable, required)")
	flags.StringArrayVar(&tagFlags, "tag", nil, "Tag name to attach (repeatable)")
	flags.StringVar(&tagMode, "tag-mode", "append", "Tag assignment mode: append or replace")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO numeric country location_code (defaults to project market)")
	flags.StringVar(&languageCode, "language", "", "Language code (defaults to market language)")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("keyword")

	return cmd
}

func newKeywordsSavedRemoveCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		idFlags     []string
	)

	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove saved keywords by UUID",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}
			ids := make([]uuid.UUID, 0, len(idFlags))
			for _, raw := range idFlags {
				parsed, err := parseUUIDArg(raw, "id")
				if err != nil {
					return err
				}
				ids = append(ids, parsed)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			deleted, err := svcs.keywords.RemoveSaved(ctx, projectID, ids)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]int{
					"deleted_count": deleted,
				})
			}
			_, err = fmt.Fprintf(out, "Removed %d saved keywords\n", deleted)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringArrayVar(&idFlags, "id", nil, "Saved keyword UUID to remove (repeatable, required)")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("id")

	return cmd
}

func newKeywordsSavedRefreshCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		idFlags     []string
	)

	cmd := &cobra.Command{
		Use:   "refresh",
		Short: "Refresh national keyword metrics for all or selected saved keywords",
		Args:  validationArgs(cobra.NoArgs),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		if len(idFlags) > 0 {
			ids = make([]uuid.UUID, 0, len(idFlags))
			for _, raw := range idFlags {
				parsed, err := parseUUIDArg(raw, "id")
				if err != nil {
					return err
				}
				ids = append(ids, parsed)
			}
		}

		ctx := commandContext(cmd)
		callCtx, err := costFlags.Apply(ctx, cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		res, err := svcs.keywords.RefreshSavedKeywordMetrics(callCtx, keywords.RefreshSavedMetricsInput{
			ProjectID:       projectID,
			SavedKeywordIDs: ids,
			EstimateOnly:    costFlags.EstimateOnly,
			MaxCostUSD:      optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		_, err = fmt.Fprintf(out, "Refreshed metrics for %d saved keywords (estimated_cost_usd=%.6f)\n",
			res.Updated, res.EstimatedCostUSD)
		return err
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringArrayVar(&idFlags, "id", nil, "Optional saved keyword UUID to refresh (repeatable; refreshes all when unset)")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func newKeywordsSavedTagsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	tagsCmd := &cobra.Command{
		Use:   "tags",
		Short: "List, rename, recolor, and delete saved keyword tags",
	}

	tagsCmd.AddCommand(
		newKeywordsSavedTagsListCmd(deps, gf),
		newKeywordsSavedTagsUpdateCmd(deps, gf),
		newKeywordsSavedTagsDeleteCmd(deps, gf),
	)
	return tagsCmd
}

func newKeywordsSavedTagsListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectFlag string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List saved keyword tags and their assigned keyword counts",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			tags, err := svcs.keywords.ListTags(ctx, projectID)
			if err != nil {
				return err
			}
			if tags == nil {
				tags = []keywords.SavedKeywordTagSummary{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"tags": tags,
				})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "ID\tNAME\tCOLOR\tKEYWORDS"); err != nil {
				return err
			}
			for _, tag := range tags {
				colorStr := keywords.DeterministicTagColor(tag.ID.String()) + " (auto)"
				if tag.Color != nil && *tag.Color != "" {
					colorStr = *tag.Color
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n",
					tag.ID.String(),
					tag.Name,
					colorStr,
					tag.KeywordCount,
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project UUID (required)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newKeywordsSavedTagsUpdateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		idFlag      string
		nameFlag    string
		colorFlag   string
		clearColor  bool
	)

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Rename a saved keyword tag or update its palette color",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}
			tagID, err := parseUUIDArg(idFlag, "id")
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			if flags.Changed("color") && clearColor {
				return fmt.Errorf("%w: --color and --clear-color cannot both be set", domain.ErrValidation)
			}
			if !flags.Changed("name") && !flags.Changed("color") && !clearColor {
				return fmt.Errorf("%w: specify at least one of --name, --color, or --clear-color", domain.ErrValidation)
			}

			var patch keywords.UpdateTagInput
			if flags.Changed("name") {
				v := nameFlag
				patch.Name = &v
			}
			if clearColor {
				patch.ColorSet = true
				patch.Color = nil
			} else if flags.Changed("color") {
				v := colorFlag
				patch.ColorSet = true
				patch.Color = &v
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			tag, err := svcs.keywords.UpdateTag(ctx, projectID, tagID, patch)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"tag": tag,
				})
			}

			colorStr := keywords.DeterministicTagColor(tag.ID.String()) + " (auto)"
			if tag.Color != nil && *tag.Color != "" {
				colorStr = *tag.Color
			}
			_, err = fmt.Fprintf(out, "Updated tag %s (%s, color=%s)\n", tag.ID.String(), tag.Name, colorStr)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&idFlag, "id", "", "Tag UUID (required)")
	flags.StringVar(&nameFlag, "name", "", "Updated tag name")
	flags.StringVar(&colorFlag, "color", "", "Palette color: slate, rose, amber, lime, emerald, sky, violet, or fuchsia")
	flags.BoolVar(&clearColor, "clear-color", false, "Clear explicit color and fall back to deterministic palette color")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("id")

	return cmd
}

func newKeywordsSavedTagsDeleteCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		idFlag      string
	)

	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete an unassigned saved keyword tag",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}
			tagID, err := parseUUIDArg(idFlag, "id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			if err := svcs.keywords.DeleteTag(ctx, projectID, tagID); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"deleted": true,
					"id":      tagID.String(),
				})
			}
			_, err = fmt.Fprintf(out, "Deleted tag %s\n", tagID.String())
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&idFlag, "id", "", "Tag UUID (required)")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("id")

	return cmd
}

func newKeywordsImportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		filePath     string
		useStdin     bool
		tagFlag      string
		locationCode int
		languageCode string
		fetchMetrics bool
	)

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import up to 2,000 keywords from a CSV file or standard input",
		Args:  validationArgs(cobra.NoArgs),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}

		flags := cmd.Flags()
		hasFile := flags.Changed("file")
		hasStdin := useStdin
		if !hasFile && !hasStdin {
			return fmt.Errorf("%w: specify exactly one of --file or --stdin", domain.ErrValidation)
		}
		if hasFile && hasStdin {
			return fmt.Errorf("%w: --file and --stdin cannot both be set", domain.ErrValidation)
		}

		var locPtr *int
		if flags.Changed("location-code") {
			if locationCode <= 0 {
				return fmt.Errorf("%w: --location-code must be a positive integer", domain.ErrValidation)
			}
			v := locationCode
			locPtr = &v
		}
		var langPtr *string
		if flags.Changed("language") {
			v := strings.TrimSpace(languageCode)
			if v == "" {
				return fmt.Errorf("%w: --language must not be empty", domain.ErrValidation)
			}
			langPtr = &v
		}

		var rawBytes []byte
		if hasFile {
			trimmedPath := strings.TrimSpace(filePath)
			if trimmedPath == "" {
				return fmt.Errorf("%w: --file path must not be empty", domain.ErrValidation)
			}
			f, openErr := os.Open(trimmedPath)
			if openErr != nil {
				return fmt.Errorf("read import file %s: %w", trimmedPath, openErr)
			}
			rawBytes, err = io.ReadAll(io.LimitReader(f, keywords.MaxCSVImportBytes+1))
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("read import file %s: %w", trimmedPath, err)
			}
		} else {
			rawBytes, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), keywords.MaxCSVImportBytes+1))
			if err != nil {
				return fmt.Errorf("read import input from stdin: %w", err)
			}
		}

		ctx := commandContext(cmd)
		callCtx, err := costFlags.Apply(ctx, cmd)
		if err != nil {
			return err
		}

		svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
		if err != nil {
			return err
		}
		defer svcs.Close()

		res, err := svcs.keywords.ImportKeywords(callCtx, keywords.ImportKeywordsInput{
			ProjectID:    projectID,
			RawCSV:       rawBytes,
			DefaultTag:   strings.TrimSpace(tagFlag),
			LocationCode: locPtr,
			LanguageCode: langPtr,
			FetchMetrics: fetchMetrics,
			EstimateOnly: costFlags.EstimateOnly,
			MaxCostUSD:   optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}
		if res.SavedKeywordIDs == nil {
			res.SavedKeywordIDs = []uuid.UUID{}
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		_, err = fmt.Fprintf(out, "Imported %d keywords (metrics_refreshed=%d)\n",
			res.ImportedCount, res.MetricsRefreshed)
		return err
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&filePath, "file", "", "Path to CSV or plain-text keyword list file")
	flags.BoolVar(&useStdin, "stdin", false, "Read CSV or plain-text keyword list from standard input")
	flags.StringVar(&tagFlag, "tag", "", "Optional default tag applied to all imported keywords")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO numeric country location_code (defaults to project market)")
	flags.StringVar(&languageCode, "language", "", "Language code (defaults to market language)")
	flags.BoolVar(&fetchMetrics, "fetch-metrics", false, "Fetch national metrics for imported keywords after saving")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func newKeywordsExportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		outPath     string
		includeBOM  bool
		searchFlag  string
		tagFlags    []string
		sortFlag    string
		orderFlag   string
	)

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export saved keywords in canonical 8-column RFC 4180 CSV format at zero cost",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}

			targetPath := strings.TrimSpace(outPath)
			if cmd.Flags().Changed("out") && targetPath == "" {
				return fmt.Errorf("%w: --out path must not be empty", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			var csvBuf bytes.Buffer
			exportedRows, err := svcs.keywords.ExportSavedKeywords(ctx, keywords.SavedKeywordListFilter{
				ProjectID: projectID,
				Search:    strings.TrimSpace(searchFlag),
				TagNames:  tagFlags,
				Sort:      strings.TrimSpace(sortFlag),
				Order:     strings.TrimSpace(orderFlag),
			}, &csvBuf, includeBOM)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if targetPath != "" {
				if err := os.WriteFile(targetPath, csvBuf.Bytes(), 0o600); err != nil {
					return fmt.Errorf("write export file %s: %w", targetPath, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, map[string]any{
						"exported_rows": exportedRows,
						"path":          targetPath,
					})
				}
				_, err = fmt.Fprintf(out, "Exported %d rows to %s\n", exportedRows, targetPath)
				return err
			}

			_, err = out.Write(csvBuf.Bytes())
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&outPath, "out", "", "Write exported CSV to file path instead of stdout")
	flags.BoolVar(&includeBOM, "bom", false, "Prepend UTF-8 BOM (0xEF 0xBB 0xBF) for spreadsheet compatibility")
	flags.StringVar(&searchFlag, "search", "", "Case-insensitive keyword substring filter")
	flags.StringArrayVar(&tagFlags, "tag", nil, "Filter by tag name (repeatable, matches any)")
	flags.StringVar(&sortFlag, "sort", "", "Sort column: created_at, keyword, search_volume, cpc, competition, keyword_difficulty, or fetched_at")
	flags.StringVar(&orderFlag, "order", "", "Sort order: asc or desc")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}
