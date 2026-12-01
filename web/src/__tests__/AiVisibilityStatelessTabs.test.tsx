import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import '@testing-library/jest-dom/vitest';
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { PromptResearchTab } from '../features/ai-visibility/PromptResearchTab';
import {
  AIVisBrandLookupResponseSchema,
  AIVisPromptExplorerResponseSchema,
  AIVisPromptResearchResponseSchema,
  AIVisResearchKeywordsSchema,
  AIVisResearchSetupResponseSchema,
  AIVisTrackerStateSchema,
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  SaveAIVisTrackerResponseSchema,
  SessionResponseSchema,
  WebsiteSetupResponseSchema,
  type AIVisBrandLookupResponse,
  type AIVisPromptExplorerResponse,
  type AIVisPromptResearchResponse,
  type AIVisTrackerState,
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
  close = vi.fn(() => {
    this.readyState = 2;
  });

  constructor(url: string | URL) {
    this.url = typeof url === 'string' ? url : url.toString();
    MockEventSource.instances.push(this);
  }

  addEventListener(): void {}

  removeEventListener(): void {}
}

const PROJECT_1_ID = '11111111-1111-4111-8111-111111111111';
const PROJECT_2_ID = '22222222-2222-4222-8222-222222222222';
const TRACKER_1_ID = '33333333-3333-4333-8333-333333333333';
const PROMPT_1_ID = '44444444-4444-4444-8444-444444444444';

const EXPECTED_VOLUME_DISCLOSURE =
  "Questions are ordered by relative demand and filtered against your project's Business Overview; raw AI search volume is not displayed because providers estimate it from Google search data.";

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

