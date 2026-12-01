import { useMutation } from '@tanstack/react-query';
import {
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  Filter,
  Info,
  Loader2,
  RotateCcw,
} from 'lucide-react';
import { useMemo, useState } from 'react';
import {
  fetchBacklinksTopPages,
  type BacklinksScope,
  type BacklinksSortOrder,
  type TopPagesRequest,
  type TopPagesResponse,
  type TopPagesSortField,
} from '../../lib/api';
import {
  MAX_BACKLINKS_FILTER_CONDITIONS,
  countTopPagesFilterConditions,
  formatBacklinksApiError,
  formatBacklinksNumber,
  validateTopPagesFilterDraft,
  type TopPagesFilterDraft,
} from './backlinksValidation';

export interface TopPagesTabProps {
  projectId: string;
  target: string;
  scope: BacklinksScope;
  targetValid: boolean;
}

type PageSizeOption = 50 | 100 | 200;

interface LoadedQuery {
  target: string;
  displayTarget: string;
  scope: BacklinksScope;
}

const EMPTY_DRAFT: TopPagesFilterDraft = {
  include: '',
  exclude: '',
  minBacklinks: '',
  maxBacklinks: '',
  minReferringDomains: '',
  maxReferringDomains: '',
  minRank: '',
  maxRank: '',
};

