import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  flexRender,
  getCoreRowModel,
  getSortedRowModel,
  useReactTable,
  type ColumnDef,
  type SortingState,
} from '@tanstack/react-table';
import {
  AlertCircle,
  AlertTriangle,
  ArrowUpDown,
  BookmarkPlus,
  Check,
  Download,
  Layers,
  Loader2,
  MapPin,
  Search,
  Sparkles,
  X,
} from 'lucide-react';
import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  ApiError,
  fetchKeywordCountries,
  fetchKeywordSuggestions,
  generateKeywordSuggestions,
  isEstimateOnlyResponse,
  researchKeywords,
  saveKeywords,
  searchKeywordLocations,
  type CostEstimateReport,
  type KeywordCountryInfo,
  type KeywordResearchMode,
  type KeywordResearchResponse,
  type KeywordResearchRow,
  type SaveKeywordsInput,
  type SerpLocationEntry,
  type SuggestionReason,
} from '../../lib/api';
import { getLanguageLabel } from '../../lib/markets';
import {
  EM_DASH,
  TrendSparkline,
  buildResearchCsv,
  formatCompetition,
  formatCpc,
  formatDisplayLocationName,
  formatUsd,
  formatVolume,
  intentBadgeClass,
  kdBadgeClass,
  parseCsvTermList,
  parseOptionalFloat,
  parseOptionalInt,
  triggerCsvDownload,
} from './keywordsUtils';
import type { SerpDrawerTarget } from './SerpDrawer';

const RESULT_LIMIT_OPTIONS: readonly (150 | 300 | 500)[] = [150, 300, 500];
const INTENT_OPTIONS = [
  'informational',
  'commercial',
  'transactional',
  'navigational',
  'unknown',
] as const;

const FALLBACK_US_COUNTRY: KeywordCountryInfo = {
  code: 2840,
  label: 'United States',
  short_label: 'US',
  iso_country: 'us',
  default_language: 'en',
  provider: 'labs',
  languages: ['en', 'es'],
};

function suggestionReasonLabel(reason: SuggestionReason): string {
  switch (reason) {
    case 'close_to_top_three':
      return 'Rank 4-6';
    case 'close_to_page_one':
      return 'Page 2';
    case 'from_your_site':
      return 'Site';
  }
}

export interface KeywordResearchTabProps {
  projectId: string;
  defaultLocationCode: number;
  defaultLanguageCode: string;
  isAuthenticated: boolean;
  onInspectSerp: (target: SerpDrawerTarget) => void;
}

