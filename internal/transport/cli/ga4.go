package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// GA4 text cells (Spec 20 5.3). A restricted metric (JSON null) prints as
// ga4Restricted, never 0; ga4Absent (an em dash) is kept for a value that is
// absent or not applicable, such as a missing comparison side or a null
// percent change.
const (
	ga4Restricted = "restricted"
	ga4Absent     = "—"
)

func newGA4Cmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ga4",
		Short: "Read Google Analytics 4 properties, read-only organic analytics reports, and GSC x GA4 opportunities",
	}
	cmd.AddCommand(
		newGA4PropertiesCmd(deps, gf),
		newGA4ReportCmd(deps, gf),
		newOpportunitiesCmd(deps, gf),
	)
	return cmd
}

func newGA4PropertiesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		bindFlag    string
		refresh     bool
	)
	cmd := &cobra.Command{
		Use:   "properties",
		Short: "List the connected account's GA4 properties, or bind one with --bind",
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
				bound, err := svcs.ga4.BindProperty(ctx, projectID, bindFlag)
				if err != nil {
					return err
				}
				if jsonOut {
					return writeIndentedJSON(out, bound)
				}
				_, err = fmt.Fprintf(out, "Bound GA4 property %s (%s, time_zone=%s, currency=%s)\n",
					firstPartyCell(bound.PropertyID), firstPartyCell(bound.PropertyDisplayName),
					firstPartyCell(bound.PropertyTimeZone), firstPartyCell(bound.PropertyCurrencyCode))
				return err
			}

			res, err := svcs.ga4.ListProperties(ctx, projectID, refresh)
			if err != nil {
				return err
			}
			if jsonOut {
				return writeIndentedJSON(out, res)
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "PROPERTY_ID\tDISPLAY_NAME\tACCOUNT\tSELECTED")
			for _, p := range res.Properties {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%v\n", firstPartyCell(p.PropertyID), firstPartyCell(p.DisplayName),
					firstPartyCell(p.AccountDisplayName), p.IsSelected)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if len(res.Properties) == 0 {
				_, err = fmt.Fprintln(out, "No GA4 properties are visible to the connected account.")
			}
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&bindFlag, "bind", "", "Bind this property (properties/<numeric id>) after checking the account can see it")
	flags.BoolVar(&refresh, "refresh", false, "Bypass the cached property list")
	return cmd
}

func newGA4ReportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag     string
		kindFlag        string
		startFlag       string
		endFlag         string
		channelFlag     string
		breakdownFlag   string
		trendFlag       string
		includeDate     bool
		comparePrevious bool
		limit           int
		offset          int
		refresh         bool
	)
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Run one read-only GA4 report for the bound property",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			// The service owns the kind allowlist and the per-kind parameter
			// matrix (channel locks, limit/offset, breakdowns), and rejects an
			// invalid request before any lookup or vendor call.
			req := ga4.ReportRequest{
				Kind:                  strings.TrimSpace(kindFlag),
				StartDate:             strings.TrimSpace(startFlag),
				EndDate:               strings.TrimSpace(endFlag),
				Channel:               strings.TrimSpace(channelFlag),
				Breakdown:             strings.TrimSpace(breakdownFlag),
				Trend:                 strings.TrimSpace(trendFlag),
				IncludeDate:           includeDate,
				ComparePreviousPeriod: comparePrevious,
				Refresh:               refresh,
			}
			// limit and offset reach the service only when set, because
			// organic_overview and measurement_health reject them.
			if cmd.Flags().Changed("limit") {
				req.Limit = &limit
			}
			if cmd.Flags().Changed("offset") {
				req.Offset = &offset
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
			res, err := svcs.ga4.RunReport(ctx, projectID, req)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeGA4ReportText(out, res)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&kindFlag, "kind", "", "Report kind (required): "+strings.Join(ga4.ReportKinds(), ", "))
	flags.StringVar(&startFlag, "start", "", "Start date YYYY-MM-DD in the property time zone (requires --end; default the last 28 complete days)")
	flags.StringVar(&endFlag, "end", "", "End date YYYY-MM-DD (requires --start; clamped to the last complete day)")
	flags.StringVar(&channelFlag, "channel", "", "Channel: organic_search or all (locked on some kinds)")
	flags.StringVar(&breakdownFlag, "breakdown", "", "Breakdown for key_events, traffic_acquisition, or audience")
	flags.StringVar(&trendFlag, "trend", "", "organic_overview trend granularity: daily or weekly")
	flags.BoolVar(&includeDate, "include-date", false, "Add the date dimension (page_performance only)")
	flags.BoolVar(&comparePrevious, "compare-previous", false, "Compare with the previous period of equal length")
	flags.IntVar(&limit, "limit", ga4.DefaultLimit, fmt.Sprintf("Rows per page (1-%d; paged kinds only)", ga4.MaxLimit))
	flags.IntVar(&offset, "offset", 0, "Zero-based row offset (paged kinds only)")
	flags.BoolVar(&refresh, "refresh", false, "Bypass the cached report")
	return cmd
}

