import {
  AlertCircle,
  AlertTriangle,
  BarChart3,
  ChevronDown,
  ChevronRight,
  Database,
  DollarSign,
  ExternalLink,
  Info,
  Link2,
  Loader2,
  Search,
  ShieldAlert,
} from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  ApiError,
  UnauthorizedError,
  runAIVisBrandLookup,
  type AIVisBrandLookupPlatformResult,
  type AIVisBrandLookupResponse,
  type AIVisBrandLookupScope,
  type AIVisBrandLookupTopPage,
  type AIVisBrandLookupTopQuery,
} from '../../lib/api';
import { isSafeHttpUrl } from './AnswerEvidenceDrawer';

const MAX_QUERY_LENGTH = 250;
const MAX_COMPETITORS = 5;
const COST_WITHOUT_COMPETITORS_USD = 0.804;
const COST_WITH_COMPETITORS_USD = 1.006;

const REJECTED_PRIVATE_SUFFIXES = [
  '.localhost',
  '.local',
  '.internal',
  '.localdomain',
  '.home.arpa',
] as const;

const HOST_LABEL_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const IPV4_PATTERN = /^\d{1,3}(?:\.\d{1,3}){3}$/;
const TLD_PATTERN = /^(?:[a-z]{2,}|xn--[a-z0-9-]{2,})$/;

const SCOPE_OPTIONS: readonly { value: AIVisBrandLookupScope; label: string }[] = [
  { value: 'subdomains', label: 'Subdomains' },
  { value: 'domain', label: 'Domain' },
  { value: 'subfolder', label: 'Subfolder' },
  { value: 'exact_url', label: 'Exact URL' },
];

const SOV_BAR_COLORS = [
  'bg-slate-900',
  'bg-blue-600',
  'bg-emerald-600',
  'bg-violet-600',
  'bg-amber-500',
  'bg-rose-500',
] as const;

export interface ClientDetectedTarget {
  type: 'domain' | 'keyword';
  normalizedValue: string;
  hasNonRootPath: boolean;
}

function isValidPublicHost(host: string): boolean {
  if (host.length === 0 || host.length > 253) {
    return false;
  }
  if (IPV4_PATTERN.test(host) || host === 'localhost') {
    return false;
  }
  for (const suffix of REJECTED_PRIVATE_SUFFIXES) {
    if (host.endsWith(suffix)) {
      return false;
    }
  }
  const labels = host.split('.');
  if (labels.length < 2) {
    return false;
  }
  for (const label of labels) {
    if (!HOST_LABEL_PATTERN.test(label)) {
      return false;
    }
  }
  const tld = labels[labels.length - 1] ?? '';
  return TLD_PATTERN.test(tld);
}

/**
 * Mirrors backend aivis.DetectTarget classification: non-empty, zero whitespace,
 * contains ".", and parses as a valid http(s) public hostname/URL -> "domain";
 * otherwise "keyword".
 */
