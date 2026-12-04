import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  ArrowUpDown,
  BookmarkPlus,
  CheckCircle2,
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
  fetchDomainRankedKeywords,
  saveKeywords,
  type DomainRankedKeywordsRequest,
  type DomainScope,
  type DomainSortOrder,
  type RankedKeywordItemType,
  type RankedKeywordRow,
  type RankedKeywordsPage,
  type RankedKeywordsSortMode,
  type SaveKeywordsInput,
} from '../../lib/api';
import {
  MAX_DOMAIN_FILTER_CONDITIONS,
  countRankedKeywordsConditions,
  formatDomainApiError,
  formatDomainCurrency,
  formatDomainDecimal,
  formatDomainNumber,
  rankedKeywordsScopeSlots,
  validateRankedKeywordsFilterDraft,
  type RankedKeywordsFilterDraft,
} from './domainValidation';

interface RankedKeywordsTabProps {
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

const ITEM_TYPE_OPTIONS: ReadonlyArray<{
  value: RankedKeywordItemType;
  label: string;
}> = [
  { value: 'organic', label: 'Organic' },
  { value: 'featured_snippet', label: 'Featured Snippet' },
  { value: 'local_pack', label: 'Local Pack' },
  { value: 'ai_overview_reference', label: 'AI Overview Reference' },
  { value: 'paid', label: 'Paid' },
];

const EMPTY_DRAFT: RankedKeywordsFilterDraft = {
  search: '',
  include: '',
  exclude: '',
  minVol: '',
  maxVol: '',
  minTraffic: '',
  maxTraffic: '',
  minCpc: '',
  maxCpc: '',
  minKd: '',
  maxKd: '',
  minRank: '',
  maxRank: '',
};

function rowSelectionKey(row: RankedKeywordRow, idx: number): string {
  return `${row.keyword}::${row.item_type}::${row.url}::${idx}`;
}

function itemTypeLabel(raw: string): string {
  const found = ITEM_TYPE_OPTIONS.find((opt) => opt.value === raw);
  return found ? found.label : raw || 'organic';
}

function itemTypeBadgeClass(raw: string): string {
  switch (raw) {
    case 'ai_overview_reference':
      return 'bg-violet-50 text-violet-800 ring-violet-600/20';
    case 'featured_snippet':
      return 'bg-sky-50 text-sky-800 ring-sky-600/20';
    case 'local_pack':
      return 'bg-amber-50 text-amber-800 ring-amber-600/20';
    case 'paid':
      return 'bg-rose-50 text-rose-700 ring-rose-600/20';
    default:
      return 'bg-slate-100 text-slate-700 ring-slate-500/20';
  }
}

function parseTagList(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(',')) {
    const trimmed = part.trim();
    if (!trimmed) {
      continue;
    }
    const key = trimmed.toLowerCase();
    if (seen.has(key)) {
      continue;
    }
    seen.add(key);
    out.push(trimmed);
  }
  return out;
}

