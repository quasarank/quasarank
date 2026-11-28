import { useQuery } from '@tanstack/react-query';
import {
  flexRender,
  getCoreRowModel,
  useReactTable,
  type ColumnDef,
  type SortingState,
} from '@tanstack/react-table';
import {
  AlertCircle,
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  Loader2,
  RotateCcw,
  Search,
} from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import {
  fetchAuditPages,
  type AuditPageRow,
  type AuditPagesFilter,
  type AuditPagesSortColumn,
  type FetchClass,
} from '../../lib/api';

const PAGE_SIZE = 100;

function parseOptionalNonNegInt(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed) {
    return undefined;
  }
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) {
    return undefined;
  }
  return n;
}

function statusPillClass(statusCode: number | null, fetchClass: FetchClass): string {
  if (fetchClass === 'blocked') {
    return 'bg-red-50 text-red-700 ring-red-600/20';
  }
  if (fetchClass === 'rate_limited') {
    return 'bg-amber-50 text-amber-800 ring-amber-600/20';
  }
  if (fetchClass === 'error' || statusCode === null) {
    return 'bg-slate-100 text-slate-600 ring-slate-500/20';
  }
  if (statusCode >= 500) {
    return 'bg-red-50 text-red-700 ring-red-600/20';
  }
  if (statusCode >= 400) {
    return 'bg-amber-50 text-amber-800 ring-amber-600/20';
  }
  if (statusCode >= 300) {
    return 'bg-sky-50 text-sky-700 ring-sky-600/20';
  }
  return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
}

export interface PagesTableProps {
  projectId: string;
  auditId: string;
  onSelectPage: (pageId: string) => void;
}

