package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	serpExitCodeProcessing      = 5
	serpProcessingCLIErrorText  = "SERP_PROCESSING: retry with identical parameters to collect at zero cost"
	serpProcessingDefaultNotice = "Retry with identical parameters to collect at zero cost."
)

func newSerpCmd(deps Deps, gf *globalFlags) *cobra.Command {
	serpCmd := &cobra.Command{
		Use:   "serp",
		Short: "Inspect Google SERP results using 3-read Reciprocal Rank Fusion",
	}

	serpCmd.AddCommand(
		newSerpCheckCmd(deps, gf),
	)
	return serpCmd
}

func newSerpCheckCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag     string
		locationCode    int
		languageCode    string
		locationName    string
		depthFlag       int
		deviceFlag      string
		finalURLs       bool
		includeFeatures bool
	)

	cmd := &cobra.Command{
		Use:   "check <keyword>",
		Short: "Run a 3-read SERP RRF check with two-stage receipt caching",
		Args:  validationArgs(cobra.ExactArgs(1)),
	}
	costFlags := AddCostControlFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		projectID, err := parseUUIDArg(projectFlag, "project")
		if err != nil {
			return err
		}
		keyword := strings.TrimSpace(args[0])
		if keyword == "" {
			return fmt.Errorf("%w: keyword must not be empty", domain.ErrValidation)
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

		res, err := svcs.keywords.CheckSERP(callCtx, keywords.CheckSERPInput{
			ProjectID:       projectID,
			Keyword:         keyword,
			LocationCode:    locPtr,
			LanguageCode:    langPtr,
			LocationName:    strings.TrimSpace(locationName),
			Depth:           depthFlag,
			Device:          strings.TrimSpace(deviceFlag),
			FinalURLs:       finalURLs,
			IncludeFeatures: includeFeatures,
			EstimateOnly:    costFlags.EstimateOnly,
			MaxCostUSD:      optionalMaxCostUSD(cmd, costFlags),
		})
		if err != nil {
			return handlePaidCLIError(cmd, svcs.cfg, err)
		}

		if res.Items == nil {
			res.Items = []keywords.MergedSerpItem{}
		}
		if res.OrganicItems == nil {
			res.OrganicItems = []keywords.SerpResultItem{}
		}

		out := cmd.OutOrStdout()
		if res.Status == "processing" {
			if res.Code == "" {
				res.Code = "SERP_PROCESSING"
			}
			if res.Message == "" {
				res.Message = serpProcessingDefaultNotice
			}
			if svcs.cfg.Format == config.FormatJSON {
				if err := writeIndentedJSON(out, res); err != nil {
					return err
				}
			} else {
				if err := writeSerpProcessingText(out, res); err != nil {
					return err
				}
			}
			return cliExitError{
				code: serpExitCodeProcessing,
				err:  errors.New(serpProcessingCLIErrorText),
			}
		}

		if svcs.cfg.Format == config.FormatJSON {
			return writeIndentedJSON(out, res)
		}
		return writeSerpCompletedText(out, res, includeFeatures)
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Project UUID (required)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO numeric country location_code (defaults to project market)")
	flags.StringVar(&languageCode, "language", "", "Language code (defaults to market language)")
	flags.StringVar(&locationName, "location-name", "", "Sub-country city/county location_name")
	flags.IntVar(&depthFlag, "depth", keywords.SERPAnalysisDepth, "SERP result depth: 10 or 100")
	flags.StringVar(&deviceFlag, "device", "desktop", "Device type: desktop or mobile")
	flags.BoolVar(&finalURLs, "final-urls", false, "Use standard queue to resolve final unwrapped landing URLs (exits 5 while processing)")
	flags.BoolVar(&includeFeatures, "include-features", false, "Include non-organic SERP features alongside organic rankings")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func writeSerpProcessingText(w io.Writer, res keywords.CheckSERPResult) error {
	tw := newTabWriter(w)
	rows := [][2]string{
		{"STATUS", res.Status},
		{"CODE", res.Code},
		{"KEYWORD", displayOrDash(res.RequestedKeyword)},
		{"DEPTH", strconv.Itoa(res.Depth)},
		{"MESSAGE", displayOrDash(res.Message)},
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeSerpCompletedText(w io.Writer, res keywords.CheckSERPResult, includeFeatures bool) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "RANK\tSEEN_IN\tDOMAIN\tTITLE\tURL"); err != nil {
		return err
	}
	for _, item := range res.OrganicItems {
		if _, err := fmt.Fprintf(tw, "%d\t%d/%d\t%s\t%s\t%s\n",
			item.Rank,
			item.SeenIn,
			keywords.SERPReadsPerQuery,
			formatStrPtrDash(item.Domain),
			displayOrDash(formatSingleLine(item.Title)),
			displayOrDash(item.URL),
		); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if includeFeatures {
		features := make([]keywords.MergedSerpItem, 0)
		for _, item := range res.Items {
			if item.Type != "organic" {
				features = append(features, item)
			}
		}
		if len(features) > 0 {
			if _, err := fmt.Fprintln(w, "\nFEATURES"); err != nil {
				return err
			}
			ftw := newTabWriter(w)
			if _, err := fmt.Fprintln(ftw, "TYPE\tSEEN_IN\tDOMAIN\tTITLE\tURL"); err != nil {
				return err
			}
			for _, f := range features {
				if _, err := fmt.Fprintf(ftw, "%s\t%d/%d\t%s\t%s\t%s\n",
					f.Type,
					f.SeenIn,
					keywords.SERPReadsPerQuery,
					formatStrPtrDash(f.Domain),
					displayOrDash(formatSingleLine(f.Title)),
					displayOrDash(f.URL),
				); err != nil {
					return err
				}
			}
			if err := ftw.Flush(); err != nil {
				return err
			}
		}
	}

	reasonPart := ""
	if res.Reason != "" {
		reasonPart = fmt.Sprintf(" reason=%s", res.Reason)
	}
	_, err := fmt.Fprintf(w, "\nstatus=%s keyword=%q depth=%d organic=%d cache_hit=%t%s\n",
		res.Status, res.RequestedKeyword, res.Depth, len(res.OrganicItems), res.CacheHit, reasonPart)
	return err
}
