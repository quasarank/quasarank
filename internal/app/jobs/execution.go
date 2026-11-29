package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// Execution provides durable checkpointing, idempotent step recording, live progress
// publication, finalizing transition, and cancellation inspection to a running Handler.
type Execution struct {
	store      Store
	mu         sync.RWMutex
	job        Job
	leaseOwner string
	broker     EventPublisher
	nowFn      func() time.Time
}

func newExecution(store Store, job Job, leaseOwner string, broker EventPublisher, nowFn func() time.Time) *Execution {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Execution{
		store:      store,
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

// RecordIdempotentStep executes fn under the 4-branch short-transaction protocol:
//   - Completed step: returns cached output with Replayed = true without invoking fn.
//   - Running step: fails closed with domain.ErrPaidStepUncertain for paid_submission;
//     otherwise retries up to max_retries or fails with domain.ErrStepRetriesExhausted.
//   - Failed step: fails with domain.ErrStepRetriesExhausted for paid_submission or
//     when attempts > max_retries; otherwise retries.
//   - Missing step: inserts status = 'running' and commits before invoking fn outside any tx.
func (e *Execution) RecordIdempotentStep(
	ctx context.Context,
	opts StepOptions,
	fn func(context.Context) (json.RawMessage, error),
) (StepResult, error) {
	stepKey := strings.TrimSpace(domain.SanitizeNUL(opts.Key))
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

	// Phase 1: short transaction to inspect or create the step row.
	decision, err := e.store.BeginIdempotentStep(ctx, e.jobID(), stepKey, kind, opts.MaxRetries, e.nowFn().UTC())
	if err != nil {
		return StepResult{}, err
	}
	if decision.Replayed {
		return StepResult{
			Output:   cloneRawJSON(decision.Output),
			Replayed: true,
			Attempts: decision.Attempts,
		}, nil
	}

	// Phase 2: execute fn(ctx) strictly outside any database transaction.
	out, fnErr := fn(ctx)

	// Phase 3: persist step completion or failure using a detached short timeout
	// so receipts from completed external calls are not lost if ctx cancels mid-persist.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedPersistTimeout)
	defer cancel()
	finishedAt := e.nowFn().UTC()

	if fnErr != nil {
		errMsg := domain.SanitizeNUL(fnErr.Error())
		_ = e.store.FailIdempotentStep(persistCtx, decision.StepID, errMsg, finishedAt)
		return StepResult{Attempts: decision.Attempts}, fnErr
	}

	normalizedOut, valErr := normalizeOptionalJSON(out, "output_json")
	if valErr != nil {
		errMsg := domain.SanitizeNUL(valErr.Error())
		_ = e.store.FailIdempotentStep(persistCtx, decision.StepID, errMsg, finishedAt)
		return StepResult{Attempts: decision.Attempts}, valErr
	}

	var outArg *string
	if normalizedOut != nil {
		s := string(normalizedOut)
		outArg = &s
	}
	if err := e.store.CompleteIdempotentStep(persistCtx, decision.StepID, outArg, finishedAt); err != nil {
		return StepResult{Attempts: decision.Attempts}, err
	}

	return StepResult{
		Output:   normalizedOut,
		Replayed: false,
		Attempts: decision.Attempts,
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
	if err := e.store.SaveCheckpoint(ctx, e.jobID(), e.leaseOwner, string(cleaned), now); err != nil {
		return err
	}

	e.mu.Lock()
	e.job.CheckpointJSON = cleaned
	e.job.UpdatedAt = now
	e.mu.Unlock()
	return nil
}

// PublishProgress persists progress_json on the leased job row and emits a job.progress SSE event.
func (e *Execution) PublishProgress(ctx context.Context, progress ProgressUpdate) error {
	progress.Phase = domain.SanitizeNUL(progress.Phase)
	progress.Message = domain.SanitizeNUL(progress.Message)

	raw, err := json.Marshal(progress)
	if err != nil {
		return fmt.Errorf("%w: marshal progress: %v", domain.ErrValidation, err)
	}
	cleaned := bytes.TrimSpace(domain.SanitizeNULJSON(raw))

	now := e.nowFn().UTC()
	if err := e.store.PublishProgress(ctx, e.jobID(), e.leaseOwner, string(cleaned), now); err != nil {
		return err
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
	if err := e.store.EnterFinalizing(ctx, e.jobID(), e.leaseOwner, now); err != nil {
		return err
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
	return e.store.IsCancelRequested(ctx, e.jobID())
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