export function PagesTable({ projectId, auditId, onSelectPage }: PagesTableProps) {
  const [page, setPage] = useState(1);
  const [sorting, setSorting] = useState<SortingState>([{ id: 'url', desc: false }]);

  const [queryInput, setQueryInput] = useState('');
  const [statusFilter, setStatusFilter] = useState<'all' | 'ok' | 'redirect' | 'error' | 'missing'>(
    'all',
  );
  const [fetchClassFilter, setFetchClassFilter] = useState<'all' | FetchClass>('all');
  const [missingAltFilter, setMissingAltFilter] = useState<'all' | 'yes' | 'no'>('all');
  const [minWordsInput, setMinWordsInput] = useState('');
  const [maxWordsInput, setMaxWordsInput] = useState('');
  const [minResponseMsInput, setMinResponseMsInput] = useState('');
  const [maxResponseMsInput, setMaxResponseMsInput] = useState('');

  const [debouncedInputs, setDebouncedInputs] = useState({
    query: '',
    minWords: '',
    maxWords: '',
    minResponseMs: '',
    maxResponseMs: '',
  });

  useEffect(() => {
    if (
      debouncedInputs.query === queryInput &&
      debouncedInputs.minWords === minWordsInput &&
      debouncedInputs.maxWords === maxWordsInput &&
      debouncedInputs.minResponseMs === minResponseMsInput &&
      debouncedInputs.maxResponseMs === maxResponseMsInput
    ) {
      return undefined;
    }
    const timer = window.setTimeout(() => {
      setDebouncedInputs({
        query: queryInput,
        minWords: minWordsInput,
        maxWords: maxWordsInput,
        minResponseMs: minResponseMsInput,
        maxResponseMs: maxResponseMsInput,
      });
      setPage(1);
    }, 200);
    return () => {
      window.clearTimeout(timer);
    };
  }, [
    queryInput,
    minWordsInput,
    maxWordsInput,
    minResponseMsInput,
    maxResponseMsInput,
    debouncedInputs,
  ]);

  const activeSort = sorting[0];
  const sortCol: AuditPagesSortColumn = (activeSort?.id as AuditPagesSortColumn | undefined) ?? 'url';
  const sortOrder: 'asc' | 'desc' = activeSort?.desc ? 'desc' : 'asc';

  const filterParams = useMemo<AuditPagesFilter>(
    () => ({
      page,
      pageSize: PAGE_SIZE,
      sort: sortCol,
      order: sortOrder,
      query: debouncedInputs.query.trim() || undefined,
      status: statusFilter,
      fetchClass: fetchClassFilter,
      missingAlt: missingAltFilter,
      minWords: parseOptionalNonNegInt(debouncedInputs.minWords),
      maxWords: parseOptionalNonNegInt(debouncedInputs.maxWords),
      minResponseMs: parseOptionalNonNegInt(debouncedInputs.minResponseMs),
      maxResponseMs: parseOptionalNonNegInt(debouncedInputs.maxResponseMs),
    }),
    [
      page,
      sortCol,
      sortOrder,
      debouncedInputs,
      statusFilter,
      fetchClassFilter,
      missingAltFilter,
    ],
  );

  const pagesQuery = useQuery({
    queryKey: ['audit-pages', projectId, auditId, filterParams],
    queryFn: () => fetchAuditPages(projectId, auditId, filterParams),
    retry: false,
  });

  const rows = pagesQuery.data?.rows ?? [];
  const totalCount = pagesQuery.data?.totalCount ?? 0;
  const totalPages = Math.max(1, Math.ceil(totalCount / PAGE_SIZE));

  const hasActiveFilters =
    queryInput.trim().length > 0 ||
    statusFilter !== 'all' ||
    fetchClassFilter !== 'all' ||
    missingAltFilter !== 'all' ||
    minWordsInput.trim().length > 0 ||
    maxWordsInput.trim().length > 0 ||
    minResponseMsInput.trim().length > 0 ||
    maxResponseMsInput.trim().length > 0;

  function resetFilters() {
    setQueryInput('');
    setStatusFilter('all');
    setFetchClassFilter('all');
    setMissingAltFilter('all');
    setMinWordsInput('');
    setMaxWordsInput('');
    setMinResponseMsInput('');
    setMaxResponseMsInput('');
    setDebouncedInputs({
      query: '',
      minWords: '',
      maxWords: '',
      minResponseMs: '',
      maxResponseMs: '',
    });
    setPage(1);
  }

  function handleSortClick(columnId: AuditPagesSortColumn) {
    setPage(1);
    setSorting((prev) => {
      const current = prev[0];
      if (current && current.id === columnId) {
        return [{ id: columnId, desc: !current.desc }];
      }
      return [{ id: columnId, desc: false }];
    });
  }

  const columns = useMemo<ColumnDef<AuditPageRow>[]>(() => {
    const sortHeader = (id: AuditPagesSortColumn, label: string) => {
      const isSorted = sortCol === id;
      return (
        <button
          type="button"
          onClick={() => handleSortClick(id)}
          className="inline-flex items-center gap-1 text-xs font-medium tracking-wider text-slate-600 uppercase hover:text-slate-900"
        >
          <span>{label}</span>
          {isSorted ? (
            sortOrder === 'desc' ? (
              <ArrowDown className="h-3 w-3" aria-hidden="true" />
            ) : (
              <ArrowUp className="h-3 w-3" aria-hidden="true" />
            )
          ) : (
            <ArrowUpDown className="h-3 w-3 text-slate-400" aria-hidden="true" />
          )}
        </button>
      );
    };

    return [
      {
        id: 'url',
        accessorKey: 'url',
        header: () => sortHeader('url', 'URL'),
        cell: ({ row }) => (
          <div className="max-w-xs truncate font-mono text-xs text-slate-900" title={row.original.url}>
            {row.original.url}
          </div>
        ),
      },
      {
        id: 'statusCode',
        accessorKey: 'statusCode',
        header: () => sortHeader('statusCode', 'Status'),
        cell: ({ row }) => (
          <div className="flex items-center gap-1.5 whitespace-nowrap">
            <span
              className={`inline-flex rounded-full px-2 py-0.5 font-mono text-[11px] font-semibold ring-1 ring-inset ${statusPillClass(row.original.statusCode, row.original.fetchClass)}`}
            >
              {row.original.statusCode ?? '-'}
            </span>
            {row.original.fetchClass !== 'ok' && (
              <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[11px] font-medium text-slate-700">
                {row.original.fetchClass}
              </span>
            )}
          </div>
        ),
      },
      {
        id: 'title',
        accessorKey: 'title',
        header: () => sortHeader('title', 'Title'),
        cell: ({ row }) =>
          row.original.missingTitle ? (
            <span className="inline-flex rounded-full bg-red-50 px-2 py-0.5 text-[11px] font-medium text-red-700 ring-1 ring-red-600/20 ring-inset">
              Missing title
            </span>
          ) : (
            <div
              className="max-w-xs truncate text-xs text-slate-700"
              title={row.original.title ?? ''}
            >
              {row.original.title ?? '-'}
            </div>
          ),
      },
      {
        id: 'h1Count',
        accessorKey: 'h1Count',
        header: () => sortHeader('h1Count', 'H1'),
        cell: ({ row }) => (
          <span className="font-mono text-xs text-slate-700">{row.original.h1Count}</span>
        ),
      },
      {
        id: 'wordCount',
        accessorKey: 'wordCount',
        header: () => sortHeader('wordCount', 'Words'),
        cell: ({ row }) => (
          <span className="font-mono text-xs text-slate-700">
            {row.original.wordCount.toLocaleString('en-US')}
          </span>
        ),
      },
      {
        id: 'images',
        accessorKey: 'imagesTotal',
        header: () => sortHeader('images', 'Images'),
        cell: ({ row }) => (
          <div className="flex items-center gap-1.5 font-mono text-xs text-slate-700 whitespace-nowrap">
            <span>{row.original.imagesTotal}</span>
            {row.original.imagesMissingAlt > 0 && (
              <span className="rounded bg-amber-50 px-1.5 py-0.5 text-[11px] font-medium text-amber-800">
                {row.original.imagesMissingAlt} no alt
              </span>
            )}
          </div>
        ),
      },
      {
        id: 'responseTimeMs',
        accessorKey: 'responseTimeMs',
        header: () => sortHeader('responseTimeMs', 'Response'),
        cell: ({ row }) => (
          <span className="font-mono text-xs text-slate-600 whitespace-nowrap">
            {row.original.responseTimeMs !== null
              ? `${row.original.responseTimeMs.toLocaleString('en-US')} ms`
              : '-'}
          </span>
        ),
      },
    ];
  }, [sortCol, sortOrder]);

  const table = useReactTable({
    data: rows,
    columns,
    state: { sorting },
    manualSorting: true,
    manualPagination: true,
    pageCount: totalPages,
    getCoreRowModel: getCoreRowModel(),
  });

  const startIndex = totalCount === 0 ? 0 : (page - 1) * PAGE_SIZE + 1;
  const endIndex = Math.min(totalCount, page * PAGE_SIZE);

  return (
    <div className="space-y-4">
      <div className="space-y-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
        <div className="grid gap-3 md:grid-cols-4">
          <div className="relative md:col-span-2">
            <label htmlFor="audit-pages-search" className="sr-only">
              Search pages
            </label>
            <Search
              className="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
              aria-hidden="true"
            />
            <input
              id="audit-pages-search"
              type="text"
              value={queryInput}
              onChange={(event) => setQueryInput(event.target.value)}
              placeholder="Search URL, title, or meta description..."
              className="block w-full rounded-lg border border-slate-300 py-1.5 pr-3 pl-8 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div>
            <label htmlFor="audit-pages-status" className="sr-only">
              HTTP Status
            </label>
            <select
              id="audit-pages-status"
              aria-label="HTTP Status"
              value={statusFilter}
              onChange={(event) => {
                setStatusFilter(
                  event.target.value as 'all' | 'ok' | 'redirect' | 'error' | 'missing',
                );
                setPage(1);
              }}
              className="block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              <option value="all">All statuses</option>
              <option value="ok">2xx OK</option>
              <option value="redirect">3xx Redirect</option>
              <option value="error">4xx / 5xx Error</option>
              <option value="missing">No HTTP status</option>
            </select>
          </div>

          <div>
            <label htmlFor="audit-pages-fetch-class" className="sr-only">
              Fetch Class
            </label>
            <select
              id="audit-pages-fetch-class"
              aria-label="Fetch Class"
              value={fetchClassFilter}
              onChange={(event) => {
                setFetchClassFilter(event.target.value as 'all' | FetchClass);
                setPage(1);
              }}
              className="block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              <option value="all">All fetch classes</option>
              <option value="ok">OK</option>
              <option value="blocked">Blocked</option>
              <option value="rate_limited">Rate limited</option>
              <option value="error">Error</option>
            </select>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="flex items-center gap-1.5">
            <label htmlFor="audit-pages-missing-alt" className="text-xs text-slate-600">
              Missing Alt
            </label>
            <select
              id="audit-pages-missing-alt"
              aria-label="Missing Alt"
              value={missingAltFilter}
              onChange={(event) => {
                setMissingAltFilter(event.target.value as 'all' | 'yes' | 'no');
                setPage(1);
              }}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              <option value="all">Any</option>
              <option value="yes">Yes</option>
              <option value="no">No</option>
            </select>
          </div>

          <input
            aria-label="Min words"
            type="number"
            min={0}
            value={minWordsInput}
            onChange={(event) => setMinWordsInput(event.target.value)}
            placeholder="Min words"
            className="w-24 rounded-lg border border-slate-300 px-2 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
          />
          <input
            aria-label="Max words"
            type="number"
            min={0}
            value={maxWordsInput}
            onChange={(event) => setMaxWordsInput(event.target.value)}
            placeholder="Max words"
            className="w-24 rounded-lg border border-slate-300 px-2 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
          />
          <input
            aria-label="Min response ms"
            type="number"
            min={0}
            value={minResponseMsInput}
            onChange={(event) => setMinResponseMsInput(event.target.value)}
            placeholder="Min ms"
            className="w-24 rounded-lg border border-slate-300 px-2 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
          />
          <input
            aria-label="Max response ms"
            type="number"
            min={0}
            value={maxResponseMsInput}
            onChange={(event) => setMaxResponseMsInput(event.target.value)}
            placeholder="Max ms"
            className="w-24 rounded-lg border border-slate-300 px-2 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
          />

          {hasActiveFilters && (
            <button
              type="button"
              onClick={resetFilters}
              className="ml-auto inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <RotateCcw className="h-3 w-3" aria-hidden="true" />
              <span>Reset</span>
            </button>
          )}
        </div>
      </div>

      {pagesQuery.isError && (
        <div
          role="alert"
          className="flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-700"
        >
          <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
          <span>
            {pagesQuery.error instanceof Error
              ? pagesQuery.error.message
              : 'Unable to load crawled pages.'}
          </span>
        </div>
      )}

      <div className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
            <thead className="bg-slate-50">
              {table.getHeaderGroups().map((headerGroup) => (
                <tr key={headerGroup.id}>
                  {headerGroup.headers.map((header) => (
                    <th key={header.id} className="px-4 py-3">
                      {header.isPlaceholder
                        ? null
                        : flexRender(header.column.columnDef.header, header.getContext())}
                    </th>
                  ))}
                </tr>
              ))}
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {pagesQuery.isLoading ? (
                <tr>
                  <td colSpan={columns.length} className="px-4 py-8 text-center text-xs text-slate-500">
                    <span className="inline-flex items-center gap-2">
                      <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
                      <span>Loading pages...</span>
                    </span>
                  </td>
                </tr>
              ) : table.getRowModel().rows.length === 0 ? (
                <tr>
                  <td colSpan={columns.length} className="px-4 py-8 text-center text-xs text-slate-500">
                    No crawled pages match the current filters.
                  </td>
                </tr>
              ) : (
                table.getRowModel().rows.map((row) => (
                  <tr
                    key={row.id}
                    onClick={() => onSelectPage(row.original.id)}
                    onKeyDown={(event) => {
                      if (event.key === 'Enter' || event.key === ' ') {
                        event.preventDefault();
                        onSelectPage(row.original.id);
                      }
                    }}
                    tabIndex={0}
                    className="cursor-pointer transition-colors hover:bg-slate-50 focus:bg-slate-50 focus:outline-none"
                  >
                    {row.getVisibleCells().map((cell) => (
                      <td key={cell.id} className="px-4 py-2.5">
                        {flexRender(cell.column.columnDef.cell, cell.getContext())}
                      </td>
                    ))}
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>

        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-slate-200 bg-slate-50 px-4 py-3 text-xs text-slate-600">
          <span>
            Showing {startIndex.toLocaleString('en-US')}-{endIndex.toLocaleString('en-US')} of{' '}
            {totalCount.toLocaleString('en-US')} pages
          </span>
          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={page <= 1}
              onClick={() => setPage((p) => Math.max(1, p - 1))}
              className="rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              Previous
            </button>
            <span className="font-mono">
              {page} / {totalPages}
            </span>
            <button
              type="button"
              disabled={page >= totalPages}
              onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
              className="rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              Next
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
