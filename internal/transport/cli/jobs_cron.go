package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	defaultCronDrainTimeout = 30 * time.Second
	defaultCLIJobsListLimit = 50
)

func newCronCmd(_ Deps, gf *globalFlags) *cobra.Command {
	cronCmd := &cobra.Command{
		Use:   "cron",
		Short: "Run advisory-locked watchdog and recurring schedule ticks",
	}
	cronCmd.AddCommand(newCronTickCmd(gf))
	return cronCmd
}

func newCronTickCmd(gf *globalFlags) *cobra.Command {
	var (
		drain        bool
		drainTimeout time.Duration
	)

	cmd := &cobra.Command{
		Use:   "tick",
		Short: "Run one watchdog sweep and one scheduler tick, optionally draining due jobs",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if drainTimeout <= 0 {
				return fmt.Errorf("%w: --drain-timeout must be positive", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			watchdogReport, err := svcs.jobsEngine.RunWatchdogOnce(ctx)
			if err != nil {
				return err
			}

			schedulerReport, err := svcs.jobsEngine.RunSchedulerTickOnce(ctx)
			if err != nil {
				return err
			}

			drained := 0
			if drain {
				drainCtx, cancel := context.WithTimeout(ctx, drainTimeout)
				defer cancel()
				for {
					n, drainErr := svcs.jobsEngine.DrainOnce(drainCtx, 1)
					drained += n
					if drainErr != nil {
						if errors.Is(drainErr, context.DeadlineExceeded) && ctx.Err() == nil {
							break
						}
						return drainErr
					}
					if n == 0 {
						break
					}
				}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"watchdog":     watchdogReport,
					"scheduler":    schedulerReport,
					"drained_jobs": drained,
				})
			}

			_, err = fmt.Fprintf(out,
				"cron tick: reclaimed=%d schedules_due=%d enqueued=%d skipped=%d drained=%d\n",
				watchdogReport.Reclaimed,
				schedulerReport.SchedulesDue,
				schedulerReport.Enqueued,
				schedulerReport.Skipped,
				drained,
			)
			return err
		},
	}

	flags := cmd.Flags()
	flags.BoolVar(&drain, "drain", false, "Execute due jobs locally until empty or --drain-timeout expires")
	flags.DurationVar(&drainTimeout, "drain-timeout", defaultCronDrainTimeout, "Maximum time to spend draining jobs when --drain is set")

	return cmd
}

func newJobsCmd(_ Deps, gf *globalFlags) *cobra.Command {
	jobsCmd := &cobra.Command{
		Use:   "jobs",
		Short: "Inspect and control durable async jobs",
	}

	jobsCmd.AddCommand(
		newJobsListCmd(gf),
		newJobsStatusCmd(gf),
		newJobsCancelCmd(gf),
	)
	return jobsCmd
}

