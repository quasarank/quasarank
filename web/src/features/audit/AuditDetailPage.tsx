import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  AlertTriangle,
  ArrowLeft,
  Clock,
  Loader2,
  ShieldAlert,
  Sparkles,
  StopCircle,
} from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import { Link, Navigate, useNavigate, useParams, useSearchParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import {
  UnauthorizedError,
  cancelAudit,
  fetchAuditSummary,
  subscribeAuditProgress,
  type AuditRecentPage,
  type AuditStatus,
} from '../../lib/api';
import { AUDIT_ERROR_CODE_LABELS, AUDIT_PHASE_LABELS } from './auditCatalog';
import { IssuesView } from './IssuesView';
import { LighthouseView } from './LighthouseView';
import { PageInspectorDrawer } from './PageInspectorDrawer';
import { PagesTable } from './PagesTable';

type AuditTab = 'issues' | 'pages' | 'performance';

const MAX_RECENT_PAGES = 50;

function parseTabParam(raw: string | null): AuditTab {
  if (raw === 'pages' || raw === 'performance' || raw === 'issues') {
    return raw;
  }
  return 'issues';
}

function statusPillClass(status: AuditStatus): string {
  switch (status) {
    case 'running':
      return 'bg-blue-50 text-blue-700 ring-blue-600/20';
    case 'completed':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
    case 'failed':
      return 'bg-red-50 text-red-700 ring-red-600/20';
    case 'cancelled':
      return 'bg-slate-100 text-slate-700 ring-slate-500/20';
  }
}

export function AuditDetailPage() {
  const { projectId, auditId, pageId } = useParams<{
    projectId: string;
    auditId: string;
    pageId?: string;
  }>();
  const [searchParams, setSearchParams] = useSearchParams();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { sseStatus, isAuthenticated } = useWorkspace();

  const resolvedProjectId = projectId ?? '';
  const resolvedAuditId = auditId ?? '';
  const activeTab = parseTabParam(searchParams.get('tab'));

  const [recentPages, setRecentPages] = useState<AuditRecentPage[]>([]);
  // undefined = no SSE audit.progress frame received yet; string | null = authoritative SSE state.
  const [sseCooldownUntil, setSseCooldownUntil] = useState<string | null | undefined>(undefined);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [cancelError, setCancelError] = useState<string | null>(null);

  useEffect(() => {
    setRecentPages([]);
    setSseCooldownUntil(undefined);
    setCancelError(null);
  }, [resolvedProjectId, resolvedAuditId]);

  useEffect(() => {
    if (sseStatus !== 'connected') {
      setSseCooldownUntil(undefined);
    }
  }, [sseStatus]);

  useEffect(() => {
    if (!resolvedProjectId || !resolvedAuditId) {
      return undefined;
    }
    return subscribeAuditProgress((event) => {
      if (event.auditId !== resolvedAuditId || event.projectId !== resolvedProjectId) {
        return;
      }
      if (event.status !== 'running') {
        setSseCooldownUntil(null);
      } else {
        setSseCooldownUntil(event.cooldownUntil);
      }
      if (event.recentPages.length > 0) {
        setRecentPages((prev) => {
          const seen = new Set<string>();
          const merged: AuditRecentPage[] = [];
          for (const item of [...event.recentPages].reverse()) {
            const key = `${item.url}|${item.crawledAt}`;
            if (!seen.has(key)) {
              seen.add(key);
              merged.push(item);
            }
          }
          for (const item of prev) {
            const key = `${item.url}|${item.crawledAt}`;
            if (!seen.has(key)) {
              seen.add(key);
              merged.push(item);
            }
            if (merged.length >= MAX_RECENT_PAGES) {
              break;
            }
          }
          return merged.slice(0, MAX_RECENT_PAGES);
        });
      }
    });
  }, [resolvedProjectId, resolvedAuditId]);

  const summaryQuery = useQuery({
    queryKey: ['audit', resolvedProjectId, resolvedAuditId],
    queryFn: () => fetchAuditSummary(resolvedProjectId, resolvedAuditId),
    enabled: isAuthenticated && resolvedProjectId.length > 0 && resolvedAuditId.length > 0,
    retry: false,
    refetchInterval: (query) => {
      const status = query.state.data?.audit.status;
      if (status === 'running' && sseStatus !== 'connected') {
        return 3000;
      }
      return false;
    },
  });

  const summary = summaryQuery.data;
  const audit = summary?.audit;

  const rawCooldownIso = useMemo(() => {
    if (audit?.status !== 'running') {
      return null;
    }
    if (sseCooldownUntil !== undefined) {
      return sseCooldownUntil;
    }
    const pausedUntilMs = audit.throttleState?.pausedUntil;
    if (pausedUntilMs && pausedUntilMs > 0) {
      return new Date(pausedUntilMs).toISOString();
    }
    return null;
  }, [audit?.status, audit?.throttleState?.pausedUntil, sseCooldownUntil]);

  const cooldownExpiresAtMs = useMemo(() => {
    if (!rawCooldownIso) {
      return null;
    }
    const parsed = Date.parse(rawCooldownIso);
    return Number.isNaN(parsed) ? null : parsed;
  }, [rawCooldownIso]);

  useEffect(() => {
    if (cooldownExpiresAtMs === null) {
      return undefined;
    }
    const current = Date.now();
    setNowMs(current);
    if (cooldownExpiresAtMs <= current) {
      return undefined;
    }
    const interval = window.setInterval(() => {
      const tickNow = Date.now();
      setNowMs(tickNow);
      if (cooldownExpiresAtMs <= tickNow) {
        window.clearInterval(interval);
      }
    }, 1000);
    return () => {
      window.clearInterval(interval);
    };
  }, [cooldownExpiresAtMs]);

  const effectiveCooldownIso =
    rawCooldownIso !== null && cooldownExpiresAtMs !== null && cooldownExpiresAtMs > nowMs
      ? rawCooldownIso
      : null;

  const cancelMutation = useMutation({
    mutationFn: () => cancelAudit(resolvedProjectId, resolvedAuditId),
    onSuccess: () => {
      setCancelError(null);
      setSseCooldownUntil(null);
      void queryClient.invalidateQueries({
        queryKey: ['audit', resolvedProjectId, resolvedAuditId],
      });
      void queryClient.invalidateQueries({ queryKey: ['audits', resolvedProjectId] });
      void queryClient.invalidateQueries({ queryKey: ['jobs'] });
    },
    onError: (error) => {
      setCancelError(error instanceof Error ? error.message : 'Unable to cancel audit.');
    },
  });

  const issueCounts = useMemo(() => {
    const counts = { critical: 0, warning: 0, info: 0 };
    for (const group of summary?.issueGroups ?? []) {
      counts[group.severity] += group.count;
    }
    return counts;
  }, [summary?.issueGroups]);

  const diagnostics = useMemo(() => {
    const byType = new Map<string, number>();
    for (const group of summary?.issueGroups ?? []) {
      byType.set(group.issueType, group.count);
    }
    const blockedCount = Math.max(
      byType.get('blocked-page') ?? 0,
      summary?.fetchClassCounts.blocked ?? 0,
    );
    const jsShellCount = byType.get('javascript-rendering-suspected') ?? 0;
    const rateLimitedCount = Math.max(
      byType.get('rate-limited-page') ?? 0,
      summary?.fetchClassCounts.rate_limited ?? 0,
    );
    const crawlRateLimited = (byType.get('crawl-rate-limited') ?? 0) > 0;
    const partialStopReasons: string[] = [];
    if ((byType.get('crawl-page-limit') ?? 0) > 0) {
      partialStopReasons.push('page limit');
    }
    if ((byType.get('crawl-time-limit') ?? 0) > 0) {
      partialStopReasons.push('22-hour rendered time limit');
    }
    if ((byType.get('crawl-credits-exhausted') ?? 0) > 0) {
      partialStopReasons.push('render credit limit');
    }

    return {
      blockedCount,
      jsShellCount,
      hasRateLimit: crawlRateLimited || rateLimitedCount > 0,
      rateLimitedCount,
      crawlRateLimited,
      partialStopReasons,
    };
  }, [summary?.issueGroups, summary?.fetchClassCounts]);

  if (!resolvedProjectId || !resolvedAuditId) {
    return <Navigate to="/projects" replace />;
  }

  const listHref = `/projects/${encodeURIComponent(resolvedProjectId)}/audits`;
  const detailBaseHref = `/projects/${encodeURIComponent(resolvedProjectId)}/audits/${encodeURIComponent(resolvedAuditId)}`;

  function handleTabSelect(nextTab: AuditTab) {
    if (pageId) {
      void navigate(`${detailBaseHref}?tab=${nextTab}`);
      return;
    }
    setSearchParams({ tab: nextTab });
  }

  function handleInspectPage(targetPageId: string) {
    void navigate(
      `${detailBaseHref}/pages/${encodeURIComponent(targetPageId)}?tab=${activeTab}`,
    );
  }

  function handleCloseInspector() {
    void navigate(`${detailBaseHref}?tab=${activeTab}`);
  }

  const loadError =
    summaryQuery.isError && !(summaryQuery.error instanceof UnauthorizedError)
      ? summaryQuery.error instanceof Error
        ? summaryQuery.error.message
        : 'Unable to load site audit.'
      : null;

  const crawlPct =
    audit && audit.pagesTotal > 0
      ? Math.min(100, Math.round((audit.pagesCrawled / audit.pagesTotal) * 100))
      : 0;
  const lhDone = audit ? audit.lighthouseCompleted + audit.lighthouseFailed : 0;
  const lhPct =
    audit && audit.lighthouseTotal > 0
      ? Math.min(100, Math.round((lhDone / audit.lighthouseTotal) * 100))
      : 0;

  const cooldownRemainingSec = effectiveCooldownIso
    ? Math.max(0, Math.ceil((Date.parse(effectiveCooldownIso) - nowMs) / 1000))
    : 0;

  return (
    <div className="mx-auto max-w-6xl space-y-6 px-6 py-8">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="min-w-0">
          <Link
            to={listHref}
            className="inline-flex items-center gap-1 text-xs font-medium text-slate-600 hover:text-slate-900"
          >
            <ArrowLeft className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Back to Site Audits</span>
          </Link>
          <div className="mt-1.5 flex flex-wrap items-center gap-2.5">
            <h1 className="truncate font-mono text-lg font-semibold text-slate-900">
              {audit?.startUrl ?? 'Site Audit'}
            </h1>
            {audit && (
              <span
                className={`inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium capitalize ring-1 ring-inset ${statusPillClass(audit.status)}`}
              >
                {audit.status}
              </span>
            )}
          </div>
        </div>
      </div>

      {loadError && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          <div className="flex items-start gap-2">
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>Failed to load audit summary: {loadError}</span>
          </div>
          <button
            type="button"
            onClick={() => void summaryQuery.refetch()}
            className="rounded-md border border-red-300 bg-white px-3 py-1 text-xs font-medium text-red-700 hover:bg-red-50"
          >
            Retry
          </button>
        </div>
      )}

      {summaryQuery.isLoading && (
        <div className="flex items-center justify-center gap-3 rounded-xl border border-slate-200 bg-white px-6 py-12 text-sm text-slate-600 shadow-xs">
          <Loader2 className="h-5 w-5 animate-spin text-slate-700" aria-hidden="true" />
          <span>Loading audit details...</span>
        </div>
      )}

      {summary && audit && (
        <>
          {audit.status === 'running' && (
            <section
              data-testid="audit-progress-card"
              className="space-y-4 rounded-xl border border-blue-200 bg-white p-6 shadow-xs"
            >
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div className="flex items-center gap-2.5">
                  <Loader2 className="h-5 w-5 animate-spin text-blue-600" aria-hidden="true" />
                  <div>
                    <div className="flex items-center gap-2">
                      <h2 className="text-sm font-semibold text-slate-900">Audit in Progress</h2>
                      <span
                        data-testid="audit-phase-badge"
                        className="rounded-full bg-blue-50 px-2.5 py-0.5 text-xs font-medium text-blue-700 ring-1 ring-blue-600/20 ring-inset"
                      >
                        {AUDIT_PHASE_LABELS[audit.currentPhase]}
                      </span>
                    </div>
                    <p className="mt-0.5 text-xs text-slate-500">
                      {sseStatus === 'connected'
                        ? 'Streaming live updates over SSE.'
                        : 'SSE reconnecting - polling every 3s for progress.'}
                    </p>
                  </div>
                </div>

                <button
                  type="button"
                  disabled={cancelMutation.isPending}
                  onClick={() => cancelMutation.mutate()}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-red-200 bg-red-50 px-3 py-1.5 text-xs font-medium text-red-700 hover:bg-red-100 disabled:opacity-50"
                >
                  <StopCircle className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>{cancelMutation.isPending ? 'Cancelling...' : 'Cancel Audit'}</span>
                </button>
              </div>

              {cancelError && (
                <div
                  role="alert"
                  className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
                >
                  {cancelError}
                </div>
              )}

              <div className="space-y-2">
                <div className="flex items-center justify-between text-xs text-slate-700">
                  <span className="font-medium">Crawl Progress</span>
                  <span className="font-mono">
                    {audit.pagesCrawled} / {audit.pagesTotal} pages
                  </span>
                </div>
                <div
                  role="progressbar"
                  aria-label="Crawl progress"
                  aria-valuemin={0}
                  aria-valuemax={Math.max(1, audit.pagesTotal)}
                  aria-valuenow={audit.pagesCrawled}
                  className="h-2.5 w-full overflow-hidden rounded-full bg-slate-100"
                >
                  <div
                    className="h-full rounded-full bg-slate-900 transition-all duration-300"
                    style={{ width: `${crawlPct}%` }}
                  />
                </div>
              </div>

              {audit.lighthouseTotal > 0 && (
                <div className="space-y-2">
                  <div className="flex items-center justify-between text-xs text-slate-700">
                    <span className="font-medium">Lighthouse Sampling</span>
                    <span className="font-mono">
                      {lhDone} / {audit.lighthouseTotal} runs
                    </span>
                  </div>
                  <div
                    role="progressbar"
                    aria-label="Lighthouse progress"
                    aria-valuemin={0}
                    aria-valuemax={audit.lighthouseTotal}
                    aria-valuenow={lhDone}
                    className="h-2 w-full overflow-hidden rounded-full bg-slate-100"
                  >
                    <div
                      className="h-full rounded-full bg-indigo-600 transition-all duration-300"
                      style={{ width: `${lhPct}%` }}
                    />
                  </div>
                </div>
              )}

              {effectiveCooldownIso && (
                <div
                  role="status"
                  data-testid="audit-cooldown-banner"
                  className="flex items-start gap-2.5 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
                >
                  <Clock className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
                  <div>
                    <p className="font-semibold">
                      Rate limit (429) cooldown active
                      {cooldownRemainingSec > 0 ? ` (${cooldownRemainingSec}s remaining)` : ''}
                    </p>
                    <p className="mt-0.5 text-amber-800">
                      Pausing crawl requests until{' '}
                      <span className="font-mono">{effectiveCooldownIso}</span> to respect server
                      pacing.
                    </p>
                  </div>
                </div>
              )}

              <div className="space-y-2">
                <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                  Recent Pages
                </h3>
                <div
                  data-testid="recent-pages-list"
                  className="max-h-52 overflow-y-auto rounded-lg border border-slate-200 bg-slate-50"
                >
                  {recentPages.length === 0 ? (
                    <p className="px-3 py-4 text-center text-xs text-slate-500">
                      Waiting for crawled pages...
                    </p>
                  ) : (
                    <ul className="divide-y divide-slate-200">
                      {recentPages.map((rp) => (
                        <li
                          key={`${rp.url}|${rp.crawledAt}`}
                          className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs"
                        >
                          <div className="min-w-0 flex-1">
                            <div className="truncate font-mono text-slate-900">{rp.url}</div>
                            {rp.title && (
                              <div className="truncate text-[11px] text-slate-500">{rp.title}</div>
                            )}
                          </div>
                          <div className="flex shrink-0 items-center gap-1.5 font-mono text-[11px]">
                            <span className="rounded bg-white px-1.5 py-0.5 text-slate-700 ring-1 ring-slate-200 ring-inset">
                              {rp.statusCode ?? '-'}
                            </span>
                            <span className="rounded bg-slate-200/70 px-1.5 py-0.5 text-slate-700">
                              {rp.fetchClass}
                            </span>
                          </div>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              </div>
            </section>
          )}

          {audit.status === 'failed' && (
            <div
              role="alert"
              className="flex items-start gap-3 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-800"
            >
              <AlertCircle className="mt-0.5 h-5 w-5 shrink-0 text-red-600" aria-hidden="true" />
              <div>
                <p className="font-semibold">
                  Audit failed
                  {audit.errorCode
                    ? `: ${AUDIT_ERROR_CODE_LABELS[audit.errorCode]} (${audit.errorCode})`
                    : ''}
                </p>
                {audit.failedPhase && (
                  <p className="mt-0.5 text-xs">Failed phase: {audit.failedPhase}</p>
                )}
                {audit.errorDetail && <p className="mt-1 text-xs">{audit.errorDetail}</p>}
              </div>
            </div>
          )}

          {audit.status === 'cancelled' && (
            <div
              role="status"
              className="flex items-start gap-3 rounded-xl border border-slate-300 bg-slate-100 px-4 py-3 text-sm text-slate-800"
            >
              <StopCircle className="mt-0.5 h-5 w-5 shrink-0 text-slate-600" aria-hidden="true" />
              <div>
                <p className="font-semibold">Audit cancelled</p>
                <p className="mt-0.5 text-xs text-slate-600">
                  Crawl stopped early and temporary frontier state was cleaned up. Partial results
                  collected prior to cancellation remain viewable below.
                </p>
              </div>
            </div>
          )}

          {(audit.status !== 'running' || summary.pageCount > 0) && (
            <>
              <section
                data-testid="audit-kpi-bar"
                className="grid gap-3 sm:grid-cols-2 lg:grid-cols-5"
              >
                <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
                  <div className="text-xs font-medium text-slate-500">Pages Crawled</div>
                  <div className="mt-1 font-mono text-2xl font-semibold text-slate-900">
                    {summary.pageCount.toLocaleString('en-US')}
                  </div>
                </div>

                <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
                  <div className="text-xs font-medium text-slate-500">Total Issues</div>
                  <div className="mt-1 font-mono text-2xl font-semibold text-slate-900">
                    {summary.issueCount.toLocaleString('en-US')}
                  </div>
                  <div className="mt-1 flex items-center gap-1.5 text-[11px]">
                    <span className="text-red-700">{issueCounts.critical} critical</span>
                    <span className="text-slate-300">|</span>
                    <span className="text-amber-700">{issueCounts.warning} warn</span>
                    <span className="text-slate-300">|</span>
                    <span className="text-sky-700">{issueCounts.info} info</span>
                  </div>
                </div>

                <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
                  <div className="text-xs font-medium text-slate-500">Avg Response</div>
                  <div className="mt-1 font-mono text-2xl font-semibold text-slate-900">
                    {summary.averageResponseMs.toLocaleString('en-US')} ms
                  </div>
                </div>

                <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
                  <div className="text-xs font-medium text-slate-500">Fetch Health</div>
                  <div className="mt-1.5 grid grid-cols-2 gap-x-2 gap-y-1 font-mono text-xs text-slate-700">
                    <span>OK: {summary.fetchClassCounts.ok}</span>
                    <span>Blk: {summary.fetchClassCounts.blocked}</span>
                    <span>429: {summary.fetchClassCounts.rate_limited}</span>
                    <span>Err: {summary.fetchClassCounts.error}</span>
                  </div>
                </div>

                <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
                  <div className="text-xs font-medium text-slate-500">Canonical Host</div>
                  <div
                    className="mt-2 truncate font-mono text-sm font-semibold text-slate-900"
                    title={summary.canonicalHost}
                  >
                    {summary.canonicalHost || '-'}
                  </div>
                </div>
              </section>

              <div className="space-y-2.5">
                {diagnostics.blockedCount > 0 && (
                  <div
                    role="status"
                    data-testid="diagnostic-banner-blocked"
                    className="flex items-start gap-3 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-900"
                  >
                    <ShieldAlert
                      className="mt-0.5 h-4 w-4 shrink-0 text-red-600"
                      aria-hidden="true"
                    />
                    <div>
                      <p className="font-semibold">
                        Bot protection blocked {diagnostics.blockedCount} page(s)
                      </p>
                      <p className="mt-0.5 text-red-800">
                        Allowlist the Quasarank-Audit user agent in your WAF or bot-protection
                        rules, then re-run the audit.
                      </p>
                    </div>
                  </div>
                )}

                {diagnostics.jsShellCount > 0 && (
                  <div
                    role="status"
                    data-testid="diagnostic-banner-js-rendering"
                    className="flex items-start gap-3 rounded-xl border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
                  >
                    <Sparkles
                      className="mt-0.5 h-4 w-4 shrink-0 text-amber-600"
                      aria-hidden="true"
                    />
                    <div>
                      <p className="font-semibold">
                        JavaScript rendering suspected on {diagnostics.jsShellCount} page(s)
                      </p>
                      <p className="mt-0.5 text-amber-800">
                        Plain-HTML content checks and sitewide orphan detection were skipped for
                        detected SPA shells. Re-run with Render JavaScript enabled or enable
                        server-side rendering.
                      </p>
                    </div>
                  </div>
                )}

                {diagnostics.hasRateLimit && (
                  <div
                    role="status"
                    data-testid="diagnostic-banner-rate-limit"
                    className="flex items-start gap-3 rounded-xl border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
                  >
                    <Clock
                      className="mt-0.5 h-4 w-4 shrink-0 text-amber-600"
                      aria-hidden="true"
                    />
                    <div>
                      <p className="font-semibold">
                        {diagnostics.crawlRateLimited
                          ? 'Crawl stopped early due to HTTP 429 rate limiting'
                          : `HTTP 429 rate limiting affected ${diagnostics.rateLimitedCount} page(s)`}
                      </p>
                      <p className="mt-0.5 text-amber-800">
                        Allowlist Quasarank-Audit in your origin rate-limiting policy.
                      </p>
                    </div>
                  </div>
                )}

                {diagnostics.partialStopReasons.length > 0 && (
                  <div
                    role="status"
                    data-testid="diagnostic-banner-partial-crawl"
                    className="flex items-start gap-3 rounded-xl border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
                  >
                    <AlertTriangle
                      className="mt-0.5 h-4 w-4 shrink-0 text-amber-600"
                      aria-hidden="true"
                    />
                    <div>
                      <p className="font-semibold">
                        Partial crawl: stopped early ({diagnostics.partialStopReasons.join(', ')})
                      </p>
                      <p className="mt-0.5 text-amber-800">
                        Not every discovered URL was visited, so orphan page detection was skipped
                        to avoid false positives. Increase Max Pages or add exclude paths to cover
                        more of the site.
                      </p>
                    </div>
                  </div>
                )}
              </div>

              <div className="border-b border-slate-200">
                <div role="tablist" aria-label="Audit views" className="-mb-px flex gap-4">
                  <button
                    type="button"
                    role="tab"
                    aria-selected={activeTab === 'issues'}
                    onClick={() => handleTabSelect('issues')}
                    className={[
                      'border-b-2 px-1 py-2.5 text-sm font-medium transition-colors',
                      activeTab === 'issues'
                        ? 'border-slate-900 text-slate-900'
                        : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700',
                    ].join(' ')}
                  >
                    Issues ({summary.issueCount})
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={activeTab === 'pages'}
                    onClick={() => handleTabSelect('pages')}
                    className={[
                      'border-b-2 px-1 py-2.5 text-sm font-medium transition-colors',
                      activeTab === 'pages'
                        ? 'border-slate-900 text-slate-900'
                        : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700',
                    ].join(' ')}
                  >
                    Pages ({summary.pageCount})
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={activeTab === 'performance'}
                    onClick={() => handleTabSelect('performance')}
                    className={[
                      'border-b-2 px-1 py-2.5 text-sm font-medium transition-colors',
                      activeTab === 'performance'
                        ? 'border-slate-900 text-slate-900'
                        : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700',
                    ].join(' ')}
                  >
                    Performance
                  </button>
                </div>
              </div>

              {activeTab === 'issues' && (
                <IssuesView
                  key={`${resolvedProjectId}:${resolvedAuditId}`}
                  projectId={resolvedProjectId}
                  auditId={resolvedAuditId}
                  issueGroups={summary.issueGroups}
                  onInspectPage={handleInspectPage}
                />
              )}

              {activeTab === 'pages' && (
                <PagesTable
                  key={`${resolvedProjectId}:${resolvedAuditId}`}
                  projectId={resolvedProjectId}
                  auditId={resolvedAuditId}
                  onSelectPage={handleInspectPage}
                />
              )}

              {activeTab === 'performance' && (
                <LighthouseView
                  key={`${resolvedProjectId}:${resolvedAuditId}`}
                  projectId={resolvedProjectId}
                  audit={audit}
                  lighthouse={summary.lighthouse}
                />
              )}
            </>
          )}
        </>
      )}

      <PageInspectorDrawer
        projectId={resolvedProjectId}
        auditId={resolvedAuditId}
        pageId={pageId ?? null}
        isAuthenticated={isAuthenticated}
        onClose={handleCloseInspector}
      />
    </div>
  );
}
