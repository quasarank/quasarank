package cli

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/reports"
)

func newTemplateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "template",
		Short: "List, save and delete report templates",
	}
	cmd.AddCommand(
		newTemplateListCmd(deps, gf),
		newTemplateSaveCmd(deps, gf),
		newTemplateDeleteCmd(deps, gf),
	)
	return cmd
}

func newTemplateListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the built-in and project report templates",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			items, remaining, err := svcs.reporting.templates.List(ctx, projectID)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			if items == nil {
				items = []reports.ReportTemplate{}
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"templates": items, "remaining": remaining})
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "ID\tNAME\tBUILTIN\tDESCRIPTION\tUPDATED_AT")
			for _, tmpl := range items {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%t\t%s\t%s\n", tmpl.ID, firstPartyCell(tmpl.Name), tmpl.IsBuiltin, firstPartyCell(tmpl.Description), tmpl.UpdatedAt.UTC().Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&projectRef, "project", "", projectFlagUsage)
	return cmd
}

func newTemplateSaveCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, name, description string
		instructions, file, idRaw     string
		stdin                         bool
	)
	cmd := &cobra.Command{
		Use:   "save",
		Short: "Create or update a project report template (HTML starter from --file or --stdin)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			html, hasHTML, err := readHTMLInput(cmd, file, stdin, false)
			if err != nil {
				return err
			}
			in := reports.SaveTemplateInput{
				Name:        name,
				Description: description,
				CreatedBy:   reports.CreatedByUser,
			}
			if cmd.Flags().Changed("instructions") {
				in.Instructions = &instructions
			}
			if hasHTML {
				in.HTMLTemplate = &html
			}
			if idRaw != "" {
				id, err := parseUUIDArg(idRaw, "--id")
				if err != nil {
					return err
				}
				in.TemplateID = &id
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			in.ProjectID = projectID
			tmpl, created, err := svcs.reporting.templates.Save(ctx, in)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"template": tmpl, "created": created})
			}
			_, err = fmt.Fprintf(out, "Saved template %s (%s)\n", tmpl.ID, firstPartyCell(tmpl.Name))
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.StringVar(&name, "name", "", "Template name (unique per project, case-insensitive)")
	flags.StringVar(&description, "description", "", "Template description")
	flags.StringVar(&instructions, "instructions", "", "Optional instructions for the report writer")
	flags.StringVar(&file, "file", "", "Read the template HTML starter from this file")
	flags.BoolVar(&stdin, "stdin", false, "Read the template HTML starter from stdin")
	flags.StringVar(&idRaw, "id", "", "Update this project template UUID in place")
	return cmd
}

func newTemplateDeleteCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string
	cmd := &cobra.Command{
		Use:   "delete <template-id>",
		Short: "Delete a project report template (built-in templates cannot be deleted)",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			templateID, err := parseUUIDArg(args[0], "template id")
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			if err := svcs.reporting.templates.Delete(ctx, projectID, templateID); err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"deleted": true, "id": templateID})
			}
			_, err = fmt.Fprintf(out, "Deleted template %s\n", templateID)
			return err
		},
	}
	cmd.Flags().StringVar(&projectRef, "project", "", projectFlagUsage)
	return cmd
}
