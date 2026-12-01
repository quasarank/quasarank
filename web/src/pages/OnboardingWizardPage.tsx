import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  Check,
  ExternalLink,
  Globe,
  Info,
  Loader2,
  Plus,
  RefreshCw,
  Sparkles,
  Trash2,
} from 'lucide-react';
import { useMemo, useRef, useState, type FormEvent } from 'react';
import { Link, useNavigate } from 'react-router';
import { useWorkspace } from '../components/AppShell';
import {
  ApiError,
  createProject,
  fetchBudgetSummary,
  fetchHealth,
  isEstimateOnlyResponse,
  researchProjectWebsite,
  saveOnboarding,
  saveProjectWebsiteSetup,
  scrapeOnboarding,
  updateProject,
  type CompetitorInput,
  type KeyPageInput,
  type KeyPageRole,
  type SiteReadResult,
  type SuggestedTopicDraft,
  type VerifiedCompetitorDraft,
  type WebsiteResearchResponse,
} from '../lib/api';
import {
  DEFAULT_LANGUAGE,
  DEFAULT_LOCATION_CODE,
  DEFAULT_MARKET_COUNTRY,
  MARKET_OPTIONS,
  countRunes,
  getDefaultLanguageForLocation,
  getLanguageLabel,
  getMarketByCountry,
  normalizeClientDomain,
} from '../lib/markets';
import { safeExternalHref } from '../lib/url';
import { truncateRunesAtWordBoundary } from '../lib/wordBoundary';

const PROSE_MAX_RUNES = 4000;
const PAGE_EXCERPT_MAX_RUNES = 500;
const MAX_PREVIEW_PAGES = 5;

const KEY_PAGE_ROLES: readonly KeyPageRole[] = ['hub', 'spoke', 'money', 'other'];

const AI_RESEARCH_STAGES: readonly string[] = [
  'Reading website pages (up to 3 pages)...',
  'Searching live Google SERPs & reading candidate competitor sites...',
  'Drafting brand identity, overview, topics & seed keywords...',
];

interface SyncedStep1Snapshot {
  projectId: string;
  name: string;
  brand_name: string | null;
  default_country: string;
  location_code: number;
  default_language: string;
}

function buildInitialOverview(result: SiteReadResult): string {
  const parts: string[] = [];
  for (const page of result.pages.slice(0, MAX_PREVIEW_PAGES)) {
    const heading = page.title?.trim() || page.url;
    const excerpt = truncateRunesAtWordBoundary(page.text, PAGE_EXCERPT_MAX_RUNES);
    if (excerpt) {
      parts.push(`${heading}: ${excerpt}`);
    }
  }
  const combined = parts.join('\n\n');
  return truncateRunesAtWordBoundary(combined, PROSE_MAX_RUNES);
}

function buildInitialKeyPages(result: SiteReadResult): KeyPageInput[] {
  const sourceUrls =
    result.discovered_urls && result.discovered_urls.length > 0
      ? result.discovered_urls
      : result.pages.map((page) => page.url);
  const seen = new Set<string>();
  const out: KeyPageInput[] = [];
  for (const rawUrl of sourceUrls) {
    const trimmed = rawUrl.trim();
    if (!trimmed || seen.has(trimmed)) {
      continue;
    }
    seen.add(trimmed);
    out.push({ url: trimmed, role: 'other' });
    if (out.length >= 20) {
      break;
    }
  }
  return out;
}

