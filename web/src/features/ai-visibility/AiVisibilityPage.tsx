import * as Dialog from '@radix-ui/react-dialog';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  AlertTriangle,
  Clock,
  Download,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  Settings,
  Sparkles,
  Upload,
  X,
} from 'lucide-react';
import { useCallback, useEffect, useState } from 'react';
import { useLocation, useNavigate, useParams, useSearchParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import {
  ApiError,
  UnauthorizedError,
  createAIVisExport,
  downloadAIVisExport,
  estimateAIVisCost,
  fetchAIVisResults,
  fetchAIVisSources,
  fetchAIVisTracker,
  fetchAIVisTrend,
  reEvaluateAIVisRun,
  startAIVisRun,
  type AIVisBrandedFilter,
  type AIVisCostEstimate,
  type AIVisProgressEvent,
  type AIVisSourceGroupBy,
  type AIVisSourceOwnership,
} from '../../lib/api';
import { AnswerEvidenceDrawer, formatEngineLabel } from './AnswerEvidenceDrawer';
import { BrandLookupTab } from './BrandLookupTab';
import { CitationsTab, CompetitorsTab } from './CompetitorsAndCitationsTabs';
import { PromptExplorerTab } from './PromptExplorerTab';
import { PromptResearchTab } from './PromptResearchTab';
import {
  GeneratePromptsModal,
  ImportPromptsCsvModal,
  PromptEditorModal,
  PromptsInventoryTab,
} from './PromptsInventoryTab';
import { TrackingSettingsModal } from './TrackingSettingsModal';
import { VisibilityTrendPanel } from './VisibilityTrendPanel';

type SuiteTab = 'tracking' | 'research' | 'explorer' | 'brand-lookup';
type TrackingSubView = 'prompts' | 'competitors' | 'citations';

const SUITE_TABS: readonly { id: SuiteTab; label: string }[] = [
  { id: 'tracking', label: 'Prompt Tracking' },
  { id: 'research', label: 'Prompt Research' },
  { id: 'explorer', label: 'Prompt Explorer' },
  { id: 'brand-lookup', label: 'Brand Lookup' },
];

function normalizeSuiteTab(raw: string | null): SuiteTab {
  if (raw === 'research' || raw === 'explorer' || raw === 'brand-lookup') {
    return raw;
  }
  return 'tracking';
}

function formatScheduleBadge(enabled: boolean, interval: string): string {
  if (!enabled) {
    return 'Paused';
  }
  switch (interval) {
    case 'daily':
      return 'Daily tracking';
    case 'monthly':
      return 'Monthly tracking';
    default:
      return 'Weekly tracking';
  }
}

function triggerExportDownload(content: string, fileName: string, contentType: string): void {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return;
  }
  if (typeof URL.createObjectURL !== 'function') {
    return;
  }
  const blob = new Blob([content], { type: contentType });
  const objectUrl = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = objectUrl;
  anchor.download = fileName;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  if (typeof URL.revokeObjectURL === 'function') {
    URL.revokeObjectURL(objectUrl);
  }
}

