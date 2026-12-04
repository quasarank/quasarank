import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  getPaginationRowModel,
  useReactTable,
} from '@tanstack/react-table';
import { Download, ExternalLink, Plus, Star } from 'lucide-react';
import { useMemo, useState } from 'react';
import type { RankAddKeywordsResponse, RankResultRow } from '../../lib/api';
import { downloadCsv } from '../../lib/csv';
import { safeExternalHref } from '../../lib/url';
import {
  plural,
  secondaryButtonClass,
  tableCellClass,
  tableHeaderCellClass,
} from '../first-party/format';
import { AddKeywordsForm } from './AddKeywordsForm';
import { toRankCsv } from './rankCsv';
import { DASH, formatCpc, formatRankNumber, rankErrorCopy } from './rankFormat';

const PAGE_SIZE = 50;

type PositionBracket = 'all' | 'top3' | 'top10' | 'top20' | 'top100' | 'not_ranking';
type DeltaDirection = 'all' | 'improved' | 'declined' | 'new' | 'lost';

interface RankTableFilters {
  search: string;
  bracket: PositionBracket;
  direction: DeltaDirection;
  pinnedOnly: boolean;
}

const BRACKET_MAX: Readonly<Record<Exclude<PositionBracket, 'all' | 'not_ranking'>, number>> = {
  top3: 3,
  top10: 10,
  top20: 20,
  top100: 100,
};

/** Applies the filter bar: search substring, position bracket, delta direction, pinned-only. */
function filterRankRows(rows: readonly RankResultRow[], f: RankTableFilters): RankResultRow[] {
  const needle = f.search.trim().toLowerCase();
  return rows.filter((row) => {
    if (needle && !row.keyword.toLowerCase().includes(needle)) {
      return false;
    }
    if (f.pinnedOnly && row.pinned_at === null) {
      return false;
    }
    if (f.bracket === 'not_ranking' && row.position !== null) {
      return false;
    }
    if (f.bracket !== 'all' && f.bracket !== 'not_ranking') {
      if (row.position === null || row.position > BRACKET_MAX[f.bracket]) {
        return false;
      }
    }
    switch (f.direction) {
      case 'improved':
        return row.delta !== null && row.delta > 0;
      case 'declined':
        return row.delta !== null && row.delta < 0;
      case 'new':
        return row.position !== null && row.previous_position === null;
      case 'lost':
        return row.position === null && row.previous_position !== null;
      default:
        return true;
    }
  });
}

function DeltaBadge({ row }: { row: RankResultRow }) {
  const base = 'inline-flex rounded-md px-1.5 py-0.5 text-[11px] font-semibold';
  if (row.delta !== null) {
    if (row.delta > 0) {
      return <span className={`${base} bg-emerald-50 text-emerald-700`}>+{row.delta}</span>;
    }
    if (row.delta < 0) {
      return <span className={`${base} bg-red-50 text-red-700`}>{row.delta}</span>;
    }
    return <span className={`${base} bg-slate-100 text-slate-600`}>0</span>;
  }
  if (row.position !== null && row.previous_position === null) {
    return <span className={`${base} bg-blue-50 text-blue-700`}>New</span>;
  }
  if (row.position === null && row.previous_position !== null) {
    return <span className={`${base} bg-amber-50 text-amber-800`}>Lost</span>;
  }
  return <span className="text-slate-400">{DASH}</span>;
}

