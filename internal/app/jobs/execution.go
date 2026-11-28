package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

// Execution provides durable checkpointing, idempotent step recording, live progress
// publication, finalizing transition, and cancellation inspection to a running Handler.
type Execution struct {
	pool       *pgxpool.Pool
	mu         sync.RWMutex
	job        Job
	leaseOwner string
	broker     EventPublisher
	nowFn      func() time.Time
}

func newExecution(pool *pgxpool.Pool, job Job, leaseOwner string, broker EventPublisher, nowFn func() time.Time) *Execution {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Execution{
		pool:       pool,
		job:        cloneJobSnapshot(job),
		leaseOwner: leaseOwner,
		broker:     broker,
		nowFn:      nowFn,
	}
}

// Job returns a thread-safe snapshot of the currently executing Job.
func (e *Execution) Job() Job {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return cloneJobSnapshot(e.job)
}

// RecordIdempotentStep executes fn under the 4-branch FOR UPDATE short-transaction protocol:
//   - Completed step: returns cached output with Replayed = true without invoking fn.
//   - Running step: fails closed with domain.ErrPaidStepUncertain for paid_submission;
//     otherwise retries up to max_retries or fails with domain.ErrStepRetriesExhausted.
//   - Failed step: fails with domain.ErrStepRetriesExhausted for paid_submission or
//     when attempts > max_retries; otherwise retries.
//   - Missing step: inserts status = 'running' and COMMITS before invoking fn outside any tx.
func (e *Execution) RecordIdempotentStep(
	ctx context.Context,
	opts StepOptions,
	fn func(context.Context) (json.RawMessage, error),
) (StepResult, error) {
	stepKey := strings.TrimSpace(postgres.SanitizeNUL(opts.Key))
	if n := utf8.RuneCountInString(stepKey); n < 1 || n > 200 {
		return StepResult{}, fmt.Errorf("%w: step key must be 1..200 characters", domain.ErrValidation)
	}

	kind := opts.Kind
	if kind == "" {
		kind = StepKindGeneral
	}
	if !kind.IsValid() {
		return StepResult{}, fmt.Errorf("%w: invalid step kind %q", domain.ErrValidation, kind)
	}
	if opts.MaxRetries < 0 {
		return StepResult{}, fmt.Errorf("%w: step max_retries must be >= 0", domain.ErrValidation)
	}
	if kind == StepKindPaidSubmission && opts.MaxRetries != 0 {
		return StepResult{}, fmt.Errorf("%w: paid_submission step requires max_retries = 0", domain.ErrValidation)
	}
	if fn == nil {
		return StepResult{}, fmt.Errorf("%w: step function must not be nil", domain.ErrValidation)
	}

	jobID := e.jobID()

	// Phase 1: short FOR UPDATE transaction to inspect or create the step row.
	// Retry once only if a concurrent insert races on the (job_id, step_key) unique key.
	var stepID uuid.UUID
	var attempts int
	for attemptInsert := 0; attemptInsert < 2; attemptInsert++ {
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			return StepResult{}, fmt.Errorf("jobs: begin step tx: %w", err)
		}

		var (
			rowID         uuid.UUID
			rowKindStr    string
			rowStatus     string
			rowAttempts   int
			rowMaxRetries int
			rowOutput     []byte
		)
		err = tx.QueryRow(ctx, `
			SELECT id, step_kind, status, attempts, max_retries, output_json
			FROM public.job_steps
			WHERE job_id = $1 AND step_key = $2
			FOR UPDATE
		`, jobID, stepKey).Scan(&rowID, &rowKindStr, &rowStatus, &rowAttempts, &rowMaxRetries, &rowOutput)

		now := e.nowFn().UTC()

		switch {
		case err == nil:
			rowKind := StepKind(rowKindStr)
			switch rowStatus {
			case StepStatusCompleted, StepStatusSkipped:
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return StepResult{}, fmt.Errorf("jobs: commit step replay tx: %w", commitErr)
				}
				return StepResult{
					Output:   cloneRawJSON(rowOutput),
					Replayed: true,
					Attempts: rowAttempts,
				}, nil

			case StepStatusRunning:
				if rowKind == StepKindPaidSubmission || kind == StepKindPaidSubmission {
					if commitErr := tx.Commit(ctx); commitErr != nil {
						return StepResult{}, fmt.Errorf("jobs: commit uncertain paid step tx: %w", commitErr)
					}
					return StepResult{}, fmt.Errorf("%w: paid_submission step %q found in running state", domain.ErrPaidStepUncertain, stepKey)
				}
				if rowAttempts > rowMaxRetries {
					if _, uerr := tx.Exec(ctx, `
						UPDATE public.job_steps
						SET status = 'failed',
						    error_message = 'step retries exhausted',
						    finished_at = $2
						WHERE id = $1
					`, rowID, now); uerr != nil {
						_ = tx.Rollback(ctx)
						return StepResult{}, mapPGError(uerr)
					}
					if commitErr := tx.Commit(ctx); commitErr != nil {
						return StepResult{}, fmt.Errorf("jobs: commit exhausted running step tx: %w", commitErr)
					}
					return StepResult{}, fmt.Errorf("%w: step %q attempts=%d max_retries=%d", domain.ErrStepRetriesExhausted, stepKey, rowAttempts, rowMaxRetries)
				}
				if uerr := tx.QueryRow(ctx, `
					UPDATE public.job_steps
					SET attempts = attempts + 1,
					    started_at = $2
					WHERE id = $1
					RETURNING attempts
				`, rowID, now).Scan(&attempts); uerr != nil {
					_ = tx.Rollback(ctx)
					return StepResult{}, mapPGError(uerr)
				}
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return StepResult{}, fmt.Errorf("jobs: commit retry running step tx: %w", commitErr)
				}
				stepID = rowID
				goto executeStep

			case StepStatusFailed:
				if rowKind == StepKindPaidSubmission || kind == StepKindPaidSubmission || rowAttempts > rowMaxRetries {
					if commitErr := tx.Commit(ctx); commitErr != nil {
						return StepResult{}, fmt.Errorf("jobs: commit exhausted failed step tx: %w", commitErr)
					}
					return StepResult{}, fmt.Errorf("%w: step %q failed with attempts=%d max_retries=%d", domain.ErrStepRetriesExhausted, stepKey, rowAttempts, rowMaxRetries)
				}
				if uerr := tx.QueryRow(ctx, `
					UPDATE public.job_steps
					SET status = 'running',
					    attempts = attempts + 1,
					    error_message = NULL,
					    finished_at = NULL,
					    started_at = $2
					WHERE id = $1
					RETURNING attempts
				`, rowID, now).Scan(&attempts); uerr != nil {
					_ = tx.Rollback(ctx)
					return StepResult{}, mapPGError(uerr)
				}
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return StepResult{}, fmt.Errorf("jobs: commit retry failed step tx: %w", commitErr)
				}
				stepID = rowID
				goto executeStep

			default:
				_ = tx.Rollback(ctx)
				return StepResult{}, fmt.Errorf("%w: unexpected step status %q", domain.ErrConflict, rowStatus)
			}

		case errors.Is(err, pgx.ErrNoRows):
			newID := uuid.New()
			_, insErr := tx.Exec(ctx, `
				INSERT INTO public.job_steps (
					id, job_id, step_key, step_kind, status, attempts, max_retries, started_at
				)
				VALUES ($1, $2, $3, $4, 'running', 1, $5, $6)
			`, newID, jobID, stepKey, string(kind), opts.MaxRetries, now)
			if insErr != nil {
				_ = tx.Rollback(ctx)
				var pgErr *pgconn.PgError
				if errors.As(insErr, &pgErr) && pgErr.Code == pgCodeUniqueViolation && attemptInsert == 0 {
					continue
				}
				return StepResult{}, mapPGError(insErr)
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return StepResult{}, fmt.Errorf("jobs: commit new step tx: %w", commitErr)
			}
			stepID = newID
			attempts = 1
			goto executeStep

		default:
			_ = tx.Rollback(ctx)
			return StepResult{}, mapPGError(err)
		}
	}

	return StepResult{}, fmt.Errorf("%w: concurrent step registration conflict for %q", domain.ErrConflict, stepKey)

