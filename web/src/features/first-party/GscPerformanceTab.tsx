import { keepPreviousData, useQuery } from '@tanstack/react-query';
import { ArrowDownRight, ArrowUpRight, Download, ExternalLink, Loader2 } from 'lucide-react';
import { useEffect, useId, useState, type FormEvent, type ReactNode } from 'react';
import { useSearchParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import { downloadCsv, toFormulaSafeCsv } from '../../lib/csv';
import { safeExternalHref } from '../../lib/url';
import {
  getGscChanges,
  getGscOverview,
  getGscSeeds,
  getGscTable,
  type GscClickChange,
  type GscDashboardDimension,
  type GscDashboardFilter,
  type GscDashboardRange,
  type GscOverview,
  type GscQueryPageRow,
  type GscSearchType,
  type GscSeed,
  type GscTableRow,
  type GscTotals,
} from './api';
import { DetailInspectDrawer, type DetailTarget } from './DetailInspectDrawer';
import {
  MISSING,
  cardClass,
  formatCount,
  formatCtr,
  formatPosition,
  formatSignedCount,
  secondaryButtonClass,
  tableCellClass,
  tableHeaderCellClass,
} from './format';
import { TREND_METRIC_LABELS, TrendChart, type TrendMetric } from './TrendChart';
import type { GoogleBannerInputs } from './useGoogleConnection';

// ---------------------------------------------------------------------------
// URL state: ?type=&range=&brand=&q=&device=&sub= (defaults are omitted)
// ---------------------------------------------------------------------------

const SEARCH_TYPES: ReadonlyArray<{ id: GscSearchType; label: string }> = [
  { id: 'web', label: 'Web' },
  { id: 'discover', label: 'Discover' },
  { id: 'googleNews', label: 'Google News' },
];

/** The range buttons and the Spec 4.2 presets they send. */
const DATE_RANGES = [
  { id: '7d', preset: 'last_7_days' },
  { id: '28d', preset: 'last_28_days' },
  { id: '3m', preset: 'last_3_months' },
  { id: '6m', preset: 'last_6_months' },
  { id: '12m', preset: 'last_12_months' },
  { id: '16m', preset: 'last_16_months' },
] as const satisfies ReadonlyArray<{ id: string; preset: GscDashboardRange }>;
type DateRangeId = (typeof DATE_RANGES)[number]['id'];
const DEFAULT_DATE_RANGE: DateRangeId = '28d';

type BrandFilter = 'BRANDED' | 'NON_BRANDED';
const BRAND_OPTIONS: ReadonlyArray<{ value: '' | BrandFilter; label: string }> = [
  { value: '', label: 'All' },
  { value: 'BRANDED', label: 'Branded' },
  { value: 'NON_BRANDED', label: 'Non-Branded' },
];

const DEVICES = [
  { value: '', label: 'All devices' },
  { value: 'DESKTOP', label: 'Desktop' },
  { value: 'MOBILE', label: 'Mobile' },
  { value: 'TABLET', label: 'Tablet' },
] as const;
type Device = (typeof DEVICES)[number]['value'];

type GscSubTab = 'striking' | 'queries' | 'pages' | 'seeds';
const SUB_TABS: ReadonlyArray<{ id: GscSubTab; label: string; queryBased: boolean }> = [
  { id: 'striking', label: 'Striking Distance', queryBased: true },
  { id: 'queries', label: 'Queries', queryBased: true },
  { id: 'pages', label: 'Pages', queryBased: false },
  { id: 'seeds', label: 'Free Seeds', queryBased: false },
];

const TABLE_PAGE_SIZE = 25;
const CHANGES_LIMIT = 5;
const GSC_STALE_TIME = 5 * 60_000;

/** Discover and Google News have no query dimension, brand filter or position. */
function suppressesQuery(type: GscSearchType): boolean {
  return type === 'discover' || type === 'googleNews';
}

interface GscViewState {
  type: GscSearchType;
  range: DateRangeId;
  brand: '' | BrandFilter;
  q: string;
  device: Device;
  sub: GscSubTab;
}

function readGscViewState(params: URLSearchParams): GscViewState {
  const rawType = params.get('type');
  const type = SEARCH_TYPES.find((t) => t.id === rawType)?.id ?? 'web';
  const rawRange = params.get('range');
  const range = DATE_RANGES.find((r) => r.id === rawRange)?.id ?? DEFAULT_DATE_RANGE;
  const rawBrand = params.get('brand');
  const brand: '' | BrandFilter = rawBrand === 'BRANDED' || rawBrand === 'NON_BRANDED' ? rawBrand : '';
  const q = (params.get('q') ?? '').trim();
  const rawDevice = (params.get('device') ?? '').toUpperCase();
  const device = DEVICES.find((d) => d.value === rawDevice)?.value ?? '';
  const visible = visibleSubTabs(type);
  const rawSub = params.get('sub');
  const sub =
    visible.find((tab) => tab.id === rawSub)?.id ?? (suppressesQuery(type) ? 'pages' : 'queries');
  return { type, range, brand, q, device, sub };
}

function visibleSubTabs(type: GscSearchType) {
  return SUB_TABS.filter((tab) => !(tab.queryBased && suppressesQuery(type)));
}

/**
 * The dashboard filter sent to the server. Filters the search type forbids
 * are not sent, and the brand filter yields to an active query text filter.
 */
function dashboardFilterFor(state: GscViewState): GscDashboardFilter {
  const preset: GscDashboardRange =
    DATE_RANGES.find((r) => r.id === state.range)?.preset ?? 'last_28_days';
  const suppress = suppressesQuery(state.type);
  const filter: GscDashboardFilter = { type: state.type, range: preset };
  if (state.device && state.type !== 'discover') {
    filter.device = state.device;
  }
  if (!suppress && state.q) {
    filter.query_text = state.q;
  } else if (!suppress && state.brand) {
    filter.brand_filter = state.brand;
  }
  return filter;
}

// ---------------------------------------------------------------------------
// KPI cards and click changes
// ---------------------------------------------------------------------------

interface KpiSpec {
  id: 'clicks' | 'impressions' | 'ctr' | 'position';
  label: string;
  format: (value: number | null) => string;
  delta: (current: number, previous: number) => string;
  /** True when a larger value is better. */
  higherIsBetter: boolean;
}

const KPIS: KpiSpec[] = [
  {
    id: 'clicks',
    label: 'Clicks',
    format: formatCount,
    delta: (c, p) => formatSignedCount(c - p),
    higherIsBetter: true,
  },
  {
    id: 'impressions',
    label: 'Impressions',
    format: formatCount,
    delta: (c, p) => formatSignedCount(c - p),
    higherIsBetter: true,
  },
  {
    id: 'ctr',
    label: 'CTR',
    format: formatCtr,
    delta: (c, p) => {
      const pts = (c - p) * 100;
      return `${pts > 0 ? '+' : ''}${pts.toFixed(2)} pts`;
    },
    higherIsBetter: true,
  },
  {
    id: 'position',
    label: 'Position',
    format: formatPosition,
    delta: (c, p) => {
      const diff = c - p;
      return `${diff > 0 ? '+' : ''}${diff.toFixed(1)}`;
    },
    higherIsBetter: false,
  },
];

function KpiCards({
  totals,
  prevTotals,
  showPosition,
}: {
  totals: GscTotals;
  prevTotals: GscTotals | null;
  showPosition: boolean;
}) {
  const kpis = KPIS.filter((kpi) => showPosition || kpi.id !== 'position');
  return (
    <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
      {kpis.map((kpi) => {
        const current = totals[kpi.id];
        const previous = prevTotals ? prevTotals[kpi.id] : null;
        const hasDelta = current !== null && previous !== null && prevTotals !== null;
        const diff = hasDelta ? current - previous : 0;
        const better = kpi.higherIsBetter ? diff > 0 : diff < 0;
        const worse = kpi.higherIsBetter ? diff < 0 : diff > 0;
        return (
          <div key={kpi.id} data-testid={`kpi-${kpi.id}`} className="rounded-xl border border-slate-200 bg-white px-4 py-3 shadow-xs">
            <p className="text-[11px] font-medium tracking-wider text-slate-500 uppercase">{kpi.label}</p>
            <p className="mt-1 text-xl font-semibold text-slate-900 tabular-nums">{kpi.format(current)}</p>
            {hasDelta && (
              <p
                data-testid="kpi-delta"
                className={[
                  'mt-1 inline-flex items-center gap-1 text-[11px] font-medium tabular-nums',
                  better ? 'text-emerald-700' : worse ? 'text-red-700' : 'text-slate-500',
                ].join(' ')}
              >
                {better ? (
                  <ArrowUpRight className="h-3 w-3" aria-hidden="true" />
                ) : worse ? (
                  <ArrowDownRight className="h-3 w-3" aria-hidden="true" />
                ) : null}
                <span>{kpi.delta(current, previous)}</span>
                <span className="text-slate-400">vs previous period</span>
              </p>
            )}
          </div>
        );
      })}
    </div>
  );
}

function ClickChangesCard({
  gained,
  lost,
  hasComparison,
  loading,
}: {
  gained: GscClickChange[];
  lost: GscClickChange[];
  hasComparison: boolean;
  loading: boolean;
}) {
  const headingId = useId();
  const lists: Array<{ label: string; items: GscClickChange[]; tone: string }> = [
    { label: 'Top gained', items: gained.slice(0, CHANGES_LIMIT), tone: 'text-emerald-700' },
    { label: 'Top lost', items: lost.slice(0, CHANGES_LIMIT), tone: 'text-red-700' },
  ];
  return (
    <section aria-labelledby={headingId} className={`${cardClass} space-y-3`}>
      <h2 id={headingId} className="text-sm font-semibold text-slate-900">
        Click changes
      </h2>
      {!hasComparison ? (
        <p className="text-xs text-slate-500">
          No comparison period: the previous window falls before Search Console's 16 months of
          history.
        </p>
      ) : loading ? (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading click changes...
        </p>
      ) : (
        <div className="grid gap-4 sm:grid-cols-2">
          {lists.map((list) => (
            <div key={list.label} className="space-y-1.5">
              <h3 className="text-[11px] font-medium tracking-wider text-slate-500 uppercase">{list.label}</h3>
              {list.items.length === 0 ? (
                <p className="text-xs text-slate-500">No changes.</p>
              ) : (
                <ul className="divide-y divide-slate-100">
                  {list.items.map((item) => (
                    <li key={item.key} data-testid="click-change" className="flex items-center justify-between gap-3 py-1.5">
                      <span className="min-w-0 truncate text-xs text-slate-800" title={item.key}>
                        {item.key}
                      </span>
                      <span className={`text-xs font-semibold tabular-nums ${list.tone}`}>
                        {formatSignedCount(item.delta)}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

// ---------------------------------------------------------------------------
// Sub-tab tables and CSV export
// ---------------------------------------------------------------------------

function ExternalPageLink({ url }: { url: string }) {
  const href = safeExternalHref(url);
  if (!href) {
    return null;
  }
  return (
    <a
      href={href}
      target="_blank"
      rel="noopener noreferrer"
      aria-label={`Open ${url} in a new tab`}
      className="ml-1 inline-flex align-middle text-slate-400 hover:text-slate-700"
    >
      <ExternalLink className="h-3 w-3" aria-hidden="true" />
    </a>
  );
}

function KeyButton({ label, onClick }: { label: string; onClick: () => void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="max-w-md text-left break-all whitespace-pre-wrap text-slate-900 hover:underline"
    >
      {label}
    </button>
  );
}

interface CsvExport {
  headers: string[];
  rows: Array<Array<string | number | null>>;
}

function tableCsv(dimensionLabel: string, rows: GscTableRow[], showPosition: boolean): CsvExport {
  const headers = [dimensionLabel, 'Clicks', 'Impressions', 'CTR'];
  if (showPosition) {
    headers.push('Position');
  }
  headers.push('Previous clicks');
  return {
    headers,
    rows: rows.map((row) => {
      const cells: Array<string | number | null> = [row.key, row.clicks, row.impressions, row.ctr];
      if (showPosition) {
        cells.push(row.position);
      }
      cells.push(row.prev_clicks);
      return cells;
    }),
  };
}

function strikingCsv(rows: GscQueryPageRow[]): CsvExport {
  return {
    headers: ['Query', 'Page', 'Clicks', 'Impressions', 'CTR', 'Position'],
    rows: rows.map((row) => [row.query, row.page, row.clicks, row.impressions, row.ctr, row.position]),
  };
}

function seedsCsv(rows: GscSeed[]): CsvExport {
  return {
    headers: ['Keyword', 'Reason', 'Page', 'Position', 'Impressions', 'Clicks'],
    rows: rows.map((row) => [row.keyword, row.reason, row.page, row.position, row.impressions, row.clicks]),
  };
}

function PerformanceTable({
  label,
  rows,
  showPosition,
  onOpen,
}: {
  label: string;
  rows: GscTableRow[];
  showPosition: boolean;
  onOpen: (key: string) => void;
}) {
  return (
    <table aria-label={label} className="min-w-full divide-y divide-slate-200 text-left">
      <thead className="bg-slate-50">
        <tr>
          <th className={tableHeaderCellClass}>{label === 'Pages' ? 'Page' : 'Query'}</th>
          <th className={tableHeaderCellClass}>Clicks</th>
          <th className={tableHeaderCellClass}>Impressions</th>
          <th className={tableHeaderCellClass}>CTR</th>
          {showPosition && <th className={tableHeaderCellClass}>Position</th>}
          <th className={tableHeaderCellClass}>Prev. clicks</th>
        </tr>
      </thead>
      <tbody className="divide-y divide-slate-100 bg-white">
        {rows.map((row) => (
          <tr key={row.key} className="hover:bg-slate-50">
            <td className={`${tableCellClass} whitespace-normal`}>
              <KeyButton label={row.key} onClick={() => onOpen(row.key)} />
              {label === 'Pages' && <ExternalPageLink url={row.key} />}
            </td>
            <td className={tableCellClass}>{formatCount(row.clicks)}</td>
            <td className={tableCellClass}>{formatCount(row.impressions)}</td>
            <td className={tableCellClass}>{formatCtr(row.ctr)}</td>
            {showPosition && <td className={tableCellClass}>{formatPosition(row.position)}</td>}
            <td data-testid="prev-clicks" className={tableCellClass}>
              {formatCount(row.prev_clicks)}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function EmptyRows({ text }: { text: string }) {
  return <p className="px-4 py-6 text-center text-xs text-slate-500">{text}</p>;
}

// ---------------------------------------------------------------------------
// The tab
// ---------------------------------------------------------------------------

interface GscPerformanceTabProps {
  projectId: string;
  renderBanners: (inputs: GoogleBannerInputs) => ReactNode;
}

function pillClass(active: boolean): string {
  return [
    'rounded-md px-2.5 py-1 text-xs font-medium transition-colors',
    active ? 'bg-slate-900 text-white shadow-xs' : 'text-slate-600 hover:bg-slate-100',
  ].join(' ');
}

/**
 * The query text filter. Mount it with key={appliedQuery} so the draft is
 * re-seeded whenever ?q= changes from outside (back navigation, a nav link).
 */
function QueryFilterForm({
  appliedQuery,
  disabled,
  onApply,
}: {
  appliedQuery: string;
  disabled: boolean;
  onApply: (q: string) => void;
}) {
  const inputId = useId();
  const [draft, setDraft] = useState(appliedQuery);

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    onApply(draft.trim());
  }

  return (
    <form onSubmit={submit} className="space-y-1">
      <label htmlFor={inputId} className="text-[11px] font-medium text-slate-500">
        Query filter
      </label>
      <input
        id={inputId}
        type="search"
        aria-label="Query filter"
        value={draft}
        onChange={(event) => setDraft(event.target.value)}
        disabled={disabled}
        title={disabled ? 'Set the brand filter to All to filter by query text.' : undefined}
        placeholder="Press Enter to apply"
        className="block w-52 rounded-lg border border-slate-300 px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-500 focus:outline-none disabled:bg-slate-100 disabled:text-slate-400"
      />
    </form>
  );
}

export function GscPerformanceTab({ projectId, renderBanners }: GscPerformanceTabProps) {
  const { isAuthenticated } = useWorkspace();
  const [searchParams, setSearchParams] = useSearchParams();
  const view = readGscViewState(searchParams);
  const filter = dashboardFilterFor(view);
  const suppress = suppressesQuery(view.type);
  const showPosition = !suppress;

  const [metricChoice, setMetricChoice] = useState<TrendMetric>('clicks');
  const metric: TrendMetric = metricChoice === 'position' && !showPosition ? 'clicks' : metricChoice;
  const [detailTarget, setDetailTarget] = useState<DetailTarget | null>(null);
  const filterKey = JSON.stringify(filter);
  const [paging, setPaging] = useState<{ key: string; page: number }>({ key: '', page: 1 });
  const tableDimension: GscDashboardDimension = view.sub === 'pages' ? 'page' : 'query';
  const pagingKey = `${filterKey}|${view.sub}`;
  const page = paging.key === pagingKey ? paging.page : 1;

  function updateParams(patch: Partial<Record<'type' | 'range' | 'brand' | 'q' | 'device' | 'sub', string>>) {
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        for (const [key, value] of Object.entries(patch)) {
          if (value) {
            next.set(key, value);
          } else {
            next.delete(key);
          }
        }
        return next;
      },
      { replace: true },
    );
  }

  const overviewQuery = useQuery({
    queryKey: ['gsc-overview', projectId, filter],
    queryFn: () => getGscOverview(projectId, filter),
    enabled: isAuthenticated,
    staleTime: GSC_STALE_TIME,
    placeholderData: keepPreviousData,
  });
  const changesDimension: GscDashboardDimension = suppress ? 'page' : 'query';
  const changesQuery = useQuery({
    queryKey: ['gsc-changes', projectId, filter, changesDimension],
    queryFn: () => getGscChanges(projectId, { ...filter, dimension: changesDimension }),
    enabled: isAuthenticated,
    staleTime: GSC_STALE_TIME,
  });
  const tableQuery = useQuery({
    queryKey: ['gsc-table', projectId, filter, tableDimension, page],
    queryFn: () =>
      getGscTable(projectId, { ...filter, dimension: tableDimension, page, size: TABLE_PAGE_SIZE }),
    enabled: isAuthenticated && (view.sub === 'queries' || view.sub === 'pages'),
    staleTime: GSC_STALE_TIME,
  });
  const seedsQuery = useQuery({
    queryKey: ['gsc-seeds', projectId],
    queryFn: () => getGscSeeds(projectId),
    enabled: isAuthenticated && view.sub === 'seeds',
    staleTime: GSC_STALE_TIME,
  });

  const overview: GscOverview | undefined = overviewQuery.data;
  const brandUnclassified = !suppress && overview?.brand_classified === false;
  const brandVisible = !suppress && !brandUnclassified;
  // The property cannot classify brand: a ?brand= from the URL must not keep
  // filtering (on web the server forwards it upstream) or lock the query input.
  useEffect(() => {
    if (!brandUnclassified || !searchParams.has('brand')) {
      return;
    }
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        next.delete('brand');
        return next;
      },
      { replace: true },
    );
  }, [brandUnclassified, searchParams, setSearchParams]);
  const hasComparison = overview ? overview.prev_totals !== null : true;

  const bannerErrors = [overviewQuery.error, changesQuery.error, tableQuery.error, seedsQuery.error].filter(
    (err) => err !== null,
  );

  function openDetail(dimension: GscDashboardDimension, key: string) {
    setDetailTarget({ dimension, key });
  }

  function currentCsv(): CsvExport | null {
    switch (view.sub) {
      case 'striking':
        return overview ? strikingCsv(overview.striking_distance) : null;
      case 'seeds':
        return seedsQuery.data ? seedsCsv(seedsQuery.data.seeds) : null;
      default:
        return tableQuery.data
          ? tableCsv(view.sub === 'pages' ? 'Page' : 'Query', tableQuery.data.rows, showPosition)
          : null;
    }
  }
  const csv = currentCsv();

  function exportCsv() {
    if (!csv) {
      return;
    }
    downloadCsv(
      toFormulaSafeCsv(csv.headers, csv.rows),
      `search-console-${view.sub}-${view.type}-${view.range}.csv`,
    );
  }

  const subTabs = visibleSubTabs(view.type);
  const activeSubLabel = subTabs.find((tab) => tab.id === view.sub)?.label ?? 'Pages';
  const metrics = (Object.keys(TREND_METRIC_LABELS) as TrendMetric[]).filter(
    (m) => showPosition || m !== 'position',
  );

  function renderSubTab(): ReactNode {
    if (view.sub === 'striking') {
      const rows = overview?.striking_distance ?? [];
      if (!overview) {
        return null;
      }
      if (rows.length === 0) {
        return <EmptyRows text="No striking-distance queries (positions 4 to 20) in this range." />;
      }
      return (
        <table aria-label="Striking Distance" className="min-w-full divide-y divide-slate-200 text-left">
          <thead className="bg-slate-50">
            <tr>
              <th className={tableHeaderCellClass}>Query</th>
              <th className={tableHeaderCellClass}>Page</th>
              <th className={tableHeaderCellClass}>Clicks</th>
              <th className={tableHeaderCellClass}>Impressions</th>
              <th className={tableHeaderCellClass}>CTR</th>
              <th className={tableHeaderCellClass}>Position</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100 bg-white">
            {rows.map((row) => (
              <tr key={`${row.query}|${row.page}`} className="hover:bg-slate-50">
                <td className={`${tableCellClass} whitespace-normal`}>
                  <KeyButton label={row.query} onClick={() => openDetail('query', row.query)} />
                </td>
                <td className={`${tableCellClass} max-w-xs font-mono text-[11px] break-all whitespace-normal`}>
                  {row.page}
                  <ExternalPageLink url={row.page} />
                </td>
                <td className={tableCellClass}>{formatCount(row.clicks)}</td>
                <td className={tableCellClass}>{formatCount(row.impressions)}</td>
                <td className={tableCellClass}>{formatCtr(row.ctr)}</td>
                <td className={tableCellClass}>{formatPosition(row.position)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      );
    }
    if (view.sub === 'seeds') {
      if (seedsQuery.isPending) {
        return <EmptyRows text="Loading free seed keywords..." />;
      }
      const seeds = seedsQuery.data?.seeds ?? [];
      if (seedsQuery.isError) {
        return null;
      }
      if (seeds.length === 0) {
        return <EmptyRows text="No seed keywords in the last 28 days of web search." />;
      }
      return (
        <table aria-label="Free Seeds" className="min-w-full divide-y divide-slate-200 text-left">
          <thead className="bg-slate-50">
            <tr>
              <th className={tableHeaderCellClass}>Keyword</th>
              <th className={tableHeaderCellClass}>Reason</th>
              <th className={tableHeaderCellClass}>Page</th>
              <th className={tableHeaderCellClass}>Position</th>
              <th className={tableHeaderCellClass}>Impressions</th>
              <th className={tableHeaderCellClass}>Clicks</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100 bg-white">
            {seeds.map((seed) => (
              <tr key={`${seed.keyword}|${seed.page}`}>
                <td className={`${tableCellClass} whitespace-pre-wrap`}>{seed.keyword}</td>
                <td className={`${tableCellClass} font-mono text-[11px]`}>{seed.reason}</td>
                <td className={`${tableCellClass} max-w-xs font-mono text-[11px] break-all whitespace-normal`}>
                  {seed.page || MISSING}
                </td>
                <td className={tableCellClass}>{formatPosition(seed.position)}</td>
                <td className={tableCellClass}>{formatCount(seed.impressions)}</td>
                <td className={tableCellClass}>{formatCount(seed.clicks)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      );
    }
    if (tableQuery.isPending) {
      return <EmptyRows text={`Loading ${activeSubLabel.toLowerCase()}...`} />;
    }
    if (tableQuery.isError) {
      return null;
    }
    const data = tableQuery.data;
    if (data.rows.length === 0) {
      return <EmptyRows text="No rows for this filter and range." />;
    }
    return (
      <>
        <PerformanceTable
          label={activeSubLabel}
          rows={data.rows}
          showPosition={showPosition}
          onOpen={(key) => openDetail(tableDimension, key)}
        />
        <div className="flex items-center justify-between border-t border-slate-200 px-4 py-2 text-[11px] text-slate-500">
          <span>
            Page {data.page}
            {data.total_count !== null && ` - ${formatCount(data.total_count)} rows`}
          </span>
          <div className="flex gap-2">
            <button
              type="button"
              disabled={data.page <= 1}
              onClick={() => setPaging({ key: pagingKey, page: Math.max(1, page - 1) })}
              className={secondaryButtonClass}
            >
              Previous
            </button>
            <button
              type="button"
              disabled={!data.has_next_page}
              onClick={() => setPaging({ key: pagingKey, page: page + 1 })}
              className={secondaryButtonClass}
            >
              Next
            </button>
          </div>
        </div>
      </>
    );
  }

  return (
    <div className="space-y-5">
      {renderBanners({ errors: bannerErrors })}

      <div className={`${cardClass} flex flex-wrap items-end gap-x-6 gap-y-3`}>
        <div className="space-y-1">
          <p className="text-[11px] font-medium text-slate-500">Search type</p>
          <div role="group" aria-label="Search type" className="flex gap-1 rounded-lg bg-slate-50 p-1">
            {SEARCH_TYPES.map((type) => (
              <button
                key={type.id}
                type="button"
                aria-pressed={view.type === type.id}
                onClick={() => updateParams({ type: type.id === 'web' ? '' : type.id })}
                className={pillClass(view.type === type.id)}
              >
                {type.label}
              </button>
            ))}
          </div>
        </div>
        <div className="space-y-1">
          <p className="text-[11px] font-medium text-slate-500">Date range</p>
          <div role="group" aria-label="Date range" className="flex gap-1 rounded-lg bg-slate-50 p-1">
            {DATE_RANGES.map((range) => (
              <button
                key={range.id}
                type="button"
                aria-pressed={view.range === range.id}
                onClick={() => updateParams({ range: range.id === DEFAULT_DATE_RANGE ? '' : range.id })}
                className={pillClass(view.range === range.id)}
              >
                {range.id}
              </button>
            ))}
          </div>
        </div>
        {!suppress && (
          <QueryFilterForm
            key={view.q}
            appliedQuery={view.q}
            disabled={brandVisible && view.brand !== '' && view.q === ''}
            onApply={(q) => updateParams({ q })}
          />
        )}
        {brandVisible && (
          <label className="space-y-1">
            <span className="block text-[11px] font-medium text-slate-500">Brand</span>
            <select
              aria-label="Brand filter"
              value={view.brand}
              disabled={view.q !== ''}
              title={view.q !== '' ? 'Clear the query filter to filter by brand.' : undefined}
              onChange={(event) => updateParams({ brand: event.target.value })}
              className="block rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 disabled:bg-slate-100 disabled:text-slate-400"
            >
              {BRAND_OPTIONS.map((option) => (
                <option key={option.value} value={option.value}>
                  {option.label}
                </option>
              ))}
            </select>
          </label>
        )}
        {view.type !== 'discover' && (
          <label className="space-y-1">
            <span className="block text-[11px] font-medium text-slate-500">Device</span>
            <select
              aria-label="Device"
              value={view.device}
              onChange={(event) => updateParams({ device: event.target.value })}
              className="block rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900"
            >
              {DEVICES.map((device) => (
                <option key={device.value} value={device.value}>
                  {device.label}
                </option>
              ))}
            </select>
          </label>
        )}
        {overview && (
          <p className="ml-auto text-[11px] text-slate-500">
            <span className="font-mono">{`${overview.range.start_date} to ${overview.range.end_date}`}</span>
            {overviewQuery.isPlaceholderData && <span className="ml-2">Updating...</span>}
          </p>
        )}
      </div>

      {overviewQuery.isPending && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading Search Console overview...
        </p>
      )}

      {overview && (
        <>
          <KpiCards totals={overview.totals} prevTotals={overview.prev_totals} showPosition={showPosition} />
          {overview.prev_totals === null && (
            <p className="text-[11px] text-slate-500">
              Comparison hidden: the previous period is older than Search Console's 16 months of
              history.
            </p>
          )}
          <section className={`${cardClass} space-y-3`}>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h2 className="text-sm font-semibold text-slate-900">Daily trend</h2>
              <div role="group" aria-label="Trend metric" className="flex gap-1 rounded-lg bg-slate-50 p-1">
                {metrics.map((m) => (
                  <button
                    key={m}
                    type="button"
                    aria-pressed={metric === m}
                    onClick={() => setMetricChoice(m)}
                    className={pillClass(metric === m)}
                  >
                    {TREND_METRIC_LABELS[m]}
                  </button>
                ))}
              </div>
            </div>
            <TrendChart points={overview.trend} metric={metric} />
          </section>
        </>
      )}

      <ClickChangesCard
        gained={changesQuery.data?.gained ?? []}
        lost={changesQuery.data?.lost ?? []}
        hasComparison={hasComparison}
        loading={changesQuery.isPending}
      />

      <section className="rounded-xl border border-slate-200 bg-white shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-4 pt-2">
          <div role="tablist" aria-label="Search Console views" className="flex flex-wrap gap-1">
            {subTabs.map((tab) => (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={view.sub === tab.id}
                onClick={() => updateParams({ sub: tab.id })}
                className={[
                  '-mb-px border-b-2 px-3 py-2 text-xs font-medium',
                  view.sub === tab.id
                    ? 'border-slate-900 text-slate-900'
                    : 'border-transparent text-slate-500 hover:text-slate-700',
                ].join(' ')}
              >
                {tab.label}
              </button>
            ))}
          </div>
          <button type="button" onClick={exportCsv} disabled={!csv} className={`${secondaryButtonClass} mb-2`}>
            <Download className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Export CSV</span>
          </button>
        </div>
        <div role="tabpanel" aria-label={activeSubLabel} className="overflow-x-auto">
          {view.sub === 'seeds' && (
            <p className="px-4 pt-3 text-[11px] text-slate-500">
              Free seeds always use the last 28 days of web search, independent of the filters above.
            </p>
          )}
          {renderSubTab()}
        </div>
      </section>

      <DetailInspectDrawer
        projectId={projectId}
        filter={filter}
        target={detailTarget}
        showPosition={showPosition}
        onClose={() => setDetailTarget(null)}
      />
    </div>
  );
}
