package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/config"
)

// openReportingScope opens the DB-backed services and resolves --project
// (the sole active project when it is blank). The caller closes the services.
func openReportingScope(ctx context.Context, cmd *cobra.Command, gf *globalFlags, deps Deps, projectRef string) (*dbServices, uuid.UUID, error) {
	svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
	if err != nil {
		return nil, uuid.Nil, err
	}
	projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectRef)
	if err != nil {
		svcs.Close()
		return nil, uuid.Nil, err
	}
	return svcs, projectID, nil
}

// reportingCLIError routes a dashboard, report, template or embed error
// through the CLI vendor-text sanitizer. A stored share token that no longer
// decrypts becomes one fixed message; the crypto error text is never printed.
func reportingCLIError(svcs *dbServices, err error) error {
	if errors.Is(err, reports.ErrShareTokenUnreadable) {
		return errReportShareUnreadable
	}
	return sanitizeExternalCLIError(svcs.cfg, err)
}

var errReportShareUnreadable = fmt.Errorf("%w: the stored share link cannot be read with the current master key; mint a new one with `quasarank report share <report-id> --rotate` or remove it with --revoke", reports.ErrShareTokenUnreadable)

func isReportingJSON(svcs *dbServices) bool {
	return svcs.cfg.Format == config.FormatJSON
}

func newDashboardCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		refresh    bool
	)
	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "Show the project dashboard: audit, search, rank and AI visibility cards",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, projectID, err := openReportingScope(ctx, cmd, gf, deps, projectRef)
			if err != nil {
				return err
			}
			defer svcs.Close()
			res, err := svcs.reporting.dashboard.GetOverview(ctx, projectID, dashboard.Options{ForceRefresh: refresh})
			if err != nil {
				return reportingCLIError(svcs, err)
			}
			out := cmd.OutOrStdout()
			if isReportingJSON(svcs) {
				return writeIndentedJSON(out, res)
			}
			return writeDashboardText(out, res)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", projectFlagUsage)
	flags.BoolVar(&refresh, "refresh", false, "Bypass the freshness window (active refresh claims are still respected)")
	return cmd
}

// dashboardBadge renders a card status as its text badge.
func dashboardBadge(s dashboard.CardStatus) string {
	return strings.ToUpper(strings.ReplaceAll(string(s), "_", " "))
}

// dashboardCardHeader writes "<Title>: <BADGE>" plus the refresh state lines.
func dashboardCardHeader[T any](w io.Writer, title string, env dashboard.CardEnvelope[T]) {
	_, _ = fmt.Fprintf(w, "\n%s: %s\n", title, dashboardBadge(env.Status))
	if env.FetchedAt != nil {
		_, _ = fmt.Fprintf(w, "  fetched at: %s\n", env.FetchedAt.UTC().Format(time.RFC3339))
	}
	if env.RefreshInProgress {
		_, _ = fmt.Fprintln(w, "  refresh in progress")
	}
	if env.RefreshError != nil {
		_, _ = fmt.Fprintf(w, "  refresh error: %s\n", firstPartyCell(*env.RefreshError))
	}
}

func dashboardInt(v *int64) string {
	if v == nil {
		return ga4Absent
	}
	return strconv.FormatInt(*v, 10)
}

func dashboardFloat(v *float64, format string) string {
	if v == nil {
		return ga4Absent
	}
	return fmt.Sprintf(format, *v)
}

func dashboardString(v *string) string {
	if v == nil {
		return ga4Absent
	}
	return firstPartyCell(*v)
}

// writeDashboardText writes the four card sections (spec 6.3).
func writeDashboardText(w io.Writer, res dashboard.DashboardResponse) error {
	_, _ = fmt.Fprintf(w, "Project: %s (%s)\nGenerated at: %s\n", firstPartyCell(res.Project.Name), res.Project.ID, res.GeneratedAt.UTC().Format(time.RFC3339))

	a := res.Cards.Audit
	dashboardCardHeader(w, "Audit", a)
	if d := a.Data; d != nil {
		health := ga4Absent
		if d.HealthScore != nil {
			health = strconv.Itoa(*d.HealthScore)
		}
		_, _ = fmt.Fprintf(w, "  audit: %s (%s), %s\n", d.AuditID, d.Status, firstPartyCell(d.StartURL))
		_, _ = fmt.Fprintf(w, "  health score: %s, pages crawled: %d of %d\n", health, d.PagesCrawled, d.PagesTotal)
		_, _ = fmt.Fprintf(w, "  issues: %d critical, %d warning, %d info\n", d.CriticalCount, d.WarningCount, d.InfoCount)
		for _, issue := range d.TopIssues {
			_, _ = fmt.Fprintf(w, "  top issue: %s (%s, %d pages)\n", firstPartyCell(issue.IssueType), issue.Severity, issue.AffectedPages)
		}
	}

	s := res.Cards.Search
	dashboardCardHeader(w, "Search", s)
	if d := s.Data; d != nil {
		if d.GSC.Connected {
			_, _ = fmt.Fprintf(w, "  Search Console (%s, %d days): %d clicks, %d impressions, CTR %.2f%%, avg position %s\n",
				dashboardString(d.GSC.SiteURL), d.GSC.WindowDays, d.GSC.Clicks, d.GSC.Impressions, d.GSC.CTR*100, dashboardFloat(d.GSC.AvgPosition, "%.1f"))
			_, _ = fmt.Fprintf(w, "  striking distance: %d, emerging queries: %d\n", len(d.GSC.StrikingDistance), len(d.GSC.EmergingQueries))
		} else {
			_, _ = fmt.Fprintln(w, "  Search Console: not connected")
		}
		if d.GA4.Connected {
			_, _ = fmt.Fprintf(w, "  GA4 (%s): organic sessions %s, key events %s\n",
				dashboardString(d.GA4.PropertyDisplayName), dashboardInt(d.GA4.OrganicSessions), dashboardInt(d.GA4.KeyEvents))
		} else {
			_, _ = fmt.Fprintln(w, "  GA4: not connected")
		}
	}

	r := res.Cards.Rank
	dashboardCardHeader(w, "Rank", r)
	if d := r.Data; d != nil {
		_, _ = fmt.Fprintf(w, "  trackers: %d, tracked keywords: %d, avg position %s\n", d.TrackersCount, d.TrackedKeywordsCount, dashboardFloat(d.AvgPosition, "%.1f"))
		_, _ = fmt.Fprintf(w, "  top 3: %d, top 10: %d, top 20: %d, not ranked: %d\n", d.Top3, d.Top10, d.Top20, d.NotRanked)
	}

	v := res.Cards.AIVis
	dashboardCardHeader(w, "AI Visibility", v)
	if d := v.Data; d != nil {
		_, _ = fmt.Fprintf(w, "  tracker enabled: %t, engines: %s, latest run: %s\n", d.TrackerEnabled, firstPartyCell(strings.Join(d.ActiveEngines, ", ")), dashboardString(d.LatestRunStatus))
		_, _ = fmt.Fprintf(w, "  %d days: mention rate %s, citation rate %s, comparison %s\n",
			d.Days, dashboardFloat(d.MentionRate, "%.2f"), dashboardFloat(d.CitationRate, "%.2f"), d.Comparison)
	}
	return nil
}