export function RankedKeywordsTab({
  projectId,
  target,
  scope,
  locationCode,
  languageCode,
  targetValid,
}: RankedKeywordsTabProps) {
  const queryClient = useQueryClient();

  const [itemTypes, setItemTypes] = useState<RankedKeywordItemType[]>(['organic']);
  const [filtersOpen, setFiltersOpen] = useState(false);
  const [draft, setDraft] = useState<RankedKeywordsFilterDraft>(EMPTY_DRAFT);
  const [sortMode, setSortMode] = useState<RankedKeywordsSortMode>('traffic');
  const [sortOrder, setSortOrder] = useState<DomainSortOrder>('desc');
  const [pageSize, setPageSize] = useState<PageSizeOption>(50);

  const [result, setResult] = useState<RankedKeywordsPage | null>(null);
  const [loadedQuery, setLoadedQuery] = useState<LoadedQuery | null>(null);
  const [loadedRequest, setLoadedRequest] = useState<DomainRankedKeywordsRequest | null>(null);
  const [apiError, setApiError] = useState<{ code: string; message: string } | null>(null);

  const [selectedKeys, setSelectedKeys] = useState<Set<string>>(() => new Set());
  const [saveTagInput, setSaveTagInput] = useState('');
  const [saveNotice, setSaveNotice] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<{ code: string; message: string } | null>(null);

  const draftValidation = useMemo(() => validateRankedKeywordsFilterDraft(draft), [draft]);
  const filtersPayload = draftValidation.filters;
  const searchPayload = draftValidation.search;
  const filterErrors = draftValidation.errors;
  const hasFilterErrors = !draftValidation.valid;

  const conditionCount = useMemo(
    () => countRankedKeywordsConditions(scope, filtersPayload, searchPayload),
    [scope, filtersPayload, searchPayload],
  );
  const overBudget = conditionCount > MAX_DOMAIN_FILTER_CONDITIONS;
  const scopeSlots = rankedKeywordsScopeSlots(scope);

  const isStale =
    loadedQuery !== null &&
    (target.trim() !== loadedQuery.target ||
      scope !== loadedQuery.scope ||
      locationCode !== loadedQuery.locationCode ||
      languageCode !== loadedQuery.languageCode);

  const listMutation = useMutation({
    mutationFn: (req: DomainRankedKeywordsRequest) => fetchDomainRankedKeywords(projectId, req),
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
      setSelectedKeys(new Set());
      setSaveNotice(null);
      setSaveError(null);
      setApiError(null);
    },
    onError: (err) => {
      setApiError(formatDomainApiError(err));
    },
  });

  const rows = useMemo<RankedKeywordRow[]>(() => result?.keywords ?? [], [result?.keywords]);

  const selectedRows = useMemo(
    () => rows.filter((row, idx) => selectedKeys.has(rowSelectionKey(row, idx))),
    [rows, selectedKeys],
  );

  const saveMutation = useMutation({
    mutationFn: async () => {
      if (selectedRows.length === 0) {
        throw new Error('Select at least one keyword to save.');
      }
      const loc = loadedQuery?.locationCode ?? locationCode;
      const lang = loadedQuery?.languageCode ?? languageCode;
      const tags = parseTagList(saveTagInput);

      const dedupedByKw = new Map<string, RankedKeywordRow>();
      for (const row of selectedRows) {
        const key = row.keyword.trim().toLowerCase();
        if (!key || dedupedByKw.has(key)) {
          continue;
        }
        dedupedByKw.set(key, row);
      }
      const uniqueRows = Array.from(dedupedByKw.values());

      const payload: SaveKeywordsInput = {
        keywords: uniqueRows.map((row) => row.keyword),
        location_code: loc,
        language_code: lang,
        ...(tags.length > 0 ? { tags } : {}),
        metrics: uniqueRows.map((row) => ({
          keyword: row.keyword,
          location_code: loc,
          language_code: lang,
          search_volume: row.search_volume,
          cpc: row.cpc,
          competition: row.competition,
          keyword_difficulty: row.keyword_difficulty,
          intent: row.intent || null,
        })),
      };

      return saveKeywords(projectId, payload);
    },
    onSuccess: (res) => {
      setSaveError(null);
      setSaveNotice(`Saved ${res.saved_keyword_ids.length} keyword(s) to Saved Keywords.`);
      setSelectedKeys(new Set());
      setSaveTagInput('');
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setSaveNotice(null);
      setSaveError(formatDomainApiError(err));
    },
  });

  function toggleItemType(type: RankedKeywordItemType) {
    setItemTypes((prev) => {
      if (prev.includes(type)) {
        if (prev.length <= 1) {
          return prev;
        }
        return prev.filter((item) => item !== type);
      }
      return [...prev, type];
    });
  }

  function buildRequest(
    page: number,
    overrides?: { sortMode?: RankedKeywordsSortMode; sortOrder?: DomainSortOrder },
  ): DomainRankedKeywordsRequest {
    const req: DomainRankedKeywordsRequest = {
      domain: target.trim(),
      scope,
      location_code: locationCode,
      language_code: languageCode,
      item_types: itemTypes,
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
    if (!targetValid || overBudget || hasFilterErrors || listMutation.isPending) {
      return;
    }
    setApiError(null);
    listMutation.mutate(buildRequest(1));
  }

  function handleColumnSort(nextMode: RankedKeywordsSortMode) {
    const defaultOrder: DomainSortOrder = nextMode === 'rank' ? 'asc' : 'desc';
    const nextOrder: DomainSortOrder =
      sortMode === nextMode ? (sortOrder === 'desc' ? 'asc' : 'desc') : defaultOrder;
    setSortMode(nextMode);
    setSortOrder(nextOrder);
    if (loadedRequest && targetValid && !overBudget && !hasFilterErrors && !listMutation.isPending) {
      setApiError(null);
      listMutation.mutate(buildRequest(1, { sortMode: nextMode, sortOrder: nextOrder }));
    }
  }

  function handlePageChange(nextPage: number) {
    if (nextPage < 1 || listMutation.isPending || !loadedRequest) {
      return;
    }
    setApiError(null);
    listMutation.mutate({ ...loadedRequest, page: nextPage });
  }

  function handleResetFilters() {
    setDraft(EMPTY_DRAFT);
    setItemTypes(['organic']);
    setSortMode('traffic');
    setSortOrder('desc');
    setPageSize(50);
  }

  function toggleRowSelection(key: string) {
    setSelectedKeys((prev) => {
      const next = new Set(prev);
      if (next.has(key)) {
        next.delete(key);
      } else {
        next.add(key);
      }
      return next;
    });
  }

  function toggleAllOnPage() {
    if (rows.length === 0) {
      return;
    }
    const allKeys = rows.map((row, idx) => rowSelectionKey(row, idx));
    const allSelected = allKeys.every((key) => selectedKeys.has(key));
    if (allSelected) {
      setSelectedKeys(new Set());
    } else {
      setSelectedKeys(new Set(allKeys));
    }
  }

  const allOnPageSelected =
    rows.length > 0 && rows.every((row, idx) => selectedKeys.has(rowSelectionKey(row, idx)));

  const totalPages =
    result && result.total_count !== null
      ? Math.max(1, Math.ceil(result.total_count / result.page_size))
      : null;

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        {/* Item-type Pills & Collapsible Filter Header */}
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-1.5" role="group" aria-label="Item types">
            {ITEM_TYPE_OPTIONS.map((opt) => {
              const active = itemTypes.includes(opt.value);
              return (
                <button
                  key={opt.value}
                  type="button"
                  data-testid={`rk-item-type-${opt.value}`}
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
            <span
              data-testid="rk-condition-counter"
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
              data-testid="rk-filters-toggle"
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

        {/* Collapsible Filter Panel */}
        {filtersOpen && (
          <div className="mt-4 space-y-4 border-t border-slate-100 pt-4">
            <p className="text-xs text-slate-500">
              Scope ({scope}) uses {scopeSlots} slot(s). Search uses 2 slots; include/exclude terms
              split by comma (OR) and plus (AND) use 1 slot per term. Maximum{' '}
              {MAX_DOMAIN_FILTER_CONDITIONS} conditions.
            </p>

            <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
              <div>
                <label htmlFor="rk-search" className="block text-xs font-medium text-slate-600">
                  Search Keyword or URL (2 slots)
                </label>
                <input
                  id="rk-search"
                  type="text"
                  value={draft.search}
                  onChange={(e) => setDraft((prev) => ({ ...prev, search: e.target.value }))}
                  placeholder="Matches keyword or URL"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div>
                <label htmlFor="rk-include" className="block text-xs font-medium text-slate-600">
                  Include Keywords
                </label>
                <input
                  id="rk-include"
                  type="text"
                  value={draft.include}
                  onChange={(e) => setDraft((prev) => ({ ...prev, include: e.target.value }))}
                  placeholder="crm, sales+automation"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div>
                <label htmlFor="rk-exclude" className="block text-xs font-medium text-slate-600">
                  Exclude Keywords
                </label>
                <input
                  id="rk-exclude"
                  type="text"
                  value={draft.exclude}
                  onChange={(e) => setDraft((prev) => ({ ...prev, exclude: e.target.value }))}
                  placeholder="free, jobs"
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div className="grid grid-cols-2 gap-2">
                <div>
                  <label htmlFor="rk-min-vol" className="block text-xs font-medium text-slate-600">
                    Min Vol
                  </label>
                  <input
                    id="rk-min-vol"
                    type="number"
                    min={0}
                    value={draft.minVol}
                    onChange={(e) => setDraft((prev) => ({ ...prev, minVol: e.target.value }))}
                    placeholder="0"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
                <div>
                  <label htmlFor="rk-max-vol" className="block text-xs font-medium text-slate-600">
                    Max Vol
                  </label>
                  <input
                    id="rk-max-vol"
                    type="number"
                    min={0}
                    value={draft.maxVol}
                    onChange={(e) => setDraft((prev) => ({ ...prev, maxVol: e.target.value }))}
                    placeholder="Any"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>

              <div className="grid grid-cols-2 gap-2">
                <div>
                  <label
                    htmlFor="rk-min-traffic"
                    className="block text-xs font-medium text-slate-600"
                  >
                    Min Traffic
                  </label>
                  <input
                    id="rk-min-traffic"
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
                    htmlFor="rk-max-traffic"
                    className="block text-xs font-medium text-slate-600"
                  >
                    Max Traffic
                  </label>
                  <input
                    id="rk-max-traffic"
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
                  <label htmlFor="rk-min-cpc" className="block text-xs font-medium text-slate-600">
                    Min CPC
                  </label>
                  <input
                    id="rk-min-cpc"
                    type="number"
                    min={0}
                    step="0.01"
                    value={draft.minCpc}
                    onChange={(e) => setDraft((prev) => ({ ...prev, minCpc: e.target.value }))}
                    placeholder="0.00"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
                <div>
                  <label htmlFor="rk-max-cpc" className="block text-xs font-medium text-slate-600">
                    Max CPC
                  </label>
                  <input
                    id="rk-max-cpc"
                    type="number"
                    min={0}
                    step="0.01"
                    value={draft.maxCpc}
                    onChange={(e) => setDraft((prev) => ({ ...prev, maxCpc: e.target.value }))}
                    placeholder="Any"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>

              <div className="grid grid-cols-2 gap-2">
                <div>
                  <label htmlFor="rk-min-kd" className="block text-xs font-medium text-slate-600">
                    Min KD
                  </label>
                  <input
                    id="rk-min-kd"
                    type="number"
                    min={0}
                    max={100}
                    value={draft.minKd}
                    onChange={(e) => setDraft((prev) => ({ ...prev, minKd: e.target.value }))}
                    placeholder="0"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
                <div>
                  <label htmlFor="rk-max-kd" className="block text-xs font-medium text-slate-600">
                    Max KD
                  </label>
                  <input
                    id="rk-max-kd"
                    type="number"
                    min={0}
                    max={100}
                    value={draft.maxKd}
                    onChange={(e) => setDraft((prev) => ({ ...prev, maxKd: e.target.value }))}
                    placeholder="100"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>

              <div className="grid grid-cols-2 gap-2">
                <div>
                  <label htmlFor="rk-min-rank" className="block text-xs font-medium text-slate-600">
                    Min Rank
                  </label>
                  <input
                    id="rk-min-rank"
                    type="number"
                    min={1}
                    value={draft.minRank}
                    onChange={(e) => setDraft((prev) => ({ ...prev, minRank: e.target.value }))}
                    placeholder="1"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
                <div>
                  <label htmlFor="rk-max-rank" className="block text-xs font-medium text-slate-600">
                    Max Rank
                  </label>
                  <input
                    id="rk-max-rank"
                    type="number"
                    min={1}
                    value={draft.maxRank}
                    onChange={(e) => setDraft((prev) => ({ ...prev, maxRank: e.target.value }))}
                    placeholder="100"
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>
            </div>
          </div>
        )}

        {/* Sort, Pagination Size & Apply Controls */}
        <div className="mt-4 flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor="rk-sort" className="text-xs font-medium text-slate-500">
              Sort
            </label>
            <select
              id="rk-sort"
              aria-label="Sort ranked keywords by"
              value={sortMode}
              onChange={(e) => setSortMode(e.target.value as RankedKeywordsSortMode)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="traffic">Est. Traffic</option>
              <option value="volume">Search Volume</option>
              <option value="rank">Rank</option>
              <option value="score">Keyword Difficulty</option>
              <option value="cpc">CPC</option>
            </select>
            <select
              aria-label="Ranked keywords sort order"
              value={sortOrder}
              onChange={(e) => setSortOrder(e.target.value as DomainSortOrder)}
              className="rounded-lg border border-slate-300 bg-white px-2 py-1 text-xs text-slate-900"
            >
              <option value="desc">Desc</option>
              <option value="asc">Asc</option>
            </select>
            <select
              aria-label="Ranked keywords rows per page"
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
              onClick={handleResetFilters}
              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <RotateCcw className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Reset</span>
            </button>
            <button
              type="button"
              data-testid="rk-apply-btn"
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
            data-testid="rk-filter-validation-error"
            className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{filterErrors.join(' ')}</span>
          </div>
        )}

        {overBudget && (
          <div
            role="alert"
            data-testid="rk-budget-error"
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
          data-testid="rk-api-error"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <div>
            <span className="font-mono font-semibold">{apiError.code}</span>:{' '}
            <span>{apiError.message}</span>
          </div>
        </div>
      )}

      {saveNotice && (
        <div
          role="status"
          data-testid="rk-save-success"
          className="flex items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-4 py-2.5 text-xs text-emerald-900"
        >
          <CheckCircle2 className="h-4 w-4 shrink-0 text-emerald-600" aria-hidden="true" />
          <span>{saveNotice}</span>
        </div>
      )}

      {saveError && (
        <div
          role="alert"
          data-testid="rk-save-error"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-2.5 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <div>
            <span className="font-mono font-semibold">{saveError.code}</span>:{' '}
            <span>{saveError.message}</span>
          </div>
        </div>
      )}

      {/* Results & Selection Bar */}
      <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200 px-5 py-3.5">
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="text-sm font-semibold text-slate-900">Ranked Keywords</h3>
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

          <div className="flex flex-wrap items-center gap-2">
            {rows.length > 0 && (
              <>
                <input
                  type="text"
                  aria-label="Tags for saved keywords"
                  value={saveTagInput}
                  onChange={(e) => setSaveTagInput(e.target.value)}
                  placeholder="Optional tags (comma-separated)"
                  className="w-48 rounded-lg border border-slate-300 bg-white px-2.5 py-1 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                <button
                  type="button"
                  data-testid="rk-save-keywords-btn"
                  disabled={selectedRows.length === 0 || saveMutation.isPending}
                  onClick={() => saveMutation.mutate()}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-slate-900 bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {saveMutation.isPending ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                  ) : (
                    <BookmarkPlus className="h-3.5 w-3.5" aria-hidden="true" />
                  )}
                  <span>
                    Save to Keywords
                    {selectedRows.length > 0 ? ` (${selectedRows.length})` : ''}
                  </span>
                </button>
              </>
            )}
            {result && (
              <span className="font-mono text-xs text-slate-500">
                Page {result.page}
                {totalPages !== null ? ` of ${totalPages}` : ''}
              </span>
            )}
          </div>
        </div>

        {isStale && (
          <div
            role="status"
            data-testid="rk-stale-notice"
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
                <th className="w-10 px-4 py-3">
                  <input
                    type="checkbox"
                    aria-label="Select all ranked keywords on page"
                    checked={allOnPageSelected}
                    disabled={rows.length === 0}
                    onChange={toggleAllOnPage}
                    className="rounded border-slate-300 text-slate-900"
                  />
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Keyword
                </th>
                <th
                  aria-sort={
                    sortMode === 'rank' ? (sortOrder === 'asc' ? 'ascending' : 'descending') : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleColumnSort('rank')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Rank</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  URL
                </th>
                <th
                  aria-sort={
                    sortMode === 'volume'
                      ? sortOrder === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleColumnSort('volume')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>Volume</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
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
                    <span>Traffic</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortMode === 'score'
                      ? sortOrder === 'asc'
                        ? 'ascending'
                        : 'descending'
                      : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleColumnSort('score')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>KD</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
                <th
                  aria-sort={
                    sortMode === 'cpc' ? (sortOrder === 'asc' ? 'ascending' : 'descending') : 'none'
                  }
                  className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase"
                >
                  <button
                    type="button"
                    onClick={() => handleColumnSort('cpc')}
                    className="inline-flex items-center gap-1 uppercase hover:text-slate-900"
                  >
                    <span>CPC</span>
                    <ArrowUpDown className="h-3 w-3" aria-hidden="true" />
                  </button>
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {!result ? (
                <tr>
                  <td colSpan={8} className="px-4 py-8 text-center text-slate-500">
                    Choose item types or filters above and click{' '}
                    <span className="font-semibold">Apply</span> to load ranked keywords on demand.
                  </td>
                </tr>
              ) : rows.length === 0 ? (
                <tr>
                  <td colSpan={8} className="px-4 py-8 text-center text-slate-500">
                    No ranked keywords matched the active scope and filters.
                  </td>
                </tr>
              ) : (
                rows.map((row, idx) => {
                  const key = rowSelectionKey(row, idx);
                  const checked = selectedKeys.has(key);
                  return (
                    <tr key={key} className="hover:bg-slate-50/70">
                      <td className="px-4 py-3 align-top">
                        <input
                          type="checkbox"
                          aria-label={`Select ${row.keyword}`}
                          checked={checked}
                          onChange={() => toggleRowSelection(key)}
                          className="rounded border-slate-300 text-slate-900"
                        />
                      </td>
                      <td className="max-w-xs px-4 py-3 align-top">
                        <div className="font-medium text-slate-900">{row.keyword}</div>
                        <div className="mt-1 flex flex-wrap gap-1">
                          <span
                            className={`inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-medium ring-1 ring-inset ${itemTypeBadgeClass(
                              row.item_type,
                            )}`}
                          >
                            {itemTypeLabel(row.item_type)}
                          </span>
                          {row.intent && (
                            <span className="inline-flex items-center rounded-full bg-slate-100 px-2 py-0.5 text-[10px] font-medium text-slate-600">
                              {row.intent}
                            </span>
                          )}
                        </div>
                      </td>
                      <td className="px-4 py-3 align-top font-mono text-slate-800">
                        {row.rank ?? '-'}
                      </td>
                      <td className="max-w-xs px-4 py-3 align-top">
                        <div
                          className="truncate font-mono text-[11px] text-slate-700"
                          title={row.url || row.relative_url}
                        >
                          {row.relative_url || row.url || '-'}
                        </div>
                        {row.title && (
                          <div className="mt-0.5 truncate text-[11px] text-slate-500">
                            {row.title}
                          </div>
                        )}
                      </td>
                      <td className="px-4 py-3 align-top font-mono text-slate-800">
                        {formatDomainNumber(row.search_volume)}
                      </td>
                      <td className="px-4 py-3 align-top font-mono text-slate-800">
                        {formatDomainDecimal(row.traffic, 1)}
                      </td>
                      <td className="px-4 py-3 align-top font-mono text-slate-800">
                        {row.keyword_difficulty ?? '-'}
                      </td>
                      <td className="px-4 py-3 align-top font-mono text-slate-800">
                        {formatDomainCurrency(row.cpc)}
                      </td>
                    </tr>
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