export function detectBrandLookupTarget(raw: string): ClientDetectedTarget {
  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return { type: 'keyword', normalizedValue: '', hasNonRootPath: false };
  }
  if (/\s/.test(trimmed) || !trimmed.includes('.')) {
    return { type: 'keyword', normalizedValue: trimmed.toLowerCase(), hasNonRootPath: false };
  }

  let candidate = trimmed;
  let afterScheme = trimmed;
  const schemeIdx = trimmed.indexOf('://');
  if (schemeIdx >= 0) {
    const scheme = trimmed.slice(0, schemeIdx).toLowerCase();
    if (scheme !== 'http' && scheme !== 'https') {
      return { type: 'keyword', normalizedValue: trimmed.toLowerCase(), hasNonRootPath: false };
    }
    afterScheme = trimmed.slice(schemeIdx + 3);
  } else {
    candidate = `https://${trimmed}`;
  }

  const authorityEnd = afterScheme.search(/[/?#]/);
  const rawAuthority = authorityEnd >= 0 ? afterScheme.slice(0, authorityEnd) : afterScheme;
  if (
    rawAuthority.includes('@') ||
    rawAuthority.includes(':') ||
    rawAuthority.includes('[') ||
    rawAuthority.includes(']')
  ) {
    return { type: 'keyword', normalizedValue: trimmed.toLowerCase(), hasNonRootPath: false };
  }

  try {
    const parsed = new URL(candidate);
    if (parsed.username !== '' || parsed.password !== '' || parsed.port !== '') {
      return { type: 'keyword', normalizedValue: trimmed.toLowerCase(), hasNonRootPath: false };
    }
    const urlHost = parsed.hostname.toLowerCase().trim().replace(/\.$/, '');
    const bareHost = urlHost.startsWith('www.') ? urlHost.slice(4) : urlHost;
    if (!isValidPublicHost(urlHost) || !isValidPublicHost(bareHost)) {
      return { type: 'keyword', normalizedValue: trimmed.toLowerCase(), hasNonRootPath: false };
    }
    const normPath = parsed.pathname.replace(/\/+$/, '');
    const hasNonRootPath = normPath.length > 0 && normPath !== '/';
    return {
      type: 'domain',
      normalizedValue: bareHost,
      hasNonRootPath,
    };
  } catch {
    return { type: 'keyword', normalizedValue: trimmed.toLowerCase(), hasNonRootPath: false };
  }
}

function formatPlatformLabel(platform: string): string {
  switch (platform) {
    case 'chat_gpt':
      return 'ChatGPT (US-en)';
    case 'google':
      return 'Google AI Overview';
    default:
      return platform;
  }
}

function formatApiError(err: unknown, fallback: string): string {
  if (err instanceof ApiError) {
    return err.code ? `${err.code}: ${err.message}` : err.message;
  }
  if (err instanceof Error && err.message.trim().length > 0) {
    return err.message;
  }
  return fallback;
}

function parseCompetitorEntries(raw: string): string[] {
  return raw
    .split(',')
    .map((entry) => entry.trim())
    .filter((entry) => entry.length > 0);
}

interface FlattenedPageRow {
  platform: string;
  page: AIVisBrandLookupTopPage;
}

interface FlattenedQueryRow {
  platform: string;
  query: AIVisBrandLookupTopQuery;
}

export interface BrandLookupTabProps {
  projectId: string;
  defaultDomain?: string;
}

export function BrandLookupTab({ projectId, defaultDomain }: BrandLookupTabProps) {
  const [queryInput, setQueryInput] = useState(defaultDomain ?? '');
  const [scope, setScope] = useState<AIVisBrandLookupScope>('subdomains');
  const [competitorsInput, setCompetitorsInput] = useState('');

  const [validationError, setValidationError] = useState<string | null>(null);
  const [apiError, setApiError] = useState<string | null>(null);
  const [estimating, setEstimating] = useState(false);
  const [estimateNote, setEstimateNote] = useState<{
    costUsd: number;
    cacheHit: boolean;
  } | null>(null);
  const [lookingUp, setLookingUp] = useState(false);
  const [response, setResponse] = useState<AIVisBrandLookupResponse | null>(null);
  const [expandedPageRows, setExpandedPageRows] = useState<Set<string>>(() => new Set());

  const queryTouchedRef = useRef(false);
  const scopeTouchedRef = useRef(false);
  const defaultDomainRef = useRef(defaultDomain ?? '');
  defaultDomainRef.current = defaultDomain ?? '';

  const projectGenRef = useRef(0);
  const lookupOpGenRef = useRef(0);

  useEffect(() => {
    projectGenRef.current += 1;
    queryTouchedRef.current = false;
    scopeTouchedRef.current = false;
    setQueryInput(defaultDomainRef.current);
    setScope('subdomains');
    setCompetitorsInput('');
    setValidationError(null);
    setApiError(null);
    setEstimating(false);
    setEstimateNote(null);
    setLookingUp(false);
    setResponse(null);
    setExpandedPageRows(new Set());

    return () => {
      projectGenRef.current += 1;
    };
  }, [projectId]);

  useEffect(() => {
    if (!queryTouchedRef.current && defaultDomain) {
      setQueryInput(defaultDomain);
    }
  }, [defaultDomain]);

  const detectedTarget = useMemo(() => detectBrandLookupTarget(queryInput), [queryInput]);
  const isDomainQuery = detectedTarget.type === 'domain';

  useEffect(() => {
    if (!isDomainQuery || scopeTouchedRef.current) {
      return;
    }
    setScope(detectedTarget.hasNonRootPath ? 'subfolder' : 'subdomains');
  }, [isDomainQuery, detectedTarget.hasNonRootPath]);

  const parsedCompetitors = useMemo(
    () => parseCompetitorEntries(competitorsInput),
    [competitorsInput],
  );

  const plannedEstimateUsd =
    parsedCompetitors.length > 0 ? COST_WITH_COMPETITORS_USD : COST_WITHOUT_COMPETITORS_USD;

  const validateForm = (): string | null => {
    const trimmedQuery = queryInput.trim();
    if (trimmedQuery.length === 0) {
      return 'Enter a brand name or domain to look up.';
    }
    if (trimmedQuery.length > MAX_QUERY_LENGTH) {
      return `Query must be ${MAX_QUERY_LENGTH} characters or fewer.`;
    }
    if (
      isDomainQuery &&
      (scope === 'subfolder' || scope === 'exact_url') &&
      !detectedTarget.hasNonRootPath
    ) {
      return 'Subfolder and Exact URL scopes require a non-root URL path (for example, acme.io/blog).';
    }
    if (parsedCompetitors.length > MAX_COMPETITORS) {
      return `Enter at most ${MAX_COMPETITORS} competitors.`;
    }
    for (const comp of parsedCompetitors) {
      if (comp.length > MAX_QUERY_LENGTH) {
        return `Each competitor must be ${MAX_QUERY_LENGTH} characters or fewer.`;
      }
      const detectedComp = detectBrandLookupTarget(comp);
      if (
        detectedTarget.normalizedValue.length > 0 &&
        detectedComp.normalizedValue === detectedTarget.normalizedValue
      ) {
        return `Competitor "${comp}" matches the target query. Remove self-matches before looking up.`;
      }
    }
    return null;
  };

  const implicitDefaultScope: AIVisBrandLookupScope = detectedTarget.hasNonRootPath
    ? 'subfolder'
    : 'subdomains';

  const buildPayload = (estimateOnly?: boolean) => {
    const includeExplicitScope =
      isDomainQuery && scopeTouchedRef.current && scope !== implicitDefaultScope;
    return {
      query: queryInput.trim(),
      ...(parsedCompetitors.length > 0 ? { competitors: parsedCompetitors } : {}),
      ...(includeExplicitScope ? { scope } : {}),
      ...(estimateOnly !== undefined ? { estimate_only: estimateOnly } : {}),
    };
  };

  const handleEstimate = async () => {
    const errMsg = validateForm();
    if (errMsg) {
      setValidationError(errMsg);
      return;
    }
    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++lookupOpGenRef.current;

    setValidationError(null);
    setApiError(null);
    setLookingUp(false);
    setEstimating(true);
    try {
      const res = await runAIVisBrandLookup(targetProjectId, buildPayload(true));
      if (projectGenRef.current !== projGen || lookupOpGenRef.current !== opGen) {
        return;
      }
      setEstimateNote({
        costUsd: res.estimated_cost_usd,
        cacheHit: res.cache_hit,
      });
    } catch (err) {
      if (projectGenRef.current !== projGen || lookupOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setApiError(formatApiError(err, 'Unable to estimate brand lookup cost.'));
      }
    } finally {
      if (projectGenRef.current === projGen && lookupOpGenRef.current === opGen) {
        setEstimating(false);
      }
    }
  };

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const errMsg = validateForm();
    if (errMsg) {
      setValidationError(errMsg);
      return;
    }
    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++lookupOpGenRef.current;

    setValidationError(null);
    setApiError(null);
    setEstimating(false);
    setEstimateNote(null);
    setLookingUp(true);
    try {
      const res = await runAIVisBrandLookup(targetProjectId, buildPayload());
      if (projectGenRef.current !== projGen || lookupOpGenRef.current !== opGen) {
        return;
      }
      setResponse(res);
      setEstimateNote(null);
      setExpandedPageRows(new Set());
    } catch (err) {
      if (projectGenRef.current !== projGen || lookupOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setApiError(formatApiError(err, 'Brand lookup failed.'));
      }
    } finally {
      if (projectGenRef.current === projGen && lookupOpGenRef.current === opGen) {
        setLookingUp(false);
      }
    }
  };

  const toggleSamplePrompts = (rowKey: string) => {
    setExpandedPageRows((prev) => {
      const next = new Set(prev);
      if (next.has(rowKey)) {
        next.delete(rowKey);
      } else {
        next.add(rowKey);
      }
      return next;
    });
  };

  const result = response?.result ?? null;
  const chatGPTPlatform: AIVisBrandLookupPlatformResult | undefined = result?.per_platform.find(
    (p) => p.platform === 'chat_gpt',
  );
  const googlePlatform: AIVisBrandLookupPlatformResult | undefined = result?.per_platform.find(
    (p) => p.platform === 'google',
  );

  const platformErrors = useMemo(() => {
    if (!result) {
      return [];
    }
    return result.per_platform
      .filter((p) => Boolean(p.error && p.error.trim().length > 0))
      .map((p) => ({
        platform: p.platform,
        message: p.error ?? '',
      }));
  }, [result]);

  const flattenedPages = useMemo<FlattenedPageRow[]>(() => {
    if (!result) {
      return [];
    }
    const rows: FlattenedPageRow[] = [];
    for (const p of result.per_platform) {
      for (const page of p.top_pages) {
        rows.push({ platform: p.platform, page });
      }
    }
    return rows;
  }, [result]);

  const flattenedQueries = useMemo<FlattenedQueryRow[]>(() => {
    if (!result) {
      return [];
    }
    const rows: FlattenedQueryRow[] = [];
    for (const p of result.per_platform) {
      for (const q of p.top_queries) {
        rows.push({ platform: p.platform, query: q });
      }
    }
    return rows;
  }, [result]);

  return (
    <div className="space-y-6" data-testid="brand-lookup-tab">
      {/* Lookup Form */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="mb-4">
          <h2 className="text-sm font-semibold text-slate-900">Brand Lookup</h2>
          <p className="mt-0.5 text-xs text-slate-500">
            Inspect stateless AI-search mentions, Share of Voice, top cited pages, and top buyer
            queries across ChatGPT (US-en) and Google AI Overviews.
          </p>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="grid grid-cols-1 gap-4 md:grid-cols-12">
            {/* Brand / Domain Query Input */}
            <div className="md:col-span-6">
              <div className="flex items-center justify-between gap-2">
                <label
                  htmlFor="brand-lookup-query"
                  className="block text-xs font-semibold text-slate-700"
                >
                  Brand or Domain
                </label>
                {queryInput.trim().length > 0 && (
                  <span
                    data-testid="brand-lookup-target-type"
                    className={[
                      'rounded-full px-2 py-0.5 text-[10px] font-semibold',
                      isDomainQuery
                        ? 'bg-blue-50 text-blue-700'
                        : 'bg-slate-100 text-slate-600',
                    ].join(' ')}
                  >
                    Detected: {isDomainQuery ? 'Domain' : 'Keyword'}
                  </span>
                )}
              </div>
              <input
                id="brand-lookup-query"
                type="text"
                maxLength={MAX_QUERY_LENGTH}
                value={queryInput}
                onChange={(e) => {
                  const nextValue = e.target.value;
                  const nextDetected = detectBrandLookupTarget(nextValue);
                  queryTouchedRef.current = true;
                  scopeTouchedRef.current = false;
                  setQueryInput(nextValue);
                  setScope(nextDetected.hasNonRootPath ? 'subfolder' : 'subdomains');
                  if (estimating) {
                    lookupOpGenRef.current += 1;
                    setEstimating(false);
                  }
                  setEstimateNote(null);
                  if (validationError) {
                    setValidationError(null);
                  }
                }}
                placeholder="acme.io, acme.io/blog, or B2B workflow automation"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 placeholder:text-slate-400 focus:border-slate-900 focus:outline-none"
              />
            </div>

            {/* Research Scope Selector */}
            <div className="md:col-span-3">
              <label
                htmlFor="brand-lookup-scope"
                className="block text-xs font-semibold text-slate-700"
              >
                Research Scope
              </label>
              <select
                id="brand-lookup-scope"
                value={scope}
                disabled={!isDomainQuery}
                title={!isDomainQuery ? 'Scopes apply to domain lookups' : undefined}
                onChange={(e) => {
                  scopeTouchedRef.current = true;
                  setScope(e.target.value as AIVisBrandLookupScope);
                  if (estimating) {
                    lookupOpGenRef.current += 1;
                    setEstimating(false);
                  }
                  setEstimateNote(null);
                  if (validationError) {
                    setValidationError(null);
                  }
                }}
                className="mt-1.5 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none disabled:cursor-not-allowed disabled:bg-slate-100 disabled:text-slate-400"
              >
                {SCOPE_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>

            {/* Competitors Input */}
            <div className="md:col-span-3">
              <label
                htmlFor="brand-lookup-competitors"
                className="block text-xs font-semibold text-slate-700"
              >
                Competitors (up to {MAX_COMPETITORS})
              </label>
              <input
                id="brand-lookup-competitors"
                type="text"
                value={competitorsInput}
                onChange={(e) => {
                  setCompetitorsInput(e.target.value);
                  if (estimating) {
                    lookupOpGenRef.current += 1;
                    setEstimating(false);
                  }
                  setEstimateNote(null);
                  if (validationError) {
                    setValidationError(null);
                  }
                }}
                placeholder="rival.io, peer.com"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 placeholder:text-slate-400 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          {estimateNote && (
            <div
              data-testid="brand-lookup-server-estimate"
              className="flex flex-wrap items-center gap-3 rounded-lg border border-slate-200 bg-slate-50 px-3.5 py-2 text-xs text-slate-700"
            >
              <span className="font-semibold text-slate-900">
                Pre-flight Estimate: ${estimateNote.costUsd.toFixed(3)}
              </span>
              {estimateNote.cacheHit && (
                <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-800">
                  24h Cache Hit ($0.000)
                </span>
              )}
            </div>
          )}

          {(validationError || apiError) && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{validationError ?? apiError}</span>
            </div>
          )}

          <div className="flex flex-wrap items-center justify-end gap-2">
            <button
              type="button"
              onClick={handleEstimate}
              disabled={estimating || lookingUp || queryInput.trim().length === 0}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
            >
              {estimating ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              ) : (
                <DollarSign className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Estimate Cost</span>
            </button>

            <button
              type="submit"
              disabled={lookingUp || queryInput.trim().length === 0}
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
            >
              {lookingUp ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              ) : (
                <Search className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Lookup</span>
              <span
                data-testid="brand-lookup-cost-estimate"
                className="rounded bg-white/15 px-1.5 py-0.5 font-mono text-[11px]"
              >
                Est. ${plannedEstimateUsd.toFixed(3)}
              </span>
            </button>
          </div>
        </form>
      </section>

      {/* Results */}
      {result && response && (
        <div className="space-y-6">
          {/* Header Meta */}
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-slate-500">
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-semibold text-slate-900">{result.display_target}</span>
              <span className="rounded bg-slate-100 px-2 py-0.5 text-[11px] font-medium capitalize text-slate-700">
                {result.target_type}
              </span>
              {result.scope && (
                <span className="rounded bg-slate-100 px-2 py-0.5 font-mono text-[11px] text-slate-600">
                  scope: {result.scope}
                </span>
              )}
              <span className="font-mono text-[11px]">
                Market: {result.location_code} / {result.language_code}
              </span>
            </div>
            <div className="flex items-center gap-2">
              {response.cache_hit && (
                <span className="inline-flex items-center gap-1 rounded-full border border-emerald-200 bg-emerald-50 px-2.5 py-0.5 text-[11px] font-medium text-emerald-800">
                  <Database className="h-3 w-3" aria-hidden="true" />
                  <span>24h Cache Hit</span>
                </span>
              )}
              <span className="font-mono text-[11px]">
                Est. Cost: ${response.estimated_cost_usd.toFixed(3)}
              </span>
            </div>
          </div>

          {/* Domain-Level Disclosure Banner */}
          {result.aggregates_are_domain_level && (
            <div
              role="note"
              data-testid="domain-level-disclosure"
              className="flex items-start gap-2.5 rounded-xl border border-blue-200 bg-blue-50 px-4 py-3 text-xs text-blue-900"
            >
              <Info className="mt-0.5 h-4 w-4 shrink-0 text-blue-600" aria-hidden="true" />
              <span>
                Aggregate mention KPIs and Share of Voice reflect domain-level visibility for{' '}
                <span className="font-semibold">{result.target_value}</span>; Top Cited Pages and
                Top Queries below are filtered strictly to{' '}
                <span className="font-mono font-semibold">{result.display_target}</span>.
              </span>
            </div>
          )}

          {/* Partial Platform Error Warnings */}
          {platformErrors.length > 0 && (
            <div
              role="status"
              className="space-y-1 rounded-xl border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
            >
              {platformErrors.map((pe) => (
                <div key={pe.platform} className="flex items-start gap-2">
                  <AlertTriangle
                    className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600"
                    aria-hidden="true"
                  />
                  <span>
                    <strong className="font-semibold">{formatPlatformLabel(pe.platform)}:</strong>{' '}
                    {pe.message}
                  </span>
                </div>
              ))}
            </div>
          )}

          {/* 3 KPI Cards */}
          <section className="grid grid-cols-1 gap-4 md:grid-cols-3">
            <div
              data-testid="kpi-total-mentions"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <p className="text-xs font-medium text-slate-500">Total Mentions</p>
              <p className="mt-1.5 font-mono text-2xl font-semibold text-slate-900">
                {result.total_mentions !== null ? result.total_mentions.toLocaleString() : 'No data'}
              </p>
              <p className="mt-1 text-[11px] text-slate-500">
                Combined across platforms included for this market.
              </p>
            </div>

            <div
              data-testid="kpi-chatgpt-mentions"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <p className="text-xs font-medium text-slate-500">ChatGPT (US-en) Mentions</p>
              <p className="mt-1.5 font-mono text-2xl font-semibold text-slate-900">
                {chatGPTPlatform?.mentions !== null && chatGPTPlatform?.mentions !== undefined
                  ? chatGPTPlatform.mentions.toLocaleString()
                  : 'No data'}
              </p>
              {chatGPTPlatform && !chatGPTPlatform.included_in_totals && chatGPTPlatform.scope_note ? (
                <p
                  data-testid="chatgpt-scope-note"
                  className="mt-1.5 rounded-md border border-amber-200 bg-amber-50 px-2 py-1 text-[11px] leading-snug text-amber-900"
                >
                  {chatGPTPlatform.scope_note}
                </p>
              ) : (
                <p className="mt-1 text-[11px] text-slate-500">
                  Location 2840 / en (included in combined totals).
                </p>
              )}
            </div>

            <div
              data-testid="kpi-google-mentions"
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <p className="text-xs font-medium text-slate-500">Google AI Overview Mentions</p>
              <p className="mt-1.5 font-mono text-2xl font-semibold text-slate-900">
                {googlePlatform?.mentions !== null && googlePlatform?.mentions !== undefined
                  ? googlePlatform.mentions.toLocaleString()
                  : 'No data'}
              </p>
              <p className="mt-1 text-[11px] text-slate-500">
                Project market: {googlePlatform?.location_code ?? result.location_code} /{' '}
                {googlePlatform?.language_code ?? result.language_code}.
              </p>
            </div>
          </section>

          {/* Competitor Share of Voice */}
          {result.share_of_voice.length > 0 && (
            <section
              data-testid="brand-lookup-sov"
              className="space-y-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
            >
              <div className="flex items-center gap-2">
                <BarChart3 className="h-4 w-4 text-slate-500" aria-hidden="true" />
                <div>
                  <h3 className="text-sm font-semibold text-slate-900">Share of Voice</h3>
                  <p className="text-xs text-slate-500">
                    Entries without upstream data show &ldquo;No data&rdquo; and are excluded from
                    the denominator; verified zero mentions display 0.0%.
                  </p>
                </div>
              </div>

              {/* Proportional Stacked Bar */}
              <div
                role="img"
                aria-label="Competitor share of voice distribution"
                className="flex h-3 w-full overflow-hidden rounded-full bg-slate-100"
              >
                {result.share_of_voice.map((entry, idx) => {
                  if (entry.share_pct === null || entry.share_pct <= 0) {
                    return null;
                  }
                  const colorClass = SOV_BAR_COLORS[idx % SOV_BAR_COLORS.length] ?? 'bg-slate-600';
                  return (
                    <div
                      key={entry.target}
                      title={`${entry.label}: ${entry.share_pct.toFixed(1)}%`}
                      style={{ width: `${Math.min(100, entry.share_pct)}%` }}
                      className={`h-full ${colorClass}`}
                    />
                  );
                })}
              </div>

              {/* SOV Table */}
              <div className="overflow-x-auto">
                <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
                  <thead className="bg-slate-50 text-slate-500">
                    <tr>
                      <th className="px-3 py-2 font-medium">Brand / Target</th>
                      <th className="px-3 py-2 font-medium">Mentions</th>
                      <th className="px-3 py-2 font-medium">Share of Voice</th>
                      <th className="w-48 px-3 py-2 font-medium">Distribution</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-100 text-slate-800">
                    {result.share_of_voice.map((entry, idx) => {
                      const colorClass =
                        SOV_BAR_COLORS[idx % SOV_BAR_COLORS.length] ?? 'bg-slate-600';
                      const hasShare = entry.share_pct !== null;
                      const barPct = hasShare ? Math.min(100, Math.max(0, entry.share_pct ?? 0)) : 0;

                      return (
                        <tr key={entry.target} data-testid={`sov-row-${entry.target}`}>
                          <td className="px-3 py-2.5">
                            <div className="flex items-center gap-2">
                              <span className="font-semibold text-slate-900">{entry.label}</span>
                              {entry.is_target && (
                                <span className="rounded-full bg-slate-900 px-2 py-0.5 text-[10px] font-semibold text-white">
                                  Target
                                </span>
                              )}
                            </div>
                            {entry.target !== entry.label && (
                              <p className="font-mono text-[11px] text-slate-500">{entry.target}</p>
                            )}
                          </td>
                          <td className="px-3 py-2.5 font-mono">
                            {entry.mentions === null ? (
                              <span className="text-slate-400">No data</span>
                            ) : (
                              entry.mentions.toLocaleString()
                            )}
                          </td>
                          <td className="px-3 py-2.5 font-mono">
                            {entry.share_pct === null ? (
                              <span className="text-slate-400">No data</span>
                            ) : (
                              `${entry.share_pct.toFixed(1)}%`
                            )}
                          </td>
                          <td className="px-3 py-2.5">
                            {hasShare ? (
                              <div className="h-2 w-full overflow-hidden rounded-full bg-slate-100">
                                <div
                                  className={`h-full rounded-full ${colorClass}`}
                                  style={{ width: `${barPct}%` }}
                                />
                              </div>
                            ) : (
                              <div
                                aria-hidden="true"
                                className="h-2 w-full rounded-full border border-dashed border-slate-200 bg-slate-50"
                              />
                            )}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            </section>
          )}

          {/* Top Cited Pages */}
          <section className="space-y-3 rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
            <div className="flex items-center justify-between gap-2">
              <h3 className="text-sm font-semibold text-slate-900">
                Top Cited Pages ({flattenedPages.length})
              </h3>
            </div>

            {flattenedPages.length === 0 ? (
              <p className="rounded-lg border border-dashed border-slate-200 bg-slate-50 p-6 text-center text-xs text-slate-500">
                No cited pages matched this lookup scope.
              </p>
            ) : (
              <div className="overflow-x-auto">
                <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
                  <thead className="bg-slate-50 text-slate-500">
                    <tr>
                      <th className="px-3 py-2 font-medium">Cited Page</th>
                      <th className="px-3 py-2 font-medium">Platform</th>
                      <th className="px-3 py-2 font-medium">Mentions</th>
                      <th className="px-3 py-2 font-medium">Sample Prompts</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-100 text-slate-800">
                    {flattenedPages.map(({ platform, page }, idx) => {
                      const rowKey = `${platform}-${page.url}-${idx}`;
                      const safe = isSafeHttpUrl(page.url);
                      const displayLabel = page.title?.trim() || page.url;
                      const expanded = expandedPageRows.has(rowKey);

                      return (
                        <tr key={rowKey} className="align-top">
                          <td className="max-w-md px-3 py-2.5">
                            {safe ? (
                              <a
                                href={page.url}
                                target="_blank"
                                rel="noopener noreferrer"
                                className="inline-flex items-center gap-1 break-all font-medium text-blue-700 hover:underline"
                              >
                                <span>{displayLabel}</span>
                                <ExternalLink className="h-3 w-3 shrink-0" aria-hidden="true" />
                              </a>
                            ) : (
                              <div className="space-y-0.5">
                                <span className="block break-all font-medium text-slate-700">
                                  {displayLabel}
                                </span>
                                <span className="inline-flex items-center gap-1 rounded bg-red-50 px-1.5 py-0.5 text-[10px] font-semibold text-red-700">
                                  <ShieldAlert className="h-3 w-3" aria-hidden="true" />
                                  <span>Blocked unsafe URL</span>
                                </span>
                              </div>
                            )}
                            <p className="mt-0.5 font-mono text-[11px] text-slate-500">
                              {page.domain}
                            </p>
                          </td>
                          <td className="px-3 py-2.5 whitespace-nowrap">
                            <span className="rounded bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-700">
                              {formatPlatformLabel(platform)}
                            </span>
                          </td>
                          <td className="px-3 py-2.5 font-mono">
                            {page.mentions.toLocaleString()}
                          </td>
                          <td className="px-3 py-2.5">
                            {page.sample_prompts.length === 0 ? (
                              <span className="text-slate-400">None</span>
                            ) : (
                              <div>
                                <button
                                  type="button"
                                  aria-expanded={expanded}
                                  onClick={() => toggleSamplePrompts(rowKey)}
                                  className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-700 hover:bg-slate-100"
                                >
                                  {expanded ? (
                                    <ChevronDown className="h-3 w-3" aria-hidden="true" />
                                  ) : (
                                    <ChevronRight className="h-3 w-3" aria-hidden="true" />
                                  )}
                                  <span>
                                    {page.sample_prompts.length} sample prompt
                                    {page.sample_prompts.length === 1 ? '' : 's'}
                                  </span>
                                </button>
                                {expanded && (
                                  <ul
                                    data-testid={`page-sample-prompts-${idx}`}
                                    className="mt-1.5 list-disc space-y-1 pl-4 text-[11px] text-slate-600"
                                  >
                                    {page.sample_prompts.map((prompt, pIdx) => (
                                      <li key={`${prompt}-${pIdx}`}>{prompt}</li>
                                    ))}
                                  </ul>
                                )}
                              </div>
                            )}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </section>

          {/* Top Queries */}
          <section className="space-y-3 rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
            <div className="flex items-center justify-between gap-2">
              <h3 className="text-sm font-semibold text-slate-900">
                Top Queries ({flattenedQueries.length})
              </h3>
            </div>

            {flattenedQueries.length === 0 ? (
              <p className="rounded-lg border border-dashed border-slate-200 bg-slate-50 p-6 text-center text-xs text-slate-500">
                No buyer queries matched this lookup scope.
              </p>
            ) : (
              <div className="overflow-x-auto">
                <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
                  <thead className="bg-slate-50 text-slate-500">
                    <tr>
                      <th className="px-3 py-2 font-medium">Query</th>
                      <th className="px-3 py-2 font-medium">Platform</th>
                      <th className="px-3 py-2 font-medium">Mentioned Brands</th>
                      <th className="px-3 py-2 font-medium">Cited Sources</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-100 text-slate-800">
                    {flattenedQueries.map(({ platform, query }, idx) => (
                      <tr key={`${platform}-${query.question}-${idx}`} className="align-top">
                        <td className="max-w-md px-3 py-2.5">
                          <p className="font-medium leading-relaxed text-slate-900">
                            {query.question}
                          </p>
                          {query.answer_snippet && (
                            <p className="mt-1 line-clamp-2 text-[11px] leading-relaxed text-slate-500">
                              {query.answer_snippet}
                            </p>
                          )}
                        </td>
                        <td className="px-3 py-2.5 whitespace-nowrap">
                          <span className="rounded bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-700">
                            {formatPlatformLabel(query.platform || platform)}
                          </span>
                        </td>
                        <td className="px-3 py-2.5">
                          {query.mentioned_brands.length === 0 ? (
                            <span className="text-slate-400">None</span>
                          ) : (
                            <div className="flex flex-wrap gap-1">
                              {query.mentioned_brands.map((brand) => (
                                <span
                                  key={brand}
                                  className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-700"
                                >
                                  {brand}
                                </span>
                              ))}
                            </div>
                          )}
                        </td>
                        <td className="max-w-xs px-3 py-2.5">
                          {query.sources.length === 0 ? (
                            <span className="text-slate-400">0 sources</span>
                          ) : (
                            <ul className="space-y-1">
                              {query.sources.map((src, sIdx) => {
                                const safe = isSafeHttpUrl(src.url);
                                const label = src.title?.trim() || src.domain || src.url;
                                return (
                                  <li key={`${src.url}-${sIdx}`} className="text-[11px]">
                                    {safe ? (
                                      <a
                                        href={src.url}
                                        target="_blank"
                                        rel="noopener noreferrer"
                                        className="inline-flex items-center gap-1 break-all text-blue-700 hover:underline"
                                      >
                                        <Link2 className="h-3 w-3 shrink-0" aria-hidden="true" />
                                        <span>{label}</span>
                                        <ExternalLink
                                          className="h-2.5 w-2.5 shrink-0"
                                          aria-hidden="true"
                                        />
                                      </a>
                                    ) : (
                                      <span className="inline-flex items-center gap-1 text-red-700">
                                        <ShieldAlert
                                          className="h-3 w-3 shrink-0"
                                          aria-hidden="true"
                                        />
                                        <span>Blocked unsafe URL</span>
                                      </span>
                                    )}
                                  </li>
                                );
                              })}
                            </ul>
                          )}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </section>
        </div>
      )}
    </div>
  );
}
