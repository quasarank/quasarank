import { useMutation } from '@tanstack/react-query';
import {
  AlertCircle,
  ArrowUpDown,
  DollarSign,
  Loader2,
  RotateCcw,
  Search,
} from 'lucide-react';
import { useMemo, useState, type FormEvent } from 'react';
import {
  estimateSerpCompetitors,
  fetchSerpCompetitors,
  type DomainEstimateResponse,
  type SerpCompetitorItemType,
  type SerpCompetitorRow,
  type SerpCompetitorsRequest,
  type SerpCompetitorsResponse,
  type SerpCompetitorsSortBy,
} from '../../lib/api';
import {
  MAX_COMPETITOR_KEYWORDS,
  formatDomainApiError,
  formatDomainDecimal,
  formatDomainNumber,
  formatDomainUSD,
  parseCompetitorKeywords,
  parseExcludeDomains,
} from './domainValidation';

export interface SerpCompetitorsTabProps {
  projectId: string;
  defaultDomain: string;
  locationCode: number;
  languageCode: string;
}

type CompetitorSortColumn =
  | 'domain'
  | 'keywords_count'
  | 'avg_position'
  | 'median_position'
  | 'visibility'
  | 'etv';

type SortDirection = 'asc' | 'desc';

const COMPETITOR_ITEM_TYPE_OPTIONS: ReadonlyArray<{
  value: SerpCompetitorItemType;
  label: string;
}> = [
  { value: 'organic', label: 'Organic' },
  { value: 'paid', label: 'Paid' },
  { value: 'featured_snippet', label: 'Featured Snippet' },
  { value: 'local_pack', label: 'Local Pack' },
];

function compareNullableNumbers(
  a: number | null,
  b: number | null,
  dir: SortDirection,
): number {
  if (a === null && b === null) return 0;
  if (a === null) return 1;
  if (b === null) return -1;
  return dir === 'asc' ? a - b : b - a;
}

function defaultDirectionForColumn(col: CompetitorSortColumn): SortDirection {
  switch (col) {
    case 'domain':
    case 'avg_position':
    case 'median_position':
      return 'asc';
    case 'keywords_count':
    case 'visibility':
    case 'etv':
      return 'desc';
  }
}

function sortByToClientColumn(sortBy: SerpCompetitorsSortBy): {
  col: CompetitorSortColumn;
  dir: SortDirection;
} {
  switch (sortBy) {
    case 'avg_position':
      return { col: 'avg_position', dir: 'asc' };
    case 'traffic_estimate':
      return { col: 'etv', dir: 'desc' };
    case 'keyword_count':
      return { col: 'keywords_count', dir: 'desc' };
    default:
      return { col: 'visibility', dir: 'desc' };
  }
}

