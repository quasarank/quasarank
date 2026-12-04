package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// maxCLIHTMLInputBytes caps a report or template body read from --file or
	// --stdin. The services enforce the real caps (512,000 bytes for reports);
	// this bound only stops an unbounded read.
	maxCLIHTMLInputBytes = 1 << 20
	// reportExportFileMode keeps an exported report private to its owner.
	reportExportFileMode   = 0o600
	defaultReportListLimit = 20
)

func newReportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Save, list, export and share sandboxed HTML reports",
	}
	cmd.AddCommand(
		newReportListCmd(deps, gf),
		newReportSaveCmd(deps, gf),
		newReportGetCmd(deps, gf),
		newReportExportCmd(deps, gf),
		newReportDeleteCmd(deps, gf),
		newReportShareCmd(deps, gf),
	)
	return cmd
}

// readHTMLInput reads exactly one of --file or --stdin, bounded by
// maxCLIHTMLInputBytes. required reports whether one source must be given.
func readHTMLInput(cmd *cobra.Command, file string, stdin, required bool) (string, bool, error) {
	switch {
	case file != "" && stdin:
		return "", false, fmt.Errorf("%w: pass either --file or --stdin, not both", domain.ErrValidation)
	case file == "" && !stdin:
		if required {
			return "", false, fmt.Errorf("%w: pass the HTML with --file <path> or --stdin", domain.ErrValidation)
		}
		return "", false, nil
	}
	var src io.Reader = cmd.InOrStdin()
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return "", false, fmt.Errorf("%w: open --file: %v", domain.ErrValidation, err)
		}
		defer func() { _ = f.Close() }()
		src = f
	}
	raw, err := io.ReadAll(io.LimitReader(src, maxCLIHTMLInputBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("%w: read HTML: %v", domain.ErrValidation, err)
	}
	if len(raw) > maxCLIHTMLInputBytes {
		return "", false, fmt.Errorf("%w: HTML input exceeds %d bytes", domain.ErrValidation, maxCLIHTMLInputBytes)
	}
	return string(raw), true, nil
}

func newReportListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef    string
		limit, offset int
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List report metadata, most recently updated first",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			items, total, err := svcs.reporting.reports.List(ctx, projectID, limit, offset)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			if items == nil {
				items = []reports.ReportMetadata{}
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{
					"reports":     items,
					"total_count": total,
					"remaining":   max(reports.MaxReportsPerProject-total, 0),
				})
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "ID\tTITLE\tSIZE_BYTES\tSHARED\tUPDATED_AT")
			for _, r := range items {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%t\t%s\n", r.ID, firstPartyCell(r.Title), r.SizeBytes, r.Shared, r.UpdatedAt.UTC().Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.IntVar(&limit, "limit", defaultReportListLimit, "Reports per page (1-100)")
	flags.IntVar(&offset, "offset", 0, "Reports to skip")
	return cmd
}

func newReportSaveCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, title, description string
		file, idRaw, templateRaw       string
		stdin                          bool
	)
	cmd := &cobra.Command{
		Use:   "save",
		Short: "Save a self-contained HTML report (<= 512,000 bytes) from --file or --stdin",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			html, _, err := readHTMLInput(cmd, file, stdin, true)
			if err != nil {
				return err
			}
			in := reports.SaveReportInput{
				Title:       title,
				Description: description,
				HTML:        html,
				CreatedBy:   reports.CreatedByUser,
			}
			if idRaw != "" {
				id, err := parseUUIDArg(idRaw, "--id")
				if err != nil {
					return err
				}
				in.ReportID = &id
			}
			if templateRaw != "" {
				id, err := parseUUIDArg(templateRaw, "--template-id")
				if err != nil {
					return err
				}
				in.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: &id}
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			in.ProjectID = projectID
			meta, created, err := svcs.reporting.reports.Save(ctx, in)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"report": meta, "created": created})
			}
			_, err = fmt.Fprintf(out, "Saved report %s (%s, %d B)\n", meta.ID, firstPartyCell(meta.Title), meta.SizeBytes)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.StringVar(&title, "title", "", "Report title (unique per project, case-insensitive)")
	flags.StringVar(&description, "description", "", "Optional report description")
	flags.StringVar(&file, "file", "", "Read the report HTML from this file")
	flags.BoolVar(&stdin, "stdin", false, "Read the report HTML from stdin")
	flags.StringVar(&idRaw, "id", "", "Overwrite this report UUID in place")
	flags.StringVar(&templateRaw, "template-id", "", "Template UUID the report was built from")
	return cmd
}

func newReportGetCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef  string
		includeHTML bool
	)
	cmd := &cobra.Command{
		Use:   "get <report-id>",
		Short: "Show report metadata, optionally with the stored HTML",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			reportID, err := parseUUIDArg(args[0], "report id")
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			detail, err := svcs.reporting.reports.GetDetail(ctx, projectID, reportID, includeHTML)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			// share_url is the active decrypted link, present only when shared
			// (spec section 6.3, same shape as REST GET report).
			if isReportingJSON(svcs) {
				body := map[string]any{"report": detail.Report}
				if includeHTML && detail.HTML != nil {
					body["html"] = *detail.HTML
				}
				if u := reportShareURL(detail); u != "" {
					body["share_url"] = u
				}
				return writeIndentedJSON(out, body)
			}
			return writeReportDetailText(out, detail, includeHTML)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.BoolVar(&includeHTML, "include-html", false, "Also print the stored report HTML")
	return cmd
}

