import type { GscTrendPoint } from './api';
import { formatCount, formatCtr, formatPosition } from './format';

type TrendPoint = GscTrendPoint;
export type TrendMetric = 'clicks' | 'impressions' | 'ctr' | 'position';

export const TREND_METRIC_LABELS: Record<TrendMetric, string> = {
  clicks: 'Clicks',
  impressions: 'Impressions',
  ctr: 'CTR',
  position: 'Position',
};

const WIDTH = 640;
const HEIGHT = 160;
const PAD_X = 8;
const PAD_Y = 12;

function metricValue(point: TrendPoint, metric: TrendMetric): number | null {
  return metric === 'position' ? point.position : point[metric];
}

function formatMetric(value: number, metric: TrendMetric): string {
  switch (metric) {
    case 'ctr':
      return formatCtr(value);
    case 'position':
      return formatPosition(value);
    default:
      return formatCount(value);
  }
}

interface PlotPoint {
  x: number;
  y: number;
}

/**
 * Splits the series into runs of known values: a null value (a day without a
 * position) ends the current run, so the chart leaves a visible gap there
 * instead of drawing through or down to zero.
 */
function trendSegments(values: Array<number | null>): Array<Array<{ index: number; value: number }>> {
  const segments: Array<Array<{ index: number; value: number }>> = [];
  let current: Array<{ index: number; value: number }> = [];
  values.forEach((value, index) => {
    if (value === null) {
      if (current.length > 0) {
        segments.push(current);
      }
      current = [];
      return;
    }
    current.push({ index, value });
  });
  if (current.length > 0) {
    segments.push(current);
  }
  return segments;
}

interface TrendChartProps {
  points: TrendPoint[];
  metric: TrendMetric;
}

/** Inline SVG daily trend. Position is drawn inverted (rank 1 at the top). */
export function TrendChart({ points, metric }: TrendChartProps) {
  const label = TREND_METRIC_LABELS[metric];
  if (points.length === 0) {
    return (
      <p data-testid="trend-chart-empty" className="py-8 text-center text-xs text-slate-500">
        No daily data for this range.
      </p>
    );
  }

  const values = points.map((point) => metricValue(point, metric));
  const known = values.filter((value): value is number => value !== null);
  const min = known.length > 0 ? Math.min(...known) : 0;
  const max = known.length > 0 ? Math.max(...known) : 0;
  const span = max - min || 1;
  const step = points.length > 1 ? (WIDTH - PAD_X * 2) / (points.length - 1) : 0;
  const plotHeight = HEIGHT - PAD_Y * 2;

  const toPlot = (index: number, value: number): PlotPoint => {
    const ratio = (value - min) / span;
    const y = metric === 'position' ? PAD_Y + ratio * plotHeight : PAD_Y + (1 - ratio) * plotHeight;
    const x = points.length > 1 ? PAD_X + index * step : WIDTH / 2;
    return { x, y };
  };

  const segments = trendSegments(values);
  const first = points[0]?.date ?? '';
  const last = points.at(-1)?.date ?? '';

  return (
    <figure className="space-y-1">
      <svg
        role="img"
        aria-label={`${label} daily trend, ${points.length} days`}
        data-testid="trend-chart"
        data-metric={metric}
        viewBox={`0 0 ${WIDTH} ${HEIGHT}`}
        preserveAspectRatio="none"
        className="h-40 w-full overflow-visible"
      >
        <line x1={0} x2={WIDTH} y1={PAD_Y} y2={PAD_Y} className="stroke-slate-100" strokeWidth={1} />
        <line
          x1={0}
          x2={WIDTH}
          y1={HEIGHT - PAD_Y}
          y2={HEIGHT - PAD_Y}
          className="stroke-slate-200"
          strokeWidth={1}
        />
        {segments.map((segment) => {
          const plotted = segment.map(({ index, value }) => toPlot(index, value));
          const key = `${segment[0]?.index ?? 0}-${segment.length}`;
          return (
            <g key={key}>
              <polyline
                data-testid="trend-segment"
                points={plotted.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(' ')}
                fill="none"
                className="stroke-sky-600"
                strokeWidth={2}
                strokeLinejoin="round"
                strokeLinecap="round"
                vectorEffect="non-scaling-stroke"
              />
              {plotted.length === 1 && plotted[0] && (
                <circle cx={plotted[0].x} cy={plotted[0].y} r={2.5} className="fill-sky-600" />
              )}
            </g>
          );
        })}
      </svg>
      <figcaption className="flex justify-between font-mono text-[10px] text-slate-500">
        <span>{first}</span>
        <span>
          {known.length > 0
            ? `${label} min ${formatMetric(min, metric)}, max ${formatMetric(max, metric)}`
            : `${label}: no values`}
        </span>
        <span>{last}</span>
      </figcaption>
    </figure>
  );
}
