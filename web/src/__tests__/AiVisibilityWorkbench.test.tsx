import '@testing-library/jest-dom/vitest';
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { z } from 'zod';
import { App } from '../App';
import {
  AnswerEvidenceDrawer,
  extractMentionExcerpt,
  isSafeHttpUrl,
  sliceHighlightSegments,
} from '../features/ai-visibility/AnswerEvidenceDrawer';
import {
  AIVisAnswerDetailResponseSchema,
  AIVisExportMetadataSchema,
  AIVisResearchKeywordsSchema,
  AIVisResultsResponseSchema,
  AIVisSourcesResponseSchema,
  AIVisTrackerStateSchema,
  AIVisTrendResponseSchema,
  ApiErrorEnvelopeSchema,
  EstimateAIVisCostResponseSchema,
  GetAIVisRunResponseSchema,
  ImportAIVisPromptsResponseSchema,
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  RunAIVisCheckResponseSchema,
  SaveAIVisTrackerResponseSchema,
  SessionResponseSchema,
  type AIVisAnswerDetailResponse,
  type AIVisProgressEvent,
  type AIVisResultsResponse,
  type AIVisRunView,
  type AIVisTrackerState,
  type AIVisTrendResponse,
  type Project,
} from '../lib/api';
import { errorRoute, mockApiRoutes, okRoute, type ApiRoute } from '../test/api-fixtures';

class MockEventSource {
  static instances: MockEventSource[] = [];

  url: string;
  readyState = 0;
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  private listeners = new Map<string, Set<EventListenerOrEventListenerObject>>();
  close = vi.fn(() => {
    this.readyState = 2;
  });

  constructor(url: string | URL) {
    this.url = typeof url === 'string' ? url : url.toString();
    MockEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: EventListenerOrEventListenerObject): void {
    let bucket = this.listeners.get(type);
    if (!bucket) {
      bucket = new Set();
      this.listeners.set(type, bucket);
    }
    bucket.add(listener);
  }

  removeEventListener(type: string, listener: EventListenerOrEventListenerObject): void {
    this.listeners.get(type)?.delete(listener);
  }

  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.(new Event('open'));
  }

  emitNamedEvent(type: string, payload: unknown): void {
    const data = typeof payload === 'string' ? payload : JSON.stringify(payload);
    const event = new MessageEvent(type, { data });
    const bucket = this.listeners.get(type);
    if (!bucket) {
      return;
    }
    for (const listener of bucket) {
      if (typeof listener === 'function') {
        listener(event);
      } else {
        listener.handleEvent(event);
      }
    }
  }
}

const PROJECT_1_ID = '11111111-1111-4111-8111-111111111111';
const PROJECT_2_ID = '22222222-2222-4222-8222-222222222222';
const TRACKER_ID = '33333333-3333-4333-8333-333333333333';
const PROMPT_1_ID = '44444444-4444-4444-8444-444444444444';
const PROMPT_2_ID = '55555555-5555-4555-8555-555555555555';
const RUN_1_ID = '66666666-6666-4666-8666-666666666666';
const RUN_ACTIVE_ID = '77777777-7777-4777-8777-777777777777';
const JOB_1_ID = '88888888-8888-4888-8888-888888888888';
const OBS_1_ID = '99999999-9999-4999-8999-999999999991';
const OBS_2_ID = '99999999-9999-4999-8999-999999999992';

const projectOne: Project = {
  id: PROJECT_1_ID,
  name: 'Acme Cloud',
  brand_name: 'Acme',
  domain: 'acme.io',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
};

const projectTwo: Project = {
  id: PROJECT_2_ID,
  name: 'Beacon SaaS',
  brand_name: 'Beacon',
  domain: 'beacon.dev',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-21T10:00:00Z',
  updated_at: '2026-11-21T10:00:00Z',
};

function makeRun(overrides: Partial<AIVisRunView> = {}): AIVisRunView {
  return {
    id: RUN_1_ID,
    project_id: PROJECT_1_ID,
    tracker_id: TRACKER_ID,
    job_id: JOB_1_ID,
    trigger: 'scheduled',
    status: 'completed',
    country_code: 'US',
    location_code: 2840,
    language_code: 'en',
    engines: ['chatgpt', 'gemini'],
    expected_count: 4,
    answered_count: 4,
    no_answer_count: 0,
    failed_count: 0,
    pending_count: 0,
    engine_counts: {
      chatgpt: { expected: 2, answered: 2, no_answer: 0, failed: 0, pending: 0 },
      gemini: { expected: 2, answered: 2, no_answer: 0, failed: 0, pending: 0 },
    },
    evaluator_mode: 'local',
    evaluator_degraded: false,
    late_read_deadline_at: '2026-11-30T12:00:00Z',
    created_at: '2026-11-29T13:00:00Z',
    completed_at: '2026-11-29T13:05:00Z',
    ...overrides,
  };
}

function makeConfiguredTrackerState(
  overrides: Partial<AIVisTrackerState> = {},
): AIVisTrackerState {
  return {
    configured: true,
    tracker: {
      id: TRACKER_ID,
      project_id: PROJECT_1_ID,
      target_brand_name: 'Acme',
      target_brand_domain: 'acme.io',
      brand_aliases: ['Acme Cloud'],
      competitors: [{ name: 'RivalHQ', domain: 'rivalhq.com' }],
      enabled: true,
      active_engines: ['chatgpt', 'gemini'],
      country_code: 'US',
      location_code: 2840,
      language_code: 'en',
      schedule_interval: 'weekly',
      next_check_at: '2026-12-06T06:00:00Z',
      created_at: '2026-11-20T10:00:00Z',
      updated_at: '2026-11-29T12:00:00Z',
    },
    topics: ['Observability'],
    prompts: [
      {
        id: PROMPT_1_ID,
        topic: 'Observability',
        text: 'best B2B SaaS observability platform',
        paused: false,
        branded: false,
        created_at: '2026-11-20T10:00:00Z',
        updated_at: '2026-11-20T10:00:00Z',
      },
      {
        id: PROMPT_2_ID,
        topic: 'Observability',
        text: 'enterprise telemetry comparison',
        paused: false,
        branded: false,
        created_at: '2026-11-20T10:05:00Z',
        updated_at: '2026-11-20T10:05:00Z',
      },
    ],
    brands: [
      { name: 'Acme', domain: 'acme.io', aliases: ['Acme Cloud'], is_target: true },
      { name: 'RivalHQ', domain: 'rivalhq.com', is_target: false },
    ],
    engines: ['chatgpt', 'gemini'],
    capabilities: [
      {
        engine: 'chatgpt',
        track: 'track_a',
        scheduled_cost_usd: 0.0012,
        live_cost_usd: 0.004,
        unsupported_location_codes: [2344],
      },
      {
        engine: 'gemini',
        track: 'track_a',
        scheduled_cost_usd: 0.0012,
        live_cost_usd: 0.004,
        unsupported_location_codes: [],
      },
      {
        engine: 'google_ai_overview',
        track: 'track_b',
        scheduled_cost_usd: 0.0012,
        live_cost_usd: 0.004,
        unsupported_location_codes: [],
      },
      {
        engine: 'google_ai_mode',
        track: 'track_b',
        scheduled_cost_usd: 0.0012,
        live_cost_usd: 0.004,
        unsupported_location_codes: [],
      },
      {
        engine: 'claude',
        track: 'track_c',
        scheduled_cost_usd: 0.18,
        live_cost_usd: 0.18,
        unsupported_location_codes: [2702],
      },
      {
        engine: 'perplexity',
        track: 'track_c',
        scheduled_cost_usd: 0.04,
        live_cost_usd: 0.04,
        unsupported_location_codes: [],
      },
    ],
    recent_runs: [makeRun()],
    provider_configured: true,
    ...overrides,
  };
}

