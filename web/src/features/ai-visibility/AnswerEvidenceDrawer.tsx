import * as Dialog from '@radix-ui/react-dialog';
import { useQuery } from '@tanstack/react-query';
import {
  AlertCircle,
  AlertTriangle,
  ChevronDown,
  ChevronRight,
  Code2,
  ExternalLink,
  FileText,
  Loader2,
  ShieldAlert,
  X,
} from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import {
  UnauthorizedError,
  fetchAIVisObservation,
  fetchAIVisResults,
  type AIVisBrandMatchView,
  type AIVisEngine,
  type AIVisObservationRow,
  type AIVisTextSpan,
} from '../../lib/api';

export const ENGINE_LABELS: Readonly<Record<AIVisEngine, string>> = {
  chatgpt: 'ChatGPT',
  gemini: 'Gemini',
  google_ai_overview: 'Google AI Overview',
  google_ai_mode: 'Google AI Mode',
  claude: 'Claude',
  perplexity: 'Perplexity',
};

export function formatEngineLabel(engine: string): string {
  return (ENGINE_LABELS as Record<string, string>)[engine] ?? engine;
}

export interface HighlightSegment {
  text: string;
  highlighted: boolean;
}

/**
 * Slices text into alternating plain and highlighted segments using exact half-open
 * UTF-16 code-unit offsets [start, end) matching JavaScript String.prototype.slice.
 */
export function sliceHighlightSegments(
  text: string,
  spans: Array<{ start: number; end: number }>,
): Array<{ text: string; highlighted: boolean }> {
  if (text.length === 0) {
    return [];
  }

  const normalized: Array<{ start: number; end: number }> = [];
  for (const span of spans) {
    if (!Number.isInteger(span.start) || !Number.isInteger(span.end)) {
      continue;
    }
    const start = Math.max(0, span.start);
    const end = Math.min(text.length, span.end);
    if (start >= end || start >= text.length) {
      continue;
    }
    normalized.push({ start, end });
  }

  if (normalized.length === 0) {
    return [{ text, highlighted: false }];
  }

  normalized.sort((a, b) => (a.start !== b.start ? a.start - b.start : b.end - a.end));

  // Merge overlapping spans so every UTF-16 code unit appears exactly once.
  const merged: Array<{ start: number; end: number }> = [];
  for (const span of normalized) {
    const prev = merged[merged.length - 1];
    if (!prev || span.start > prev.end) {
      merged.push({ start: span.start, end: span.end });
    } else if (span.end > prev.end) {
      prev.end = span.end;
    }
  }

  const segments: Array<{ text: string; highlighted: boolean }> = [];
  let cursor = 0;
  for (const span of merged) {
    if (span.start > cursor) {
      segments.push({ text: text.slice(cursor, span.start), highlighted: false });
    }
    segments.push({ text: text.slice(span.start, span.end), highlighted: true });
    cursor = span.end;
  }
  if (cursor < text.length) {
    segments.push({ text: text.slice(cursor), highlighted: false });
  }
  return segments;
}

/**
 * Validates that a citation URL uses strictly http: or https: before rendering an external link.
 */
export function isSafeHttpUrl(rawUrl: string | null | undefined): boolean {
  if (!rawUrl) {
    return false;
  }
  const trimmed = rawUrl.trim();
  if (trimmed.length === 0) {
    return false;
  }
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'http:' || parsed.protocol === 'https:';
  } catch {
    return false;
  }
}

export interface MentionExcerpt {
  prefix: string;
  match: string;
  suffix: string;
  hasLeadingEllipsis: boolean;
  hasTrailingEllipsis: boolean;
}

function isLowSurrogate(codeUnit: number): boolean {
  return codeUnit >= 0xdc00 && codeUnit <= 0xdfff;
}

function isHighSurrogate(codeUnit: number): boolean {
  return codeUnit >= 0xd800 && codeUnit <= 0xdbff;
}

/**
 * Extracts a +/- radius UTF-16 context excerpt around a half-open [start, end) span
 * without splitting surrogate pairs at slice boundaries.
 */
