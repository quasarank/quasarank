import {
  AlertCircle,
  AlertTriangle,
  CheckCircle2,
  Clock,
  FileJson,
  Gauge,
  ListFilter,
  Loader2,
  Monitor,
  Smartphone,
  type LucideIcon,
} from 'lucide-react';
import { useMemo, useState } from 'react';
import {
  ApiError,
  UnauthorizedError,
  fetchLighthouseExport,
  type Audit,
  type AuditLighthouseResult,
  type LighthouseCategory,
  type LighthouseExportMode,
} from '../../lib/api';
import { LighthousePlaceholderView } from './LighthousePlaceholderView';

export interface LighthouseViewProps {
  projectId: string;
  audit: Audit;
  lighthouse: AuditLighthouseResult[];
}

type Strategy = AuditLighthouseResult['strategy'];

const STRATEGIES: ReadonlyArray<{ id: Strategy; label: string; icon: LucideIcon }> = [
  { id: 'mobile', label: 'Mobile', icon: Smartphone },
  { id: 'desktop', label: 'Desktop', icon: Monitor },
];

const CATEGORY_OPTIONS: ReadonlyArray<{ id: LighthouseCategory; label: string }> = [
  { id: 'performance', label: 'Performance' },
  { id: 'accessibility', label: 'Accessibility' },
  { id: 'best-practices', label: 'Best Practices' },
  { id: 'seo', label: 'SEO' },
];

type ScoreField = 'performanceScore' | 'accessibilityScore' | 'bestPracticesScore' | 'seoScore';

const SCORE_ROWS: ReadonlyArray<{ id: LighthouseCategory; label: string; field: ScoreField }> = [
  { id: 'performance', label: 'Performance', field: 'performanceScore' },
  { id: 'accessibility', label: 'Accessibility', field: 'accessibilityScore' },
  { id: 'best-practices', label: 'Best Practices', field: 'bestPracticesScore' },
  { id: 'seo', label: 'SEO', field: 'seoScore' },
];

type CwvField = 'lcpMs' | 'cls' | 'inpMs' | 'ttfbMs';

const CWV_ROWS: ReadonlyArray<{ id: string; label: string; title: string; field: CwvField }> = [
  { id: 'lcp', label: 'LCP', title: 'Largest Contentful Paint', field: 'lcpMs' },
  { id: 'cls', label: 'CLS', title: 'Cumulative Layout Shift', field: 'cls' },
  { id: 'inp', label: 'INP', title: 'Interaction to Next Paint', field: 'inpMs' },
  { id: 'ttfb', label: 'TTFB', title: 'Time to First Byte (server response time)', field: 'ttfbMs' },
];

const EXPORT_ACTIONS: ReadonlyArray<{ mode: LighthouseExportMode; label: string; icon: LucideIcon }> =
  [
    { mode: 'full', label: 'Full JSON', icon: FileJson },
    { mode: 'issues', label: 'Failing Audits', icon: AlertTriangle },
    { mode: 'category', label: 'By Category', icon: ListFilter },
  ];

const CACHE_EXPIRED_COPY =
  'This Lighthouse report is no longer cached (90-day retention). Re-run the audit to regenerate it.';

function scoreBadgeClass(score: number | null): string {
  if (score === null) {
    return 'bg-slate-100 text-slate-500 ring-slate-500/20';
  }
  if (score >= 90) {
    return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
  }
  if (score >= 50) {
    return 'bg-amber-50 text-amber-800 ring-amber-600/20';
  }
  return 'bg-red-50 text-red-700 ring-red-600/20';
}

function formatCwv(field: CwvField, value: number | null): string {
  if (value === null) {
    return '-';
  }
  if (field === 'cls') {
    return value.toFixed(3);
  }
  return `${Math.round(value)} ms`;
}

interface PageGroup {
  pageId: string;
  pageUrl: string;
  byStrategy: Partial<Record<Strategy, AuditLighthouseResult>>;
}

function groupByPage(rows: AuditLighthouseResult[]): PageGroup[] {
  const groups = new Map<string, PageGroup>();
  for (const row of rows) {
    let group = groups.get(row.pageId);
    if (!group) {
      group = { pageId: row.pageId, pageUrl: row.pageUrl ?? row.pageId, byStrategy: {} };
      groups.set(row.pageId, group);
    }
    if (row.pageUrl && group.pageUrl === group.pageId) {
      group.pageUrl = row.pageUrl;
    }
    group.byStrategy[row.strategy] = row;
  }
  return Array.from(groups.values());
}

function downloadJson(payload: unknown, filename: string) {
  const blob = new Blob([JSON.stringify(payload, null, 2)], {
    type: 'application/json;charset=utf-8',
  });
  const blobUrl = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = blobUrl;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  URL.revokeObjectURL(blobUrl);
}

