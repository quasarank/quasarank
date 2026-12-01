import { useMutation, useQuery } from '@tanstack/react-query';
import { AlertCircle, DollarSign, Globe, Info, Loader2, Search } from 'lucide-react';
import { useMemo, useState, type FormEvent } from 'react';
import { Navigate, useParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import {
  estimateDomainOverview,
  fetchDomainOverview,
  fetchKeywordCountries,
  type DomainEstimateResponse,
  type DomainOverviewResponse,
  type DomainScope,
  type KeywordCountryInfo,
} from '../../lib/api';
import { DEFAULT_LANGUAGE, DEFAULT_LOCATION_CODE, getLanguageLabel } from '../../lib/markets';
import { RankedKeywordsTab } from './RankedKeywordsTab';
import { SerpCompetitorsTab } from './SerpCompetitorsTab';
import { TopPagesTab } from './TopPagesTab';
import {
  formatDomainApiError,
  formatDomainNumber,
  formatDomainTimestamp,
  formatDomainUSD,
  validateDomainTarget,
} from './domainValidation';

type DomainWorkbenchTab = 'ranked_keywords' | 'top_pages' | 'serp_competitors';

const FALLBACK_US_LABS_COUNTRY: KeywordCountryInfo = {
  code: DEFAULT_LOCATION_CODE,
  label: 'United States',
  short_label: 'US',
  iso_country: 'us',
  default_language: DEFAULT_LANGUAGE,
  provider: 'labs',
  languages: ['en', 'es'],
};

const SCOPE_OPTIONS: ReadonlyArray<{
  value: DomainScope;
  label: string;
  code: string;
  hint: string;
}> = [
  {
    value: 'subdomains',
    label: 'Domain + Subdomains',
    code: 'subdomains',
    hint: 'Apex domain and all subdomains',
  },
  {
    value: 'domain',
    label: 'Exact Host',
    code: 'domain',
    hint: 'Exact hostname only, excluding subdomains',
  },
  {
    value: 'subfolder',
    label: 'Subfolder',
    code: 'subfolder',
    hint: 'Requires a path prefix (e.g. example.com/blog)',
  },
  {
    value: 'exact_url',
    label: 'Exact URL',
    code: 'exact_url',
    hint: 'Single page path on the target host',
  },
];

const DATA_TABS: ReadonlyArray<{ id: DomainWorkbenchTab; label: string }> = [
  { id: 'ranked_keywords', label: 'Ranked Keywords' },
  { id: 'top_pages', label: 'Top Pages' },
  { id: 'serp_competitors', label: 'SERP Competitors' },
];

interface DomainWorkbenchProps {
  projectId: string;
  defaultDomain: string;
  defaultLocationCode: number;
  defaultLanguageCode: string;
  isAuthenticated: boolean;
}

function resolveLanguageForCountry(country: KeywordCountryInfo, preferred: string): string {
  if (preferred && country.languages.includes(preferred)) {
    return preferred;
  }
  return country.default_language || country.languages[0] || DEFAULT_LANGUAGE;
}

function DomainWorkbench({
  projectId,
  defaultDomain,
  defaultLocationCode,
  defaultLanguageCode,
  isAuthenticated,
}: DomainWorkbenchProps) {
  const [userTarget, setUserTarget] = useState<string | null>(null);
  const [scope, setScope] = useState<DomainScope>('subdomains');
  const [activeTab, setActiveTab] = useState<DomainWorkbenchTab>('ranked_keywords');
  const [userMarket, setUserMarket] = useState<{
    locationCode: number;
    languageCode: string;
  } | null>(null);
  const [submitValidationError, setSubmitValidationError] = useState<string | null>(null);

  const [estimateResp, setEstimateResp] = useState<DomainEstimateResponse | null>(null);
  const [estimateError, setEstimateError] = useState<{ code: string; message: string } | null>(
    null,
  );

  const [overviewResp, setOverviewResp] = useState<DomainOverviewResponse | null>(null);
  const [overviewError, setOverviewError] = useState<{ code: string; message: string } | null>(
    null,
  );

  const targetInput = userTarget ?? defaultDomain;

  // Zero-cost 211-country catalog query is the ONLY mount-time request; filtered strictly to Labs.
  const countriesQuery = useQuery({
    queryKey: ['keyword-countries', projectId],
    queryFn: () => fetchKeywordCountries(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const allCountries = useMemo<KeywordCountryInfo[]>(
    () => countriesQuery.data?.countries ?? [],
    [countriesQuery.data?.countries],
  );

  const labsCountries = useMemo<KeywordCountryInfo[]>(() => {
    const filtered = allCountries.filter((country) => country.provider === 'labs');
    return filtered.length > 0 ? filtered : [FALLBACK_US_LABS_COUNTRY];
  }, [allCountries]);

  // Decision D5: Snap non-Labs project default locations (e.g. Google-Ads-only Iceland 2352) to US (2840, en).
  const resolvedMarket = useMemo<{
    locationCode: number;
    languageCode: string;
    snappedFromLabel: string | null;
  }>(() => {
    if (userMarket !== null) {
      return {
        locationCode: userMarket.locationCode,
        languageCode: userMarket.languageCode,
        snappedFromLabel: null,
      };
    }

    const matchingLabs = labsCountries.find((country) => country.code === defaultLocationCode);
    if (matchingLabs) {
      return {
        locationCode: matchingLabs.code,
        languageCode: resolveLanguageForCountry(matchingLabs, defaultLanguageCode),
        snappedFromLabel: null,
      };
    }

    const usFallback =
      labsCountries.find((country) => country.code === DEFAULT_LOCATION_CODE) ??
      labsCountries[0] ??
      FALLBACK_US_LABS_COUNTRY;

    let snappedFromLabel: string | null = null;
    if (countriesQuery.isSuccess && defaultLocationCode && defaultLocationCode !== usFallback.code) {
      const original = allCountries.find((country) => country.code === defaultLocationCode);
      snappedFromLabel = original
        ? `${original.label} (${original.short_label})`
        : `market ${defaultLocationCode}`;
    }

    return {
      locationCode: usFallback.code,
      languageCode: usFallback.default_language || DEFAULT_LANGUAGE,
      snappedFromLabel,
    };
  }, [
    userMarket,
    labsCountries,
    allCountries,
    countriesQuery.isSuccess,
    defaultLocationCode,
    defaultLanguageCode,
  ]);

  const locationCode = resolvedMarket.locationCode;
  const languageCode = resolvedMarket.languageCode;
  const snappedFromLabel = resolvedMarket.snappedFromLabel;

  const selectedCountry = useMemo(
    () =>
      labsCountries.find((country) => country.code === locationCode) ??
      labsCountries[0] ??
      FALLBACK_US_LABS_COUNTRY,
    [labsCountries, locationCode],
  );

  const availableLanguages = useMemo(() => {
    const langs =
      selectedCountry.languages.length > 0
        ? selectedCountry.languages
        : [selectedCountry.default_language || DEFAULT_LANGUAGE];
    return langs.includes(languageCode) ? langs : [languageCode, ...langs];
  }, [selectedCountry, languageCode]);

  const liveValidation = useMemo(
    () => validateDomainTarget(targetInput, scope),
    [targetInput, scope],
  );

  const visibleValidationError =
    submitValidationError ??
    (targetInput.trim().length > 0 && !liveValidation.valid ? liveValidation.error : null);

  const estimateMutation = useMutation({
    mutationFn: (vars: {
      domain: string;
      scope: DomainScope;
      location_code: number;
      language_code: string;
    }) => estimateDomainOverview(projectId, vars),
    onSuccess: (data) => {
      setEstimateResp(data);
      setEstimateError(null);
    },
    onError: (err) => {
      setEstimateError(formatDomainApiError(err));
    },
  });

  const overviewMutation = useMutation({
    mutationFn: (vars: {
      domain: string;
      scope: DomainScope;
      location_code: number;
      language_code: string;
    }) => fetchDomainOverview(projectId, vars),
    onSuccess: (data) => {
      setOverviewResp(data);
      setOverviewError(null);
    },
    onError: (err) => {
      setOverviewError(formatDomainApiError(err));
    },
  });

  function handleTargetChange(nextValue: string) {
    setUserTarget(nextValue);
    setSubmitValidationError(null);
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleScopeChange(nextScope: DomainScope) {
    setScope(nextScope);
    setSubmitValidationError(null);
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleCountryChange(rawCode: string) {
    const nextCode = Number(rawCode);
    if (!Number.isInteger(nextCode)) {
      return;
    }
    const nextCountry = labsCountries.find((country) => country.code === nextCode);
    const nextLang = nextCountry
      ? nextCountry.default_language || nextCountry.languages[0] || DEFAULT_LANGUAGE
      : DEFAULT_LANGUAGE;
    setUserMarket({ locationCode: nextCode, languageCode: nextLang });
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleLanguageChange(nextLang: string) {
    setUserMarket({ locationCode, languageCode: nextLang });
    setEstimateResp(null);
    setEstimateError(null);
  }

  function handleEstimate() {
    const check = validateDomainTarget(targetInput, scope);
    if (!check.valid) {
      setSubmitValidationError(check.error);
      return;
    }
    setSubmitValidationError(null);
    setEstimateError(null);
    estimateMutation.mutate({
      domain: targetInput.trim(),
      scope,
      location_code: locationCode,
      language_code: languageCode,
    });
  }

  function handleAnalyzeSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const check = validateDomainTarget(targetInput, scope);
    if (!check.valid) {
      setSubmitValidationError(check.error);
      return;
    }
    setSubmitValidationError(null);
    setOverviewError(null);
    overviewMutation.mutate({
      domain: targetInput.trim(),
      scope,
      location_code: locationCode,
      language_code: languageCode,
    });
  }

  const domainWideTooltipText = overviewResp
    ? `domain_rank_overview aggregates the full domain (${overviewResp.domain}) while the Ranked Keywords and Top Pages tables below are filtered to your chosen scope (${overviewResp.scope}).`
    : '';

  return (
    <div data-testid="domain-route" className="mx-auto max-w-6xl space-y-6 px-6 py-8">
      <header className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <Globe className="h-5 w-5 text-slate-700" aria-hidden="true" />
            <h1 className="text-xl font-semibold text-slate-900">Domain Overview</h1>
          </div>
          <p className="mt-1 text-sm text-slate-600">
            Analyze B2B SaaS domain organic footprint, scoped ranked keywords, top organic pages,
            and SERP competitors across Labs markets with local USD budget controls.
          </p>
        </div>
        <span className="rounded-md border border-slate-200 bg-white px-2.5 py-1 font-mono text-[11px] text-slate-500">
          Project {projectId}
        </span>
      </header>

      {/* Search Card */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <form onSubmit={handleAnalyzeSubmit} noValidate className="space-y-4">
          <div className="flex flex-wrap items-end gap-3">
            <div className="min-w-64 flex-1">
              <label
                htmlFor="domain-target-input"
                className="block text-xs font-medium text-slate-700"
              >
                Target Domain or URL
              </label>
              <input
                id="domain-target-input"
                type="text"
                value={targetInput}
                onChange={(e) => handleTargetChange(e.target.value)}
                placeholder="example.com or example.com/blog"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 font-mono text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div className="w-56">
              <label
                htmlFor="domain-country-select"
                className="block text-xs font-medium text-slate-700"
              >
                Market (Labs)
              </label>
              <select
                id="domain-country-select"
                aria-label="Market (Labs)"
                value={String(locationCode)}
                onChange={(e) => handleCountryChange(e.target.value)}
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              >
                {labsCountries.map((country) => (
                  <option key={country.code} value={String(country.code)}>
                    {country.label} ({country.short_label})
                  </option>
                ))}
              </select>
            </div>

            {availableLanguages.length > 1 && (
              <div className="w-40">
                <label
                  htmlFor="domain-language-select"
                  className="block text-xs font-medium text-slate-700"
                >
                  Language
                </label>
                <select
                  id="domain-language-select"
                  aria-label="Language"
                  value={languageCode}
                  onChange={(e) => handleLanguageChange(e.target.value)}
                  className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
                >
                  {availableLanguages.map((code) => (
                    <option key={code} value={code}>
                      {getLanguageLabel(code)} ({code})
                    </option>
                  ))}
                </select>
              </div>
            )}

            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                data-testid="domain-estimate-btn"
                disabled={estimateMutation.isPending}
                onClick={handleEstimate}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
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
                data-testid="domain-analyze-btn"
                disabled={overviewMutation.isPending}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white shadow-xs hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {overviewMutation.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Search className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>{overviewMutation.isPending ? 'Analyzing...' : 'Analyze'}</span>
              </button>
            </div>
          </div>

          {countriesQuery.isError && (
            <div
              role="status"
              data-testid="labs-countries-fallback-notice"
              className="flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
              <span>
                Could not load the Labs market catalog. Defaulting to{' '}
                <span className="font-semibold">United States (US)</span>; you can still run
                estimates and analyses.
              </span>
            </div>
          )}

          {snappedFromLabel && (
            <div
              role="status"
              data-testid="labs-market-snap-hint"
              className="flex items-center gap-2 rounded-lg border border-sky-200 bg-sky-50 px-3 py-2 text-xs text-sky-900"
            >
              <Info className="h-4 w-4 shrink-0 text-sky-600" aria-hidden="true" />
              <span>
                Project default market <span className="font-semibold">{snappedFromLabel}</span> is
                not supported by DataForSEO Labs domain endpoints. Selected{' '}
                <span className="font-semibold">
                  {selectedCountry.label} ({selectedCountry.short_label})
                </span>{' '}
                automatically.
              </span>
            </div>
          )}

          {/* 4-Scope Selector */}
          <div>
            <div className="text-xs font-medium text-slate-600">Target Scope</div>
            <div
              role="radiogroup"
              aria-label="Target scope"
              className="mt-1.5 grid gap-2 sm:grid-cols-2 lg:grid-cols-4"
            >
              {SCOPE_OPTIONS.map((opt) => {
                const selected = scope === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    role="radio"
                    aria-checked={selected}
                    onClick={() => handleScopeChange(opt.value)}
                    className={`rounded-lg border px-3 py-2 text-left transition-colors ${
                      selected
                        ? 'border-slate-900 bg-slate-900 text-white'
                        : 'border-slate-200 bg-slate-50/70 text-slate-800 hover:bg-slate-100'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs font-semibold">{opt.label}</span>
                      <span
                        className={`font-mono text-[10px] ${
                          selected ? 'text-slate-300' : 'text-slate-500'
                        }`}
                      >
                        {opt.code}
                      </span>
                    </div>
                    <div
                      className={`mt-0.5 text-[11px] ${
                        selected ? 'text-slate-200' : 'text-slate-500'
                      }`}
                    >
                      {opt.hint}
                    </div>
                  </button>
                );
              })}
            </div>
          </div>

          {visibleValidationError && (
            <div
              role="alert"
              data-testid="domain-target-validation-error"
              className="flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
              <span>{visibleValidationError}</span>
            </div>
          )}

          {/* Pre-Flight USD Estimate Pill */}
          {estimateResp && (
            <div
              data-testid="domain-estimate-pill"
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
              data-testid="domain-estimate-error"
              className="flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
            >
              <AlertCircle className="h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
              <span>
                <span className="font-mono font-semibold">{estimateError.code}</span>:{' '}
                {estimateError.message}
              </span>
            </div>
          )}
        </form>
      </section>

      {overviewError && (
        <div
          role="alert"
          data-testid="domain-overview-error"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <div>
            <span className="font-mono font-semibold">{overviewError.code}</span>:{' '}
            <span>{overviewError.message}</span>
          </div>
        </div>
      )}

      {/* Overview Banner */}
      {overviewResp && (
        <section className="space-y-4" data-testid="domain-overview-section">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-sm font-semibold text-slate-900">
                Overview: <span className="font-mono">{overviewResp.display_target}</span>
              </h2>
              <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] font-medium text-slate-700">
                {overviewResp.scope}
              </span>
              {overviewResp.domain_wide && (
                <span className="group relative inline-flex items-center">
                  <span
                    data-testid="domain-wide-badge"
                    tabIndex={0}
                    title={domainWideTooltipText}
                    aria-describedby="domain-wide-tooltip"
                    className="inline-flex cursor-help items-center gap-1 rounded-full border border-amber-300 bg-amber-50 px-2.5 py-0.5 text-[11px] font-semibold text-amber-800"
                  >
                    <Info className="h-3 w-3 shrink-0 text-amber-600" aria-hidden="true" />
                    <span>Domain-wide</span>
                  </span>
                  <span
                    id="domain-wide-tooltip"
                    role="tooltip"
                    className="pointer-events-none absolute bottom-full left-1/2 z-20 mb-2 w-72 -translate-x-1/2 rounded-lg border border-slate-700 bg-slate-900 px-3 py-2 text-[11px] font-normal text-white opacity-0 shadow-md transition-opacity group-focus-within:opacity-100 group-hover:opacity-100"
                  >
                    {domainWideTooltipText}
                  </span>
                </span>
              )}
              {overviewResp.cache_hit && (
                <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                  Cached
                </span>
              )}
              <span className="font-mono text-[11px] text-slate-500">
                Fetched {formatDomainTimestamp(overviewResp.fetched_at)}
              </span>
            </div>
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <div
              data-testid="kpi-organic-traffic"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-xs font-medium text-slate-500">Organic Traffic (ETV)</div>
              <div className="mt-1.5 font-mono text-2xl font-semibold text-slate-900">
                {formatDomainNumber(overviewResp.organic_traffic)}
              </div>
            </div>

            <div
              data-testid="kpi-organic-keywords"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="text-xs font-medium text-slate-500">Organic Keywords</div>
              <div className="mt-1.5 font-mono text-2xl font-semibold text-slate-900">
                {formatDomainNumber(overviewResp.organic_keywords)}
              </div>
            </div>
          </div>

          {!overviewResp.has_data && (
            <div
              role="status"
              className="flex items-center gap-2 rounded-lg border border-slate-200 bg-slate-50 px-3.5 py-2 text-xs text-slate-600"
            >
              <Info className="h-4 w-4 shrink-0 text-slate-500" aria-hidden="true" />
              <span>
                No ranked organic overview metrics were returned for{' '}
                <span className="font-mono">{overviewResp.domain}</span> in this market.
              </span>
            </div>
          )}
        </section>
      )}

      {/* Three Data Tabs */}
      <section className="space-y-4">
        <div
          role="tablist"
          aria-label="Domain intelligence views"
          className="flex flex-wrap gap-1 border-b border-slate-200"
        >
          {DATA_TABS.map((tab) => {
            const active = activeTab === tab.id;
            return (
              <button
                key={tab.id}
                id={`domain-tab-${tab.id}`}
                type="button"
                role="tab"
                aria-selected={active}
                aria-controls={`domain-tabpanel-${tab.id}`}
                onClick={() => setActiveTab(tab.id)}
                className={`-mb-px border-b-2 px-4 py-2.5 text-xs font-semibold transition-colors ${
                  active
                    ? 'border-slate-900 text-slate-900'
                    : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700'
                }`}
              >
                {tab.label}
              </button>
            );
          })}
        </div>

        <div
          id="domain-tabpanel-ranked_keywords"
          role="tabpanel"
          aria-labelledby="domain-tab-ranked_keywords"
          hidden={activeTab !== 'ranked_keywords'}
        >
          <RankedKeywordsTab
            projectId={projectId}
            target={targetInput}
            scope={scope}
            locationCode={locationCode}
            languageCode={languageCode}
            targetValid={liveValidation.valid}
          />
        </div>
        <div
          id="domain-tabpanel-top_pages"
          role="tabpanel"
          aria-labelledby="domain-tab-top_pages"
          hidden={activeTab !== 'top_pages'}
        >
          <TopPagesTab
            projectId={projectId}
            target={targetInput}
            scope={scope}
            locationCode={locationCode}
            languageCode={languageCode}
            targetValid={liveValidation.valid}
          />
        </div>
        <div
          id="domain-tabpanel-serp_competitors"
          role="tabpanel"
          aria-labelledby="domain-tab-serp_competitors"
          hidden={activeTab !== 'serp_competitors'}
        >
          <SerpCompetitorsTab
            projectId={projectId}
            defaultDomain={defaultDomain}
            locationCode={locationCode}
            languageCode={languageCode}
          />
        </div>
      </section>
    </div>
  );
}

export function DomainPage() {
  const { projectId } = useParams<{ projectId: string }>();
  const { activeProject, projects, isAuthenticated } = useWorkspace();

  const resolvedProjectId = projectId ?? '';
  if (!resolvedProjectId) {
    return <Navigate to="/projects" replace />;
  }

  const routeProject =
    projects.find((project) => project.id === resolvedProjectId) ??
    (activeProject?.id === resolvedProjectId ? activeProject : null);

  return (
    <DomainWorkbench
      key={resolvedProjectId}
      projectId={resolvedProjectId}
      defaultDomain={routeProject?.domain ?? ''}
      defaultLocationCode={routeProject?.location_code ?? DEFAULT_LOCATION_CODE}
      defaultLanguageCode={routeProject?.default_language ?? DEFAULT_LANGUAGE}
      isAuthenticated={isAuthenticated}
    />
  );
}