function displayUrl(url: string): string {
  return url.replace(/^https?:\/\//, '');
}

function csvFileName(domain: string, device: string): string {
  const safe = domain.replace(/[^a-z0-9.-]+/gi, '-');
  return `rank-tracking-${safe}-${device}.csv`;
}

interface RankTrackingTableProps {
  rows: readonly RankResultRow[];
  domain: string;
  device: string;
  busy: boolean;
  addPending: boolean;
  addError: unknown;
  actionError: unknown;
  onAdd: (keywords: string[], matchCase: boolean) => Promise<RankAddKeywordsResponse>;
  onPin: (keywordIds: string[], pinned: boolean) => Promise<unknown>;
  onRemove: (keywordIds: string[]) => Promise<unknown>;
  onOpenHistory: (row: RankResultRow) => void;
}

const columnHelper = createColumnHelper<RankResultRow>();

/** The results table with its filter bar, bulk actions, CSV export and pagination. */
export function RankTrackingTable({
  rows,
  domain,
  device,
  busy,
  addPending,
  addError,
  actionError,
  onAdd,
  onPin,
  onRemove,
  onOpenHistory,
}: RankTrackingTableProps) {
  const [filters, setFilters] = useState<RankTableFilters>({
    search: '',
    bracket: 'all',
    direction: 'all',
    pinnedOnly: false,
  });
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const [confirmRemove, setConfirmRemove] = useState(false);
  const [addOpen, setAddOpen] = useState(false);

  const filtered = useMemo(() => filterRankRows(rows, filters), [rows, filters]);
  const selectedIds = filtered.filter((r) => selected.has(r.keyword_id)).map((r) => r.keyword_id);

  const columns = useMemo(() => {
    const toggleSelected = (id: string) =>
      setSelected((prev) => {
        const next = new Set(prev);
        if (next.has(id)) {
          next.delete(id);
        } else {
          next.add(id);
        }
        return next;
      });
    return [
      columnHelper.display({
        id: 'select',
        header: () => <span className="sr-only">Select</span>,
        cell: ({ row }) => (
          <input
            type="checkbox"
            aria-label={`Select ${row.original.keyword}`}
            checked={selected.has(row.original.keyword_id)}
            onChange={() => toggleSelected(row.original.keyword_id)}
          />
        ),
      }),
      columnHelper.display({
        id: 'pin',
        header: () => <span className="sr-only">Pinned</span>,
        cell: ({ row }) => {
          const pinned = row.original.pinned_at !== null;
          return (
            <button
              type="button"
              aria-label={`${pinned ? 'Unpin' : 'Pin'} ${row.original.keyword}`}
              aria-pressed={pinned}
              disabled={busy}
              onClick={() => void onPin([row.original.keyword_id], !pinned).catch(() => undefined)}
              className="rounded p-0.5 text-slate-400 hover:text-amber-500 disabled:opacity-50"
            >
              <Star
                className={`h-3.5 w-3.5 ${pinned ? 'fill-amber-400 text-amber-500' : ''}`}
                aria-hidden="true"
              />
            </button>
          );
        },
      }),
      columnHelper.accessor('keyword', {
        header: 'Keyword',
        cell: ({ row }) => {
          const r = row.original;
          const verifyHref = safeExternalHref(r.google_serp_url);
          return (
            <span className="inline-flex items-center gap-1.5">
              <button
                type="button"
                onClick={() => onOpenHistory(r)}
                className="font-medium text-slate-900 hover:underline"
                title="Show position history"
              >
                <span data-testid="rank-row-keyword">{r.keyword}</span>
              </button>
              {r.match_case && (
                <span
                  title="Match case: tracked with exact capitalization"
                  className="rounded bg-slate-100 px-1 py-0.5 text-[10px] font-semibold text-slate-600"
                >
                  Aa
                </span>
              )}
              {verifyHref && (
                <a
                  href={verifyHref}
                  target="_blank"
                  rel="noopener noreferrer"
                  aria-label={`Verify ${r.keyword} on Google`}
                  className="text-slate-400 hover:text-blue-700"
                >
                  <ExternalLink className="h-3 w-3" aria-hidden="true" />
                </a>
              )}
            </span>
          );
        },
      }),
      columnHelper.accessor('position', {
        header: 'Position',
        cell: ({ getValue }) => <span className="font-semibold">{getValue() ?? DASH}</span>,
      }),
      columnHelper.display({
        id: 'delta',
        header: 'Change',
        cell: ({ row }) => <DeltaBadge row={row.original} />,
      }),
      columnHelper.accessor('url', {
        header: 'Landing page',
        cell: ({ getValue }) => {
          const url = getValue();
          if (url === null) {
            return <span className="text-slate-400">{DASH}</span>;
          }
          const href = safeExternalHref(url);
          return href ? (
            <a
              href={href}
              target="_blank"
              rel="noopener noreferrer"
              className="block max-w-64 truncate text-blue-700 hover:underline"
            >
              {displayUrl(url)}
            </a>
          ) : (
            <span className="block max-w-64 truncate">{url}</span>
          );
        },
      }),
      columnHelper.accessor('serp_features', {
        header: 'SERP features',
        cell: ({ getValue }) => {
          const features = getValue();
          if (features.length === 0) {
            return <span className="text-slate-400">{DASH}</span>;
          }
          return (
            <span className="flex flex-wrap gap-1">
              {features.map((f) => (
                <span key={f} className="rounded-full bg-slate-100 px-1.5 py-0.5 text-[10px] text-slate-600">
                  {f.replace(/_/g, ' ')}
                </span>
              ))}
            </span>
          );
        },
      }),
      columnHelper.accessor('search_volume', {
        header: 'Volume',
        cell: ({ getValue }) => formatRankNumber(getValue()),
      }),
      columnHelper.accessor('keyword_difficulty', {
        header: 'KD',
        cell: ({ getValue }) => formatRankNumber(getValue()),
      }),
      columnHelper.accessor('cpc', {
        header: 'CPC',
        cell: ({ getValue }) => formatCpc(getValue()),
      }),
    ];
  }, [selected, busy, onPin, onOpenHistory]);

  const table = useReactTable({
    data: filtered,
    columns,
    getRowId: (row) => `${row.keyword_id}:${row.device}`,
    getCoreRowModel: getCoreRowModel(),
    getPaginationRowModel: getPaginationRowModel(),
    initialState: { pagination: { pageIndex: 0, pageSize: PAGE_SIZE } },
  });

  async function runBulk(action: () => Promise<unknown>) {
    try {
      await action();
      setSelected(new Set());
    } catch {
      // The page renders the mutation error.
    }
  }

  const pageCount = Math.max(1, table.getPageCount());

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-end gap-3">
        <div>
          <label htmlFor="rank-filter-search" className="block text-[11px] font-medium text-slate-500">
            Search keywords
          </label>
          <input
            id="rank-filter-search"
            type="search"
            value={filters.search}
            onChange={(e) => setFilters((f) => ({ ...f, search: e.target.value }))}
            className="mt-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs shadow-xs focus:border-slate-900 focus:outline-none"
          />
        </div>
        <div>
          <label htmlFor="rank-filter-bracket" className="block text-[11px] font-medium text-slate-500">
            Position
          </label>
          <select
            id="rank-filter-bracket"
            value={filters.bracket}
            onChange={(e) => setFilters((f) => ({ ...f, bracket: e.target.value as PositionBracket }))}
            className="mt-1 rounded-lg border border-slate-300 bg-white px-2 py-1.5 text-xs shadow-xs"
          >
            <option value="all">All positions</option>
            <option value="top3">Top 3</option>
            <option value="top10">Top 10</option>
            <option value="top20">Top 20</option>
            <option value="top100">Top 100</option>
            <option value="not_ranking">Not ranking</option>
          </select>
        </div>
        <div>
          <label htmlFor="rank-filter-direction" className="block text-[11px] font-medium text-slate-500">
            Change
          </label>
          <select
            id="rank-filter-direction"
            value={filters.direction}
            onChange={(e) => setFilters((f) => ({ ...f, direction: e.target.value as DeltaDirection }))}
            className="mt-1 rounded-lg border border-slate-300 bg-white px-2 py-1.5 text-xs shadow-xs"
          >
            <option value="all">Any change</option>
            <option value="improved">Improved</option>
            <option value="declined">Declined</option>
            <option value="new">New</option>
            <option value="lost">Lost</option>
          </select>
        </div>
        <label className="flex items-center gap-1.5 pb-1.5 text-xs text-slate-700">
          <input
            type="checkbox"
            checked={filters.pinnedOnly}
            onChange={(e) => setFilters((f) => ({ ...f, pinnedOnly: e.target.checked }))}
          />
          Pinned only
        </label>

        <div className="ml-auto flex flex-wrap items-center gap-2">
          <button type="button" className={secondaryButtonClass} onClick={() => setAddOpen((v) => !v)}>
            <Plus className="h-3.5 w-3.5" aria-hidden="true" />
            Add Keywords
          </button>
          <button
            type="button"
            className={secondaryButtonClass}
            disabled={filtered.length === 0}
            onClick={() => downloadCsv(toRankCsv(filtered), csvFileName(domain, device))}
          >
            <Download className="h-3.5 w-3.5" aria-hidden="true" />
            Export CSV
          </button>
        </div>
      </div>

      {addOpen && (
        <AddKeywordsForm
          pending={addPending}
          error={addError}
          onAdd={onAdd}
          onClose={() => setAddOpen(false)}
        />
      )}

      <div className="flex flex-wrap items-center gap-2 text-xs text-slate-600">
        <span>{plural(selectedIds.length, 'keyword')} selected</span>
        <button
          type="button"
          className={secondaryButtonClass}
          disabled={selectedIds.length === 0 || busy}
          onClick={() => void runBulk(() => onPin(selectedIds, true))}
        >
          Pin selected
        </button>
        <button
          type="button"
          className={secondaryButtonClass}
          disabled={selectedIds.length === 0 || busy}
          onClick={() => void runBulk(() => onPin(selectedIds, false))}
        >
          Unpin selected
        </button>
        {confirmRemove ? (
          <>
            <button
              type="button"
              className="inline-flex items-center gap-1.5 rounded-lg bg-red-600 px-3 py-1.5 text-xs font-medium text-white shadow-xs hover:bg-red-700 disabled:opacity-50"
              disabled={selectedIds.length === 0 || busy}
              onClick={() => {
                setConfirmRemove(false);
                void runBulk(() => onRemove(selectedIds));
              }}
            >
              Confirm remove
            </button>
            <button type="button" className={secondaryButtonClass} onClick={() => setConfirmRemove(false)}>
              Cancel
            </button>
            <span className="text-[11px] text-slate-500">Past snapshots are kept.</span>
          </>
        ) : (
          <button
            type="button"
            className={secondaryButtonClass}
            disabled={selectedIds.length === 0 || busy}
            onClick={() => setConfirmRemove(true)}
          >
            Remove selected
          </button>
        )}
      </div>

      {actionError !== null && actionError !== undefined && (
        <p role="alert" className="text-xs text-red-700">
          {rankErrorCopy(actionError, 'keywords')}
        </p>
      )}

      <div className="overflow-x-auto rounded-lg border border-slate-200">
        <table aria-label="Rank tracking results" className="min-w-full divide-y divide-slate-200 text-left">
          <thead className="bg-slate-50">
            {table.getHeaderGroups().map((group) => (
              <tr key={group.id}>
                {group.headers.map((header) => (
                  <th key={header.id} scope="col" className={tableHeaderCellClass}>
                    {flexRender(header.column.columnDef.header, header.getContext())}
                  </th>
                ))}
              </tr>
            ))}
          </thead>
          <tbody className="divide-y divide-slate-100 bg-white">
            {table.getRowModel().rows.map((row) => (
              <tr key={row.id}>
                {row.getVisibleCells().map((cell) => (
                  <td key={cell.id} className={tableCellClass}>
                    {flexRender(cell.column.columnDef.cell, cell.getContext())}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
        {filtered.length === 0 && (
          <p className="py-8 text-center text-sm text-slate-500">
            {rows.length === 0
              ? 'No keywords tracked yet. Add keywords, then use Check Now.'
              : 'No keywords match these filters.'}
          </p>
        )}
      </div>

      {pageCount > 1 && (
        <div className="flex items-center justify-end gap-2 text-xs text-slate-600">
          <button
            type="button"
            className={secondaryButtonClass}
            disabled={!table.getCanPreviousPage()}
            onClick={() => table.previousPage()}
          >
            Previous
          </button>
          <span>
            Page {table.getState().pagination.pageIndex + 1} of {pageCount}
          </span>
          <button
            type="button"
            className={secondaryButtonClass}
            disabled={!table.getCanNextPage()}
            onClick={() => table.nextPage()}
          >
            Next
          </button>
        </div>
      )}
    </div>
  );
}