func newJobsListCmd(gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		jobTypeFlag string
		statusFlag  string
		limitFlag   int
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List jobs matching optional filters",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var projectID *uuid.UUID
			if cmd.Flags().Changed("project") {
				id, err := parseUUIDArg(projectFlag, "project")
				if err != nil {
					return err
				}
				projectID = &id
			}
			if cmd.Flags().Changed("limit") && limitFlag < 1 {
				return fmt.Errorf("%w: --limit must be >= 1", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			list, total, err := svcs.jobsRepo.ListJobs(ctx, jobs.ListJobsFilter{
				ProjectID: projectID,
				JobType:   strings.TrimSpace(jobTypeFlag),
				Status:    jobs.Status(strings.TrimSpace(statusFlag)),
				Limit:     limitFlag,
			})
			if err != nil {
				return err
			}
			if list == nil {
				list = []jobs.Job{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"jobs":  list,
					"total": total,
				})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "ID\tTYPE\tSTATUS\tPROJECT_ID\tATTEMPTS\tNEXT_POLL_AT\tCREATED_AT"); err != nil {
				return err
			}
			for _, j := range list {
				projCol := "-"
				if j.ProjectID != nil {
					projCol = j.ProjectID.String()
				}
				nextPollCol := "-"
				if j.NextPollAt != nil {
					nextPollCol = j.NextPollAt.UTC().Format(time.RFC3339)
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%d\t%s\t%s\n",
					j.ID.String(),
					j.JobType,
					j.Status,
					projCol,
					j.AttemptCount,
					j.MaxAttempts,
					nextPollCol,
					j.CreatedAt.UTC().Format(time.RFC3339),
				); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Filter by project UUID")
	flags.StringVar(&jobTypeFlag, "type", "", "Filter by job_type")
	flags.StringVar(&statusFlag, "status", "", "Filter by job status")
	flags.IntVar(&limitFlag, "limit", defaultCLIJobsListLimit, "Maximum number of jobs to return (1..200)")

	return cmd
}

func newJobsStatusCmd(gf *globalFlags) *cobra.Command {
	var showSteps bool

	cmd := &cobra.Command{
		Use:   "status <job-id>",
		Short: "Inspect full status, progress, error, and optional step ledger for a job",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID, err := parseUUIDArg(args[0], "job-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			job, steps, err := svcs.jobsRepo.GetJobWithSteps(ctx, jobID)
			if err != nil {
				return err
			}
			if steps == nil {
				steps = []jobs.JobStep{}
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"job":   job,
					"steps": steps,
				})
			}

			projID := "-"
			if job.ProjectID != nil {
				projID = job.ProjectID.String()
			}
			schedID := "-"
			if job.ScheduleID != nil {
				schedID = job.ScheduleID.String()
			}
			progressStr := "{}"
			if len(job.ProgressJSON) > 0 {
				progressStr = string(job.ProgressJSON)
			}

			if _, err := fmt.Fprintf(out, "id: %s\n", job.ID.String()); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "type: %s\n", job.JobType); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "status: %s\n", job.Status); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "project_id: %s\n", projID); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "schedule_id: %s\n", schedID); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "attempts: %d/%d\n", job.AttemptCount, job.MaxAttempts); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "progress: %s\n", progressStr); err != nil {
				return err
			}
			if job.ErrorCode != nil && *job.ErrorCode != "" {
				if _, err := fmt.Fprintf(out, "error_code: %s\n", *job.ErrorCode); err != nil {
					return err
				}
			}
			if job.ErrorMessage != nil && *job.ErrorMessage != "" {
				if _, err := fmt.Fprintf(out, "error_message: %s\n", *job.ErrorMessage); err != nil {
					return err
				}
			}
			if job.NextPollAt != nil {
				if _, err := fmt.Fprintf(out, "next_poll_at: %s\n", job.NextPollAt.UTC().Format(time.RFC3339)); err != nil {
					return err
				}
			}
			if job.CancelRequestedAt != nil {
				if _, err := fmt.Fprintf(out, "cancel_requested_at: %s\n", job.CancelRequestedAt.UTC().Format(time.RFC3339)); err != nil {
					return err
				}
			}
			if job.StartedAt != nil {
				if _, err := fmt.Fprintf(out, "started_at: %s\n", job.StartedAt.UTC().Format(time.RFC3339)); err != nil {
					return err
				}
			}
			if job.FinishedAt != nil {
				if _, err := fmt.Fprintf(out, "finished_at: %s\n", job.FinishedAt.UTC().Format(time.RFC3339)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(out, "created_at: %s\n", job.CreatedAt.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "updated_at: %s\n", job.UpdatedAt.UTC().Format(time.RFC3339)); err != nil {
				return err
			}

			if showSteps {
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
				tw := newTabWriter(out)
				if _, err := fmt.Fprintln(tw, "STEP_KEY\tKIND\tSTATUS\tATTEMPTS/MAX"); err != nil {
					return err
				}
				for _, st := range steps {
					if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\n",
						st.StepKey,
						st.StepKind,
						st.Status,
						st.Attempts,
						st.MaxRetries,
					); err != nil {
						return err
					}
				}
				return tw.Flush()
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&showSteps, "steps", false, "Include idempotent job_steps ledger table in text output")
	return cmd
}

func newJobsCancelCmd(gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <job-id>",
		Short: "Cancel a queued/sleeping job or request cooperative cancellation on a running job",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobID, err := parseUUIDArg(args[0], "job-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServices(ctx, cmd, gf)
			if err != nil {
				return err
			}
			defer svcs.Close()

			job, err := svcs.jobsEngine.Cancel(ctx, jobID)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{
					"job": job,
				})
			}

			cancelTS := "-"
			if job.CancelRequestedAt != nil {
				cancelTS = job.CancelRequestedAt.UTC().Format(time.RFC3339)
			}
			_, err = fmt.Fprintf(out, "Job %s -> %s (cancel_requested_at=%s)\n",
				job.ID.String(),
				job.Status,
				cancelTS,
			)
			return err
		},
	}
}
