import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  BookmarkPlus,
  CheckCircle2,
  DollarSign,
  Info,
  Link2,
  Loader2,
  Search,
} from 'lucide-react';
import { useEffect, useMemo, useState, type FormEvent } from 'react';
import { Navigate, useParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import {
  UnauthorizedError,
  captureBacklinkSnapshot,
  estimateBacklinksSummary,
  fetchBacklinksSummary,
  listBacklinkSnapshots,
  type BacklinkSnapshot,
  type BacklinksEstimateResponse,
  type BacklinksScope,
  type BacklinksSummaryResponse,
} from '../../lib/api';
import { BacklinksTab } from './BacklinksTab';
import { BacklinksTrendCharts } from './BacklinksTrendCharts';
import { ReferringDomainsTab } from './ReferringDomainsTab';
import { SnapshotsHistoryTab } from './SnapshotsHistoryTab';
import { TopPagesTab } from './TopPagesTab';
import {
  formatBacklinksApiError,
  formatBacklinksNumber,
  formatBacklinksTimestamp,
  formatBacklinksUSD,
  validateBacklinksTarget,
} from './backlinksValidation';

type WorkbenchTab = 'backlinks' | 'referring_domains' | 'top_pages' | 'snapshots_history';

const SCOPE_OPTIONS: ReadonlyArray<{
  value: BacklinksScope;
  label: string;
  code: string;
  hint: string;
}> = [
  {
    value: 'subdomains',
    label: 'Domain + Subdomains',
    code: 'subdomains',
    hint: 'Apex domain and all subdomains',
  },
  {
    value: 'domain',
    label: 'Exact Host',
    code: 'domain',
    hint: 'Exact hostname only, excluding subdomains',
  },
  {
    value: 'subfolder',
    label: 'Subfolder Prefix',
    code: 'subfolder',
    hint: 'Requires non-root path prefix (e.g. /docs)',
  },
  {
    value: 'exact_url',
    label: 'Exact URL',
    code: 'exact_url',
    hint: 'Single page URL without ? or #',
  },
];

const DATA_TABS: ReadonlyArray<{ id: WorkbenchTab; label: string }> = [
  { id: 'backlinks', label: 'Backlinks' },
  { id: 'referring_domains', label: 'Referring Domains' },
  { id: 'top_pages', label: 'Top Pages' },
  { id: 'snapshots_history', label: 'Snapshots & History' },
];

interface BacklinksWorkbenchProps {
  projectId: string;
  defaultDomain: string;
  isAuthenticated: boolean;
}

function BacklinksWorkbench({
  projectId,
  defaultDomain,
  isAuthenticated,
}: BacklinksWorkbenchProps) {
  const queryClient = useQueryClient();

  const [targetInput, setTargetInput] = useState(defaultDomain);
  const [targetTouched, setTargetTouched] = useState(false);
  const [scope, setScope] = useState<BacklinksScope>('subdomains');
  const [activeTab, setActiveTab] = useState<WorkbenchTab>('backlinks');
  const [submitValidationError, setSubmitValidationError] = useState<string | null>(null);

  const [estimateResp, setEstimateResp] = useState<BacklinksEstimateResponse | null>(null);
  const [estimateError, setEstimateError] = useState<{ code: string; message: string } | null>(
    null,
  );

  const [overviewResp, setOverviewResp] = useState<BacklinksSummaryResponse | null>(null);
  const [analyzedQuery, setAnalyzedQuery] = useState<{
    rawTarget: string;
    scope: BacklinksScope;
  } | null>(null);
  const [overviewError, setOverviewError] = useState<{ code: string; message: string } | null>(
    null,
  );

  const [capturedSnapshot, setCapturedSnapshot] = useState<BacklinkSnapshot | null>(null);
  const [captureError, setCaptureError] = useState<{ code: string; message: string } | null>(null);

  useEffect(() => {
    if (!targetTouched && defaultDomain && targetInput !== defaultDomain) {
      setTargetInput(defaultDomain);
    }
  }, [defaultDomain, targetTouched, targetInput]);

  // Zero-cost saved snapshots query is the ONLY mount-time request.
  const snapshotsQuery = useQuery({
    queryKey: ['backlinks-snapshots', projectId],
    queryFn: () => listBacklinkSnapshots(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const liveValidation = useMemo(
    () => validateBacklinksTarget(targetInput, scope),
    [targetInput, scope],
  );

  const visibleValidationError =
    submitValidationError ??
    (targetInput.trim().length > 0 && !liveValidation.valid ? liveValidation.error : null);

  const estimateMutation = useMutation({
    mutationFn: (vars: { target: string; scope: BacklinksScope }) =>
      estimateBacklinksSummary(projectId, vars),
    onSuccess: (data) => {
      setEstimateResp(data);
      setEstimateError(null);
    },
    onError: (err) => {
      setEstimateError(formatBacklinksApiError(err));
    },
  });

  const summaryMutation = useMutation({
    mutationFn: (vars: { target: string; scope: BacklinksScope }) =>
      fetchBacklinksSummary(projectId, vars),
    onSuccess: (data, vars) => {
      setOverviewResp(data);
      setAnalyzedQuery({ rawTarget: vars.target, scope: data.overview.scope });
      setOverviewError(null);
      setCapturedSnapshot(null);
      setCaptureError(null);
    },
    onError: (err) => {
      setOverviewError(formatBacklinksApiError(err));
    },
  });

  const captureMutation = useMutation({
    mutationFn: (vars: { target: string; scope: BacklinksScope }) =>
      captureBacklinkSnapshot(projectId, vars),
    onSuccess: (data) => {
      setCapturedSnapshot(data.snapshot);
      setCaptureError(null);
      void queryClient.invalidateQueries({ queryKey: ['backlinks-snapshots', projectId] });
    },
    onError: (err) => {
      setCaptureError(formatBacklinksApiError(err));
    },
  });

  function handleTargetChange(nextValue: string) {
    setTargetInput(nextValue);
    setTargetTouched(true);
    setSubmitValidationError(null);
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleScopeChange(nextScope: BacklinksScope) {
    setScope(nextScope);
    setSubmitValidationError(null);
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleEstimate() {
    const check = validateBacklinksTarget(targetInput, scope);
    if (!check.valid) {
      setSubmitValidationError(check.error);
      return;
    }
    setSubmitValidationError(null);
    setEstimateError(null);
    estimateMutation.mutate({ target: targetInput.trim(), scope });
  }

  function handleAnalyzeSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const check = validateBacklinksTarget(targetInput, scope);
    if (!check.valid) {
      setSubmitValidationError(check.error);
      return;
    }
    setSubmitValidationError(null);
    setOverviewError(null);
    summaryMutation.mutate({ target: targetInput.trim(), scope });
  }

  function handleCaptureSnapshot() {
    if (!analyzedQuery || captureMutation.isPending) {
      return;
    }
    if (analyzedQuery.scope !== 'subdomains' && analyzedQuery.scope !== 'domain') {
      return;
    }
    setCaptureError(null);
    captureMutation.mutate({
      target: analyzedQuery.rawTarget,
      scope: analyzedQuery.scope,
    });
  }

  const snapshots = snapshotsQuery.data?.snapshots ?? [];
  const snapshotsError =
    snapshotsQuery.isError && !(snapshotsQuery.error instanceof UnauthorizedError)
      ? snapshotsQuery.error instanceof Error
        ? snapshotsQuery.error.message
        : 'Unable to load saved backlink snapshots.'
      : null;

  const overview = overviewResp?.overview ?? null;
  const summary = overview?.summary ?? null;
  const canCaptureSnapshot =
    overview !== null && (overview.scope === 'subdomains' || overview.scope === 'domain');

  return (
    <div className="mx-auto max-w-6xl space-y-6 px-6 py-8">
      <header className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <Link2 className="h-5 w-5 text-slate-700" aria-hidden="true" />
            <h1 className="text-xl font-semibold text-slate-900">Backlinks Intelligence</h1>
          </div>
          <p className="mt-1 text-sm text-slate-600">
            Profile B2B SaaS backlinks, referring domains, top linked pages, and retained snapshots
            with 4-scope targeting, server-side spam pushdown, and local USD budget guardrails.
          </p>
        </div>
        <span
          data-testid="backlinks-route"
          className="rounded-md border border-slate-200 bg-white px-2.5 py-1 font-mono text-[11px] text-slate-500"
        >
          Project {projectId}
        </span>
      </header>

      {/* Search Card */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <form onSubmit={handleAnalyzeSubmit} noValidate className="space-y-4">
          <div className="flex flex-wrap items-end gap-3">
            <div className="min-w-64 flex-1">
              <label
                htmlFor="backlinks-target-input"
                className="block text-xs font-medium text-slate-700"
              >
                Target Domain or URL
              </label>
              <input
                id="backlinks-target-input"
                type="text"
                value={targetInput}
                onChange={(e) => handleTargetChange(e.target.value)}
                placeholder="acme.example.com or https://acme.example.com/docs"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 font-mono text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                data-testid="backlinks-estimate-btn"
                disabled={estimateMutation.isPending}
                onClick={handleEstimate}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {estimateMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <DollarSign className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>Estimate Cost</span>
              </button>

              <button
                type="submit"
                data-testid="backlinks-analyze-btn"
                disabled={summaryMutation.isPending}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white shadow-xs hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {summaryMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Search className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>{summaryMutation.isPending ? 'Analyzing...' : 'Analyze Backlinks'}</span>
              </button>
            </div>
          </div>

          {/* 4-Scope Selector */}
          <div>
            <div className="text-xs font-medium text-slate-600">Target Scope</div>
            <div
              role="radiogroup"
              aria-label="Target scope"
              className="mt-1.5 grid gap-2 sm:grid-cols-2 lg:grid-cols-4"
            >
              {SCOPE_OPTIONS.map((opt) => {
                const selected = scope === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    role="radio"
                    aria-checked={selected}
                    onClick={() => handleScopeChange(opt.value)}
                    className={`rounded-lg border px-3 py-2 text-left transition-colors ${
                      selected
                        ? 'border-slate-900 bg-slate-900 text-white'
                        : 'border-slate-200 bg-slate-50/70 text-slate-800 hover:bg-slate-100'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs font-semibold">{opt.label}</span>
                      <span
                        className={`font-mono text-[10px] ${
                          selected ? 'text-slate-300' : 'text-slate-500'
                        }`}
                      >
                        {opt.code}
                      </span>
                    </div>
                    <div
                      className={`mt-0.5 text-[11px] ${
                        selected ? 'text-slate-200' : 'text-slate-500'
                      }`}
                    >
                      {opt.hint}
                    </div>
                  </button>
                );
              })}
            </div>
          </div>

          {visibleValidationError && (
            <div
              role="alert"
              data-testid="target-validation-error"
              className="flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
              <span>{visibleValidationError}</span>
            </div>
          )}

          {/* Pre-Flight USD Estimate Pill */}
          {estimateResp && (
            <div
              data-testid="backlinks-estimate-pill"
              className={`flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3.5 py-2 text-xs ${
                estimateResp.estimate.would_exceed_daily ||
                estimateResp.estimate.would_exceed_single_call
                  ? 'border-red-200 bg-red-50 text-red-800'
                  : 'border-emerald-200 bg-emerald-50/70 text-emerald-900'
              }`}
            >
              <div className="flex flex-wrap items-center gap-2">
                <DollarSign className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span className="font-semibold">Pre-flight Estimate:</span>
                <span className="font-mono font-semibold">
                  {formatBacklinksUSD(estimateResp.estimate.estimated_usd, 4)}
                </span>
                <span className="text-slate-500">|</span>
                <span>
                  Remaining daily budget:{' '}
                  <span className="font-mono font-semibold">
                    {formatBacklinksUSD(estimateResp.estimate.remaining_daily_usd, 2)}
                  </span>{' '}
                  / {formatBacklinksUSD(estimateResp.estimate.daily_limit_usd, 2)}
                </span>
              </div>
              {(estimateResp.estimate.would_exceed_daily ||
                estimateResp.estimate.would_exceed_single_call) && (
                <span className="font-semibold text-red-700">Exceeds configured USD cap</span>
              )}
            </div>
          )}

          {estimateError && (
            <div
              role="alert"
              data-testid="backlinks-estimate-error"
              className="flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
              <span>
                <span className="font-mono font-semibold">{estimateError.code}</span>:{' '}
                {estimateError.message}
              </span>
            </div>
          )}
        </form>
      </section>

      {overviewError && (
        <div
          role="alert"
          data-testid="backlinks-overview-error"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <div>
            <span className="font-mono font-semibold">{overviewError.code}</span>:{' '}
            <span>{overviewError.message}</span>
          </div>
        </div>
      )}

      {/* Overview KPIs & Pure-SVG Charts */}
      {overview && summary && (
        <section className="space-y-4" data-testid="backlinks-overview-section">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-sm font-semibold text-slate-900">
                Overview: <span className="font-mono">{overview.display_target}</span>
              </h2>
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] font-medium text-slate-700">
                {overview.scope}
              </span>
              {overview.cache_hit && (
                <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                  Cached
                </span>
              )}
              <span className="font-mono text-[11px] text-slate-500">
                Fetched {formatBacklinksTimestamp(overview.fetched_at)}
              </span>
            </div>

            {canCaptureSnapshot && (
              <button
                type="button"
                data-testid="capture-snapshot-btn"
                disabled={captureMutation.isPending}
                onClick={handleCaptureSnapshot}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {captureMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <BookmarkPlus className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>{captureMutation.isPending ? 'Capturing...' : 'Capture Snapshot'}</span>
              </button>
            )}
          </div>

          {capturedSnapshot && (
            <div
              role="status"
              data-testid="snapshot-captured-banner"
              className="flex items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-3.5 py-2 text-xs text-emerald-900"
            >
              <CheckCircle2 className="h-4 w-4 shrink-0 text-emerald-600" aria-hidden="true" />
              <span>
                Snapshot captured for <span className="font-mono">{capturedSnapshot.domain}</span>{' '}
                at {formatBacklinksTimestamp(capturedSnapshot.captured_at)}.
              </span>
            </div>
          )}

          {captureError && (
            <div
              role="alert"
              data-testid="snapshot-capture-error"
              className="flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2 text-xs text-red-800"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
              <span>
                <span className="font-mono font-semibold">{captureError.code}</span>:{' '}
                {captureError.message}
              </span>
            </div>
          )}

          {overview.scope === 'subfolder' && (
            <div
              role="status"
              data-testid="subfolder-overview-banner"
              className="flex items-start gap-2 rounded-lg border border-sky-200 bg-sky-50 px-4 py-3 text-xs text-sky-900"
            >
              <Info className="mt-0.5 h-4 w-4 shrink-0 text-sky-600" aria-hidden="true" />
              <span>
                Subfolder overview note: Rank, spam score, broken backlinks, new/lost deltas, and
                12-month trend charts are unavailable for subfolders. Backlinks and Referring
                Domains counts below reflect filtered backlink totals for{' '}
                <span className="font-mono font-semibold">{overview.display_target}</span>.
              </span>
            </div>
          )}

          {/* 6 KPI Cards */}
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-6">
            <div
              data-testid="kpi-rank"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-[11px] font-medium text-slate-500">Rank 0-100</div>
              <div className="mt-1.5 font-mono text-lg font-semibold text-slate-900">
                {summary.rank !== null ? `${summary.rank}` : 'N/A'}
              </div>
            </div>

            <div
              data-testid="kpi-backlinks"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-[11px] font-medium text-slate-500">Backlinks</div>
              <div className="mt-1.5 font-mono text-lg font-semibold text-slate-900">
                {formatBacklinksNumber(summary.backlinks)}
              </div>
            </div>

            <div
              data-testid="kpi-referring-domains"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-[11px] font-medium text-slate-500">Referring Domains</div>
              <div className="mt-1.5 font-mono text-lg font-semibold text-slate-900">
                {formatBacklinksNumber(summary.referring_domains)}
              </div>
            </div>

            <div
              data-testid="kpi-broken-backlinks"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-[11px] font-medium text-slate-500">Broken Backlinks</div>
              <div className="mt-1.5 font-mono text-lg font-semibold text-slate-900">
                {formatBacklinksNumber(summary.broken_backlinks)}
              </div>
            </div>

            <div
              data-testid="kpi-spam-score"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-[11px] font-medium text-slate-500">Spam Score</div>
              <div className="mt-1.5 font-mono text-lg font-semibold text-slate-900">
                {summary.spam_score !== null ? `${summary.spam_score}` : 'N/A'}
              </div>
            </div>

            <div
              data-testid="kpi-new-lost"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-[11px] font-medium text-slate-500">New / Lost</div>
              <div className="mt-1.5 font-mono text-sm font-semibold text-slate-900">
                {summary.new_backlinks !== null || summary.lost_backlinks !== null ? (
                  <span>
                    <span className="text-emerald-700">
                      +{formatBacklinksNumber(summary.new_backlinks)}
                    </span>{' '}
                    /{' '}
                    <span className="text-rose-600">
                      -{formatBacklinksNumber(summary.lost_backlinks)}
                    </span>
                  </span>
                ) : (
                  'N/A'
                )}
              </div>
              {(summary.new_referring_domains !== null ||
                summary.lost_referring_domains !== null) && (
                <div className="mt-0.5 font-mono text-[11px] text-slate-500">
                  +{formatBacklinksNumber(summary.new_referring_domains)} / -
                  {formatBacklinksNumber(summary.lost_referring_domains)} domains
                </div>
              )}
            </div>
          </div>

          {/* 12-Month Trend Charts for subdomains & domain */}
          {(overview.scope === 'subdomains' || overview.scope === 'domain') && (
            <BacklinksTrendCharts
              trends={overview.trends}
              newLostTrends={overview.new_lost_trends}
            />
          )}
        </section>
      )}

      {/* Four Data Tabs */}
      <section className="space-y-4">
        <div
          role="tablist"
          aria-label="Backlinks data views"
          className="flex flex-wrap gap-1 border-b border-slate-200"
        >
          {DATA_TABS.map((tab) => {
            const active = activeTab === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={active}
                onClick={() => setActiveTab(tab.id)}
                className={`-mb-px border-b-2 px-4 py-2.5 text-xs font-semibold transition-colors ${
                  active
                    ? 'border-slate-900 text-slate-900'
                    : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700'
                }`}
              >
                {tab.label}
              </button>
            );
          })}
        </div>

        <div role="tabpanel">
          {activeTab === 'backlinks' && (
            <BacklinksTab
              projectId={projectId}
              target={targetInput}
              scope={scope}
              targetValid={liveValidation.valid}
            />
          )}
          {activeTab === 'referring_domains' && (
            <ReferringDomainsTab
              projectId={projectId}
              target={targetInput}
              scope={scope}
              targetValid={liveValidation.valid}
            />
          )}
          {activeTab === 'top_pages' && (
            <TopPagesTab
              projectId={projectId}
              target={targetInput}
              scope={scope}
              targetValid={liveValidation.valid}
            />
          )}
          {activeTab === 'snapshots_history' && (
            <SnapshotsHistoryTab
              projectId={projectId}
              target={targetInput}
              scope={scope}
              targetValid={liveValidation.valid}
              snapshots={snapshots}
              snapshotsLoading={snapshotsQuery.isLoading}
              snapshotsError={snapshotsError}
            />
          )}
        </div>
      </section>
    </div>
  );
}

export function BacklinksPage() {
  const { projectId } = useParams<{ projectId: string }>();
  const { activeProject, projects, isAuthenticated } = useWorkspace();

  const resolvedProjectId = projectId ?? '';
  if (!resolvedProjectId) {
    return <Navigate to="/projects" replace />;
  }

  const routeProject =
    projects.find((project) => project.id === resolvedProjectId) ??
    (activeProject?.id === resolvedProjectId ? activeProject : null);

  return (
    <BacklinksWorkbench
      key={resolvedProjectId}
      projectId={resolvedProjectId}
      defaultDomain={routeProject?.domain ?? ''}
      isAuthenticated={isAuthenticated}
    />
  );
}