export function OnboardingWizardPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { projects, setActiveProjectId } = useWorkspace();

  const [step, setStep] = useState<1 | 2 | 3>(1);

  // Step 1 state
  const [name, setName] = useState('');
  const [domainInput, setDomainInput] = useState('');
  const [brandName, setBrandName] = useState('');
  const [country, setCountry] = useState(DEFAULT_MARKET_COUNTRY);
  const [locationCode, setLocationCode] = useState(DEFAULT_LOCATION_CODE);
  const [language, setLanguage] = useState(DEFAULT_LANGUAGE);
  const [allowJsFallback, setAllowJsFallback] = useState(false);
  const [forceLocalScrape, setForceLocalScrape] = useState(false);
  const [step1Error, setStep1Error] = useState<string | null>(null);

  // Step 2 local scrape state
  const [scrapeResult, setScrapeResult] = useState<SiteReadResult | null>(null);
  const [scrapeBlockedReason, setScrapeBlockedReason] = useState<string | null>(null);
  const [pendingScrapeSeq, setPendingScrapeSeq] = useState<number | null>(null);
  const scrapeSeqRef = useRef(0);
  const lastScrapedDomainRef = useRef<string | null>(null);

  // Step 2 AI website research state
  const [aiResearchResult, setAiResearchResult] = useState<WebsiteResearchResponse | null>(null);
  const [aiResearchError, setAiResearchError] = useState<{
    code?: string;
    message: string;
  } | null>(null);
  const [pendingResearchSeq, setPendingResearchSeq] = useState<number | null>(null);
  const researchSeqRef = useRef(0);
  const lastResearchedDomainRef = useRef<string | null>(null);
  const lastSyncedStep1Ref = useRef<SyncedStep1Snapshot | null>(null);
  const activeResearchProjectIdRef = useRef<string | null>(null);

  // Step 3 state (shared + AI structured setup review)
  const [reviewBrandName, setReviewBrandName] = useState('');
  const [businessOverview, setBusinessOverview] = useState('');
  const [competitors, setCompetitors] = useState<CompetitorInput[]>([]);
  const [verifiedCompetitors, setVerifiedCompetitors] = useState<VerifiedCompetitorDraft[]>([]);
  const [newCompetitorDomain, setNewCompetitorDomain] = useState('');
  const [newCompetitorName, setNewCompetitorName] = useState('');
  const [newCompetitorNotes, setNewCompetitorNotes] = useState('');
  const [competitorError, setCompetitorError] = useState<string | null>(null);

  const [suggestedTopics, setSuggestedTopics] = useState<SuggestedTopicDraft[]>([]);
  const [suggestedKeywords, setSuggestedKeywords] = useState<string[]>([]);
  const [excludedKeywords, setExcludedKeywords] = useState<Set<string>>(() => new Set());
  const [runSeededTracking, setRunSeededTracking] = useState(false);

  const [keyPages, setKeyPages] = useState<KeyPageInput[]>([]);
  const [newKeyPageUrl, setNewKeyPageUrl] = useState('');
  const [newKeyPageRole, setNewKeyPageRole] = useState<KeyPageRole>('other');
  const [keyPageError, setKeyPageError] = useState<string | null>(null);
  const [createdProjectId, setCreatedProjectId] = useState<string | null>(null);
  const createdProjectIdRef = useRef<string | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);

  const healthQuery = useQuery({
    queryKey: ['health'],
    queryFn: fetchHealth,
    retry: false,
  });

  const budgetQuery = useQuery({
    queryKey: ['budget-summary'],
    queryFn: () => fetchBudgetSummary(),
    retry: false,
  });

  const jsRendererSlot = healthQuery.data?.slots['data.js_renderer'] ?? 'stub';
  const jsRendererAvailable = jsRendererSlot === 'remote_api' || jsRendererSlot === 'local';

  const openRouterConfigured = budgetQuery.data?.providers.openrouter.configured === true;
  const dataForSEOConfigured = budgetQuery.data?.providers.dataforseo.configured === true;
  const aiResearchMode = openRouterConfigured && !forceLocalScrape;
  const usingAiReview = aiResearchMode && aiResearchResult !== null;

  const selectedMarket = useMemo(
    () => getMarketByCountry(country) ?? MARKET_OPTIONS[0],
    [country],
  );

  const availableLanguages = useMemo(() => {
    const langs = selectedMarket?.languages ?? [DEFAULT_LANGUAGE];
    if (langs.includes(language)) {
      return langs;
    }
    return [...langs, language];
  }, [selectedMarket, language]);

  const normalizedProjectDomain = useMemo(
    () => normalizeClientDomain(domainInput),
    [domainInput],
  );

  interface ScrapeRequestVars {
    target: string;
    seq: number;
    domainChanged: boolean;
  }

  const scrapeMutation = useMutation({
    mutationFn: ({ target }: ScrapeRequestVars) =>
      scrapeOnboarding({
        target,
        max_pages: MAX_PREVIEW_PAGES,
        allow_js_fallback: jsRendererAvailable && allowJsFallback,
      }),
    onSuccess: (result, vars) => {
      if (vars.seq !== scrapeSeqRef.current) {
        return;
      }
      setPendingScrapeSeq(null);
      setScrapeResult(result);
      if (result.blocked || result.pages.length === 0) {
        setScrapeBlockedReason(
          'This website could not be read automatically (blocked by bot protection or unreachable). You can continue to Step 3 and enter project context manually.',
        );
      } else {
        setScrapeBlockedReason(null);
        setBusinessOverview((prev) =>
          vars.domainChanged || !prev.trim() ? buildInitialOverview(result) : prev,
        );
        setKeyPages((prev) =>
          vars.domainChanged || prev.length === 0 ? buildInitialKeyPages(result) : prev,
        );
      }
    },
    onError: (error, vars) => {
      if (vars.seq !== scrapeSeqRef.current) {
        return;
      }
      setPendingScrapeSeq(null);
      setScrapeResult(null);
      if (error instanceof ApiError && error.code === 'TARGET_BLOCKED') {
        setScrapeBlockedReason(
          `This website could not be read (${error.message}). You can still continue to Step 3 and fill in project context manually.`,
        );
      } else if (error instanceof Error) {
        setScrapeBlockedReason(
          `This website could not be read (${error.message}). You can still continue to Step 3 and fill in project context manually.`,
        );
      } else {
        setScrapeBlockedReason(
          'This website could not be read. You can still continue to Step 3 and enter project context manually.',
        );
      }
    },
  });

  interface AiResearchRequestVars {
    normalizedDomain: string;
    trimmedName: string;
    trimmedBrand: string;
    country: string;
    locationCode: number;
    language: string;
    seq: number;
    domainChanged: boolean;
  }

  const aiResearchMutation = useMutation({
    mutationFn: async (vars: AiResearchRequestVars) => {
      const unconfiguredDefault = projects.find(
        (project) =>
          project.archived_at === null &&
          project.name === 'Default' &&
          project.domain === null,
      );

      let targetProjectId: string;
      let newlyCreated = false;
      let reusingDefault = false;
      const existingCreatedId =
        createdProjectIdRef.current ?? createdProjectId ?? activeResearchProjectIdRef.current;

      if (existingCreatedId) {
        targetProjectId = existingCreatedId;
      } else if (unconfiguredDefault) {
        targetProjectId = unconfiguredDefault.id;
        reusingDefault = true;
      } else {
        const created = await createProject({
          name: vars.trimmedName,
          brand_name: vars.trimmedBrand || undefined,
          default_country: vars.country,
          location_code: vars.locationCode,
          default_language: vars.language,
        });
        createdProjectIdRef.current = created.id;
        setCreatedProjectId(created.id);
        targetProjectId = created.id;
        newlyCreated = true;
        lastSyncedStep1Ref.current = {
          projectId: created.id,
          name: vars.trimmedName,
          brand_name: vars.trimmedBrand || null,
          default_country: vars.country,
          location_code: vars.locationCode,
          default_language: vars.language,
        };
      }

      activeResearchProjectIdRef.current = targetProjectId;

      const desiredBrand: string | null = vars.trimmedBrand || null;
      const prevSync = lastSyncedStep1Ref.current;
      const step1ChangedSinceSync =
        prevSync === null ||
        prevSync.projectId !== targetProjectId ||
        prevSync.name !== vars.trimmedName ||
        prevSync.brand_name !== desiredBrand ||
        prevSync.default_country !== vars.country ||
        prevSync.location_code !== vars.locationCode ||
        prevSync.default_language !== vars.language;

      // Sync project identity & market BEFORE calling POST .../website/research so
      // WebsiteService.Research executes in the selected market/language.
      if (reusingDefault || (!newlyCreated && step1ChangedSinceSync)) {
        await updateProject(targetProjectId, {
          name: vars.trimmedName,
          brand_name: desiredBrand,
          default_country: vars.country,
          location_code: vars.locationCode,
          default_language: vars.language,
        });
        lastSyncedStep1Ref.current = {
          projectId: targetProjectId,
          name: vars.trimmedName,
          brand_name: desiredBrand,
          default_country: vars.country,
          location_code: vars.locationCode,
          default_language: vars.language,
        };
      }

      const rawResult = await researchProjectWebsite(targetProjectId, {
        website: `https://${vars.normalizedDomain}`,
      });
      if (isEstimateOnlyResponse(rawResult)) {
        throw new Error('Unexpected estimate-only response during website research.');
      }

      return { targetProjectId, research: rawResult };
    },
    onSuccess: ({ targetProjectId, research }, vars) => {
      if (vars.seq !== researchSeqRef.current) {
        return;
      }
      activeResearchProjectIdRef.current = targetProjectId;
      setPendingResearchSeq(null);
      setAiResearchError(null);
      setAiResearchResult(research);
      void queryClient.invalidateQueries({ queryKey: ['projects'] });

      setReviewBrandName(research.name.trim() || vars.trimmedBrand || vars.trimmedName);
      setBusinessOverview(truncateRunesAtWordBoundary(research.overview, PROSE_MAX_RUNES));
      setVerifiedCompetitors(research.competitors.map((comp) => ({ ...comp })));
      setSuggestedTopics(
        research.suggested_topics.map((topic) => ({
          name: topic.name,
          prompts: [...topic.prompts],
        })),
      );
      setSuggestedKeywords([...research.suggested_keywords]);
      setExcludedKeywords(new Set());
      setKeyPages((prev) => {
        if (vars.domainChanged || prev.length === 0) {
          const seededDomain = research.domain.trim() || vars.normalizedDomain;
          return [{ url: `https://${seededDomain}`, role: 'other' }];
        }
        return prev;
      });
    },
    onError: (error, vars) => {
      if (vars.seq !== researchSeqRef.current) {
        return;
      }
      setPendingResearchSeq(null);
      setAiResearchResult(null);
      if (createdProjectIdRef.current !== null) {
        void queryClient.invalidateQueries({ queryKey: ['projects'] });
      }
      if (error instanceof ApiError) {
        setAiResearchError({ code: error.code, message: error.message });
      } else if (error instanceof Error) {
        setAiResearchError({ message: error.message });
      } else {
        setAiResearchError({
          message: 'Automated website research could not complete. Try again or switch to Free Local Scrape.',
        });
      }
    },
  });

  const isScraping = pendingScrapeSeq !== null;
  const isResearching = pendingResearchSeq !== null;

  function triggerScrape(target: string) {
    const domainChanged =
      lastScrapedDomainRef.current !== null && lastScrapedDomainRef.current !== target;
    if (domainChanged) {
      setBusinessOverview('');
      setKeyPages([]);
      setSaveError(null);
    }
    lastScrapedDomainRef.current = target;
    const seq = scrapeSeqRef.current + 1;
    scrapeSeqRef.current = seq;
    setPendingScrapeSeq(seq);
    setScrapeResult(null);
    setScrapeBlockedReason(null);
    scrapeMutation.mutate({ target, seq, domainChanged });
  }

  function triggerAiResearch(normalizedDomain: string) {
    const domainChanged =
      lastResearchedDomainRef.current !== null &&
      lastResearchedDomainRef.current !== normalizedDomain;
    if (domainChanged) {
      setBusinessOverview('');
      setVerifiedCompetitors([]);
      setSuggestedTopics([]);
      setSuggestedKeywords([]);
      setExcludedKeywords(new Set());
      setKeyPages([]);
      setSaveError(null);
    }
    lastResearchedDomainRef.current = normalizedDomain;
    const seq = researchSeqRef.current + 1;
    researchSeqRef.current = seq;
    setPendingResearchSeq(seq);
    setAiResearchResult(null);
    setAiResearchError(null);
    aiResearchMutation.mutate({
      normalizedDomain,
      trimmedName: name.trim(),
      trimmedBrand: brandName.trim(),
      country,
      locationCode,
      language,
      seq,
      domainChanged,
    });
  }

  const saveMutation = useMutation({
    mutationFn: async () => {
      const normalized = normalizeClientDomain(domainInput);
      if (!normalized) {
        throw new Error('Enter a valid website domain (for example, acme.com).');
      }
      const trimmedName = name.trim();
      const trimmedBrand = brandName.trim();
      const trimmedOverview = businessOverview.trim();

      const unconfiguredDefault = projects.find(
        (project) =>
          project.archived_at === null &&
          project.name === 'Default' &&
          project.domain === null,
      );

      let targetProjectId: string;
      const existingCreatedId =
        createdProjectIdRef.current ?? createdProjectId ?? activeResearchProjectIdRef.current;
      if (existingCreatedId) {
        targetProjectId = existingCreatedId;
      } else if (unconfiguredDefault) {
        targetProjectId = unconfiguredDefault.id;
      } else {
        const created = await createProject({
          name: trimmedName,
          brand_name: trimmedBrand || undefined,
          domain: normalized,
          default_country: country,
          location_code: locationCode,
          default_language: language,
        });
        createdProjectIdRef.current = created.id;
        setCreatedProjectId(created.id);
        targetProjectId = created.id;
      }

      if (usingAiReview) {
        const selectedKeywords = suggestedKeywords.filter((kw) => !excludedKeywords.has(kw));
        const cleanedTopics: SuggestedTopicDraft[] = suggestedTopics
          .map((topic) => ({
            name: topic.name.trim(),
            prompts: topic.prompts.map((p) => p.trim()).filter((p) => p.length > 0),
          }))
          .filter((topic) => topic.name.length > 0);

        const setupRes = await saveProjectWebsiteSetup(targetProjectId, {
          name: reviewBrandName.trim() || trimmedBrand || trimmedName,
          domain: normalized,
          overview: trimmedOverview,
          competitors: verifiedCompetitors.map((comp) => ({
            name: comp.name.trim() || comp.domain,
            domain: comp.domain,
            ...(comp.notes.trim() ? { notes: comp.notes.trim() } : {}),
            ...(comp.source_url?.trim() ? { source_url: comp.source_url.trim() } : {}),
          })),
          suggested_topics: cleanedTopics,
          suggested_keywords: selectedKeywords,
          key_pages: keyPages.map((kp) => ({
            url: kp.url,
            role: kp.role ?? 'other',
            ...(kp.topic ? { topic: kp.topic } : {}),
            ...(kp.notes ? { notes: kp.notes } : {}),
          })),
          run_seeded_tracking: runSeededTracking,
        });
        return { kind: 'ai_setup' as const, project: setupRes.project };
      }

      const onboardingRes = await saveOnboarding(targetProjectId, {
        name: trimmedName,
        brand_name: trimmedBrand || undefined,
        domain: normalized,
        default_country: country,
        location_code: locationCode,
        default_language: language,
        business_overview: trimmedOverview || undefined,
        competitors: competitors.length > 0 ? competitors : undefined,
        key_pages: keyPages.length > 0 ? keyPages : undefined,
      });
      return {
        kind: 'local_onboarding' as const,
        project: onboardingRes.project,
        context: onboardingRes.context,
      };
    },
    onSuccess: (saved) => {
      setSaveError(null);
      setActiveProjectId(saved.project.id);
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
      if (saved.kind === 'local_onboarding') {
        queryClient.setQueryData(['project-context', saved.project.id], {
          context: saved.context,
        });
      } else {
        void queryClient.invalidateQueries({ queryKey: ['project-context', saved.project.id] });
      }
      void navigate(`/projects/${saved.project.id}/context`);
    },
    onError: (error) => {
      if (createdProjectIdRef.current !== null) {
        void queryClient.invalidateQueries({ queryKey: ['projects'] });
      }
      if (error instanceof Error) {
        setSaveError(error.message);
      } else {
        setSaveError('Unable to save onboarding configuration.');
      }
    },
  });

  function handleCountryChange(nextCountry: string) {
    setCountry(nextCountry);
    const market = getMarketByCountry(nextCountry);
    if (market) {
      setLocationCode(market.locationCode);
      setLanguage(getDefaultLanguageForLocation(market.locationCode));
    }
  }

  function handleStep1Submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = name.trim();
    if (!trimmedName || countRunes(trimmedName) > 120) {
      setStep1Error('Project Name is required and must be 120 characters or fewer.');
      return;
    }
    const normalized = normalizeClientDomain(domainInput);
    if (!normalized) {
      setStep1Error('Enter a valid public website domain (for example, acme.com).');
      return;
    }
    if (countRunes(brandName.trim()) > 120) {
      setStep1Error('Brand Name must be 120 characters or fewer.');
      return;
    }

    setStep1Error(null);
    setStep(2);
    if (aiResearchMode) {
      triggerAiResearch(normalized);
    } else {
      triggerScrape(normalized);
    }
  }

  function handleSwitchToFreeLocalScrape() {
    researchSeqRef.current += 1;
    setPendingResearchSeq(null);
    setAiResearchError(null);
    setAiResearchResult(null);
    setForceLocalScrape(true);
    if (normalizedProjectDomain) {
      triggerScrape(normalizedProjectDomain);
    }
  }

  function handleSwitchToManualReview() {
    researchSeqRef.current += 1;
    setPendingResearchSeq(null);
    setAiResearchError(null);
    setAiResearchResult(null);
    setForceLocalScrape(true);
    setStep(3);
  }

  function handleAddCompetitor() {
    const normalizedComp = normalizeClientDomain(newCompetitorDomain);
    if (!normalizedComp) {
      setCompetitorError('Enter a valid competitor domain (for example, rival.io).');
      return;
    }
    if (normalizedProjectDomain && normalizedComp === normalizedProjectDomain) {
      setCompetitorError('Project domain cannot be listed as a competitor.');
      return;
    }

    if (usingAiReview) {
      if (verifiedCompetitors.some((item) => item.domain === normalizedComp)) {
        setCompetitorError('That competitor domain is already in the list.');
        return;
      }
      const trimmedCompName = newCompetitorName.trim() || normalizedComp;
      const trimmedCompNotes = newCompetitorNotes.trim();
      setVerifiedCompetitors((prev) => [
        ...prev,
        {
          domain: normalizedComp,
          name: trimmedCompName,
          notes: trimmedCompNotes,
        },
      ]);
      setNewCompetitorDomain('');
      setNewCompetitorName('');
      setNewCompetitorNotes('');
      setCompetitorError(null);
      return;
    }

    if (competitors.some((item) => item.domain === normalizedComp)) {
      setCompetitorError('That competitor domain is already in the list.');
      return;
    }
    const trimmedCompName = newCompetitorName.trim();
    setCompetitors((prev) => [
      ...prev,
      {
        domain: normalizedComp,
        name: trimmedCompName || undefined,
      },
    ]);
    setNewCompetitorDomain('');
    setNewCompetitorName('');
    setCompetitorError(null);
  }

  function handleRemoveCompetitor(domainToRemove: string) {
    if (usingAiReview) {
      setVerifiedCompetitors((prev) => prev.filter((item) => item.domain !== domainToRemove));
      return;
    }
    setCompetitors((prev) => prev.filter((item) => item.domain !== domainToRemove));
  }

  function handleUpdateTopicName(topicIndex: number, nextName: string) {
    setSuggestedTopics((prev) =>
      prev.map((topic, idx) => (idx === topicIndex ? { ...topic, name: nextName } : topic)),
    );
  }

  function handleUpdateTopicPrompt(topicIndex: number, promptIndex: number, nextPrompt: string) {
    setSuggestedTopics((prev) =>
      prev.map((topic, idx) =>
        idx === topicIndex
          ? {
              ...topic,
              prompts: topic.prompts.map((p, pIdx) => (pIdx === promptIndex ? nextPrompt : p)),
            }
          : topic,
      ),
    );
  }

  function handleRemoveTopic(topicIndex: number) {
    setSuggestedTopics((prev) => prev.filter((_, idx) => idx !== topicIndex));
  }

  function handleToggleSuggestedKeyword(keyword: string) {
    setExcludedKeywords((prev) => {
      const next = new Set(prev);
      if (next.has(keyword)) {
        next.delete(keyword);
      } else {
        next.add(keyword);
      }
      return next;
    });
  }

  function handleAddKeyPage() {
    const trimmed = newKeyPageUrl.trim();
    if (!trimmed) {
      setKeyPageError('Enter a page URL to add.');
      return;
    }
    const candidate = trimmed.includes('://') ? trimmed : `https://${trimmed}`;
    try {
      const parsed = new URL(candidate);
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
        setKeyPageError('Key page URL must use http:// or https://.');
        return;
      }
    } catch {
      setKeyPageError('Enter a valid URL (for example, https://acme.com/pricing).');
      return;
    }
    if (keyPages.some((item) => item.url === candidate)) {
      setKeyPageError('That URL is already listed.');
      return;
    }
    setKeyPages((prev) => [...prev, { url: candidate, role: newKeyPageRole }]);
    setNewKeyPageUrl('');
    setNewKeyPageRole('other');
    setKeyPageError(null);
  }

  function handleUpdateKeyPageRole(index: number, nextRole: KeyPageRole) {
    setKeyPages((prev) =>
      prev.map((item, idx) => (idx === index ? { ...item, role: nextRole } : item)),
    );
  }

  function handleRemoveKeyPage(index: number) {
    setKeyPages((prev) => prev.filter((_, idx) => idx !== index));
  }

  const overviewRuneCount = countRunes(businessOverview);
  const overviewOverLimit = overviewRuneCount > PROSE_MAX_RUNES;

  function handleSaveSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const normalized = normalizeClientDomain(domainInput);
    if (!normalized) {
      setSaveError('Enter a valid website domain (for example, acme.com).');
      return;
    }
    if (overviewOverLimit) {
      setSaveError(`Business overview must not exceed ${PROSE_MAX_RUNES} characters.`);
      return;
    }
    if (usingAiReview && !businessOverview.trim()) {
      setSaveError('Business overview is required before saving setup.');
      return;
    }
    const activeCompetitors = usingAiReview ? verifiedCompetitors : competitors;
    const selfCompetitor = activeCompetitors.find(
      (comp) => normalizeClientDomain(comp.domain) === normalized,
    );
    if (selfCompetitor) {
      setSaveError(
        `Project domain (${normalized}) cannot be listed as a competitor. Remove it from Competitors before saving.`,
      );
      return;
    }
    setSaveError(null);
    saveMutation.mutate();
  }

  const previewPages = (scrapeResult?.pages ?? []).slice(0, MAX_PREVIEW_PAGES);

  const stepsMeta: Array<{ num: 1 | 2 | 3; label: string }> = [
    { num: 1, label: 'Site & Market' },
    { num: 2, label: aiResearchMode ? 'AI Website Research' : 'Scrape Preview' },
    { num: 3, label: usingAiReview ? 'Setup Review' : 'Context Review' },
  ];

  const showSerpSkippedBanner =
    aiResearchResult !== null &&
    aiResearchResult.competitors.length === 0 &&
    !aiResearchResult.preserve_competitors;

  return (
    <div className="mx-auto max-w-4xl px-6 py-8">
      <header className="mb-6">
        <h1 className="text-xl font-semibold text-slate-900">Set up your project</h1>
        <p className="mt-1 text-sm text-slate-600">
          Configure your B2B SaaS site identity and target market, preview up to 5 pages locally, and
          initialize your B2B SaaS SEO &amp; GEO Project Context.
        </p>
      </header>

      <ol className="mb-6 grid grid-cols-3 gap-3" aria-label="Onboarding steps">
        {stepsMeta.map((item) => {
          const isCurrent = step === item.num;
          const isCompleted = step > item.num;
          return (
            <li
              key={item.num}
              className={[
                'flex items-center gap-2.5 rounded-xl border px-4 py-3 text-sm font-medium',
                isCurrent
                  ? 'border-slate-900 bg-slate-900 text-white'
                  : isCompleted
                    ? 'border-emerald-200 bg-emerald-50 text-emerald-800'
                    : 'border-slate-200 bg-white text-slate-500',
              ].join(' ')}
            >
              <span
                className={[
                  'flex h-6 w-6 shrink-0 items-center justify-center rounded-full text-xs font-semibold',
                  isCurrent
                    ? 'bg-white text-slate-900'
                    : isCompleted
                      ? 'bg-emerald-600 text-white'
                      : 'bg-slate-100 text-slate-600',
                ].join(' ')}
              >
                {isCompleted ? <Check className="h-3.5 w-3.5" aria-hidden="true" /> : item.num}
              </span>
              <span>{item.label}</span>
            </li>
          );
        })}
      </ol>

      {step === 1 && (
        <form
          onSubmit={handleStep1Submit}
          className="space-y-5 rounded-xl border border-slate-200 bg-white p-6 shadow-xs"
        >
          {openRouterConfigured ? (
            <div
              data-testid="ai-research-mode-card"
              className="rounded-lg border border-indigo-200 bg-indigo-50/70 px-4 py-3"
            >
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="flex items-start gap-2.5">
                  <Sparkles className="mt-0.5 h-4 w-4 shrink-0 text-indigo-600" aria-hidden="true" />
                  <div className="text-xs text-indigo-950">
                    <p className="font-semibold">AI Website Research enabled</p>
                    <p className="mt-0.5 text-indigo-800">
                      Automatically drafts your brand identity, business overview, verified
                      competitors, AI topics, and seed keywords using OpenRouter
                      {dataForSEOConfigured ? ' + DataForSEO SERP verification' : ''}.
                    </p>
                  </div>
                </div>
                <label className="inline-flex items-center gap-2 text-xs font-medium text-slate-700">
                  <input
                    id="onboarding-force-local-scrape"
                    type="checkbox"
                    checked={forceLocalScrape}
                    onChange={(event) => setForceLocalScrape(event.target.checked)}
                    className="h-4 w-4 rounded border-slate-300 text-slate-900"
                  />
                  <span>Use Free Local Scrape Only ($0)</span>
                </label>
              </div>
            </div>
          ) : (
            budgetQuery.isSuccess && (
              <div
                data-testid="ai-research-unconfigured-banner"
                className="flex items-start gap-2.5 rounded-lg border border-slate-200 bg-slate-50 px-4 py-3 text-xs text-slate-700"
              >
                <Info className="mt-0.5 h-4 w-4 shrink-0 text-slate-500" aria-hidden="true" />
                <p>
                  Running in zero-cost local scrape mode. Configure{' '}
                  <code className="rounded bg-slate-200/70 px-1 py-0.5 font-mono text-[11px]">
                    QUASARANK_OPENROUTER_API_KEY
                  </code>{' '}
                  in <code className="font-mono text-[11px]">.env.local</code> to unlock automated AI
                  Website Research. Inspect provider readiness in{' '}
                  <Link to="/status" className="font-medium text-slate-900 underline">
                    System Status
                  </Link>
                  .
                </p>
              </div>
            )
          )}

          <div className="grid gap-4 sm:grid-cols-2">
            <div>
              <label
                htmlFor="onboarding-name"
                className="block text-sm font-medium text-slate-700"
              >
                Project Name
              </label>
              <input
                id="onboarding-name"
                type="text"
                required
                maxLength={120}
                value={name}
                onChange={(event) => setName(event.target.value)}
                placeholder="Acme"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div>
              <label
                htmlFor="onboarding-domain"
                className="block text-sm font-medium text-slate-700"
              >
                Website Domain
              </label>
              <input
                id="onboarding-domain"
                type="text"
                required
                value={domainInput}
                onChange={(event) => setDomainInput(event.target.value)}
                placeholder="acme.com"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>
          </div>

          <div>
            <label
              htmlFor="onboarding-brand"
              className="block text-sm font-medium text-slate-700"
            >
              Brand Name <span className="font-normal text-slate-400">(optional)</span>
            </label>
            <input
              id="onboarding-brand"
              type="text"
              maxLength={120}
              value={brandName}
              onChange={(event) => setBrandName(event.target.value)}
              placeholder="Acme Inc"
              className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div className="grid gap-4 sm:grid-cols-2">
            <div>
              <label
                htmlFor="onboarding-country"
                className="block text-sm font-medium text-slate-700"
              >
                Country
              </label>
              <select
                id="onboarding-country"
                value={country}
                onChange={(event) => handleCountryChange(event.target.value)}
                className="mt-1.5 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              >
                {MARKET_OPTIONS.map((option) => (
                  <option key={option.country} value={option.country}>
                    {option.label} ({option.country})
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label
                htmlFor="onboarding-language"
                className="block text-sm font-medium text-slate-700"
              >
                Language
              </label>
              <select
                id="onboarding-language"
                value={language}
                onChange={(event) => setLanguage(event.target.value)}
                className="mt-1.5 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              >
                {availableLanguages.map((code) => (
                  <option key={code} value={code}>
                    {getLanguageLabel(code)} ({code})
                  </option>
                ))}
              </select>
            </div>
          </div>

          {!aiResearchMode && (
            <div className="rounded-lg border border-slate-200 bg-slate-50 px-4 py-3">
              <label className="flex items-start gap-2.5 text-sm text-slate-700">
                <input
                  id="onboarding-js-fallback"
                  type="checkbox"
                  checked={jsRendererAvailable && allowJsFallback}
                  disabled={!jsRendererAvailable}
                  onChange={(event) => setAllowJsFallback(event.target.checked)}
                  className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 disabled:opacity-50"
                />
                <span>
                  <span className="font-medium text-slate-900">
                    Use JS Renderer fallback if blocked
                  </span>
                  <span className="block text-xs text-slate-500">
                    {jsRendererAvailable
                      ? `Active renderer slot: ${jsRendererSlot}. Falls back only on bot-block or empty SPA shells.`
                      : 'Unavailable while data.js_renderer slot is configured as stub.'}
                  </span>
                </span>
              </label>
            </div>
          )}

          {step1Error && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{step1Error}</span>
            </div>
          )}

          <div className="flex justify-end">
            <button
              type="submit"
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800"
            >
              <span>{aiResearchMode ? 'Research Website' : 'Scan Website'}</span>
              <ArrowRight className="h-4 w-4" aria-hidden="true" />
            </button>
          </div>
        </form>
      )}

      {step === 2 && aiResearchMode && (
        <div className="space-y-5 rounded-xl border border-slate-200 bg-white p-6 shadow-xs">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 className="text-base font-semibold text-slate-900">AI Website Research</h2>
              <p className="text-xs text-slate-500">
                Analyzing{' '}
                <span className="font-mono text-slate-700">
                  {normalizedProjectDomain ?? domainInput}
                </span>{' '}
                in {selectedMarket?.label ?? country} ({language}).
              </p>
            </div>
            <button
              type="button"
              onClick={() => {
                if (normalizedProjectDomain) {
                  triggerAiResearch(normalizedProjectDomain);
                }
              }}
              disabled={isResearching || !normalizedProjectDomain}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              <RefreshCw
                className={`h-3.5 w-3.5 ${isResearching ? 'animate-spin' : ''}`}
                aria-hidden="true"
              />
              <span>Re-run Research</span>
            </button>
          </div>

          {isResearching && (
            <div
              data-testid="ai-research-progress"
              className="space-y-3 rounded-lg border border-indigo-200 bg-indigo-50/50 p-5"
            >
              <div className="flex items-center gap-2.5 text-sm font-medium text-indigo-950">
                <Loader2 className="h-4 w-4 animate-spin text-indigo-600" aria-hidden="true" />
                <span>Researching website and verifying B2B competitors...</span>
              </div>
              <ol className="space-y-1.5 pl-6 text-xs text-indigo-900">
                {AI_RESEARCH_STAGES.map((stage) => (
                  <li key={stage} className="list-disc">
                    {stage}
                  </li>
                ))}
              </ol>
            </div>
          )}

          {!isResearching && aiResearchError && (
            <div
              role="alert"
              data-testid="ai-research-error-alert"
              className="space-y-3 rounded-lg border border-amber-300 bg-amber-50 p-4 text-sm text-amber-950"
            >
              <div className="flex items-start gap-2.5">
                <AlertTriangle
                  className="mt-0.5 h-5 w-5 shrink-0 text-amber-600"
                  aria-hidden="true"
                />
                <div>
                  <p className="font-semibold">
                    {aiResearchError.code === 'BUDGET_EXCEEDED'
                      ? 'Budget limit reached for automated AI research'
                      : 'Automated website research could not complete'}
                  </p>
                  <p className="mt-1 text-xs text-amber-900">{aiResearchError.message}</p>
                </div>
              </div>
              <div className="flex flex-wrap gap-2 pl-7">
                <button
                  type="button"
                  onClick={handleSwitchToFreeLocalScrape}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800"
                >
                  <span>Use Free Local Scrape ($0)</span>
                </button>
                <button
                  type="button"
                  onClick={handleSwitchToManualReview}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-amber-400 bg-white px-3 py-1.5 text-xs font-medium text-amber-950 hover:bg-amber-100"
                >
                  <span>Continue to Manual Context Review</span>
                </button>
              </div>
            </div>
          )}

          {!isResearching && aiResearchResult && (
            <div className="space-y-4">
              <div className="flex items-start gap-2.5 rounded-lg border border-emerald-200 bg-emerald-50 p-4 text-sm text-emerald-950">
                <Check className="mt-0.5 h-4 w-4 shrink-0 text-emerald-600" aria-hidden="true" />
                <div>
                  <p className="font-semibold">Website research ready</p>
                  <p className="mt-0.5 text-xs text-emerald-800">
                    Drafted brand profile for{' '}
                    <span className="font-medium">{aiResearchResult.name}</span>,{' '}
                    {aiResearchResult.competitors.length} verified competitor(s),{' '}
                    {aiResearchResult.suggested_topics.length} AI topic(s), and{' '}
                    {aiResearchResult.suggested_keywords.length} seed keyword(s).
                  </p>
                </div>
              </div>

              {showSerpSkippedBanner && (
                <div
                  data-testid="serp-skipped-banner"
                  className="flex items-start gap-2.5 rounded-lg border border-sky-200 bg-sky-50 px-4 py-3 text-xs text-sky-900"
                >
                  <Info className="mt-0.5 h-4 w-4 shrink-0 text-sky-600" aria-hidden="true" />
                  <span>
                    Live competitor search was unavailable or skipped; your drafted business
                    overview, topics, and seed keywords were preserved and you can add competitors
                    manually in Step 3.
                  </span>
                </div>
              )}

              <div className="rounded-lg border border-slate-200 bg-slate-50 p-4 text-xs text-slate-700">
                <p className="font-semibold text-slate-900">Drafted Business Overview</p>
                <p className="mt-1.5 whitespace-pre-wrap">{aiResearchResult.overview}</p>
              </div>
            </div>
          )}

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => {
                researchSeqRef.current += 1;
                setPendingResearchSeq(null);
                setStep(1);
              }}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
            >
              <ArrowLeft className="h-4 w-4" aria-hidden="true" />
              <span>Back</span>
            </button>
            <button
              type="button"
              disabled={isResearching || !aiResearchResult}
              onClick={() => setStep(3)}
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
            >
              <span>Continue to Setup Review</span>
              <ArrowRight className="h-4 w-4" aria-hidden="true" />
            </button>
          </div>
        </div>
      )}

      {step === 2 && !aiResearchMode && (
        <div className="space-y-5 rounded-xl border border-slate-200 bg-white p-6 shadow-xs">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 className="text-base font-semibold text-slate-900">Lightweight Scrape Preview</h2>
              <p className="text-xs text-slate-500">
                Inspecting up to 5 pages from{' '}
                <span className="font-mono text-slate-700">
                  {normalizedProjectDomain ?? domainInput}
                </span>{' '}
                (capped at 4,000 characters per page).
              </p>
            </div>
            <button
              type="button"
              onClick={() => {
                if (normalizedProjectDomain) {
                  triggerScrape(normalizedProjectDomain);
                }
              }}
              disabled={isScraping || !normalizedProjectDomain}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              <RefreshCw
                className={`h-3.5 w-3.5 ${isScraping ? 'animate-spin' : ''}`}
                aria-hidden="true"
              />
              <span>Rescan</span>
            </button>
          </div>

          {isScraping && (
            <div className="flex items-center justify-center gap-3 rounded-lg border border-slate-200 bg-slate-50 px-6 py-10 text-sm text-slate-600">
              <Loader2 className="h-5 w-5 animate-spin text-slate-700" aria-hidden="true" />
              <span>Reading website pages...</span>
            </div>
          )}

          {!isScraping && scrapeBlockedReason && (
            <div
              role="alert"
              data-testid="scrape-blocked-alert"
              className="flex items-start gap-3 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-900"
            >
              <AlertTriangle
                className="mt-0.5 h-5 w-5 shrink-0 text-amber-600"
                aria-hidden="true"
              />
              <div>
                <p className="font-medium">Automatic website scan could not complete</p>
                <p className="mt-1 text-amber-800">{scrapeBlockedReason}</p>
              </div>
            </div>
          )}

          {!isScraping && previewPages.length > 0 && (
            <div className="space-y-3">
              {previewPages.map((page) => {
                const chars = countRunes(page.text);
                const excerpt = truncateRunesAtWordBoundary(page.text, PAGE_EXCERPT_MAX_RUNES);
                return (
                  <article
                    key={page.url}
                    data-testid="scraped-page-card"
                    className="rounded-lg border border-slate-200 bg-slate-50 p-4"
                  >
                    <div className="flex flex-wrap items-start justify-between gap-2">
                      <div className="min-w-0">
                        <h3 className="truncate text-sm font-semibold text-slate-900">
                          {page.title?.trim() || 'Untitled page'}
                        </h3>
                        <p className="mt-0.5 flex items-center gap-1 truncate font-mono text-xs text-slate-500">
                          <Globe className="h-3 w-3 shrink-0" aria-hidden="true" />
                          <span className="truncate">{page.url}</span>
                        </p>
                      </div>
                      <div className="flex shrink-0 items-center gap-2">
                        {page.rendered_via_js && (
                          <span className="inline-flex items-center gap-1 rounded-full bg-indigo-50 px-2.5 py-0.5 text-xs font-medium text-indigo-700 ring-1 ring-indigo-600/20 ring-inset">
                            <Sparkles className="h-3 w-3" aria-hidden="true" />
                            JS Rendered
                          </span>
                        )}
                        <span className="rounded-full bg-white px-2.5 py-0.5 font-mono text-xs text-slate-600 ring-1 ring-slate-200 ring-inset">
                          {chars.toLocaleString('en-US')} / 4,000 chars
                        </span>
                      </div>
                    </div>
                    {excerpt && (
                      <p
                        data-testid="scraped-page-excerpt"
                        className="mt-2.5 whitespace-pre-wrap rounded-md border border-slate-200 bg-white p-2.5 text-xs text-slate-700"
                      >
                        {excerpt}
                      </p>
                    )}
                    {chars > PAGE_EXCERPT_MAX_RUNES && (
                      <details className="mt-2">
                        <summary className="cursor-pointer text-xs font-medium text-slate-700 hover:text-slate-900">
                          Preview full extracted text
                        </summary>
                        <p className="mt-2 max-h-40 overflow-y-auto whitespace-pre-wrap rounded-md border border-slate-200 bg-white p-2.5 text-xs text-slate-700">
                          {page.text}
                        </p>
                      </details>
                    )}
                  </article>
                );
              })}
            </div>
          )}

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => {
                scrapeSeqRef.current += 1;
                setPendingScrapeSeq(null);
                setStep(1);
              }}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
            >
              <ArrowLeft className="h-4 w-4" aria-hidden="true" />
              <span>Back</span>
            </button>
            <button
              type="button"
              disabled={isScraping}
              onClick={() => setStep(3)}
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
            >
              <span>Continue to Context Review</span>
              <ArrowRight className="h-4 w-4" aria-hidden="true" />
            </button>
          </div>
        </div>
      )}

      {step === 3 && (
        <form
          onSubmit={handleSaveSubmit}
          className="space-y-6 rounded-xl border border-slate-200 bg-white p-6 shadow-xs"
        >
          {usingAiReview && (
            <div>
              <label
                htmlFor="onboarding-review-brand"
                className="block text-sm font-medium text-slate-900"
              >
                Brand Name
              </label>
              <input
                id="onboarding-review-brand"
                type="text"
                required
                maxLength={120}
                value={reviewBrandName}
                onChange={(event) => setReviewBrandName(event.target.value)}
                placeholder="Acme Inc"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>
          )}

          <div>
            <div className="flex items-center justify-between">
              <label
                htmlFor="onboarding-business-overview"
                className="block text-sm font-medium text-slate-900"
              >
                Business overview
              </label>
              <span
                className={`font-mono text-xs ${overviewOverLimit ? 'font-semibold text-red-600' : 'text-slate-500'}`}
              >
                {overviewRuneCount.toLocaleString('en-US')} / 4,000
              </span>
            </div>
            <textarea
              id="onboarding-business-overview"
              rows={5}
              value={businessOverview}
              onChange={(event) => setBusinessOverview(event.target.value)}
              placeholder="Summarize your B2B product, target buyers, positioning, and SEO/GEO priorities..."
              className={[
                'mt-1.5 block w-full rounded-lg border px-3 py-2 text-sm text-slate-900 shadow-xs focus:outline-none',
                overviewOverLimit
                  ? 'border-red-400 focus:border-red-600'
                  : 'border-slate-300 focus:border-slate-900',
              ].join(' ')}
            />
          </div>

          <section className="space-y-3 border-t border-slate-200 pt-5">
            <div>
              <h2 className="text-sm font-semibold text-slate-900">
                {usingAiReview ? 'Verified Competitors' : 'Competitors'}
              </h2>
              <p className="text-xs text-slate-500">
                Add competitor domains to track alongside{' '}
                <span className="font-mono">{normalizedProjectDomain ?? domainInput}</span>.
              </p>
            </div>

            <div
              className={
                usingAiReview
                  ? 'grid gap-2 sm:grid-cols-[1fr_1fr_1fr_auto]'
                  : 'grid gap-2 sm:grid-cols-[1fr_1fr_auto]'
              }
            >
              <input
                aria-label="Competitor domain"
                type="text"
                value={newCompetitorDomain}
                onChange={(event) => setNewCompetitorDomain(event.target.value)}
                placeholder="competitor.com"
                className="rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
              <input
                aria-label="Competitor name"
                type="text"
                value={newCompetitorName}
                onChange={(event) => setNewCompetitorName(event.target.value)}
                placeholder="Competitor name (optional)"
                className="rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
              {usingAiReview && (
                <input
                  aria-label="Competitor notes"
                  type="text"
                  value={newCompetitorNotes}
                  onChange={(event) => setNewCompetitorNotes(event.target.value)}
                  placeholder="Notes (optional)"
                  className="rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
                />
              )}
              <button
                type="button"
                onClick={handleAddCompetitor}
                className="inline-flex items-center justify-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
              >
                <Plus className="h-4 w-4" aria-hidden="true" />
                <span>Add Competitor</span>
              </button>
            </div>

            {competitorError && (
              <p role="alert" className="text-xs font-medium text-red-600">
                {competitorError}
              </p>
            )}

            {usingAiReview
              ? verifiedCompetitors.length > 0 && (
                  <ul className="divide-y divide-slate-200 rounded-lg border border-slate-200">
                    {verifiedCompetitors.map((comp) => {
                      const safeSource = safeExternalHref(comp.source_url);
                      return (
                        <li
                          key={comp.domain}
                          className="flex items-start justify-between gap-3 px-3 py-2.5 text-sm"
                        >
                          <div className="min-w-0 space-y-1">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="font-medium text-slate-900">{comp.name}</span>
                              <span className="font-mono text-xs text-slate-600">
                                {comp.domain}
                              </span>
                              {safeSource && (
                                <a
                                  href={safeSource}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  className="inline-flex items-center gap-1 rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700 ring-1 ring-emerald-600/20 ring-inset hover:bg-emerald-100"
                                >
                                  <span>Verified source</span>
                                  <ExternalLink className="h-3 w-3" aria-hidden="true" />
                                </a>
                              )}
                            </div>
                            {comp.notes && (
                              <p className="text-xs text-slate-600">{comp.notes}</p>
                            )}
                          </div>
                          <button
                            type="button"
                            onClick={() => handleRemoveCompetitor(comp.domain)}
                            aria-label={`Remove competitor ${comp.domain}`}
                            className="rounded p-1 text-slate-400 hover:bg-slate-100 hover:text-red-600"
                          >
                            <Trash2 className="h-4 w-4" aria-hidden="true" />
                          </button>
                        </li>
                      );
                    })}
                  </ul>
                )
              : competitors.length > 0 && (
                  <ul className="divide-y divide-slate-200 rounded-lg border border-slate-200">
                    {competitors.map((comp) => (
                      <li
                        key={comp.domain}
                        className="flex items-center justify-between px-3 py-2 text-sm"
                      >
                        <div className="flex items-center gap-2">
                          <span className="font-mono text-slate-900">{comp.domain}</span>
                          {comp.name && (
                            <span className="text-xs text-slate-500">({comp.name})</span>
                          )}
                        </div>
                        <button
                          type="button"
                          onClick={() => handleRemoveCompetitor(comp.domain)}
                          aria-label={`Remove competitor ${comp.domain}`}
                          className="rounded p-1 text-slate-400 hover:bg-slate-100 hover:text-red-600"
                        >
                          <Trash2 className="h-4 w-4" aria-hidden="true" />
                        </button>
                      </li>
                    ))}
                  </ul>
                )}
          </section>

          {usingAiReview && suggestedTopics.length > 0 && (
            <section className="space-y-3 border-t border-slate-200 pt-5">
              <div>
                <h2 className="text-sm font-semibold text-slate-900">
                  Suggested AI Topics &amp; Prompts
                </h2>
                <p className="text-xs text-slate-500">
                  First 3 topics seed weekly AI tracking once AI Visibility is active.
                </p>
              </div>
              <div className="space-y-2.5">
                {suggestedTopics.map((topic, topicIdx) => (
                  <details
                    key={`topic-${topicIdx}`}
                    open={topicIdx === 0}
                    className="rounded-lg border border-slate-200 bg-slate-50 p-3"
                  >
                    <summary className="flex cursor-pointer items-center justify-between gap-2 text-xs font-semibold text-slate-800">
                      <span>
                        Topic {topicIdx + 1}: {topic.name || 'Untitled topic'} (
                        {topic.prompts.length} prompts)
                      </span>
                    </summary>
                    <div className="mt-3 space-y-2.5">
                      <div className="flex items-center gap-2">
                        <input
                          aria-label={`Topic ${topicIdx + 1} name`}
                          type="text"
                          value={topic.name}
                          onChange={(event) => handleUpdateTopicName(topicIdx, event.target.value)}
                          className="flex-1 rounded-md border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-900"
                        />
                        <button
                          type="button"
                          onClick={() => handleRemoveTopic(topicIdx)}
                          aria-label={`Remove topic ${topic.name || topicIdx + 1}`}
                          className="rounded p-1.5 text-slate-400 hover:bg-slate-200 hover:text-red-600"
                        >
                          <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                        </button>
                      </div>
                      <div className="space-y-1.5">
                        {topic.prompts.map((prompt, promptIdx) => (
                          <input
                            key={`topic-${topicIdx}-prompt-${promptIdx}`}
                            aria-label={`Topic ${topicIdx + 1} prompt ${promptIdx + 1}`}
                            type="text"
                            value={prompt}
                            onChange={(event) =>
                              handleUpdateTopicPrompt(topicIdx, promptIdx, event.target.value)
                            }
                            className="block w-full rounded-md border border-slate-200 bg-white px-2.5 py-1.5 text-xs text-slate-700"
                          />
                        ))}
                      </div>
                    </div>
                  </details>
                ))}
              </div>
            </section>
          )}

          {usingAiReview && suggestedKeywords.length > 0 && (
            <section className="space-y-2.5 border-t border-slate-200 pt-5">
              <div>
                <h2 className="text-sm font-semibold text-slate-900">Suggested Seed Keywords</h2>
                <p className="text-xs text-slate-500">
                  Toggle seed terms to keep for zero-cost keyword suggestions.
                </p>
              </div>
              <div className="flex flex-wrap gap-2">
                {suggestedKeywords.map((kw) => {
                  const selected = !excludedKeywords.has(kw);
                  return (
                    <button
                      key={kw}
                      type="button"
                      aria-pressed={selected}
                      onClick={() => handleToggleSuggestedKeyword(kw)}
                      className={[
                        'inline-flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-medium ring-1 ring-inset transition-colors',
                        selected
                          ? 'bg-slate-900 text-white ring-slate-900'
                          : 'bg-white text-slate-500 line-through ring-slate-300 hover:bg-slate-50',
                      ].join(' ')}
                    >
                      <span>{kw}</span>
                    </button>
                  );
                })}
              </div>
            </section>
          )}

          <section className="space-y-3 border-t border-slate-200 pt-5">
            <div>
              <h2 className="text-sm font-semibold text-slate-900">Key Pages</h2>
              <p className="text-xs text-slate-500">
                Curate important pages and assign their SEO role (hub, spoke, money, or other).
              </p>
            </div>

            <div className="grid gap-2 sm:grid-cols-[1fr_140px_auto]">
              <input
                aria-label="Key page URL"
                type="text"
                value={newKeyPageUrl}
                onChange={(event) => setNewKeyPageUrl(event.target.value)}
                placeholder="https://acme.com/pricing"
                className="rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
              <select
                aria-label="New key page role"
                value={newKeyPageRole}
                onChange={(event) => setNewKeyPageRole(event.target.value as KeyPageRole)}
                className="rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              >
                {KEY_PAGE_ROLES.map((role) => (
                  <option key={role} value={role}>
                    {role}
                  </option>
                ))}
              </select>
              <button
                type="button"
                onClick={handleAddKeyPage}
                className="inline-flex items-center justify-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
              >
                <Plus className="h-4 w-4" aria-hidden="true" />
                <span>Add Page</span>
              </button>
            </div>

            {keyPageError && (
              <p role="alert" className="text-xs font-medium text-red-600">
                {keyPageError}
              </p>
            )}

            {keyPages.length > 0 && (
              <ul className="divide-y divide-slate-200 rounded-lg border border-slate-200">
                {keyPages.map((page, index) => (
                  <li
                    key={page.url}
                    className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm"
                  >
                    <span className="min-w-0 flex-1 truncate font-mono text-xs text-slate-800">
                      {page.url}
                    </span>
                    <div className="flex items-center gap-2">
                      <select
                        aria-label={`Role for ${page.url}`}
                        value={page.role ?? 'other'}
                        onChange={(event) =>
                          handleUpdateKeyPageRole(index, event.target.value as KeyPageRole)
                        }
                        className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs text-slate-800"
                      >
                        {KEY_PAGE_ROLES.map((role) => (
                          <option key={role} value={role}>
                            {role}
                          </option>
                        ))}
                      </select>
                      <button
                        type="button"
                        onClick={() => handleRemoveKeyPage(index)}
                        aria-label={`Remove key page ${page.url}`}
                        className="rounded p-1 text-slate-400 hover:bg-slate-100 hover:text-red-600"
                      >
                        <Trash2 className="h-4 w-4" aria-hidden="true" />
                      </button>
                    </div>
                  </li>
                ))}
              </ul>
            )}
          </section>

          {usingAiReview && suggestedTopics.length > 0 && (
            <div className="rounded-lg border border-slate-200 bg-slate-50 px-4 py-3">
              <label className="flex items-start gap-2.5 text-xs text-slate-700">
                <input
                  id="onboarding-run-seeded-tracking"
                  type="checkbox"
                  checked={runSeededTracking}
                  onChange={(event) => setRunSeededTracking(event.target.checked)}
                  className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900"
                />
                <span>
                  <span className="font-medium text-slate-900">
                    Run initial AI visibility baseline check after save
                  </span>
                  <span className="block text-slate-500">
                    Optional. Seeds weekly tracking for the first 3 topics once AI Visibility is
                    enabled.
                  </span>
                </span>
              </label>
            </div>
          )}

          {saveError && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{saveError}</span>
            </div>
          )}

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => setStep(2)}
              disabled={saveMutation.isPending}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              <ArrowLeft className="h-4 w-4" aria-hidden="true" />
              <span>Back</span>
            </button>
            <button
              type="submit"
              disabled={saveMutation.isPending || overviewOverLimit}
              className="inline-flex items-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
            >
              {saveMutation.isPending ? (
                <>
                  <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
                  <span>Saving...</span>
                </>
              ) : (
                <>
                  <Check className="h-4 w-4" aria-hidden="true" />
                  <span>Save &amp; Finish</span>
                </>
              )}
            </button>
          </div>
        </form>
      )}
    </div>
  );
}
