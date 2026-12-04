import {
  ApiError,
  RANK_TERMINAL_PHASES,
  type RankComparePeriod,
  type RankDevices,
  type RankProgressEvent,
  type RankRunStatus,
  type RankScheduleInterval,
} from '../../lib/api';
import { formatCount } from '../first-party/format';

/** Absent values (no position, no metric, no timestamp) print the em dash. */
export const DASH = '—';

export const COMPARE_PERIODS: readonly RankComparePeriod[] = ['1d', '7d', '30d', '90d'];

/** The live progress label for a rank.progress phase (Spec 5.2, D21). */
export function rankPhaseLabel(event: Pick<RankProgressEvent, 'phase' | 'poll_round'>): string {
  switch (event.phase) {
    case 'prepare':
      return 'Posting';
    case 'r1_post':
      return 'Submitting';
    case 'r1_poll':
      return `Polling round ${event.poll_round}`;
    case 'r2_retry':
      return 'Retrying SuspectMiss';
    case 'goto_unwrap':
      return 'Unwrapping /goto';
    case 'completed':
      return 'Completed';
    case 'partial':
      return 'Partial';
    case 'failed':
      return 'Failed';
    case 'cancelled':
      return 'Cancelled';
    default:
      return 'Checking rankings';
  }
}

export function isTerminalRankPhase(phase: string): boolean {
  return RANK_TERMINAL_PHASES.includes(phase);
}

/**
 * Reconciles the cached live rank.progress frame against the server's latest run.
 * The live frame wins only while the run is unknown or is the same active run. A
 * missed terminal frame (no Last-Event-ID replay) therefore never pins the pill.
 * stale marks an entry that is provably old and safe to clear: the same run has
 * finished, or a different run is now active (one active run per tracker). A
 * different finished run only hides the frame, because the frame may belong to
 * a newer run the results have not been refetched for yet.
 */
export function reconcileLiveProgress(
  live: RankProgressEvent | null,
  run: RankRunStatus | null,
): { live: RankProgressEvent | null; stale: boolean } {
  if (live === null || run === null) {
    return { live, stale: false };
  }
  const runActive = run.status === 'pending' || run.status === 'running';
  if (run.id === live.run_id) {
    return runActive ? { live, stale: false } : { live: null, stale: true };
  }
  return { live: null, stale: runActive };
}

export function devicesLabel(devices: RankDevices): string {
  switch (devices) {
    case 'both':
      return 'Desktop + Mobile';
    case 'desktop':
      return 'Desktop';
    case 'mobile':
      return 'Mobile';
  }
}

export function cadenceLabel(interval: RankScheduleInterval): string {
  switch (interval) {
    case 'manual':
      return 'Manual';
    case 'daily':
      return 'Daily';
    case 'weekly':
      return 'Weekly';
    case 'monthly':
      return 'Monthly';
  }
}

/** The default compare period: 1d for daily trackers, 30d for monthly, 7d otherwise. */
export function defaultCompareFor(interval: RankScheduleInterval): RankComparePeriod {
  if (interval === 'daily') {
    return '1d';
  }
  if (interval === 'monthly') {
    return '30d';
  }
  return '7d';
}

/** Formats an RFC 3339 timestamp as `YYYY-MM-DD HH:MM UTC`, or the em dash. */
export function formatUtc(value: string | null | undefined): string {
  if (!value) {
    return DASH;
  }
  const ms = Date.parse(value);
  if (Number.isNaN(ms)) {
    return DASH;
  }
  const iso = new Date(ms).toISOString();
  return `${iso.slice(0, 10)} ${iso.slice(11, 16)} UTC`;
}

/** Formats an RFC 3339 timestamp as `YYYY-MM-DD`, or the em dash. */
export function formatUtcDate(value: string | null | undefined): string {
  const text = formatUtc(value);
  return text === DASH ? DASH : text.slice(0, 10);
}

export function formatUsd4(value: number): string {
  return `$${value.toFixed(4)}`;
}

export function formatRankNumber(value: number | null | undefined): string {
  return value === null || value === undefined ? DASH : formatCount(value);
}

export function formatCpc(value: number | null | undefined): string {
  return value === null || value === undefined ? DASH : `$${value.toFixed(2)}`;
}

/** Rounds an estimate up to 4 decimals so the default max-cost guard never undercuts it. */
export function defaultMaxCost(estimatedUsd: number): number {
  return Math.ceil(estimatedUsd * 10000 - 1e-9) / 10000;
}

/** Minutes until next_poll_at, or null when it is absent or already past. */
export function minutesUntil(value: string | null | undefined, now = Date.now()): number | null {
  if (!value) {
    return null;
  }
  const ms = Date.parse(value);
  if (Number.isNaN(ms) || ms <= now) {
    return null;
  }
  return Math.ceil((ms - now) / 60000);
}

type RankErrorContext = 'trigger' | 'config' | 'keywords' | 'metrics' | 'estimate' | 'load';

/**
 * User copy for a rank API error. It keys off the error code only; raw
 * upstream text is never shown, except the server's own validation message.
 */
export function rankErrorCopy(err: unknown, context: RankErrorContext): string {
  if (!(err instanceof ApiError)) {
    return 'The request failed. Try again.';
  }
  switch (err.code) {
    case 'CONFLICT':
      return context === 'trigger'
        ? 'A rank check is already running for this tracker. Its progress refreshes live.'
        : 'A tracker for this domain and market already exists.';
    case 'BUDGET_EXCEEDED':
      return 'This would exceed the configured spend budget. Raise the max cost or the daily limit and try again.';
    case 'EXTERNAL_BALANCE_DEPLETED':
      return 'The search data provider account balance is depleted.';
    case 'UPSTREAM_UNAVAILABLE':
      return 'The search data provider is unavailable. Try again in a few minutes.';
    case 'EXTERNAL_AUTH_FAILED':
      return 'The search data provider rejected the configured credentials.';
    case 'EXTERNAL_NOT_CONFIGURED':
      return 'The search data provider is not configured.';
    case 'RATE_LIMITED':
      return 'The search data provider is rate limiting requests. Try again shortly.';
    case 'NOT_FOUND':
      return 'This tracker or keyword no longer exists.';
    case 'PAYLOAD_TOO_LARGE':
      return 'The request is too large. Send fewer keywords at once.';
    case 'VALIDATION_ERROR':
      return `The request was rejected: ${err.message}`;
    default:
      return `The request failed (${err.code}).`;
  }
}