export function KeywordResearchTab({
  projectId,
  defaultLocationCode,
  defaultLanguageCode,
  isAuthenticated,
  onInspectSerp,
}: KeywordResearchTabProps) {
  const queryClient = useQueryClient();

  const [seedState, setSeedState] = useState<{ projectId: string; value: string }>({
    projectId,
    value: '',
  });
  const seedInput = seedState.projectId === projectId ? seedState.value : '';
  const setSeedInput = useCallback(
    (value: string) => setSeedState({ projectId, value }),
    [projectId],
  );
  const [countryFilter, setCountryFilter] = useState('');
  const [locationCode, setLocationCode] = useState<number>(defaultLocationCode || 2840);
  const [languageCode, setLanguageCode] = useState<string>(defaultLanguageCode || 'en');
  const [resultLimit, setResultLimit] = useState<150 | 300 | 500>(150);
  const [mode, setMode] = useState<KeywordResearchMode>('auto');
  const [includeClickstream, setIncludeClickstream] = useState(false);
  const [groupKeywords, setGroupKeywords] = useState(false);

  // Local city/county picker state
  const [locationQuery, setLocationQuery] = useState('');
  const [debouncedLocationQuery, setDebouncedLocationQuery] = useState('');
  const [selectedLocation, setSelectedLocation] = useState<SerpLocationEntry | null>(null);

  // Live pre-flight estimate state (only enabled when seedInput is non-empty)
  const [debouncedEstimate, setDebouncedEstimate] = useState<{
    projectId: string;
    seed: string;
  } | null>(null);
  const debouncedEstimateSeed =
    debouncedEstimate && debouncedEstimate.projectId === projectId ? debouncedEstimate.seed : '';
  const [liveEstimate, setLiveEstimate] = useState<CostEstimateReport | null>(null);
  const [liveEstimateLoading, setLiveEstimateLoading] = useState(false);
  const [liveEstimateCachedFree, setLiveEstimateCachedFree] = useState(false);
  const estimateTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const estimateSeqRef = useRef(0);

  // Research results & table state
  const [researchResult, setResearchResult] = useState<KeywordResearchResponse | null>(null);
  const [resultMarketMeta, setResultMarketMeta] = useState<{
    locationCode: number;
    languageCode: string;
    displayArea: string;
  } | null>(null);
  const [researchError, setResearchError] = useState<string | null>(null);
  const [selectedKeywords, setSelectedKeywords] = useState<Set<string>>(() => new Set());
  const [saveTagInput, setSaveTagInput] = useState('');
  const [saveNotice, setSaveNotice] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [sorting, setSorting] = useState<SortingState>([]);

  // Client-side results filter panel state
  const [includeFilter, setIncludeFilter] = useState('');
  const [excludeFilter, setExcludeFilter] = useState('');
  const [minVolFilter, setMinVolFilter] = useState('');
  const [maxVolFilter, setMaxVolFilter] = useState('');
  const [minCpcFilter, setMinCpcFilter] = useState('');
  const [maxCpcFilter, setMaxCpcFilter] = useState('');
  const [minKdFilter, setMinKdFilter] = useState('');
  const [maxKdFilter, setMaxKdFilter] = useState('');
  const [selectedIntents, setSelectedIntents] = useState<Set<string>>(() => new Set());

  // Reset per-project market defaults, seed input, and live estimate state when switching projects
  useEffect(() => {
    if (estimateTimerRef.current !== null) {
      clearTimeout(estimateTimerRef.current);
      estimateTimerRef.current = null;
    }
    estimateSeqRef.current += 1;
    setSeedState({ projectId, value: '' });
    setDebouncedEstimate(null);
    setLiveEstimate(null);
    setLiveEstimateCachedFree(false);
    setLiveEstimateLoading(false);
    setLocationCode(defaultLocationCode || 2840);
    setLanguageCode(defaultLanguageCode || 'en');
    setSelectedLocation(null);
    setLocationQuery('');
    setDebouncedLocationQuery('');
    setResearchResult(null);
    setResultMarketMeta(null);
    setSelectedKeywords(new Set());
    setSaveNotice(null);
    setSaveError(null);
    setResearchError(null);
  }, [projectId, defaultLocationCode, defaultLanguageCode]);

  // Zero-cost mount queries only
  const suggestionsQuery = useQuery({
    queryKey: ['keyword-suggestions', projectId],
    queryFn: () => fetchKeywordSuggestions(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const countriesQuery = useQuery({
    queryKey: ['keyword-countries', projectId],
    queryFn: () => fetchKeywordCountries(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const countries = useMemo<KeywordCountryInfo[]>(() => {
    const list = countriesQuery.data?.countries ?? [];
    return list.length > 0 ? list : [FALLBACK_US_COUNTRY];
  }, [countriesQuery.data?.countries]);

  const filteredCountries = useMemo(() => {
    const needle = countryFilter.trim().toLowerCase();
    if (!needle) {
      return countries;
    }
    const matches = countries.filter(
      (c) =>
        c.label.toLowerCase().includes(needle) ||
        c.short_label.toLowerCase().includes(needle) ||
        c.iso_country.toLowerCase().includes(needle),
    );
    if (!matches.some((c) => c.code === locationCode)) {
      const active = countries.find((c) => c.code === locationCode);
      if (active) {
        return [active, ...matches];
      }
    }
    return matches;
  }, [countries, countryFilter, locationCode]);

  const selectedCountry = useMemo(
    () => countries.find((c) => c.code === locationCode) ?? countries[0] ?? FALLBACK_US_COUNTRY,
    [countries, locationCode],
  );

  const isGoogleAdsCountry = selectedCountry.provider === 'google_ads';
  const isWildcard = seedInput.includes('*');
  const isLocalized = selectedLocation !== null;
  const modeDisabled = isGoogleAdsCountry || isWildcard;
  const clickstreamDisabled = isGoogleAdsCountry || isLocalized;

  const availableLanguages = useMemo(() => {
    const langs =
      selectedCountry.languages.length > 0
        ? selectedCountry.languages
        : [selectedCountry.default_language || 'en'];
    return langs.includes(languageCode) ? langs : [languageCode, ...langs];
  }, [selectedCountry, languageCode]);

  // Debounce city/county search (300ms)
  useEffect(() => {
    const trimmed = locationQuery.trim();
    if (!trimmed || selectedLocation !== null) {
      setDebouncedLocationQuery('');
      return undefined;
    }
    const timer = setTimeout(() => {
      setDebouncedLocationQuery(trimmed);
    }, 300);
    return () => clearTimeout(timer);
  }, [locationQuery, selectedLocation]);

  const locationsQuery = useQuery({
    queryKey: ['keyword-locations', projectId, locationCode, debouncedLocationQuery],
    queryFn: ({ signal }) =>
      searchKeywordLocations(
        projectId,
        { location_code: locationCode, q: debouncedLocationQuery },
        { signal },
      ),
    enabled:
      isAuthenticated &&
      projectId.length > 0 &&
      debouncedLocationQuery.length > 0 &&
      selectedLocation === null,
    retry: false,
  });

  // Debounce live pre-flight estimate_only query when seedInput is non-empty
  useEffect(() => {
    if (estimateTimerRef.current !== null) {
      clearTimeout(estimateTimerRef.current);
      estimateTimerRef.current = null;
    }
    const trimmed = seedInput.trim();
    if (!trimmed) {
      setDebouncedEstimate(null);
      setLiveEstimate(null);
      setLiveEstimateCachedFree(false);
      setLiveEstimateLoading(false);
      return undefined;
    }
    estimateTimerRef.current = setTimeout(() => {
      estimateTimerRef.current = null;
      setDebouncedEstimate({ projectId, seed: trimmed });
    }, 300);
    return () => {
      if (estimateTimerRef.current !== null) {
        clearTimeout(estimateTimerRef.current);
        estimateTimerRef.current = null;
      }
    };
  }, [seedInput, projectId]);

  useEffect(() => {
    if (!isAuthenticated || !projectId || !debouncedEstimateSeed) {
      return undefined;
    }
    const seq = estimateSeqRef.current + 1;
    estimateSeqRef.current = seq;
    const controller = new AbortController();
    setLiveEstimateLoading(true);
    setLiveEstimateCachedFree(false);

    void researchKeywords(
      projectId,
      {
        keywords: [debouncedEstimateSeed],
        location_code: locationCode,
        language_code: languageCode,
        ...(selectedLocation ? { location_name: selectedLocation.location_name } : {}),
        result_limit: resultLimit,
        mode: isGoogleAdsCountry ? 'auto' : isWildcard ? 'suggestions' : mode,
        include_clickstream: !clickstreamDisabled && includeClickstream,
        group_keywords: !isGoogleAdsCountry && groupKeywords,
        estimate_only: true,
      },
      { signal: controller.signal },
    )
      .then((res) => {
        if (seq !== estimateSeqRef.current) {
          return;
        }
        if (isEstimateOnlyResponse(res)) {
          setLiveEstimate(res.estimate);
          setLiveEstimateCachedFree(false);
        } else {
          setLiveEstimate(null);
          setLiveEstimateCachedFree(res.cache_hit || res.estimated_cost_usd === 0);
        }
      })
      .catch(() => {
        if (seq === estimateSeqRef.current) {
          setLiveEstimate(null);
          setLiveEstimateCachedFree(false);
        }
      })
      .finally(() => {
        if (seq === estimateSeqRef.current) {
          setLiveEstimateLoading(false);
        }
      });

    return () => {
      controller.abort();
    };
  }, [
    isAuthenticated,
    projectId,
    debouncedEstimateSeed,
    locationCode,
    languageCode,
    selectedLocation,
    resultLimit,
    mode,
    isGoogleAdsCountry,
    isWildcard,
    clickstreamDisabled,
    includeClickstream,
    groupKeywords,
  ]);

  const generateSuggestionsMutation = useMutation({
    mutationFn: () => generateKeywordSuggestions(projectId, {}),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ['keyword-suggestions', projectId] });
    },
  });

  const researchMutation = useMutation({
    mutationFn: async () => {
      const trimmed = seedInput.trim();
      if (!trimmed) {
        throw new Error('Enter a seed keyword or wildcard pattern.');
      }
      // Cancel any queued estimate call before submitting paid research
      if (estimateTimerRef.current !== null) {
        clearTimeout(estimateTimerRef.current);
        estimateTimerRef.current = null;
      }
      estimateSeqRef.current += 1;

      const raw = await researchKeywords(projectId, {
        keywords: [trimmed],
        location_code: locationCode,
        language_code: languageCode,
        ...(selectedLocation ? { location_name: selectedLocation.location_name } : {}),
        result_limit: resultLimit,
        mode: isGoogleAdsCountry ? 'auto' : isWildcard ? 'suggestions' : mode,
        include_clickstream: !clickstreamDisabled && includeClickstream,
        group_keywords: !isGoogleAdsCountry && groupKeywords,
      });
      if (isEstimateOnlyResponse(raw)) {
        throw new Error('Unexpected estimate-only response.');
      }
      return {
        result: raw,
        meta: {
          locationCode,
          languageCode,
          displayArea:
            selectedLocation?.display_label ?? formatDisplayLocationName(raw.location_name),
        },
      };
    },
    onSuccess: ({ result, meta }) => {
      setResearchError(null);
      setSaveNotice(null);
      setSaveError(null);
      setResearchResult(result);
      setResultMarketMeta(meta);
      setSelectedKeywords(new Set());
    },
    onError: (err) => {
      if (err instanceof ApiError || err instanceof Error) {
        setResearchError(err.message);
      } else {
        setResearchError('Keyword research failed.');
      }
    },
  });

  const filteredRows = useMemo<KeywordResearchRow[]>(() => {
    const rows = researchResult?.rows ?? [];
    const includeTerms = parseCsvTermList(includeFilter).map((t) => t.toLowerCase());
    const excludeTerms = parseCsvTermList(excludeFilter).map((t) => t.toLowerCase());
    const minVol = parseOptionalInt(minVolFilter);
    const maxVol = parseOptionalInt(maxVolFilter);
    const minCpc = parseOptionalFloat(minCpcFilter);
    const maxCpc = parseOptionalFloat(maxCpcFilter);
    const minKd = parseOptionalInt(minKdFilter);
    const maxKd = parseOptionalInt(maxKdFilter);

    return rows.filter((row) => {
      const lower = row.keyword.toLowerCase();
      if (includeTerms.length > 0 && !includeTerms.every((t) => lower.includes(t))) {
        return false;
      }
      if (excludeTerms.some((t) => lower.includes(t))) {
        return false;
      }
      if (minVol !== undefined && (row.search_volume === null || row.search_volume < minVol)) {
        return false;
      }
      if (maxVol !== undefined && (row.search_volume === null || row.search_volume > maxVol)) {
        return false;
      }
      if (minCpc !== undefined && (row.cpc === null || row.cpc < minCpc)) {
        return false;
      }
      if (maxCpc !== undefined && (row.cpc === null || row.cpc > maxCpc)) {
        return false;
      }
      if (
        minKd !== undefined &&
        (row.keyword_difficulty === null || row.keyword_difficulty < minKd)
      ) {
        return false;
      }
      if (
        maxKd !== undefined &&
        (row.keyword_difficulty === null || row.keyword_difficulty > maxKd)
      ) {
        return false;
      }
      if (selectedIntents.size > 0 && !selectedIntents.has(row.intent || 'unknown')) {
        return false;
      }
      return true;
    });
  }, [
    researchResult?.rows,
    includeFilter,
    excludeFilter,
    minVolFilter,
    maxVolFilter,
    minCpcFilter,
    maxCpcFilter,
    minKdFilter,
    maxKdFilter,
    selectedIntents,
  ]);

  const selectedFilteredRows = useMemo(
    () => filteredRows.filter((row) => selectedKeywords.has(row.keyword)),
    [filteredRows, selectedKeywords],
  );

  const saveSelectedMutation = useMutation({
    mutationFn: async () => {
      if (!researchResult || !resultMarketMeta) {
        throw new Error('No research results available to save.');
      }
      const chosenRows = selectedFilteredRows;
      if (chosenRows.length === 0) {
        throw new Error('Select at least one keyword to save.');
      }
      const tags = parseCsvTermList(saveTagInput);

      const payload: SaveKeywordsInput = {
        keywords: chosenRows.map((row) => row.keyword),
        location_code: resultMarketMeta.locationCode,
        language_code: resultMarketMeta.languageCode,
        ...(tags.length > 0 ? { tags } : {}),
      };

      // CRITICAL (Review Focus #2): When localized === true, MUST OMIT metrics completely
      // so city/county local volumes NEVER pollute national keyword_metrics!
      if (!researchResult.localized) {
        payload.metrics = chosenRows.map((row) => ({
          keyword: row.keyword,
          location_code: resultMarketMeta.locationCode,
          language_code: resultMarketMeta.languageCode,
          search_volume: row.search_volume,
          cpc: row.cpc,
          competition: row.competition,
          keyword_difficulty: row.keyword_difficulty,
          intent: row.intent,
          monthly_searches: row.trend,
        }));
      }

      return saveKeywords(projectId, payload);
    },
    onSuccess: (res) => {
      setSaveError(null);
      setSaveNotice(`Saved ${res.saved_keyword_ids.length} keyword(s) to Saved Keywords.`);
      setSelectedKeywords(new Set());
      setSaveTagInput('');
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setSaveNotice(null);
      setSaveError(err instanceof Error ? err.message : 'Unable to save selected keywords.');
    },
  });

  function handleCountryChange(nextCodeRaw: string) {
    const nextCode = Number(nextCodeRaw);
    if (!Number.isInteger(nextCode)) {
      return;
    }
    setLocationCode(nextCode);
    const nextCountry = countries.find((c) => c.code === nextCode);
    if (nextCountry) {
      setLanguageCode(nextCountry.default_language || nextCountry.languages[0] || 'en');
      if (nextCountry.provider === 'google_ads') {
        setMode('auto');
        setIncludeClickstream(false);
        setGroupKeywords(false);
      }
    }
    setSelectedLocation(null);
    setLocationQuery('');
    setDebouncedLocationQuery('');
  }

  function handlePickLocation(entry: SerpLocationEntry) {
    setSelectedLocation(entry);
    setLocationQuery('');
    setDebouncedLocationQuery('');
    setIncludeClickstream(false);
  }

  function handleClearLocation() {
    setSelectedLocation(null);
    setLocationQuery('');
    setDebouncedLocationQuery('');
  }

  function handleResearchSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    researchMutation.mutate();
  }

  function handleToggleIntent(intent: string) {
    setSelectedIntents((prev) => {
      const next = new Set(prev);
      if (next.has(intent)) {
        next.delete(intent);
      } else {
        next.add(intent);
      }
      return next;
    });
  }

  const localizedAreaLabel = researchResult?.localized
    ? resultMarketMeta?.displayArea || formatDisplayLocationName(researchResult.location_name)
    : '';

  const allFilteredSelected =
    filteredRows.length > 0 && filteredRows.every((row) => selectedKeywords.has(row.keyword));

  const handleToggleSelectAll = useCallback(() => {
    if (allFilteredSelected) {
      setSelectedKeywords(new Set());
      return;
    }
    setSelectedKeywords(new Set(filteredRows.map((row) => row.keyword)));
  }, [allFilteredSelected, filteredRows]);

  const handleToggleSelectRow = useCallback((keyword: string) => {
    setSelectedKeywords((prev) => {
      const next = new Set(prev);
      if (next.has(keyword)) {
        next.delete(keyword);
      } else {
        next.add(keyword);
      }
      return next;
    });
  }, []);

  const columns = useMemo<ColumnDef<KeywordResearchRow>[]>(
    () => [
      {
        id: 'select',
        enableSorting: false,
        header: () => (
          <input
            type="checkbox"
            aria-label="Select all keywords"
            checked={allFilteredSelected}
            onChange={handleToggleSelectAll}
            className="h-4 w-4 rounded border-slate-300 text-slate-900"
          />
        ),
        cell: ({ row }) => (
          <input
            type="checkbox"
            aria-label={`Select ${row.original.keyword}`}
            checked={selectedKeywords.has(row.original.keyword)}
            onChange={() => handleToggleSelectRow(row.original.keyword)}
            className="h-4 w-4 rounded border-slate-300 text-slate-900"
          />
        ),
      },
      {
        accessorKey: 'keyword',
        header: 'Keyword',
        cell: ({ row }) => (
          <span className="font-medium text-slate-900">{row.original.keyword}</span>
        ),
      },
      {
        accessorKey: 'search_volume',
        header: localizedAreaLabel ? `Volume (${localizedAreaLabel})` : 'Volume',
        cell: ({ row }) => (
          <span className="font-mono text-xs text-slate-800">
            {formatVolume(row.original.search_volume)}
          </span>
        ),
      },
      {
        id: 'trend',
        enableSorting: false,
        header: '12m Trend',
        cell: ({ row }) => (
          <TrendSparkline points={row.original.trend} keyword={row.original.keyword} />
        ),
      },
      {
        accessorKey: 'cpc',
        header: localizedAreaLabel ? `CPC (${localizedAreaLabel})` : 'CPC',
        cell: ({ row }) => (
          <span className="font-mono text-xs text-slate-700">{formatCpc(row.original.cpc)}</span>
        ),
      },
      {
        accessorKey: 'competition',
        header: 'Comp.',
        cell: ({ row }) => (
          <span className="font-mono text-xs text-slate-700">
            {formatCompetition(row.original.competition)}
          </span>
        ),
      },
      {
        accessorKey: 'keyword_difficulty',
        header: 'KD',
        cell: ({ row }) => {
          const kd = row.original.keyword_difficulty;
          if (kd === null) {
            return <span className="text-xs text-slate-400">{EM_DASH}</span>;
          }
          return (
            <span
              className={[
                'inline-flex items-center rounded-full px-2 py-0.5 font-mono text-xs font-semibold ring-1 ring-inset',
                kdBadgeClass(kd),
              ].join(' ')}
            >
              {kd}
            </span>
          );
        },
      },
      {
        accessorKey: 'intent',
        header: 'Intent',
        cell: ({ row }) => (
          <span
            className={[
              'inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium capitalize ring-1 ring-inset',
              intentBadgeClass(row.original.intent),
            ].join(' ')}
          >
            {row.original.intent || 'unknown'}
          </span>
        ),
      },
      {
        id: 'serp',
        enableSorting: false,
        header: 'SERP',
        cell: ({ row }) => (
          <button
            type="button"
            aria-label={`Inspect SERP for ${row.original.keyword}`}
            onClick={() =>
              onInspectSerp({
                keyword: row.original.keyword,
                locationCode: resultMarketMeta?.locationCode ?? locationCode,
                languageCode: resultMarketMeta?.languageCode ?? languageCode,
                locationName: researchResult?.localized ? researchResult.location_name : undefined,
              })
            }
            className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
          >
            <Layers className="h-3.5 w-3.5" aria-hidden="true" />
            <span>SERP</span>
          </button>
        ),
      },
    ],
    [
      allFilteredSelected,
      handleToggleSelectAll,
      handleToggleSelectRow,
      selectedKeywords,
      localizedAreaLabel,
      resultMarketMeta,
      locationCode,
      languageCode,
      researchResult?.localized,
      researchResult?.location_name,
      onInspectSerp,
    ],
  );

  const table = useReactTable({
    data: filteredRows,
    columns,
    state: { sorting },
    onSortingChange: setSorting,
    getCoreRowModel: getCoreRowModel(),
    getSortedRowModel: getSortedRowModel(),
  });

  function handleExportCsv() {
    if (filteredRows.length === 0) {
      return;
    }
    const csv = buildResearchCsv(filteredRows, localizedAreaLabel || undefined);
    triggerCsvDownload(csv, 'keyword-research.csv');
  }

  const suggestions = suggestionsQuery.data?.suggestions ?? [];
  const canGenerateSuggestions = suggestionsQuery.data?.can_generate === true;

  return (
    <div className="space-y-5">
      {/* Suggested Seeds Bar (Zero-Cost) */}
      <section
        aria-label="Suggested seeds"
        className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <Sparkles className="h-4 w-4 text-slate-600" aria-hidden="true" />
            <h2 className="text-xs font-semibold tracking-wide text-slate-700 uppercase">
              Suggested Seeds ($0)
            </h2>
          </div>
          {canGenerateSuggestions && (
            <button
              type="button"
              disabled={generateSuggestionsMutation.isPending}
              onClick={() => generateSuggestionsMutation.mutate()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              {generateSuggestionsMutation.isPending && (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              )}
              <span>Generate Suggestions</span>
            </button>
          )}
        </div>

        {generateSuggestionsMutation.isError && (
          <p role="alert" className="mt-2 text-xs text-red-600">
            {generateSuggestionsMutation.error instanceof Error
              ? generateSuggestionsMutation.error.message
              : 'Unable to generate keyword suggestions.'}
          </p>
        )}

        {suggestions.length > 0 ? (
          <div className="mt-3 flex flex-wrap gap-2">
            {suggestions.map((item) => (
              <button
                key={`${item.keyword}-${item.reason}`}
                type="button"
                onClick={() => setSeedInput(item.keyword)}
                className="inline-flex items-center gap-1.5 rounded-full border border-slate-200 bg-slate-50 px-3 py-1 text-xs font-medium text-slate-800 hover:border-slate-400 hover:bg-slate-100"
              >
                <span>{item.keyword}</span>
                <span className="rounded-full bg-white px-1.5 py-0.5 text-[10px] font-semibold text-slate-500 ring-1 ring-slate-200 ring-inset">
                  {suggestionReasonLabel(item.reason)}
                </span>
              </button>
            ))}
          </div>
        ) : (
          <p className="mt-2 text-xs text-slate-500">
            No seed suggestions cached yet. Enter any B2B seed keyword or wildcard pattern below.
          </p>
        )}
      </section>

      {/* Search Card */}
      <form
        onSubmit={handleResearchSubmit}
        className="space-y-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
      >
        <div className="grid gap-4 lg:grid-cols-[1fr_auto]">
          <div>
            <label
              htmlFor="kw-seed-input"
              className="block text-xs font-semibold tracking-wide text-slate-600 uppercase"
            >
              Seed Keyword
            </label>
            <div className="relative mt-1.5">
              <Search
                className="pointer-events-none absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2 text-slate-400"
                aria-hidden="true"
              />
              <input
                id="kw-seed-input"
                type="text"
                value={seedInput}
                onChange={(event) => setSeedInput(event.target.value)}
                placeholder="Enter keyword or wildcard, e.g. best * for crm"
                className="block w-full rounded-lg border border-slate-300 py-2 pr-3 pl-9 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div className="flex flex-wrap items-end gap-2">
            {(liveEstimateLoading || liveEstimate || liveEstimateCachedFree) && (
              <span
                data-testid="research-estimate-pill"
                className={[
                  'inline-flex items-center gap-1.5 rounded-full px-3 py-1.5 font-mono text-xs font-medium ring-1 ring-inset',
                  liveEstimate &&
                  (liveEstimate.would_exceed_single_call || liveEstimate.would_exceed_daily)
                    ? 'bg-red-50 text-red-700 ring-red-600/20'
                    : 'bg-slate-100 text-slate-700 ring-slate-300/60',
                ].join(' ')}
              >
                {liveEstimateLoading ? (
                  <>
                    <Loader2 className="h-3 w-3 animate-spin" aria-hidden="true" />
                    <span>Estimating...</span>
                  </>
                ) : liveEstimate ? (
                  <span>
                    Est. {formatUsd(liveEstimate.estimated_usd)} ·{' '}
                    {formatUsd(liveEstimate.remaining_daily_usd)} left
                  </span>
                ) : (
                  <span>Est. $0.00 (cached)</span>
                )}
              </span>
            )}

            <button
              type="submit"
              disabled={researchMutation.isPending || seedInput.trim().length === 0}
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
            >
              {researchMutation.isPending ? (
                <>
                  <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
                  <span>Researching...</span>
                </>
              ) : (
                <>
                  <Search className="h-4 w-4" aria-hidden="true" />
                  <span>Research Keywords</span>
                </>
              )}
            </button>
          </div>
        </div>

        {/* Market, Local Location, Language, Limit & Mode */}
        <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-5">
          <div>
            <div className="flex items-center justify-between gap-1">
              <label
                htmlFor="kw-country-select"
                className="text-xs font-medium text-slate-700"
              >
                Country
              </label>
              <span
                data-testid="country-provider-pill"
                className={[
                  'rounded-full px-2 py-0.5 text-[10px] font-semibold ring-1 ring-inset',
                  isGoogleAdsCountry
                    ? 'bg-amber-50 text-amber-800 ring-amber-600/20'
                    : 'bg-emerald-50 text-emerald-700 ring-emerald-600/20',
                ].join(' ')}
              >
                {isGoogleAdsCountry ? 'Google Ads · No KD/Intent' : 'Labs'}
              </span>
            </div>
            {countries.length > 25 && (
              <input
                aria-label="Filter countries"
                type="text"
                value={countryFilter}
                onChange={(event) => setCountryFilter(event.target.value)}
                placeholder="Filter 211 countries..."
                className="mt-1 block w-full rounded-md border border-slate-200 px-2 py-1 text-xs text-slate-700 focus:border-slate-900 focus:outline-none"
              />
            )}
            <select
              id="kw-country-select"
              aria-label="Country"
              value={String(locationCode)}
              onChange={(event) => handleCountryChange(event.target.value)}
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-xs font-medium text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              {filteredCountries.map((country) => (
                <option key={country.code} value={String(country.code)}>
                  {country.label} ({country.short_label})
                </option>
              ))}
            </select>
          </div>

          <div className="relative">
            <label
              htmlFor="kw-local-location"
              className="block text-xs font-medium text-slate-700"
            >
              Local City / County
            </label>
            {selectedLocation ? (
              <div
                data-testid="selected-local-location-chip"
                className="mt-1 flex items-center justify-between gap-1.5 rounded-lg border border-sky-200 bg-sky-50 px-2.5 py-1.5 text-xs text-sky-900"
              >
                <span className="flex min-w-0 items-center gap-1 truncate">
                  <MapPin className="h-3.5 w-3.5 shrink-0 text-sky-600" aria-hidden="true" />
                  <span className="truncate">{selectedLocation.display_label}</span>
                </span>
                <button
                  type="button"
                  aria-label="Clear local location"
                  onClick={handleClearLocation}
                  className="rounded p-0.5 text-sky-700 hover:bg-sky-100"
                >
                  <X className="h-3.5 w-3.5" aria-hidden="true" />
                </button>
              </div>
            ) : (
              <>
                <input
                  id="kw-local-location"
                  aria-label="Local city or county"
                  type="text"
                  value={locationQuery}
                  onChange={(event) => setLocationQuery(event.target.value)}
                  placeholder="Optional city or county (e.g. Austin)"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-2.5 py-2 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                {debouncedLocationQuery.length > 0 && locationsQuery.isError && (
                  <p
                    role="alert"
                    data-testid="locations-error-alert"
                    className="mt-1 flex items-center gap-1 text-[11px] text-red-600"
                  >
                    <AlertCircle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                    <span>
                      {locationsQuery.error instanceof Error
                        ? locationsQuery.error.message
                        : 'Unable to search sub-country locations.'}
                    </span>
                  </p>
                )}
                {debouncedLocationQuery.length > 0 &&
                  (locationsQuery.data?.locations.length ?? 0) > 0 && (
                    <ul
                      role="listbox"
                      aria-label="Matching sub-country locations"
                      className="absolute right-0 left-0 z-20 mt-1 max-h-52 overflow-y-auto rounded-lg border border-slate-200 bg-white py-1 shadow-lg"
                    >
                      {locationsQuery.data?.locations.map((entry) => (
                        <li key={entry.location_name}>
                          <button
                            type="button"
                            onClick={() => handlePickLocation(entry)}
                            className="flex w-full items-center justify-between gap-2 px-3 py-1.5 text-left text-xs text-slate-800 hover:bg-slate-100"
                          >
                            <span className="truncate">{entry.display_label}</span>
                            <span className="shrink-0 rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-500">
                              {entry.location_type}
                            </span>
                          </button>
                        </li>
                      ))}
                    </ul>
                  )}
              </>
            )}
          </div>

          <div>
            <label
              htmlFor="kw-language-select"
              className="block text-xs font-medium text-slate-700"
            >
              Language
            </label>
            <select
              id="kw-language-select"
              aria-label="Language"
              value={languageCode}
              onChange={(event) => setLanguageCode(event.target.value)}
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-xs font-medium text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              {availableLanguages.map((code) => (
                <option key={code} value={code}>
                  {getLanguageLabel(code)} ({code})
                </option>
              ))}
            </select>
          </div>

          <div>
            <label
              htmlFor="kw-limit-select"
              className="block text-xs font-medium text-slate-700"
            >
              Result Limit
            </label>
            <select
              id="kw-limit-select"
              aria-label="Result limit"
              value={String(resultLimit)}
              onChange={(event) => setResultLimit(Number(event.target.value) as 150 | 300 | 500)}
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-xs font-medium text-slate-900 focus:border-slate-900 focus:outline-none"
            >
              {RESULT_LIMIT_OPTIONS.map((opt) => (
                <option key={opt} value={String(opt)}>
                  {opt} keywords
                </option>
              ))}
            </select>
          </div>

          <div>
            <label
              htmlFor="kw-mode-select"
              className="block text-xs font-medium text-slate-700"
            >
              Research Mode
            </label>
            <select
              id="kw-mode-select"
              aria-label="Research mode"
              value={isGoogleAdsCountry ? 'auto' : isWildcard ? 'suggestions' : mode}
              disabled={modeDisabled}
              title={
                isGoogleAdsCountry
                  ? 'Google Ads countries use automatic keyword discovery.'
                  : isWildcard
                    ? 'Wildcard queries always run in Suggestions mode.'
                    : 'Choose DataForSEO Labs discovery mode'
              }
              onChange={(event) => setMode(event.target.value as KeywordResearchMode)}
              className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-xs font-medium text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100 disabled:text-slate-500"
            >
              <option value="auto">Auto (Blended)</option>
              <option value="suggestions">Suggestions</option>
              <option value="ideas">Ideas</option>
              <option value="related">Related</option>
            </select>
          </div>
        </div>

        {/* Toggles */}
        <div className="flex flex-wrap items-center gap-5 border-t border-slate-100 pt-3">
          <label
            title={
              isGoogleAdsCountry
                ? 'Clickstream is unavailable on Google Ads countries.'
                : isLocalized
                  ? 'Clickstream is disabled when local city/county volumes are active.'
                  : 'Enable Clickstream-normalized search volumes (2x API cost).'
            }
            className="inline-flex items-center gap-2 text-xs font-medium text-slate-700"
          >
            <input
              type="checkbox"
              checked={!clickstreamDisabled && includeClickstream}
              disabled={clickstreamDisabled}
              onChange={(event) => setIncludeClickstream(event.target.checked)}
              className="h-4 w-4 rounded border-slate-300 text-slate-900 disabled:opacity-50"
            />
            <span>Clickstream (2x cost)</span>
          </label>

          <label className="inline-flex items-center gap-2 text-xs font-medium text-slate-700">
            <input
              type="checkbox"
              checked={!isGoogleAdsCountry && groupKeywords}
              disabled={isGoogleAdsCountry}
              onChange={(event) => setGroupKeywords(event.target.checked)}
              className="h-4 w-4 rounded border-slate-300 text-slate-900 disabled:opacity-50"
            />
            <span>Group close variants</span>
          </label>
        </div>

        {!clickstreamDisabled && includeClickstream && (
          <div
            data-testid="clickstream-cost-warning"
            className="flex items-center gap-2 rounded-lg border border-amber-300 bg-amber-50 px-3 py-2 text-xs text-amber-900"
          >
            <AlertTriangle className="h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
            <span>
              Clickstream enabled: upstream DataForSEO Labs requests bill at 2x standard cost.
            </span>
          </div>
        )}

        {researchError && (
          <div
            role="alert"
            className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{researchError}</span>
          </div>
        )}
      </form>

      {/* Results Area */}
      {researchResult && (
        <section className="space-y-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
          {/* Metadata & Bulk Save Toolbar */}
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <span className="font-semibold text-slate-900">
                {filteredRows.length} / {researchResult.rows.length} keywords
              </span>
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] text-slate-600">
                source: {researchResult.source}
              </span>
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] text-slate-600">
                {researchResult.provider}
              </span>
              {researchResult.localized && localizedAreaLabel && (
                <span className="rounded-full bg-sky-50 px-2 py-0.5 text-[11px] font-medium text-sky-700 ring-1 ring-sky-600/20 ring-inset">
                  Local: {localizedAreaLabel}
                </span>
              )}
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] text-slate-600">
                {researchResult.cache_hit ? 'Cache Hit ($0)' : formatUsd(researchResult.estimated_cost_usd)}
              </span>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              {selectedFilteredRows.length > 0 && (
                <input
                  aria-label="Tags for saved keywords"
                  type="text"
                  value={saveTagInput}
                  onChange={(event) => setSaveTagInput(event.target.value)}
                  placeholder="Optional tags (comma-separated)"
                  className="rounded-lg border border-slate-300 px-2.5 py-1.5 text-xs text-slate-800"
                />
              )}
              <button
                type="button"
                disabled={selectedFilteredRows.length === 0 || saveSelectedMutation.isPending}
                onClick={() => saveSelectedMutation.mutate()}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
              >
                {saveSelectedMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <BookmarkPlus className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>Save Selected ({selectedFilteredRows.length})</span>
              </button>
              <button
                type="button"
                disabled={filteredRows.length === 0}
                onClick={handleExportCsv}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
              >
                <Download className="h-3.5 w-3.5" aria-hidden="true" />
                <span>Export CSV</span>
              </button>
            </div>
          </div>

          {saveNotice && (
            <div
              role="status"
              className="flex items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-3 py-2 text-xs text-emerald-800"
            >
              <Check className="h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{saveNotice}</span>
            </div>
          )}

          {saveError && (
            <div
              role="alert"
              className="flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
            >
              <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{saveError}</span>
            </div>
          )}

          {/* Client-side Filters */}
          <div className="space-y-2.5 rounded-lg border border-slate-200 bg-slate-50 p-3">
            <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
              <input
                aria-label="Filter include terms"
                type="text"
                value={includeFilter}
                onChange={(event) => setIncludeFilter(event.target.value)}
                placeholder="Include terms (comma-separated)"
                className="rounded-md border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-800"
              />
              <input
                aria-label="Filter exclude terms"
                type="text"
                value={excludeFilter}
                onChange={(event) => setExcludeFilter(event.target.value)}
                placeholder="Exclude terms (comma-separated)"
                className="rounded-md border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-800"
              />
              <div className="grid grid-cols-2 gap-1.5">
                <input
                  aria-label="Minimum volume"
                  type="number"
                  min={0}
                  value={minVolFilter}
                  onChange={(event) => setMinVolFilter(event.target.value)}
                  placeholder="Min Vol"
                  className="rounded-md border border-slate-300 bg-white px-2 py-1.5 text-xs text-slate-800"
                />
                <input
                  aria-label="Maximum volume"
                  type="number"
                  min={0}
                  value={maxVolFilter}
                  onChange={(event) => setMaxVolFilter(event.target.value)}
                  placeholder="Max Vol"
                  className="rounded-md border border-slate-300 bg-white px-2 py-1.5 text-xs text-slate-800"
                />
              </div>
              <div className="grid grid-cols-2 gap-1.5">
                <input
                  aria-label="Minimum CPC"
                  type="number"
                  min={0}
                  step="0.01"
                  value={minCpcFilter}
                  onChange={(event) => setMinCpcFilter(event.target.value)}
                  placeholder="Min CPC"
                  className="rounded-md border border-slate-300 bg-white px-2 py-1.5 text-xs text-slate-800"
                />
                <input
                  aria-label="Maximum CPC"
                  type="number"
                  min={0}
                  step="0.01"
                  value={maxCpcFilter}
                  onChange={(event) => setMaxCpcFilter(event.target.value)}
                  placeholder="Max CPC"
                  className="rounded-md border border-slate-300 bg-white px-2 py-1.5 text-xs text-slate-800"
                />
              </div>
            </div>

            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-1.5">
                <span className="text-[11px] font-medium text-slate-500">Intent:</span>
                {INTENT_OPTIONS.map((intent) => {
                  const active = selectedIntents.has(intent);
                  return (
                    <button
                      key={intent}
                      type="button"
                      aria-pressed={active}
                      onClick={() => handleToggleIntent(intent)}
                      className={[
                        'rounded-full px-2.5 py-0.5 text-[11px] font-medium capitalize ring-1 ring-inset',
                        active
                          ? 'bg-slate-900 text-white ring-slate-900'
                          : 'bg-white text-slate-600 ring-slate-300 hover:bg-slate-100',
                      ].join(' ')}
                    >
                      {intent}
                    </button>
                  );
                })}
              </div>

              <div className="flex items-center gap-1.5">
                <input
                  aria-label="Minimum KD"
                  type="number"
                  min={0}
                  max={100}
                  value={minKdFilter}
                  onChange={(event) => setMinKdFilter(event.target.value)}
                  placeholder="Min KD"
                  className="w-20 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs text-slate-800"
                />
                <input
                  aria-label="Maximum KD"
                  type="number"
                  min={0}
                  max={100}
                  value={maxKdFilter}
                  onChange={(event) => setMaxKdFilter(event.target.value)}
                  placeholder="Max KD"
                  className="w-20 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs text-slate-800"
                />
              </div>
            </div>
          </div>

          {/* @tanstack/react-table Results Table */}
          <div className="overflow-x-auto rounded-lg border border-slate-200">
            <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
              <thead className="bg-slate-50">
                {table.getHeaderGroups().map((headerGroup) => (
                  <tr key={headerGroup.id}>
                    {headerGroup.headers.map((header) => {
                      const canSort = header.column.getCanSort();
                      return (
                        <th
                          key={header.id}
                          scope="col"
                          className="px-3 py-2.5 font-semibold text-slate-600"
                        >
                          {header.isPlaceholder ? null : canSort ? (
                            <button
                              type="button"
                              onClick={header.column.getToggleSortingHandler()}
                              className="inline-flex items-center gap-1 hover:text-slate-900"
                            >
                              {flexRender(header.column.columnDef.header, header.getContext())}
                              <ArrowUpDown className="h-3 w-3 text-slate-400" aria-hidden="true" />
                            </button>
                          ) : (
                            flexRender(header.column.columnDef.header, header.getContext())
                          )}
                        </th>
                      );
                    })}
                  </tr>
                ))}
              </thead>
              <tbody className="divide-y divide-slate-200 bg-white">
                {table.getRowModel().rows.length === 0 ? (
                  <tr>
                    <td colSpan={columns.length} className="px-4 py-8 text-center text-slate-500">
                      No keywords match your active filters.
                    </td>
                  </tr>
                ) : (
                  table.getRowModel().rows.map((row) => (
                    <tr key={row.id} className="hover:bg-slate-50/80">
                      {row.getVisibleCells().map((cell) => (
                        <td key={cell.id} className="px-3 py-2.5 align-middle">
                          {flexRender(cell.column.columnDef.cell, cell.getContext())}
                        </td>
                      ))}
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </section>
      )}
    </div>
  );
}