executeStep:
	// Phase 2: execute fn(ctx) strictly outside any database transaction.
	out, fnErr := fn(ctx)

	// Phase 3: persist step completion or failure using a detached short timeout
	// so receipts from completed external calls are not lost if ctx cancels mid-persist.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedPersistTimeout)
	defer cancel()
	finishedAt := e.nowFn().UTC()

	if fnErr != nil {
		errMsg := postgres.SanitizeNUL(fnErr.Error())
		_, _ = e.pool.Exec(persistCtx, `
			UPDATE public.job_steps
			SET status = 'failed',
			    error_message = $2,
			    finished_at = $3
			WHERE id = $1
		`, stepID, errMsg, finishedAt)
		return StepResult{Attempts: attempts}, fnErr
	}

	normalizedOut, valErr := normalizeOptionalJSON(out, "output_json")
	if valErr != nil {
		errMsg := postgres.SanitizeNUL(valErr.Error())
		_, _ = e.pool.Exec(persistCtx, `
			UPDATE public.job_steps
			SET status = 'failed',
			    error_message = $2,
			    finished_at = $3
			WHERE id = $1
		`, stepID, errMsg, finishedAt)
		return StepResult{Attempts: attempts}, valErr
	}

	var outArg *string
	if normalizedOut != nil {
		s := string(normalizedOut)
		outArg = &s
	}
	if _, err := e.pool.Exec(persistCtx, `
		UPDATE public.job_steps
		SET status = 'completed',
		    output_json = $2::jsonb,
		    error_message = NULL,
		    finished_at = $3
		WHERE id = $1
	`, stepID, outArg, finishedAt); err != nil {
		return StepResult{Attempts: attempts}, mapPGError(err)
	}

	return StepResult{
		Output:   normalizedOut,
		Replayed: false,
		Attempts: attempts,
	}, nil
}