interface ResultActionsProps {
  projectId: string;
  auditId: string;
  result: AuditLighthouseResult;
  strategyLabel: string;
  pageUrl: string;
  category: LighthouseCategory;
}

function LighthouseResultActions({
  projectId,
  auditId,
  result,
  strategyLabel,
  pageUrl,
  category,
}: ResultActionsProps) {
  const [pendingMode, setPendingMode] = useState<LighthouseExportMode | null>(null);
  const [exportError, setExportError] = useState<string | null>(null);

  const hasReport = result.cacheKey !== null;

  async function handleExport(mode: LighthouseExportMode) {
    setPendingMode(mode);
    setExportError(null);
    try {
      const response = await fetchLighthouseExport(projectId, auditId, result.id, {
        export: mode,
        category: mode === 'category' ? category : undefined,
      });
      const suffix = mode === 'category' ? `category-${category}` : mode;
      downloadJson(response, `lighthouse-${auditId}-${result.id}-${suffix}.json`);
    } catch (error) {
      if (error instanceof UnauthorizedError) {
        return;
      }
      if (error instanceof ApiError && error.code === 'CACHE_EXPIRED') {
        setExportError(CACHE_EXPIRED_COPY);
        return;
      }
      setExportError(error instanceof Error ? error.message : 'Unable to export Lighthouse JSON.');
    } finally {
      setPendingMode(null);
    }
  }

  return (
    <div className="space-y-2">
      {result.errorMessage ? (
        <span
          data-testid="lighthouse-error-badge"
          title={result.errorMessage}
          className="inline-flex max-w-full items-start gap-1 rounded-md bg-red-50 px-2 py-1 font-sans text-[11px] font-medium text-red-700 ring-1 ring-red-600/20 ring-inset"
        >
          <AlertCircle className="mt-px h-3 w-3 shrink-0" aria-hidden="true" />
          <span className="break-words">{result.errorMessage}</span>
        </span>
      ) : (
        <span className="inline-flex items-center gap-1 rounded-md bg-emerald-50 px-2 py-1 font-sans text-[11px] font-medium text-emerald-700 ring-1 ring-emerald-600/20 ring-inset">
          <CheckCircle2 className="h-3 w-3" aria-hidden="true" />
          <span>Completed</span>
        </span>
      )}

      <div className="flex flex-wrap gap-1.5 font-sans">
        {EXPORT_ACTIONS.map(({ mode, label, icon: Icon }) => (
          <button
            key={mode}
            type="button"
            aria-label={`${label} export for ${strategyLabel} ${pageUrl}`}
            title={hasReport ? `Download ${label} (${strategyLabel})` : 'No cached report'}
            disabled={!hasReport || pendingMode !== null}
            onClick={() => void handleExport(mode)}
            className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2 py-1 text-[11px] font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-40"
          >
            {pendingMode === mode ? (
              <Loader2 className="h-3 w-3 animate-spin" aria-hidden="true" />
            ) : (
              <Icon className="h-3 w-3" aria-hidden="true" />
            )}
            <span>{label}</span>
          </button>
        ))}
      </div>

      {exportError && (
        <p
          role="alert"
          className="flex items-start gap-1.5 rounded-md border border-amber-200 bg-amber-50 px-2 py-1.5 font-sans text-[11px] text-amber-900"
        >
          <Clock className="mt-px h-3 w-3 shrink-0" aria-hidden="true" />
          <span>{exportError}</span>
        </p>
      )}
    </div>
  );
}

