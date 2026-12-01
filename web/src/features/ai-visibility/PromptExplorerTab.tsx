import {
  AlertCircle,
  AlertTriangle,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Compass,
  Database,
  ExternalLink,
  Globe,
  Info,
  Link2,
  Loader2,
  ShieldAlert,
} from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  ApiError,
  UnauthorizedError,
  exploreAIVisPrompt,
  type AIVisExploreModelSlug,
  type AIVisExplorerModelResult,
  type AIVisPromptExplorerResponse,
} from '../../lib/api';
import { isSafeHttpUrl, sliceHighlightSegments } from './AnswerEvidenceDrawer';
import { ALL_MARKET_OPTIONS, isClaudeSupportedCountry } from './aivisMarkets';

const MAX_PROMPT_LENGTH = 500;
const MAX_HIGHLIGHT_BRAND_LENGTH = 250;

export interface ExplorerModelMeta {
  slug: AIVisExploreModelSlug;
  label: string;
  costWebSearch: number;
  costNoWebSearch: number;
}

export const EXPLORER_MODEL_OPTIONS: readonly ExplorerModelMeta[] = [
  { slug: 'chat_gpt', label: 'ChatGPT', costWebSearch: 0.09, costNoWebSearch: 0.05 },
  { slug: 'claude', label: 'Claude', costWebSearch: 0.18, costNoWebSearch: 0.08 },
  { slug: 'gemini', label: 'Gemini', costWebSearch: 0.11, costNoWebSearch: 0.05 },
  { slug: 'perplexity', label: 'Perplexity', costWebSearch: 0.04, costNoWebSearch: 0.04 },
];

function modelLabel(slug: AIVisExploreModelSlug): string {
  return EXPLORER_MODEL_OPTIONS.find((m) => m.slug === slug)?.label ?? slug;
}

function modelCeilingUsd(meta: ExplorerModelMeta, webSearch: boolean): number {
  return webSearch ? meta.costWebSearch : meta.costNoWebSearch;
}

