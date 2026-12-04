package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/domain"
)

func newEmbedCmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "embed",
		Short: "Create, list and revoke read-only /e widget embeds",
	}
	cmd.AddCommand(
		newEmbedCreateCmd(deps, gf),
		newEmbedListCmd(deps, gf),
		newEmbedRevokeCmd(deps, gf),
	)
	return cmd
}

// parseEmbedConfig decodes --config as one JSON object; blank means none.
func parseEmbedConfig(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil || cfg == nil {
		return nil, fmt.Errorf("%w: --config must be one JSON object", domain.ErrValidation)
	}
	return cfg, nil
}

func newEmbedCreateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef, widgetType, title, configRaw string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a read-only embed and print its one-time /e/<token> URL",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			w, err := embeds.ParseWidgetType(widgetType)
			if err != nil {
				return err
			}
			cfg, err := parseEmbedConfig(configRaw)
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			res, err := svcs.reporting.embeds.Create(ctx, embeds.CreateInput{ProjectID: projectID, WidgetType: w, Title: title, Config: cfg})
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, res)
			}
			_, err = fmt.Fprintf(out, "Created embed %s (%s) -> %s\n", res.Embed.ID, res.Embed.WidgetType, res.EmbedURL)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.StringVar(&widgetType, "widget-type", "", "Widget: serp_results, search_console_performance or rank_overview")
	flags.StringVar(&title, "title", "", "Embed title")
	flags.StringVar(&configRaw, "config", "", "Optional widget config as a JSON object")
	return cmd
}

func newEmbedListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef     string
		includeRevoked bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the project's embeds (tokens are never shown)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			views, err := svcs.reporting.embeds.List(ctx, projectID, includeRevoked)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			if views == nil {
				views = []embeds.EmbedView{}
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"embeds": views})
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "ID\tTITLE\tWIDGET_TYPE\tSTATUS\tCREATED_AT")
			for _, v := range views {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", v.ID, firstPartyCell(v.Title), v.WidgetType, v.Status, v.CreatedAt.UTC().Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.BoolVar(&includeRevoked, "include-revoked", false, "Also list revoked embeds")
	return cmd
}

func newEmbedRevokeCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string
	cmd := &cobra.Command{
		Use:   "revoke <embed-id>",
		Short: "Revoke an embed; its /e/<token> link answers 404 immediately",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			embedID, err := parseUUIDArg(args[0], "embed id")
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			view, err := svcs.reporting.embeds.Revoke(ctx, projectID, embedID)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"embed": view, "revoked": true})
			}
			_, err = fmt.Fprintf(out, "Revoked embed %s\n", embedID)
			return err
		},
	}
	cmd.Flags().StringVar(&projectRef, "project", "", projectFlagUsage)
	return cmd
}
