import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  BookmarkCheck,
  BookmarkPlus,
  Check,
  ChevronDown,
  ChevronRight,
  Database,
  DollarSign,
  ExternalLink,
  Info,
  Link2,
  Loader2,
  Plus,
  Search,
  ShieldAlert,
  Sparkles,
  X,
} from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  ApiError,
  UnauthorizedError,
  fetchAIVisResearchKeywords,
  isEstimateOnlyResponse,
  runAIVisPromptResearch,
  saveAIVisTracker,
  saveProjectWebsiteSetup,
  startAIVisResearchSetup,
  updateAIVisResearchKeywords,
  type AIVisPromptResearchResponse,
  type AIVisResearchedPrompt,
  type WebsiteResearchResponse,
} from '../../lib/api';
import { isSafeHttpUrl } from './AnswerEvidenceDrawer';

const MAX_RESEARCH_KEYWORDS = 100;
const MAX_KEYWORD_LENGTH = 100;

export const PROMPT_RESEARCH_VOLUME_DISCLOSURE =
  "Questions are ordered by relative demand and filtered against your project's Business Overview; raw AI search volume is not displayed because providers estimate it from Google search data.";

function formatApiError(err: unknown, fallback: string): string {
  if (err instanceof ApiError) {
    return err.code ? `${err.code}: ${err.message}` : err.message;
  }
  if (err instanceof Error && err.message.trim().length > 0) {
    return err.message;
  }
  return fallback;
}

function formatUsd(amount: number): string {
  if (amount === 0) {
    return '$0.00';
  }
  if (amount < 0.01) {
    return `$${amount.toFixed(4)}`;
  }
  return `$${amount.toFixed(2)}`;
}

export interface PromptResearchTabProps {
  projectId: string;
  isAuthenticated: boolean;
  activeKeyword?: string;
  onTrackerChanged: () => void;
  onDegradedChange: (degraded: boolean) => void;
}