export function AiVisibilityPage() {
  const { projectId = '', promptId } = useParams<{ projectId: string; promptId?: string }>();
  const [searchParams, setSearchParams] = useSearchParams();
  const navigate = useNavigate();
  const location = useLocation();
  const queryClient = useQueryClient();
  const { isAuthenticated, activeProject } = useWorkspace();

  const activeTab = normalizeSuiteTab(searchParams.get('tab'));

  const [trendDays, setTrendDays] = useState<7 | 28 | 90>(7);
  const [brandedFilter, setBrandedFilter] = useState<AIVisBrandedFilter>('neutral');
  const [subView, setSubView] = useState<TrackingSubView>('prompts');
  const [competitorGap, setCompetitorGap] = useState(false);
  const [sourceGroupBy, setSourceGroupBy] = useState<AIVisSourceGroupBy>('url');
  const [sourceOwnership, setSourceOwnership] = useState<AIVisSourceOwnership>('all');

  const [settingsOpen, setSettingsOpen] = useState(false);
  const [addPromptOpen, setAddPromptOpen] = useState(false);
  const [generateOpen, setGenerateOpen] = useState(false);
  const [importCsvOpen, setImportCsvOpen] = useState(false);

  const [runConfirmOpen, setRunConfirmOpen] = useState(false);
  const [estimateLoading, setEstimateLoading] = useState(false);
  const [costEstimate, setCostEstimate] = useState<AIVisCostEstimate | null>(null);
  const [maxCostInput, setMaxCostInput] = useState('');
  const [startingRun, setStartingRun] = useState(false);
  const [runModalError, setRunModalError] = useState<{
    message: string;
    code?: string;
    runId?: string;
  } | null>(null);

  const [actionBanner, setActionBanner] = useState<{
    tone: 'error' | 'info';
    message: string;
  } | null>(null);
  const [reEvaluating, setReEvaluating] = useState(false);
  const [exportingFormat, setExportingFormat] = useState<'json' | 'csv' | null>(null);
  const [researchDegraded, setResearchDegraded] = useState(false);

  const trackerQuery = useQuery({
    queryKey: ['aivis', projectId, 'tracker'],
    queryFn: () => fetchAIVisTracker(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const isConfigured = trackerQuery.data?.configured === true;

  const resultsQuery = useQuery({
    queryKey: ['aivis', projectId, 'results', brandedFilter],
    queryFn: () =>
      fetchAIVisResults(projectId, {
        branded: brandedFilter,
        limit: 500,
      }),
    enabled: isAuthenticated && projectId.length > 0 && isConfigured && activeTab === 'tracking',
    retry: false,
  });

  const competitorGapResultsQuery = useQuery({
    queryKey: ['aivis', projectId, 'results', brandedFilter, 'competitor-gap'],
    queryFn: () =>
      fetchAIVisResults(projectId, {
        branded: brandedFilter,
        competitor_gap: true,
        limit: 500,
      }),
    enabled:
      isAuthenticated &&
      projectId.length > 0 &&
      isConfigured &&
      activeTab === 'tracking' &&
      subView === 'competitors' &&
      competitorGap,
    retry: false,
  });

  const trendQuery = useQuery({
    queryKey: ['aivis', projectId, 'trend', trendDays, brandedFilter],
    queryFn: () => fetchAIVisTrend(projectId, { days: trendDays, branded: brandedFilter }),
    enabled: isAuthenticated && projectId.length > 0 && isConfigured && activeTab === 'tracking',
    retry: false,
  });

  const sourcesQuery = useQuery({
    queryKey: [
      'aivis',
      projectId,
      'sources',
      sourceGroupBy,
      sourceOwnership,
      brandedFilter,
    ],
    queryFn: () =>
      fetchAIVisSources(projectId, {
        group_by: sourceGroupBy,
        ownership: sourceOwnership,
        branded: brandedFilter,
      }),
    enabled:
      isAuthenticated &&
      projectId.length > 0 &&
      isConfigured &&
      activeTab === 'tracking' &&
      subView === 'citations',
    retry: false,
  });

  const liveProgressQuery = useQuery<AIVisProgressEvent | null>({
    queryKey: ['aivis', projectId, 'live-progress'],
    queryFn: () => null,
    enabled: false,
    initialData: null,
  });

  const invalidateAllAIVis = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ['aivis', projectId] });
  }, [queryClient, projectId]);

  useEffect(() => {
    setActionBanner(null);
    setResearchDegraded(false);
  }, [projectId]);

  const handleTabChange = (nextTab: SuiteTab) => {
    const next = new URLSearchParams(searchParams);
    next.set('tab', nextTab);
    setSearchParams(next);
  };

  const handleOpenRunNow = async () => {
    setRunConfirmOpen(true);
    setEstimateLoading(true);
    setCostEstimate(null);
    setRunModalError(null);
    try {
      const res = await estimateAIVisCost(projectId);
      setCostEstimate(res.estimate);
      setMaxCostInput(String(res.estimate.run_now_cost_usd));
    } catch (err) {
      setRunModalError({
        message: err instanceof Error ? err.message : 'Unable to estimate run cost.',
        code: err instanceof ApiError ? err.code : undefined,
      });
    } finally {
      setEstimateLoading(false);
    }
  };

  const handleConfirmRun = async () => {
    const parsedMax = Number(maxCostInput);
    if (!Number.isFinite(parsedMax) || parsedMax <= 0) {
      setRunModalError({ message: 'Enter a valid max USD cost greater than 0.' });
      return;
    }
    setStartingRun(true);
    setRunModalError(null);
    try {
      const res = await startAIVisRun(projectId, { max_cost_usd: parsedMax });
      queryClient.setQueryData<AIVisProgressEvent | null>(
        ['aivis', projectId, 'live-progress'],
        null,
      );
      setRunConfirmOpen(false);
      setActionBanner({
        tone: 'info',
        message: `Run ${res.run.id} queued (${res.run.expected_count} observations).`,
      });
      invalidateAllAIVis();
    } catch (err) {
      if (err instanceof ApiError) {
        setRunModalError({
          message: err.message,
          code: err.code,
          runId: err.runId,
        });
      } else {
        setRunModalError({
          message: err instanceof Error ? err.message : 'Unable to start AI visibility run.',
        });
      }
    } finally {
      setStartingRun(false);
    }
  };

  const trackerState = trackerQuery.data;
  const tracker = trackerState?.tracker ?? null;
  const reportedRun = resultsQuery.data?.run ?? null;
  const activeOrNewestRun =
    trackerState?.recent_runs.find((r) => r.status === 'queued' || r.status === 'running') ??
    trackerState?.recent_runs[0] ??
    reportedRun;
  const latestRun = reportedRun ?? activeOrNewestRun;
  const rawLiveProgress = liveProgressQuery.data;
  const liveProgress =
    rawLiveProgress &&
    (!activeOrNewestRun || rawLiveProgress.run_id === activeOrNewestRun.id)
      ? rawLiveProgress
      : null;

  const handleReEvaluate = async () => {
    if (!latestRun) {
      return;
    }
    setActionBanner(null);
    setReEvaluating(true);
    try {
      const res = await reEvaluateAIVisRun(projectId, latestRun.id);
      setActionBanner({
        tone: 'info',
        message: `Re-evaluated ${res.evaluated_observations} observations offline using ${res.meta.evaluator_mode ?? res.run.evaluator_mode}.`,
      });
      invalidateAllAIVis();
    } catch (err) {
      setActionBanner({
        tone: 'error',
        message: err instanceof Error ? err.message : 'Re-evaluation failed.',
      });
    } finally {
      setReEvaluating(false);
    }
  };

  const handleExportRun = async (format: 'json' | 'csv') => {
    setActionBanner(null);
    setExportingFormat(format);
    try {
      const meta = await createAIVisExport(projectId, {
        ...(latestRun ? { run_id: latestRun.id } : {}),
        branded: brandedFilter,
        competitor_gap: subView === 'competitors' && competitorGap ? true : undefined,
        format,
      });
      const file = await downloadAIVisExport(projectId, meta.export_id);
      triggerExportDownload(
        file.content,
        file.fileName ?? `ai-visibility-${meta.export_id}.${format}`,
        file.contentType,
      );
    } catch (err) {
      setActionBanner({
        tone: 'error',
        message: err instanceof Error ? err.message : `Unable to export ${format.toUpperCase()}.`,
      });
    } finally {
      setExportingFormat(null);
    }
  };

  const isDegraded = Boolean(
    resultsQuery.data?.meta?.degraded ||
      trendQuery.data?.meta?.degraded ||
      reportedRun?.evaluator_degraded ||
      activeOrNewestRun?.evaluator_degraded ||
      liveProgress?.evaluator_degraded ||
      researchDegraded,
  );

  const progressExpected = liveProgress?.expected ?? activeOrNewestRun?.expected_count ?? 0;
  const progressAnswered = liveProgress?.answered ?? activeOrNewestRun?.answered_count ?? 0;
  const progressNoAnswer = liveProgress?.no_answer ?? activeOrNewestRun?.no_answer_count ?? 0;
  const progressFailed = liveProgress?.failed ?? activeOrNewestRun?.failed_count ?? 0;
  const progressPending = liveProgress?.pending ?? activeOrNewestRun?.pending_count ?? 0;
  const progressStatus = liveProgress?.status ?? activeOrNewestRun?.status ?? null;
  const progressPhase = liveProgress?.phase ?? null;
  const progressDeadline =
    liveProgress?.late_read_deadline_at ?? activeOrNewestRun?.late_read_deadline_at;

  const isDeadlineInFuture = Boolean(
    progressDeadline &&
      !Number.isNaN(Date.parse(progressDeadline)) &&
      Date.parse(progressDeadline) > Date.now(),
  );
  const showProgressBar =
    liveProgress !== null || progressStatus === 'queued' || progressStatus === 'running';
  const showLateReadNotice =
    progressPhase === 'late_read' ||
    (activeOrNewestRun?.trigger === 'scheduled' &&
      progressStatus === 'partial' &&
      progressFailed > 0 &&
      isDeadlineInFuture);
  const progressCompletedTotal = progressAnswered + progressNoAnswer + progressFailed;
  const progressPct =
    progressExpected > 0 ? Math.min(100, Math.round((progressCompletedTotal / progressExpected) * 100)) : 0;

  const targetBrand = trackerState?.brands.find((b) => b.is_target);
  const brandTitle =
    tracker?.target_brand_name ??
    targetBrand?.name ??
    activeProject?.brand_name ??
    activeProject?.name ??
    'Target Brand';
  const brandDomain =
    tracker?.target_brand_domain ?? targetBrand?.domain ?? activeProject?.domain ?? '';
  const defaultExplorerCountry = tracker?.country_code ?? activeProject?.default_country ?? 'US';
  const defaultExplorerBrand =
    tracker?.target_brand_name ??
    targetBrand?.name ??
    activeProject?.brand_name ??
    (activeProject?.name && activeProject.name !== 'Default' ? activeProject.name : '');
  const activeResearchKeyword = searchParams.get('keyword') ?? undefined;

  const trackerError =
    trackerQuery.isError && !(trackerQuery.error instanceof UnauthorizedError)
      ? trackerQuery.error instanceof Error
        ? trackerQuery.error.message
        : 'Unable to load AI visibility tracker.'
      : null;

  const trendError =
    trendQuery.isError && !(trendQuery.error instanceof UnauthorizedError)
      ? trendQuery.error instanceof Error
        ? trendQuery.error
        : new Error('Unable to load trend.')
      : null;

  const sourcesError =
    sourcesQuery.isError && !(sourcesQuery.error instanceof UnauthorizedError)
      ? sourcesQuery.error instanceof Error
        ? sourcesQuery.error
        : new Error('Unable to load cited sources.')
      : null;

  return (
    <div className="mx-auto max-w-7xl space-y-6 px-6 py-6">
      <header className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h1 className="text-xl font-semibold tracking-tight text-slate-900">AI Visibility</h1>
            <p className="mt-0.5 text-xs text-slate-500">
              B2B SaaS Generative Engine Optimization (GEO) tracking, evidence inspection, and
              citation intelligence.
            </p>
          </div>

          {isDegraded && (
            <span
              data-testid="degraded-badge"
              title="ai_visibility.evaluator (or content.semantic_processor) fell back from remote_api under fallback_local"
              className="inline-flex items-center gap-1.5 rounded-full border border-amber-300 bg-amber-50 px-3 py-1 text-xs font-semibold text-amber-800"
            >
              <AlertTriangle className="h-3.5 w-3.5 text-amber-600" aria-hidden="true" />
              <span>Degraded (Local Fallback)</span>
            </span>
          )}
        </div>

        <div
          role="tablist"
          aria-label="AI Visibility suite tabs"
          className="flex flex-wrap gap-1 border-b border-slate-200"
        >
          {SUITE_TABS.map((tab) => {
            const selected = activeTab === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={selected}
                onClick={() => handleTabChange(tab.id)}
                className={[
                  '-mb-px inline-flex items-center gap-1.5 border-b-2 px-4 py-2.5 text-sm font-medium transition-colors',
                  selected
                    ? 'border-slate-900 text-slate-900'
                    : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700',
                ].join(' ')}
              >
                <span>{tab.label}</span>
              </button>
            );
          })}
        </div>
      </header>

      {activeTab === 'research' ? (
        <PromptResearchTab
          projectId={projectId}
          isAuthenticated={isAuthenticated}
          activeKeyword={activeResearchKeyword}
          onTrackerChanged={invalidateAllAIVis}
          onDegradedChange={setResearchDegraded}
        />
      ) : activeTab === 'explorer' ? (
        <PromptExplorerTab
          projectId={projectId}
          defaultCountry={defaultExplorerCountry}
          defaultBrand={defaultExplorerBrand}
        />
      ) : activeTab === 'brand-lookup' ? (
        <BrandLookupTab projectId={projectId} defaultDomain={brandDomain} />
      ) : (
        <>
          {trackerQuery.isLoading && (
            <div className="flex items-center justify-center gap-2 py-12 text-sm text-slate-500">
              <Loader2 className="h-5 w-5 animate-spin" aria-hidden="true" />
              <span>Loading AI Visibility tracker...</span>
            </div>
          )}

          {trackerError && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{trackerError}</span>
            </div>
          )}

          {trackerState && !trackerState.configured && (
            <section
              data-testid="aivis-empty-state"
              className="rounded-xl border border-slate-200 bg-white p-10 text-center shadow-xs"
            >
              <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-xl bg-slate-100 text-slate-700">
                <Sparkles className="h-6 w-6" aria-hidden="true" />
              </div>
              <h2 className="mt-4 text-base font-semibold text-slate-900">
                Start tracking AI search visibility
              </h2>
              <p className="mx-auto mt-1.5 max-w-lg text-xs leading-relaxed text-slate-600">
                Monitor how ChatGPT, Gemini, Google AI Overview, Google AI Mode, Claude, and
                Perplexity mention and cite <span className="font-semibold">{brandTitle}</span>{' '}
                across your buyer prompts.
              </p>
              <div className="mt-6 flex flex-wrap items-center justify-center gap-2.5">
                <button
                  type="button"
                  onClick={() => setAddPromptOpen(true)}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800"
                >
                  <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Add prompts to track</span>
                </button>
                <button
                  type="button"
                  onClick={() => setGenerateOpen(true)}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-4 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
                >
                  <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Generate Prompts with AI</span>
                </button>
                <button
                  type="button"
                  onClick={() => setImportCsvOpen(true)}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-4 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
                >
                  <Upload className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Import CSV</span>
                </button>
              </div>
            </section>
          )}

          {trackerState && trackerState.configured && tracker && (
            <div className="space-y-6">
              <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
                <div className="flex flex-wrap items-start justify-between gap-4">
                  <div className="space-y-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-base font-semibold text-slate-900">{brandTitle}</span>
                      {brandDomain && (
                        <span className="font-mono text-xs text-slate-500">{brandDomain}</span>
                      )}
                      <span
                        className={[
                          'inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-xs font-medium',
                          tracker.enabled
                            ? 'bg-emerald-50 text-emerald-700'
                            : 'bg-slate-100 text-slate-600',
                        ].join(' ')}
                      >
                        <Clock className="h-3 w-3" aria-hidden="true" />
                        <span>{formatScheduleBadge(tracker.enabled, tracker.schedule_interval)}</span>
                      </span>
                    </div>

                    <div className="flex flex-wrap items-center gap-1.5">
                      {tracker.active_engines.map((engine) => (
                        <span
                          key={engine}
                          className="rounded-md border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-700"
                        >
                          {formatEngineLabel(engine)}
                        </span>
                      ))}
                      <span className="ml-1 text-[11px] text-slate-500">
                        Market: {tracker.country_code} / {tracker.language_code}
                      </span>
                    </div>
                  </div>

                  <div className="flex flex-wrap items-center gap-2">
                    <button
                      type="button"
                      onClick={() => setSettingsOpen(true)}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                    >
                      <Settings className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>Tracking Settings</span>
                    </button>

                    <button
                      type="button"
                      onClick={handleOpenRunNow}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800"
                    >
                      <Play className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>Run Now</span>
                    </button>

                    {latestRun && (
                      <button
                        type="button"
                        onClick={handleReEvaluate}
                        disabled={reEvaluating}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
                      >
                        {reEvaluating ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                        ) : (
                          <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
                        )}
                        <span>Re-evaluate</span>
                      </button>
                    )}

                    <button
                      type="button"
                      onClick={() => handleExportRun('json')}
                      disabled={exportingFormat !== null}
                      className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
                    >
                      <Download className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>Export JSON</span>
                    </button>

                    <button
                      type="button"
                      onClick={() => handleExportRun('csv')}
                      disabled={exportingFormat !== null}
                      className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
                    >
                      <Download className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>Export Run CSV</span>
                    </button>
                  </div>
                </div>

                {actionBanner && (
                  <div
                    role={actionBanner.tone === 'error' ? 'alert' : 'status'}
                    className={[
                      'mt-4 flex items-start gap-2 rounded-lg border px-3.5 py-2.5 text-xs',
                      actionBanner.tone === 'error'
                        ? 'border-red-200 bg-red-50 text-red-700'
                        : 'border-blue-200 bg-blue-50 text-blue-900',
                    ].join(' ')}
                  >
                    <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                    <span>{actionBanner.message}</span>
                  </div>
                )}

                {showProgressBar && (
                  <div
                    data-testid="aivis-progress-bar"
                    className="mt-4 rounded-lg border border-slate-200 bg-slate-50 p-3 text-xs"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span className="font-medium text-slate-800">
                        Run progress{progressPhase ? ` (${progressPhase})` : ''}:{' '}
                        {progressAnswered}/{progressExpected} answered
                      </span>
                      <span className="font-mono text-[11px] text-slate-500">
                        no answer: {progressNoAnswer} · failed: {progressFailed} · pending:{' '}
                        {progressPending}
                      </span>
                    </div>
                    <div className="mt-2 h-2 w-full overflow-hidden rounded-full bg-slate-200">
                      <div
                        className="h-full rounded-full bg-slate-900 transition-all"
                        style={{ width: `${progressPct}%` }}
                      />
                    </div>
                  </div>
                )}

                {showLateReadNotice && progressDeadline && (
                  <div
                    data-testid="late-read-backfill-notice"
                    className="mt-3 flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3.5 py-2 text-xs text-amber-900"
                  >
                    <Clock className="h-3.5 w-3.5 shrink-0 text-amber-600" aria-hidden="true" />
                    <span>
                      Backfilling missing answers until {progressDeadline}
                      {liveProgress?.late_read_round
                        ? ` (round ${liveProgress.late_read_round})`
                        : ''}
                    </span>
                  </div>
                )}
              </section>

              <VisibilityTrendPanel
                trend={trendQuery.data}
                isLoading={trendQuery.isLoading}
                error={trendError}
                days={trendDays}
                onDaysChange={setTrendDays}
                branded={brandedFilter}
              />

              <section className="space-y-4">
                <div
                  role="tablist"
                  aria-label="Prompt tracking views"
                  className="flex gap-1 border-b border-slate-200"
                >
                  <button
                    type="button"
                    role="tab"
                    aria-selected={subView === 'prompts'}
                    onClick={() => setSubView('prompts')}
                    className={[
                      '-mb-px border-b-2 px-4 py-2 text-xs font-semibold transition-colors',
                      subView === 'prompts'
                        ? 'border-slate-900 text-slate-900'
                        : 'border-transparent text-slate-500 hover:text-slate-700',
                    ].join(' ')}
                  >
                    Prompts Inventory
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={subView === 'competitors'}
                    onClick={() => setSubView('competitors')}
                    className={[
                      '-mb-px border-b-2 px-4 py-2 text-xs font-semibold transition-colors',
                      subView === 'competitors'
                        ? 'border-slate-900 text-slate-900'
                        : 'border-transparent text-slate-500 hover:text-slate-700',
                    ].join(' ')}
                  >
                    Competitors
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={subView === 'citations'}
                    onClick={() => setSubView('citations')}
                    className={[
                      '-mb-px border-b-2 px-4 py-2 text-xs font-semibold transition-colors',
                      subView === 'citations'
                        ? 'border-slate-900 text-slate-900'
                        : 'border-transparent text-slate-500 hover:text-slate-700',
                    ].join(' ')}
                  >
                    Citations
                  </button>
                </div>

                {subView === 'prompts' && (
                  <div className="space-y-3">
                    {resultsQuery.data?.truncated && (
                      <div
                        data-testid="results-truncated-notice"
                        className="flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3.5 py-2 text-xs text-amber-900"
                      >
                        <AlertTriangle
                          className="h-3.5 w-3.5 shrink-0 text-amber-600"
                          aria-hidden="true"
                        />
                        <span>
                          Showing the first {resultsQuery.data.rows.length} of{' '}
                          {resultsQuery.data.total_count} observations. Export JSON or CSV for the
                          complete run dataset.
                        </span>
                      </div>
                    )}
                    <PromptsInventoryTab
                      projectId={projectId}
                      trackerState={trackerState}
                      observationRows={resultsQuery.data?.rows ?? []}
                      brandedFilter={brandedFilter}
                      onBrandedFilterChange={setBrandedFilter}
                      onOpenPrompt={(id) =>
                        void navigate(
                          `/projects/${projectId}/ai-visibility/prompts/${id}${location.search}`,
                        )
                      }
                      onOpenGenerate={() => setGenerateOpen(true)}
                      onOpenImportCsv={() => setImportCsvOpen(true)}
                      onMutated={invalidateAllAIVis}
                    />
                  </div>
                )}

                {subView === 'competitors' && (
                  <CompetitorsTab
                    summaries={
                      competitorGap
                        ? (competitorGapResultsQuery.data?.summaries ?? [])
                        : (resultsQuery.data?.summaries ?? [])
                    }
                    competitorGap={competitorGap}
                    onCompetitorGapChange={setCompetitorGap}
                    isLoading={
                      competitorGap
                        ? competitorGapResultsQuery.isLoading
                        : resultsQuery.isLoading
                    }
                  />
                )}

                {subView === 'citations' && (
                  <CitationsTab
                    sources={sourcesQuery.data}
                    groupBy={sourceGroupBy}
                    onGroupByChange={setSourceGroupBy}
                    ownership={sourceOwnership}
                    onOwnershipChange={setSourceOwnership}
                    isLoading={sourcesQuery.isLoading}
                    error={sourcesError}
                  />
                )}
              </section>
            </div>
          )}
        </>
      )}

      {/* Run Now Pre-Flight Cost Confirmation Modal */}
      <Dialog.Root open={runConfirmOpen} onOpenChange={setRunConfirmOpen}>
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none">
            <div className="flex items-start justify-between gap-3">
              <div>
                <Dialog.Title className="text-base font-semibold text-slate-900">
                  Confirm AI Visibility Run
                </Dialog.Title>
                <Dialog.Description className="mt-0.5 text-xs text-slate-500">
                  Review the live USD cost ceiling before dispatching paid collection calls.
                </Dialog.Description>
              </div>
              <Dialog.Close asChild>
                <button
                  type="button"
                  aria-label="Close"
                  className="rounded-lg p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
                >
                  <X className="h-4 w-4" aria-hidden="true" />
                </button>
              </Dialog.Close>
            </div>

            {estimateLoading && (
              <div className="flex items-center justify-center gap-2 py-8 text-xs text-slate-500">
                <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
                <span>Calculating pre-flight cost estimate...</span>
              </div>
            )}

            {runModalError && (
              <div
                role="alert"
                className="mt-3 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
              >
                <p className="font-medium">
                  {runModalError.code ? `${runModalError.code}: ` : ''}
                  {runModalError.message}
                </p>
                {runModalError.runId && (
                  <p className="mt-1 font-mono text-[11px] text-red-800">
                    Active run ID: {runModalError.runId}
                  </p>
                )}
              </div>
            )}

            {costEstimate && !estimateLoading && (
              <div className="mt-4 space-y-3">
                <dl className="grid grid-cols-2 gap-2 rounded-lg border border-slate-200 bg-slate-50 p-3 text-xs">
                  <div>
                    <dt className="text-slate-500">Observations</dt>
                    <dd className="mt-0.5 font-mono font-semibold text-slate-900">
                      {costEstimate.observations} ({costEstimate.prompt_count} prompts ×{' '}
                      {costEstimate.engine_count} engines)
                    </dd>
                  </div>
                  <div>
                    <dt className="text-slate-500">Run Now Cost (USD)</dt>
                    <dd className="mt-0.5 font-mono text-sm font-semibold text-slate-900">
                      ${costEstimate.run_now_cost_usd.toFixed(4)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-slate-500">Scheduled Cost</dt>
                    <dd className="mt-0.5 font-mono text-slate-700">
                      ${costEstimate.scheduled_cost_usd.toFixed(4)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-slate-500">Monthly Projection</dt>
                    <dd className="mt-0.5 font-mono text-slate-700">
                      ${costEstimate.monthly_cost_usd.toFixed(4)} ({costEstimate.checks_per_month}
                      /mo)
                    </dd>
                  </div>
                </dl>

                {costEstimate.warnings.length > 0 && (
                  <ul className="space-y-1 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900">
                    {costEstimate.warnings.map((w) => (
                      <li key={w}>{w}</li>
                    ))}
                  </ul>
                )}

                <div>
                  <label
                    htmlFor="run-max-cost-usd"
                    className="block text-xs font-medium text-slate-700"
                  >
                    Maximum Cost Cap (USD)
                  </label>
                  <input
                    id="run-max-cost-usd"
                    type="number"
                    step="0.0001"
                    min="0.0001"
                    max="100"
                    value={maxCostInput}
                    onChange={(e) => setMaxCostInput(e.target.value)}
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>
            )}

            <div className="mt-5 flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setRunConfirmOpen(false)}
                className="rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
              >
                Cancel
              </button>
              <button
                type="button"
                onClick={handleConfirmRun}
                disabled={estimateLoading || startingRun || !costEstimate}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
              >
                {startingRun && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
                <span>Confirm &amp; Start Run</span>
              </button>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {trackerState && (
        <TrackingSettingsModal
          open={settingsOpen}
          onOpenChange={setSettingsOpen}
          projectId={projectId}
          trackerState={trackerState}
          defaultCountry={activeProject?.default_country}
          defaultLocationCode={activeProject?.location_code}
          defaultLanguage={activeProject?.default_language}
          onSaved={invalidateAllAIVis}
        />
      )}

      <PromptEditorModal
        open={addPromptOpen}
        onOpenChange={setAddPromptOpen}
        projectId={projectId}
        editingPrompt={null}
        existingTopics={trackerState?.topics ?? []}
        onSaved={invalidateAllAIVis}
      />

      <GeneratePromptsModal
        open={generateOpen}
        onOpenChange={setGenerateOpen}
        projectId={projectId}
        locationCode={tracker?.location_code ?? activeProject?.location_code ?? 2840}
        languageCode={tracker?.language_code ?? activeProject?.default_language ?? 'en'}
        onSaved={invalidateAllAIVis}
      />

      <ImportPromptsCsvModal
        open={importCsvOpen}
        onOpenChange={setImportCsvOpen}
        projectId={projectId}
        onImported={invalidateAllAIVis}
      />

      <AnswerEvidenceDrawer
        projectId={projectId}
        promptId={promptId ?? null}
        isAuthenticated={isAuthenticated}
        onClose={() => void navigate(`/projects/${projectId}/ai-visibility${location.search}`)}
      />
    </div>
  );
}