// writeGA4ReportText prints the one report a RunReport result holds.
func writeGA4ReportText(w io.Writer, res ga4.ReportResult) error {
	switch {
	case res.Tabular != nil:
		return writeGA4TabularText(w, *res.Tabular)
	case res.Overview != nil:
		return writeGA4OverviewText(w, *res.Overview)
	case res.Health != nil:
		return writeGA4HealthText(w, *res.Health)
	default:
		return errors.New("ga4: the report result holds no report")
	}
}

func writeGA4TabularText(w io.Writer, rep ga4.TabularReport) error {
	header := fmt.Sprintf("kind: %s  window: %s..%s  channel: %s", rep.Kind, rep.Request.StartDate, rep.Request.EndDate, rep.Request.Channel)
	if rep.Request.Breakdown != "" {
		header += "  breakdown: " + rep.Request.Breakdown
	}
	if _, err := fmt.Fprintf(w, "%s  rows: %d of %d\n", header, rep.RowCount, rep.TotalRowCount); err != nil {
		return err
	}

	dimSets := make([]map[string]string, len(rep.Rows))
	metricSets := make([]map[string]*float64, len(rep.Rows))
	for i, row := range rep.Rows {
		dimSets[i], metricSets[i] = row.Dimensions, row.Metrics
	}
	dims, metrics := ga4KeyUnion(dimSets...), ga4KeyUnion(metricSets...)
	if len(rep.Rows) == 0 {
		if _, err := fmt.Fprintln(w, "No rows."); err != nil {
			return err
		}
	} else {
		tw := newTabWriter(w)
		_, _ = fmt.Fprintln(tw, strings.Join(append(slices.Clone(dims), metrics...), "\t"))
		for _, row := range rep.Rows {
			cells := make([]string, 0, len(dims)+len(metrics))
			for _, d := range dims {
				cells = append(cells, ga4DimensionCell(row.Dimensions, d))
			}
			for _, m := range metrics {
				cells = append(cells, ga4MetricCell(row.Metrics, m))
			}
			_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if rep.PageInfo.HasMore && rep.PageInfo.NextOffset != nil {
		if _, err := fmt.Fprintf(w, "has_more: true (next page: --offset %d)\n", *rep.PageInfo.NextOffset); err != nil {
			return err
		}
	}
	if rep.Comparison != nil {
		if err := writeGA4ComparisonText(w, *rep.Comparison); err != nil {
			return err
		}
	}
	if a := rep.SiteSearchActivity; a != nil {
		if _, err := fmt.Fprintf(w, "site_search_activity: %s\n", firstPartyCell(a.Status)); err != nil {
			return err
		}
	}
	if c := rep.DiagnosticCoverage; c != nil {
		if _, err := fmt.Fprintf(w, "diagnostic_coverage: complete=%v limited_data=%v rows=%d of %d\n",
			c.Complete, c.LimitedData, c.FetchedRowCount, c.TotalRowCount); err != nil {
			return err
		}
	}
	if err := writeGA4Diagnostics(w, "diagnostic", rep.Diagnostics); err != nil {
		return err
	}
	if err := writeGA4LimitedData(w, rep.ReportMetadata); err != nil {
		return err
	}
	return writeGA4Warnings(w, rep.Warnings)
}

// writeGA4ComparisonText prints each comparison key with, per compared metric,
// its current value, previous value and percent change.
func writeGA4ComparisonText(w io.Writer, c ga4.Comparison) error {
	if _, err := fmt.Fprintf(w, "comparison: previous %s..%s\n", c.PreviousStartDate, c.PreviousEndDate); err != nil {
		return err
	}
	keys := make([]map[string]string, len(c.Rows))
	changes := make([]map[string]*float64, 0, 3*len(c.Rows))
	for i, row := range c.Rows {
		keys[i] = row.Key
		changes = append(changes, row.PercentChange, row.Current, row.Previous)
	}
	dims, metrics := ga4KeyUnion(keys...), ga4KeyUnion(changes...)
	header := slices.Clone(dims)
	for _, m := range metrics {
		header = append(header, m, m+" prev", m+" change")
	}
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, row := range c.Rows {
		cells := make([]string, 0, len(header))
		for _, d := range dims {
			cells = append(cells, ga4DimensionCell(row.Key, d))
		}
		for _, m := range metrics {
			cells = append(cells, ga4MetricCell(row.Current, m), ga4MetricCell(row.Previous, m), ga4ChangeCell(row.PercentChange[m]))
		}
		_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	return tw.Flush()
}

func writeGA4OverviewText(w io.Writer, rep ga4.OverviewReport) error {
	r := rep.Request
	if _, err := fmt.Fprintf(w, "kind: %s  window: %s..%s  previous: %s..%s  channel: %s  trend: %s\n",
		rep.Kind, r.StartDate, r.EndDate, r.PreviousStartDate, r.PreviousEndDate, r.Channel, r.Trend); err != nil {
		return err
	}
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "METRIC\tCURRENT\tPREVIOUS\tCHANGE")
	for _, m := range ga4KeyUnion(rep.Current, rep.Previous, rep.Comparison) {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", m, ga4MetricCell(rep.Current, m), ga4MetricCell(rep.Previous, m), ga4ChangeCell(rep.Comparison[m]))
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	// Trend periods are printed as GA4 sends them: YYYYMMDD for daily and
	// GA4's YYYYWW yearWeek (not an ISO week) for weekly.
	sets := make([]map[string]*float64, len(rep.Trend))
	for i, p := range rep.Trend {
		sets[i] = p.Metrics
	}
	metrics := ga4KeyUnion(sets...)
	if _, err := fmt.Fprintf(w, "trend (%s): %d periods\n", r.Trend, len(rep.Trend)); err != nil {
		return err
	}
	if len(rep.Trend) > 0 {
		tw = newTabWriter(w)
		_, _ = fmt.Fprintln(tw, strings.Join(append([]string{"PERIOD"}, metrics...), "\t"))
		for _, p := range rep.Trend {
			cells := []string{ga4TextCell(p.Period)}
			for _, m := range metrics {
				cells = append(cells, ga4MetricCell(p.Metrics, m))
			}
			_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if err := writeGA4Diagnostics(w, "diagnostic", rep.Diagnostics); err != nil {
		return err
	}
	if err := writeGA4LimitedData(w, rep.ReportMetadata); err != nil {
		return err
	}
	return writeGA4Warnings(w, rep.Warnings)
}

func writeGA4HealthText(w io.Writer, rep ga4.HealthReport) error {
	s := rep.Summary
	if _, err := fmt.Fprintf(w, "kind: %s  property: %s\nsummary: web_streams=%d other_streams=%d key_events=%d custom_dimensions=%d custom_metrics=%d issues=%d\n",
		rep.Kind, firstPartyCell(rep.PropertyID), s.WebStreamCount, s.OtherStreamCount, s.KeyEventCount,
		s.CustomDimensionCount, s.CustomMetricCount, s.IssueCount); err != nil {
		return err
	}
	if len(rep.WebStreams) > 0 {
		tw := newTabWriter(w)
		_, _ = fmt.Fprintln(tw, "WEB_STREAM\tDISPLAY_NAME\tDEFAULT_URI\tENHANCED_MEASUREMENT\tSITE_SEARCH")
		for _, ws := range rep.WebStreams {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%v\t%v\n", ga4TextCell(ws.Name), ga4TextCell(ws.DisplayName), ga4TextCell(ws.DefaultURI),
				ws.EnhancedMeasurement.StreamEnabled, ws.EnhancedMeasurement.SiteSearchEnabled)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	other := make([]string, 0, len(rep.OtherStreams))
	for _, st := range rep.OtherStreams {
		other = append(other, ga4TextCell(st.Name)+" ("+ga4TextCell(st.Type)+")")
	}
	keyEvents := make([]string, 0, len(rep.KeyEvents))
	for _, ke := range rep.KeyEvents {
		keyEvents = append(keyEvents, ga4TextCell(ke.EventName))
	}
	customDims := make([]string, 0, len(rep.CustomDefinitions.Dimensions))
	for _, d := range rep.CustomDefinitions.Dimensions {
		customDims = append(customDims, ga4TextCell(d.ParameterName))
	}
	customMetrics := make([]string, 0, len(rep.CustomDefinitions.Metrics))
	for _, m := range rep.CustomDefinitions.Metrics {
		customMetrics = append(customMetrics, ga4TextCell(m.ParameterName))
	}
	if _, err := fmt.Fprintf(w, "other_streams: %s\nkey_events: %s\ncustom_dimensions: %s\ncustom_metrics: %s\n",
		ga4ListCell(other), ga4ListCell(keyEvents), ga4ListCell(customDims), ga4ListCell(customMetrics)); err != nil {
		return err
	}
	if err := writeGA4Diagnostics(w, "issue", rep.Issues); err != nil {
		return err
	}
	return writeGA4Warnings(w, rep.Warnings)
}

func writeGA4Diagnostics(w io.Writer, label string, diags []ga4.Diagnostic) error {
	for _, d := range diags {
		line := fmt.Sprintf("%s [%s] %s: %s", label, firstPartyCell(d.Severity), firstPartyCell(d.Code), firstPartyCell(d.Message))
		if len(d.Hosts) > 0 {
			hosts := make([]string, len(d.Hosts))
			for i, h := range d.Hosts {
				hosts[i] = firstPartyCell(h)
			}
			line += " (hosts: " + strings.Join(hosts, ", ") + ")"
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

// writeGA4LimitedData prints the active data limitations when the report has
// limited data, and GA4's empty reason when it gave one.
func writeGA4LimitedData(w io.Writer, md ga4.ReportMetadata) error {
	if md.HasLimitedData {
		var flags []string
		if md.SubjectToThresholding {
			flags = append(flags, "subject_to_thresholding")
		}
		if len(md.Sampling) > 0 {
			flags = append(flags, "sampling")
		}
		if md.DataLossFromOtherRow {
			flags = append(flags, "data_loss_from_other_row")
		}
		if len(md.RestrictedMetrics) > 0 {
			flags = append(flags, "restricted_metrics="+firstPartyCell(strings.Join(md.RestrictedMetrics, ",")))
		}
		if _, err := fmt.Fprintf(w, "limited_data: %s\n", strings.Join(flags, ", ")); err != nil {
			return err
		}
	}
	if md.EmptyReason != "" {
		if _, err := fmt.Fprintf(w, "empty_reason: %s\n", firstPartyCell(md.EmptyReason)); err != nil {
			return err
		}
	}
	return nil
}

func writeGA4Warnings(w io.Writer, warnings []string) error {
	if len(warnings) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "warnings: %s\n", firstPartyCell(strings.Join(warnings, ", ")))
	return err
}

// ga4KeyUnion returns the sorted union of the keys of sets, so every row of a
// table shares one column order.
func ga4KeyUnion[V any](sets ...map[string]V) []string {
	seen := make(map[string]bool)
	for _, set := range sets {
		for k := range maps.Keys(set) {
			seen[k] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// ga4TextCell renders upstream text inertly; a blank value is absent.
func ga4TextCell(raw string) string {
	if strings.TrimSpace(domain.SanitizeNUL(raw)) == "" {
		return ga4Absent
	}
	return firstPartyCell(raw)
}

// ga4DimensionCell renders dimension d of a row, absent when the row lacks it.
func ga4DimensionCell(dims map[string]string, d string) string {
	v, ok := dims[d]
	if !ok {
		return ga4Absent
	}
	return ga4TextCell(v)
}

// ga4MetricCell renders metric m of a period or row: absent when the side or
// the metric is missing, restricted when GA4 restricted it (null).
func ga4MetricCell(metrics map[string]*float64, m string) string {
	if metrics == nil {
		return ga4Absent
	}
	v, ok := metrics[m]
	switch {
	case !ok:
		return ga4Absent
	case v == nil:
		return ga4Restricted
	default:
		return formatGA4Number(*v)
	}
}

// ga4ChangeCell renders a percent-change fraction as a signed percentage; a
// null change (a missing side or a zero previous value) is absent.
func ga4ChangeCell(v *float64) string {
	if v == nil {
		return ga4Absent
	}
	s := strconv.FormatFloat(*v*100, 'f', 1, 64) + "%"
	if *v > 0 {
		s = "+" + s
	}
	return s
}

func ga4ListCell(items []string) string {
	if len(items) == 0 {
		return ga4Absent
	}
	return strings.Join(items, ", ")
}

// formatGA4Number prints whole values without decimals and others with at most
// four decimals.
func formatGA4Number(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	s := strconv.FormatFloat(v, 'f', 4, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
