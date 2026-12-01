package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

func newProjectCmd(deps Deps, gf *globalFlags) *cobra.Command {
	projectCmd := &cobra.Command{
		Use:   "project",
		Short: "Manage local workspace projects",
	}

	projectCmd.AddCommand(
		newProjectListCmd(gf),
		newProjectCreateCmd(gf),
		newProjectUpdateCmd(gf),
		newProjectDeleteCmd(gf),
		newProjectResearchWebsiteCmd(deps, gf),
	)
	return projectCmd
}

func newProjectListCmd(gf *globalFlags) *cobra.Command {
	var includeArchived bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List workspace projects ordered newest first",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			list, err := svcs.projects.List(ctx, includeArchived, false)
			if err != nil {
				return err
			}
			if list == nil {
				list = []projects.Project{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"projects": list,
				})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "ID\tNAME\tDOMAIN\tMARKET\tSTATUS\tCREATED_AT"); err != nil {
				return err
			}
			for _, p := range list {
				dom := "-"
				if p.Domain != nil && *p.Domain != "" {
					dom = *p.Domain
				}
				status := "active"
				if p.ArchivedAt != nil {
					status = "archived"
				}
				market := fmt.Sprintf("%s/%s", p.DefaultCountry, p.DefaultLanguage)
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					p.ID.String(),
					p.Name,
					dom,
					market,
					status,
					p.CreatedAt.UTC().Format(time.RFC3339),
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	cmd.Flags().BoolVar(&includeArchived, "include-archived", false, "Include soft-archived projects")
	return cmd
}

func newProjectCreateCmd(gf *globalFlags) *cobra.Command {
	var (
		name         string
		brandName    string
		domainFlag   string
		country      string
		locationCode int
		language     string
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new workspace project",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			in := projects.CreateProjectInput{
				Name: name,
			}
			flags := cmd.Flags()
			if flags.Changed("brand-name") {
				v := brandName
				in.BrandName = &v
			}
			if flags.Changed("domain") {
				v := domainFlag
				in.Domain = &v
			}
			if flags.Changed("country") {
				v := country
				in.DefaultCountry = &v
			}
			if flags.Changed("location-code") {
				v := locationCode
				in.LocationCode = &v
			}
			if flags.Changed("language") {
				v := language
				in.DefaultLanguage = &v
			}

			proj, err := svcs.projects.Create(ctx, in)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"project": proj,
				})
			}

			dom := "-"
			if proj.Domain != nil && *proj.Domain != "" {
				dom = *proj.Domain
			}
			_, err = fmt.Fprintf(out, "Created project %s (%s, domain=%s, market=%s/%s)\n",
				proj.ID.String(),
				proj.Name,
				dom,
				proj.DefaultCountry,
				proj.DefaultLanguage,
			)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&name, "name", "", "Project name (required)")
	flags.StringVar(&brandName, "brand-name", "", "Optional display brand name")
	flags.StringVar(&domainFlag, "domain", "", "Primary domain (e.g. example.com)")
	flags.StringVar(&country, "country", "", "Default ISO 3166-1 alpha-2 country code (e.g. US, GB)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO numeric location_code")
	flags.StringVar(&language, "language", "", "Default language code (e.g. en)")
	_ = cmd.MarkFlagRequired("name")

	return cmd
}

func newProjectUpdateCmd(gf *globalFlags) *cobra.Command {
	var (
		name           string
		brandName      string
		clearBrandName bool
		domainFlag     string
		clearDomain    bool
		country        string
		locationCode   int
		language       string
	)

	cmd := &cobra.Command{
		Use:   "update <project-id>",
		Short: "Update fields on an active project",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, err := parseUUIDArg(args[0], "project-id")
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			if flags.Changed("brand-name") && clearBrandName {
				return fmt.Errorf("%w: --brand-name and --clear-brand-name cannot both be set", domain.ErrValidation)
			}
			if flags.Changed("domain") && clearDomain {
				return fmt.Errorf("%w: --domain and --clear-domain cannot both be set", domain.ErrValidation)
			}

			var patch projects.ProjectUpdate
			if flags.Changed("name") {
				v := name
				patch.Name = &v
			}
			if clearBrandName {
				patch.BrandName = projects.OptionalStringNull()
			} else if flags.Changed("brand-name") {
				patch.BrandName = projects.OptionalStringValue(brandName)
			}
			if clearDomain {
				patch.Domain = projects.OptionalStringNull()
			} else if flags.Changed("domain") {
				patch.Domain = projects.OptionalStringValue(domainFlag)
			}
			if flags.Changed("country") {
				v := country
				patch.DefaultCountry = &v
			}
			if flags.Changed("location-code") {
				v := locationCode
				patch.LocationCode = &v
			}
			if flags.Changed("language") {
				v := language
				patch.DefaultLanguage = &v
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			proj, err := svcs.projects.Update(ctx, projectID, patch)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"project": proj,
				})
			}

			_, err = fmt.Fprintf(out, "Updated project %s (%s)\n", proj.ID.String(), proj.Name)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&name, "name", "", "Updated project name")
	flags.StringVar(&brandName, "brand-name", "", "Updated brand name")
	flags.BoolVar(&clearBrandName, "clear-brand-name", false, "Clear project brand name")
	flags.StringVar(&domainFlag, "domain", "", "Updated primary domain")
	flags.BoolVar(&clearDomain, "clear-domain", false, "Clear project domain")
	flags.StringVar(&country, "country", "", "Updated ISO 3166-1 alpha-2 country code")
	flags.IntVar(&locationCode, "location-code", 0, "Updated DataForSEO numeric location_code")
	flags.StringVar(&language, "language", "", "Updated language code")

	return cmd
}

