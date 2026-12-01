import { useMutation } from '@tanstack/react-query';
import {
  AlertCircle,
  ArrowUpDown,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Filter,
  Info,
  Loader2,
  RotateCcw,
} from 'lucide-react';
import { useMemo, useState } from 'react';
import {
  fetchDomainRelevantPages,
  type DomainRelevantPagesRequest,
  type DomainScope,
  type DomainSortOrder,
  type RelevantPagesPage,
  type RelevantPagesSortMode,
} from '../../lib/api';
import {
  MAX_DOMAIN_FILTER_CONDITIONS,
  countRelevantPagesConditions,
  formatDomainApiError,
  formatDomainNumber,
  relevantPagesScopeSlots,
  validateRelevantPagesFilterDraft,
  type RelevantPagesFilterDraft,
} from './domainValidation';

export interface TopPagesTabProps {
  projectId: string;
  target: string;
  scope: DomainScope;
  locationCode: number;
  languageCode: string;
  targetValid: boolean;
}

type PageSizeOption = 50 | 100 | 200;

interface LoadedQuery {
  target: string;
  displayTarget: string;
  scope: DomainScope;
  locationCode: number;
  languageCode: string;
}

const EMPTY_DRAFT: RelevantPagesFilterDraft = {
  search: '',
  include: '',
  exclude: '',
  minTraffic: '',
  maxTraffic: '',
  minVol: '',
  maxVol: '',
};

