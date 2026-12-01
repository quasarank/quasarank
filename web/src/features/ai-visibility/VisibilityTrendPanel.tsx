import { AlertTriangle, Info, Loader2, Minus, TrendingDown, TrendingUp } from 'lucide-react';
import type { AIVisBrandedFilter, AIVisTrendMetric, AIVisTrendResponse } from '../../lib/api';
import { formatEngineLabel } from './AnswerEvidenceDrawer';

function formatRate(value: number | null): string {
  if (value === null) {
    return '—';
  }
  return `${value.toFixed(1)}%`;
}

function formatCoveragePct(coverage: number): string {
  const pct = coverage * 100;
  if (coverage < 0.9 && Math.round(pct) >= 90) {
    return `${Math.min(89.9, Math.floor(pct * 10) / 10).toFixed(1)}%`;
  }
  return `${Math.round(pct)}%`;
}

interface DeltaBadgeProps {
  allowed: boolean;
  metric: AIVisTrendMetric;
}

/**
 * Renders an up/down trend delta indicator ONLY when period comparison is strictly
 * "comparable" AND metric.change is non-null.
 */
function DeltaBadge({ allowed, metric }: DeltaBadgeProps) {
  if (!allowed || metric.change === null) {
    return <span className="text-xs text-slate-400">—</span>;
  }
  const delta = metric.change;
  if (delta > 0) {
    return (
      <span
        data-testid="trend-delta-indicator"
        className="inline-flex items-center gap-1 rounded-full bg-emerald-50 px-2 py-0.5 text-xs font-semibold text-emerald-700"
      >
        <TrendingUp className="h-3.5 w-3.5" aria-hidden="true" />
        <span>+{delta.toFixed(1)} pp</span>
      </span>
    );
  }
  if (delta < 0) {
    return (
      <span
        data-testid="trend-delta-indicator"
        className="inline-flex items-center gap-1 rounded-full bg-red-50 px-2 py-0.5 text-xs font-semibold text-red-700"
      >
        <TrendingDown className="h-3.5 w-3.5" aria-hidden="true" />
        <span>{delta.toFixed(1)} pp</span>
      </span>
    );
  }
  return (
    <span
      data-testid="trend-delta-indicator"
      className="inline-flex items-center gap-1 rounded-full bg-slate-100 px-2 py-0.5 text-xs font-semibold text-slate-600"
    >
      <Minus className="h-3.5 w-3.5" aria-hidden="true" />
      <span>0.0 pp</span>
    </span>
  );
}

export interface VisibilityTrendPanelProps {
  trend: AIVisTrendResponse | undefined;
  isLoading: boolean;
  error: Error | null;
  days: 7 | 28 | 90;
  onDaysChange: (days: 7 | 28 | 90) => void;
  branded: AIVisBrandedFilter;
}

const DAY_WINDOWS: readonly (7 | 28 | 90)[] = [7, 28, 90];