function makeUnconfiguredTrackerState(projectId = PROJECT_1_ID): AIVisTrackerState {
  return {
    configured: false,
    tracker: null,
    topics: [],
    prompts: [],
    brands: [{ name: 'Acme', domain: 'acme.io', is_target: true }],
    engines: ['chatgpt', 'gemini'],
    capabilities: makeConfiguredTrackerState().capabilities,
    recent_runs: [],
    provider_configured: true,
    next_step: `configure tracker for ${projectId}`,
  };
}

function makeResultsResponse(
  overrides: Partial<AIVisResultsResponse> = {},
): AIVisResultsResponse {
  return {
    run_id: RUN_1_ID,
    run: makeRun(),
    rows: [
      {
        id: OBS_1_ID,
        run_id: RUN_1_ID,
        prompt_id: PROMPT_1_ID,
        prompt_text: 'best B2B SaaS observability platform',
        topic: 'Observability',
        engine: 'chatgpt',
        branded: false,
        collection_status: 'completed',
        outcome_status: 'answered',
        status: 'answered',
        model_name: 'gpt-5.4',
        run_trigger: 'scheduled',
        run_status: 'completed',
        run_created_at: '2026-11-29T13:00:00Z',
        collected_at: '2026-11-29T13:02:00Z',
        created_at: '2026-11-29T13:00:00Z',
        target_mentioned: true,
        target_cited: true,
        competitor_mentions: 1,
        source_count: 2,
        matches: [
          {
            brand_name: 'Acme',
            brand_domain: 'acme.io',
            is_target_brand: true,
            mentioned: true,
            cited: true,
            match_source: 'both',
            first_mention_offset: 3,
            spans: [{ start: 3, end: 7 }],
          },
          {
            brand_name: 'RivalHQ',
            brand_domain: 'rivalhq.com',
            is_target_brand: false,
            mentioned: true,
            cited: false,
            match_source: 'prose',
            first_mention_offset: 24,
            spans: [{ start: 24, end: 31 }],
          },
        ],
      },
      {
        id: OBS_2_ID,
        run_id: RUN_1_ID,
        prompt_id: PROMPT_1_ID,
        prompt_text: 'best B2B SaaS observability platform',
        topic: 'Observability',
        engine: 'google_ai_overview',
        branded: false,
        collection_status: 'completed',
        outcome_status: 'no_answer',
        status: 'no_answer',
        run_trigger: 'scheduled',
        run_status: 'completed',
        run_created_at: '2026-11-29T13:00:00Z',
        collected_at: '2026-11-29T13:03:00Z',
        created_at: '2026-11-29T13:00:00Z',
        target_mentioned: false,
        target_cited: false,
        competitor_mentions: 0,
        source_count: 0,
        matches: [],
      },
    ],
    total_count: 2,
    next_cursor: null,
    summaries: [
      {
        brand_name: 'Acme',
        brand_domain: 'acme.io',
        is_target_brand: true,
        answers: 1,
        mentions: 1,
        citations: 1,
        mention_rate: 100,
        citation_rate: 100,
        avg_position: 1,
        position_total: 1,
        position_count: 1,
      },
      {
        brand_name: 'RivalHQ',
        brand_domain: 'rivalhq.com',
        is_target_brand: false,
        answers: 1,
        mentions: 1,
        citations: 0,
        mention_rate: 100,
        citation_rate: 0,
        avg_position: 2,
        position_total: 2,
        position_count: 1,
      },
    ],
    coverage: {
      expected: 2,
      answered: 1,
      no_answer: 1,
      failed: 0,
      pending: 0,
      coverage_rate: 0.5,
    },
    applied_filters: {
      run_id: RUN_1_ID,
      include_history: false,
      competitor_gap: false,
      branded: 'neutral',
      limit: 25,
      offset: 0,
    },
    truncated: false,
    meta: {
      evaluator_mode: 'local',
      provider_version: 'local-v1',
      latency_ms: 4,
      degraded: false,
    },
    ...overrides,
  };
}

function makeTrendResponse(overrides: Partial<AIVisTrendResponse> = {}): AIVisTrendResponse {
  return {
    days: 7,
    branded: 'neutral',
    comparison: 'comparable',
    current: {
      runs: 2,
      expected: 10,
      answered: 10,
      no_answer: 0,
      failed: 0,
      cells: 4,
      matched_cells: 4,
      coverage: 1.0,
      from: '2026-11-22T00:00:00Z',
      to: '2026-11-29T00:00:00Z',
    },
    previous: {
      runs: 2,
      expected: 10,
      answered: 10,
      no_answer: 0,
      failed: 0,
      cells: 4,
      matched_cells: 4,
      coverage: 1.0,
      from: '2026-11-15T00:00:00Z',
      to: '2026-11-22T00:00:00Z',
    },
    mentions: { current: 75.0, previous: 50.0, change: 25.0 },
    citations: { current: 50.0, previous: 25.0, change: 25.0 },
    engines: [
      {
        engine: 'chatgpt',
        comparison: 'comparable',
        current_coverage: 1.0,
        previous_coverage: 1.0,
        matched_cells: 2,
        mentions: { current: 80.0, previous: 60.0, change: 20.0 },
        citations: { current: 60.0, previous: 40.0, change: 20.0 },
      },
    ],
    runs: [
      {
        run_id: RUN_1_ID,
        created_at: '2026-11-29T13:00:00Z',
        status: 'completed',
        answered: 4,
        expected: 4,
        mention_rate: 75.0,
        citation_rate: 50.0,
      },
    ],
    meta: {
      provider_version: 'local-v1',
      latency_ms: 2,
      degraded: false,
    },
    ...overrides,
  };
}

function makeShellRoutes(projects: Project[] = [projectOne, projectTwo]): ApiRoute[] {
  return [
    okRoute({
      method: 'GET',
      path: '/api/v1/session',
      schema: SessionResponseSchema,
      body: { authenticated: true },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/projects',
      schema: ProjectsListResponseSchema,
      body: { projects },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/jobs',
      schema: JobsListResponseSchema,
      body: { jobs: [], total: 0 },
    }),
  ];
}

function aivisErrorRoute(r: {
  method: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  path: string;
  search?: string;
  once?: boolean;
  status: number;
  error: { error: string; code: string; run_id?: string };
}): ApiRoute {
  const parsed = ApiErrorEnvelopeSchema.safeParse(r.error);
  if (!parsed.success) {
    throw new Error(`Invalid error envelope for ${r.method} ${r.path}`);
  }
  return {
    method: r.method,
    path: r.path,
    search: r.search,
    once: r.once,
    status: r.status,
    body: r.error,
    label: `${r.method} ${r.path}${r.search ?? ''}`,
  };
}