export function SerpCompetitorsTab({
  projectId,
  defaultDomain,
  locationCode,
  languageCode,
}: SerpCompetitorsTabProps) {
  const [keywordsInput, setKeywordsInput] = useState('');
  const [userExcludeInput, setUserExcludeInput] = useState<string | null>(null);
  const [includeSubdomains, setIncludeSubdomains] = useState(true);
  const [itemTypes, setItemTypes] = useState<SerpCompetitorItemType[]>(['organic', 'local_pack']);
  const [sortBy, setSortBy] = useState<SerpCompetitorsSortBy>('visibility');
  const [limit, setLimit] = useState<number>(50);
  const [submitError, setSubmitError] = useState<string | null>(null);

  const [estimateResp, setEstimateResp] = useState<DomainEstimateResponse | null>(null);
  const [estimateError, setEstimateError] = useState<{ code: string; message: string } | null>(
    null,
  );

  const [result, setResult] = useState<SerpCompetitorsResponse | null>(null);
  const [apiError, setApiError] = useState<{ code: string; message: string } | null>(null);

  const [sortCol, setSortCol] = useState<CompetitorSortColumn>('visibility');
  const [sortDir, setSortDir] = useState<SortDirection>('desc');

  const excludeInput = userExcludeInput ?? defaultDomain;

  const parsedKeywords = useMemo(() => parseCompetitorKeywords(keywordsInput), [keywordsInput]);
  const parsedExcludes = useMemo(() => parseExcludeDomains(excludeInput), [excludeInput]);

  const liveCount = parsedKeywords.keywords.length;
  const overKeywordLimit = liveCount > MAX_COMPETITOR_KEYWORDS;

  const estimateMutation = useMutation({
    mutationFn: (req: SerpCompetitorsRequest) => estimateSerpCompetitors(projectId, req),
    onSuccess: (data) => {
      setEstimateResp(data);
      setEstimateError(null);
    },
    onError: (err) => {
      setEstimateError(formatDomainApiError(err));
    },
  });

  const searchMutation = useMutation({
    mutationFn: (req: SerpCompetitorsRequest) => fetchSerpCompetitors(projectId, req),
    onSuccess: (data, req) => {
      setResult(data);
      setApiError(null);
      const initialSort = sortByToClientColumn(req.sort_by ?? 'visibility');
      setSortCol(initialSort.col);
      setSortDir(initialSort.dir);
    },
    onError: (err) => {
      setApiError(formatDomainApiError(err));
    },
  });

  function toggleItemType(type: SerpCompetitorItemType) {
    setItemTypes((prev) => {
      if (prev.includes(type)) {
        if (prev.length <= 1) {
          return prev;
        }
        return prev.filter((item) => item !== type);
      }
      return [...prev, type];
    });
    setEstimateResp(null);
  }

  function buildValidatedRequest(): SerpCompetitorsRequest | null {
    if (!parsedKeywords.valid) {
      setSubmitError(parsedKeywords.error);
      return null;
    }
    if (!parsedExcludes.valid) {
      setSubmitError(parsedExcludes.error);
      return null;
    }
    setSubmitError(null);
    return {
      keywords: parsedKeywords.keywords,
      location_code: locationCode,
      language_code: languageCode,
      item_types: itemTypes,
      include_subdomains: includeSubdomains,
      ...(parsedExcludes.domains.length > 0 ? { exclude_domains: parsedExcludes.domains } : {}),
      sort_by: sortBy,
      limit,
    };
  }

  function handleEstimate() {
    const req = buildValidatedRequest();
    if (!req) {
      return;
    }
    setEstimateError(null);
    estimateMutation.mutate(req);
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const req = buildValidatedRequest();
    if (!req) {
      return;
    }
    setApiError(null);
    searchMutation.mutate(req);
  }

  function handleReset() {
    setKeywordsInput('');
    setUserExcludeInput(null);
    setIncludeSubdomains(true);
    setItemTypes(['organic', 'local_pack']);
    setSortBy('visibility');
    setLimit(50);
    setSubmitError(null);
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleHeaderSort(col: CompetitorSortColumn) {
    if (sortCol === col) {
      setSortDir((prev) => (prev === 'asc' ? 'desc' : 'asc'));
    } else {
      setSortCol(col);
      setSortDir(defaultDirectionForColumn(col));
    }
  }

  const sortedRows = useMemo<SerpCompetitorRow[]>(() => {
    const rows = result?.competitors ?? [];
    return [...rows].sort((a, b) => {
      let cmp = 0;
      switch (sortCol) {
        case 'domain':
          cmp =
            sortDir === 'asc'
              ? a.domain.toLowerCase().localeCompare(b.domain.toLowerCase())
              : b.domain.toLowerCase().localeCompare(a.domain.toLowerCase());
          break;
        case 'keywords_count':
          cmp = compareNullableNumbers(a.keywords_count, b.keywords_count, sortDir);
          break;
        case 'avg_position':
          cmp = compareNullableNumbers(a.avg_position, b.avg_position, sortDir);
          break;
        case 'median_position':
          cmp = compareNullableNumbers(a.median_position, b.median_position, sortDir);
          break;
        case 'visibility':
          cmp = compareNullableNumbers(a.visibility, b.visibility, sortDir);
          break;
        case 'etv':
          cmp = compareNullableNumbers(a.etv, b.etv, sortDir);
          break;
      }
      if (cmp !== 0) {
        return cmp;
      }
      return a.domain.toLowerCase().localeCompare(b.domain.toLowerCase());
    });
  }, [result?.competitors, sortCol, sortDir]);

  const visibleValidationError =
    submitError ??
    (keywordsInput.trim().length > 0 && !parsedKeywords.valid
      ? parsedKeywords.error
      : !parsedExcludes.valid
        ? parsedExcludes.error
        : null);

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <form onSubmit={handleSubmit} noValidate className="space-y-4">
          <div className="grid gap-4 lg:grid-cols-3">
            <div className="lg:col-span-2">
              <div className="flex items-center justify-between gap-2">
                <label htmlFor="sc-keywords" className="block text-xs font-medium text-slate-700">
                  Seed Keywords (1-100, newline or comma separated)
                </label>
                <span
                  data-testid="sc-keyword-count"
                  className={`rounded-full border px-2 py-0.5 font-mono text-[11px] font-medium ${
                    overKeywordLimit
                      ? 'border-red-300 bg-red-50 text-red-700'
                      : 'border-slate-200 bg-slate-50 text-slate-600'
                  }`}
                >
                  {liveCount} / {MAX_COMPETITOR_KEYWORDS} keywords
                </span>
              </div>
              <textarea
                id="sc-keywords"
                rows={4}
                value={keywordsInput}
                onChange={(e) => {
                  setKeywordsInput(e.target.value);
                  setSubmitError(null);
                  setEstimateResp(null);
                }}
                placeholder={'b2b crm software\nenterprise workflow automation, cloud erp'}
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 font-mono text-xs text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div className="space-y-3">
              <div>
                <label
                  htmlFor="sc-exclude-domains"
                  className="block text-xs font-medium text-slate-700"
                >
                  Exclude Domains
                </label>
                <input
                  id="sc-exclude-domains"
                  type="text"
                  value={excludeInput}
                  onChange={(e) => {
                    setUserExcludeInput(e.target.value);
                    setSubmitError(null);
                  }}
                  placeholder="acme.example.com, wikipedia.org"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 font-mono text-xs text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
                />
                <p className="mt-1 text-[11px] text-slate-500">
                  Comma-separated hosts filtered locally without invalidating the 12h cache.
                </p>
              </div>

              <div className="flex items-center justify-between rounded-lg border border-slate-200 bg-slate-50 px-3 py-2">
                <span className="text-xs font-medium text-slate-700">Include Subdomains</span>
                <button
                  type="button"
                  role="switch"
                  data-testid="sc-include-subdomains"
                  aria-checked={includeSubdomains}
                  aria-label="Include Subdomains"
                  onClick={() => {
                    setIncludeSubdomains((prev) => !prev);
                    setEstimateResp(null);
                  }}
                  className={`inline-flex h-5 w-9 items-center rounded-full p-0.5 transition-colors ${
                    includeSubdomains ? 'bg-slate-900' : 'bg-slate-300'
                  }`}
                >
                  <span
                    className={`h-4 w-4 rounded-full bg-white shadow-xs transition-transform ${
                      includeSubdomains ? 'translate-x-4' : 'translate-x-0'
                    }`}
                  />
                </button>
              </div>
            </div>
          </div>

          <div className="flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
            <div
              className="flex flex-wrap items-center gap-1.5"
              role="group"
              aria-label="Competitor item types"
            >
              {COMPETITOR_ITEM_TYPE_OPTIONS.map((opt) => {
                const active = itemTypes.includes(opt.value);
                return (
                  <button
                    key={opt.value}
                    type="button"
                    data-testid={`sc-item-type-${opt.value}`}
                    aria-pressed={active}
                    onClick={() => toggleItemType(opt.value)}
                    className={`rounded-full border px-3 py-1 text-xs font-medium transition-colors ${
                      active
                        ? 'border-slate-900 bg-slate-900 text-white'
                        : 'border-slate-300 bg-white text-slate-700 hover:bg-slate-50'
                    }`}
                  >
                    {opt.label}
                  </button>
                );
              })}
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <label htmlFor="sc-sort-by" className="text-xs font-medium text-slate-500">
                Sort
              </label>
              <select
                id="sc-sort-by"
                aria-label="Sort SERP competitors by"
                value={sortBy}
                onChange={(e) => setSortBy(e.target.value as SerpCompetitorsSortBy)}
                className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
              >
                <option value="visibility">Visibility</option>
                <option value="traffic_estimate">Est. Traffic</option>
                <option value="avg_position">Avg Pos</option>
                <option value="keyword_count">Keywords</option>
              </select>

              <select
                aria-label="Max competitors"
                value={limit}
                onChange={(e) => {
                  setLimit(Number(e.target.value));
                  setEstimateResp(null);
                }}
                className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
              >
                <option value={25}>Top 25</option>
                <option value={50}>Top 50</option>
                <option value={100}>Top 100</option>
              </select>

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
                data-testid="sc-estimate-btn"
                disabled={estimateMutation.isPending}
                onClick={handleEstimate}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {estimateMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <DollarSign className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>Estimate</span>
              </button>

              <button
                type="submit"
                data-testid="sc-submit-btn"
                disabled={searchMutation.isPending}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {searchMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Search className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>{searchMutation.isPending ? 'Searching...' : 'Find Competitors'}</span>
              </button>
            </div>
          </div>

          {visibleValidationError && (
            <div
              role="alert"
              data-testid="sc-validation-error"
              className="flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
              <span>{visibleValidationError}</span>
            </div>
          )}

          {estimateResp && (
            <div
              data-testid="sc-estimate-pill"
              className={`flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3.5 py-2 text-xs ${
                estimateResp.estimate.would_exceed_daily ||
                estimateResp.estimate.would_exceed_single_call
                  ? 'border-red-200 bg-red-50 text-red-800'
                  : 'border-emerald-200 bg-emerald-50/70 text-emerald-900'
              }`}
            >
              <div className="flex flex-wrap items-center gap-2">
                <DollarSign className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span className="font-semibold">Pre-flight Estimate:</span>
                <span className="font-mono font-semibold">
                  {formatDomainUSD(estimateResp.estimate.estimated_usd, 4)}
                </span>
                <span className="text-slate-500">|</span>
                <span>
                  Remaining daily budget:{' '}
                  <span className="font-mono font-semibold">
                    {formatDomainUSD(estimateResp.estimate.remaining_daily_usd, 2)}
                  </span>{' '}
                  / {formatDomainUSD(estimateResp.estimate.daily_limit_usd, 2)}
                </span>
              </div>
              {(estimateResp.estimate.would_exceed_daily ||
                estimateResp.estimate.would_exceed_single_call) && (
                <span className="font-semibold text-red-700">Exceeds configured USD cap</span>
              )}
            </div>
          )}

          {estimateError && (
            <div
              role="alert"
              data-testid="sc-estimate-error"
              className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
              <div>
                <span className="font-mono font-semibold">{estimateError.code}</span>:{' '}
                <span>{estimateError.message}</span>
              </div>
            </div>
          )}
        </form>
      </section>

      {apiError && (
        <div
          role="alert"
          data-testid="sc-api-error"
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
            <h3 className="text-sm font-semibold text-slate-900">SERP Competitors</h3>
            {result && (
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] font-medium text-slate-600">
                {sortedRows.length} domains
              </span>
            )}
            {result?.cache_hit && (
              <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                Cached
              </span>
            )}
          </div>
        </div>

        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50">
              <tr>
                <th
                  aria-sort={
                    sortCol === 'domain'
                      ? sortDir === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleHeaderSort('domain')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Domain</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortCol === 'keywords_count'
                      ? sortDir === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleHeaderSort('keywords_count')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Keywords</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortCol === 'avg_position'
                      ? sortDir === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleHeaderSort('avg_position')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Avg Pos</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortCol === 'median_position'
                      ? sortDir === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleHeaderSort('median_position')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Median Pos</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortCol === 'visibility'
                      ? sortDir === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleHeaderSort('visibility')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Visibility</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortCol === 'etv' ? (sortDir === 'asc' ? 'ascending' : 'descending') : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleHeaderSort('etv')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Est. Traffic</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
              </tr>
            </thead>
            <tbody data-testid="sc-table-body" className="divide-y divide-slate-200 bg-white">
              {!result ? (
                <tr>
                  <td colSpan={6} className="px-4 py-8 text-center text-slate-500">
                    Enter 1 to 100 target keywords above and click{' '}
                    <span className="font-semibold">Find Competitors</span> to discover overlapping
                    SERP domains.
                  </td>
                </tr>
              ) : sortedRows.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-4 py-8 text-center text-slate-500">
                    No SERP competitors returned after domain exclusions.
                  </td>
                </tr>
              ) : (
                sortedRows.map((row) => (
                  <tr key={row.domain} className="hover:bg-slate-50/70">
                    <td className="px-4 py-3 font-mono font-medium text-slate-900">{row.domain}</td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainNumber(row.keywords_count)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainDecimal(row.avg_position, 1)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainDecimal(row.median_position, 1)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainDecimal(row.visibility, 2)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatDomainNumber(row.etv)}
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  );
}