func newProjectDeleteCmd(gf *globalFlags) *cobra.Command {
	var (
		archive bool
		force   bool
	)

	cmd := &cobra.Command{
		Use:   "delete <project-id>",
		Short: "Permanently delete or soft-archive a project",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, err := parseUUIDArg(args[0], "project-id")
			if err != nil {
				return err
			}
			if archive && force {
				return fmt.Errorf("%w: --force cannot be combined with --archive", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			out := cmd.OutOrStdout()
			if archive {
				if _, err := svcs.projects.Archive(ctx, projectID); err != nil {
					return err
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, map[string]any{
						"deleted":  false,
						"archived": true,
						"id":       projectID.String(),
					})
				}
				_, err = fmt.Fprintf(out, "Archived project %s\n", projectID.String())
				return err
			}

			if err := svcs.projects.Delete(ctx, projectID, force); err != nil {
				return err
			}
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"deleted":  true,
					"archived": false,
					"id":       projectID.String(),
				})
			}
			_, err = fmt.Fprintf(out, "Deleted project %s\n", projectID.String())
			return err
		},
	}

	flags := cmd.Flags()
	flags.BoolVar(&archive, "archive", false, "Soft-archive the project instead of permanent deletion")
	flags.BoolVar(&force, "force", false, "Force permanent deletion even if this is the last active project")

	return cmd
}

func newProjectResearchWebsiteCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		saveFlag    bool
	)

	cmd := &cobra.Command{
		Use:   "research-website <website>",
		Short: "Draft brand identity, overview, verified competitors, topics, and keywords from a website",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		website := strings.TrimSpace(args[0])
		if website == "" {
			return fmt.Errorf("%w: website must not be empty", domain.ErrValidation)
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

		res, err := svcs.website.Research(callCtx, projectID, website, projctx.ResearchWebsiteOptions{
			EstimateOnly: costFlags.EstimateOnly,
			MaxCostUSD:   optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}

		if res.Competitors == nil {
			res.Competitors = []projctx.VerifiedCompetitorDraft{}
		}
		if res.SuggestedTopics == nil {
			res.SuggestedTopics = []projctx.SuggestedTopicDraft{}
		}
		for i := range res.SuggestedTopics {
			if res.SuggestedTopics[i].Prompts == nil {
				res.SuggestedTopics[i].Prompts = []string{}
			}
		}
		if res.SuggestedKeywords == nil {
			res.SuggestedKeywords = []string{}
		}

		if saveFlag {
			if _, err := svcs.website.Save(ctx, projctx.SaveWebsiteSetupInput{
				ProjectID:         projectID,
				Name:              res.Name,
				Domain:            res.Domain,
				Overview:          res.Overview,
				Competitors:       res.Competitors,
				SuggestedTopics:   res.SuggestedTopics,
				SuggestedKeywords: res.SuggestedKeywords,
			}, projctx.AuthorCLI, projctx.SaveWebsiteSetupOptions{
				RunSeededTracking: false,
			}); err != nil {
				return sanitizeExternalCLIError(svcs.cfg, err)
			}
		}

		out := cmd.OutOrStdout()
		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeWebsiteResearchText(out, res, saveFlag)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.BoolVar(&saveFlag, "save", false, "Persist drafted brand, overview, verified competitors, topics, and keywords to the project")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func writeWebsiteResearchText(w io.Writer, res projctx.WebsiteResearchResult, saved bool) error {
	tw := newTabWriter(w)
	compSummary := "none"
	if len(res.Competitors) > 0 {
		parts := make([]string, 0, len(res.Competitors))
		for _, c := range res.Competitors {
			entry := c.Domain
			if c.Name != "" && !strings.EqualFold(c.Name, c.Domain) {
				entry = fmt.Sprintf("%s (%s)", c.Name, c.Domain)
			}
			parts = append(parts, entry)
		}
		compSummary = strings.Join(parts, ", ")
	} else if res.PreserveCompetitors {
		compSummary = "(preserved existing competitors)"
	}

	topicSummary := "none"
	if len(res.SuggestedTopics) > 0 {
		parts := make([]string, 0, len(res.SuggestedTopics))
		for _, t := range res.SuggestedTopics {
			parts = append(parts, fmt.Sprintf("%s (%d prompts)", t.Name, len(t.Prompts)))
		}
		topicSummary = strings.Join(parts, ", ")
	}

	kwSummary := "none"
	if len(res.SuggestedKeywords) > 0 {
		kwSummary = strings.Join(res.SuggestedKeywords, ", ")
	}

	rows := [][2]string{
		{"NAME", displayOrDash(formatSingleLine(res.Name))},
		{"DOMAIN", displayOrDash(res.Domain)},
		{"OVERVIEW", displayOrDash(formatSingleLine(res.Overview))},
		{"VERIFIED_COMPETITORS", compSummary},
		{"TOPICS", topicSummary},
		{"KEYWORDS", kwSummary},
	}
	if saved {
		rows = append(rows, [2]string{"SAVED", "true"})
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}
