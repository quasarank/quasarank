import { Loader2 } from 'lucide-react';
import type { RankTrendPoint } from '../../lib/api';
import { formatUtcDate } from './rankFormat';

/** Trend ranges in days; All maps to the API maximum of 730. */
const TREND_RANGES: ReadonlyArray<{ label: string; days: number }> = [
  { label: '30d', days: 30 },
  { label: '90d', days: 90 },
  { label: '365d', days: 365 },
  { label: 'All', days: 730 },
];

type BucketKey = 'top3' | 'top4to10' | 'top11to20' | 'not_ranking' | 'not_checked';

/** Stack order, bottom to top. */
const BUCKETS: ReadonlyArray<{ key: BucketKey; label: string; fill: string }> = [
  { key: 'top3', label: 'Top 3', fill: '#047857' },
  { key: 'top4to10', label: '4–10', fill: '#10b981' },
  { key: 'top11to20', label: '11–20', fill: '#6ee7b7' },
  { key: 'not_ranking', label: 'Not in top 20', fill: '#cbd5e1' },
  { key: 'not_checked', label: 'Not checked', fill: '#f1f5f9' },
];

const chartWidth = 640;
const chartHeight = 180;
const padX = 16;
const padY = 12;

function stackTotal(point: RankTrendPoint): number {
  return BUCKETS.reduce((sum, b) => sum + point[b.key], 0);
}

/** Builds one closed polygon per bucket from the cumulative stack, left to right. */
function buildLayers(points: readonly RankTrendPoint[]): Array<{ key: BucketKey; fill: string; d: string }> {
  const maxTotal = Math.max(1, ...points.map(stackTotal));
  const inner = chartWidth - padX * 2;
  // A single run spans the full width so its stack stays visible.
  const xs =
    points.length === 1
      ? [padX, chartWidth - padX]
      : points.map((_, i) => padX + (inner * i) / (points.length - 1));
  const series = points.length === 1 ? [points[0]!, points[0]!] : [...points];
  const y = (value: number) => chartHeight - padY - (value / maxTotal) * (chartHeight - padY * 2);

  const cumulative = series.map(() => 0);
  return BUCKETS.map((bucket) => {
    const lower = [...cumulative];
    series.forEach((pt, i) => {
      cumulative[i] = (cumulative[i] ?? 0) + pt[bucket.key];
    });
    const top = xs.map((x, i) => `${x},${y(cumulative[i] ?? 0)}`);
    const bottom = xs.map((x, i) => `${x},${y(lower[i] ?? 0)}`).reverse();
    return { key: bucket.key, fill: bucket.fill, d: `M${top.join(' L')} L${bottom.join(' L')} Z` };
  });
}

interface RankTrackingOverviewProps {
  points: readonly RankTrendPoint[];
  loading: boolean;
  sinceDays: number;
  onSinceDaysChange: (days: number) => void;
}

/**
 * Portfolio distribution: a stacked area chart of the disjoint position
 * buckets across finished non-subset runs. Hand-rolled SVG, no chart library.
 */
export function RankTrackingOverview({
  points,
  loading,
  sinceDays,
  onSinceDaysChange,
}: RankTrackingOverviewProps) {
  const latest = points.length > 0 ? points[points.length - 1] : undefined;
  const layers = points.length > 0 ? buildLayers(points) : [];

  return (
    <section
      aria-label="Portfolio distribution"
      className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-slate-900">Portfolio distribution</h2>
          <p className="mt-0.5 text-xs text-slate-500">
            Keywords per position bucket across finished full checks
          </p>
        </div>
        <div
          role="group"
          aria-label="Trend range"
          className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
        >
          {TREND_RANGES.map((range) => (
            <button
              key={range.days}
              type="button"
              aria-pressed={sinceDays === range.days}
              onClick={() => onSinceDaysChange(range.days)}
              className={[
                'rounded-md px-2.5 py-1 text-xs font-medium transition-colors',
                sinceDays === range.days
                  ? 'bg-slate-900 text-white shadow-xs'
                  : 'text-slate-600 hover:text-slate-900',
              ].join(' ')}
            >
              {range.label}
            </button>
          ))}
        </div>
      </div>

      {loading && (
        <div className="flex items-center justify-center gap-2 py-8 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          <span>Loading distribution...</span>
        </div>
      )}

      {!loading && points.length === 0 && (
        <p className="py-8 text-center text-sm text-slate-500">
          No finished checks in this range yet.
        </p>
      )}

      {!loading && points.length > 0 && (
        <div className="mt-4">
          <svg
            viewBox={`0 0 ${chartWidth} ${chartHeight}`}
            role="img"
            aria-label="Portfolio distribution chart"
            className="h-44 w-full"
            preserveAspectRatio="none"
          >
            {layers.map((layer) => (
              <path key={layer.key} d={layer.d} fill={layer.fill} stroke="#ffffff" strokeWidth="0.5" />
            ))}
          </svg>
          <div className="mt-1 flex justify-between text-[11px] text-slate-500">
            <span>{formatUtcDate(points[0]?.checked_at)}</span>
            <span>{formatUtcDate(latest?.checked_at)}</span>
          </div>
          <ul aria-label="Latest distribution" className="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-xs text-slate-600">
            {BUCKETS.map((bucket) => (
              <li key={bucket.key} className="inline-flex items-center gap-1.5">
                <span
                  className="h-2.5 w-2.5 rounded-sm border border-slate-200"
                  style={{ backgroundColor: bucket.fill }}
                  aria-hidden="true"
                />
                <span>
                  {bucket.label}: <span className="font-semibold text-slate-900">{latest ? latest[bucket.key] : 0}</span>
                </span>
              </li>
            ))}
          </ul>
        </div>
      )}
    </section>
  );
}