export function extractMentionExcerpt(
  text: string,
  span: { start: number; end: number },
  radius = 70,
): MentionExcerpt {
  const safeStart = Math.max(0, Math.min(text.length, span.start));
  const safeEnd = Math.max(safeStart, Math.min(text.length, span.end));
  let ctxStart = Math.max(0, safeStart - radius);
  let ctxEnd = Math.min(text.length, safeEnd + radius);

  if (ctxStart > 0 && isLowSurrogate(text.charCodeAt(ctxStart))) {
    ctxStart -= 1;
  }
  if (ctxEnd < text.length && ctxEnd > 0 && isHighSurrogate(text.charCodeAt(ctxEnd - 1))) {
    ctxEnd += 1;
  }

  return {
    prefix: text.slice(ctxStart, safeStart),
    match: text.slice(safeStart, safeEnd),
    suffix: text.slice(safeEnd, ctxEnd),
    hasLeadingEllipsis: ctxStart > 0,
    hasTrailingEllipsis: ctxEnd < text.length,
  };
}

function sentimentBadgeClass(sentiment: string): string {
  switch (sentiment.toLowerCase()) {
    case 'positive':
      return 'bg-emerald-100 text-emerald-800 border-emerald-200';
    case 'negative':
      return 'bg-red-100 text-red-800 border-red-200';
    case 'mixed':
      return 'bg-amber-100 text-amber-800 border-amber-200';
    default:
      return 'bg-slate-100 text-slate-700 border-slate-200';
  }
}

interface BrandMentionCardProps {
  mention: AIVisBrandMatchView;
  answerText: string | null;
}

