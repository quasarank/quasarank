import { useMutation } from '@tanstack/react-query';
import {
  AlertCircle,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Filter,
  Info,
  Loader2,
  RotateCcw,
  ShieldCheck,
} from 'lucide-react';
import { Fragment, useMemo, useRef, useState } from 'react';
import {
  fetchBacklinksList,
  fetchReferringDomains,
  type BacklinkRow,
  type BacklinksScope,
  type BacklinksSortOrder,
  type ReferringDomainsRequest,
  type ReferringDomainsResponse,
  type ReferringDomainsSortField,
} from '../../lib/api';
import {
  DEFAULT_BACKLINKS_SPAM_THRESHOLD,
  MAX_BACKLINKS_FILTER_CONDITIONS,
  countReferringDomainsFilterConditions,
  formatBacklinksApiError,
  formatBacklinksDate,
  formatBacklinksNumber,
  validateReferringDomainsFilterDraft,
  type ReferringDomainsFilterDraft,
} from './backlinksValidation';

export interface ReferringDomainsTabProps {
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

const EMPTY_DRAFT: ReferringDomainsFilterDraft = {
  include: '',
  exclude: '',
  minBacklinks: '',
  maxBacklinks: '',
  minRank: '',
  maxRank: '',
  minSpamScore: '',
  maxSpamScore: '',
};

interface ExpandedDomainState {
  loading: boolean;
  rows: BacklinkRow[] | null;
  error: { code: string; message: string } | null;
}

export function ReferringDomainsTab({
  projectId,
  target,
  scope,
  targetValid,
}: ReferringDomainsTabProps) {
  const [hideSpam, setHideSpam] = useState<boolean>(true);
  const [sortField, setSortField] = useState<ReferringDomainsSortField>('backlinks');
  const [sortOrder, setSortOrder] = useState<BacklinksSortOrder>('desc');
  const [pageSize, setPageSize] = useState<PageSizeOption>(50);
  const [draft, setDraft] = useState<ReferringDomainsFilterDraft>(EMPTY_DRAFT);
  const [result, setResult] = useState<ReferringDomainsResponse | null>(null);
  const [loadedQuery, setLoadedQuery] = useState<LoadedQuery | null>(null);
  const [loadedRequest, setLoadedRequest] = useState<ReferringDomainsRequest | null>(null);
  const [apiError, setApiError] = useState<{ code: string; message: string } | null>(null);

  const [expandedDomains, setExpandedDomains] = useState<Record<string, boolean>>({});
  const [domainDetails, setDomainDetails] = useState<Record<string, ExpandedDomainState>>({});
  const queryEpochRef = useRef(0);

  const draftValidation = useMemo(() => validateReferringDomainsFilterDraft(draft), [draft]);
  const filtersPayload = draftValidation.filters;
  const filterErrors = draftValidation.errors;
  const hasFilterErrors = !draftValidation.valid;

  const conditionCount = useMemo(
    () => countReferringDomainsFilterConditions(hideSpam, filtersPayload),
    [hideSpam, filtersPayload],
  );
  const overBudget = conditionCount > MAX_BACKLINKS_FILTER_CONDITIONS;
  const isStale =
    loadedQuery !== null &&
    (target.trim() !== loadedQuery.target || scope !== loadedQuery.scope);

  const domainsMutation = useMutation({
    mutationFn: (req: ReferringDomainsRequest) => fetchReferringDomains(projectId, req),
    onSuccess: (data, req) => {
      queryEpochRef.current += 1;
      setResult(data);
      setLoadedRequest(req);
      setLoadedQuery({
        target: req.target,
        displayTarget: data.display_target || req.target,
        scope: data.scope,
      });
      setApiError(null);
      setExpandedDomains({});
      setDomainDetails({});
    },
    onError: (err) => {
      setApiError(formatBacklinksApiError(err));
    },
  });

  if (scope === 'subfolder') {
    return (
      <section
        data-testid="referring-domains-subfolder-empty"
        className="rounded-xl border border-slate-200 bg-white px-6 py-10 text-center shadow-xs"
      >
        <div className="mx-auto flex h-11 w-11 items-center justify-center rounded-xl bg-amber-50 text-amber-700">
          <Info className="h-5 w-5" aria-hidden="true" />
        </div>
        <h3 className="mt-3 text-sm font-semibold text-slate-900">
          Referring Domains unavailable for Subfolder scope
        </h3>
        <p className="mx-auto mt-1.5 max-w-lg text-xs text-slate-600">
          Referring domains cannot be broken down by a subfolder path prefix. Switch the target
          scope to <span className="font-medium text-slate-800">Domain + Subdomains</span>,{' '}
          <span className="font-medium text-slate-800">Exact Host</span>, or{' '}
          <span className="font-medium text-slate-800">Exact URL</span> to inspect referring
          domains, or open the <span className="font-medium text-slate-800">Backlinks</span> tab in{' '}
          <span className="font-medium text-slate-800">One per domain</span> mode for this
          subfolder.
        </p>
      </section>
    );
  }

  function buildRequest(page: number): ReferringDomainsRequest {
    const req: ReferringDomainsRequest = {
      target: target.trim(),
      scope,
      page,
      page_size: pageSize,
      sort_field: sortField,
      sort_order: sortOrder,
      hide_spam: hideSpam,
    };
    if (Object.keys(filtersPayload).length > 0) {
      req.filters = filtersPayload;
    }
    return req;
  }

  function handleApply() {
    if (!targetValid || overBudget || hasFilterErrors || domainsMutation.isPending) {
      return;
    }
    const req = buildRequest(1);
    setApiError(null);
    domainsMutation.mutate(req);
  }

  function handlePageChange(nextPage: number) {
    if (nextPage < 1 || domainsMutation.isPending || !loadedRequest) {
      return;
    }
    const req: ReferringDomainsRequest = { ...loadedRequest, page: nextPage };
    setApiError(null);
    domainsMutation.mutate(req);
  }

  function handleReset() {
    setDraft(EMPTY_DRAFT);
    setHideSpam(true);
    setSortField('backlinks');
    setSortOrder('desc');
    setPageSize(50);
  }

  function handleToggleDomain(domain: string) {
    const currentlyExpanded = expandedDomains[domain] === true;
    const nextExpanded = !currentlyExpanded;
    setExpandedDomains((prev) => ({ ...prev, [domain]: nextExpanded }));

    if (!nextExpanded) {
      return;
    }

    const existing = domainDetails[domain];
    if (existing && (existing.loading || existing.rows !== null)) {
      return;
    }

    const epoch = queryEpochRef.current;
    const activeTarget = loadedQuery?.target ?? result?.target ?? target.trim();
    const activeScope = loadedQuery?.scope ?? result?.scope ?? scope;
    const activeHideSpam = result?.hide_spam ?? hideSpam;

    setDomainDetails((prev) => ({
      ...prev,
      [domain]: { loading: true, rows: null, error: null },
    }));

    void fetchBacklinksList(projectId, {
      target: activeTarget,
      scope: activeScope,
      mode: 'as_is',
      status: 'live',
      page: 1,
      page_size: 50,
      hide_spam: activeHideSpam,
      filters: { domain_from: domain },
    })
      .then((res) => {
        if (queryEpochRef.current !== epoch) {
          return;
        }
        setDomainDetails((prev) => ({
          ...prev,
          [domain]: { loading: false, rows: res.rows, error: null },
        }));
      })
      .catch((err: unknown) => {
        if (queryEpochRef.current !== epoch) {
          return;
        }
        setDomainDetails((prev) => ({
          ...prev,
          [domain]: { loading: false, rows: null, error: formatBacklinksApiError(err) },
        }));
      });
  }

  const rows = result?.rows ?? [];
  const totalPages =
    result && result.total_count !== null
      ? Math.max(1, Math.ceil(result.total_count / result.page_size))
      : null;

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-3">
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

          <span
            data-testid="domains-condition-counter"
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

        <p className="mt-2 text-xs text-slate-500">
          {hideSpam ? 'Hide Spam uses 1 filter condition slot; ' : 'Hide Spam disabled (0 slots); '}
          expand any domain row to inspect individual backlinks filtered by{' '}
          <span className="font-mono">domain_from</span>.
        </p>

        <div className="mt-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <div>
            <label htmlFor="rd-include" className="block text-xs font-medium text-slate-600">
              Include Domains
            </label>
            <input
              id="rd-include"
              type="text"
              value={draft.include}
              onChange={(e) => setDraft((prev) => ({ ...prev, include: e.target.value }))}
              placeholder="comma-separated substrings"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div>
            <label htmlFor="rd-exclude" className="block text-xs font-medium text-slate-600">
              Exclude Domains
            </label>
            <input
              id="rd-exclude"
              type="text"
              value={draft.exclude}
              onChange={(e) => setDraft((prev) => ({ ...prev, exclude: e.target.value }))}
              placeholder="comma-separated substrings"
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="rd-min-bl" className="block text-xs font-medium text-slate-600">
                Min Backlinks
              </label>
              <input
                id="rd-min-bl"
                type="number"
                min={0}
                value={draft.minBacklinks}
                onChange={(e) => setDraft((prev) => ({ ...prev, minBacklinks: e.target.value }))}
                placeholder="0"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="rd-max-bl" className="block text-xs font-medium text-slate-600">
                Max Backlinks
              </label>
              <input
                id="rd-max-bl"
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
              <label htmlFor="rd-min-rank" className="block text-xs font-medium text-slate-600">
                Min Rank
              </label>
              <input
                id="rd-min-rank"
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
              <label htmlFor="rd-max-rank" className="block text-xs font-medium text-slate-600">
                Max Rank
              </label>
              <input
                id="rd-max-rank"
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

          <div className="grid grid-cols-2 gap-2">
            <div>
              <label htmlFor="rd-min-spam" className="block text-xs font-medium text-slate-600">
                Min Spam
              </label>
              <input
                id="rd-min-spam"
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
              <label htmlFor="rd-max-spam" className="block text-xs font-medium text-slate-600">
                Max Spam
              </label>
              <input
                id="rd-max-spam"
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
        </div>

        <div className="mt-4 flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor="rd-sort" className="text-xs font-medium text-slate-500">
              Sort
            </label>
            <select
              id="rd-sort"
              aria-label="Sort referring domains by"
              value={sortField}
              onChange={(e) => setSortField(e.target.value as ReferringDomainsSortField)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="backlinks">Backlinks</option>
              <option value="rank">Rank</option>
              <option value="referring_pages">Referring Pages</option>
              <option value="spam_score">Spam Score</option>
              <option value="broken_backlinks">Broken Backlinks</option>
              <option value="first_seen">First Seen</option>
              <option value="domain">Domain</option>
            </select>
            <select
              aria-label="Referring domains sort order"
              value={sortOrder}
              onChange={(e) => setSortOrder(e.target.value as BacklinksSortOrder)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="desc">Desc</option>
              <option value="asc">Asc</option>
            </select>
            <select
              aria-label="Referring domains rows per page"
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
              data-testid="domains-apply-btn"
              disabled={!targetValid || overBudget || hasFilterErrors || domainsMutation.isPending}
              onClick={handleApply}
              className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {domainsMutation.isPending && (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              )}
              <span>{domainsMutation.isPending ? 'Loading...' : 'Apply'}</span>
            </button>
          </div>
        </div>

        {hasFilterErrors && (
          <div
            role="alert"
            data-testid="domains-filter-validation-error"
            className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{filterErrors.join(' ')}</span>
          </div>
        )}

        {overBudget && (
          <div
            role="alert"
            data-testid="domains-budget-error"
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
          data-testid="domains-list-error"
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
            <h3 className="text-sm font-semibold text-slate-900">Referring Domains</h3>
            {result && loadedQuery && (
              <span
                data-testid="domains-result-target"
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
            data-testid="domains-stale-notice"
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
                <th className="w-10 px-3 py-3" />
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Domain
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Rank
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Backlinks
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Referring Pages
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Spam Score
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Broken
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  First Seen
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {!result ? (
                <tr>
                  <td colSpan={8} className="px-4 py-8 text-center text-slate-500">
                    Click <span className="font-semibold">Apply</span> to load referring domains on
                    demand.
                  </td>
                </tr>
              ) : rows.length === 0 ? (
                <tr>
                  <td colSpan={8} className="px-4 py-8 text-center text-slate-500">
                    No referring domains matched the active filters.
                  </td>
                </tr>
              ) : (
                rows.map((row) => {
                  const isExpanded = expandedDomains[row.domain] === true;
                  const detail = domainDetails[row.domain];
                  return (
                    <Fragment key={row.domain}>
                      <tr className="hover:bg-slate-50/70">
                        <td className="px-3 py-3">
                          <button
                            type="button"
                            aria-expanded={isExpanded}
                            aria-label={`Inspect backlinks from ${row.domain}`}
                            onClick={() => handleToggleDomain(row.domain)}
                            className="inline-flex h-6 w-6 items-center justify-center rounded-md border border-slate-200 bg-white text-slate-600 hover:bg-slate-50"
                          >
                            {isExpanded ? (
                              <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
                            ) : (
                              <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
                            )}
                          </button>
                        </td>
                        <td className="px-4 py-3 font-medium text-slate-900">{row.domain}</td>
                        <td className="px-4 py-3 font-mono text-slate-800">{row.rank ?? '-'}</td>
                        <td className="px-4 py-3 font-mono text-slate-800">
                          {formatBacklinksNumber(row.backlinks)}
                        </td>
                        <td className="px-4 py-3 font-mono text-slate-700">
                          {formatBacklinksNumber(row.referring_pages)}
                        </td>
                        <td className="px-4 py-3 font-mono text-slate-700">
                          {row.spam_score !== null ? row.spam_score : '-'}
                        </td>
                        <td className="px-4 py-3 font-mono text-slate-700">
                          {formatBacklinksNumber(row.broken_backlinks)}
                        </td>
                        <td className="px-4 py-3 font-mono text-slate-500">
                          {formatBacklinksDate(row.first_seen)}
                        </td>
                      </tr>
                      {isExpanded && (
                        <tr className="bg-slate-50/70">
                          <td colSpan={8} className="px-6 py-4">
                            {detail?.loading ? (
                              <div className="flex items-center gap-2 text-xs text-slate-600">
                                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                                <span>Loading backlinks from {row.domain}...</span>
                              </div>
                            ) : detail?.error ? (
                              <div
                                role="alert"
                                className="flex items-center gap-2 text-xs text-red-700"
                              >
                                <AlertCircle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                                <span>
                                  {detail.error.code}: {detail.error.message}
                                </span>
                              </div>
                            ) : detail?.rows && detail.rows.length > 0 ? (
                              <div className="space-y-2">
                                <div className="text-[11px] font-semibold tracking-wide text-slate-500 uppercase">
                                  Backlinks from {row.domain} ({detail.rows.length})
                                </div>
                                <div className="space-y-1.5">
                                  {detail.rows.map((bl, idx) => (
                                    <div
                                      key={`${bl.url_from}-${bl.url_to}-${idx}`}
                                      className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-slate-200 bg-white px-3 py-2 text-xs"
                                    >
                                      <div className="min-w-0 flex-1">
                                        <div className="truncate font-mono text-[11px] text-slate-800">
                                          {bl.url_from}
                                        </div>
                                        <div className="truncate text-[11px] text-slate-500">
                                          To: <span className="font-mono">{bl.url_to}</span>
                                          {bl.anchor ? ` · Anchor: ${bl.anchor}` : ''}
                                        </div>
                                      </div>
                                      <div className="flex items-center gap-1.5">
                                        <span
                                          className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${
                                            bl.dofollow
                                              ? 'bg-emerald-50 text-emerald-700'
                                              : 'bg-slate-100 text-slate-700'
                                          }`}
                                        >
                                          {bl.dofollow ? 'Dofollow' : 'Nofollow'}
                                        </span>
                                        <span className="font-mono text-[11px] text-slate-600">
                                          Rank {bl.rank ?? '-'}
                                        </span>
                                      </div>
                                    </div>
                                  ))}
                                </div>
                              </div>
                            ) : (
                              <div className="text-xs text-slate-500">
                                No individual backlink rows returned for {row.domain}.
                              </div>
                            )}
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  );
                })
              )}
            </tbody>
          </table>
        </div>

        {result && (result.page > 1 || result.has_more) && (
          <div className="flex items-center justify-between border-t border-slate-200 px-5 py-3">
            <button
              type="button"
              disabled={result.page <= 1 || domainsMutation.isPending}
              onClick={() => handlePageChange(result.page - 1)}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
            >
              <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Previous</span>
            </button>
            <span className="font-mono text-xs text-slate-500">Page {result.page}</span>
            <button
              type="button"
              disabled={!result.has_more || domainsMutation.isPending}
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