export function VisibilityTrendPanel({
  trend,
  isLoading,
  error,
  days,
  onDaysChange,
  branded,
}: VisibilityTrendPanelProps) {
  // Hard Suppression Rule: deltas are permitted ONLY when top-level comparison === "comparable".
  const canShowDeltas = trend?.comparison === 'comparable';

  const runs = trend?.runs ?? [];
  const chartWidth = 600;
  const chartHeight = 140;
  const padX = 24;
  const padY = 16;

  const pointX = (index: number, count: number): number => {
    if (count <= 1) {
      return chartWidth / 2;
    }
    return padX + (index / (count - 1)) * (chartWidth - padX * 2);
  };

  const pointY = (rate: number): number => {
    const clamped = Math.max(0, Math.min(100, rate));
    return chartHeight - padY - (clamped / 100) * (chartHeight - padY * 2);
  };

  const mentionPolyline = runs
    .map((pt, i) => (pt.mention_rate !== null ? `${pointX(i, runs.length)},${pointY(pt.mention_rate)}` : null))
    .filter((s): s is string => s !== null)
    .join(' ');

  const citationPolyline = runs
    .map((pt, i) =>
      pt.citation_rate !== null ? `${pointX(i, runs.length)},${pointY(pt.citation_rate)}` : null,
    )
    .filter((s): s is string => s !== null)
    .join(' ');

  return (
    <section
      aria-label="Visibility Over Time"
      className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-slate-900">Visibility Over Time</h2>
          <p className="mt-0.5 text-xs text-slate-500">
            Answered-only Matched-Cells comparison ({branded} prompts · 90% coverage gate)
          </p>
        </div>

        <div
          role="group"
          aria-label="Trend window"
          className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
        >
          {DAY_WINDOWS.map((windowDays) => (
            <button
              key={windowDays}
              type="button"
              aria-pressed={days === windowDays}
              onClick={() => onDaysChange(windowDays)}
              className={[
                'rounded-md px-2.5 py-1 text-xs font-medium transition-colors',
                days === windowDays
                  ? 'bg-slate-900 text-white shadow-xs'
                  : 'text-slate-600 hover:text-slate-900',
              ].join(' ')}
            >
              {windowDays}d
            </button>
          ))}
        </div>
      </div>

      {isLoading && (
        <div className="flex items-center justify-center gap-2 py-8 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          <span>Calculating visibility trend...</span>
        </div>
      )}

      {error && (
        <div
          role="alert"
          className="mt-4 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
        >
          {error.message}
        </div>
      )}

      {trend && !isLoading && (
        <div className="mt-4 space-y-4">
          {trend.comparison === 'incomplete' && (
            <div
              role="alert"
              data-testid="trend-incomplete-alert"
              className="flex items-start gap-2.5 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
            >
              <AlertTriangle
                className="mt-0.5 h-4 w-4 shrink-0 text-amber-600"
                aria-hidden="true"
              />
              <div>
                <p className="font-semibold">
                  Trend deltas suppressed — answered coverage below 90% threshold
                </p>
                <p className="mt-0.5 text-amber-800">
                  Current period answered coverage is {formatCoveragePct(trend.current.coverage)}{' '}
                  ({trend.current.answered}/{trend.current.expected}) and previous period coverage
                  is {formatCoveragePct(trend.previous.coverage)} ({trend.previous.answered}/
                  {trend.previous.expected}). Fewer than 90% of planned observations returned
                  answers; unanswered and failed collections are never counted as lost visibility.
                </p>
              </div>
            </div>
          )}

          {trend.comparison === 'scope_changed' && (
            <div
              role="alert"
              data-testid="trend-scope-changed-alert"
              className="flex items-start gap-2.5 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
            >
              <AlertTriangle
                className="mt-0.5 h-4 w-4 shrink-0 text-amber-600"
                aria-hidden="true"
              />
              <div>
                <p className="font-semibold">Trend deltas suppressed — tracking scope changed</p>
                <p className="mt-0.5 text-amber-800">
                  Target market, language, prompt set, or brand identity changed between periods, so
                  no matched cells exist for period-over-period deltas.
                </p>
              </div>
            </div>
          )}

          {(trend.comparison === 'no_previous' || trend.comparison === 'no_data') && (
            <div className="flex items-start gap-2 rounded-lg border border-slate-200 bg-slate-50 px-3.5 py-2.5 text-xs text-slate-600">
              <Info className="mt-0.5 h-4 w-4 shrink-0 text-slate-400" aria-hidden="true" />
              <span>
                {trend.comparison === 'no_data'
                  ? 'No finished runs in the selected period yet.'
                  : 'No prior comparison window available yet; deltas will appear once two windows complete.'}
              </span>
            </div>
          )}

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="rounded-lg border border-slate-200 bg-slate-50/70 p-4">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-slate-500">Mention Rate</span>
                <DeltaBadge allowed={canShowDeltas} metric={trend.mentions} />
              </div>
              <p className="mt-1.5 text-2xl font-semibold tracking-tight text-slate-900">
                {formatRate(trend.mentions.current)}
              </p>
              <p className="mt-1 text-[11px] text-slate-500">
                Matched cells: {trend.current.matched_cells} · Coverage:{' '}
                {formatCoveragePct(trend.current.coverage)}
              </p>
            </div>

            <div className="rounded-lg border border-slate-200 bg-slate-50/70 p-4">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-slate-500">Citation Rate</span>
                <DeltaBadge allowed={canShowDeltas} metric={trend.citations} />
              </div>
              <p className="mt-1.5 text-2xl font-semibold tracking-tight text-slate-900">
                {formatRate(trend.citations.current)}
              </p>
              <p className="mt-1 text-[11px] text-slate-500">
                Current answered: {trend.current.answered}/{trend.current.expected} (no answer:{' '}
                {trend.current.no_answer}, failed: {trend.current.failed})
              </p>
            </div>
          </div>

          {runs.length > 0 && (
            <div className="rounded-lg border border-slate-200 bg-white p-3">
              <div className="mb-2 flex items-center justify-between text-[11px] text-slate-500">
                <span>Matched-Cells Run Timeline ({runs.length} runs)</span>
                <div className="flex items-center gap-3">
                  <span className="inline-flex items-center gap-1">
                    <span className="h-2 w-2 rounded-full bg-slate-900" aria-hidden="true" />
                    Mention Rate
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="h-2 w-2 rounded-full bg-blue-600" aria-hidden="true" />
                    Citation Rate
                  </span>
                </div>
              </div>
              <svg
                viewBox={`0 0 ${chartWidth} ${chartHeight}`}
                role="img"
                aria-label="Visibility over time chart"
                className="h-32 w-full"
              >
                <line
                  x1={padX}
                  y1={pointY(0)}
                  x2={chartWidth - padX}
                  y2={pointY(0)}
                  stroke="#e2e8f0"
                  strokeWidth="1"
                />
                <line
                  x1={padX}
                  y1={pointY(50)}
                  x2={chartWidth - padX}
                  y2={pointY(50)}
                  stroke="#e2e8f0"
                  strokeDasharray="4 4"
                  strokeWidth="1"
                />
                <line
                  x1={padX}
                  y1={pointY(100)}
                  x2={chartWidth - padX}
                  y2={pointY(100)}
                  stroke="#e2e8f0"
                  strokeWidth="1"
                />
                {mentionPolyline && (
                  <polyline
                    fill="none"
                    stroke="#0f172a"
                    strokeWidth="2"
                    points={mentionPolyline}
                  />
                )}
                {citationPolyline && (
                  <polyline
                    fill="none"
                    stroke="#2563eb"
                    strokeWidth="2"
                    points={citationPolyline}
                  />
                )}
                {runs.map((pt, i) => (
                  <g key={pt.run_id}>
                    {pt.mention_rate !== null && (
                      <circle
                        cx={pointX(i, runs.length)}
                        cy={pointY(pt.mention_rate)}
                        r="3.5"
                        fill="#0f172a"
                      />
                    )}
                    {pt.citation_rate !== null && (
                      <circle
                        cx={pointX(i, runs.length)}
                        cy={pointY(pt.citation_rate)}
                        r="3.5"
                        fill="#2563eb"
                      />
                    )}
                  </g>
                ))}
              </svg>
            </div>
          )}

          <div className="overflow-x-auto">
            <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
              <thead>
                <tr className="text-slate-500">
                  <th className="py-2 pr-4 font-medium">Engine</th>
                  <th className="px-3 py-2 font-medium">Matched Cells</th>
                  <th className="px-3 py-2 font-medium">Coverage</th>
                  <th className="px-3 py-2 font-medium">Mention Rate</th>
                  <th className="px-3 py-2 font-medium">Mention Delta</th>
                  <th className="px-3 py-2 font-medium">Citation Rate</th>
                  <th className="pl-3 py-2 font-medium">Citation Delta</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-100 text-slate-800">
                <tr className="bg-slate-50/70 font-medium">
                  <td className="py-2 pr-4 text-slate-900">All Engines</td>
                  <td className="px-3 py-2 font-mono">{trend.current.matched_cells}</td>
                  <td className="px-3 py-2 font-mono">
                    {formatCoveragePct(trend.current.coverage)}
                  </td>
                  <td className="px-3 py-2 font-mono">{formatRate(trend.mentions.current)}</td>
                  <td className="px-3 py-2">
                    <DeltaBadge allowed={canShowDeltas} metric={trend.mentions} />
                  </td>
                  <td className="px-3 py-2 font-mono">{formatRate(trend.citations.current)}</td>
                  <td className="pl-3 py-2">
                    <DeltaBadge allowed={canShowDeltas} metric={trend.citations} />
                  </td>
                </tr>
                {trend.engines.map((eng) => {
                  const engDeltaAllowed = canShowDeltas && eng.comparison === 'comparable';
                  return (
                    <tr key={eng.engine}>
                      <td className="py-2 pr-4 font-medium text-slate-900">
                        {formatEngineLabel(eng.engine)}
                      </td>
                      <td className="px-3 py-2 font-mono">{eng.matched_cells}</td>
                      <td className="px-3 py-2 font-mono">
                        {formatCoveragePct(eng.current_coverage)}
                      </td>
                      <td className="px-3 py-2 font-mono">{formatRate(eng.mentions.current)}</td>
                      <td className="px-3 py-2">
                        <DeltaBadge allowed={engDeltaAllowed} metric={eng.mentions} />
                      </td>
                      <td className="px-3 py-2 font-mono">{formatRate(eng.citations.current)}</td>
                      <td className="pl-3 py-2">
                        <DeltaBadge allowed={engDeltaAllowed} metric={eng.citations} />
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </section>
  );
}
