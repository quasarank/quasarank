import type { BacklinksNewLostPoint, BacklinksTrendPoint } from '../../lib/api';

export interface BacklinksTrendChartsProps {
  trends: readonly BacklinksTrendPoint[];
  newLostTrends: readonly BacklinksNewLostPoint[];
}

const CHART_WIDTH = 560;
const CHART_HEIGHT = 210;
const PAD_LEFT = 54;
const PAD_RIGHT = 52;
const PAD_TOP = 18;
const PAD_BOTTOM = 32;
const PLOT_WIDTH = CHART_WIDTH - PAD_LEFT - PAD_RIGHT;
const PLOT_HEIGHT = CHART_HEIGHT - PAD_TOP - PAD_BOTTOM;

function formatCompact(value: number): string {
  if (value >= 1_000_000) {
    return `${(value / 1_000_000).toFixed(1)}M`;
  }
  if (value >= 1_000) {
    return `${(value / 1_000).toFixed(1)}K`;
  }
  return String(Math.round(value));
}

function shortDateLabel(raw: string): string {
  return raw.length >= 10 ? raw.slice(0, 7) : raw;
}

function pickAxisIndices(length: number): number[] {
  if (length <= 0) return [];
  if (length === 1) return [0];
  if (length === 2) return [0, 1];
  return [0, Math.floor((length - 1) / 2), length - 1];
}

function buildPolylinePoints(
  values: ReadonlyArray<number | null>,
  maxValue: number,
  totalCount: number,
): { points: string; coords: Array<{ x: number; y: number; value: number }> } {
  const safeMax = maxValue > 0 ? maxValue : 1;
  const coords: Array<{ x: number; y: number; value: number }> = [];
  for (let i = 0; i < values.length; i += 1) {
    const val = values[i];
    if (val === null || val === undefined) {
      continue;
    }
    const x =
      totalCount <= 1 ? PAD_LEFT + PLOT_WIDTH / 2 : PAD_LEFT + (i / (totalCount - 1)) * PLOT_WIDTH;
    const clamped = Math.max(0, val);
    const y = PAD_TOP + PLOT_HEIGHT - (clamped / safeMax) * PLOT_HEIGHT;
    coords.push({ x, y, value: clamped });
  }
  const points = coords.map((pt) => `${pt.x.toFixed(1)},${pt.y.toFixed(1)}`).join(' ');
  return { points, coords };
}

