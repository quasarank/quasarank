package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const maxContextPatchBytes int64 = 1 << 20 // 1 MiB

func newContextCmd(_ Deps, gf *globalFlags) *cobra.Command {
	ctxCmd := &cobra.Command{
		Use:   "context",
		Short: "Read and update project shared memory",
	}

	ctxCmd.AddCommand(
		newContextGetCmd(gf),
		newContextUpdateCmd(gf),
	)
	return ctxCmd
}

func newContextGetCmd(gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		markdown    bool
	)

	cmd := &cobra.Command{
		Use:   "get",
		Short: "Fetch structured project context or canonical Markdown digest",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			ctxVal, err := svcs.projCtx.GetContext(ctx, projectID)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				type respPayload struct {
					Context  projctx.ProjectContext `json:"context"`
					Markdown *string                `json:"markdown,omitempty"`
				}
				resp := respPayload{Context: ctxVal}
				if markdown {
					md := projctx.RenderMarkdownDigest(ctxVal)
					resp.Markdown = &md
				}
				return writeIndentedJSON(out, resp)
			}

			_, err = fmt.Fprintln(out, projctx.RenderMarkdownDigest(ctxVal))
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.BoolVar(&markdown, "markdown", false, "Include rendered Markdown digest in JSON output")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func newContextUpdateCmd(gf *globalFlags) *cobra.Command {
	var (
		projectFlag   string
		filePath      string
		useStdin      bool
		sectionKey    string
		sectionText   string
		brandName     string
		addCompetitor string
		appendLog     string
	)

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Apply an atomic context update batch with author=cli",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			projectID, err := parseUUIDArg(projectFlag, "project")
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			hasFile := flags.Changed("file")
			hasStdin := useStdin
			hasSection := flags.Changed("section")
			hasContent := flags.Changed("content")
			hasBrand := flags.Changed("brand-name")
			hasComp := flags.Changed("add-competitor")
			hasLog := flags.Changed("append-log")

			if hasContent && !hasSection {
				return fmt.Errorf("%w: --content can only be used together with --section", domain.ErrValidation)
			}
			if hasSection && !hasContent {
				return fmt.Errorf("%w: --section requires --content", domain.ErrValidation)
			}

			modeCount := 0
			for _, active := range []bool{hasFile, hasStdin, hasSection, hasBrand, hasComp, hasLog} {
				if active {
					modeCount++
				}
			}
			if modeCount == 0 {
				return fmt.Errorf("%w: specify one update mode: --file, --stdin, --section/--content, --brand-name, --add-competitor, or --append-log", domain.ErrValidation)
			}
			if modeCount > 1 {
				return fmt.Errorf("%w: update flags are mutually exclusive: specify only one of --file, --stdin, --section/--content, --brand-name, --add-competitor, or --append-log", domain.ErrValidation)
			}

			var ops []projctx.PatchOp
			switch {
			case hasFile:
				trimmedPath := strings.TrimSpace(filePath)
				if trimmedPath == "" {
					return fmt.Errorf("%w: --file path must not be empty", domain.ErrValidation)
				}
				f, openErr := os.Open(trimmedPath)
				if openErr != nil {
					return fmt.Errorf("read patch file %s: %w", trimmedPath, openErr)
				}
				defer f.Close()
				ops, err = decodeContextPatchStream(f)
				if err != nil {
					return err
				}

			case hasStdin:
				ops, err = decodeContextPatchStream(cmd.InOrStdin())
				if err != nil {
					return err
				}

			case hasSection:
				sec := sectionKey
				content := sectionText
				ops = []projctx.PatchOp{{
					Op:      projctx.OpSetSection,
					Section: &sec,
					Content: &content,
				}}

			case hasBrand:
				bn := brandName
				ops = []projctx.PatchOp{{
					Op:        projctx.OpSetBrandName,
					BrandName: &bn,
				}}

			case hasComp:
				ops = []projctx.PatchOp{{
					Op: projctx.OpAddCompetitors,
					Competitors: []projctx.CompetitorInput{{
						Domain: addCompetitor,
					}},
				}}

			case hasLog:
				summary := appendLog
				ops = []projctx.PatchOp{{
					Op:      projctx.OpAppendResearchLog,
					Summary: &summary,
				}}
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			ctxVal, err := svcs.projCtx.Update(ctx, projectID, ops, projctx.AuthorCLI)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"context": ctxVal,
				})
			}

			totalSections := len(ctxVal.Sections) + len(ctxVal.CustomSections)
			_, err = fmt.Fprintf(out,
				"Updated context for project %s (sections=%d competitors=%d key_pages=%d log=%d)\n",
				projectID.String(),
				totalSections,
				len(ctxVal.Competitors),
				len(ctxVal.KeyPages),
				len(ctxVal.ResearchLog),
			)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.StringVar(&filePath, "file", "", `Path to JSON patch file containing {"updates":[...]}`)
	flags.BoolVar(&useStdin, "stdin", false, `Read JSON patch {"updates":[...]} from standard input`)
	flags.StringVar(&sectionKey, "section", "", "Canonical section key to update (paired with --content)")
	flags.StringVar(&sectionText, "content", "", "Prose content for --section (empty clears section)")
	flags.StringVar(&brandName, "brand-name", "", "Set project brand name")
	flags.StringVar(&addCompetitor, "add-competitor", "", "Add competitor domain")
	flags.StringVar(&appendLog, "append-log", "", "Append one research log entry")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func decodeContextPatchStream(r io.Reader) ([]projctx.PatchOp, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxContextPatchBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read context patch input: %w", err)
	}
	if int64(len(data)) > maxContextPatchBytes {
		return nil, fmt.Errorf("%w: context patch input exceeds %d bytes", domain.ErrValidation, maxContextPatchBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: context patch input is empty", domain.ErrValidation)
	}

	var body struct {
		Updates []projctx.PatchOp `json:"updates"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		if errors.Is(err, domain.ErrValidation) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: invalid patch JSON: %v", domain.ErrValidation, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: unexpected trailing JSON in patch input", domain.ErrValidation)
	}
	if len(body.Updates) == 0 {
		return nil, fmt.Errorf("%w: patch JSON must contain a non-empty updates array", domain.ErrValidation)
	}
	return body.Updates, nil
}