// SaveCheckpoint persists structured checkpoint JSON on the leased job row.
func (e *Execution) SaveCheckpoint(ctx context.Context, checkpoint any) error {
	var raw []byte
	var err error
	switch v := checkpoint.(type) {
	case nil:
		raw = []byte(`{}`)
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	default:
		raw, err = json.Marshal(v)
		if err != nil {
			return fmt.Errorf("%w: marshal checkpoint: %v", domain.ErrValidation, err)
		}
	}

	cleaned, err := normalizeJSONPayload(raw, "checkpoint_json")
	if err != nil {
		return err
	}

	now := e.nowFn().UTC()
	tag, err := e.pool.Exec(ctx, `
		UPDATE public.jobs
		SET checkpoint_json = $1::jsonb,
		    updated_at = $2
		WHERE id = $3 AND lease_owner = $4 AND status IN ('running', 'finalizing')
	`, string(cleaned), now, e.jobID(), e.leaseOwner)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: job lease lost while saving checkpoint", domain.ErrConflict)
	}

	e.mu.Lock()
	e.job.CheckpointJSON = cleaned
	e.job.UpdatedAt = now
	e.mu.Unlock()
	return nil
}

// PublishProgress persists progress_json on the leased job row and emits a job.progress SSE event.
func (e *Execution) PublishProgress(ctx context.Context, progress ProgressUpdate) error {
	progress.Phase = postgres.SanitizeNUL(progress.Phase)
	progress.Message = postgres.SanitizeNUL(progress.Message)

	raw, err := json.Marshal(progress)
	if err != nil {
		return fmt.Errorf("%w: marshal progress: %v", domain.ErrValidation, err)
	}
	cleaned := bytes.TrimSpace(postgres.SanitizeNULJSON(raw))

	now := e.nowFn().UTC()
	tag, err := e.pool.Exec(ctx, `
		UPDATE public.jobs
		SET progress_json = $1::jsonb,
		    updated_at = $2
		WHERE id = $3 AND lease_owner = $4 AND status IN ('running', 'finalizing')
	`, string(cleaned), now, e.jobID(), e.leaseOwner)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: job lease lost while publishing progress", domain.ErrConflict)
	}

	e.mu.Lock()
	e.job.ProgressJSON = cloneRawJSON(cleaned)
	e.job.UpdatedAt = now
	snap := cloneJobSnapshot(e.job)
	e.mu.Unlock()

	if e.broker != nil {
		e.broker.Publish(EventJobProgress, jobEventPayload(snap))
	}
	return nil
}

// EnterFinalizing transitions the leased job into status = 'finalizing' and emits job.updated.
func (e *Execution) EnterFinalizing(ctx context.Context) error {
	now := e.nowFn().UTC()
	tag, err := e.pool.Exec(ctx, `
		UPDATE public.jobs
		SET status = 'finalizing',
		    updated_at = $1
		WHERE id = $2 AND lease_owner = $3 AND status IN ('running', 'finalizing')
	`, now, e.jobID(), e.leaseOwner)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: job lease lost while entering finalizing", domain.ErrConflict)
	}

	e.mu.Lock()
	e.job.Status = StatusFinalizing
	e.job.UpdatedAt = now
	snap := cloneJobSnapshot(e.job)
	e.mu.Unlock()

	if e.broker != nil {
		e.broker.Publish(EventJobUpdated, jobEventPayload(snap))
	}
	return nil
}

// IsCancelRequested checks whether cancel_requested_at has been set on the job row.
func (e *Execution) IsCancelRequested(ctx context.Context) (bool, error) {
	var cancelRequestedAt *time.Time
	err := e.pool.QueryRow(ctx, `SELECT cancel_requested_at FROM public.jobs WHERE id = $1`, e.jobID()).Scan(&cancelRequestedAt)
	if err != nil {
		return false, mapPGError(err)
	}
	return cancelRequestedAt != nil, nil
}

func (e *Execution) jobID() uuid.UUID {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.job.ID
}

func cloneJobSnapshot(j Job) Job {
	j.PayloadJSON = cloneRawJSON(j.PayloadJSON)
	j.CheckpointJSON = cloneRawJSON(j.CheckpointJSON)
	j.ProgressJSON = cloneRawJSON(j.ProgressJSON)
	j.ResultSummaryJSON = cloneRawJSON(j.ResultSummaryJSON)
	return j
}