function resolveInitialCountry(defaultCountry?: string): string {
  const normalized = (defaultCountry ?? '').trim().toUpperCase();
  if (normalized.length === 2 && ALL_MARKET_OPTIONS.some((m) => m.country === normalized)) {
    return normalized;
  }
  return 'US';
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

function gridColumnsClass(count: number): string {
  switch (count) {
    case 1:
      return 'grid-cols-1';
    case 2:
      return 'grid-cols-1 md:grid-cols-2';
    case 3:
      return 'grid-cols-1 md:grid-cols-2 xl:grid-cols-3';
    default:
      return 'grid-cols-1 md:grid-cols-2 xl:grid-cols-4';
  }
}

interface ExplorerResultCardProps {
  item: AIVisExplorerModelResult;
  hasHighlightBrand: boolean;
}

function ExplorerResultCard({ item, hasHighlightBrand }: ExplorerResultCardProps) {
  const [fanOutOpen, setFanOutOpen] = useState(false);

  const highlightSegments = useMemo(() => {
    const answerText = item.text ?? '';
    if (answerText.length === 0) {
      return [];
    }
    return sliceHighlightSegments(answerText, item.highlight_spans);
  }, [item.text, item.highlight_spans]);

  return (
    <article
      data-testid={`explorer-card-${item.model}`}
      className="flex flex-col rounded-xl border border-slate-200 bg-white shadow-xs"
    >
      <header className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-4 py-3">
        <div className="min-w-0">
          <h3 className="text-sm font-semibold text-slate-900">{modelLabel(item.model)}</h3>
          {item.model_name && (
            <p className="truncate font-mono text-[11px] text-slate-500">{item.model_name}</p>
          )}
        </div>
        {item.cache_hit && (
          <span className="inline-flex items-center gap-1 rounded-full border border-emerald-200 bg-emerald-50 px-2 py-0.5 text-[10px] font-semibold text-emerald-800">
            <Database className="h-3 w-3" aria-hidden="true" />
            <span>Cached</span>
          </span>
        )}
      </header>

      <div className="flex flex-1 flex-col gap-3 p-4 text-xs">
        {item.status === 'error' ? (
          <div
            role="alert"
            data-testid={`explorer-error-${item.model}`}
            className="flex items-start gap-2 rounded-lg border border-amber-300 bg-amber-50 px-3 py-3 text-amber-900"
          >
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
            <div className="min-w-0 space-y-1">
              <p className="font-mono text-[11px] font-semibold">
                {item.error_code || 'UPSTREAM_ERROR'}
              </p>
              <p className="leading-relaxed text-amber-800">
                {item.message || 'Model execution failed.'}
              </p>
            </div>
          </div>
        ) : (
          <>
            {/* Status badges */}
            <div className="flex flex-wrap items-center gap-1.5">
              {item.brand_mentioned ? (
                <span className="inline-flex items-center gap-1 rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-semibold text-emerald-800">
                  <CheckCircle2 className="h-3 w-3" aria-hidden="true" />
                  <span>Brand Mentioned</span>
                </span>
              ) : hasHighlightBrand ? (
                <span className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-600">
                  Brand Not Mentioned
                </span>
              ) : null}

              {item.web_search ? (
                <span className="inline-flex items-center gap-1 rounded-full bg-blue-50 px-2 py-0.5 text-[11px] font-medium text-blue-700">
                  <Globe className="h-3 w-3" aria-hidden="true" />
                  <span>
                    Web Search Used
                    {item.web_search_country_code ? ` (${item.web_search_country_code})` : ''}
                  </span>
                </span>
              ) : (
                <span className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-600">
                  No Web Search
                </span>
              )}

              <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-[11px] text-slate-600">
                Output Tokens: {item.output_tokens.toLocaleString()}
              </span>
            </div>

            {/* Highlighted Answer Prose rendered via safe UTF-16 React text slices */}
            <div
              data-testid={`explorer-answer-${item.model}`}
              className="rounded-lg border border-slate-200 bg-slate-50/70 p-3 text-xs leading-relaxed whitespace-pre-wrap text-slate-800"
            >
              {highlightSegments.length > 0 ? (
                highlightSegments.map((segment, idx) =>
                  segment.highlighted ? (
                    <mark
                      key={idx}
                      data-testid={`explorer-highlight-${item.model}`}
                      className="rounded bg-amber-200 px-0.5 font-medium text-slate-900"
                    >
                      {segment.text}
                    </mark>
                  ) : (
                    <span key={idx}>{segment.text}</span>
                  ),
                )
              ) : (
                <span className="text-slate-500">No answer text returned.</span>
              )}
            </div>

            {/* Expandable Fan-Out Search Queries */}
            {item.fan_out_queries.length > 0 && (
              <div className="rounded-lg border border-slate-200 bg-white p-2.5">
                <button
                  type="button"
                  aria-expanded={fanOutOpen}
                  onClick={() => setFanOutOpen((prev) => !prev)}
                  className="inline-flex w-full items-center justify-between gap-2 text-left text-xs font-medium text-slate-700 hover:text-slate-900"
                >
                  <span>Fan-Out Search Queries ({item.fan_out_queries.length})</span>
                  {fanOutOpen ? (
                    <ChevronDown className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                  ) : (
                    <ChevronRight className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                  )}
                </button>
                {fanOutOpen && (
                  <ul
                    data-testid={`explorer-fanout-${item.model}`}
                    className="mt-2 list-disc space-y-1 pl-4 text-[11px] text-slate-600"
                  >
                    {item.fan_out_queries.map((query, qIdx) => (
                      <li key={`${query}-${qIdx}`}>{query}</li>
                    ))}
                  </ul>
                )}
              </div>
            )}

            {/* Cited Sources */}
            <div className="space-y-1.5 border-t border-slate-100 pt-2">
              <div className="flex items-center gap-1.5 text-[11px] font-semibold tracking-wide text-slate-500 uppercase">
                <Link2 className="h-3 w-3" aria-hidden="true" />
                <span>Cited Sources ({item.citations.length})</span>
              </div>

              {item.citations.length === 0 ? (
                <p className="text-[11px] text-slate-400">No citations returned.</p>
              ) : (
                <ul className="space-y-1.5">
                  {item.citations.map((cit, cIdx) => {
                    const safe = isSafeHttpUrl(cit.url);
                    const displayLabel = cit.title?.trim() || cit.url;
                    return (
                      <li
                        key={`${cit.url}-${cIdx}`}
                        className="rounded-md border border-slate-200 bg-slate-50/50 p-2 text-[11px]"
                      >
                        <div className="flex items-start justify-between gap-2">
                          {safe ? (
                            <a
                              href={cit.url}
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
                          {cit.matched_brand && (
                            <span className="shrink-0 rounded-full bg-emerald-100 px-2 py-0.5 text-[10px] font-semibold text-emerald-800">
                              Matched Brand
                            </span>
                          )}
                        </div>
                        <p className="mt-0.5 font-mono text-[10px] text-slate-500">{cit.domain}</p>
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>
          </>
        )}
      </div>
    </article>
  );
}

export interface PromptExplorerTabProps {
  projectId: string;
  defaultCountry?: string;
  defaultBrand?: string;
}

export function PromptExplorerTab({
  projectId,
  defaultCountry,
  defaultBrand,
}: PromptExplorerTabProps) {
  const [promptText, setPromptText] = useState('');
  const [selectedModels, setSelectedModels] = useState<AIVisExploreModelSlug[]>(['chat_gpt']);
  const [webSearch, setWebSearch] = useState(true);
  const [countryCode, setCountryCode] = useState<string>(() =>
    resolveInitialCountry(defaultCountry),
  );
  const [highlightBrand, setHighlightBrand] = useState<string>(defaultBrand ?? '');

  const [exploring, setExploring] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [response, setResponse] = useState<AIVisPromptExplorerResponse | null>(null);

  const countryTouchedRef = useRef(false);
  const brandTouchedRef = useRef(false);
  const defaultCountryRef = useRef(defaultCountry);
  const defaultBrandRef = useRef(defaultBrand);
  defaultCountryRef.current = defaultCountry;
  defaultBrandRef.current = defaultBrand;

  const projectGenRef = useRef(0);
  const exploreOpGenRef = useRef(0);

  useEffect(() => {
    projectGenRef.current += 1;
    countryTouchedRef.current = false;
    brandTouchedRef.current = false;
    setPromptText('');
    setSelectedModels(['chat_gpt']);
    setWebSearch(true);
    setCountryCode(resolveInitialCountry(defaultCountryRef.current));
    setHighlightBrand(defaultBrandRef.current ?? '');
    setExploring(false);
    setErrorMessage(null);
    setResponse(null);

    return () => {
      projectGenRef.current += 1;
    };
  }, [projectId]);

  useEffect(() => {
    if (!countryTouchedRef.current && defaultCountry) {
      setCountryCode(resolveInitialCountry(defaultCountry));
    }
  }, [defaultCountry]);

  useEffect(() => {
    if (!brandTouchedRef.current && defaultBrand !== undefined) {
      setHighlightBrand(defaultBrand);
    }
  }, [defaultBrand]);

  const orderedSelectedModels = useMemo<AIVisExploreModelSlug[]>(
    () =>
      EXPLORER_MODEL_OPTIONS.filter((m) => selectedModels.includes(m.slug)).map((m) => m.slug),
    [selectedModels],
  );

  const claudeSelected = selectedModels.includes('claude');
  const geminiSelected = selectedModels.includes('gemini');
  const claudeCountryUnsupported =
    webSearch &&
    claudeSelected &&
    countryCode.length === 2 &&
    !isClaudeSupportedCountry(countryCode);

  const estimatedCostUsd = useMemo(() => {
    let total = 0;
    for (const opt of EXPLORER_MODEL_OPTIONS) {
      if (selectedModels.includes(opt.slug)) {
        total += modelCeilingUsd(opt, webSearch);
      }
    }
    return total;
  }, [selectedModels, webSearch]);

  const toggleModel = (slug: AIVisExploreModelSlug) => {
    setSelectedModels((prev) =>
      prev.includes(slug) ? prev.filter((item) => item !== slug) : [...prev, slug],
    );
    if (errorMessage) {
      setErrorMessage(null);
    }
  };

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const trimmedPrompt = promptText.trim();
    if (!trimmedPrompt) {
      setErrorMessage('Enter a prompt to explore across AI models.');
      return;
    }
    if (trimmedPrompt.length > MAX_PROMPT_LENGTH) {
      setErrorMessage(`Prompt must be ${MAX_PROMPT_LENGTH} characters or fewer.`);
      return;
    }
    if (orderedSelectedModels.length === 0) {
      setErrorMessage('Select at least one AI model to compare.');
      return;
    }

    const trimmedBrand = highlightBrand.trim();
    if (trimmedBrand.length > MAX_HIGHLIGHT_BRAND_LENGTH) {
      setErrorMessage(`Highlight brand must be ${MAX_HIGHLIGHT_BRAND_LENGTH} characters or fewer.`);
      return;
    }

    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++exploreOpGenRef.current;

    setExploring(true);
    setErrorMessage(null);
    try {
      const res = await exploreAIVisPrompt(targetProjectId, {
        prompt: trimmedPrompt,
        models: orderedSelectedModels,
        web_search: webSearch,
        ...(webSearch && countryCode ? { web_search_country_code: countryCode } : {}),
        ...(trimmedBrand ? { highlight_brand: trimmedBrand } : {}),
      });
      if (projectGenRef.current !== projGen || exploreOpGenRef.current !== opGen) {
        return;
      }
      setResponse(res);
    } catch (err) {
      if (projectGenRef.current !== projGen || exploreOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setErrorMessage(formatApiError(err, 'Prompt exploration failed.'));
      }
    } finally {
      if (projectGenRef.current === projGen && exploreOpGenRef.current === opGen) {
        setExploring(false);
      }
    }
  };

  return (
    <div className="space-y-6" data-testid="prompt-explorer-tab">
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="mb-4">
          <h2 className="text-sm font-semibold text-slate-900">Prompt Explorer</h2>
          <p className="mt-0.5 text-xs text-slate-500">
            Compare live AI answers, brand mentions, fan-out search queries, and cited sources side
            by side across up to 4 models.
          </p>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4">
          {/* Prompt Textarea with live N / 500 counter */}
          <div>
            <div className="flex items-center justify-between gap-2">
              <label
                htmlFor="explorer-prompt-input"
                className="block text-xs font-semibold text-slate-700"
              >
                Prompt
              </label>
              <span
                data-testid="explorer-prompt-counter"
                className="font-mono text-[11px] text-slate-500"
              >
                {promptText.length} / {MAX_PROMPT_LENGTH}
              </span>
            </div>
            <textarea
              id="explorer-prompt-input"
              rows={3}
              maxLength={MAX_PROMPT_LENGTH}
              value={promptText}
              onChange={(e) => {
                setPromptText(e.target.value);
                if (errorMessage) {
                  setErrorMessage(null);
                }
              }}
              placeholder="What are the best B2B SaaS observability platforms for Kubernetes teams?"
              className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 placeholder:text-slate-400 focus:border-slate-900 focus:outline-none"
            />
          </div>

          {/* Model Selection Checkboxes */}
          <fieldset className="space-y-2">
            <legend className="text-xs font-semibold text-slate-700">Models (1-4)</legend>
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-4">
              {EXPLORER_MODEL_OPTIONS.map((opt) => {
                const checked = selectedModels.includes(opt.slug);
                const price = modelCeilingUsd(opt, webSearch);
                return (
                  <label
                    key={opt.slug}
                    className={[
                      'flex cursor-pointer items-center justify-between gap-2 rounded-lg border px-3 py-2 text-xs transition-colors',
                      checked
                        ? 'border-slate-900 bg-slate-50 text-slate-900'
                        : 'border-slate-200 bg-white text-slate-700 hover:bg-slate-50',
                    ].join(' ')}
                  >
                    <span className="inline-flex items-center gap-2 font-medium">
                      <input
                        type="checkbox"
                        checked={checked}
                        onChange={() => toggleModel(opt.slug)}
                        className="h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
                      />
                      <span>{opt.label}</span>
                    </span>
                    <span className="font-mono text-[11px] text-slate-500">
                      ${price.toFixed(2)}
                    </span>
                  </label>
                );
              })}
            </div>
          </fieldset>

          {/* Controls row: Web Search toggle, Country dropdown, Highlight Brand */}
          <div className="grid grid-cols-1 gap-4 md:grid-cols-3">
            {/* Web Search Switch */}
            <div className="flex flex-col justify-between rounded-lg border border-slate-200 bg-slate-50/70 px-3.5 py-2.5">
              <div className="flex items-center justify-between gap-3">
                <label
                  htmlFor="explorer-web-search"
                  className="cursor-pointer text-xs font-semibold text-slate-700"
                >
                  Web Search
                </label>
                <button
                  id="explorer-web-search"
                  type="button"
                  role="switch"
                  aria-checked={webSearch}
                  onClick={() => setWebSearch((prev) => !prev)}
                  className={[
                    'relative inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full transition-colors focus:ring-2 focus:ring-slate-900 focus:ring-offset-1 focus:outline-none',
                    webSearch ? 'bg-slate-900' : 'bg-slate-300',
                  ].join(' ')}
                >
                  <span
                    aria-hidden="true"
                    className={[
                      'inline-block h-3.5 w-3.5 transform rounded-full bg-white transition-transform',
                      webSearch ? 'translate-x-4.5' : 'translate-x-1',
                    ].join(' ')}
                  />
                </button>
              </div>
              <p className="mt-1 text-[11px] text-slate-500">
                {webSearch
                  ? 'Models ground responses in live web search citations.'
                  : 'Models answer from parametric training knowledge only.'}
              </p>
            </div>

            {/* Country Dropdown */}
            <div>
              <label
                htmlFor="explorer-country-select"
                className="block text-xs font-semibold text-slate-700"
              >
                Web Search Country
              </label>
              <select
                id="explorer-country-select"
                value={countryCode}
                disabled={!webSearch}
                onChange={(e) => {
                  countryTouchedRef.current = true;
                  setCountryCode(e.target.value);
                }}
                className="mt-1.5 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100 disabled:text-slate-400"
              >
                <option value="">Default (No country override)</option>
                {ALL_MARKET_OPTIONS.map((opt) => (
                  <option key={opt.country} value={opt.country}>
                    {opt.label} ({opt.country})
                  </option>
                ))}
              </select>
            </div>

            {/* Highlight Brand Input */}
            <div>
              <label
                htmlFor="explorer-highlight-brand"
                className="block text-xs font-semibold text-slate-700"
              >
                Highlight Brand (optional)
              </label>
              <input
                id="explorer-highlight-brand"
                type="text"
                maxLength={MAX_HIGHLIGHT_BRAND_LENGTH}
                value={highlightBrand}
                onChange={(e) => {
                  brandTouchedRef.current = true;
                  setHighlightBrand(e.target.value);
                }}
                placeholder="e.g. Acme Cloud"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-xs text-slate-900 placeholder:text-slate-400 focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          {/* Model Country Compatibility Notices */}
          {(claudeCountryUnsupported || geminiSelected) && (
            <div className="space-y-2">
              {claudeCountryUnsupported && (
                <div
                  role="status"
                  data-testid="claude-country-warning"
                  className="flex items-start gap-2 rounded-lg border border-amber-300 bg-amber-50 px-3.5 py-2 text-xs text-amber-900"
                >
                  <AlertTriangle
                    className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600"
                    aria-hidden="true"
                  />
                  <span>
                    Claude web search does not support country {countryCode}. Select one of
                    Claude&apos;s 36 supported countries or disable Web Search; otherwise Claude
                    will return UNSUPPORTED_COUNTRY while sibling models still run.
                  </span>
                </div>
              )}

              {geminiSelected && (
                <div
                  data-testid="gemini-country-note"
                  className="flex items-start gap-2 rounded-lg border border-blue-200 bg-blue-50 px-3.5 py-2 text-xs text-blue-900"
                >
                  <Info className="mt-0.5 h-3.5 w-3.5 shrink-0 text-blue-600" aria-hidden="true" />
                  <span>Gemini ignores web search country</span>
                </div>
              )}
            </div>
          )}

          {errorMessage && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{errorMessage}</span>
            </div>
          )}

          <div className="flex flex-wrap items-center justify-end gap-3 pt-1">
            <button
              type="submit"
              disabled={exploring || promptText.trim().length === 0 || orderedSelectedModels.length === 0}
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
            >
              {exploring ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              ) : (
                <Compass className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Explore</span>
              <span
                data-testid="explorer-cost-estimate"
                className="rounded bg-white/15 px-1.5 py-0.5 font-mono text-[11px]"
              >
                Est. ${estimatedCostUsd.toFixed(2)}
              </span>
            </button>
          </div>
        </form>
      </section>

      {/* Side-by-Side Comparison Results */}
      {response && (
        <section className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-slate-500">
            <span>
              Comparing {response.results.length} model{response.results.length === 1 ? '' : 's'}
              {response.highlight_brand ? ` · Highlighting "${response.highlight_brand}"` : ''}
            </span>
            <span className="font-mono text-[11px]">
              Est. Ceiling: ${response.estimated_cost_usd.toFixed(2)}
            </span>
          </div>

          <div className={`grid gap-4 ${gridColumnsClass(response.results.length)}`}>
            {response.results.map((item) => (
              <ExplorerResultCard
                key={item.model}
                item={item}
                hasHighlightBrand={Boolean(response.highlight_brand)}
              />
            ))}
          </div>
        </section>
      )}
    </div>
  );
}