export function TopPagesTab({ projectId, target, scope, targetValid }: TopPagesTabProps) {
  const [sortField, setSortField] = useState<TopPagesSortField>('backlinks');
  const [sortOrder, setSortOrder] = useState<BacklinksSortOrder>('desc');
  const [pageSize, setPageSize] = useState<PageSizeOption>(50);
  const [draft, setDraft] = useState<TopPagesFilterDraft>(EMPTY_DRAFT);
  const [result, setResult] = useState<TopPagesResponse | null>(null);
  const [loadedQuery, setLoadedQuery] = useState<LoadedQuery | null>(null);
  const [loadedRequest, setLoadedRequest] = useState<TopPagesRequest | null>(null);
  const [apiError, setApiError] = useState<{ code: string; message: string } | null>(null);

  const draftValidation = useMemo(() => validateTopPagesFilterDraft(draft), [draft]);
  const filtersPayload = draftValidation.filters;
  const filterErrors = draftValidation.errors;
  const hasFilterErrors = !draftValidation.valid;

  const conditionCount = useMemo(
    () => countTopPagesFilterConditions(scope, filtersPayload),
    [scope, filtersPayload],
  );
  const overBudget = conditionCount > MAX_BACKLINKS_FILTER_CONDITIONS;
  const isStale =
    loadedQuery !== null &&
    (target.trim() !== loadedQuery.target || scope !== loadedQuery.scope);

  const pagesMutation = useMutation({
    mutationFn: (req: TopPagesRequest) => fetchBacklinksTopPages(projectId, req),
    onSuccess: (data, req) => {
      setResult(data);
      setLoadedRequest(req);
      setLoadedQuery({
        target: req.target,
        displayTarget: data.display_target || req.target,
        scope: data.scope,
      });
      setApiError(null);
    },
    onError: (err) => {
      setApiError(formatBacklinksApiError(err));
    },
  });

  function buildRequest(page: number): TopPagesRequest {
    const req: TopPagesRequest = {
      target: target.trim(),
      scope,
      page,
      page_size: pageSize,
      sort_field: sortField,
      sort_order: sortOrder,
    };
    if (Object.keys(filtersPayload).length > 0) {
      req.filters = filtersPayload;
    }
    return req;
  }

  function handleApply() {
    if (!targetValid || overBudget || hasFilterErrors || pagesMutation.isPending) {
      return;
    }
    const req = buildRequest(1);
    setApiError(null);
    pagesMutation.mutate(req);
  }

  function handlePageChange(nextPage: number) {
    if (nextPage < 1 || pagesMutation.isPending || !loadedRequest) {
      return;
    }
    const req: TopPagesRequest = { ...loadedRequest, page: nextPage };
    setApiError(null);
    pagesMutation.mutate(req);
  }

  function handleReset() {
    setDraft(EMPTY_DRAFT);
    setSortField('backlinks');
    setSortOrder('desc');
    setPageSize(50);
  }

  const rows = result?.rows ?? [];
  const totalPages =
    result && result.total_count !== null
      ? Math.max(1, Math.ceil(result.total_count / result.page_size))
      : null;

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-slate-900">Top Linked Pages Filters</h3>
            <p className="text-xs text-slate-500">
              {scope === 'subfolder'
                ? 'Subfolder prefix consumes 4 of 8 DataForSEO filter condition slots.'
                : 'Filter top linked pages by URL substring, backlink count, referring domains, or rank.'}
            </p>
          </div>
          <span
            data-testid="top-pages-condition-counter"
            className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 font-mono text-xs font-medium ${
              overBudget
                ? 'border-red-300 bg-red-50 text-red-700'
                : 'border-slate-200 bg-slate-50 text-slate-700'
            }`}
          >
            <Filter className="h-3 w-3" aria-hidden="true" />
            <span>
              {conditionCount} / {MAX_BACKLINKS_FILTER_CONDITIONS} conditions
            </span>
          </span>
        </div>

        <div className="mt-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <div>
            <label htmlFor="tp-include" className="block text-xs font-medium text-slate-600">
              Include URLs
            </label>
            <input
              id="tp-include"
              type="text"
              value={draft.include}
              onChange={(e) => setDraft((prev) => ({ ...prev, include: e.target.value }))}
              placeholder="comma-separated substrings"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div>
            <label htmlFor="tp-exclude" className="block text-xs font-medium text-slate-600">
              Exclude URLs
            </label>
            <input
              id="tp-exclude"
              type="text"
              value={draft.exclude}
              onChange={(e) => setDraft((prev) => ({ ...prev, exclude: e.target.value }))}
              placeholder="comma-separated substrings"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="tp-min-bl" className="block text-xs font-medium text-slate-600">
                Min Backlinks
              </label>
              <input
                id="tp-min-bl"
                type="number"
                min={0}
                value={draft.minBacklinks}
                onChange={(e) => setDraft((prev) => ({ ...prev, minBacklinks: e.target.value }))}
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="tp-max-bl" className="block text-xs font-medium text-slate-600">
                Max Backlinks
              </label>
              <input
                id="tp-max-bl"
                type="number"
                min={0}
                value={draft.maxBacklinks}
                onChange={(e) => setDraft((prev) => ({ ...prev, maxBacklinks: e.target.value }))}
                placeholder="Any"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="tp-min-rd" className="block text-xs font-medium text-slate-600">
                Min Domains
              </label>
              <input
                id="tp-min-rd"
                type="number"
                min={0}
                value={draft.minReferringDomains}
                onChange={(e) =>
                  setDraft((prev) => ({ ...prev, minReferringDomains: e.target.value }))
                }
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="tp-max-rd" className="block text-xs font-medium text-slate-600">
                Max Domains
              </label>
              <input
                id="tp-max-rd"
                type="number"
                min={0}
                value={draft.maxReferringDomains}
                onChange={(e) =>
                  setDraft((prev) => ({ ...prev, maxReferringDomains: e.target.value }))
                }
                placeholder="Any"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="tp-min-rank" className="block text-xs font-medium text-slate-600">
                Min Rank
              </label>
              <input
                id="tp-min-rank"
                type="number"
                min={0}
                max={100}
                value={draft.minRank}
                onChange={(e) => setDraft((prev) => ({ ...prev, minRank: e.target.value }))}
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="tp-max-rank" className="block text-xs font-medium text-slate-600">
                Max Rank
              </label>
              <input
                id="tp-max-rank"
                type="number"
                min={0}
                max={100}
                value={draft.maxRank}
                onChange={(e) => setDraft((prev) => ({ ...prev, maxRank: e.target.value }))}
                placeholder="100"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>
        </div>

        <div className="mt-4 flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor="tp-sort" className="text-xs font-medium text-slate-500">
              Sort
            </label>
            <select
              id="tp-sort"
              aria-label="Sort top pages by"
              value={sortField}
              onChange={(e) => setSortField(e.target.value as TopPagesSortField)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="backlinks">Backlinks</option>
              <option value="referring_domains">Referring Domains</option>
              <option value="rank">Rank</option>
              <option value="broken_backlinks">Broken Backlinks</option>
            </select>
            <select
              aria-label="Top pages sort order"
              value={sortOrder}
              onChange={(e) => setSortOrder(e.target.value as BacklinksSortOrder)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="desc">Desc</option>
              <option value="asc">Asc</option>
            </select>
            <select
              aria-label="Top pages rows per page"
              value={pageSize}
              onChange={(e) => setPageSize(Number(e.target.value) as PageSizeOption)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value={50}>50 / page</option>
              <option value={100}>100 / page</option>
              <option value={200}>200 / page</option>
            </select>
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={handleReset}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <RotateCcw className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Reset</span>
            </button>
            <button
              type="button"
              data-testid="top-pages-apply-btn"
              disabled={!targetValid || overBudget || hasFilterErrors || pagesMutation.isPending}
              onClick={handleApply}
              className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {pagesMutation.isPending && (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              )}
              <span>{pagesMutation.isPending ? 'Loading...' : 'Apply'}</span>
            </button>
          </div>
        </div>

        {hasFilterErrors && (
          <div
            role="alert"
            data-testid="top-pages-filter-validation-error"
            className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{filterErrors.join(' ')}</span>
          </div>
        )}

        {overBudget && (
          <div
            role="alert"
            data-testid="top-pages-budget-error"
            className="mt-3 flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>
              Filter budget exceeded ({conditionCount} / {MAX_BACKLINKS_FILTER_CONDITIONS}{' '}
              conditions). Remove {conditionCount - MAX_BACKLINKS_FILTER_CONDITIONS} condition(s) to
              apply.
            </span>
          </div>
        )}
      </section>

      {apiError && (
        <div
          role="alert"
          data-testid="top-pages-error"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <div>
            <span className="font-mono font-semibold">{apiError.code}</span>:{' '}
            <span>{apiError.message}</span>
          </div>
        </div>
      )}

      <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-5 py-3.5">
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="text-sm font-semibold text-slate-900">Top Pages</h3>
            {result && loadedQuery && (
              <span
                data-testid="top-pages-result-target"
                className="text-xs text-slate-600"
              >
                Showing results for{' '}
                <span className="font-mono font-medium text-slate-900">
                  {loadedQuery.displayTarget}
                </span>{' '}
                (<span className="font-mono">{loadedQuery.scope}</span>)
              </span>
            )}
            {result && (
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] font-medium text-slate-600">
                {result.total_count !== null
                  ? `${formatBacklinksNumber(result.total_count)} total`
                  : `${rows.length} rows`}
              </span>
            )}
            {result?.cache_hit && (
              <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                Cached
              </span>
            )}
          </div>
          {result && (
            <span className="font-mono text-xs text-slate-500">
              Page {result.page}
              {totalPages !== null ? ` of ${totalPages}` : ''}
            </span>
          )}
        </div>

        {isStale && (
          <div
            role="status"
            data-testid="top-pages-stale-notice"
            className="flex items-center gap-2 border-b border-amber-200 bg-amber-50/70 px-5 py-2 text-xs text-amber-900"
          >
            <Info className="h-3.5 w-3.5 shrink-0 text-amber-600" aria-hidden="true" />
            <span>Target or scope changed above - click Apply to refresh this table.</span>
          </div>
        )}

        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50">
              <tr>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Page
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Rank
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Backlinks
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Referring Domains
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Broken Backlinks
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {!result ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-slate-500">
                    Click <span className="font-semibold">Apply</span> to load top linked pages on
                    demand.
                  </td>
                </tr>
              ) : rows.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-slate-500">
                    No linked pages matched the active scope and filters.
                  </td>
                </tr>
              ) : (
                rows.map((row) => (
                  <tr key={row.url} className="hover:bg-slate-50/70">
                    <td className="max-w-md px-4 py-3 font-mono text-slate-900">
                      <div className="truncate" title={row.url}>
                        {row.url}
                      </div>
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">{row.rank ?? '-'}</td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatBacklinksNumber(row.backlinks)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatBacklinksNumber(row.referring_domains)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-700">
                      {formatBacklinksNumber(row.broken_backlinks)}
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>

        {result && (result.page > 1 || result.has_more) && (
          <div className="flex items-center justify-between border-t border-slate-200 px-5 py-3">
            <button
              type="button"
              disabled={result.page <= 1 || pagesMutation.isPending}
              onClick={() => handlePageChange(result.page - 1)}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
            >
              <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Previous</span>
            </button>
            <span className="font-mono text-xs text-slate-500">Page {result.page}</span>
            <button
              type="button"
              disabled={!result.has_more || pagesMutation.isPending}
              onClick={() => handlePageChange(result.page + 1)}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
            >
              <span>Next</span>
              <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
            </button>
          </div>
        )}
      </section>
    </div>
  );
}