export function PromptResearchTab({
  projectId,
  isAuthenticated,
  activeKeyword,
  onTrackerChanged,
  onDegradedChange,
}: PromptResearchTabProps) {
  const queryClient = useQueryClient();

  const [newKeywordInput, setNewKeywordInput] = useState('');
  const [keywordInput, setKeywordInput] = useState(activeKeyword ?? '');
  const [mutatingKeyword, setMutatingKeyword] = useState(false);
  const [removingKeyword, setRemovingKeyword] = useState<string | null>(null);
  const [keywordError, setKeywordError] = useState<string | null>(null);
  const [keywordNotice, setKeywordNotice] = useState<string | null>(null);

  const [setupRunning, setSetupRunning] = useState(false);
  const [setupBanner, setSetupBanner] = useState<{
    tone: 'info' | 'warning' | 'error';
    message: string;
  } | null>(null);
  const [reviewDraft, setReviewDraft] = useState<WebsiteResearchResponse | null>(null);
  const [savingReview, setSavingReview] = useState(false);

  const [estimating, setEstimating] = useState(false);
  const [estimateResult, setEstimateResult] = useState<AIVisPromptResearchResponse | null>(null);
  const [researching, setResearching] = useState(false);
  const [researchError, setResearchError] = useState<string | null>(null);
  const [researchResult, setResearchResult] = useState<AIVisPromptResearchResponse | null>(null);

  const [expandedVariants, setExpandedVariants] = useState<Set<number>>(() => new Set());
  const [openSourcesRow, setOpenSourcesRow] = useState<number | null>(null);
  const [trackingPromptText, setTrackingPromptText] = useState<string | null>(null);
  const [locallyTracked, setLocallyTracked] = useState<Set<string>>(() => new Set());
  const [trackFeedback, setTrackFeedback] = useState<{
    tone: 'info' | 'error';
    message: string;
  } | null>(null);

  const keywordsQuery = useQuery({
    queryKey: ['aivis', projectId, 'research-keywords'],
    queryFn: () => fetchAIVisResearchKeywords(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const activeKeywordRef = useRef(activeKeyword ?? '');
  activeKeywordRef.current = activeKeyword ?? '';

  const projectGenRef = useRef(0);
  const addKeywordOpGenRef = useRef(0);
  const removeKeywordOpGenRef = useRef(0);
  const setupOpGenRef = useRef(0);
  const researchOpGenRef = useRef(0);
  const trackOpGenRef = useRef(0);

  useEffect(() => {
    projectGenRef.current += 1;
    setNewKeywordInput('');
    setKeywordInput(activeKeywordRef.current);
    setMutatingKeyword(false);
    setRemovingKeyword(null);
    setKeywordError(null);
    setKeywordNotice(null);
    setSetupRunning(false);
    setSetupBanner(null);
    setReviewDraft(null);
    setSavingReview(false);
    setEstimating(false);
    setEstimateResult(null);
    setResearching(false);
    setResearchError(null);
    setResearchResult(null);
    setExpandedVariants(new Set());
    setOpenSourcesRow(null);
    setTrackingPromptText(null);
    setLocallyTracked(new Set());
    setTrackFeedback(null);
    onDegradedChange(false);

    return () => {
      projectGenRef.current += 1;
    };
  }, [projectId, onDegradedChange]);

  useEffect(() => {
    if (activeKeyword && activeKeyword.trim().length > 0) {
      setKeywordInput(activeKeyword);
    }
  }, [activeKeyword]);

  const savedKeywords = keywordsQuery.data?.keywords ?? [];
  const trackedTopicsSet = useMemo(() => {
    const set = new Set<string>();
    for (const topic of keywordsQuery.data?.tracked_topics ?? []) {
      set.add(topic.toLowerCase());
    }
    return set;
  }, [keywordsQuery.data?.tracked_topics]);

  const keywordsLoadError =
    keywordsQuery.isError && !(keywordsQuery.error instanceof UnauthorizedError)
      ? formatApiError(keywordsQuery.error, 'Unable to load saved research keywords.')
      : null;

  const handleAddKeyword = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const trimmed = newKeywordInput.trim();
    if (!trimmed) {
      setKeywordError('Enter a keyword to add.');
      return;
    }
    if (trimmed.length > MAX_KEYWORD_LENGTH) {
      setKeywordError(`Keyword must be ${MAX_KEYWORD_LENGTH} characters or fewer.`);
      return;
    }

    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++addKeywordOpGenRef.current;

    setMutatingKeyword(true);
    setKeywordError(null);
    setKeywordNotice(null);
    try {
      const updated = await updateAIVisResearchKeywords(targetProjectId, { add: [trimmed] });
      queryClient.setQueryData(['aivis', targetProjectId, 'research-keywords'], updated);
      if (projectGenRef.current !== projGen || addKeywordOpGenRef.current !== opGen) {
        return;
      }
      setNewKeywordInput('');
    } catch (err) {
      if (projectGenRef.current !== projGen || addKeywordOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setKeywordError(formatApiError(err, 'Unable to add research keyword.'));
      }
    } finally {
      if (projectGenRef.current === projGen && addKeywordOpGenRef.current === opGen) {
        setMutatingKeyword(false);
      }
    }
  };

  const handleRemoveKeyword = async (keyword: string) => {
    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++removeKeywordOpGenRef.current;

    setRemovingKeyword(keyword);
    setKeywordError(null);
    setKeywordNotice(null);
    try {
      const updated = await updateAIVisResearchKeywords(targetProjectId, { remove: [keyword] });
      queryClient.setQueryData(['aivis', targetProjectId, 'research-keywords'], updated);
      if (projectGenRef.current !== projGen || removeKeywordOpGenRef.current !== opGen) {
        return;
      }
      const lowerKeyword = keyword.toLowerCase();
      const stillPresent = updated.keywords.some((kw) => kw.toLowerCase() === lowerKeyword);
      const isTrackedTopic = updated.tracked_topics.some(
        (topic) => topic.toLowerCase() === lowerKeyword,
      );
      if (stillPresent && isTrackedTopic) {
        setKeywordNotice(
          `"${keyword}" remains listed because it is an active Prompt Tracking topic. Archive its prompts in Prompt Tracking to remove it.`,
        );
      }
    } catch (err) {
      if (projectGenRef.current !== projGen || removeKeywordOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setKeywordError(formatApiError(err, 'Unable to remove research keyword.'));
      }
    } finally {
      if (projectGenRef.current === projGen && removeKeywordOpGenRef.current === opGen) {
        setRemovingKeyword(null);
      }
    }
  };

  const handleAutoDiscoverTopics = async () => {
    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++setupOpGenRef.current;

    setSavingReview(false);
    setSetupRunning(true);
    setSetupBanner(null);
    setReviewDraft(null);
    try {
      const res = await startAIVisResearchSetup(targetProjectId, {});
      if (projectGenRef.current !== projGen || setupOpGenRef.current !== opGen) {
        return;
      }
      if (isEstimateOnlyResponse(res)) {
        setSetupBanner({
          tone: 'info',
          message: `Estimated topic discovery cost: ${formatUsd(res.estimate.estimated_usd)}.`,
        });
        return;
      }

      if (res.status === 'review' && res.review) {
        setReviewDraft(res.review);
        setSetupBanner({
          tone: 'info',
          message:
            'Website research draft ready. Review the summary below and save to complete project context and seed topics.',
        });
      } else if (res.status === 'ready') {
        setSetupBanner({
          tone: 'info',
          message:
            res.keywords.length > 0
              ? `Topics are ready (${res.keywords.length} available for research).`
              : 'AI research setup is ready.',
        });
        void queryClient.invalidateQueries({ queryKey: ['aivis', targetProjectId] });
        onTrackerChanged();
      } else if (res.status === 'none') {
        setSetupBanner({
          tone: 'warning',
          message: "Set your project's website domain before auto-discovering topics.",
        });
      } else if (res.status === 'running') {
        setSetupBanner({
          tone: 'info',
          message: 'Topic discovery is currently running.',
        });
      } else {
        setSetupBanner({
          tone: 'error',
          message: 'Topic discovery could not be completed. Try again or add keywords manually.',
        });
      }
    } catch (err) {
      if (projectGenRef.current !== projGen || setupOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setSetupBanner({
          tone: 'error',
          message: formatApiError(err, 'Auto-discover topics failed.'),
        });
      }
    } finally {
      if (projectGenRef.current === projGen && setupOpGenRef.current === opGen) {
        setSetupRunning(false);
      }
    }
  };

  const handleSaveReviewDraft = async () => {
    if (!reviewDraft) {
      return;
    }
    const targetProjectId = projectId;
    const draftToSave = reviewDraft;
    const projGen = projectGenRef.current;
    const opGen = ++setupOpGenRef.current;

    setSetupRunning(false);
    setSavingReview(true);
    setSetupBanner(null);
    try {
      await saveProjectWebsiteSetup(targetProjectId, {
        name: draftToSave.name,
        domain: draftToSave.domain,
        overview: draftToSave.overview,
        competitors: draftToSave.competitors.map((comp) => ({
          name: comp.name,
          domain: comp.domain,
          ...(comp.notes ? { notes: comp.notes } : {}),
          ...(comp.source_url ? { source_url: comp.source_url } : {}),
        })),
        suggested_topics: draftToSave.suggested_topics,
        suggested_keywords: draftToSave.suggested_keywords,
        run_seeded_tracking: false,
      });
      void queryClient.invalidateQueries({ queryKey: ['aivis', targetProjectId] });
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
      if (projectGenRef.current !== projGen || setupOpGenRef.current !== opGen) {
        return;
      }
      setReviewDraft(null);
      setSetupBanner({
        tone: 'info',
        message: 'Website setup saved. Project context, tracker topics, and research keywords updated.',
      });
      onTrackerChanged();
    } catch (err) {
      if (projectGenRef.current !== projGen || setupOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setSetupBanner({
          tone: 'error',
          message: formatApiError(err, 'Unable to save website setup.'),
        });
      }
    } finally {
      if (projectGenRef.current === projGen && setupOpGenRef.current === opGen) {
        setSavingReview(false);
      }
    }
  };

  const handleEstimateResearch = async () => {
    const trimmed = keywordInput.trim();
    if (!trimmed) {
      setResearchError('Enter a keyword to estimate prompt research cost.');
      return;
    }
    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++researchOpGenRef.current;

    setResearching(false);
    setEstimating(true);
    setResearchError(null);
    try {
      const res = await runAIVisPromptResearch(targetProjectId, {
        keyword: trimmed,
        estimate_only: true,
      });
      if (projectGenRef.current !== projGen || researchOpGenRef.current !== opGen) {
        return;
      }
      setEstimateResult(res);
    } catch (err) {
      if (projectGenRef.current !== projGen || researchOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setResearchError(formatApiError(err, 'Unable to estimate prompt research cost.'));
      }
    } finally {
      if (projectGenRef.current === projGen && researchOpGenRef.current === opGen) {
        setEstimating(false);
      }
    }
  };

  const handleRunResearch = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const trimmed = keywordInput.trim();
    if (!trimmed) {
      setResearchError('Enter a keyword to research buyer questions.');
      return;
    }
    if (trimmed.length > MAX_KEYWORD_LENGTH) {
      setResearchError(`Keyword must be ${MAX_KEYWORD_LENGTH} characters or fewer.`);
      return;
    }
    const targetProjectId = projectId;
    const projGen = projectGenRef.current;
    const opGen = ++researchOpGenRef.current;

    setEstimating(false);
    setEstimateResult(null);
    setResearching(true);
    setResearchError(null);
    setTrackFeedback(null);
    try {
      const res = await runAIVisPromptResearch(targetProjectId, { keyword: trimmed });
      if (projectGenRef.current !== projGen || researchOpGenRef.current !== opGen) {
        return;
      }
      setResearchResult(res);
      setEstimateResult(null);
      setExpandedVariants(new Set());
      setOpenSourcesRow(null);
      setLocallyTracked(new Set());
      onDegradedChange(Boolean(res.meta?.degraded));
    } catch (err) {
      if (projectGenRef.current !== projGen || researchOpGenRef.current !== opGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setResearchError(formatApiError(err, 'Prompt research failed.'));
      }
    } finally {
      if (projectGenRef.current === projGen && researchOpGenRef.current === opGen) {
        setResearching(false);
      }
    }
  };

  const toggleVariantsRow = (index: number) => {
    setExpandedVariants((prev) => {
      const next = new Set(prev);
      if (next.has(index)) {
        next.delete(index);
      } else {
        next.add(index);
      }
      return next;
    });
  };

  const handleTrackPrompt = async (item: AIVisResearchedPrompt) => {
    if (!researchResult) {
      return;
    }
    const targetProjectId = projectId;
    const topic = researchResult.keyword;
    const projGen = projectGenRef.current;
    const researchGen = researchOpGenRef.current;
    const opGen = ++trackOpGenRef.current;

    setTrackingPromptText(item.text);
    setTrackFeedback(null);
    try {
      await saveAIVisTracker(targetProjectId, {
        prompts: [{ text: item.text, topic }],
      });
      void queryClient.invalidateQueries({ queryKey: ['aivis', targetProjectId] });
      if (projectGenRef.current !== projGen) {
        return;
      }
      onTrackerChanged();
      if (researchOpGenRef.current !== researchGen) {
        return;
      }
      setLocallyTracked((prev) => {
        const next = new Set(prev);
        next.add(item.text);
        return next;
      });
      setTrackFeedback({
        tone: 'info',
        message: `Added "${item.text}" to Prompt Tracking under topic "${topic}".`,
      });
    } catch (err) {
      if (projectGenRef.current !== projGen || researchOpGenRef.current !== researchGen) {
        return;
      }
      if (!(err instanceof UnauthorizedError)) {
        setTrackFeedback({
          tone: 'error',
          message: formatApiError(err, 'Unable to track prompt.'),
        });
      }
    } finally {
      if (projectGenRef.current === projGen && trackOpGenRef.current === opGen) {
        setTrackingPromptText(null);
      }
    }
  };

  return (
    <div className="space-y-6" data-testid="prompt-research-tab">
      {/* Saved Research Keywords & Auto-Discover Topics */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-sm font-semibold text-slate-900">Saved Research Keywords</h2>
              <span
                data-testid="research-keywords-count"
                className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[11px] font-medium text-slate-600"
              >
                {savedKeywords.length} {savedKeywords.length === 1 ? 'topic' : 'topics'} (max{' '}
                {MAX_RESEARCH_KEYWORDS} saved)
              </span>
            </div>
            <p className="mt-0.5 text-xs text-slate-500">
              Click any saved keyword or active tracker topic below to populate the research query.
            </p>
          </div>

          <button
            type="button"
            onClick={handleAutoDiscoverTopics}
            disabled={setupRunning}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
          >
            {setupRunning ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Auto-Discover Topics</span>
          </button>
        </div>

        <form onSubmit={handleAddKeyword} className="mt-4 flex flex-wrap items-center gap-2">
          <input
            type="text"
            aria-label="Add research keyword"
            maxLength={MAX_KEYWORD_LENGTH}
            value={newKeywordInput}
            onChange={(e) => {
              setNewKeywordInput(e.target.value);
              if (keywordError) {
                setKeywordError(null);
              }
            }}
            placeholder="Add research keyword (e.g. b2b crm, kubernetes security)..."
            className="min-w-[240px] flex-1 rounded-lg border border-slate-300 px-3 py-1.5 text-xs text-slate-900 placeholder:text-slate-400 focus:border-slate-900 focus:outline-none"
          />
          <button
            type="submit"
            disabled={mutatingKeyword || newKeywordInput.trim().length === 0}
            className="inline-flex items-center gap-1 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
          >
            {mutatingKeyword ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <Plus className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Add</span>
          </button>
        </form>

        {(keywordError || keywordsLoadError) && (
          <div
            role="alert"
            className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{keywordError ?? keywordsLoadError}</span>
          </div>
        )}

        {keywordNotice && (
          <div
            role="status"
            data-testid="research-keyword-notice"
            className="mt-3 flex items-start gap-2 rounded-lg border border-blue-200 bg-blue-50 px-3 py-2 text-xs text-blue-900"
          >
            <Info className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{keywordNotice}</span>
          </div>
        )}

        {setupBanner && (
          <div
            role={setupBanner.tone === 'error' ? 'alert' : 'status'}
            className={[
              'mt-3 flex items-start gap-2 rounded-lg border px-3 py-2 text-xs',
              setupBanner.tone === 'error'
                ? 'border-red-200 bg-red-50 text-red-700'
                : setupBanner.tone === 'warning'
                  ? 'border-amber-200 bg-amber-50 text-amber-900'
                  : 'border-blue-200 bg-blue-50 text-blue-900',
            ].join(' ')}
          >
            <Info className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{setupBanner.message}</span>
          </div>
        )}

        {reviewDraft && (
          <div
            data-testid="research-setup-review"
            className="mt-4 space-y-3 rounded-lg border border-blue-200 bg-blue-50/50 p-4 text-xs"
          >
            <div className="flex flex-wrap items-start justify-between gap-2">
              <div>
                <h3 className="font-semibold text-slate-900">
                  Website Research Review: {reviewDraft.name}
                </h3>
                <p className="font-mono text-[11px] text-slate-500">{reviewDraft.domain}</p>
              </div>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => {
                    setupOpGenRef.current += 1;
                    setReviewDraft(null);
                  }}
                  disabled={savingReview}
                  className="rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
                >
                  Dismiss
                </button>
                <button
                  type="button"
                  onClick={handleSaveReviewDraft}
                  disabled={savingReview}
                  className="inline-flex items-center gap-1.5 rounded-md bg-slate-900 px-3 py-1 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
                >
                  {savingReview ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                  ) : (
                    <Check className="h-3.5 w-3.5" aria-hidden="true" />
                  )}
                  <span>Save Website Setup</span>
                </button>
              </div>
            </div>

            {reviewDraft.overview && (
              <div>
                <p className="font-medium text-slate-700">Business Overview</p>
                <p className="mt-0.5 leading-relaxed text-slate-600">{reviewDraft.overview}</p>
              </div>
            )}

            <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
              <div>
                <p className="font-medium text-slate-700">
                  Verified Competitors ({reviewDraft.competitors.length})
                </p>
                {reviewDraft.competitors.length === 0 ? (
                  <p className="mt-0.5 text-slate-500">
                    {reviewDraft.preserve_competitors
                      ? 'Existing project competitors will be preserved.'
                      : 'None detected.'}
                  </p>
                ) : (
                  <ul className="mt-1 space-y-1">
                    {reviewDraft.competitors.map((comp) => (
                      <li key={comp.domain} className="text-slate-700">
                        <span className="font-medium">{comp.name}</span>{' '}
                        <span className="font-mono text-[11px] text-slate-500">({comp.domain})</span>
                      </li>
                    ))}
                  </ul>
                )}
              </div>

              <div>
                <p className="font-medium text-slate-700">
                  Suggested Topics ({reviewDraft.suggested_topics.length}) &amp; Keywords (
                  {reviewDraft.suggested_keywords.length})
                </p>
                <div className="mt-1 flex flex-wrap gap-1.5">
                  {reviewDraft.suggested_topics.map((topic) => (
                    <span
                      key={topic.name}
                      className="rounded-full border border-slate-200 bg-white px-2 py-0.5 text-[11px] font-medium text-slate-800"
                    >
                      {topic.name} ({topic.prompts.length})
                    </span>
                  ))}
                  {reviewDraft.suggested_keywords.map((kw) => (
                    <span
                      key={kw}
                      className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] text-slate-700"
                    >
                      {kw}
                    </span>
                  ))}
                </div>
              </div>
            </div>
          </div>
        )}

        <div className="mt-4">
          {keywordsQuery.isLoading ? (
            <div className="flex items-center gap-2 text-xs text-slate-500">
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              <span>Loading saved keywords...</span>
            </div>
          ) : savedKeywords.length === 0 ? (
            <p className="rounded-lg border border-dashed border-slate-200 bg-slate-50 px-3 py-2.5 text-xs text-slate-500">
              No saved research keywords yet. Add one above or click Auto-Discover Topics.
            </p>
          ) : (
            <div className="flex flex-wrap gap-2" data-testid="research-keywords-bar">
              {savedKeywords.map((kw) => {
                const isTrackedTopic = trackedTopicsSet.has(kw.toLowerCase());
                const isSelected = keywordInput.trim().toLowerCase() === kw.toLowerCase();
                return (
                  <div
                    key={kw}
                    className={[
                      'inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-xs transition-colors',
                      isSelected
                        ? 'border-slate-900 bg-slate-900 text-white'
                        : 'border-slate-200 bg-slate-50 text-slate-800 hover:border-slate-300',
                    ].join(' ')}
                  >
                    <button
                      type="button"
                      onClick={() => {
                        setKeywordInput(kw);
                        if (estimating) {
                          researchOpGenRef.current += 1;
                          setEstimating(false);
                        }
                        setEstimateResult(null);
                        setResearchError(null);
                      }}
                      className="font-medium focus:outline-none"
                    >
                      {kw}
                    </button>
                    {isTrackedTopic && (
                      <span
                        className={[
                          'rounded-full px-1.5 py-0.5 text-[10px] font-semibold',
                          isSelected
                            ? 'bg-white/20 text-white'
                            : 'bg-emerald-100 text-emerald-800',
                        ].join(' ')}
                      >
                        Tracked topic
                      </span>
                    )}
                    <button
                      type="button"
                      aria-label={`Remove ${kw}`}
                      disabled={removingKeyword === kw}
                      onClick={() => void handleRemoveKeyword(kw)}
                      className={[
                        'rounded-full p-0.5 transition-colors disabled:opacity-50',
                        isSelected
                          ? 'text-slate-300 hover:bg-white/20 hover:text-white'
                          : 'text-slate-400 hover:bg-slate-200 hover:text-slate-700',
                      ].join(' ')}
                    >
                      {removingKeyword === kw ? (
                        <Loader2 className="h-3 w-3 animate-spin" aria-hidden="true" />
                      ) : (
                        <X className="h-3 w-3" aria-hidden="true" />
                      )}
                    </button>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </section>

      {/* Keyword Query Form & Mandatory Disclosure */}
      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <form onSubmit={handleRunResearch} className="space-y-4">
          <div>
            <label
              htmlFor="prompt-research-keyword"
              className="block text-xs font-semibold text-slate-700"
            >
              Research Keyword
            </label>
            <div className="mt-1.5 flex flex-wrap items-center gap-2">
              <input
                id="prompt-research-keyword"
                type="text"
                maxLength={MAX_KEYWORD_LENGTH}
                value={keywordInput}
                onChange={(e) => {
                  setKeywordInput(e.target.value);
                  if (estimating) {
                    researchOpGenRef.current += 1;
                    setEstimating(false);
                  }
                  setEstimateResult(null);
                  if (researchError) {
                    setResearchError(null);
                  }
                }}
                placeholder="Enter a B2B SaaS topic (e.g. cloud security posture management)..."
                className="min-w-[260px] flex-1 rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 placeholder:text-slate-400 focus:border-slate-900 focus:outline-none"
              />
              <button
                type="button"
                onClick={handleEstimateResearch}
                disabled={estimating || researching || keywordInput.trim().length === 0}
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
                disabled={researching || keywordInput.trim().length === 0}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
              >
                {researching ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Search className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>Research Prompts</span>
              </button>
            </div>
          </div>

          {estimateResult && (
            <div
              data-testid="prompt-research-estimate"
              className="flex flex-wrap items-center gap-3 rounded-lg border border-slate-200 bg-slate-50 px-3.5 py-2 text-xs text-slate-700"
            >
              <span className="font-semibold text-slate-900">
                Pre-flight Estimate: {formatUsd(estimateResult.estimated_cost_usd)}
              </span>
              <span className="rounded bg-white px-2 py-0.5 font-mono text-[11px] text-slate-600 ring-1 ring-slate-200">
                Stage 1: {estimateResult.cache_hit.stage1 ? 'Cached ($0)' : 'Live'}
              </span>
              <span className="rounded bg-white px-2 py-0.5 font-mono text-[11px] text-slate-600 ring-1 ring-slate-200">
                Stage 2: {estimateResult.cache_hit.stage2 ? 'Cached ($0)' : 'Live'}
              </span>
            </div>
          )}

          <p
            data-testid="prompt-research-volume-disclosure"
            className="flex items-start gap-2 rounded-lg border border-slate-200 bg-slate-50 px-3.5 py-2.5 text-xs leading-relaxed text-slate-600"
          >
            <Info className="mt-0.5 h-3.5 w-3.5 shrink-0 text-slate-400" aria-hidden="true" />
            <span>{PROMPT_RESEARCH_VOLUME_DISCLOSURE}</span>
          </p>

          {researchError && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{researchError}</span>
            </div>
          )}
        </form>
      </section>

      {/* Ranked Results Table */}
      {researchResult && (
        <section className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-white px-5 py-3.5 shadow-xs">
            <div className="space-y-1">
              <h3 className="text-sm font-semibold text-slate-900">
                Discovered Questions for &ldquo;{researchResult.keyword}&rdquo;
              </h3>
              <div className="flex flex-wrap items-center gap-2 text-xs text-slate-500">
                <span>
                  {researchResult.prompts.length} question
                  {researchResult.prompts.length === 1 ? '' : 's'}
                </span>
                <span>&middot;</span>
                <span className="font-mono text-[11px]">
                  Est. Cost: {formatUsd(researchResult.estimated_cost_usd)}
                </span>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <span
                data-testid="stage1-cache-badge"
                className={[
                  'inline-flex items-center gap-1 rounded-full border px-2.5 py-0.5 text-[11px] font-medium',
                  researchResult.cache_hit.stage1
                    ? 'border-emerald-200 bg-emerald-50 text-emerald-800'
                    : 'border-slate-200 bg-slate-50 text-slate-600',
                ].join(' ')}
              >
                <Database className="h-3 w-3" aria-hidden="true" />
                <span>Stage 1: {researchResult.cache_hit.stage1 ? 'Cache Hit' : 'Live'}</span>
              </span>
              <span
                data-testid="stage2-cache-badge"
                className={[
                  'inline-flex items-center gap-1 rounded-full border px-2.5 py-0.5 text-[11px] font-medium',
                  researchResult.cache_hit.stage2
                    ? 'border-emerald-200 bg-emerald-50 text-emerald-800'
                    : 'border-slate-200 bg-slate-50 text-slate-600',
                ].join(' ')}
              >
                <Database className="h-3 w-3" aria-hidden="true" />
                <span>Stage 2: {researchResult.cache_hit.stage2 ? 'Cache Hit' : 'Live'}</span>
              </span>
            </div>
          </div>

          {researchResult.semantic_topics && researchResult.semantic_topics.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5 rounded-xl border border-slate-200 bg-white px-4 py-2.5 text-xs">
              <span className="font-medium text-slate-600">Semantic Topics:</span>
              {researchResult.semantic_topics.map((topic) => (
                <span
                  key={topic}
                  className="rounded-full bg-indigo-50 px-2 py-0.5 text-[11px] font-medium text-indigo-800"
                >
                  {topic}
                </span>
              ))}
            </div>
          )}

          {trackFeedback && (
            <div
              role={trackFeedback.tone === 'error' ? 'alert' : 'status'}
              className={[
                'flex items-start gap-2 rounded-lg border px-3.5 py-2.5 text-xs',
                trackFeedback.tone === 'error'
                  ? 'border-red-200 bg-red-50 text-red-700'
                  : 'border-emerald-200 bg-emerald-50 text-emerald-800',
              ].join(' ')}
            >
              <Info className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{trackFeedback.message}</span>
            </div>
          )}

          {researchResult.prompts.length === 0 ? (
            <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center text-sm text-slate-500">
              No relevant buyer questions matched your project context for this keyword.
            </div>
          ) : (
            <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
              <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
                <thead className="bg-slate-50 text-slate-500">
                  <tr>
                    <th className="w-12 px-4 py-2.5 font-medium">Rank</th>
                    <th className="px-4 py-2.5 font-medium">Question &amp; Variants</th>
                    <th className="px-4 py-2.5 font-medium">Signals</th>
                    <th className="px-4 py-2.5 font-medium">Cited Sources</th>
                    <th className="px-4 py-2.5 text-right font-medium">Action</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-100 text-slate-800">
                  {researchResult.prompts.map((item, idx) => {
                    const isTracked = item.tracked || locallyTracked.has(item.text);
                    const isVariantsOpen = expandedVariants.has(idx);
                    const isSourcesOpen = openSourcesRow === idx;
                    const isTrackingThis = trackingPromptText === item.text;

                    return (
                      <tr key={`${item.text}-${idx}`} className="align-top">
                        <td className="px-4 py-3 font-mono text-slate-500">#{idx + 1}</td>
                        <td className="max-w-xl px-4 py-3">
                          <p className="font-medium leading-relaxed text-slate-900">{item.text}</p>
                          {item.variants.length > 0 && (
                            <div className="mt-1.5">
                              <button
                                type="button"
                                aria-expanded={isVariantsOpen}
                                onClick={() => toggleVariantsRow(idx)}
                                className="inline-flex items-center gap-1 rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-700 hover:bg-slate-100"
                              >
                                {isVariantsOpen ? (
                                  <ChevronDown className="h-3 w-3" aria-hidden="true" />
                                ) : (
                                  <ChevronRight className="h-3 w-3" aria-hidden="true" />
                                )}
                                <span>
                                  {item.variants.length} variant
                                  {item.variants.length === 1 ? '' : 's'}
                                </span>
                              </button>
                              {isVariantsOpen && (
                                <ul
                                  data-testid={`prompt-variants-${idx}`}
                                  className="mt-2 space-y-1 border-l-2 border-slate-200 pl-3 text-xs text-slate-600"
                                >
                                  {item.variants.map((variant, vIdx) => (
                                    <li key={`${variant}-${vIdx}`}>{variant}</li>
                                  ))}
                                </ul>
                              )}
                            </div>
                          )}
                        </td>

                        <td className="px-4 py-3">
                          <div className="flex flex-wrap gap-1.5">
                            {item.brand_mentioned && (
                              <span className="rounded-full bg-blue-50 px-2 py-0.5 text-[11px] font-medium text-blue-700">
                                Brand Mentioned
                              </span>
                            )}
                            {item.own_domain_cited && (
                              <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                                Own Cited
                              </span>
                            )}
                            {isTracked && (
                              <span className="rounded-full bg-slate-900 px-2 py-0.5 text-[11px] font-semibold text-white">
                                Tracked
                              </span>
                            )}
                            {!item.brand_mentioned && !item.own_domain_cited && !isTracked && (
                              <span className="text-[11px] text-slate-400">Opportunity</span>
                            )}
                          </div>
                        </td>

                        <td className="px-4 py-3">
                          {item.sources.length === 0 ? (
                            <span className="text-slate-400">0 sources</span>
                          ) : (
                            <div className="space-y-2">
                              <button
                                type="button"
                                aria-expanded={isSourcesOpen}
                                onClick={() => setOpenSourcesRow(isSourcesOpen ? null : idx)}
                                className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 text-[11px] font-medium text-slate-700 hover:bg-slate-50"
                              >
                                <Link2 className="h-3 w-3" aria-hidden="true" />
                                <span>
                                  Cited Sources ({item.sources.length})
                                </span>
                              </button>

                              {isSourcesOpen && (
                                <div
                                  data-testid={`cited-sources-panel-${idx}`}
                                  className="max-w-md space-y-1.5 rounded-lg border border-slate-200 bg-slate-50 p-2.5"
                                >
                                  {item.sources.map((src, sIdx) => {
                                    const safe = isSafeHttpUrl(src.url);
                                    const label = src.title?.trim() || src.url;
                                    return (
                                      <div
                                        key={`${src.url}-${sIdx}`}
                                        className="rounded-md border border-slate-200 bg-white p-2 text-[11px]"
                                      >
                                        <div className="flex items-start justify-between gap-2">
                                          {safe ? (
                                            <a
                                              href={src.url}
                                              target="_blank"
                                              rel="noopener noreferrer"
                                              className="inline-flex items-center gap-1 break-all font-medium text-blue-700 hover:underline"
                                            >
                                              <span>{label}</span>
                                              <ExternalLink
                                                className="h-3 w-3 shrink-0"
                                                aria-hidden="true"
                                              />
                                            </a>
                                          ) : (
                                            <div className="space-y-0.5">
                                              <span className="block break-all font-medium text-slate-700">
                                                {label}
                                              </span>
                                              <span className="inline-flex items-center gap-1 rounded bg-red-50 px-1.5 py-0.5 text-[10px] font-semibold text-red-700">
                                                <ShieldAlert
                                                  className="h-3 w-3"
                                                  aria-hidden="true"
                                                />
                                                <span>Blocked unsafe URL</span>
                                              </span>
                                            </div>
                                          )}
                                          {src.own && (
                                            <span className="shrink-0 rounded-full bg-emerald-100 px-2 py-0.5 text-[10px] font-semibold text-emerald-800">
                                              Own
                                            </span>
                                          )}
                                        </div>
                                        <p className="mt-0.5 font-mono text-[10px] text-slate-500">
                                          {src.domain}
                                        </p>
                                      </div>
                                    );
                                  })}
                                </div>
                              )}
                            </div>
                          )}
                        </td>

                        <td className="px-4 py-3 text-right">
                          {isTracked ? (
                            <span className="inline-flex items-center gap-1 rounded-lg border border-slate-200 bg-slate-100 px-2.5 py-1.5 text-[11px] font-medium text-slate-600">
                              <BookmarkCheck className="h-3.5 w-3.5" aria-hidden="true" />
                              <span>Tracked</span>
                            </span>
                          ) : (
                            <button
                              type="button"
                              onClick={() => void handleTrackPrompt(item)}
                              disabled={isTrackingThis}
                              className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-[11px] font-medium text-slate-800 hover:bg-slate-50 disabled:opacity-60"
                            >
                              {isTrackingThis ? (
                                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                              ) : (
                                <BookmarkPlus className="h-3.5 w-3.5" aria-hidden="true" />
                              )}
                              <span>Track Prompt</span>
                            </button>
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
      )}
    </div>
  );
}