function makeTrackerState(project: Project = projectOne): AIVisTrackerState {
  return {
    configured: true,
    tracker: {
      id: TRACKER_1_ID,
      project_id: project.id,
      target_brand_name: project.brand_name ?? project.name,
      target_brand_domain: project.domain ?? '',
      brand_aliases: [project.name],
      competitors: [{ name: 'RivalHQ', domain: 'rivalhq.com' }],
      enabled: true,
      active_engines: ['chatgpt', 'gemini'],
      country_code: project.default_country,
      location_code: project.location_code,
      language_code: project.default_language,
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
    ],
    brands: [
      {
        name: project.brand_name ?? project.name,
        domain: project.domain ?? '',
        aliases: [project.name],
        is_target: true,
      },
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
    ],
    recent_runs: [],
    provider_configured: true,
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

function createDeferred(): { promise: Promise<void>; resolve: () => void } {
  let resolve!: () => void;
  const promise = new Promise<void>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function makeBrandLookupResponse(
  overrides: Partial<AIVisBrandLookupResponse['result']> = {},
): AIVisBrandLookupResponse {
  return {
    result: {
      query: 'acme.io',
      target_type: 'domain',
      target_value: 'acme.io',
      scope: 'domain',
      display_target: 'acme.io',
      competitors: [],
      location_code: 2840,
      language_code: 'en',
      total_mentions: 18,
      has_data: true,
      aggregates_are_domain_level: false,
      per_platform: [
        {
          platform: 'chat_gpt',
          location_code: 2840,
          language_code: 'en',
          mentions: 10,
          included_in_totals: true,
          top_pages: [],
          top_queries: [],
        },
        {
          platform: 'google',
          location_code: 2840,
          language_code: 'en',
          mentions: 8,
          included_in_totals: true,
          top_pages: [],
          top_queries: [],
        },
      ],
      share_of_voice: [
        {
          label: 'acme.io',
          target: 'acme.io',
          is_target: true,
          mentions: 18,
          share_pct: 100,
        },
      ],
      fetched_at: '2026-11-30T14:00:00Z',
      ...overrides,
    },
    cache_hit: false,
    estimated_cost_usd: 0.804,
  };
}

describe('AI Visibility Stateless Suite Tabs (Prompt Research, Prompt Explorer, Brand Lookup)', () => {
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

  it('Tab 2 (?tab=research): manages saved keywords with tracked topics, runs Auto-Discover Topics review, and saves website setup', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        once: true,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: ['Observability', 'cloud cost optimization'],
          tracked_topics: ['Observability'],
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: ['Observability', 'kubernetes security', 'distributed tracing'],
          tracked_topics: ['Observability', 'Kubernetes Observability'],
        },
      }),
      okRoute({
        method: 'PATCH',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        once: true,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: ['Observability', 'cloud cost optimization', 'kubernetes security'],
          tracked_topics: ['Observability'],
        },
      }),
      okRoute({
        method: 'PATCH',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        once: true,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: ['Observability', 'kubernetes security'],
          tracked_topics: ['Observability'],
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`,
        once: true,
        schema: AIVisResearchSetupResponseSchema,
        body: {
          keywords: ['Observability', 'kubernetes security'],
          status: 'review',
          review: {
            name: 'Acme Cloud',
            domain: 'acme.io',
            overview: 'B2B SaaS observability and distributed tracing platform for DevOps teams.',
            competitors: [
              {
                name: 'RivalHQ',
                domain: 'rivalhq.com',
                notes: 'Primary telemetry competitor',
              },
            ],
            preserve_competitors: false,
            suggested_topics: [
              {
                name: 'Kubernetes Observability',
                prompts: ['best kubernetes observability platform'],
              },
            ],
            suggested_keywords: ['distributed tracing', 'opentelemetry saas'],
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/website/setup`,
        once: true,
        schema: WebsiteSetupResponseSchema,
        body: {
          project: projectOne,
          seeded_tracking: true,
          keywords_ignored: false,
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=research`]} />);

    const chipBar = await screen.findByTestId('research-keywords-bar');
    expect(within(chipBar).getByRole('button', { name: 'Observability' })).toBeInTheDocument();
    expect(within(chipBar).getByText('Tracked topic')).toBeInTheDocument();
    expect(
      within(chipBar).getByRole('button', { name: 'cloud cost optimization' }),
    ).toBeInTheDocument();
    expect(screen.getByText('2 topics (max 100 saved)')).toBeInTheDocument();

    // Add a keyword via PATCH .../research/keywords
    const addInput = screen.getByRole('textbox', { name: /add research keyword/i });
    await user.type(addInput, 'kubernetes security');
    await user.click(screen.getByRole('button', { name: /^add$/i }));

    await waitFor(() => {
      expect(screen.getByText('3 topics (max 100 saved)')).toBeInTheDocument();
    });
    expect(within(screen.getByTestId('research-keywords-bar')).getByRole('button', { name: 'kubernetes security' })).toBeInTheDocument();
    expect(addInput).toHaveValue('');

    // Remove a keyword via PATCH .../research/keywords
    await user.click(screen.getByRole('button', { name: 'Remove cloud cost optimization' }));
    await waitFor(() => {
      expect(screen.getByText('2 topics (max 100 saved)')).toBeInTheDocument();
    });
    expect(
      within(screen.getByTestId('research-keywords-bar')).queryByRole('button', {
        name: 'cloud cost optimization',
      }),
    ).not.toBeInTheDocument();

    const patchRequests = api
      .requests()
      .filter(
        (r) =>
          r.method === 'PATCH' &&
          r.url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`),
      );
    expect(patchRequests).toHaveLength(2);
    expect(patchRequests[0]?.body).toEqual({ add: ['kubernetes security'] });
    expect(patchRequests[1]?.body).toEqual({ remove: ['cloud cost optimization'] });

    // Trigger Auto-Discover Topics -> review draft renders -> Save Website Setup
    await user.click(screen.getByRole('button', { name: /auto-discover topics/i }));

    const reviewCard = await screen.findByTestId('research-setup-review');
    expect(within(reviewCard).getByText('Website Research Review: Acme Cloud')).toBeInTheDocument();
    expect(
      within(reviewCard).getByText(/B2B SaaS observability and distributed tracing platform/i),
    ).toBeInTheDocument();
    expect(within(reviewCard).getByText('RivalHQ')).toBeInTheDocument();
    expect(within(reviewCard).getByText('Kubernetes Observability (1)')).toBeInTheDocument();
    expect(within(reviewCard).getByText('distributed tracing')).toBeInTheDocument();

    await user.click(within(reviewCard).getByRole('button', { name: /save website setup/i }));

    await waitFor(() => {
      expect(screen.queryByTestId('research-setup-review')).not.toBeInTheDocument();
    });
    expect(
      screen.getByText(
        /Website setup saved\. Project context, tracker topics, and research keywords updated\./i,
      ),
    ).toBeInTheDocument();

    const setupSaveRequest = api
      .requests()
      .find(
        (r) =>
          r.method === 'POST' && r.url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/website/setup`),
      );
    expect(setupSaveRequest?.body).toEqual({
      name: 'Acme Cloud',
      domain: 'acme.io',
      overview: 'B2B SaaS observability and distributed tracing platform for DevOps teams.',
      competitors: [
        {
          name: 'RivalHQ',
          domain: 'rivalhq.com',
          notes: 'Primary telemetry competitor',
        },
      ],
      suggested_topics: [
        {
          name: 'Kubernetes Observability',
          prompts: ['best kubernetes observability platform'],
        },
      ],
      suggested_keywords: ['distributed tracing', 'opentelemetry saas'],
      run_seeded_tracking: false,
    });

    await waitFor(() => {
      expect(
        within(screen.getByTestId('research-keywords-bar')).getByRole('button', {
          name: 'distributed tracing',
        }),
      ).toBeInTheDocument();
    });

    api.assertPositiveCallBudget();
  });

  it('Tab 2 (?tab=research): allows adding keywords at 100+ union via backend prepend, explains tracker-only chip removal with a status notice, and shows preserve_competitors copy in review draft', async () => {
    const savedHundred = Array.from(
      { length: 100 },
      (_, idx) => `saved-keyword-${String(idx + 1).padStart(3, '0')}`,
    );
    const trackerOnlyTopics = ['Observability', 'Kubernetes', 'Telemetry', 'FinOps', 'Compliance'];
    const initialUnion = [...savedHundred, ...trackerOnlyTopics];
    const afterAddUnion = ['opentelemetry saas', ...savedHundred.slice(0, 99), ...trackerOnlyTopics];

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: initialUnion,
          tracked_topics: trackerOnlyTopics,
        },
      }),
      okRoute({
        method: 'PATCH',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        once: true,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: afterAddUnion,
          tracked_topics: trackerOnlyTopics,
        },
      }),
      okRoute({
        method: 'PATCH',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        once: true,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: afterAddUnion,
          tracked_topics: trackerOnlyTopics,
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`,
        once: true,
        schema: AIVisResearchSetupResponseSchema,
        body: {
          keywords: afterAddUnion,
          status: 'review',
          review: {
            name: 'Acme Cloud',
            domain: 'acme.io',
            overview: 'B2B SaaS observability platform.',
            competitors: [],
            preserve_competitors: true,
            suggested_topics: [],
            suggested_keywords: ['otel collector'],
          },
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=research`]} />);

    const chipBar = await screen.findByTestId('research-keywords-bar');
    expect(screen.getByText('105 topics (max 100 saved)')).toBeInTheDocument();
    expect(screen.queryByText('105 / 100')).not.toBeInTheDocument();

    // Adding a keyword when merged union >= 100 must delegate to PATCH (no client-side cap rejection)
    const addInput = screen.getByRole('textbox', { name: /add research keyword/i });
    await user.type(addInput, 'opentelemetry saas');
    await user.click(screen.getByRole('button', { name: /^add$/i }));

    await waitFor(() => {
      expect(
        within(screen.getByTestId('research-keywords-bar')).getByRole('button', {
          name: 'opentelemetry saas',
        }),
      ).toBeInTheDocument();
    });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(addInput).toHaveValue('');

    // Removing a tracker-only topic shows an inline role="status" notice explaining why it stays
    await user.click(within(chipBar).getByRole('button', { name: 'Remove Observability' }));
    const statusNotice = await screen.findByRole('status');
    expect(statusNotice).toHaveTextContent(/Observability/i);
    expect(statusNotice).toHaveTextContent(/active Prompt Tracking topic/i);
    expect(statusNotice).toHaveTextContent(/archive its prompts in Prompt Tracking/i);
    expect(
      within(screen.getByTestId('research-keywords-bar')).getByRole('button', {
        name: 'Observability',
      }),
    ).toBeInTheDocument();

    const patchRequests = api
      .requests()
      .filter(
        (r) =>
          r.method === 'PATCH' &&
          r.url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`),
      );
    expect(patchRequests).toHaveLength(2);
    expect(patchRequests[0]?.body).toEqual({ add: ['opentelemetry saas'] });
    expect(patchRequests[1]?.body).toEqual({ remove: ['Observability'] });

    // Review draft with competitors=[] and preserve_competitors=true renders preservation notice
    await user.click(screen.getByRole('button', { name: /auto-discover topics/i }));
    const reviewCard = await screen.findByTestId('research-setup-review');
    expect(
      within(reviewCard).getByText('Existing project competitors will be preserved.'),
    ).toBeInTheDocument();
    expect(within(reviewCard).queryByText('None detected.')).not.toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('Tab 2 (?tab=research): runs research with verbatim disclosure, zero AI search volume metric, variants, Cited Sources Own & safe URL guard, cache badges, Track Prompt, and degraded badge', async () => {
    const researchBody: AIVisPromptResearchResponse = {
      keyword: 'Observability',
      prompts: [
        {
          text: 'Which B2B SaaS observability platforms support OpenTelemetry natively?',
          variants: [
            'best opentelemetry observability tools for saas',
            'saas monitoring with native otel ingest',
          ],
          sources: [
            {
              url: 'https://acme.io/docs/opentelemetry',
              domain: 'acme.io',
              title: 'Acme OpenTelemetry Guide',
              own: true,
            },
            {
              url: 'javascript:alert(1)',
              domain: 'malicious.example',
              title: 'Suspicious Payload',
              own: false,
            },
          ],
          own_domain_cited: true,
          brand_mentioned: true,
          tracked: false,
        },
        {
          text: 'How do startups evaluate log aggregation pricing?',
          variants: [],
          sources: [],
          own_domain_cited: false,
          brand_mentioned: false,
          tracked: true,
        },
      ],
      cache_hit: { stage1: true, stage2: false },
      semantic_topics: ['OpenTelemetry', 'Log Analytics'],
      estimated_cost_usd: 0.0245,
      meta: {
        provider_version: 'local-v1',
        latency_ms: 42,
        degraded: true,
      },
    };

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: {
          keywords: ['Observability'],
          tracked_topics: ['Observability'],
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`,
        once: true,
        schema: AIVisPromptResearchResponseSchema,
        body: researchBody,
      }),
      okRoute({
        method: 'PUT',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        once: true,
        schema: SaveAIVisTrackerResponseSchema,
        body: {
          state: makeTrackerState(projectOne),
          created: 1,
          updated: 0,
          skipped: 0,
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=research`]} />);

    // Exact verbatim inline disclosure text is visible before and after running research
    const disclosure = await screen.findByTestId('prompt-research-volume-disclosure');
    expect(disclosure).toHaveTextContent(EXPECTED_VOLUME_DISCLOSURE);

    // Click saved keyword chip to populate Research Keyword input, then run research
    const chipBar = await screen.findByTestId('research-keywords-bar');
    await user.click(within(chipBar).getByRole('button', { name: 'Observability' }));
    expect(screen.getByLabelText(/^research keyword$/i)).toHaveValue('Observability');

    await user.click(screen.getByRole('button', { name: /research prompts/i }));

    expect(
      await screen.findByText('Which B2B SaaS observability platforms support OpenTelemetry natively?'),
    ).toBeInTheDocument();

    // Verify exact disclosure text still present and zero AI search volume column or metric value
    expect(screen.getByTestId('prompt-research-volume-disclosure')).toHaveTextContent(
      EXPECTED_VOLUME_DISCLOSURE,
    );
    const table = screen.getByRole('table');
    const columnHeaders = within(table)
      .getAllByRole('columnheader')
      .map((th) => th.textContent?.trim());
    expect(columnHeaders).toEqual([
      'Rank',
      'Question & Variants',
      'Signals',
      'Cited Sources',
      'Action',
    ]);
    expect(table.textContent ?? '').not.toMatch(/ai search volume/i);

    // Stage-1 & Stage-2 cache indicators and header degraded badge
    expect(screen.getByTestId('stage1-cache-badge')).toHaveTextContent('Stage 1: Cache Hit');
    expect(screen.getByTestId('stage2-cache-badge')).toHaveTextContent('Stage 2: Live');
    expect(screen.getByTestId('degraded-badge')).toHaveTextContent('Degraded (Local Fallback)');

    // Expand variants
    expect(screen.queryByTestId('prompt-variants-0')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /2 variants/i }));
    const variantsList = screen.getByTestId('prompt-variants-0');
    expect(
      within(variantsList).getByText('best opentelemetry observability tools for saas'),
    ).toBeInTheDocument();
    expect(
      within(variantsList).getByText('saas monitoring with native otel ingest'),
    ).toBeInTheDocument();

    // Open Cited Sources -> Own badge + safe https link + blocked javascript: URL with no anchor
    await user.click(screen.getByRole('button', { name: /cited sources \(2\)/i }));
    const sourcesPanel = screen.getByTestId('cited-sources-panel-0');
    const safeLink = within(sourcesPanel).getByRole('link', { name: /acme opentelemetry guide/i });
    expect(safeLink).toHaveAttribute('href', 'https://acme.io/docs/opentelemetry');
    expect(safeLink).toHaveAttribute('target', '_blank');
    expect(safeLink).toHaveAttribute('rel', 'noopener noreferrer');
    expect(within(sourcesPanel).getByText('Own')).toBeInTheDocument();

    expect(within(sourcesPanel).getByText('Suspicious Payload')).toBeInTheDocument();
    expect(within(sourcesPanel).getByText('Blocked unsafe URL')).toBeInTheDocument();
    expect(sourcesPanel.querySelectorAll('a')).toHaveLength(1);
    expect(sourcesPanel.querySelector('a[href^="javascript:"]')).toBeNull();

    // Click Track Prompt -> PUT /tracker
    await user.click(screen.getByRole('button', { name: /track prompt/i }));
    await waitFor(() => {
      expect(
        api.calls('PUT', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`),
      ).toBe(1);
    });
    const putTrackerReq = api
      .requests()
      .find(
        (r) =>
          r.method === 'PUT' &&
          r.url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`),
      );
    expect(putTrackerReq?.body).toEqual({
      prompts: [
        {
          text: 'Which B2B SaaS observability platforms support OpenTelemetry natively?',
          topic: 'Observability',
        },
      ],
    });
    expect(
      screen.getByText(
        /Added "Which B2B SaaS observability platforms support OpenTelemetry natively\?" to Prompt Tracking under topic "Observability"\./i,
      ),
    ).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /track prompt/i })).not.toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('Tab 2 (?tab=research): renders inline alerts cleanly for 402 BUDGET_EXCEEDED and 412 EXTERNAL_NOT_CONFIGURED', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: { keywords: [], tracked_topics: [] },
      }),
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`,
        once: true,
        status: 402,
        error: {
          code: 'BUDGET_EXCEEDED',
          error: 'Monthly AI research budget limit reached.',
        },
      }),
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`,
        once: true,
        status: 412,
        error: {
          code: 'EXTERNAL_NOT_CONFIGURED',
          error: 'Configure DataForSEO credentials in Settings before running research.',
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=research`]} />);

    const keywordInput = await screen.findByLabelText(/^research keyword$/i);
    await user.type(keywordInput, 'b2b usage billing');
    await user.click(screen.getByRole('button', { name: /research prompts/i }));

    const budgetAlert = await screen.findByRole('alert');
    expect(budgetAlert).toHaveTextContent(
      'BUDGET_EXCEEDED: Monthly AI research budget limit reached.',
    );
    expect(screen.queryByRole('table')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /research prompts/i }));
    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent(
        'EXTERNAL_NOT_CONFIGURED: Configure DataForSEO credentials in Settings before running research.',
      );
    });
    expect(screen.queryByRole('table')).not.toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('Tab 2 (?tab=research): drops stale in-flight research and setup responses from Project A after switching to Project B', async () => {
    const unconfiguredProjectTwoTracker: AIVisTrackerState = {
      ...makeTrackerState(projectTwo),
      configured: false,
      tracker: null,
      topics: [],
      prompts: [],
      recent_runs: [],
    };

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne, projectTwo]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: unconfiguredProjectTwoTracker,
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: { keywords: ['acme telemetry'], tracked_topics: [] },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: { keywords: ['beacon compliance'], tracked_topics: ['beacon compliance'] },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`,
        once: true,
        schema: AIVisPromptResearchResponseSchema,
        body: {
          keyword: 'acme telemetry',
          prompts: [
            {
              text: 'Project A leaked telemetry question',
              variants: [],
              sources: [],
              own_domain_cited: false,
              brand_mentioned: true,
              tracked: false,
            },
          ],
          cache_hit: { stage1: false, stage2: false },
          estimated_cost_usd: 0.02,
          meta: {
            provider_version: 'local-v1',
            latency_ms: 15,
            degraded: true,
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`,
        once: true,
        schema: AIVisResearchSetupResponseSchema,
        body: {
          keywords: ['acme telemetry'],
          status: 'review',
          review: {
            name: 'Acme Cloud Stale Draft',
            domain: 'acme.io',
            overview: 'Project A stale overview draft that must not leak.',
            competitors: [],
            preserve_competitors: false,
            suggested_topics: [],
            suggested_keywords: ['stale keyword'],
          },
        },
      }),
    ]);

    const baseFetch = api.fetch;
    const researchGate = createDeferred();
    const setupGate = createDeferred();
    vi.stubGlobal(
      'fetch',
      vi.fn<typeof fetch>(async (input, init) => {
        const response = await baseFetch(input, init);
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const method = (
          init?.method ?? (input instanceof Request ? input.method : 'GET')
        ).toUpperCase();
        if (
          method === 'POST' &&
          url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`)
        ) {
          await researchGate.promise;
        } else if (
          method === 'POST' &&
          url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`)
        ) {
          await setupGate.promise;
        }
        return response;
      }),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=research`]} />);

    const chipBarA = await screen.findByTestId('research-keywords-bar');
    await user.click(within(chipBarA).getByRole('button', { name: 'acme telemetry' }));

    // Launch both in-flight operations on Project A
    await user.click(screen.getByRole('button', { name: /research prompts/i }));
    await user.click(screen.getByRole('button', { name: /auto-discover topics/i }));

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`)).toBe(1);
      expect(
        api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`),
      ).toBe(1);
    });

    // Switch to Project B via project switcher, then open Prompt Research tab on Project B
    await user.selectOptions(screen.getByTestId('project-switcher'), PROJECT_2_ID);
    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/tracker`)).toBe(1);
    });
    await user.click(screen.getByRole('tab', { name: /prompt research/i }));

    await waitFor(() => {
      expect(
        within(screen.getByTestId('research-keywords-bar')).getByRole('button', {
          name: 'beacon compliance',
        }),
      ).toBeInTheDocument();
    });

    // Now resolve Project A's stale promises
    await act(async () => {
      researchGate.resolve();
      setupGate.resolve();
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.queryByText('Project A leaked telemetry question')).not.toBeInTheDocument();
    expect(screen.queryByTestId('research-setup-review')).not.toBeInTheDocument();
    expect(screen.queryByTestId('degraded-badge')).not.toBeInTheDocument();
    expect(
      within(screen.getByTestId('research-keywords-bar')).getByRole('button', {
        name: 'beacon compliance',
      }),
    ).toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('Tab 2 (PromptResearchTab): drops stale in-flight research and setup responses when projectId prop changes in-place', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: { keywords: ['acme telemetry'], tracked_topics: [] },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/research/keywords`,
        schema: AIVisResearchKeywordsSchema,
        body: { keywords: ['beacon compliance'], tracked_topics: [] },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`,
        once: true,
        schema: AIVisPromptResearchResponseSchema,
        body: {
          keyword: 'acme telemetry',
          prompts: [
            {
              text: 'Stale in-place Project A question',
              variants: [],
              sources: [],
              own_domain_cited: false,
              brand_mentioned: true,
              tracked: false,
            },
          ],
          cache_hit: { stage1: false, stage2: false },
          estimated_cost_usd: 0.02,
          meta: {
            provider_version: 'local-v1',
            latency_ms: 12,
            degraded: true,
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`,
        once: true,
        schema: AIVisResearchSetupResponseSchema,
        body: {
          keywords: ['acme telemetry'],
          status: 'review',
          review: {
            name: 'In-Place Stale Draft',
            domain: 'acme.io',
            overview: 'Must not appear after projectId changes.',
            competitors: [],
            preserve_competitors: false,
            suggested_topics: [],
            suggested_keywords: [],
          },
        },
      }),
    ]);

    const baseFetch = api.fetch;
    const researchGate = createDeferred();
    const setupGate = createDeferred();
    vi.stubGlobal(
      'fetch',
      vi.fn<typeof fetch>(async (input, init) => {
        const response = await baseFetch(input, init);
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const method = (
          init?.method ?? (input instanceof Request ? input.method : 'GET')
        ).toUpperCase();
        if (
          method === 'POST' &&
          url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`)
        ) {
          await researchGate.promise;
        } else if (
          method === 'POST' &&
          url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`)
        ) {
          await setupGate.promise;
        }
        return response;
      }),
    );

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const onTrackerChanged = vi.fn();
    const onDegradedChange = vi.fn();
    const user = userEvent.setup();

    const { rerender } = render(
      <QueryClientProvider client={queryClient}>
        <PromptResearchTab
          projectId={PROJECT_1_ID}
          isAuthenticated
          onTrackerChanged={onTrackerChanged}
          onDegradedChange={onDegradedChange}
        />
      </QueryClientProvider>,
    );

    const chipBarA = await screen.findByTestId('research-keywords-bar');
    await user.click(within(chipBarA).getByRole('button', { name: 'acme telemetry' }));
    await user.click(screen.getByRole('button', { name: /research prompts/i }));
    await user.click(screen.getByRole('button', { name: /auto-discover topics/i }));

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research`)).toBe(1);
      expect(
        api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/research/setup`),
      ).toBe(1);
    });

    onDegradedChange.mockClear();

    // Switch projectId prop directly while PromptResearchTab remains mounted
    rerender(
      <QueryClientProvider client={queryClient}>
        <PromptResearchTab
          projectId={PROJECT_2_ID}
          isAuthenticated
          onTrackerChanged={onTrackerChanged}
          onDegradedChange={onDegradedChange}
        />
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(
        within(screen.getByTestId('research-keywords-bar')).getByRole('button', {
          name: 'beacon compliance',
        }),
      ).toBeInTheDocument();
    });

    await act(async () => {
      researchGate.resolve();
      setupGate.resolve();
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(screen.queryByText('Stale in-place Project A question')).not.toBeInTheDocument();
    expect(screen.queryByTestId('research-setup-review')).not.toBeInTheDocument();
    expect(onDegradedChange).not.toHaveBeenCalledWith(true);

    api.assertPositiveCallBudget();
  });

  it('Tab 3 (?tab=explorer): enforces 500-char counter, toggles Web Search & models, shows NG Claude warning + Gemini note, and renders 2 healthy cards with UTF-16 marks + 1 isolated Claude error card', async () => {
    const chatGptText = '\uD835\uDC00 Acme Cloud leads B2B SaaS observability with OpenTelemetry.';
    const geminiText = 'Teams evaluating Caf\u00e9-ready stacks shortlist Acme alongside RivalHQ.';
    const geminiStart = geminiText.indexOf('Acme');
    expect(chatGptText.slice(3, 7)).toBe('Acme');
    expect(geminiText.slice(geminiStart, geminiStart + 4)).toBe('Acme');

    const explorerResponse: AIVisPromptExplorerResponse = {
      prompt: 'Compare B2B SaaS observability platforms for Kubernetes.',
      highlight_brand: 'Acme',
      fetched_at: '2026-11-30T14:05:00Z',
      estimated_cost_usd: 0.38,
      results: [
        {
          model: 'chat_gpt',
          model_name: 'gpt-5.4',
          status: 'ok',
          text: chatGptText,
          citations: [
            {
              url: 'https://acme.io/otel',
              domain: 'acme.io',
              title: 'Acme OTel Architecture',
              matched_brand: true,
            },
            {
              url: 'javascript:alert(2)',
              domain: 'bad.example',
              title: 'Malicious Reference',
              matched_brand: false,
            },
          ],
          fan_out_queries: [
            'best opentelemetry saas platforms 2026',
            'acme cloud kubernetes tracing benchmark',
          ],
          output_tokens: 428,
          web_search: true,
          web_search_country_code: 'NG',
          brand_mentioned: true,
          highlight_spans: [{ start: 3, end: 7 }],
          cache_hit: true,
        },
        {
          model: 'claude',
          model_name: 'claude-sonnet-4-5',
          status: 'error',
          citations: [],
          fan_out_queries: [],
          output_tokens: 0,
          web_search: true,
          web_search_country_code: 'NG',
          brand_mentioned: false,
          highlight_spans: [],
          cache_hit: false,
          error_code: 'UNSUPPORTED_COUNTRY',
          message: 'Claude web search does not support country NG.',
        },
        {
          model: 'gemini',
          model_name: 'gemini-2.5-pro',
          status: 'ok',
          text: geminiText,
          citations: [
            {
              url: 'https://acme.io/pricing',
              domain: 'acme.io',
              title: 'Acme Pricing Tiers',
              matched_brand: true,
            },
          ],
          fan_out_queries: [],
          output_tokens: 312,
          web_search: true,
          web_search_country_code: null,
          brand_mentioned: true,
          highlight_spans: [{ start: geminiStart, end: geminiStart + 4 }],
          cache_hit: false,
        },
      ],
    };

    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/explore`,
        once: true,
        schema: AIVisPromptExplorerResponseSchema,
        body: explorerResponse,
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=explorer`]} />);

    const promptInput = await screen.findByLabelText(/^prompt$/i);
    expect(screen.getByTestId('explorer-prompt-counter')).toHaveTextContent('0 / 500');

    // Enforce 500-char limit via textarea maxLength and live counter
    await user.click(promptInput);
    await user.paste('a'.repeat(505));
    expect((promptInput as HTMLTextAreaElement).value).toHaveLength(500);
    expect(screen.getByTestId('explorer-prompt-counter')).toHaveTextContent('500 / 500');

    // Toggle Web Search OFF -> disables country dropdown and updates cost ceiling
    const webSearchSwitch = screen.getByRole('switch', { name: /web search/i });
    const countrySelect = screen.getByLabelText(/web search country/i);
    expect(webSearchSwitch).toHaveAttribute('aria-checked', 'true');
    expect(screen.getByTestId('explorer-cost-estimate')).toHaveTextContent('Est. $0.09');

    await user.click(webSearchSwitch);
    expect(webSearchSwitch).toHaveAttribute('aria-checked', 'false');
    expect(countrySelect).toBeDisabled();
    expect(screen.getByTestId('explorer-cost-estimate')).toHaveTextContent('Est. $0.05');

    await user.click(webSearchSwitch);
    expect(webSearchSwitch).toHaveAttribute('aria-checked', 'true');
    expect(countrySelect).toBeEnabled();

    // Check Claude & Gemini and select Nigeria (NG)
    await user.click(screen.getByRole('checkbox', { name: /claude/i }));
    await user.click(screen.getByRole('checkbox', { name: /gemini/i }));
    await user.selectOptions(countrySelect, 'NG');

    expect(screen.getByTestId('claude-country-warning')).toHaveTextContent(
      /Claude web search does not support country NG/i,
    );
    expect(screen.getByTestId('gemini-country-note')).toHaveTextContent(
      'Gemini ignores web search country',
    );
    expect(screen.getByTestId('explorer-cost-estimate')).toHaveTextContent('Est. $0.38');

    // Submit real prompt
    const promptQuery = 'Compare B2B SaaS observability platforms for Kubernetes.';
    await user.clear(promptInput);
    await user.type(promptInput, promptQuery);
    expect(screen.getByTestId('explorer-prompt-counter')).toHaveTextContent(
      `${promptQuery.length} / 500`,
    );

    await user.click(screen.getByRole('button', { name: /explore/i }));

    // Verify ChatGPT healthy card
    const chatCard = await screen.findByTestId('explorer-card-chat_gpt');
    expect(within(chatCard).getByText('Brand Mentioned')).toBeInTheDocument();
    expect(within(chatCard).getByText('Web Search Used (NG)')).toBeInTheDocument();
    expect(within(chatCard).getByText('Output Tokens: 428')).toBeInTheDocument();
    expect(within(chatCard).getByText('Cached')).toBeInTheDocument();

    const chatMark = within(chatCard).getByTestId('explorer-highlight-chat_gpt');
    expect(chatMark.tagName.toLowerCase()).toBe('mark');
    expect(chatMark.textContent).toBe('Acme');

    // Expand Fan-Out Search Queries
    expect(within(chatCard).queryByTestId('explorer-fanout-chat_gpt')).not.toBeInTheDocument();
    await user.click(within(chatCard).getByRole('button', { name: /fan-out search queries \(2\)/i }));
    const fanoutList = within(chatCard).getByTestId('explorer-fanout-chat_gpt');
    expect(
      within(fanoutList).getByText('best opentelemetry saas platforms 2026'),
    ).toBeInTheDocument();
    expect(
      within(fanoutList).getByText('acme cloud kubernetes tracing benchmark'),
    ).toBeInTheDocument();

    // Safe citation + Matched Brand pill + blocked javascript: citation
    const chatSafeLink = within(chatCard).getByRole('link', { name: /acme otel architecture/i });
    expect(chatSafeLink).toHaveAttribute('href', 'https://acme.io/otel');
    expect(chatSafeLink).toHaveAttribute('rel', 'noopener noreferrer');
    expect(within(chatCard).getByText('Matched Brand')).toBeInTheDocument();
    expect(within(chatCard).getByText('Blocked unsafe URL')).toBeInTheDocument();
    expect(chatCard.querySelectorAll('a')).toHaveLength(1);
    expect(chatCard.querySelector('a[href^="javascript:"]')).toBeNull();

    // Verify Gemini healthy card
    const geminiCard = screen.getByTestId('explorer-card-gemini');
    expect(within(geminiCard).getByText('Brand Mentioned')).toBeInTheDocument();
    expect(within(geminiCard).getByText('Web Search Used')).toBeInTheDocument();
    expect(within(geminiCard).getByText('Output Tokens: 312')).toBeInTheDocument();
    const geminiMark = within(geminiCard).getByTestId('explorer-highlight-gemini');
    expect(geminiMark.tagName.toLowerCase()).toBe('mark');
    expect(geminiMark.textContent).toBe('Acme');
    expect(within(geminiCard).getByText('Matched Brand')).toBeInTheDocument();

    // Verify isolated Claude error card does not block siblings
    const claudeCard = screen.getByTestId('explorer-card-claude');
    const claudeError = within(claudeCard).getByTestId('explorer-error-claude');
    expect(claudeError).toHaveAttribute('role', 'alert');
    expect(claudeError).toHaveTextContent('UNSUPPORTED_COUNTRY');
    expect(claudeError).toHaveTextContent('Claude web search does not support country NG.');

    const exploreReq = api
      .requests()
      .find(
        (r) =>
          r.method === 'POST' &&
          r.url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/explore`),
      );
    expect(exploreReq?.body).toEqual({
      prompt: promptQuery,
      models: ['chat_gpt', 'claude', 'gemini'],
      web_search: true,
      web_search_country_code: 'NG',
      highlight_brand: 'Acme',
    });

    api.assertPositiveCallBudget();
  });

  it('Tab 4 (?tab=brand-lookup): toggles Research Scope by target type, blocks self-match & >5 competitors with 0 calls, omits scope on dotted keyword Next.js, and transmits explicit domain scope', async () => {
    const api = mockApiRoutes([
      ...makeShellRoutes([projectOne]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectOne),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`,
        once: true,
        schema: AIVisBrandLookupResponseSchema,
        body: makeBrandLookupResponse({
          query: 'Next.js',
          target_type: 'keyword',
          target_value: 'Next.js',
          scope: undefined,
          display_target: 'Next.js',
        }),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`,
        once: true,
        schema: AIVisBrandLookupResponseSchema,
        body: makeBrandLookupResponse({
          query: 'acme.io',
          target_type: 'domain',
          target_value: 'acme.io',
          scope: 'domain',
          display_target: 'acme.io',
        }),
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_1_ID}/ai-visibility?tab=brand-lookup`]} />);

    const queryInput = await screen.findByLabelText(/brand or domain/i);
    const scopeSelect = screen.getByLabelText(/research scope/i);
    const competitorsInput = screen.getByLabelText(/competitors/i);
    const lookupButton = screen.getByRole('button', { name: /lookup/i });

    // Keyword disables Research Scope with explanatory tooltip title
    await user.clear(queryInput);
    await user.type(queryInput, 'b2b workflow automation');
    expect(screen.getByTestId('brand-lookup-target-type')).toHaveTextContent('Detected: Keyword');
    expect(scopeSelect).toBeDisabled();
    expect(scopeSelect).toHaveAttribute('title', 'Scopes apply to domain lookups');

    // Domain with path enables Research Scope and auto-defaults to subfolder
    await user.clear(queryInput);
    await user.type(queryInput, 'acme.io/blog');
    expect(screen.getByTestId('brand-lookup-target-type')).toHaveTextContent('Detected: Domain');
    expect(scopeSelect).toBeEnabled();
    expect(scopeSelect).not.toHaveAttribute('title');
    expect(scopeSelect).toHaveValue('subfolder');

    // Self-matching competitor validation blocks with 0 network calls
    await user.type(competitorsInput, 'acme.io');
    await user.click(lookupButton);
    expect(screen.getByRole('alert')).toHaveTextContent(
      /Competitor "acme\.io" matches the target query/i,
    );
    expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`)).toBe(
      0,
    );

    // >5 competitors validation blocks with 0 network calls
    await user.clear(competitorsInput);
    await user.type(competitorsInput, 'r1.io, r2.io, r3.io, r4.io, r5.io, r6.io');
    await user.click(lookupButton);
    expect(screen.getByRole('alert')).toHaveTextContent(/Enter at most 5 competitors/i);
    expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`)).toBe(
      0,
    );

    // Dotted DevTools keyword regression: Next.js omits scope in POST payload
    await user.clear(competitorsInput);
    await user.clear(queryInput);
    await user.type(queryInput, 'Next.js');
    await user.click(lookupButton);

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`)).toBe(
        1,
      );
    });

    // Explicit scope selection on acme.io transmits scope: "domain"
    await user.clear(queryInput);
    await user.type(queryInput, 'acme.io');
    await user.selectOptions(scopeSelect, 'domain');
    await user.click(lookupButton);

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`)).toBe(
        2,
      );
    });

    const lookupRequests = api
      .requests()
      .filter(
        (r) =>
          r.method === 'POST' &&
          r.url.endsWith(`/api/v1/projects/${PROJECT_1_ID}/ai-visibility/brand-lookup`),
      );
    expect(lookupRequests).toHaveLength(2);
    expect(lookupRequests[0]?.body).toEqual({ query: 'Next.js' });
    expect(lookupRequests[0]?.body).not.toHaveProperty('scope');
    expect(lookupRequests[1]?.body).toEqual({ query: 'acme.io', scope: 'domain' });

    api.assertPositiveCallBudget();
  });

  it('Tab 4 (?tab=brand-lookup): renders domain-level disclosure, non-US ChatGPT scope note, SOV 100.0% vs 0.0% vs No data, expandable sample_prompts, safe Top Queries, and zero fabricated volume chart/text', async () => {
    const brandLookupBody: AIVisBrandLookupResponse = {
      result: {
        query: 'acme.io/blog',
        target_type: 'domain',
        target_value: 'acme.io',
        scope: 'subfolder',
        display_target: 'acme.io/blog',
        competitors: ['rival.io', 'nodata.io'],
        location_code: 2826,
        language_code: 'en',
        total_mentions: 30,
        has_data: true,
        aggregates_are_domain_level: true,
        per_platform: [
          {
            platform: 'chat_gpt',
            location_code: 2840,
            language_code: 'en',
            mentions: 14,
            included_in_totals: false,
            scope_note: 'ChatGPT LLM Mentions is US-English only; excluded from GB totals.',
            top_pages: [
              {
                url: 'https://acme.io/blog/otel-guide',
                domain: 'acme.io',
                title: 'OpenTelemetry Scaling Guide',
                mentions: 12,
                sample_prompts: [
                  'how to scale opentelemetry collector for b2b saas',
                  'best otel architecture for multi-tenant apps',
                ],
              },
              {
                url: 'javascript:alert(3)',
                domain: 'evil.example',
                title: 'Blocked Page Link',
                mentions: 1,
                sample_prompts: [],
              },
            ],
            top_queries: [
              {
                question: 'Which observability vendors publish OpenTelemetry benchmarks?',
                answer_snippet:
                  'Acme publishes detailed OTel ingestion benchmarks on its engineering blog.',
                platform: 'chat_gpt',
                sources: [
                  {
                    url: 'https://acme.io/blog/otel-guide',
                    domain: 'acme.io',
                    title: 'OpenTelemetry Scaling Guide',
                  },
                  {
                    url: 'javascript:alert(4)',
                    domain: 'bad.example',
                    title: 'Unsafe Query Source',
                  },
                ],
                mentioned_brands: ['Acme', 'RivalHQ'],
              },
            ],
          },
          {
            platform: 'google',
            location_code: 2826,
            language_code: 'en',
            mentions: 30,
            included_in_totals: true,
            top_pages: [],
            top_queries: [],
          },
        ],
        share_of_voice: [
          {
            label: 'acme.io',
            target: 'acme.io',
            is_target: true,
            mentions: 30,
            share_pct: 100.0,
          },
          {
            label: 'rival.io',
            target: 'rival.io',
            is_target: false,
            mentions: 0,
            share_pct: 0.0,
          },
          {
            label: 'nodata.io',
            target: 'nodata.io',
            is_target: false,
            mentions: null,
            share_pct: null,
          },
        ],
        fetched_at: '2026-11-30T14:10:00Z',
      },
      cache_hit: false,
      estimated_cost_usd: 1.006,
    };

    const api = mockApiRoutes([
      ...makeShellRoutes([projectTwo]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/tracker`,
        schema: AIVisTrackerStateSchema,
        body: makeTrackerState(projectTwo),
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${PROJECT_2_ID}/ai-visibility/brand-lookup`,
        once: true,
        schema: AIVisBrandLookupResponseSchema,
        body: brandLookupBody,
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${PROJECT_2_ID}/ai-visibility?tab=brand-lookup`]} />);

    const queryInput = await screen.findByLabelText(/brand or domain/i);
    const competitorsInput = screen.getByLabelText(/competitors/i);
    await user.clear(queryInput);
    await user.type(queryInput, 'acme.io/blog');
    await user.type(competitorsInput, 'rival.io, nodata.io');
    await user.click(screen.getByRole('button', { name: /lookup/i }));

    // Domain-level disclosure banner
    const disclosure = await screen.findByTestId('domain-level-disclosure');
    expect(disclosure).toHaveTextContent(
      /Aggregate mention KPIs and Share of Voice reflect domain-level visibility for acme\.io/i,
    );
    expect(disclosure).toHaveTextContent(/filtered strictly to acme\.io\/blog/i);

    // KPI cards & non-US ChatGPT scope note
    expect(screen.getByTestId('kpi-total-mentions')).toHaveTextContent('30');
    expect(screen.getByTestId('kpi-chatgpt-mentions')).toHaveTextContent('14');
    expect(screen.getByTestId('chatgpt-scope-note')).toHaveTextContent(
      'ChatGPT LLM Mentions is US-English only; excluded from GB totals.',
    );
    expect(screen.getByTestId('kpi-google-mentions')).toHaveTextContent('30');

    // Share of Voice: 100.0% vs 0.0% vs "No data" distinction
    const sovRowTarget = screen.getByTestId('sov-row-acme.io');
    expect(within(sovRowTarget).getByText('Target')).toBeInTheDocument();
    expect(within(sovRowTarget).getByText('30')).toBeInTheDocument();
    expect(within(sovRowTarget).getByText('100.0%')).toBeInTheDocument();

    const sovRowZero = screen.getByTestId('sov-row-rival.io');
    expect(within(sovRowZero).getByText('0')).toBeInTheDocument();
    expect(within(sovRowZero).getByText('0.0%')).toBeInTheDocument();
    expect(within(sovRowZero).queryByText('No data')).not.toBeInTheDocument();

    const sovRowNoData = screen.getByTestId('sov-row-nodata.io');
    expect(within(sovRowNoData).getAllByText('No data')).toHaveLength(2);
    expect(within(sovRowNoData).queryByText('0.0%')).not.toBeInTheDocument();

    const sovChart = screen.getByRole('img', { name: /share of voice distribution/i });
    expect(sovChart.children).toHaveLength(1);
    expect(sovChart.children[0]).toHaveAttribute('title', 'acme.io: 100.0%');

    // Expandable sample_prompts on Top Cited Pages + safe URL rendering
    expect(screen.queryByTestId('page-sample-prompts-0')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /2 sample prompts/i }));
    const samplePromptsList = screen.getByTestId('page-sample-prompts-0');
    expect(
      within(samplePromptsList).getByText('how to scale opentelemetry collector for b2b saas'),
    ).toBeInTheDocument();
    expect(
      within(samplePromptsList).getByText('best otel architecture for multi-tenant apps'),
    ).toBeInTheDocument();

    // Top Queries with mentioned brands & safe cited sources
    expect(
      screen.getByText('Which observability vendors publish OpenTelemetry benchmarks?'),
    ).toBeInTheDocument();
    expect(screen.getByText('Acme')).toBeInTheDocument();
    expect(screen.getByText('RivalHQ')).toBeInTheDocument();

    const tabRoot = screen.getByTestId('brand-lookup-tab');
    const safeLinks = within(tabRoot).getAllByRole('link', { name: /opentelemetry scaling guide/i });
    expect(safeLinks).toHaveLength(2);
    for (const link of safeLinks) {
      expect(link).toHaveAttribute('href', 'https://acme.io/blog/otel-guide');
      expect(link).toHaveAttribute('target', '_blank');
      expect(link).toHaveAttribute('rel', 'noopener noreferrer');
    }
    expect(within(tabRoot).getAllByText('Blocked unsafe URL')).toHaveLength(2);
    expect(tabRoot.querySelector('a[href^="javascript:"]')).toBeNull();

    // Zero fabricated search volume chart or text
    expect(tabRoot.textContent ?? '').not.toMatch(/ai search volume|monthly search volume|search volume/i);
    expect(tabRoot.querySelectorAll('canvas')).toHaveLength(0);

    api.assertPositiveCallBudget();
  });
});
