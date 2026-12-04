package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	defaultCLIAuditListLimit = 20
	defaultCLIAuditPageSize  = 100
	auditWaitPollInterval    = 50 * time.Millisecond

	// maxCLISecretBytes bounds secrets read via --secret-file <path|->.
	maxCLISecretBytes = 8192
)

func newAuditCmd(deps Deps, gf *globalFlags) *cobra.Command {
	auditCmd := &cobra.Command{
		Use:   "audit",
		Short: "Run and inspect technical SEO site audits",
	}

	auditCmd.AddCommand(
		newAuditRunCmd(deps, gf),
		newAuditListCmd(deps, gf),
		newAuditStatusCmd(deps, gf),
		newAuditIssuesCmd(deps, gf),
		newAuditPagesCmd(deps, gf),
		newAuditCancelCmd(deps, gf),
		newAuditCredentialsCmd(deps, gf),
	)
	return auditCmd
}

func newAuditCredentialsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	credsCmd := &cobra.Command{
		Use:   "credentials",
		Short: "Manage encrypted per-host cookie credentials for protected sites",
	}
	credsCmd.AddCommand(
		newAuditCredentialsListCmd(deps, gf),
		newAuditCredentialsSetCmd(deps, gf),
		newAuditCredentialsDeleteCmd(deps, gf),
	)
	return credsCmd
}

func newAuditCredentialsListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List masked crawler credentials for a project (secrets are never shown)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}
			creds, err := svcs.audits.ListCrawlerCredentials(ctx, projectID)
			if err != nil {
				return err
			}
			if creds == nil {
				creds = []domain.CrawlerCredentialSummary{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{"credentials": creds})
			}
			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "ID\tHOST\tPROVIDER\tCREATED_AT\tEXPIRES_AT"); err != nil {
				return err
			}
			for _, c := range creds {
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					c.ID.String(), c.Host, c.Provider,
					c.CreatedAt.UTC().Format(time.RFC3339), formatOptionalTime(c.ExpiresAt),
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAuditCredentialsSetCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		host         string
		providerName string
		secretFile   string
	)

	cmd := &cobra.Command{
		Use:   "set",
		Short: "Add or replace the cookie credential for one host",
		Long: "Add or replace the cookie credential for one host.\n\n" +
			"The Cookie header value is read exclusively from --secret-file <path> or --secret-file -\n" +
			"(stdin). Secret files hold at most 8192 bytes and a single trailing newline is trimmed.\n" +
			"Cookies are never accepted as flag values, and secrets are never echoed. The cookie is\n" +
			"replayed only over https:// to the exact stored host.",
		// Unlike cobra.NoArgs, never echo a stray positional argument: it may be a pasted secret.
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("%w: audit credentials set takes no positional arguments (%d given); pass secrets via --secret-file <path|->", domain.ErrValidation, len(args))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			provider := strings.ToLower(strings.TrimSpace(providerName))
			if provider != audit.CrawlerProviderCookie {
				return fmt.Errorf("%w: --provider must be cookie", domain.ErrValidation)
			}
			if !cmd.Flags().Changed("secret-file") || strings.TrimSpace(secretFile) == "" {
				return fmt.Errorf("%w: --secret-file <path|-> is required (secrets are never accepted as flag values)", domain.ErrValidation)
			}
			secret, err := readCLISecret(cmd.InOrStdin(), secretFile)
			if err != nil {
				return err
			}
			in := audit.SaveCrawlerCredentialInput{Host: host, Provider: provider, SecretPayload: secret}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}
			in.ProjectID = projectID

			saved, problem, err := svcs.audits.SaveCrawlerCredential(ctx, in)
			if err != nil {
				return err
			}
			// Save reports a 422-class rejection as (zero summary, problem, nil).
			if problem != nil {
				return fmt.Errorf("%w: crawler credential rejected (%s): %s",
					domain.ErrValidation, problem.Reason, httpserver.CrawlerCredentialProblemMessage(*problem))
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{"credential": saved})
			}
			_, err = fmt.Fprintf(out, "Saved crawler credential %s (host=%s provider=%s expires_at=%s)\n",
				saved.ID.String(), saved.Host, saved.Provider, formatOptionalTime(saved.ExpiresAt))
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&host, "host", "", "Exact host the credential is replayed to over https:// (required)")
	flags.StringVar(&providerName, "provider", audit.CrawlerProviderCookie, "Credential provider (only cookie is supported)")
	flags.StringVar(&secretFile, "secret-file", "", "Read the Cookie header value from a file path, or - for stdin (required)")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("host")
	return cmd
}

func newAuditCredentialsDeleteCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "delete <credential-id>",
		Short: "Delete one crawler credential",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			credentialID, err := parseUUIDArg(args[0], "credential-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}
			if err := svcs.audits.DeleteCrawlerCredential(ctx, projectID, credentialID); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{"deleted": true, "id": credentialID})
			}
			_, err = fmt.Fprintf(out, "Deleted crawler credential %s\n", credentialID.String())
			return err
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// readCLISecret reads one secret from path, or from stdin when path is "-", bounded to
// maxCLISecretBytes. A single trailing "\n" or "\r\n" is trimmed. Errors never include
// the secret content.
func readCLISecret(stdin io.Reader, path string) (string, error) {
	var r io.Reader
	if path == "-" {
		if stdin == nil {
			return "", fmt.Errorf("%w: --secret-file - requires stdin", domain.ErrValidation)
		}
		r = stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: --secret-file %q does not exist", domain.ErrValidation, path)
			}
			return "", fmt.Errorf("%w: cannot open --secret-file %q", domain.ErrValidation, path)
		}
		defer f.Close()
		r = f
	}
	return readBoundedSecret(r, "--secret-file")
}

// readBoundedSecret reads at most maxCLISecretBytes from r and trims a single trailing "\n" or
// "\r\n". label names the input source in error messages, which never include the content.
func readBoundedSecret(r io.Reader, label string) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxCLISecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("%w: failed to read %s", domain.ErrValidation, label)
	}
	if len(raw) > maxCLISecretBytes {
		return "", fmt.Errorf("%w: %s content exceeds %d bytes", domain.ErrValidation, label, maxCLISecretBytes)
	}
	secret := string(raw)
	if trimmed, ok := strings.CutSuffix(secret, "\n"); ok {
		secret = strings.TrimSuffix(trimmed, "\r")
	}
	if secret == "" {
		return "", fmt.Errorf("%w: %s is empty", domain.ErrValidation, label)
	}
	return secret, nil
}

func formatOptionalTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

type auditCLIProgressPrinter struct {
	mu        sync.Mutex
	w         io.Writer
	projectID uuid.UUID
	auditID   uuid.UUID
	doneCh    chan struct{}
	doneOnce  sync.Once
}

func newAuditCLIProgressPrinter(w io.Writer) *auditCLIProgressPrinter {
	return &auditCLIProgressPrinter{
		w:      w,
		doneCh: make(chan struct{}),
	}
}

func (p *auditCLIProgressPrinter) SetProjectID(id uuid.UUID) {
	p.mu.Lock()
	p.projectID = id
	p.mu.Unlock()
}

func (p *auditCLIProgressPrinter) SetAuditID(id uuid.UUID) {
	p.mu.Lock()
	p.auditID = id
	p.mu.Unlock()
}

func (p *auditCLIProgressPrinter) Done() <-chan struct{} {
	return p.doneCh
}

func (p *auditCLIProgressPrinter) Publish(event string, payload any) {
	if event != audit.EventAuditProgress {
		return
	}
	var ev audit.AuditProgressEvent
	switch v := payload.(type) {
	case audit.AuditProgressEvent:
		ev = v
	case *audit.AuditProgressEvent:
		if v == nil {
			return
		}
		ev = *v
	default:
		return
	}

	p.mu.Lock()
	targetAudit := p.auditID
	targetProject := p.projectID
	if targetAudit != uuid.Nil {
		if ev.AuditID != targetAudit {
			p.mu.Unlock()
			return
		}
	} else if targetProject != uuid.Nil && ev.ProjectID != targetProject {
		p.mu.Unlock()
		return
	}

	shortID := ev.AuditID.String()
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	line := fmt.Sprintf("[audit %s] phase=%s status=%s pages=%d/%d",
		shortID, ev.CurrentPhase, ev.Status, ev.PagesCrawled, ev.PagesTotal)
	if ev.CooldownUntil != nil {
		line += fmt.Sprintf(" cooldown_until=%s", ev.CooldownUntil.UTC().Format(time.RFC3339))
	}
	if ev.ErrorCode != nil && *ev.ErrorCode != "" {
		line += fmt.Sprintf(" error_code=%s", *ev.ErrorCode)
	}
	if p.w != nil {
		_, _ = fmt.Fprintln(p.w, line)
	}
	p.mu.Unlock()

	if ev.Status.IsTerminal() {
		p.doneOnce.Do(func() {
			close(p.doneCh)
		})
	}
}

func newAuditRunCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef         string
		maxPages           int
		lighthouseStrategy string
		renderJS           bool
		excludePaths       []string
		wait               bool
	)

	cmd := &cobra.Command{
		Use:   "run <url>",
		Short: "Start a technical SEO site audit and optionally wait for completion",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			if flags.Changed("max-pages") {
				if maxPages < domain.MinAuditPages || maxPages > domain.MaxAuditPages {
					return fmt.Errorf("%w: --max-pages must be between %d and %d", domain.ErrValidation, domain.MinAuditPages, domain.MaxAuditPages)
				}
			}

			lhStrat := strings.ToLower(strings.TrimSpace(lighthouseStrategy))
			if lhStrat == "" {
				lhStrat = string(domain.LighthouseStrategyAuto)
			}
			if lhStrat != string(domain.LighthouseStrategyAuto) && lhStrat != string(domain.LighthouseStrategyNone) {
				return fmt.Errorf("%w: invalid --lighthouse %q: must be auto or none", domain.ErrValidation, lighthouseStrategy)
			}

			if _, err := audit.ValidateExcludePaths(excludePaths); err != nil {
				return err
			}

			baseCtx := commandContext(cmd)
			sigCtx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()

			var printer *auditCLIProgressPrinter
			var broker jobs.EventPublisher
			if wait {
				printer = newAuditCLIProgressPrinter(cmd.ErrOrStderr())
				broker = printer
			}

			svcs, err := openDBServicesWithDeps(sigCtx, cmd, gf, deps, broker)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(sigCtx, svcs.projects, projectRef)
			if err != nil {
				return err
			}
			if printer != nil {
				printer.SetProjectID(projectID)
			}

			created, err := svcs.audits.StartAudit(sigCtx, audit.StartAuditInput{
				ProjectID:          projectID,
				StartURL:           args[0],
				MaxPages:           maxPages,
				LighthouseStrategy: lhStrat,
				RenderJavaScript:   renderJS,
				ExcludePaths:       excludePaths,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if !wait {
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, map[string]any{
						"auditId":      created.ID,
						"jobId":        created.JobID,
						"projectId":    created.ProjectID,
						"startUrl":     created.StartURL,
						"status":       created.Status,
						"currentPhase": created.CurrentPhase,
					})
				}
				jobStr := "-"
				if created.JobID != nil {
					jobStr = created.JobID.String()
				}
				_, err = fmt.Fprintf(out, "Started audit %s (job=%s status=%s phase=%s)\n",
					created.ID.String(), jobStr, created.Status, created.CurrentPhase)
				return err
			}

			printer.SetAuditID(created.ID)

			if err := svcs.jobsEngine.Start(sigCtx); err != nil {
				return fmt.Errorf("start local jobs engine: %w", err)
			}
			defer func() {
				_ = svcs.jobsEngine.Shutdown(context.Background())
			}()
			svcs.jobsEngine.Wake()

			finalAudit, err := waitForAuditTerminal(sigCtx, svcs, projectID, created.ID, printer.Done())
			if err != nil {
				return err
			}

			summary, err := svcs.audits.GetSummary(sigCtx, projectID, created.ID)
			if err != nil {
				return err
			}
			if summary.IssueGroups == nil {
				summary.IssueGroups = []domain.IssueGroupCount{}
			}
			if summary.Lighthouse == nil {
				summary.Lighthouse = []domain.AuditLighthouseResult{}
			}

			if err := writeAuditRunResult(out, cmd.ErrOrStderr(), svcs.cfg.Format, summary); err != nil {
				return err
			}

			if finalAudit.Status != domain.AuditStatusCompleted {
				if finalAudit.ErrorCode != nil && *finalAudit.ErrorCode != "" {
					if finalAudit.ErrorDetail != nil && *finalAudit.ErrorDetail != "" {
						return fmt.Errorf("audit %s ended with status %s (%s: %s)", finalAudit.ID, finalAudit.Status, *finalAudit.ErrorCode, *finalAudit.ErrorDetail)
					}
					return fmt.Errorf("audit %s ended with status %s (%s)", finalAudit.ID, finalAudit.Status, *finalAudit.ErrorCode)
				}
				return fmt.Errorf("audit %s ended with status %s", finalAudit.ID, finalAudit.Status)
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.IntVar(&maxPages, "max-pages", domain.DefaultAuditPages, "Maximum pages to crawl (10..10000)")
	flags.StringVar(&lighthouseStrategy, "lighthouse", string(domain.LighthouseStrategyAuto), "Lighthouse sampling strategy: auto or none")
	flags.BoolVar(&renderJS, "render-js", false, "Use configured data.js_renderer slot during crawl")
	flags.StringArrayVar(&excludePaths, "exclude", nil, "Path pattern to exclude (repeatable, max 20)")
	flags.BoolVar(&wait, "wait", false, "Run local worker until audit completes and stream live progress to stderr")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func waitForAuditTerminal(
	ctx context.Context,
	svcs *dbServices,
	projectID, auditID uuid.UUID,
	doneCh <-chan struct{},
) (domain.Audit, error) {
	ticker := time.NewTicker(auditWaitPollInterval)
	defer ticker.Stop()

	checkOnce := func() (domain.Audit, bool, error) {
		cur, err := svcs.audits.GetAudit(ctx, projectID, auditID)
		if err != nil {
			return domain.Audit{}, false, err
		}
		if !cur.Status.IsTerminal() {
			return cur, false, nil
		}
		// If audit completed or failed locally, give the worker a brief moment to
		// mark public.jobs terminal before Shutdown cancels worker contexts.
		if cur.Status != domain.AuditStatusCancelled && cur.JobID != nil && svcs.jobsRepo != nil {
			jobWaitDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(jobWaitDeadline) {
				j, jErr := svcs.jobsRepo.GetJob(ctx, *cur.JobID)
				if jErr != nil || j.Status.IsTerminal() {
					break
				}
				select {
				case <-ctx.Done():
					return cur, true, ctx.Err()
				case <-time.After(15 * time.Millisecond):
				}
			}
		}
		return cur, true, nil
	}

	if cur, done, err := checkOnce(); err != nil || done {
		return cur, err
	}

	for {
		select {
		case <-ctx.Done():
			return domain.Audit{}, ctx.Err()
		case <-doneCh:
			doneCh = nil
			if cur, done, err := checkOnce(); err != nil || done {
				return cur, err
			}
		case <-ticker.C:
			if cur, done, err := checkOnce(); err != nil || done {
				return cur, err
			}
		}
	}
}

func newAuditListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		limit      int
		offset     int
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List site audit runs for a project ordered newest first",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("limit") && limit < 1 {
				return fmt.Errorf("%w: --limit must be >= 1", domain.ErrValidation)
			}
			if offset < 0 {
				return fmt.Errorf("%w: --offset must be >= 0", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			items, total, err := svcs.audits.ListAudits(ctx, projectID, limit, offset)
			if err != nil {
				return err
			}
			if items == nil {
				items = []domain.AuditListItem{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"audits":     items,
					"totalCount": total,
				})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "ID\tSTATUS\tPHASE\tPAGES\tISSUES\tSTART_URL\tSTARTED_AT"); err != nil {
				return err
			}
			for _, item := range items {
				issuesCol := fmt.Sprintf("%d (%dc/%dw/%di)", item.IssueCount, item.CriticalCount, item.WarningCount, item.InfoCount)
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\t%s\t%s\t%s\n",
					item.ID.String(),
					item.Status,
					item.CurrentPhase,
					item.PagesCrawled,
					item.PagesTotal,
					issuesCol,
					item.StartURL,
					item.StartedAt.UTC().Format(time.RFC3339),
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.IntVar(&limit, "limit", defaultCLIAuditListLimit, "Maximum number of audit runs to return (1..200)")
	flags.IntVar(&offset, "offset", 0, "Offset for pagination")
	_ = cmd.MarkFlagRequired("project")

	return cmd
}

func newAuditStatusCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "status <audit-id>",
		Short: "Inspect status, progress, diagnostics, and issue counts for an audit",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			auditID, err := parseUUIDArg(args[0], "audit-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveAuditScope(ctx, svcs, projectRef, auditID)
			if err != nil {
				return err
			}

			summary, err := svcs.audits.GetSummary(ctx, projectID, auditID)
			if err != nil {
				return err
			}
			if summary.IssueGroups == nil {
				summary.IssueGroups = []domain.IssueGroupCount{}
			}
			if summary.Lighthouse == nil {
				summary.Lighthouse = []domain.AuditLighthouseResult{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, summary)
			}
			return writeAuditSummaryText(out, summary)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Optional project UUID, domain, name, or slug")
	return cmd
}

func newAuditIssuesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		severity   string
		ruleID     string
		page       int
		pageSize   int
	)

	cmd := &cobra.Command{
		Use:   "issues <audit-id>",
		Short: "List technical SEO issues detected by a site audit",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			auditID, err := parseUUIDArg(args[0], "audit-id")
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("page") && page < 1 {
				return fmt.Errorf("%w: --page must be >= 1", domain.ErrValidation)
			}
			if cmd.Flags().Changed("page-size") && pageSize < 1 {
				return fmt.Errorf("%w: --page-size must be >= 1", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveAuditScope(ctx, svcs, projectRef, auditID)
			if err != nil {
				return err
			}

			rows, total, err := svcs.audits.ListIssues(ctx, projectID, auditID, domain.IssueFilter{
				IssueType: strings.TrimSpace(ruleID),
				Severity:  domain.IssueSeverity(strings.ToLower(strings.TrimSpace(severity))),
				Page:      page,
				PageSize:  pageSize,
			})
			if err != nil {
				return err
			}
			if rows == nil {
				rows = []domain.AuditIssue{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"rows":       rows,
					"totalCount": total,
				})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "SEVERITY\tRULE\tPAGE_URL\tDETAILS"); err != nil {
				return err
			}
			for _, row := range rows {
				details := "-"
				if len(row.DetailsJSON) > 0 && string(row.DetailsJSON) != "null" {
					details = string(row.DetailsJSON)
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
					row.Severity,
					row.IssueType,
					row.PageURL,
					details,
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Optional project UUID, domain, name, or slug")
	flags.StringVar(&severity, "severity", "", "Filter by severity: critical, warning, or info")
	flags.StringVar(&ruleID, "rule", "", "Filter by canonical rule ID (issue_type)")
	flags.IntVar(&page, "page", 1, "Result page number (>= 1)")
	flags.IntVar(&pageSize, "page-size", defaultCLIAuditPageSize, "Results per page (1..2000)")

	return cmd
}

func newAuditPagesCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		status     string
		fetchClass string
		query      string
		sortCol    string
		order      string
		page       int
		pageSize   int
	)

	cmd := &cobra.Command{
		Use:   "pages <audit-id>",
		Short: "List crawled pages and metrics for a site audit",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			auditID, err := parseUUIDArg(args[0], "audit-id")
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("page") && page < 1 {
				return fmt.Errorf("%w: --page must be >= 1", domain.ErrValidation)
			}
			if cmd.Flags().Changed("page-size") && pageSize < 1 {
				return fmt.Errorf("%w: --page-size must be >= 1", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveAuditScope(ctx, svcs, projectRef, auditID)
			if err != nil {
				return err
			}

			rows, total, err := svcs.audits.ListPages(ctx, projectID, auditID, domain.PageFilter{
				Page:       page,
				PageSize:   pageSize,
				Sort:       strings.TrimSpace(sortCol),
				Order:      strings.TrimSpace(order),
				Query:      strings.TrimSpace(query),
				Status:     strings.TrimSpace(status),
				FetchClass: strings.TrimSpace(fetchClass),
			})
			if err != nil {
				return err
			}
			if rows == nil {
				rows = []domain.AuditPageRow{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"rows":       rows,
					"totalCount": total,
				})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "STATUS\tFETCH\tWORDS\tMS\tTITLE\tURL"); err != nil {
				return err
			}
			for _, row := range rows {
				statusCol := "-"
				if row.StatusCode != nil {
					statusCol = fmt.Sprintf("%d", *row.StatusCode)
				}
				msCol := "-"
				if row.ResponseTimeMs != nil {
					msCol = fmt.Sprintf("%d", *row.ResponseTimeMs)
				}
				titleCol := "-"
				if row.Title != nil && strings.TrimSpace(*row.Title) != "" {
					titleCol = strings.TrimSpace(*row.Title)
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n",
					statusCol,
					row.FetchClass,
					row.WordCount,
					msCol,
					titleCol,
					row.URL,
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Optional project UUID, domain, name, or slug")
	flags.StringVar(&status, "status", "all", "Filter by HTTP status bucket: all, ok, redirect, error, or missing")
	flags.StringVar(&fetchClass, "fetch-class", "all", "Filter by fetch_class: all, ok, blocked, rate_limited, or error")
	flags.StringVar(&query, "query", "", "Search substring across URL, title, and meta description")
	flags.StringVar(&sortCol, "sort", "url", "Sort column: url, statusCode, title, h1Count, wordCount, images, responseTimeMs")
	flags.StringVar(&order, "order", "asc", "Sort order: asc or desc")
	flags.IntVar(&page, "page", 1, "Result page number (>= 1)")
	flags.IntVar(&pageSize, "page-size", defaultCLIAuditPageSize, "Results per page (1..2000)")

	return cmd
}

func newAuditCancelCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "cancel <audit-id>",
		Short: "Cancel a running or sleeping site audit and purge transient tables",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			auditID, err := parseUUIDArg(args[0], "audit-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveAuditScope(ctx, svcs, projectRef, auditID)
			if err != nil {
				return err
			}

			cancelled, err := svcs.audits.CancelAudit(ctx, projectID, auditID)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"auditId": cancelled.ID,
					"status":  cancelled.Status,
				})
			}
			_, err = fmt.Fprintf(out, "Cancelled audit %s (status=%s)\n", cancelled.ID.String(), cancelled.Status)
			return err
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Optional project UUID, domain, name, or slug")
	return cmd
}

func resolveAuditScope(ctx context.Context, svcs *dbServices, projectRef string, auditID uuid.UUID) (uuid.UUID, error) {
	if strings.TrimSpace(projectRef) != "" {
		return resolveProjectRef(ctx, svcs.projects, projectRef)
	}
	return svcs.audits.ResolveAuditProjectID(ctx, auditID)
}

func resolveProjectRef(ctx context.Context, projectsSvc *projects.Service, rawRef string) (uuid.UUID, error) {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return uuid.Nil, fmt.Errorf("%w: --project is required", domain.ErrValidation)
	}
	if id, err := uuid.Parse(ref); err == nil {
		if _, gErr := projectsSvc.Get(ctx, id, false); gErr != nil {
			return uuid.Nil, gErr
		}
		return id, nil
	}

	active, err := projectsSvc.List(ctx, false, false)
	if err != nil {
		return uuid.Nil, err
	}

	refLower := strings.ToLower(ref)
	normRefDomain, normDomErr := projects.NormalizeDomain(ref)
	refSlug := slugifyProjectName(ref)

	matches := make([]projects.Project, 0, 1)
	for _, p := range active {
		matched := false
		if p.Domain != nil && strings.TrimSpace(*p.Domain) != "" {
			domLower := strings.ToLower(strings.TrimSpace(*p.Domain))
			if domLower == refLower || (normDomErr == nil && normRefDomain != "" && domLower == normRefDomain) {
				matched = true
			}
		}
		if !matched {
			nameLower := strings.ToLower(strings.TrimSpace(p.Name))
			if nameLower == refLower {
				matched = true
			}
		}
		if !matched {
			nameSlug := slugifyProjectName(p.Name)
			if nameSlug != "" && (nameSlug == refLower || (refSlug != "" && nameSlug == refSlug)) {
				matched = true
			}
		}
		if matched {
			matches = append(matches, p)
		}
	}

	if len(matches) == 0 {
		return uuid.Nil, fmt.Errorf("%w: project %q not found", domain.ErrNotFound, ref)
	}
	if len(matches) > 1 {
		return uuid.Nil, fmt.Errorf("%w: project reference %q matched %d active projects; specify a project UUID", domain.ErrValidation, ref, len(matches))
	}
	return matches[0].ID, nil
}

// resolveProjectRefOrSole resolves an optional --project value. A non-blank ref goes
// through resolveProjectRef; a blank one selects the single active project. Zero or
// several active projects return domain.ErrValidation naming --project. It lists
// with ensureDefault false, so it never auto-creates a project.
func resolveProjectRefOrSole(ctx context.Context, projectsSvc *projects.Service, raw string) (uuid.UUID, error) {
	if strings.TrimSpace(raw) != "" {
		return resolveProjectRef(ctx, projectsSvc, raw)
	}
	active, err := projectsSvc.List(ctx, false, false)
	if err != nil {
		return uuid.Nil, err
	}
	switch len(active) {
	case 1:
		return active[0].ID, nil
	case 0:
		return uuid.Nil, fmt.Errorf("%w: --project is required: no active project exists (create one with `quasarank project create`)", domain.ErrValidation)
	default:
		return uuid.Nil, fmt.Errorf("%w: --project is required when more than one project exists", domain.ErrValidation)
	}
}

func slugifyProjectName(s string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func writeAuditSummaryText(w io.Writer, summary domain.AuditSummary) error {
	a := summary.Audit
	jobStr := "-"
	if a.JobID != nil {
		jobStr = a.JobID.String()
	}

	criticalCount, warningCount, infoCount := 0, 0, 0
	for _, g := range summary.IssueGroups {
		switch g.Severity {
		case domain.IssueSeverityCritical:
			criticalCount += g.Count
		case domain.IssueSeverityWarning:
			warningCount += g.Count
		case domain.IssueSeverityInfo:
			infoCount += g.Count
		}
	}

	lines := []struct {
		k string
		v string
	}{
		{"audit_id", a.ID.String()},
		{"project_id", a.ProjectID.String()},
		{"job_id", jobStr},
		{"start_url", a.StartURL},
		{"canonical_host", summary.CanonicalHost},
		{"status", string(a.Status)},
		{"phase", string(a.CurrentPhase)},
		{"pages", fmt.Sprintf("%d/%d (recorded=%d)", a.PagesCrawled, a.PagesTotal, summary.PageCount)},
		{"lighthouse", fmt.Sprintf("%d/%d (failed=%d)", a.LighthouseCompleted, a.LighthouseTotal, a.LighthouseFailed)},
		{"average_response_ms", fmt.Sprintf("%d", summary.AverageResponseMs)},
		{"fetch_classes", fmt.Sprintf("ok=%d blocked=%d rate_limited=%d error=%d",
			summary.FetchClassCounts.OK,
			summary.FetchClassCounts.Blocked,
			summary.FetchClassCounts.RateLimited,
			summary.FetchClassCounts.Error,
		)},
		{"issues", fmt.Sprintf("total=%d critical=%d warning=%d info=%d",
			summary.IssueCount, criticalCount, warningCount, infoCount)},
		{"started_at", a.StartedAt.UTC().Format(time.RFC3339)},
	}
	for _, kv := range lines {
		if _, err := fmt.Fprintf(w, "%s: %s\n", kv.k, kv.v); err != nil {
			return err
		}
	}
	if a.CompletedAt != nil {
		if _, err := fmt.Fprintf(w, "completed_at: %s\n", a.CompletedAt.UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if a.ErrorCode != nil && *a.ErrorCode != "" {
		if _, err := fmt.Fprintf(w, "error_code: %s\n", *a.ErrorCode); err != nil {
			return err
		}
	}
	if a.ErrorDetail != nil && *a.ErrorDetail != "" {
		if _, err := fmt.Fprintf(w, "error_detail: %s\n", *a.ErrorDetail); err != nil {
			return err
		}
	}
	if a.FailedPhase != nil && *a.FailedPhase != "" {
		if _, err := fmt.Fprintf(w, "failed_phase: %s\n", *a.FailedPhase); err != nil {
			return err
		}
	}

	if len(summary.IssueGroups) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "SEVERITY\tRULE\tCOUNT"); err != nil {
			return err
		}
		for _, g := range summary.IssueGroups {
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%d\n", g.Severity, g.IssueType, g.Count); err != nil {
				return err
			}
		}
		return tw.Flush()
	}
	return nil
}

// writeAuditRunResult renders the `audit run --wait` result. Text mode adds the
// docs footer on stderr, only when the audit completed.
func writeAuditRunResult(out, errOut io.Writer, format string, summary domain.AuditSummary) error {
	if format == config.FormatJSON {
		return writeIndentedJSON(out, summary)
	}
	if err := writeAuditSummaryText(out, summary); err != nil {
		return err
	}
	if summary.Audit.Status == domain.AuditStatusCompleted {
		// The footer is advisory, like the help footer: a failed stderr write
		// must not turn a completed audit into a failed command.
		_ = writeAuditFooter(errOut)
	}
	return nil
}
