import { AlertTriangle, Clock, Info, Loader2, Play, RefreshCw, Settings } from 'lucide-react';
import { useQueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useMemo, useState } from 'react';
import { useSearchParams } from 'react-router';
import {
  ApiError,
  rankQueryKeys,
  type RankComparePeriod,
  type RankConfigSummary,
  type RankDevice,
  type RankProgressEvent,
  type RankResultRow,
  type RankRunStatus,
} from '../../lib/api';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { CheckConfirmModal } from './CheckConfirmModal';
import { KeywordHistoryDrawer } from './KeywordHistoryDrawer';
import { RankTrackingHistoryMatrix } from './RankTrackingHistoryMatrix';
import { RankTrackingOverview } from './RankTrackingOverview';
import { RankTrackingTable } from './RankTrackingTable';
import {
  COMPARE_PERIODS,
  defaultCompareFor,
  formatUtc,
  isTerminalRankPhase,
  minutesUntil,
  rankErrorCopy,
  rankPhaseLabel,
  reconcileLiveProgress,
} from './rankFormat';
import {
  useRankKeywordMutations,
  useRankLiveProgress,
  useRankMatrix,
  useRankResults,
  useRankTrend,
  useRankTrigger,
} from './useRankTracking';

type Notice = { tone: 'info' | 'warn' | 'error'; message: string };

const NOTICE_CLASS: Readonly<Record<Notice['tone'], string>> = {
  info: 'border-blue-200 bg-blue-50 text-blue-800',
  warn: 'border-amber-200 bg-amber-50 text-amber-800',
  error: 'border-red-200 bg-red-50 text-red-700',
};

const SKIP_REASON_COPY: Readonly<Record<string, string>> = {
  active_job_in_flight: 'The last scheduled check was skipped because a check was already running.',
  no_keywords: 'The last scheduled check was skipped because the tracker had no keywords.',
  budget_exceeded: 'The last scheduled check was skipped because it would have exceeded the spend budget.',
};

function isRunActive(run: RankRunStatus | null): boolean {
  return run !== null && (run.status === 'pending' || run.status === 'running');
}

function ToggleGroup<T extends string>({
  label,
  options,
  value,
  onChange,
}: {
  label: string;
  options: ReadonlyArray<{ value: T; label: string }>;
  value: T;
  onChange: (value: T) => void;
}) {
  return (
    <div role="group" aria-label={label} className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5">
      {options.map((o) => (
        <button
          key={o.value}
          type="button"
          aria-pressed={value === o.value}
          onClick={() => onChange(o.value)}
          className={[
            'rounded-md px-2.5 py-1 text-xs font-medium transition-colors',
            value === o.value ? 'bg-slate-900 text-white shadow-xs' : 'text-slate-600 hover:text-slate-900',
          ].join(' ')}
        >
          {o.label}
        </button>
      ))}
    </div>
  );
}

/** The in-flight progress pill: the live rank.progress phase, else the run status. */
function ProgressPill({ run, live }: { run: RankRunStatus | null; live: RankProgressEvent | null }) {
  const liveActive = live !== null && !isTerminalRankPhase(live.phase);
  const nextPollAt = liveActive ? live.next_poll_at : null;
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!nextPollAt) {
      return undefined;
    }
    // Ticks the next-poll countdown; the stream itself drives every other update.
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, [nextPollAt]);

  if (!liveActive && !isRunActive(run)) {
    return null;
  }
  const label = liveActive ? rankPhaseLabel(live) : run?.status === 'pending' ? 'Queued' : 'Running';
  const checked = liveActive ? live.keywords_checked : (run?.keywords_checked ?? 0);
  const total = liveActive ? live.keywords_total : (run?.keywords_total ?? 0);
  const nextPollMinutes = minutesUntil(nextPollAt, now);
  return (
    <div
      role="status"
      data-testid="rank-progress-pill"
      className="inline-flex flex-wrap items-center gap-2 rounded-full border border-blue-200 bg-blue-50 px-3 py-1 text-xs font-medium text-blue-800"
    >
      <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
      <span>{label}</span>
      <span className="tabular-nums">
        {checked} / {total}
      </span>
      {nextPollMinutes !== null && <span className="text-blue-600">next poll in ~{nextPollMinutes} min</span>}
    </div>
  );
}