export function BacklinksTrendCharts({ trends, newLostTrends }: BacklinksTrendChartsProps) {
  const backlinksValues = trends.map((pt) => pt.backlinks);
  const domainsValues = trends.map((pt) => pt.referring_domains);

  const maxBacklinks = Math.max(
    0,
    ...backlinksValues.filter((v): v is number => v !== null && v !== undefined),
  );
  const maxDomains = Math.max(
    0,
    ...domainsValues.filter((v): v is number => v !== null && v !== undefined),
  );

  const backlinksSeries = buildPolylinePoints(backlinksValues, maxBacklinks, trends.length);
  const domainsSeries = buildPolylinePoints(domainsValues, maxDomains, trends.length);
  const trendLabelIndices = pickAxisIndices(trends.length);

  const maxNewLost = Math.max(
    0,
    ...newLostTrends.flatMap((pt) => [pt.new_backlinks ?? 0, pt.lost_backlinks ?? 0]),
  );
  const safeMaxNewLost = maxNewLost > 0 ? maxNewLost : 1;
  const newLostLabelIndices = pickAxisIndices(newLostTrends.length);

  return (
    <div className="grid gap-4 lg:grid-cols-2" data-testid="backlinks-trend-charts">
      {/* 12-Month Backlinks & Referring Domains Trend Chart */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-slate-900">
              Backlinks &amp; Referring Domains
            </h3>
            <p className="text-xs text-slate-500">12-month growth profile (dual-axis scale)</p>
          </div>
          <div className="flex items-center gap-3 text-xs text-slate-600">
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-full bg-slate-900" aria-hidden="true" />
              <span>Backlinks</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-full bg-emerald-600" aria-hidden="true" />
              <span>Referring Domains</span>
            </span>
          </div>
        </div>

        {trends.length === 0 ? (
          <div className="mt-4 flex h-44 items-center justify-center rounded-lg border border-dashed border-slate-200 bg-slate-50/70 px-4 text-center text-xs text-slate-500">
            No 12-month trend history available for this target.
          </div>
        ) : (
          <div className="mt-3">
            <svg
              role="img"
              aria-label="Backlinks & Referring Domains trend chart"
              viewBox={`0 0 ${CHART_WIDTH} ${CHART_HEIGHT}`}
              className="h-48 w-full"
            >
              <title>Backlinks and Referring Domains 12-month trend</title>
              {[0, 0.5, 1].map((ratio) => {
                const y = PAD_TOP + PLOT_HEIGHT * (1 - ratio);
                return (
                  <g key={ratio}>
                    <line
                      x1={PAD_LEFT}
                      x2={CHART_WIDTH - PAD_RIGHT}
                      y1={y}
                      y2={y}
                      stroke="#e2e8f0"
                      strokeDasharray={ratio === 0 ? undefined : '3 3'}
                    />
                    <text
                      x={PAD_LEFT - 8}
                      y={y + 4}
                      textAnchor="end"
                      fontSize="10"
                      fill="#475569"
                    >
                      {formatCompact(maxBacklinks * ratio)}
                    </text>
                    <text
                      x={CHART_WIDTH - PAD_RIGHT + 8}
                      y={y + 4}
                      textAnchor="start"
                      fontSize="10"
                      fill="#047857"
                    >
                      {formatCompact(maxDomains * ratio)}
                    </text>
                  </g>
                );
              })}

              {backlinksSeries.coords.length > 1 && (
                <polyline
                  fill="none"
                  stroke="#0f172a"
                  strokeWidth="2.25"
                  strokeLinejoin="round"
                  strokeLinecap="round"
                  points={backlinksSeries.points}
                />
              )}
              {backlinksSeries.coords.map((pt, idx) => (
                <circle
                  key={`bl-${idx}`}
                  cx={pt.x}
                  cy={pt.y}
                  r="3"
                  fill="#0f172a"
                />
              ))}

              {domainsSeries.coords.length > 1 && (
                <polyline
                  fill="none"
                  stroke="#059669"
                  strokeWidth="2.25"
                  strokeLinejoin="round"
                  strokeLinecap="round"
                  points={domainsSeries.points}
                />
              )}
              {domainsSeries.coords.map((pt, idx) => (
                <circle
                  key={`rd-${idx}`}
                  cx={pt.x}
                  cy={pt.y}
                  r="3"
                  fill="#059669"
                />
              ))}

              {trendLabelIndices.map((idx) => {
                const pt = trends[idx];
                if (!pt) return null;
                const x =
                  trends.length <= 1
                    ? PAD_LEFT + PLOT_WIDTH / 2
                    : PAD_LEFT + (idx / (trends.length - 1)) * PLOT_WIDTH;
                return (
                  <text
                    key={`tl-${idx}`}
                    x={x}
                    y={CHART_HEIGHT - 8}
                    textAnchor="middle"
                    fontSize="10"
                    fill="#64748b"
                  >
                    {shortDateLabel(pt.date)}
                  </text>
                );
              })}
            </svg>
          </div>
        )}
      </section>

      {/* New vs Lost Bar Chart */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-slate-900">New vs Lost</h3>
            <p className="text-xs text-slate-500">Monthly backlink acquisition vs churn</p>
          </div>
          <div className="flex items-center gap-3 text-xs text-slate-600">
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-xs bg-emerald-600" aria-hidden="true" />
              <span>New Backlinks</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-xs bg-rose-500" aria-hidden="true" />
              <span>Lost Backlinks</span>
            </span>
          </div>
        </div>

        {newLostTrends.length === 0 ? (
          <div className="mt-4 flex h-44 items-center justify-center rounded-lg border border-dashed border-slate-200 bg-slate-50/70 px-4 text-center text-xs text-slate-500">
            No new/lost backlink history available for this target.
          </div>
        ) : (
          <div className="mt-3">
            <svg
              role="img"
              aria-label="New vs Lost backlinks chart"
              viewBox={`0 0 ${CHART_WIDTH} ${CHART_HEIGHT}`}
              className="h-48 w-full"
            >
              <title>New vs Lost backlinks 12-month bar chart</title>
              {[0, 0.5, 1].map((ratio) => {
                const y = PAD_TOP + PLOT_HEIGHT * (1 - ratio);
                return (
                  <g key={ratio}>
                    <line
                      x1={PAD_LEFT}
                      x2={CHART_WIDTH - PAD_RIGHT}
                      y1={y}
                      y2={y}
                      stroke="#e2e8f0"
                      strokeDasharray={ratio === 0 ? undefined : '3 3'}
                    />
                    <text
                      x={PAD_LEFT - 8}
                      y={y + 4}
                      textAnchor="end"
                      fontSize="10"
                      fill="#475569"
                    >
                      {formatCompact(maxNewLost * ratio)}
                    </text>
                  </g>
                );
              })}

              {newLostTrends.map((pt, idx) => {
                const slotWidth = PLOT_WIDTH / Math.max(1, newLostTrends.length);
                const barWidth = Math.max(4, Math.min(18, slotWidth * 0.34));
                const groupCenter = PAD_LEFT + slotWidth * (idx + 0.5);
                const newVal = Math.max(0, pt.new_backlinks ?? 0);
                const lostVal = Math.max(0, pt.lost_backlinks ?? 0);
                const newHeight = (newVal / safeMaxNewLost) * PLOT_HEIGHT;
                const lostHeight = (lostVal / safeMaxNewLost) * PLOT_HEIGHT;
                const baselineY = PAD_TOP + PLOT_HEIGHT;

                return (
                  <g key={`nl-${idx}`}>
                    <rect
                      x={groupCenter - barWidth - 1.5}
                      y={baselineY - newHeight}
                      width={barWidth}
                      height={newHeight}
                      rx="2"
                      fill="#059669"
                    />
                    <rect
                      x={groupCenter + 1.5}
                      y={baselineY - lostHeight}
                      width={barWidth}
                      height={lostHeight}
                      rx="2"
                      fill="#f43f5e"
                    />
                  </g>
                );
              })}

              {newLostLabelIndices.map((idx) => {
                const pt = newLostTrends[idx];
                if (!pt) return null;
                const slotWidth = PLOT_WIDTH / Math.max(1, newLostTrends.length);
                const x = PAD_LEFT + slotWidth * (idx + 0.5);
                return (
                  <text
                    key={`nll-${idx}`}
                    x={x}
                    y={CHART_HEIGHT - 8}
                    textAnchor="middle"
                    fontSize="10"
                    fill="#64748b"
                  >
                    {shortDateLabel(pt.date)}
                  </text>
                );
              })}
            </svg>
          </div>
        )}
      </section>
    </div>
  );
}