func writeReportDetailText(w io.Writer, d reports.ReportDetail, includeHTML bool) error {
	r := d.Report
	optional := func(s *string) string {
		if s == nil {
			return "-"
		}
		return firstPartyCell(*s)
	}
	templateID := "-"
	if r.TemplateID != nil {
		templateID = r.TemplateID.String()
	}
	shared := "no"
	if r.Shared {
		shared = "yes"
	}
	lines := []string{
		"id: " + r.ID.String(),
		"title: " + firstPartyCell(r.Title),
		"description: " + firstPartyCell(r.Description),
		"size_bytes: " + strconv.Itoa(r.SizeBytes),
		"skill: " + optional(r.Skill),
		"template_id: " + templateID,
		"created_by: " + string(r.CreatedBy),
		"shared: " + shared,
	}
	if u := reportShareURL(d); u != "" {
		lines = append(lines, "share_url: "+u)
	}
	lines = append(lines,
		"created_at: "+r.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at: "+r.UpdatedAt.UTC().Format(time.RFC3339),
	)
	for _, l := range lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	if includeHTML && d.HTML != nil {
		if _, err := fmt.Fprintf(w, "\n%s\n", *d.HTML); err != nil {
			return err
		}
	}
	return nil
}

// reportShareURL is the active local share URL (/r/share/<token>), or "" when
// the report is not shared.
func reportShareURL(d reports.ReportDetail) string {
	if d.ShareToken == nil {
		return ""
	}
	return reports.ShareResult{ShareToken: *d.ShareToken}.ShareURL()
}

// writeReportExport writes html to path with mode 0600. The mode passed to
// open applies only on create, so an existing regular file is narrowed to 0600
// through the open handle before any report bytes are written. Nothing is
// ever chmodded by path: a directory --output is refused before the open and
// keeps its mode, and a non-regular file is refused without a chmod.
func writeReportExport(path, html string) (err error) {
	if fi, statErr := os.Stat(path); statErr == nil && fi.IsDir() {
		return fmt.Errorf("%w: --output %s is a directory; pass a file path", domain.ErrValidation, path)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, reportExportFileMode)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: --output %s is not a regular file", domain.ErrValidation, path)
	}
	if err := f.Chmod(reportExportFileMode); err != nil {
		return err
	}
	_, err = io.WriteString(f, html)
	return err
}

func newReportExportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, output string
		printMode          bool
	)
	cmd := &cobra.Command{
		Use:   "export-html <report-id>",
		Short: "Write the stored report HTML to --output or stdout (the recommended way to share externally)",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			reportID, err := parseUUIDArg(args[0], "report id")
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			detail, err := svcs.reporting.reports.GetDetail(ctx, projectID, reportID, true)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			html := ""
			if detail.HTML != nil {
				html = *detail.HTML
			}
			if printMode {
				html = reports.InjectPrintScript(html)
			}
			if output == "" {
				_, err := io.WriteString(cmd.OutOrStdout(), html)
				return err
			}
			if err := writeReportExport(output, html); err != nil {
				return fmt.Errorf("write --output: %w", err)
			}
			if isReportingJSON(svcs) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]any{"id": reportID, "bytes": len(html), "output": output})
			}
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "Exported %d B to %s\n", len(html), output)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.StringVar(&output, "output", "", "Write the HTML to this file instead of stdout")
	flags.BoolVar(&printMode, "print", false, "Append the print script so the file opens the print dialog")
	return cmd
}

func newReportDeleteCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string
	cmd := &cobra.Command{
		Use:   "delete <report-id>",
		Short: "Delete a report",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			reportID, err := parseUUIDArg(args[0], "report id")
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			if err := svcs.reporting.reports.Delete(ctx, projectID, reportID); err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{"deleted": true, "id": reportID})
			}
			_, err = fmt.Fprintf(out, "Deleted report %s\n", reportID)
			return err
		},
	}
	cmd.Flags().StringVar(&projectRef, "project", "", projectFlagUsage)
	return cmd
}

func newReportShareCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef     string
		revoke, rotate bool
	)
	cmd := &cobra.Command{
		Use:   "share <report-id>",
		Short: "Show, rotate (--rotate) or revoke (--revoke) the local /r/share link",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if revoke && rotate {
				return fmt.Errorf("%w: pass either --revoke or --rotate, not both", domain.ErrValidation)
			}
			reportID, err := parseUUIDArg(args[0], "report id")
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			out := cmd.OutOrStdout()
			if revoke {
				meta, err := svcs.reporting.reports.UnshareReport(ctx, projectID, reportID)
				if err != nil {
					return reportingCLIError(svcs, err)
				}
				if isReportingJSON(svcs) {
					return writeIndentedJSON(out, map[string]any{"report": meta, "revoked": true})
				}
				_, err = fmt.Fprintf(out, "Revoked share link for %s\n", reportID)
				return err
			}
			res, err := svcs.reporting.reports.ShareReport(ctx, projectID, reportID, rotate)
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, map[string]any{
					"report":         res.Report,
					"share_token":    res.ShareToken,
					"share_url":      res.ShareURL(),
					"already_shared": res.AlreadyShared,
				})
			}
			_, err = fmt.Fprintf(out, "Local share URL: %s (use 'quasarank report export-html' for external sharing)\n", res.ShareURL())
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.BoolVar(&revoke, "revoke", false, "Revoke the share link")
	flags.BoolVar(&rotate, "rotate", false, "Replace the share link; the old link stops working")
	return cmd
}