function RunBanners({ run, config }: { run: RankRunStatus | null; config: RankConfigSummary }) {
  const banner = 'flex items-start gap-2 rounded-lg border px-3 py-2 text-xs';
  const showError =
    run !== null &&
    (run.status === 'failed' || run.status === 'partial' || run.status === 'cancelled') &&
    run.error_message !== null;
  return (
    <div className="space-y-2">
      {showError && (
        <p role="alert" data-testid="rank-run-error" className={`${banner} ${NOTICE_CLASS.error}`}>
          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>
            The latest check {run.status === 'partial' ? 'finished partially' : run.status}: {run.error_message}
          </span>
        </p>
      )}
      {run?.is_delayed && (
        <p role="alert" data-testid="rank-delayed-banner" className={`${banner} ${NOTICE_CLASS.warn}`}>
          <Clock className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>
            This check is delayed: no keyword has been checked for over 60 minutes. Results appear as
            soon as the search data provider responds.
          </span>
        </p>
      )}
      {run?.maybe_stale && (
        <p role="alert" data-testid="rank-stale-banner" className={`${banner} ${NOTICE_CLASS.warn}`}>
          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>
            Results may be stale.{run.stale_reason ? ` ${run.stale_reason}` : ''}
          </span>
        </p>
      )}
      {run?.last_run_incomplete && (
        <p data-testid="rank-incomplete-banner" className={`${banner} ${NOTICE_CLASS.info}`}>
          <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>
            The last finished check was partial ({formatUtc(run.last_run_completed_at)}): some keywords
            were not checked.
          </span>
        </p>
      )}
      {config.last_skip_reason && (
        <p data-testid="rank-skip-banner" className={`${banner} ${NOTICE_CLASS.info}`}>
          <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>{SKIP_REASON_COPY[config.last_skip_reason] ?? 'The last scheduled check was skipped.'}</span>
        </p>
      )}
    </div>
  );
}

interface RankTrackerPanelProps {
  projectId: string;
  config: RankConfigSummary;
  enabled: boolean;
  onEdit: () => void;
}