describe('AI Visibility React 19 Workbench & Answer Evidence Drawer', () => {
  beforeEach(() => {
    MockEventSource.instances = [];
    localStorage.clear();
    vi.stubGlobal('EventSource', MockEventSource);
  });

  afterEach(() => {
    cleanup();
    localStorage.clear();
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('renders AI Visibility nav link and preserves /ai-visibility route on project switcher change', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeUnconfiguredTrackerState(PROJECT_1_ID),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeUnconfiguredTrackerState(PROJECT_2_ID),
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    const nav = await screen.findByRole('navigation', { name: /workspace navigation/i });
    await screen.findByRole('heading', { name: /ai visibility/i });

    const aiLink = within(nav).getByRole('link', { name: /ai visibility/i });
    await waitFor(() => {
      expect(aiLink).toHaveAttribute('href', `/projects/${PROJECT_1_ID}/ai-visibility`);
    });

    const switcher = screen.getByTestId('project-switcher');
    await user.selectOptions(switcher, PROJECT_2_ID);

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/tracker`)).toBe(1);
    });
    expect(within(nav).getByRole('link', { name: /ai visibility/i })).toHaveAttribute(
      'href',
      `/projects/${PROJECT_2_ID}/ai-visibility`,
    );
    api.assertPositiveCallBudget();
  });

  it('renders empty first-run state with Add prompts, Generate Prompts with AI, and Import CSV when configured=false', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeUnconfiguredTrackerState(PROJECT_1_ID),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: { keywords: [], tracked_topics: [] },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    expect(await screen.findByRole('button', { name: /add prompts to track/i })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /generate prompts with ai/i })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /import csv/i })).toBeInTheDocument();

    // Stateless AI visibility suite tabs mount cleanly inside the shared tab bar.
    await user.click(screen.getByRole('tab', { name: /prompt research/i }));
    expect(await screen.findByTestId('prompt-research-tab')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: /saved research keywords/i })).toBeInTheDocument();
    await waitFor(() => {
      expect(
        api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`),
      ).toBe(1);
    });

    await user.click(screen.getByRole('tab', { name: /prompt explorer/i }));
    expect(await screen.findByTestId('prompt-explorer-tab')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: /prompt explorer/i })).toBeInTheDocument();

    await user.click(screen.getByRole('tab', { name: /brand lookup/i }));
    expect(await screen.findByTestId('brand-lookup-tab')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: /brand lookup/i })).toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('opens Run Now pre-flight USD cost confirmation modal and posts max_cost_usd on confirm', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/estimate`,
        once: true,
        schema: EstimateAIVisCostResponseSchema,
        body: {
          estimate: {
            prompt_count: 2,
            engine_count: 2,
            observations: 4,
            scheduled_cost_usd: 0.0048,
            run_now_cost_usd: 0.016,
            cost_credits: 5,
            run_now_cost_credits: 16,
            schedule_interval: 'weekly',
            checks_per_month: 4,
            monthly_cost_usd: 0.0192,
            currency: 'USD',
            warnings: [],
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/runs`,
        once: true,
        status: 201,
        schema: RunAIVisCheckResponseSchema,
        body: {
          run: makeRun({ id: RUN_ACTIVE_ID, trigger: 'manual', status: 'queued', pending_count: 4, answered_count: 0 }),
          job_id: JOB_1_ID,
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    const runNowBtn = await screen.findByRole('button', { name: /run now/i });
    await user.click(runNowBtn);

    const dialog = await screen.findByRole('dialog', { name: /confirm ai visibility run/i });
    expect(await within(dialog).findByText(/\$0\.0160/)).toBeInTheDocument();

    const confirmBtn = within(dialog).getByRole('button', { name: /confirm & start run/i });
    await user.click(confirmBtn);

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/runs`)).toBe(1);
    });
    const runReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/ai-visibility/runs'));
    expect(runReq?.body).toEqual({ max_cost_usd: 0.016 });
    api.assertPositiveCallBudget();
  });

  it('surfaces 402 COST_LIMIT_EXCEEDED, 409 RUN_IN_PROGRESS with run_id, and 502 EVALUATOR_UNAVAILABLE errors cleanly', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/estimate`,
        schema: EstimateAIVisCostResponseSchema,
        body: {
          estimate: {
            prompt_count: 2,
            engine_count: 2,
            observations: 4,
            scheduled_cost_usd: 0.0048,
            run_now_cost_usd: 0.5,
            cost_credits: 5,
            run_now_cost_credits: 500,
            schedule_interval: 'weekly',
            checks_per_month: 4,
            monthly_cost_usd: 0.0192,
            currency: 'USD',
            warnings: [],
          },
        },
      }),
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/runs`,
        once: true,
        status: 402,
        error: { error: 'Daily USD budget exceeded', code: 'COST_LIMIT_EXCEEDED' },
      }),
      aivisErrorRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/runs`,
        once: true,
        status: 409,
        error: {
          error: 'An AI visibility run is already in progress',
          code: 'RUN_IN_PROGRESS',
          run_id: RUN_ACTIVE_ID,
        },
      }),
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/runs/${RUN_1_ID}/re-evaluate`,
        once: true,
        status: 502,
        error: { error: 'Remote evaluator endpoint returned 503', code: 'EVALUATOR_UNAVAILABLE' },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // 1. 402 COST_LIMIT_EXCEEDED
    await user.click(await screen.findByRole('button', { name: /run now/i }));
    const dialog = await screen.findByRole('dialog', { name: /confirm ai visibility run/i });
    await within(dialog).findByText(/\$0\.5000/);
    await user.click(within(dialog).getByRole('button', { name: /confirm & start run/i }));
    expect(await within(dialog).findByText(/daily usd budget exceeded/i)).toBeInTheDocument();

    // 2. 409 RUN_IN_PROGRESS displaying active run_id
    await user.click(within(dialog).getByRole('button', { name: /confirm & start run/i }));
    expect(await within(dialog).findByText(new RegExp(RUN_ACTIVE_ID))).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: /cancel/i }));

    // 3. 502 EVALUATOR_UNAVAILABLE on Re-evaluate
    await user.click(screen.getByRole('button', { name: /re-evaluate/i }));
    expect(
      await screen.findByText(/remote evaluator endpoint returned 503/i),
    ).toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('imports CSV preview showing created/restored/skipped and triggers CSV export', async () => {
    const trackerState = makeConfiguredTrackerState();
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: trackerState,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/prompts/import`,
        once: true,
        schema: ImportAIVisPromptsResponseSchema,
        body: {
          created: 2,
          restored: 1,
          skipped: 3,
          state: trackerState,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/prompts/export`,
        once: true,
        schema: z.string(),
        body: 'prompt,topic,paused,branded,has_results\r\nbest B2B SaaS observability platform,Observability,false,false,true\r\n',
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    await user.click(await screen.findByRole('button', { name: /import csv/i }));
    const modal = await screen.findByRole('dialog', { name: /import prompts csv/i });
    const textarea = within(modal).getByLabelText(/csv content/i);
    await user.type(textarea, 'prompt,topic\nbest SaaS tracing tool,Observability');
    await user.click(within(modal).getByRole('button', { name: /import prompts/i }));

    const summary = await within(modal).findByTestId('csv-import-summary');
    expect(summary).toHaveTextContent(/2 created/i);
    expect(summary).toHaveTextContent(/1 restored/i);
    expect(summary).toHaveTextContent(/3 skipped/i);

    await user.click(within(modal).getByRole('button', { name: /close/i }));

    await user.click(screen.getByRole('button', { name: /export csv/i }));
    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/prompts/export`)).toBe(
        1,
      );
    });
    api.assertPositiveCallBudget();
  });

  it('suppresses all trend delta arrows and displays amber alert when comparison is incomplete (< 90% coverage) or scope_changed', async () => {
    const incompleteTrend = makeTrendResponse({
      comparison: 'incomplete',
      current: {
        runs: 2,
        expected: 10,
        answered: 8,
        no_answer: 0,
        failed: 2,
        cells: 4,
        matched_cells: 4,
        coverage: 0.8,
        from: '2026-11-22T00:00:00Z',
        to: '2026-11-29T00:00:00Z',
      },
      mentions: { current: 70.0, previous: 60.0, change: null },
      citations: { current: 45.0, previous: 40.0, change: null },
      engines: [
        {
          engine: 'chatgpt',
          comparison: 'comparable',
          current_coverage: 1.0,
          previous_coverage: 1.0,
          matched_cells: 2,
          mentions: { current: 80.0, previous: 60.0, change: 20.0 },
          citations: { current: 60.0, previous: 40.0, change: 20.0 },
        },
      ],
    });

    const scopeChangedTrend = makeTrendResponse({
      days: 28,
      comparison: 'scope_changed',
      mentions: { current: 65.0, previous: null, change: null },
      citations: { current: 35.0, previous: null, change: null },
      engines: [
        {
          engine: 'chatgpt',
          comparison: 'scope_changed',
          current_coverage: 1.0,
          previous_coverage: 1.0,
          matched_cells: 0,
          mentions: { current: 65.0, previous: null, change: null },
          citations: { current: 35.0, previous: null, change: null },
        },
      ],
    });

    const comparableTrend = makeTrendResponse({
      days: 90,
      comparison: 'comparable',
      mentions: { current: 75.0, previous: 50.0, change: 25.0 },
      citations: { current: 50.0, previous: 25.0, change: 25.0 },
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        search: '?days=7&branded=neutral',
        schema: AIVisTrendResponseSchema,
        body: incompleteTrend,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        search: '?days=28&branded=neutral',
        schema: AIVisTrendResponseSchema,
        body: scopeChangedTrend,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        search: '?days=90&branded=neutral',
        schema: AIVisTrendResponseSchema,
        body: comparableTrend,
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // 7d: incomplete (< 90% coverage) -> amber alert + ZERO delta arrows (even if engine row claims comparable)
    const incompleteAlert = await screen.findByTestId('trend-incomplete-alert');
    expect(incompleteAlert).toHaveTextContent(/90%/);
    expect(incompleteAlert).toHaveTextContent(/80%/);
    expect(screen.queryAllByTestId('trend-delta-indicator')).toHaveLength(0);

    // 28d: scope_changed -> amber alert + ZERO delta arrows
    await user.click(screen.getByRole('button', { name: '28d' }));
    const scopeAlert = await screen.findByTestId('trend-scope-changed-alert');
    expect(scopeAlert).toHaveTextContent(/changed between periods/i);
    expect(screen.queryAllByTestId('trend-delta-indicator')).toHaveLength(0);

    // 90d: comparable + non-null change -> delta arrows render
    await user.click(screen.getByRole('button', { name: '90d' }));
    await waitFor(() => {
      expect(screen.queryAllByTestId('trend-delta-indicator').length).toBeGreaterThan(0);
    });
    expect(screen.queryByTestId('trend-incomplete-alert')).not.toBeInTheDocument();
    expect(screen.queryByTestId('trend-scope-changed-alert')).not.toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('displays Degraded (Local Fallback) amber badge when meta.degraded or run.evaluator_degraded is true', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState({
          recent_runs: [makeRun({ evaluator_degraded: true })],
        }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse({
          run: makeRun({ evaluator_degraded: true }),
          meta: {
            evaluator_mode: 'local',
            provider_version: 'local-v1',
            latency_ms: 5,
            degraded: true,
          },
        }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse({ meta: { provider_version: 'local-v1', latency_ms: 2, degraded: true } }),
      }),
    ]);

    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    const badge = await screen.findByTestId('degraded-badge');
    expect(badge).toHaveTextContent(/degraded \(local fallback\)/i);
    expect(badge.getAttribute('title')).toMatch(/fallback_local/i);
    api.assertPositiveCallBudget();
  });

  it('patches and invalidates TanStack Query caches on live aivis.progress SSE event', async () => {
    const runningRun = makeRun({
      id: RUN_ACTIVE_ID,
      status: 'running',
      expected_count: 12,
      answered_count: 4,
      no_answer_count: 0,
      failed_count: 0,
      pending_count: 8,
    });
    const partialRun = makeRun({
      id: RUN_ACTIVE_ID,
      status: 'partial',
      expected_count: 12,
      answered_count: 10,
      no_answer_count: 1,
      failed_count: 1,
      pending_count: 0,
      late_read_deadline_at: '2026-11-30T19:00:00Z',
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        once: true,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState({ recent_runs: [runningRun] }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState({ recent_runs: [partialRun] }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/runs/${RUN_ACTIVE_ID}`,
        schema: GetAIVisRunResponseSchema,
        body: { run: partialRun },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse({ run_id: RUN_ACTIVE_ID, run: partialRun }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
    ]);

    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    expect(await screen.findByTestId('aivis-progress-bar')).toBeInTheDocument();
    expect(MockEventSource.instances).toHaveLength(1);

    const progressPayload: AIVisProgressEvent = {
      project_id: PROJECT_1_ID,
      run_id: RUN_ACTIVE_ID,
      job_id: JOB_1_ID,
      phase: 'late_read',
      status: 'partial',
      expected: 12,
      answered: 10,
      no_answer: 1,
      failed: 1,
      pending: 0,
      engine_counts: {
        chatgpt: { expected: 6, answered: 5, no_answer: 0, failed: 1, pending: 0 },
        gemini: { expected: 6, answered: 5, no_answer: 1, failed: 0, pending: 0 },
      },
      late_read_round: 2,
      late_read_deadline_at: '2026-11-30T19:00:00Z',
      evaluator_degraded: false,
      updated_at: '2026-11-29T18:30:00Z',
    };

    act(() => {
      MockEventSource.instances[0]!.emitOpen();
      MockEventSource.instances[0]!.emitNamedEvent('aivis.progress', progressPayload);
    });

    const notice = await screen.findByTestId('late-read-backfill-notice');
    expect(notice).toHaveTextContent(/backfilling missing answers until/i);
    expect(notice).toHaveTextContent(/2026-11-30T19:00:00Z/);
    expect(screen.getByTestId('aivis-progress-bar')).toHaveTextContent(/10\/12 answered/i);

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`)).toBe(2);
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`)).toBe(2);
    });
    api.assertPositiveCallBudget();
  });

  it('renders exact UTF-16 <mark> highlights over supplementary-plane and accented prose in AnswerEvidenceDrawer', async () => {
    const prose = '\uD83D\uDD0E Caf\u00e9 is great for B2B SaaS observability teams.';
    const markdown = '\uD83D\uDD0E **Caf\u00e9** is great for B2B SaaS observability teams [1].';

    // Unit-check exported pure UTF-16 helper & URL guard directly
    expect(sliceHighlightSegments(prose, [{ start: 3, end: 7 }])).toEqual([
      { text: '\uD83D\uDD0E ', highlighted: false },
      { text: 'Caf\u00e9', highlighted: true },
      { text: ' is great for B2B SaaS observability teams.', highlighted: false },
    ]);
    expect(isSafeHttpUrl('https://acme.io/guide')).toBe(true);
    expect(isSafeHttpUrl('javascript:alert(1)')).toBe(false);
    expect(isSafeHttpUrl('data:text/html,<h1>xss</h1>')).toBe(false);
    expect(extractMentionExcerpt(prose, { start: 3, end: 7 }, 70).match).toBe('Caf\u00e9');

    const answeredDetail: AIVisAnswerDetailResponse = {
      observation: makeResultsResponse().rows[0]!,
      answer_text: prose,
      answer_markdown: markdown,
      sources: [
        {
          id: 'aaaa1111-1111-4111-8111-111111111111',
          url: 'https://acme.io/guide',
          domain: 'acme.io',
          title: 'Acme Observability Guide',
          rank: 1,
          source_origin: 'reference',
          ownership: 'own',
        },
        {
          id: 'aaaa2222-2222-4222-8222-222222222222',
          url: 'javascript:alert(1)',
          domain: 'malicious.example',
          title: 'Unsafe Link',
          rank: 2,
          source_origin: 'inline_link',
          ownership: 'other',
        },
      ],
      mentions: [
        {
          brand_name: 'Caf\u00e9',
          brand_domain: 'acme.io',
          is_target_brand: true,
          mentioned: true,
          cited: true,
          match_source: 'both',
          first_mention_offset: 3,
          spans: [{ start: 3, end: 7 }],
          sentiment: 'positive',
          score: 0.92,
        },
      ],
      requested_location_code: 2840,
      requested_language_code: 'en',
      truncated: false,
      meta: {
        evaluator_mode: 'remote_api',
        provider_version: 'remote-v2',
        latency_ms: 42,
        degraded: false,
      },
    };

    const noAnswerDetail: AIVisAnswerDetailResponse = {
      observation: makeResultsResponse().rows[1]!,
      answer_text: null,
      answer_markdown: null,
      sources: [],
      mentions: [],
      requested_location_code: 2840,
      requested_language_code: 'en',
      truncated: false,
      meta: {
        evaluator_mode: 'local',
        provider_version: 'local-v1',
        latency_ms: 1,
        degraded: false,
      },
    };

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/observations/${OBS_1_ID}`,
        schema: AIVisAnswerDetailResponseSchema,
        body: answeredDetail,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/observations/${OBS_2_ID}`,
        schema: AIVisAnswerDetailResponseSchema,
        body: noAnswerDetail,
      }),
    ]);

    const user = userEvent.setup();
    render(
      <App
        initialEntries={[
          `/projects/${PROJECT_1_ID}/ai-visibility/prompts/${PROMPT_1_ID}`,
        ]}
      />,
    );

    const drawer = await screen.findByRole('dialog', { name: /answer evidence/i });

    // Exact UTF-16 <mark> highlight check
    const mark = await within(drawer).findByTestId('answer-highlight-mark');
    expect(mark.tagName.toLowerCase()).toBe('mark');
    expect(mark.textContent).toBe('Caf\u00e9');

    // Raw Markdown toggle
    await user.click(within(drawer).getByRole('button', { name: /raw markdown/i }));
    expect(within(drawer).getByTestId('raw-markdown-view')).toHaveTextContent(
      '**Caf\u00e9** is great',
    );

    // Citations tab: safe https link rendered, javascript: URL blocked from rendering an <a>
    const safeLink = within(drawer).getByRole('link', { name: /acme observability guide/i });
    expect(safeLink).toHaveAttribute('href', 'https://acme.io/guide');
    expect(safeLink).toHaveAttribute('target', '_blank');
    expect(safeLink).toHaveAttribute('rel', 'noopener noreferrer');
    const allLinks = within(drawer).getAllByRole('link');
    expect(allLinks.every((el) => !el.getAttribute('href')?.startsWith('javascript:'))).toBe(true);
    expect(within(drawer).getByText(/blocked unsafe url/i)).toBeInTheDocument();

    // Brands tab: +/- 70 char context excerpt + remote Sentiment/Score pills
    await user.click(within(drawer).getByRole('tab', { name: /brands/i }));
    expect(within(drawer).getByText(/positive/i)).toBeInTheDocument();
    expect(within(drawer).getByText(/0\.92/)).toBeInTheDocument();
    expect(within(drawer).getByTestId('brand-mention-excerpt')).toHaveTextContent(
      /Caf\u00e9 is great/,
    );

    // Switch engine tab to Google AI Overview -> no_answer amber banner
    await user.click(within(drawer).getByRole('tab', { name: /google ai overview/i }));
    const noAnswerBanner = await within(drawer).findByTestId('no-answer-banner');
    expect(noAnswerBanner).toHaveTextContent(/google showed no ai overview for this search/i);

    expect(AnswerEvidenceDrawer).toBeDefined();
    api.assertPositiveCallBudget();
  });

  it('shows unsupported-market engine guards in TrackingSettingsModal and filters Citations ownership', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/sources`,
        schema: AIVisSourcesResponseSchema,
        body: {
          run_id: RUN_1_ID,
          rows: [
            {
              url: 'https://acme.io/guide',
              domain: 'acme.io',
              title: 'Acme Guide',
              ownership: 'own',
              citations: 3,
              answer_count: 2,
              prompt_count: 1,
              url_count: 1,
              engine_counts: { chatgpt: 2 },
              avg_rank: 1.0,
              supporting_observation_ids: [OBS_1_ID],
            },
          ],
          total_count: 1,
          next_cursor: null,
          coverage: {
            expected: 2,
            answered: 1,
            no_answer: 1,
            failed: 0,
            pending: 0,
            coverage_rate: 0.5,
          },
          group_by: 'url',
          ownership: 'all',
          truncated: false,
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // Open Tracking Settings and select Hong Kong (2344 -> unsupported by ChatGPT in fixture)
    await user.click(await screen.findByRole('button', { name: /tracking settings/i }));
    const settingsDialog = await screen.findByRole('dialog', { name: /tracking settings/i });
    const marketSelect = within(settingsDialog).getByLabelText(/target market/i);
    await user.selectOptions(marketSelect, '2344');
    expect(within(settingsDialog).getByText(/unsupported in selected market/i)).toBeInTheDocument();
    await user.click(within(settingsDialog).getByRole('button', { name: /cancel/i }));

    // Open Competitors & Citations sub-views
    await user.click(screen.getByRole('tab', { name: /competitors/i }));
    expect(await screen.findByText('You')).toBeInTheDocument();

    await user.click(screen.getByRole('tab', { name: /citations/i }));
    expect(await screen.findByRole('link', { name: /acme guide/i })).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('displays immutable-edit notice in prompt editor and handles run export plus 410 EXPORT_EXPIRED', async () => {
    const EXPORT_ID = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee';
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/export`,
        once: true,
        status: 201,
        schema: AIVisExportMetadataSchema,
        body: {
          export_id: EXPORT_ID,
          download_url: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/exports/${EXPORT_ID}`,
          expires_at: '2026-11-30T14:00:00Z',
          format: 'json',
          row_count: 2,
        },
      }),
      errorRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/exports/${EXPORT_ID}`,
        once: true,
        status: 410,
        error: { error: 'AI visibility export has expired', code: 'EXPORT_EXPIRED' },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // Open Edit modal on first prompt -> verifies immutable-versioning notice
    const editBtn = await screen.findByRole('button', {
      name: /edit best b2b saas observability platform/i,
    });
    await user.click(editBtn);
    const editDialog = await screen.findByRole('dialog', { name: /edit tracked prompt/i });
    expect(
      within(editDialog).getByText(
        /editing prompt text archives the existing prompt and creates a replacement row/i,
      ),
    ).toBeInTheDocument();
    await user.click(within(editDialog).getByRole('button', { name: /cancel/i }));

    // Trigger Export JSON -> download returns 410 EXPORT_EXPIRED -> surfaces inline alert
    await user.click(screen.getByRole('button', { name: /export json/i }));
    expect(await screen.findByText(/ai visibility export has expired/i)).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('tracks active manual run over older completed scheduled run, suppresses backfill on partial manual run, and blocks stale liveProgress leaks', async () => {
    const activeManualRun = makeRun({
      id: RUN_ACTIVE_ID,
      trigger: 'manual',
      status: 'running',
      expected_count: 6,
      answered_count: 2,
      no_answer_count: 0,
      failed_count: 0,
      pending_count: 4,
      evaluator_degraded: false,
      late_read_deadline_at: '2099-12-31T23:59:59Z',
    });

    const partialManualRun = makeRun({
      id: RUN_ACTIVE_ID,
      trigger: 'manual',
      status: 'partial',
      expected_count: 6,
      answered_count: 4,
      no_answer_count: 0,
      failed_count: 2,
      pending_count: 0,
      evaluator_degraded: false,
      late_read_deadline_at: '2099-12-31T23:59:59Z',
    });

    // Older completed scheduled run returned by GET /results (default trigger <> 'manual')
    const olderScheduledRun = makeRun({
      id: RUN_1_ID,
      trigger: 'scheduled',
      status: 'completed',
      expected_count: 4,
      answered_count: 4,
      failed_count: 0,
      pending_count: 0,
      evaluator_degraded: false,
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        once: true,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState({ recent_runs: [activeManualRun, olderScheduledRun] }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState({ recent_runs: [partialManualRun, olderScheduledRun] }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse({ run_id: RUN_1_ID, run: olderScheduledRun }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
    ]);

    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // Active manual run in recent_runs[0] MUST render progress bar even though resultsQuery.data.run is older completed scheduled run
    const progressBar = await screen.findByTestId('aivis-progress-bar');
    expect(progressBar).toHaveTextContent(/2\/6 answered/i);

    // Emit stale aivis.progress for OLD run_id (RUN_1_ID) claiming late_read + evaluator_degraded=true.
    // It must NOT leak degraded-badge or late-read-backfill-notice onto the newer manual run (RUN_ACTIVE_ID),
    // and refetching tracker returns partialManualRun (manual trigger) which must NOT show a 23h backfill notice.
    const staleEvent: AIVisProgressEvent = {
      project_id: PROJECT_1_ID,
      run_id: RUN_1_ID,
      job_id: JOB_1_ID,
      phase: 'late_read',
      status: 'partial',
      expected: 4,
      answered: 3,
      no_answer: 0,
      failed: 1,
      pending: 0,
      engine_counts: {
        chatgpt: { expected: 4, answered: 3, no_answer: 0, failed: 1, pending: 0 },
      },
      late_read_round: 3,
      late_read_deadline_at: '2099-12-31T23:59:59Z',
      evaluator_degraded: true,
      updated_at: '2026-11-29T18:30:00Z',
    };

    act(() => {
      MockEventSource.instances[0]!.emitOpen();
      MockEventSource.instances[0]!.emitNamedEvent('aivis.progress', staleEvent);
    });

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`)).toBe(2);
    });
    expect(screen.queryByTestId('late-read-backfill-notice')).not.toBeInTheDocument();
    expect(screen.queryByTestId('degraded-badge')).not.toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('requests limit=500 for results, renders truncation notice, and isolates Competitor Gap Only from PromptsInventoryTab', async () => {
    const fullResults = makeResultsResponse({
      total_count: 612,
      truncated: true,
      next_cursor: '500',
    });
    const gapResults = makeResultsResponse({
      rows: [],
      total_count: 0,
      truncated: false,
      summaries: [
        {
          brand_name: 'RivalHQ',
          brand_domain: 'rivalhq.com',
          is_target_brand: false,
          answers: 1,
          mentions: 1,
          citations: 1,
          mention_rate: 100,
          citation_rate: 100,
          avg_position: 1,
          position_total: 1,
          position_count: 1,
        },
      ],
      applied_filters: {
        run_id: RUN_1_ID,
        include_history: false,
        competitor_gap: true,
        branded: 'neutral',
        limit: 500,
        offset: 0,
      },
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        search: '?branded=neutral&limit=500',
        schema: AIVisResultsResponseSchema,
        body: fullResults,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        search: '?competitor_gap=true&branded=neutral&limit=500',
        schema: AIVisResultsResponseSchema,
        body: gapResults,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // Truncation notice rendered & limit=500 sent on unfiltered inventory query
    expect(await screen.findByTestId('results-truncated-notice')).toHaveTextContent(/612/);
    expect(
      api.calls(
        'GET',
        `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        '?branded=neutral&limit=500',
      ),
    ).toBe(1);

    // Verify first prompt row initially shows 2 engines observed (ChatGPT + Google AI Overview)
    const promptButton = screen.getByRole('button', {
      name: 'best B2B SaaS observability platform',
    });
    const promptRow = promptButton.closest('tr')!;
    expect(within(promptRow).getAllByRole('cell')[1]).toHaveTextContent('2');

    // Switch to Competitors tab and enable Competitor Gap Only
    await user.click(screen.getByRole('tab', { name: /competitors/i }));
    const gapCheckbox = await screen.findByLabelText(/competitor gap only/i);
    await user.click(gapCheckbox);

    await waitFor(() => {
      expect(
        api.calls(
          'GET',
          `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
          '?competitor_gap=true&branded=neutral&limit=500',
        ),
      ).toBe(1);
    });
    // Competitors tab now reflects competitor-gap summary (only RivalHQ, no Acme)
    expect(screen.queryByText('You')).not.toBeInTheDocument();
    expect(screen.getByText('RivalHQ')).toBeInTheDocument();

    // Switch back to Prompts Inventory: stats must NOT be zeroed out by Competitor Gap Only
    await user.click(screen.getByRole('tab', { name: /prompts inventory/i }));
    const promptRowAfter = screen
      .getByRole('button', { name: 'best B2B SaaS observability platform' })
      .closest('tr')!;
    expect(within(promptRowAfter).getAllByRole('cell')[1]).toHaveTextContent('2');
    api.assertPositiveCallBudget();
  });

  it('preserves unsaved drafts in TrackingSettingsModal and PromptEditorModal across live aivis.progress SSE updates', async () => {
    const runningRun = makeRun({
      id: RUN_ACTIVE_ID,
      status: 'running',
      expected_count: 4,
      answered_count: 1,
      pending_count: 3,
    });
    const updatedRun = makeRun({
      id: RUN_ACTIVE_ID,
      status: 'completed',
      expected_count: 4,
      answered_count: 4,
      pending_count: 0,
    });

    const baseState = makeConfiguredTrackerState({ recent_runs: [runningRun] });
    const refreshedState = makeConfiguredTrackerState({
      recent_runs: [updatedRun],
      topics: ['Observability', 'Reliability'],
      tracker: {
        ...baseState.tracker!,
        updated_at: '2026-11-29T18:30:00Z',
        last_skip_reason: null,
      },
      prompts: baseState.prompts.map((p) => ({
        ...p,
        updated_at: '2026-11-29T18:30:00Z',
      })),
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        once: true,
        schema: AIVisTrackerStateSchema,
        body: baseState,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: refreshedState,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    // 1. Open TrackingSettingsModal and edit Target Brand Override
    await user.click(await screen.findByRole('button', { name: /tracking settings/i }));
    const settingsDialog = await screen.findByRole('dialog', { name: /tracking settings/i });
    const brandInput = within(settingsDialog).getByLabelText(/target brand override/i);
    await user.clear(brandInput);
    await user.type(brandInput, 'Acme Draft Unsaved');

    // Emit live aivis.progress SSE event triggering cache patch + tracker refetch
    const ssePayload: AIVisProgressEvent = {
      project_id: PROJECT_1_ID,
      run_id: RUN_ACTIVE_ID,
      job_id: JOB_1_ID,
      phase: 'done',
      status: 'completed',
      expected: 4,
      answered: 4,
      no_answer: 0,
      failed: 0,
      pending: 0,
      engine_counts: {
        chatgpt: { expected: 2, answered: 2, no_answer: 0, failed: 0, pending: 0 },
        gemini: { expected: 2, answered: 2, no_answer: 0, failed: 0, pending: 0 },
      },
      late_read_round: 0,
      late_read_deadline_at: '2026-11-30T19:00:00Z',
      evaluator_degraded: false,
      updated_at: '2026-11-29T18:30:00Z',
    };

    act(() => {
      MockEventSource.instances[0]!.emitOpen();
      MockEventSource.instances[0]!.emitNamedEvent('aivis.progress', ssePayload);
    });

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`)).toBe(2);
    });
    expect(brandInput).toHaveValue('Acme Draft Unsaved');
    await user.click(within(settingsDialog).getByRole('button', { name: /cancel/i }));

    // 2. Open PromptEditorModal and edit prompt text, then emit another SSE event
    await user.click(
      screen.getByRole('button', { name: /edit best b2b saas observability platform/i }),
    );
    const promptDialog = await screen.findByRole('dialog', { name: /edit tracked prompt/i });
    const textArea = within(promptDialog).getByLabelText(/prompt text/i);
    await user.clear(textArea);
    await user.type(textArea, 'unsaved edited prompt draft');

    act(() => {
      MockEventSource.instances[0]!.emitNamedEvent('aivis.progress', {
        ...ssePayload,
        updated_at: '2026-11-29T18:31:00Z',
      });
    });

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`)).toBe(3);
    });
    expect(textArea).toHaveValue('unsaved edited prompt draft');
    api.assertPositiveCallBudget();
  });

  it('exposes all 211 project markets in TrackingSettingsModal and enforces unsupported-market guards', async () => {
    const trackerWith2016Unsupported = makeConfiguredTrackerState({
      capabilities: makeConfiguredTrackerState().capabilities.map((cap) =>
        cap.engine === 'chatgpt'
          ? { ...cap, unsupported_location_codes: [2016, 2344] }
          : cap.engine === 'claude'
            ? { ...cap, unsupported_location_codes: [2016, 2642, 2702] }
            : cap,
      ),
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: trackerWith2016Unsupported,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    await user.click(await screen.findByRole('button', { name: /tracking settings/i }));
    const settingsDialog = await screen.findByRole('dialog', { name: /tracking settings/i });
    const marketSelect = within(settingsDialog).getByLabelText(/target market/i) as HTMLSelectElement;

    // Must expose all 211 canonical project markets from internal/app/projects/markets.go
    expect(marketSelect.options).toHaveLength(211);

    // Select American Samoa (2016 — one of ChatGPT's 20 unsupported markets outside the old 45-entry list)
    await user.selectOptions(marketSelect, '2016');
    const chatgptCheckbox = within(settingsDialog).getByRole('checkbox', { name: /chatgpt/i });
    const geminiCheckbox = within(settingsDialog).getByRole('checkbox', { name: /gemini/i });
    expect(chatgptCheckbox).toBeDisabled();
    expect(geminiCheckbox).not.toBeDisabled();
    expect(within(settingsDialog).getAllByText(/unsupported in selected market/i).length).toBeGreaterThanOrEqual(2);
    api.assertPositiveCallBudget();
  });

  it('isolates Competitor Gap Only from Citations sources query and top-level run export outside Competitors tab', async () => {
    const EXPORT_PROMPTS_ID = 'eeeeeeee-1111-4eee-8eee-eeeeeeeeeeee';
    const EXPORT_COMP_ID = 'eeeeeeee-2222-4eee-8eee-eeeeeeeeeeee';
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        search: '?branded=neutral&limit=500',
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        search: '?competitor_gap=true&branded=neutral&limit=500',
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse({ rows: [], total_count: 0 }),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/sources`,
        search: '?branded=neutral&group_by=url&ownership=all',
        schema: AIVisSourcesResponseSchema,
        body: {
          run_id: RUN_1_ID,
          rows: [],
          total_count: 0,
          next_cursor: null,
          coverage: {
            expected: 2,
            answered: 1,
            no_answer: 1,
            failed: 0,
            pending: 0,
            coverage_rate: 0.5,
          },
          group_by: 'url',
          ownership: 'all',
          truncated: false,
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/export`,
        once: true,
        status: 201,
        schema: AIVisExportMetadataSchema,
        body: {
          export_id: EXPORT_PROMPTS_ID,
          download_url: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/exports/${EXPORT_PROMPTS_ID}`,
          expires_at: '2026-11-30T14:00:00Z',
          format: 'json',
          row_count: 2,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/exports/${EXPORT_PROMPTS_ID}`,
        once: true,
        schema: z.string(),
        body: '{"rows":[]}',
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/export`,
        once: true,
        status: 201,
        schema: AIVisExportMetadataSchema,
        body: {
          export_id: EXPORT_COMP_ID,
          download_url: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/exports/${EXPORT_COMP_ID}`,
          expires_at: '2026-11-30T14:00:00Z',
          format: 'json',
          row_count: 1,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/exports/${EXPORT_COMP_ID}`,
        once: true,
        schema: z.string(),
        body: '{"rows":[]}',
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    await screen.findByRole('button', { name: 'best B2B SaaS observability platform' });

    // Enable Competitor Gap Only on Competitors tab
    await user.click(screen.getByRole('tab', { name: /competitors/i }));
    await user.click(await screen.findByLabelText(/competitor gap only/i));
    await waitFor(() => {
      expect(
        api.calls(
          'GET',
          `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
          '?competitor_gap=true&branded=neutral&limit=500',
        ),
      ).toBe(1);
    });

    // Switch to Citations tab -> sources query must NOT pass competitor_gap=true
    await user.click(screen.getByRole('tab', { name: /citations/i }));
    await waitFor(() => {
      expect(
        api.calls(
          'GET',
          `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/sources`,
          '?branded=neutral&group_by=url&ownership=all',
        ),
      ).toBe(1);
    });

    // Switch back to Prompts Inventory and click Export JSON -> POST /export must NOT send competitor_gap=true
    await user.click(screen.getByRole('tab', { name: /prompts inventory/i }));
    await user.click(screen.getByRole('button', { name: /export json/i }));
    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/export`)).toBe(1);
    });
    const exportReqs1 = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/ai-visibility/export'));
    expect((exportReqs1[0]?.body as Record<string, unknown>)?.competitor_gap).toBeUndefined();

    // Switch back to Competitors tab (where Competitor Gap Only is visible & enabled) -> Export JSON sends competitor_gap=true
    await user.click(screen.getByRole('tab', { name: /competitors/i }));
    await user.click(screen.getByRole('button', { name: /export json/i }));
    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/export`)).toBe(2);
    });
    const exportReqs2 = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/ai-visibility/export'));
    expect((exportReqs2[1]?.body as Record<string, unknown>)?.competitor_gap).toBe(true);
    api.assertPositiveCallBudget();
  });

  it('requests limit=300 for AnswerEvidenceDrawer prompt history and resets BrandMentionCard expanded state across observations', async () => {
    const baseResults = makeResultsResponse();
    const obsChatGPT = baseResults.rows[0]!;
    const obsGemini = {
      ...obsChatGPT,
      id: OBS_2_ID,
      engine: 'gemini' as const,
      model_name: 'gemini-2.5-pro',
    };
    const twoEngineResults = makeResultsResponse({
      rows: [obsChatGPT, obsGemini],
    });

    const detailChatGPT: AIVisAnswerDetailResponse = {
      observation: obsChatGPT,
      answer_text: 'Acme leads in B2B SaaS observability.',
      answer_markdown: '**Acme** leads in B2B SaaS observability.',
      sources: [],
      mentions: [
        {
          brand_name: 'Acme',
          brand_domain: 'acme.io',
          is_target_brand: true,
          mentioned: true,
          cited: true,
          match_source: 'both',
          first_mention_offset: 0,
          spans: [{ start: 0, end: 4 }],
        },
      ],
      requested_location_code: 2840,
      requested_language_code: 'en',
      truncated: false,
      meta: { evaluator_mode: 'local', provider_version: 'local-v1', latency_ms: 1, degraded: false },
    };

    const detailGemini: AIVisAnswerDetailResponse = {
      observation: obsGemini,
      answer_text: 'Teams often choose Acme for B2B SaaS telemetry.',
      answer_markdown: 'Teams often choose **Acme** for B2B SaaS telemetry.',
      sources: [],
      mentions: [
        {
          brand_name: 'Acme',
          brand_domain: 'acme.io',
          is_target_brand: true,
          mentioned: true,
          cited: false,
          match_source: 'prose',
          first_mention_offset: 19,
          spans: [{ start: 19, end: 23 }],
        },
      ],
      requested_location_code: 2840,
      requested_language_code: 'en',
      truncated: false,
      meta: { evaluator_mode: 'local', provider_version: 'local-v1', latency_ms: 1, degraded: false },
    };

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        search: '?branded=neutral&limit=500',
        schema: AIVisResultsResponseSchema,
        body: twoEngineResults,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        search: `?prompt_id=${PROMPT_1_ID}&include_history=true&branded=all&limit=300`,
        schema: AIVisResultsResponseSchema,
        body: twoEngineResults,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/observations/${OBS_1_ID}`,
        schema: AIVisAnswerDetailResponseSchema,
        body: detailChatGPT,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/observations/${OBS_2_ID}`,
        schema: AIVisAnswerDetailResponseSchema,
        body: detailGemini,
      }),
    ]);

    const user = userEvent.setup();
    render(
      <App
        initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility/prompts/${PROMPT_1_ID}`]}
      />,
    );

    const drawer = await screen.findByRole('dialog', { name: /answer evidence/i });
    await waitFor(() => {
      expect(
        api.calls(
          'GET',
          `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
          `?prompt_id=${PROMPT_1_ID}&include_history=true&branded=all&limit=300`,
        ),
      ).toBe(1);
    });

    // Open Brands tab on ChatGPT observation -> BrandMentionCard starts expanded
    await user.click(within(drawer).getByRole('tab', { name: /brands/i }));
    expect(await within(drawer).findByTestId('brand-mention-excerpt')).toHaveTextContent(
      /Acme leads in B2B SaaS observability/,
    );

    // Collapse the BrandMentionCard on ChatGPT observation
    await user.click(within(drawer).getByRole('button', { name: /1 mention excerpt/i }));
    expect(within(drawer).queryByTestId('brand-mention-excerpt')).not.toBeInTheDocument();

    // Switch to Gemini observation (also mentioning Acme) -> BrandMentionCard must remount expanded
    await user.click(within(drawer).getByRole('tab', { name: /gemini/i }));
    expect(await within(drawer).findByTestId('brand-mention-excerpt')).toHaveTextContent(
      /Teams often choose Acme for B2B SaaS telemetry/,
    );
    api.assertPositiveCallBudget();
  });

  it('refreshes parent tracker cache when saveAIVisTracker succeeds but setAIVisSchedule fails with 412', async () => {
    const initialState = makeConfiguredTrackerState({
      tracker: {
        ...makeConfiguredTrackerState().tracker!,
        enabled: false,
        next_check_at: null,
      },
    });
    const updatedTrackerState = makeConfiguredTrackerState({
      tracker: {
        ...initialState.tracker!,
        target_brand_name: 'Acme Renamed',
        enabled: false,
        next_check_at: null,
      },
      brands: [
        { name: 'Acme Renamed', domain: 'acme.io', aliases: ['Acme Cloud'], is_target: true },
        { name: 'RivalHQ', domain: 'rivalhq.com', is_target: false },
      ],
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        once: true,
        schema: AIVisTrackerStateSchema,
        body: initialState,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: updatedTrackerState,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: makeTrendResponse(),
      }),
      okRoute({
        method: 'PUT',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        once: true,
        schema: SaveAIVisTrackerResponseSchema,
        body: {
          state: updatedTrackerState,
          created: 0,
          updated: 0,
          skipped: 0,
        },
      }),
      errorRoute({
        method: 'PATCH',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/schedule`,
        once: true,
        status: 412,
        error: {
          error: 'DataForSEO credentials must be configured before enabling schedule',
          code: 'PROVIDER_NOT_CONFIGURED',
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    await user.click(await screen.findByRole('button', { name: /tracking settings/i }));
    const settingsDialog = await screen.findByRole('dialog', { name: /tracking settings/i });

    const brandInput = within(settingsDialog).getByLabelText(/target brand override/i);
    await user.clear(brandInput);
    await user.type(brandInput, 'Acme Renamed');

    const scheduleCheckbox = within(settingsDialog).getByLabelText(/enable recurring schedule/i);
    await user.click(scheduleCheckbox);

    await user.click(within(settingsDialog).getByRole('button', { name: /save settings/i }));

    // Modal stays open displaying the 412 schedule error
    expect(
      await within(settingsDialog).findByText(/dataforseo credentials must be configured/i),
    ).toBeInTheDocument();
    expect(screen.getByRole('dialog', { name: /tracking settings/i })).toBeInTheDocument();

    // Parent tracker query MUST have refetched despite schedule error so parent cache is not stale
    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`)).toBe(2);
    });
    api.assertPositiveCallBudget();
  });

  it('formats incomplete coverage in [0.895, 0.90) without rounding up to 90% in VisibilityTrendPanel', async () => {
    const borderlineIncompleteTrend = makeTrendResponse({
      comparison: 'incomplete',
      current: {
        runs: 2,
        expected: 1000,
        answered: 896,
        no_answer: 0,
        failed: 104,
        cells: 4,
        matched_cells: 4,
        coverage: 0.896,
        from: '2026-11-22T00:00:00Z',
        to: '2026-11-29T00:00:00Z',
      },
      previous: {
        runs: 2,
        expected: 1000,
        answered: 899,
        no_answer: 0,
        failed: 101,
        cells: 4,
        matched_cells: 4,
        coverage: 0.899,
        from: '2026-11-15T00:00:00Z',
        to: '2026-11-22T00:00:00Z',
      },
      mentions: { current: 70.0, previous: 60.0, change: null },
      citations: { current: 45.0, previous: 40.0, change: null },
    });

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeConfiguredTrackerState(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/results`,
        schema: AIVisResultsResponseSchema,
        body: makeResultsResponse(),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/trend`,
        schema: AIVisTrendResponseSchema,
        body: borderlineIncompleteTrend,
      }),
    ]);

    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=tracking`]} />);

    const alert = await screen.findByTestId('trend-incomplete-alert');
    expect(alert).toHaveTextContent('Current period answered coverage is 89.6% (896/1000)');
    expect(alert).toHaveTextContent('previous period coverage is 89.9% (899/1000)');
    expect(alert).not.toHaveTextContent('coverage is 90%');
    api.assertPositiveCallBudget();
  });
});