function BrandMentionCard({ mention, answerText }: BrandMentionCardProps) {
  const [expanded, setExpanded] = useState(mention.spans.length > 0);
  const hasSpans = mention.spans.length > 0 && answerText !== null && answerText.length > 0;

  return (
    <div className="rounded-lg border border-slate-200 bg-white p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="text-sm font-semibold text-slate-900">{mention.brand_name}</span>
            {mention.is_target_brand && (
              <span className="rounded-full bg-slate-900 px-2 py-0.5 text-[10px] font-semibold text-white">
                You
              </span>
            )}
          </div>
          <p className="truncate font-mono text-[11px] text-slate-500">{mention.brand_domain}</p>
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {mention.mentioned && (
            <span className="rounded-full bg-blue-50 px-2 py-0.5 text-[11px] font-medium text-blue-700">
              Mentioned
            </span>
          )}
          {mention.cited && (
            <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
              Cited
            </span>
          )}
          {!mention.mentioned && !mention.cited && (
            <span className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-600">
              Not found
            </span>
          )}
          {mention.sentiment && (
            <span
              className={`rounded-full border px-2 py-0.5 text-[11px] font-medium capitalize ${sentimentBadgeClass(mention.sentiment)}`}
            >
              {mention.sentiment}
            </span>
          )}
          {mention.score !== null && mention.score !== undefined && (
            <span className="rounded-full border border-indigo-200 bg-indigo-50 px-2 py-0.5 font-mono text-[11px] font-medium text-indigo-800">
              Score {mention.score.toFixed(2)}
            </span>
          )}
        </div>
      </div>

      {hasSpans && (
        <div className="mt-2 border-t border-slate-100 pt-2">
          <button
            type="button"
            onClick={() => setExpanded((prev) => !prev)}
            className="inline-flex items-center gap-1 text-xs font-medium text-slate-600 hover:text-slate-900"
          >
            {expanded ? (
              <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
            ) : (
              <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>
              {mention.spans.length} mention excerpt{mention.spans.length === 1 ? '' : 's'}
            </span>
          </button>

          {expanded && (
            <ul className="mt-2 space-y-1.5">
              {mention.spans.map((span, idx) => {
                const excerpt = extractMentionExcerpt(answerText, span, 70);
                return (
                  <li
                    key={`${span.start}-${span.end}-${idx}`}
                    data-testid="brand-mention-excerpt"
                    className="rounded-md bg-slate-50 px-2.5 py-1.5 text-xs leading-relaxed text-slate-700"
                  >
                    {excerpt.hasLeadingEllipsis && <span className="text-slate-400">...</span>}
                    <span>{excerpt.prefix}</span>
                    <mark className="rounded bg-amber-200 px-0.5 font-medium text-slate-900">
                      {excerpt.match}
                    </mark>
                    <span>{excerpt.suffix}</span>
                    {excerpt.hasTrailingEllipsis && <span className="text-slate-400">...</span>}
                  </li>
                );
              })}
            </ul>
          )}
        </div>
      )}
    </div>
  );
}

export interface AnswerEvidenceDrawerProps {
  projectId: string;
  promptId: string | null;
  initialRunId?: string | null;
  initialEngine?: AIVisEngine | null;
  isAuthenticated?: boolean;
  onClose: () => void;
}

export function AnswerEvidenceDrawer({
  projectId,
  promptId,
  initialRunId = null,
  initialEngine = null,
  isAuthenticated = true,
  onClose,
}: AnswerEvidenceDrawerProps) {
  const [selectedRunId, setSelectedRunId] = useState<string | null>(initialRunId);
  const [selectedEngine, setSelectedEngine] = useState<AIVisEngine | null>(initialEngine);
  const [showRawMarkdown, setShowRawMarkdown] = useState(false);
  const [showFullAnswer, setShowFullAnswer] = useState(false);
  const [rightTab, setRightTab] = useState<'citations' | 'brands'>('citations');

  useEffect(() => {
    setSelectedRunId(initialRunId);
    setSelectedEngine(initialEngine);
    setShowRawMarkdown(false);
    setShowFullAnswer(false);
    setRightTab('citations');
  }, [promptId, initialRunId, initialEngine]);

  const historyQuery = useQuery({
    queryKey: ['aivis', projectId, 'prompt-history', promptId],
    queryFn: () =>
      fetchAIVisResults(projectId, {
        prompt_id: promptId!,
        include_history: true,
        branded: 'all',
        limit: 300,
      }),
    enabled: isAuthenticated && promptId !== null && promptId.length > 0,
    retry: false,
  });

  const runsList = useMemo(() => {
    const rows = historyQuery.data?.rows ?? [];
    const byRun = new Map<
      string,
      { runId: string; createdAt: string; trigger: string; status: string; rows: AIVisObservationRow[] }
    >();
    for (const row of rows) {
      const existing = byRun.get(row.run_id);
      if (existing) {
        existing.rows.push(row);
      } else {
        byRun.set(row.run_id, {
          runId: row.run_id,
          createdAt: row.run_created_at,
          trigger: row.run_trigger,
          status: row.run_status,
          rows: [row],
        });
      }
    }
    return Array.from(byRun.values()).sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  }, [historyQuery.data?.rows]);

  const activeRunEntry = useMemo(() => {
    if (runsList.length === 0) {
      return null;
    }
    if (selectedRunId) {
      const found = runsList.find((r) => r.runId === selectedRunId);
      if (found) {
        return found;
      }
    }
    return runsList[0] ?? null;
  }, [runsList, selectedRunId]);

  const activeObservationRow = useMemo(() => {
    const rows = activeRunEntry?.rows ?? [];
    if (rows.length === 0) {
      return null;
    }
    if (selectedEngine) {
      const found = rows.find((r) => r.engine === selectedEngine);
      if (found) {
        return found;
      }
    }
    return rows[0] ?? null;
  }, [activeRunEntry, selectedEngine]);

  const observationId = activeObservationRow?.id ?? null;

  const detailQuery = useQuery({
    queryKey: ['aivis', projectId, 'observation', observationId, showFullAnswer],
    queryFn: () => fetchAIVisObservation(projectId, observationId!, showFullAnswer),
    enabled: isAuthenticated && observationId !== null,
    retry: false,
  });

  const detail = detailQuery.data;
  const observation = detail?.observation ?? activeObservationRow;

  const allSpans = useMemo<AIVisTextSpan[]>(() => {
    if (!detail) {
      return [];
    }
    const spans: AIVisTextSpan[] = [];
    for (const m of detail.mentions) {
      for (const s of m.spans) {
        spans.push(s);
      }
    }
    return spans;
  }, [detail]);

  const highlightSegments = useMemo(() => {
    if (!detail?.answer_text) {
      return [];
    }
    return sliceHighlightSegments(detail.answer_text, allSpans);
  }, [detail?.answer_text, allSpans]);

  const effectiveStatus = observation?.outcome_status ?? observation?.status ?? null;
  const isNoAnswer = effectiveStatus === 'no_answer';
  const isFailed = effectiveStatus === 'failed';

  const historyError =
    historyQuery.isError && !(historyQuery.error instanceof UnauthorizedError)
      ? historyQuery.error instanceof Error
        ? historyQuery.error.message
        : 'Unable to load prompt history.'
      : null;

  const detailError =
    detailQuery.isError && !(detailQuery.error instanceof UnauthorizedError)
      ? detailQuery.error instanceof Error
        ? detailQuery.error.message
        : 'Unable to load observation details.'
      : null;

  return (
    <Dialog.Root
      open={isAuthenticated && promptId !== null}
      onOpenChange={(open) => {
        if (!open) {
          onClose();
        }
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
        <Dialog.Content className="fixed inset-y-0 right-0 z-50 flex w-full max-w-5xl flex-col border-l border-slate-200 bg-white shadow-2xl focus:outline-none">
          <div className="flex items-start justify-between gap-4 border-b border-slate-200 px-6 py-4">
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2">
                <Dialog.Title className="text-base font-semibold text-slate-900">
                  Answer Evidence
                </Dialog.Title>
                {detail?.meta.degraded && (
                  <span
                    data-testid="drawer-degraded-badge"
                    title="ai_visibility.evaluator (or content.semantic_processor) fell back from remote_api under fallback_local"
                    className="inline-flex items-center gap-1 rounded-full border border-amber-300 bg-amber-50 px-2.5 py-0.5 text-xs font-medium text-amber-800"
                  >
                    <AlertTriangle className="h-3.5 w-3.5" aria-hidden="true" />
                    <span>Degraded (Local Fallback)</span>
                  </span>
                )}
              </div>
              <Dialog.Description className="mt-1 text-sm text-slate-600">
                {observation?.prompt_text ?? 'Inspecting AI engine observations and brand evidence'}
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                className="inline-flex items-center gap-1 rounded-lg border border-slate-200 px-2.5 py-1 text-xs font-medium text-slate-600 hover:bg-slate-100 hover:text-slate-900"
              >
                <X className="h-3.5 w-3.5" aria-hidden="true" />
                <span>Close</span>
              </button>
            </Dialog.Close>
          </div>

          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200 bg-slate-50 px-6 py-3">
            <div className="flex items-center gap-2">
              <label htmlFor="evidence-run-select" className="text-xs font-medium text-slate-600">
                Run
              </label>
              <select
                id="evidence-run-select"
                aria-label="Select run"
                value={activeRunEntry?.runId ?? ''}
                onChange={(e) => {
                  setSelectedRunId(e.target.value);
                  setShowFullAnswer(false);
                }}
                disabled={runsList.length === 0}
                className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
              >
                {runsList.length === 0 ? (
                  <option value="">No recorded runs</option>
                ) : (
                  runsList.map((run) => (
                    <option key={run.runId} value={run.runId}>
                      {run.createdAt} ({run.trigger} · {run.status})
                    </option>
                  ))
                )}
              </select>
            </div>

            {activeRunEntry && activeRunEntry.rows.length > 0 && (
              <div role="tablist" aria-label="Observed engines" className="flex flex-wrap gap-1.5">
                {activeRunEntry.rows.map((row) => {
                  const selected = row.id === observationId;
                  return (
                    <button
                      key={row.id}
                      type="button"
                      role="tab"
                      aria-selected={selected}
                      onClick={() => {
                        setSelectedEngine(row.engine);
                        setShowFullAnswer(false);
                      }}
                      className={[
                        'rounded-lg px-3 py-1.5 text-xs font-medium transition-colors',
                        selected
                          ? 'bg-slate-900 text-white'
                          : 'border border-slate-200 bg-white text-slate-700 hover:bg-slate-100',
                      ].join(' ')}
                    >
                      {formatEngineLabel(row.engine)}
                    </button>
                  );
                })}
              </div>
            )}
          </div>

          <div className="flex-1 overflow-y-auto px-6 py-5">
            {(historyQuery.isLoading || detailQuery.isLoading) && (
              <div className="flex items-center justify-center gap-2 py-12 text-sm text-slate-500">
                <Loader2 className="h-5 w-5 animate-spin" aria-hidden="true" />
                <span>Loading answer evidence...</span>
              </div>
            )}

            {historyError && (
              <div
                role="alert"
                className="mb-4 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{historyError}</span>
              </div>
            )}

            {detailError && (
              <div
                role="alert"
                className="mb-4 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{detailError}</span>
              </div>
            )}

            {!historyQuery.isLoading && runsList.length === 0 && !historyError && (
              <div className="rounded-xl border border-dashed border-slate-300 bg-slate-50 p-8 text-center text-sm text-slate-600">
                No observations recorded for this prompt yet. Start a run to collect answers.
              </div>
            )}

            {observation && isNoAnswer && (
              <div
                role="status"
                data-testid="no-answer-banner"
                className="mb-4 flex items-start gap-2.5 rounded-xl border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-900"
              >
                <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
                <div>
                  <p className="font-medium">
                    {observation.engine === 'google_ai_overview'
                      ? 'Google showed no AI Overview for this search'
                      : 'No substantive answer returned'}
                  </p>
                  <p className="mt-0.5 text-xs text-amber-800">
                    No-answer outcomes are tracked separately and excluded from mention and citation
                    rate denominators.
                  </p>
                </div>
              </div>
            )}

            {observation && isFailed && (
              <div
                role="alert"
                data-testid="failed-observation-banner"
                className="mb-4 flex items-start gap-2.5 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-800"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
                <div>
                  <p className="font-medium">
                    Collection failed{observation.error_code ? ` (${observation.error_code})` : ''}
                  </p>
                  {observation.error_message && (
                    <p className="mt-0.5 text-xs text-red-700">{observation.error_message}</p>
                  )}
                </div>
              </div>
            )}

            {detail && !isNoAnswer && !isFailed && (
              <div className="grid grid-cols-1 gap-6 lg:grid-cols-12">
                <section className="lg:col-span-7">
                  <div className="flex items-center justify-between gap-2 pb-2">
                    <div className="flex items-center gap-2 text-xs font-semibold tracking-wide text-slate-500 uppercase">
                      <FileText className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>{showRawMarkdown ? 'Raw Markdown' : 'Highlighted Answer'}</span>
                    </div>
                    <div className="flex items-center gap-2">
                      {detail.truncated && !showFullAnswer && (
                        <button
                          type="button"
                          onClick={() => setShowFullAnswer(true)}
                          className="rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                        >
                          Load full answer
                        </button>
                      )}
                      <button
                        type="button"
                        onClick={() => setShowRawMarkdown((prev) => !prev)}
                        className="inline-flex items-center gap-1.5 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                      >
                        <Code2 className="h-3.5 w-3.5" aria-hidden="true" />
                        <span>{showRawMarkdown ? 'Highlighted Prose' : 'Raw Markdown'}</span>
                      </button>
                    </div>
                  </div>

                  <div className="rounded-xl border border-slate-200 bg-slate-50/70 p-4">
                    {showRawMarkdown ? (
                      <pre
                        data-testid="raw-markdown-view"
                        className="overflow-x-auto whitespace-pre-wrap font-mono text-xs leading-relaxed text-slate-800"
                      >
                        {detail.answer_markdown ?? 'No raw Markdown stored for this observation.'}
                      </pre>
                    ) : detail.answer_text ? (
                      <div
                        data-testid="highlighted-answer-view"
                        className="whitespace-pre-wrap text-sm leading-relaxed text-slate-800"
                      >
                        {highlightSegments.map((segment, idx) =>
                          segment.highlighted ? (
                            <mark
                              key={idx}
                              data-testid="answer-highlight-mark"
                              className="rounded bg-amber-200 px-0.5 font-medium text-slate-900"
                            >
                              {segment.text}
                            </mark>
                          ) : (
                            <span key={idx}>{segment.text}</span>
                          ),
                        )}
                      </div>
                    ) : (
                      <p className="text-sm text-slate-500">No cleaned answer prose stored.</p>
                    )}
                  </div>

                  <div className="mt-3 flex flex-wrap gap-3 text-[11px] text-slate-500">
                    <span>Location: {detail.requested_location_code}</span>
                    <span>Language: {detail.requested_language_code}</span>
                    {detail.observation.model_name && (
                      <span>Model: {detail.observation.model_name}</span>
                    )}
                    {detail.meta.evaluator_mode && (
                      <span>Evaluator: {detail.meta.evaluator_mode}</span>
                    )}
                  </div>
                </section>

                <section className="lg:col-span-5">
                  <div
                    role="tablist"
                    aria-label="Evidence details"
                    className="flex gap-1 border-b border-slate-200 pb-2"
                  >
                    <button
                      type="button"
                      role="tab"
                      aria-selected={rightTab === 'citations'}
                      onClick={() => setRightTab('citations')}
                      className={[
                        'rounded-lg px-3 py-1.5 text-xs font-medium',
                        rightTab === 'citations'
                          ? 'bg-slate-900 text-white'
                          : 'text-slate-600 hover:bg-slate-100',
                      ].join(' ')}
                    >
                      Citations ({detail.sources.length})
                    </button>
                    <button
                      type="button"
                      role="tab"
                      aria-selected={rightTab === 'brands'}
                      onClick={() => setRightTab('brands')}
                      className={[
                        'rounded-lg px-3 py-1.5 text-xs font-medium',
                        rightTab === 'brands'
                          ? 'bg-slate-900 text-white'
                          : 'text-slate-600 hover:bg-slate-100',
                      ].join(' ')}
                    >
                      Brands ({detail.mentions.length})
                    </button>
                  </div>

                  {rightTab === 'citations' ? (
                    <div className="mt-3 space-y-2">
                      {detail.sources.length === 0 ? (
                        <p className="rounded-lg border border-dashed border-slate-200 p-4 text-xs text-slate-500">
                          No citations were returned for this answer.
                        </p>
                      ) : (
                        detail.sources.map((source) => {
                          const safe = isSafeHttpUrl(source.url);
                          const displayLabel = source.title?.trim() || source.url;
                          return (
                            <div
                              key={source.id}
                              className="rounded-lg border border-slate-200 bg-white p-3 text-xs"
                            >
                              <div className="flex items-start justify-between gap-2">
                                <span className="inline-flex h-5 min-w-5 items-center justify-center rounded bg-slate-100 px-1 font-mono text-[11px] font-semibold text-slate-700">
                                  #{source.rank}
                                </span>
                                <div className="min-w-0 flex-1">
                                  {safe ? (
                                    <a
                                      href={source.url}
                                      target="_blank"
                                      rel="noopener noreferrer"
                                      className="inline-flex items-center gap-1 break-all font-medium text-blue-700 hover:underline"
                                    >
                                      <span>{displayLabel}</span>
                                      <ExternalLink
                                        className="h-3 w-3 shrink-0"
                                        aria-hidden="true"
                                      />
                                    </a>
                                  ) : (
                                    <div className="space-y-1">
                                      <span className="block break-all font-medium text-slate-700">
                                        {displayLabel}
                                      </span>
                                      <span className="inline-flex items-center gap-1 rounded bg-red-50 px-1.5 py-0.5 text-[10px] font-semibold text-red-700">
                                        <ShieldAlert className="h-3 w-3" aria-hidden="true" />
                                        <span>Blocked unsafe URL</span>
                                      </span>
                                    </div>
                                  )}
                                  <div className="mt-1 flex flex-wrap items-center gap-2 text-[11px] text-slate-500">
                                    <span className="font-mono">{source.domain}</span>
                                    <span>· {source.source_origin}</span>
                                    {source.ownership && (
                                      <span className="rounded bg-slate-100 px-1.5 py-0.5 capitalize text-slate-600">
                                        {source.ownership}
                                      </span>
                                    )}
                                  </div>
                                </div>
                              </div>
                            </div>
                          );
                        })
                      )}
                    </div>
                  ) : (
                    <div className="mt-3 space-y-2.5">
                      {detail.mentions.length === 0 ? (
                        <p className="rounded-lg border border-dashed border-slate-200 p-4 text-xs text-slate-500">
                          No tracked brands evaluated on this observation.
                        </p>
                      ) : (
                        detail.mentions.map((mention) => (
                          <BrandMentionCard
                            key={`${detail.observation.id}-${mention.brand_domain}-${mention.brand_name}`}
                            mention={mention}
                            answerText={detail.answer_text}
                          />
                        ))
                      )}
                    </div>
                  )}
                </section>
              </div>
            )}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