export function TopPagesTab({
  projectId,
  target,
  scope,
  locationCode,
  languageCode,
  targetValid,
}: TopPagesTabProps) {
  const [filtersOpen, setFiltersOpen] = useState(false);
  const [draft, setDraft] = useState<RelevantPagesFilterDraft>(EMPTY_DRAFT);
  const [sortMode, setSortMode] = useState<RelevantPagesSortMode>('traffic');
  const [sortOrder, setSortOrder] = useState<DomainSortOrder>('desc');
  const [pageSize, setPageSize] = useState<PageSizeOption>(50);

  const [result, setResult] = useState<RelevantPagesPage | null>(null);
  const [loadedQuery, setLoadedQuery] = useState<LoadedQuery | null>(null);
  const [loadedRequest, setLoadedRequest] = useState<DomainRelevantPagesRequest | null>(null);
  const [apiError, setApiError] = useState<{ code: string; message: string } | null>(null);

  const draftValidation = useMemo(() => validateRelevantPagesFilterDraft(draft), [draft]);
  const filtersPayload = draftValidation.filters;
  const searchPayload = draftValidation.search;
  const filterErrors = draftValidation.errors;
  const hasFilterErrors = !draftValidation.valid;

  const conditionCount = useMemo(
    () => countRelevantPagesConditions(scope, filtersPayload, searchPayload),
    [scope, filtersPayload, searchPayload],
  );
  const overBudget = conditionCount > MAX_DOMAIN_FILTER_CONDITIONS;
  const scopeSlots = relevantPagesScopeSlots(scope);

  const isStale =
    loadedQuery !== null &&
    (target.trim() !== loadedQuery.target ||
      scope !== loadedQuery.scope ||
      locationCode !== loadedQuery.locationCode ||
      languageCode !== loadedQuery.languageCode);

  const pagesMutation = useMutation({
    mutationFn: (req: DomainRelevantPagesRequest) => fetchDomainRelevantPages(projectId, req),
    onSuccess: (data, req) => {
      setResult(data);
      setLoadedRequest(req);
      setLoadedQuery({
        target: req.domain,
        displayTarget: data.display_target || req.domain,
        scope: data.scope,
        locationCode: req.location_code ?? locationCode,
        languageCode: req.language_code ?? languageCode,
      });
      setApiError(null);
    },
    onError: (err) => {
      setApiError(formatDomainApiError(err));
    },
  });

  function buildRequest(
    page: number,
    overrides?: { sortMode?: RelevantPagesSortMode; sortOrder?: DomainSortOrder },
  ): DomainRelevantPagesRequest {
    const req: DomainRelevantPagesRequest = {
      domain: target.trim(),
      scope,
      location_code: locationCode,
      language_code: languageCode,
      page,
      page_size: pageSize,
      sort_mode: overrides?.sortMode ?? sortMode,
      sort_order: overrides?.sortOrder ?? sortOrder,
    };
    if (Object.keys(filtersPayload).length > 0) {
      req.filters = filtersPayload;
    }
    if (searchPayload.length > 0) {
      req.search = searchPayload;
    }
    return req;
  }

  function handleApply() {
    if (!targetValid || overBudget || hasFilterErrors || pagesMutation.isPending) {
      return;
    }
    setApiError(null);
    pagesMutation.mutate(buildRequest(1));
  }

  function handleColumnSort(nextMode: RelevantPagesSortMode) {
    const nextOrder: DomainSortOrder =
      sortMode === nextMode ? (sortOrder === 'desc' ? 'asc' : 'desc') : 'desc';
    setSortMode(nextMode);
    setSortOrder(nextOrder);
    if (loadedRequest && targetValid && !overBudget && !hasFilterErrors && !pagesMutation.isPending) {
      setApiError(null);
      pagesMutation.mutate(buildRequest(1, { sortMode: nextMode, sortOrder: nextOrder }));
    }
  }

  function handlePageChange(nextPage: number) {
    if (nextPage < 1 || pagesMutation.isPending || !loadedRequest) {
      return;
    }
    setApiError(null);
    pagesMutation.mutate({ ...loadedRequest, page: nextPage });
  }

  function handleReset() {
    setDraft(EMPTY_DRAFT);
    setSortMode('traffic');
    setSortOrder('desc');
    setPageSize(50);
  }

  const rows = result?.pages ?? [];
  const totalPages =
    result && result.total_count !== null
      ? Math.max(1, Math.ceil(result.total_count / result.page_size))
      : null;

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-slate-900">Top Organic Pages Filters</h3>
            <p className="text-xs text-slate-500">
              Scope ({scope}) uses {scopeSlots} of {MAX_DOMAIN_FILTER_CONDITIONS} filter slots;
              search uses 1 slot.
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span
              data-testid="tp-condition-counter"
              className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 font-mono text-xs font-medium ${
                overBudget
                  ? 'border-red-300 bg-red-50 text-red-700'
                  : 'border-slate-200 bg-slate-50 text-slate-700'
              }`}
            >
              <Filter className="h-3 w-3" aria-hidden="true" />
              <span>
                {conditionCount} / {MAX_DOMAIN_FILTER_CONDITIONS} filter conditions
              </span>
            </span>

            <button
              type="button"
              data-testid="tp-filters-toggle"
              aria-expanded={filtersOpen}
              onClick={() => setFiltersOpen((prev) => !prev)}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <span>Filters</span>
              {filtersOpen ? (
                <ChevronUp className="h-3.5 w-3.5" aria-hidden="true" />
              ) : (
                <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
              )}
            </button>
          </div>
        </div>

        {filtersOpen && (
          <div className="mt-4 grid gap-3 border-t border-slate-100 pt-4 sm:grid-cols-2 lg:grid-cols-5">
            <div>
              <label htmlFor="tp-search" className="block text-xs font-medium text-slate-600">
                Search Page URL (1 slot)
              </label>
              <input
                id="tp-search"
                type="text"
                value={draft.search}
                onChange={(e) => setDraft((prev) => ({ ...prev, search: e.target.value }))}
                placeholder="Substring in page URL"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div>
              <label htmlFor="tp-include" className="block text-xs font-medium text-slate-600">
                Include Page URLs
              </label>
              <input
                id="tp-include"
                type="text"
                value={draft.include}
                onChange={(e) => setDraft((prev) => ({ ...prev, include: e.target.value }))}
                placeholder="blog, docs+api"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div>
              <label htmlFor="tp-exclude" className="block text-xs font-medium text-slate-600">
                Exclude Page URLs
              </label>
              <input
                id="tp-exclude"
                type="text"
                value={draft.exclude}
                onChange={(e) => setDraft((prev) => ({ ...prev, exclude: e.target.value }))}
                placeholder="tag, author"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div className="grid grid-cols-2 gap-2">
              <div>
                <label
                  htmlFor="tp-min-traffic"
                  className="block text-xs font-medium text-slate-600"
                >
                  Min Traffic
                </label>
                <input
                  id="tp-min-traffic"
                  type="number"
                  min={0}
                  step="any"
                  value={draft.minTraffic}
                  onChange={(e) => setDraft((prev) => ({ ...prev, minTraffic: e.target.value }))}
                  placeholder="0"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>
              <div>
                <label
                  htmlFor="tp-max-traffic"
                  className="block text-xs font-medium text-slate-600"
                >
                  Max Traffic
                </label>
                <input
                  id="tp-max-traffic"
                  type="number"
                  min={0}
                  step="any"
                  value={draft.maxTraffic}
                  onChange={(e) => setDraft((prev) => ({ ...prev, maxTraffic: e.target.value }))}
                  placeholder="Any"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>
            </div>

            <div className="grid grid-cols-2 gap-2">
              <div>
                <label htmlFor="tp-min-vol" className="block text-xs font-medium text-slate-600">
                  Min Vol (Keywords)
                </label>
                <input
                  id="tp-min-vol"
                  type="number"
                  min={0}
                  value={draft.minVol}
                  onChange={(e) => setDraft((prev) => ({ ...prev, minVol: e.target.value }))}
                  placeholder="0"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>
              <div>
                <label htmlFor="tp-max-vol" className="block text-xs font-medium text-slate-600">
                  Max Vol (Keywords)
                </label>
                <input
                  id="tp-max-vol"
                  type="number"
                  min={0}
                  value={draft.maxVol}
                  onChange={(e) => setDraft((prev) => ({ ...prev, maxVol: e.target.value }))}
                  placeholder="Any"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>
            </div>
          </div>
        )}

        <div className="mt-4 flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor="tp-sort" className="text-xs font-medium text-slate-500">
              Sort
            </label>
            <select
              id="tp-sort"
              aria-label="Sort top pages by"
              value={sortMode}
              onChange={(e) => setSortMode(e.target.value as RelevantPagesSortMode)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="traffic">Est. Traffic</option>
              <option value="keywords">Keywords</option>
            </select>
            <select
              aria-label="Top pages sort order"
              value={sortOrder}
              onChange={(e) => setSortOrder(e.target.value as DomainSortOrder)}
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
              data-testid="tp-apply-btn"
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
            data-testid="tp-filter-validation-error"
            className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{filterErrors.join(' ')}</span>
          </div>
        )}

        {overBudget && (
          <div
            role="alert"
            data-testid="tp-budget-error"
            className="mt-3 flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>
              Filter limit exceeded ({conditionCount} / {MAX_DOMAIN_FILTER_CONDITIONS} filter
              conditions). Remove {conditionCount - MAX_DOMAIN_FILTER_CONDITIONS} condition(s) to
              apply.
            </span>
          </div>
        )}
      </section>

      {apiError && (
        <div
          role="alert"
          data-testid="tp-api-error"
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
              <span className="text-xs text-slate-600">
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
                  ? `${formatDomainNumber(result.total_count)} total`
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
            data-testid="tp-stale-notice"
            className="flex items-center gap-2 border-b border-amber-200 bg-amber-50/70 px-5 py-2 text-xs text-amber-900"
          >
            <Info className="h-3.5 w-3.5 shrink-0 text-amber-600" aria-hidden="true" />
            <span>Target, scope, or market changed above - click Apply to refresh this table.</span>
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
                  Relative Path
                </th>
                <th
                  aria-sort={
                    sortMode === 'traffic'
                      ? sortOrder === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleColumnSort('traffic')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Est. Traffic</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortMode === 'keywords'
                      ? sortOrder === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleColumnSort('keywords')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Keywords</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {!result ? (
                <tr>
                  <td colSpan={4} className="px-4 py-8 text-center text-slate-500">
                    Click <span className="font-semibold">Apply</span> to load top organic pages on
                    demand.
                  </td>
                </tr>
              ) : rows.length === 0 ? (
                <tr>
                  <td colSpan={4} className="px-4 py-8 text-center text-slate-500">
                    No organic pages matched the active scope and filters.
                  </td>
                </tr>
              ) : (
                rows.map((row) => (
                  <tr key={row.page} className="hover:bg-slate-50/70">
                    <td className="max-w-md px-4 py-3 font-mono text-slate-900">
                      <div className="truncate" title={row.page}>
                        {row.page}
                      </div>
                    </td>
                    <td className="max-w-xs px-4 py-3 font-mono text-slate-700">
                      <div className="truncate" title={row.relative_path}>
                        {row.relative_path || '/'}
                      </div>
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainNumber(row.organic_traffic)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainNumber(row.keywords)}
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