/** One tracker: header, run banners, live progress, distribution chart and table or matrix. */
export function RankTrackerPanel({ projectId, config, enabled, onEdit }: RankTrackerPanelProps) {
  const [compare, setCompare] = useState<RankComparePeriod>(() => defaultCompareFor(config.schedule_interval));
  const [device, setDevice] = useState<RankDevice>(config.devices === 'mobile' ? 'mobile' : 'desktop');
  const [view, setView] = useState<'table' | 'history'>('table');
  const [sinceDays, setSinceDays] = useState(365);
  const [runLimit, setRunLimit] = useState(12);
  const [checkOpen, setCheckOpen] = useState(false);
  const [notice, setNotice] = useState<Notice | null>(null);
  const [searchParams, setSearchParams] = useSearchParams();
  const historyKeywordId = searchParams.get('keyword');

  const queryClient = useQueryClient();
  const activeDevice: RankDevice = config.devices === 'both' ? device : config.devices;
  const results = useRankResults(projectId, config.id, compare, enabled);
  const trend = useRankTrend(projectId, config.id, activeDevice, sinceDays, enabled);
  const matrix = useRankMatrix(projectId, config.id, activeDevice, runLimit, enabled && view === 'history');
  const storedLive = useRankLiveProgress(projectId, config.id);
  const { add, remove, pin, refreshMetrics } = useRankKeywordMutations(projectId, config.id);
  const trigger = useRankTrigger(projectId, config.id);

  const run = results.data?.run ?? null;
  const { live, stale: liveStale } = reconcileLiveProgress(storedLive, run);
  useEffect(() => {
    if (liveStale) {
      queryClient.setQueryData(rankQueryKeys.liveProgress(projectId, config.id), null);
    }
  }, [liveStale, queryClient, projectId, config.id]);
  const rows = useMemo(
    () => (results.data?.rows ?? []).filter((row) => row.device === activeDevice),
    [results.data, activeDevice],
  );
  const checkRunning = isRunActive(run) || (live !== null && !isTerminalRankPhase(live.phase));
  const lastSuccess = run?.last_successful_run_at ?? config.last_successful_run_at;

  const { mutateAsync: addAsync } = add;
  const { mutateAsync: pinAsync } = pin;
  const { mutateAsync: removeAsync } = remove;
  const handleAdd = useCallback(
    (keywords: string[], matchCase: boolean) => addAsync({ keywords, match_case: matchCase }),
    [addAsync],
  );
  const handlePin = useCallback(
    (keywordIds: string[], pinned: boolean) => pinAsync({ keywordIds, pinned }),
    [pinAsync],
  );
  const handleRemove = useCallback((keywordIds: string[]) => removeAsync(keywordIds), [removeAsync]);
  // The drawer state lives in the URL (`?keyword=<id>`), so a history view is a direct
  // link: it also opens keywords that are no longer tracked (Spec 5.2 item 4).
  const openHistory = useCallback(
    (keywordId: string) =>
      setSearchParams((prev) => {
        const next = new URLSearchParams(prev);
        next.set('config', config.id);
        next.set('keyword', keywordId);
        return next;
      }),
    [setSearchParams, config.id],
  );
  const closeHistory = useCallback(
    () =>
      setSearchParams((prev) => {
        const next = new URLSearchParams(prev);
        next.delete('keyword');
        return next;
      }),
    [setSearchParams],
  );
  const handleOpenHistory = useCallback((row: RankResultRow) => openHistory(row.keyword_id), [openHistory]);
  const historyKeywordText =
    historyKeywordId === null
      ? null
      : (results.data?.rows.find((r) => r.keyword_id === historyKeywordId)?.keyword ??
        matrix.data?.keywords.find((k) => k.keyword_id === historyKeywordId)?.keyword ??
        null);

  function handleConfirmCheck(maxCostUsd: number) {
    setNotice(null);
    trigger.mutate(
      { max_cost_usd: maxCostUsd },
      {
        onSuccess: () => {
          setCheckOpen(false);
          setNotice({ tone: 'info', message: 'Rank check started. Live progress appears above.' });
        },
        onError: (err) => {
          if (err instanceof ApiError && err.code === 'CONFLICT') {
            setCheckOpen(false);
            setNotice({ tone: 'warn', message: rankErrorCopy(err, 'trigger') });
          }
        },
      },
    );
  }

  function handleRefreshMetrics() {
    setNotice(null);
    refreshMetrics.mutate(
      {},
      {
        onSuccess: (res) =>
          setNotice({
            tone: res.degraded ? 'warn' : 'info',
            message: `Metrics refreshed: ${res.updated} updated, ${res.missing} without data${res.degraded ? ' (provider degraded)' : ''}.`,
          }),
        onError: (err) => setNotice({ tone: 'error', message: rankErrorCopy(err, 'metrics') }),
      },
    );
  }

  return (
    <section aria-label={`Tracker ${config.domain}`} className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
        <div className="space-y-0.5 text-xs text-slate-600">
          <p data-testid="rank-last-success">
            Last successful check: <span className="font-medium text-slate-900">{formatUtc(lastSuccess)}</span>
          </p>
          {config.schedule_interval !== 'manual' && (
            <p>
              Next scheduled check: <span className="font-medium text-slate-900">{formatUtc(config.next_check_at)}</span>
            </p>
          )}
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <ToggleGroup
            label="Compare period"
            options={COMPARE_PERIODS.map((p) => ({ value: p, label: p }))}
            value={compare}
            onChange={setCompare}
          />
          {config.devices === 'both' && (
            <ToggleGroup<RankDevice>
              label="Device"
              options={[
                { value: 'desktop', label: 'Desktop' },
                { value: 'mobile', label: 'Mobile' },
              ]}
              value={device}
              onChange={setDevice}
            />
          )}
          <button type="button" className={secondaryButtonClass} onClick={onEdit}>
            <Settings className="h-3.5 w-3.5" aria-hidden="true" />
            Edit tracker
          </button>
          <button
            type="button"
            className={secondaryButtonClass}
            disabled={refreshMetrics.isPending}
            onClick={handleRefreshMetrics}
          >
            <RefreshCw className={`h-3.5 w-3.5 ${refreshMetrics.isPending ? 'animate-spin' : ''}`} aria-hidden="true" />
            Refresh Metrics
          </button>
          <button
            type="button"
            className={primaryButtonClass}
            disabled={checkRunning}
            onClick={() => {
              trigger.reset();
              setCheckOpen(true);
            }}
          >
            <Play className="h-3.5 w-3.5" aria-hidden="true" />
            Check Now
          </button>
        </div>
      </div>

      <ProgressPill run={run} live={live} />
      {notice && (
        <p
          role="status"
          data-testid="rank-action-notice"
          className={`rounded-lg border px-3 py-2 text-xs ${NOTICE_CLASS[notice.tone]}`}
        >
          {notice.message}
        </p>
      )}
      <RunBanners run={run} config={config} />
      {results.isError && (
        <p role="alert" className={`rounded-lg border px-3 py-2 text-xs ${NOTICE_CLASS.error}`}>
          {rankErrorCopy(results.error, 'load')}
        </p>
      )}

      <RankTrackingOverview
        points={trend.data?.points ?? []}
        loading={trend.isLoading}
        sinceDays={sinceDays}
        onSinceDaysChange={setSinceDays}
      />

      <div className="space-y-3 rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex items-center justify-between gap-3">
          <h2 className="text-sm font-semibold text-slate-900">Keywords</h2>
          <ToggleGroup<'table' | 'history'>
            label="Results view"
            options={[
              { value: 'table', label: 'Table' },
              { value: 'history', label: 'History' },
            ]}
            value={view}
            onChange={setView}
          />
        </div>
        {view === 'table' ? (
          results.isLoading ? (
            <p className="flex items-center gap-2 py-6 text-sm text-slate-500">
              <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
              Loading results...
            </p>
          ) : (
            <RankTrackingTable
              rows={rows}
              domain={config.domain}
              device={activeDevice}
              busy={pin.isPending || remove.isPending}
              addPending={add.isPending}
              addError={add.error}
              actionError={pin.error ?? remove.error}
              onAdd={handleAdd}
              onPin={handlePin}
              onRemove={handleRemove}
              onOpenHistory={handleOpenHistory}
            />
          )
        ) : (
          <RankTrackingHistoryMatrix
            matrix={matrix.data}
            loading={matrix.isLoading}
            runLimit={runLimit}
            onRunLimitChange={setRunLimit}
            onOpenHistory={(kw) => openHistory(kw.id)}
          />
        )}
      </div>

      <CheckConfirmModal
        open={checkOpen}
        projectId={projectId}
        configId={config.id}
        domain={config.domain}
        pending={trigger.isPending}
        error={trigger.error instanceof ApiError && trigger.error.code === 'CONFLICT' ? null : trigger.error}
        onOpenChange={setCheckOpen}
        onConfirm={handleConfirmCheck}
      />
      <KeywordHistoryDrawer
        projectId={projectId}
        configId={config.id}
        keyword={historyKeywordId === null ? null : { id: historyKeywordId, keyword: historyKeywordText }}
        onClose={closeHistory}
      />
    </section>
  );
}
