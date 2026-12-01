import { useMutation } from '@tanstack/react-query';
import {
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  Download,
  Filter,
  Info,
  Loader2,
  RotateCcw,
  ShieldCheck,
} from 'lucide-react';
import { useMemo, useState } from 'react';
import {
  fetchBacklinksList,
  type BacklinkRow,
  type BacklinksListRequest,
  type BacklinksListResponse,
  type BacklinksListSortField,
  type BacklinksMode,
  type BacklinksScope,
  type BacklinksSortOrder,
  type BacklinksStatus,
} from '../../lib/api';
import {
  DEFAULT_BACKLINKS_SPAM_THRESHOLD,
  MAX_BACKLINKS_FILTER_CONDITIONS,
  countBacklinksFilterConditions,
  formatBacklinksApiError,
  formatBacklinksDate,
  formatBacklinksNumber,
  serializeBacklinksCSV,
  validateBacklinksFilterDraft,
  type BacklinksFilterDraft,
} from './backlinksValidation';

export interface BacklinksTabProps {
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

const EMPTY_DRAFT: BacklinksFilterDraft = {
  include: '',
  exclude: '',
  minDomainRank: '',
  maxDomainRank: '',
  minLinkAuthority: '',
  maxLinkAuthority: '',
  minSpamScore: '',
  maxSpamScore: '',
  linkType: '',
  hideLost: false,
  hideBroken: false,
  domainFrom: '',
};

function triggerCSVDownload(filename: string, csvContent: string): void {
  if (typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
    return;
  }
  const blob = new Blob([csvContent], { type: 'text/csv;charset=utf-8;' });
  const objectUrl = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = objectUrl;
  link.download = filename;
  link.style.display = 'none';
  document.body.appendChild(link);
  link.click();
  document.body.removeChild(link);
  URL.revokeObjectURL(objectUrl);
}

function spamBadgeClass(score: number): string {
  if (score >= DEFAULT_BACKLINKS_SPAM_THRESHOLD) {
    return 'bg-red-50 text-red-700 ring-red-600/20';
  }
  if (score >= 20) {
    return 'bg-amber-50 text-amber-800 ring-amber-600/20';
  }
  return 'bg-slate-100 text-slate-700 ring-slate-500/20';
}

export function BacklinksTab({ projectId, target, scope, targetValid }: BacklinksTabProps) {
  const [mode, setMode] = useState<BacklinksMode>('one_per_domain');
  const [status, setStatus] = useState<BacklinksStatus>('live');
  const [hideSpam, setHideSpam] = useState<boolean>(true);
  const [sortField, setSortField] = useState<BacklinksListSortField>('first_seen');
  const [sortOrder, setSortOrder] = useState<BacklinksSortOrder>('desc');
  const [pageSize, setPageSize] = useState<PageSizeOption>(50);
  const [draft, setDraft] = useState<BacklinksFilterDraft>(EMPTY_DRAFT);
  const [result, setResult] = useState<BacklinksListResponse | null>(null);
  const [loadedQuery, setLoadedQuery] = useState<LoadedQuery | null>(null);
  const [loadedRequest, setLoadedRequest] = useState<BacklinksListRequest | null>(null);
  const [apiError, setApiError] = useState<{ code: string; message: string } | null>(null);

  const draftValidation = useMemo(() => validateBacklinksFilterDraft(draft), [draft]);
  const filtersPayload = draftValidation.filters;
  const filterErrors = draftValidation.errors;
  const hasFilterErrors = !draftValidation.valid;

  const conditionCount = useMemo(
    () => countBacklinksFilterConditions(scope, hideSpam, filtersPayload),
    [scope, hideSpam, filtersPayload],
  );
  const overBudget = conditionCount > MAX_BACKLINKS_FILTER_CONDITIONS;
  const isStale =
    loadedQuery !== null &&
    (target.trim() !== loadedQuery.target || scope !== loadedQuery.scope);

  const listMutation = useMutation({
    mutationFn: (req: BacklinksListRequest) => fetchBacklinksList(projectId, req),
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

  function buildRequest(page: number): BacklinksListRequest {
    const req: BacklinksListRequest = {
      target: target.trim(),
      scope,
      page,
      page_size: pageSize,
      sort_field: sortField,
      sort_order: sortOrder,
      mode,
      status,
      hide_spam: hideSpam,
    };
    if (Object.keys(filtersPayload).length > 0) {
      req.filters = filtersPayload;
    }
    return req;
  }

  function handleApply() {
    if (!targetValid || overBudget || hasFilterErrors || listMutation.isPending) {
      return;
    }
    const req = buildRequest(1);
    setApiError(null);
    listMutation.mutate(req);
  }

  function handlePageChange(nextPage: number) {
    if (nextPage < 1 || listMutation.isPending || !loadedRequest) {
      return;
    }
    const req: BacklinksListRequest = { ...loadedRequest, page: nextPage };
    setApiError(null);
    listMutation.mutate(req);
  }

  function handleResetFilters() {
    setDraft(EMPTY_DRAFT);
    setHideSpam(true);
    setMode('one_per_domain');
    setStatus('live');
    setSortField('first_seen');
    setSortOrder('desc');
    setPageSize(50);
  }

  function handleExportCSV() {
    const rows: readonly BacklinkRow[] = result?.rows ?? [];
    if (rows.length === 0) {
      return;
    }
    const safeSlug = (result?.display_target || target || 'backlinks')
      .replace(/[^a-zA-Z0-9._-]+/g, '-')
      .replace(/^-+|-+$/g, '');
    const csv = serializeBacklinksCSV(rows);
    triggerCSVDownload(`backlinks-${safeSlug || 'export'}.csv`, csv);
  }

  const rows = result?.rows ?? [];
  const totalPages =
    result && result.total_count !== null
      ? Math.max(1, Math.ceil(result.total_count / result.page_size))
      : null;

  return (
    <div className="space-y-4">
      {/* Toolbar & Filters */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-3">
            <div
              role="group"
              aria-label="Backlinks grouping mode"
              className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
            >
              <button
                type="button"
                aria-pressed={mode === 'one_per_domain'}
                onClick={() => setMode('one_per_domain')}
                className={`rounded-md px-3 py-1.5 text-xs font-medium transition-colors ${
                  mode === 'one_per_domain'
                    ? 'bg-slate-900 text-white shadow-xs'
                    : 'text-slate-600 hover:text-slate-900'
                }`}
              >
                One per domain
              </button>
              <button
                type="button"
                aria-pressed={mode === 'as_is'}
                onClick={() => setMode('as_is')}
                className={`rounded-md px-3 py-1.5 text-xs font-medium transition-colors ${
                  mode === 'as_is'
                    ? 'bg-slate-900 text-white shadow-xs'
                    : 'text-slate-600 hover:text-slate-900'
                }`}
              >
                All links
              </button>
            </div>

            <button
              type="button"
              role="switch"
              aria-checked={hideSpam}
              onClick={() => setHideSpam((prev) => !prev)}
              className={`inline-flex items-center gap-2 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors ${
                hideSpam
                  ? 'border-emerald-200 bg-emerald-50 text-emerald-800'
                  : 'border-slate-300 bg-white text-slate-700 hover:bg-slate-50'
              }`}
            >
              <ShieldCheck className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Hide Spam (&lt;= {DEFAULT_BACKLINKS_SPAM_THRESHOLD})</span>
              <span
                className={`inline-block h-2 w-2 rounded-full ${
                  hideSpam ? 'bg-emerald-600' : 'bg-slate-300'
                }`}
                aria-hidden="true"
              />
            </button>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <span
              data-testid="backlinks-condition-counter"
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

            <button
              type="button"
              data-testid="backlinks-export-csv-btn"
              disabled={rows.length === 0}
              onClick={handleExportCSV}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
            >
              <Download className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Export CSV</span>
            </button>
          </div>
        </div>

        <p className="mt-2 text-xs text-slate-500">
          Server-side filter slots:{' '}
          {scope === 'subfolder' ? 'Subfolder prefix uses 4 slots; ' : ''}
          {hideSpam ? 'Hide Spam uses 2 slots; ' : 'Hide Spam disabled (0 slots); '}
          DataForSEO allows at most {MAX_BACKLINKS_FILTER_CONDITIONS} leaf filter conditions per
          query.
        </p>

        {/* Filter Inputs Grid */}
        <div className="mt-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <div>
            <label
              htmlFor="bl-include"
              className="block text-xs font-medium text-slate-600"
            >
              Include Source URLs
            </label>
            <input
              id="bl-include"
              type="text"
              value={draft.include}
              onChange={(e) => setDraft((prev) => ({ ...prev, include: e.target.value }))}
              placeholder="comma-separated (e.g. docs, blog)"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div>
            <label
              htmlFor="bl-exclude"
              className="block text-xs font-medium text-slate-600"
            >
              Exclude Source URLs
            </label>
            <input
              id="bl-exclude"
              type="text"
              value={draft.exclude}
              onChange={(e) => setDraft((prev) => ({ ...prev, exclude: e.target.value }))}
              placeholder="comma-separated substrings"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div>
            <label
              htmlFor="bl-domain-from"
              className="block text-xs font-medium text-slate-600"
            >
              Referring Domain
            </label>
            <input
              id="bl-domain-from"
              type="text"
              value={draft.domainFrom}
              onChange={(e) => setDraft((prev) => ({ ...prev, domainFrom: e.target.value }))}
              placeholder="partner.example.org"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div>
            <label
              htmlFor="bl-link-type"
              className="block text-xs font-medium text-slate-600"
            >
              Link Type
            </label>
            <select
              id="bl-link-type"
              aria-label="Link Type"
              value={draft.linkType}
              onChange={(e) =>
                setDraft((prev) => ({
                  ...prev,
                  linkType: e.target.value as '' | 'dofollow' | 'nofollow',
                }))
              }
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              <option value="">All link types</option>
              <option value="dofollow">Dofollow</option>
              <option value="nofollow">Nofollow</option>
            </select>
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="bl-min-dr" className="block text-xs font-medium text-slate-600">
                Min DR
              </label>
              <input
                id="bl-min-dr"
                type="number"
                min={0}
                max={100}
                value={draft.minDomainRank}
                onChange={(e) => setDraft((prev) => ({ ...prev, minDomainRank: e.target.value }))}
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="bl-max-dr" className="block text-xs font-medium text-slate-600">
                Max DR
              </label>
              <input
                id="bl-max-dr"
                type="number"
                min={0}
                max={100}
                value={draft.maxDomainRank}
                onChange={(e) => setDraft((prev) => ({ ...prev, maxDomainRank: e.target.value }))}
                placeholder="100"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="bl-min-rank" className="block text-xs font-medium text-slate-600">
                Min Rank
              </label>
              <input
                id="bl-min-rank"
                type="number"
                min={0}
                max={100}
                value={draft.minLinkAuthority}
                onChange={(e) =>
                  setDraft((prev) => ({ ...prev, minLinkAuthority: e.target.value }))
                }
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="bl-max-rank" className="block text-xs font-medium text-slate-600">
                Max Rank
              </label>
              <input
                id="bl-max-rank"
                type="number"
                min={0}
                max={100}
                value={draft.maxLinkAuthority}
                onChange={(e) =>
                  setDraft((prev) => ({ ...prev, maxLinkAuthority: e.target.value }))
                }
                placeholder="100"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="bl-min-spam" className="block text-xs font-medium text-slate-600">
                Min Spam
              </label>
              <input
                id="bl-min-spam"
                type="number"
                min={0}
                max={100}
                value={draft.minSpamScore}
                onChange={(e) => setDraft((prev) => ({ ...prev, minSpamScore: e.target.value }))}
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="bl-max-spam" className="block text-xs font-medium text-slate-600">
                Max Spam
              </label>
              <input
                id="bl-max-spam"
                type="number"
                min={0}
                max={100}
                value={draft.maxSpamScore}
                onChange={(e) => setDraft((prev) => ({ ...prev, maxSpamScore: e.target.value }))}
                placeholder="100"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="bl-status" className="block text-xs font-medium text-slate-600">
                Link Status
              </label>
              <select
                id="bl-status"
                aria-label="Link Status"
                value={status}
                onChange={(e) => setStatus(e.target.value as BacklinksStatus)}
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              >
                <option value="live">Live</option>
                <option value="lost">Lost</option>
                <option value="all">All</option>
              </select>
            </div>
            <div>
              <label htmlFor="bl-page-size" className="block text-xs font-medium text-slate-600">
                Rows / Page
              </label>
              <select
                id="bl-page-size"
                aria-label="Rows per page"
                value={pageSize}
                onChange={(e) => setPageSize(Number(e.target.value) as PageSizeOption)}
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              >
                <option value={50}>50</option>
                <option value={100}>100</option>
                <option value={200}>200</option>
              </select>
            </div>
          </div>
        </div>

        {/* Checkboxes, Sort & Action Row */}
        <div className="mt-4 flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
          <div className="flex flex-wrap items-center gap-4">
            <label className="inline-flex items-center gap-1.5 text-xs font-medium text-slate-700">
              <input
                type="checkbox"
                checked={draft.hideLost}
                onChange={(e) => setDraft((prev) => ({ ...prev, hideLost: e.target.checked }))}
                className="rounded border-slate-300 text-slate-900"
              />
              <span>Hide Lost</span>
            </label>
            <label className="inline-flex items-center gap-1.5 text-xs font-medium text-slate-700">
              <input
                type="checkbox"
                checked={draft.hideBroken}
                onChange={(e) => setDraft((prev) => ({ ...prev, hideBroken: e.target.checked }))}
                className="rounded border-slate-300 text-slate-900"
              />
              <span>Hide Broken</span>
            </label>

            <div className="flex items-center gap-1.5">
              <label htmlFor="bl-sort" className="text-xs font-medium text-slate-500">
                Sort
              </label>
              <select
                id="bl-sort"
                aria-label="Sort backlinks by"
                value={sortField}
                onChange={(e) => setSortField(e.target.value as BacklinksListSortField)}
                className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
              >
                <option value="first_seen">First Seen</option>
                <option value="rank">Link Authority</option>
                <option value="domain_rank">Domain Rank</option>
                <option value="spam_score">Spam Score</option>
              </select>
              <select
                aria-label="Sort order"
                value={sortOrder}
                onChange={(e) => setSortOrder(e.target.value as BacklinksSortOrder)}
                className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
              >
                <option value="desc">Desc</option>
                <option value="asc">Asc</option>
              </select>
            </div>
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={handleResetFilters}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <RotateCcw className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Reset</span>
            </button>
            <button
              type="button"
              data-testid="backlinks-apply-btn"
              disabled={!targetValid || overBudget || hasFilterErrors || listMutation.isPending}
              onClick={handleApply}
              className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {listMutation.isPending && (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              )}
              <span>{listMutation.isPending ? 'Loading...' : 'Apply'}</span>
            </button>
          </div>
        </div>

        {hasFilterErrors && (
          <div
            role="alert"
            data-testid="backlinks-filter-validation-error"
            className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{filterErrors.join(' ')}</span>
          </div>
        )}

        {overBudget && (
          <div
            role="alert"
            data-testid="backlinks-budget-error"
            className="mt-3 flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>
              Filter budget exceeded ({conditionCount} / {MAX_BACKLINKS_FILTER_CONDITIONS}{' '}
              conditions). Remove {conditionCount - MAX_BACKLINKS_FILTER_CONDITIONS} condition(s) or
              disable Hide Spam to apply.
            </span>
          </div>
        )}
      </section>

      {apiError && (
        <div
          role="alert"
          data-testid="backlinks-list-error"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <div>
            <span className="font-mono font-semibold">{apiError.code}</span>:{' '}
            <span>{apiError.message}</span>
          </div>
        </div>
      )}

      {/* Results Table */}
      <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-5 py-3.5">
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="text-sm font-semibold text-slate-900">Backlinks</h3>
            {result && loadedQuery && (
              <span
                data-testid="backlinks-result-target"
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
            data-testid="backlinks-stale-notice"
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
                  Referring Page &amp; Anchor
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Target URL
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  DR / Rank
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Signals &amp; Attributes
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  First / Last Seen
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {!result ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-slate-500">
                    Configure filters above and click <span className="font-semibold">Apply</span>{' '}
                    to query individual backlinks on demand.
                  </td>
                </tr>
              ) : rows.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-slate-500">
                    No backlinks matched the active scope and filters.
                  </td>
                </tr>
              ) : (
                rows.map((row, idx) => (
                  <tr key={`${row.url_from}-${row.url_to}-${idx}`} className="hover:bg-slate-50/70">
                    <td className="max-w-xs px-4 py-3 align-top">
                      <div className="font-medium text-slate-900">{row.domain_from}</div>
                      <div
                        className="mt-0.5 truncate font-mono text-[11px] text-slate-600"
                        title={row.url_from}
                      >
                        {row.url_from}
                      </div>
                      {row.anchor && (
                        <div className="mt-1 text-[11px] text-slate-700">
                          Anchor: <span className="font-medium">{row.anchor}</span>
                        </div>
                      )}
                    </td>
                    <td className="max-w-xs px-4 py-3 align-top">
                      <div
                        className="truncate font-mono text-[11px] text-slate-700"
                        title={row.url_to}
                      >
                        {row.url_to}
                      </div>
                    </td>
                    <td className="px-4 py-3 align-top font-mono whitespace-nowrap text-slate-800">
                      <div>DR: {row.domain_from_rank ?? '-'}</div>
                      <div className="text-slate-500">Rank: {row.rank ?? '-'}</div>
                    </td>
                    <td className="px-4 py-3 align-top">
                      <div className="flex flex-wrap gap-1">
                        <span
                          className={`inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium ring-1 ring-inset ${
                            row.dofollow
                              ? 'bg-emerald-50 text-emerald-700 ring-emerald-600/20'
                              : 'bg-slate-100 text-slate-700 ring-slate-500/20'
                          }`}
                        >
                          {row.dofollow ? 'Dofollow' : 'Nofollow'}
                        </span>
                        {row.is_lost && (
                          <span className="inline-flex items-center rounded-full bg-amber-50 px-2 py-0.5 text-[11px] font-medium text-amber-800 ring-1 ring-amber-600/20 ring-inset">
                            Lost
                          </span>
                        )}
                        {row.is_broken && (
                          <span className="inline-flex items-center rounded-full bg-red-50 px-2 py-0.5 text-[11px] font-medium text-red-700 ring-1 ring-red-600/20 ring-inset">
                            Broken
                          </span>
                        )}
                        {row.spam_score !== null && (
                          <span
                            className={`inline-flex items-center rounded-full px-2 py-0.5 font-mono text-[11px] font-medium ring-1 ring-inset ${spamBadgeClass(
                              row.spam_score,
                            )}`}
                          >
                            Spam: {row.spam_score}
                          </span>
                        )}
                        {row.rel_attributes.map((attr) => (
                          <span
                            key={attr}
                            className="inline-flex items-center rounded-full bg-sky-50 px-2 py-0.5 font-mono text-[11px] font-medium text-sky-700 ring-1 ring-sky-600/20 ring-inset"
                          >
                            {attr}
                          </span>
                        ))}
                      </div>
                    </td>
                    <td className="px-4 py-3 align-top font-mono whitespace-nowrap text-slate-600">
                      <div>{formatBacklinksDate(row.first_seen)}</div>
                      <div className="text-slate-400">{formatBacklinksDate(row.last_seen)}</div>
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
              disabled={result.page <= 1 || listMutation.isPending}
              onClick={() => handlePageChange(result.page - 1)}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
            >
              <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Previous</span>
            </button>
            <span className="font-mono text-xs text-slate-500">Page {result.page}</span>
            <button
              type="button"
              disabled={!result.has_more || listMutation.isPending}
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