export function LighthouseView({ projectId, audit, lighthouse }: LighthouseViewProps) {
  const [category, setCategory] = useState<LighthouseCategory>('performance');
  const groups = useMemo(() => groupByPage(lighthouse), [lighthouse]);

  if (audit.lighthouseTotal === 0 && lighthouse.length === 0) {
    return <LighthousePlaceholderView audit={audit} lighthouse={lighthouse} />;
  }

  const categorySelectId = `lighthouse-export-category-${audit.id}`;
  // A terminal audit (completed, failed, or cancelled) never fills in missing runs.
  const auditEnded = audit.status !== 'running';

  return (
    <section
      data-testid="lighthouse-view"
      className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200 px-6 py-4">
        <div className="flex items-start gap-2">
          <Gauge className="mt-0.5 h-4 w-4 text-slate-500" aria-hidden="true" />
          <div>
            <h2 className="text-sm font-semibold text-slate-900">
              Lighthouse: Mobile vs Desktop ({groups.length} sampled{' '}
              {groups.length === 1 ? 'page' : 'pages'})
            </h2>
            <p className="mt-0.5 flex flex-wrap gap-x-3 text-xs text-slate-500">
              <span>{audit.lighthouseCompleted} completed</span>
              <span>{audit.lighthouseFailed} failed</span>
              <span>{audit.lighthouseTotal} total runs</span>
            </p>
          </div>
        </div>
        <div className="flex items-center gap-2">
          <label htmlFor={categorySelectId} className="text-xs font-medium text-slate-700">
            Export category
          </label>
          <select
            id={categorySelectId}
            value={category}
            onChange={(event) => setCategory(event.target.value as LighthouseCategory)}
            className="rounded-lg border border-slate-300 bg-white px-2.5 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
          >
            {CATEGORY_OPTIONS.map((option) => (
              <option key={option.id} value={option.id}>
                {option.label}
              </option>
            ))}
          </select>
        </div>
      </div>

      {groups.length === 0 ? (
        auditEnded ? (
          <div className="flex items-center justify-center gap-2 px-6 py-10 text-sm text-slate-600">
            <Clock className="h-4 w-4 text-slate-500" aria-hidden="true" />
            <span>Audit ended before Lighthouse finished</span>
          </div>
        ) : (
          <div className="flex items-center justify-center gap-2 px-6 py-10 text-sm text-slate-600">
            <Loader2 className="h-4 w-4 animate-spin text-slate-500" aria-hidden="true" />
            <span>
              Lighthouse sampling in progress ({audit.lighthouseCompleted + audit.lighthouseFailed}{' '}
              / {audit.lighthouseTotal} runs finished).
            </span>
          </div>
        )
      ) : (
        <div className="divide-y divide-slate-200">
          {groups.map((group) => (
            <div
              key={group.pageId}
              data-testid={`lighthouse-page-${group.pageId}`}
              className="px-6 py-4"
            >
              <h3
                className="truncate font-mono text-xs font-medium text-slate-900"
                title={group.pageUrl}
              >
                {group.pageUrl}
              </h3>
              <div className="mt-3 overflow-x-auto">
                <table className="min-w-full table-fixed divide-y divide-slate-200 text-left text-xs">
                  <thead className="bg-slate-50">
                    <tr>
                      <th scope="col" className="w-40 px-3 py-2 font-medium text-slate-500 uppercase">
                        Metric
                      </th>
                      {STRATEGIES.map(({ id, label, icon: Icon }) => (
                        <th
                          key={id}
                          scope="col"
                          className="px-3 py-2 font-medium text-slate-500 uppercase"
                        >
                          <span className="inline-flex items-center gap-1">
                            <Icon className="h-3.5 w-3.5" aria-hidden="true" />
                            <span>{label}</span>
                          </span>
                        </th>
                      ))}
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-100 font-mono">
                    {SCORE_ROWS.map((metric) => (
                      <tr key={metric.id}>
                        <th scope="row" className="px-3 py-2 font-sans font-medium text-slate-700">
                          {metric.label}
                        </th>
                        {STRATEGIES.map(({ id }) => {
                          const row = group.byStrategy[id];
                          if (!row) {
                            return (
                              <td key={id} className="px-3 py-2 text-slate-400">
                                -
                              </td>
                            );
                          }
                          const score = row[metric.field];
                          return (
                            <td key={id} className="px-3 py-2">
                              <span
                                data-testid={`lighthouse-score-${row.id}-${metric.id}`}
                                className={`inline-flex min-w-9 justify-center rounded-full px-2 py-0.5 text-xs font-semibold ring-1 ring-inset ${scoreBadgeClass(score)}`}
                              >
                                {score ?? '-'}
                              </span>
                            </td>
                          );
                        })}
                      </tr>
                    ))}
                    {CWV_ROWS.map((metric) => (
                      <tr key={metric.id}>
                        <th
                          scope="row"
                          title={metric.title}
                          className="px-3 py-2 font-sans font-medium text-slate-700"
                        >
                          {metric.label}
                        </th>
                        {STRATEGIES.map(({ id }) => {
                          const row = group.byStrategy[id];
                          return (
                            <td
                              key={id}
                              data-testid={row ? `lighthouse-cwv-${row.id}-${metric.id}` : undefined}
                              className="px-3 py-2 text-slate-800"
                            >
                              {row ? formatCwv(metric.field, row[metric.field]) : '-'}
                            </td>
                          );
                        })}
                      </tr>
                    ))}
                    <tr>
                      <th
                        scope="row"
                        className="px-3 py-2 align-top font-sans font-medium text-slate-700"
                      >
                        Status &amp; Export
                      </th>
                      {STRATEGIES.map(({ id, label }) => {
                        const row = group.byStrategy[id];
                        if (!row) {
                          return (
                            <td key={id} className="px-3 py-2 align-top font-sans text-slate-500">
                              {auditEnded ? 'Not run' : 'Pending'}
                            </td>
                          );
                        }
                        return (
                          <td
                            key={id}
                            data-testid={`lighthouse-result-${row.id}`}
                            className="px-3 py-2 align-top"
                          >
                            <LighthouseResultActions
                              projectId={projectId}
                              auditId={audit.id}
                              result={row}
                              strategyLabel={label}
                              pageUrl={group.pageUrl}
                              category={category}
                            />
                          </td>
                        );
                      })}
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}
