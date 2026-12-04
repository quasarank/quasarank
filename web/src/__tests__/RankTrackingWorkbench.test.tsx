import '@testing-library/jest-dom/vitest';
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { toRankCsv } from '../features/rank-tracking/rankCsv';
import {
  minutesUntil,
  rankPhaseLabel,
  reconcileLiveProgress,
} from '../features/rank-tracking/rankFormat';
import {
  JobsListResponseSchema,
  KeywordCountriesResponseSchema,
  ProjectsListResponseSchema,
  RankAddKeywordsResponseSchema,
  RankConfigResponseSchema,
  RankConfigsResponseSchema,
  RankCostEstimateSchema,
  RankLatestResultsSchema,
  RankKeywordHistorySchema,
  RankMatrixSchema,
  RankPinKeywordsResponseSchema,
  RankRemoveKeywordsResponseSchema,
  RankTrendSchema,
  RankTriggerRunResponseSchema,
  SessionResponseSchema,
  type KeywordCountryInfo,
  type Project,
  type RankConfig,
  type RankConfigSummary,
  type RankLatestResults,
  type RankProgressEvent,
  type RankResultRow,
  type RankRunStatus,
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

const P1 = '11111111-1111-4111-8111-111111111111';
const P2 = '22222222-2222-4222-8222-222222222222';
const CFG_OWN = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1';
const CFG_OTHER = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2';
const CFG_DAILY = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3';
const CFG_MONTHLY = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa4';
const CFG_NEW = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa5';
const RUN_1 = 'cccccccc-cccc-4ccc-8ccc-ccccccccccc1';
const RUN_2 = 'cccccccc-cccc-4ccc-8ccc-ccccccccccc2';
const RUN_ACTIVE = 'cccccccc-cccc-4ccc-8ccc-ccccccccccc9';
const JOB_1 = 'dddddddd-dddd-4ddd-8ddd-ddddddddddd1';
const KW_A = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee1';
const KW_B = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee2';
const KW_C = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee3';
const KW_D = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee4';
const KW_REMOVED = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee9';
const KW_NEW_1 = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee5';
const KW_NEW_2 = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee6';

const projectOne: Project = {
  id: P1,
  name: 'Example Cloud',
  brand_name: 'Example',
  domain: 'example.com',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
};

const projectTwo: Project = {
  id: P2,
  name: 'Example Labs',
  brand_name: 'Labs',
  domain: 'example.net',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-21T10:00:00Z',
  updated_at: '2026-11-21T10:00:00Z',
};

function rankBase(projectId: string, configId: string): string {
  return `/api/v1/projects/${projectId}/rank/configs/${configId}`;
}

function makeConfig(overrides: Partial<RankConfig> = {}): RankConfig {
  return {
    id: CFG_OWN,
    project_id: P1,
    domain: 'example.com',
    country_code: 'US',
    location_code: 2840,
    language_code: 'en',
    location_name: null,
    devices: 'both',
    serp_depth: 20,
    schedule_interval: 'weekly',
    schedule_id: 'ffffffff-ffff-4fff-8fff-fffffffffff1',
    schedule_timezone: 'UTC',
    cron_expr: '30 6 * * 1',
    is_active: true,
    last_successful_run_at: '2026-11-28T06:30:00Z',
    next_check_at: '2026-12-07T06:30:00Z',
    last_skip_reason: null,
    created_at: '2026-11-20T10:00:00Z',
    updated_at: '2026-11-20T10:00:00Z',
    ...overrides,
  };
}

function makeSummary(overrides: Partial<RankConfigSummary> = {}): RankConfigSummary {
  return { ...makeConfig(overrides), keyword_count: 10, ...overrides };
}

function makeRun(overrides: Partial<RankRunStatus> = {}): RankRunStatus {
  return {
    id: RUN_1,
    job_id: JOB_1,
    trigger: 'scheduled',
    status: 'completed',
    keywords_total: 10,
    keywords_checked: 10,
    keyword_count: 10,
    estimated_cost_usd: 0.066,
    actual_cost_usd: 0.033,
    error_message: null,
    started_at: '2026-11-28T06:30:00Z',
    completed_at: '2026-11-28T06:40:00Z',
    last_successful_run_at: '2026-11-28T06:40:00Z',
    last_run_completed_at: '2026-11-28T06:40:00Z',
    last_run_incomplete: false,
    is_delayed: false,
    maybe_stale: false,
    stale_reason: null,
    ...overrides,
  };
}

function makeRow(overrides: Partial<RankResultRow> = {}): RankResultRow {
  const keyword = overrides.keyword ?? 'seo tool';
  return {
    keyword_id: KW_A,
    keyword,
    match_case: false,
    device: 'desktop',
    position: 4,
    previous_position: 12,
    delta: 8,
    url: 'https://example.com/blog/guide',
    serp_features: ['featured_snippet'],
    checked_at: '2026-11-28T06:35:00Z',
    pinned_at: null,
    search_volume: 1900,
    keyword_difficulty: 41,
    cpc: 3.25,
    google_serp_url: `https://www.google.com/search?q=${encodeURIComponent(keyword)}&hl=en&gl=us&pws=0`,
    ...overrides,
  };
}

function makeResults(overrides: Partial<RankLatestResults> = {}): RankLatestResults {
  return {
    config: makeConfig(),
    compare_period: '7d',
    run: makeRun(),
    rows: [makeRow()],
    ...overrides,
  };
}

function shellRoutes(projects: Project[] = [projectOne]): ApiRoute[] {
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

function configsRoute(projectId: string, configs: RankConfigSummary[]): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `/api/v1/projects/${projectId}/rank/configs`,
    schema: RankConfigsResponseSchema,
    body: { configs },
  });
}

function resultsRoute(
  configId: string,
  body: RankLatestResults,
  compare = '7d',
  once = false,
): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${rankBase(P1, configId)}/results`,
    search: `?compare=${compare}`,
    once,
    schema: RankLatestResultsSchema,
    body,
  });
}

function trendRoute(configId: string, device = 'desktop', sinceDays = 365): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${rankBase(P1, configId)}/trend`,
    search: `?device=${device}&since_days=${sinceDays}`,
    schema: RankTrendSchema,
    body: {
      points: [
        {
          run_id: RUN_1,
          checked_at: '2026-11-21T06:30:00Z',
          keywords_total: 10,
          top3: 2,
          top4to10: 3,
          top11to20: 1,
          not_ranking: 3,
          not_checked: 1,
        },
        {
          run_id: RUN_2,
          checked_at: '2026-11-28T06:30:00Z',
          keywords_total: 10,
          top3: 3,
          top4to10: 3,
          top11to20: 2,
          not_ranking: 2,
          not_checked: 0,
        },
      ],
    },
  });
}

function historyRoute(keywordId: string): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${rankBase(P1, CFG_OWN)}/keywords/${keywordId}/history`,
    search: '?since_days=365',
    schema: RankKeywordHistorySchema,
    body: {
      keyword_id: keywordId,
      points: [
        { device: 'desktop', checked_at: '2026-11-14T06:30:00Z', position: 11, url: 'https://example.com/old' },
        { device: 'desktop', checked_at: '2026-11-21T06:30:00Z', position: 9, url: 'https://example.com/old' },
      ],
    },
  });
}

function buildCountries(): KeywordCountryInfo[] {
  const countries: KeywordCountryInfo[] = [
    {
      code: 2840,
      label: 'United States',
      short_label: 'US',
      iso_country: 'US',
      default_language: 'en',
      provider: 'labs',
      languages: ['en', 'es'],
    },
    {
      code: 2276,
      label: 'Germany',
      short_label: 'DE',
      iso_country: 'DE',
      default_language: 'de',
      provider: 'labs',
      languages: ['de'],
    },
  ];
  let i = 0;
  while (countries.length < 211) {
    const iso = String.fromCharCode(65 + Math.floor(i / 26)) + String.fromCharCode(65 + (i % 26));
    const code = 4000 + i;
    i += 1;
    if (iso === 'US' || iso === 'DE') {
      continue;
    }
    countries.push({
      code,
      label: `Market ${iso}`,
      short_label: iso,
      iso_country: iso,
      default_language: 'en',
      provider: 'google_ads',
      languages: ['en'],
    });
  }
  return countries;
}

describe('Rank Tracking React 19 workbench', () => {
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

  it('adds Rank Tracking nav link and preserves /rank-tracking on project switch', async () => {
    const api = mockApiRoutes([
      ...shellRoutes([projectOne, projectTwo]),
      configsRoute(P1, []),
      configsRoute(P2, []),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    const nav = await screen.findByRole('navigation', { name: /workspace navigation/i });
    await screen.findByRole('heading', { level: 1, name: /rank tracking/i });

    await waitFor(() => {
      expect(within(nav).getByRole('link', { name: /rank tracking/i })).toHaveAttribute(
        'href',
        `/projects/${P1}/rank-tracking`,
      );
    });
    // Existing pages stay additive: the Integrations link is untouched.
    expect(within(nav).getByRole('link', { name: /integrations/i })).toHaveAttribute(
      'href',
      `/projects/${P1}/integrations`,
    );

    await user.selectOptions(screen.getByTestId('project-switcher'), P2);

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${P2}/rank/configs`)).toBe(1);
    });
    expect(within(nav).getByRole('link', { name: /rank tracking/i })).toHaveAttribute(
      'href',
      `/projects/${P2}/rank-tracking`,
    );
    expect(await screen.findByText(/no rank trackers yet/i)).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('lists configs with own domain first and loads 211 countries in the tracker modal', async () => {
    const other = makeSummary({
      id: CFG_OTHER,
      domain: 'example.org',
      devices: 'desktop',
      serp_depth: 10,
      schedule_interval: 'manual',
      schedule_id: null,
      cron_expr: null,
      keyword_count: 3,
    });
    const own = makeSummary({ id: CFG_OWN, location_name: 'Austin,Texas,United States' });
    const api = mockApiRoutes([
      ...shellRoutes(),
      // The server order is deliberately wrong: the UI pins the project domain first.
      configsRoute(P1, [other, own]),
      resultsRoute(CFG_OWN, makeResults()),
      trendRoute(CFG_OWN),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${P1}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: buildCountries() },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${P1}/rank/configs`,
        status: 201,
        schema: RankConfigResponseSchema,
        body: {
          config: makeConfig({
            id: CFG_NEW,
            domain: 'example.net',
            country_code: 'DE',
            location_code: 2276,
          }),
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    const strip = await screen.findByRole('list', { name: /rank trackers/i });
    await waitFor(() => {
      expect(within(strip).getAllByRole('listitem')).toHaveLength(2);
    });
    const [first, second] = within(strip).getAllByRole('listitem');
    expect(first).toHaveTextContent('example.com');
    expect(first).toHaveTextContent('Desktop + Mobile');
    expect(first).toHaveTextContent('Top 20');
    expect(first).toHaveTextContent('Weekly');
    expect(first).toHaveTextContent('10 keywords');
    expect(first).toHaveTextContent('Austin,Texas,United States');
    expect(second).toHaveTextContent('example.org');
    expect(second).toHaveTextContent('Desktop');
    expect(second).toHaveTextContent('Top 10');
    expect(second).toHaveTextContent('Manual');

    await user.click(screen.getByRole('button', { name: /add tracker/i }));
    const dialog = await screen.findByRole('dialog', { name: /add rank tracker/i });

    const countrySelect = within(dialog).getByLabelText(/^country$/i) as HTMLSelectElement;
    await waitFor(() => {
      expect(countrySelect.options).toHaveLength(211);
    });
    expect(api.calls('GET', `/api/v1/projects/${P1}/keywords/countries`)).toBe(1);

    const domainInput = within(dialog).getByLabelText(/^domain$/i);
    await user.clear(domainInput);
    await user.type(domainInput, 'example.net');
    await user.selectOptions(countrySelect, '2276');
    const languageSelect = within(dialog).getByLabelText(/serp language/i);
    await user.selectOptions(languageSelect, 'en');
    expect(languageSelect).toHaveValue('en');
    expect(within(dialog).getByLabelText(/^devices$/i)).toHaveValue('both');
    expect(within(dialog).getByLabelText(/serp depth/i)).toHaveValue('20');
    expect(within(dialog).getByLabelText(/^schedule$/i)).toHaveValue('weekly');

    await user.click(within(dialog).getByRole('button', { name: /create tracker/i }));

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${P1}/rank/configs`)).toBe(1);
    });
    const createReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith(`/projects/${P1}/rank/configs`));
    expect(createReq?.body).toEqual({
      domain: 'example.net',
      country_code: 'DE',
      location_code: 2276,
      language_code: 'en',
      devices: 'both',
      serp_depth: 20,
      schedule_interval: 'weekly',
    });
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /add rank tracker/i })).not.toBeInTheDocument();
    });
    // Create invalidates the configs view.
    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${P1}/rank/configs`)).toBe(2);
    });
    api.assertPositiveCallBudget();
  });

  it('adding keywords never triggers a check and Check Now opens the cost confirmation', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [makeSummary()]),
      resultsRoute(CFG_OWN, makeResults()),
      trendRoute(CFG_OWN),
      okRoute({
        method: 'POST',
        path: `${rankBase(P1, CFG_OWN)}/keywords`,
        schema: RankAddKeywordsResponseSchema,
        body: { added: 2, added_ids: [KW_NEW_1, KW_NEW_2] },
      }),
      okRoute({
        method: 'POST',
        path: `${rankBase(P1, CFG_OWN)}/estimate`,
        schema: RankCostEstimateSchema,
        body: {
          estimated_cost_usd: 0.066,
          estimated_cost_credits: 66,
          keyword_count: 10,
          devices_count: 2,
          total_tasks: 20,
          max_reads: 2,
          monthly_projection_usd: 0.264,
        },
      }),
      okRoute({
        method: 'POST',
        path: `${rankBase(P1, CFG_OWN)}/runs`,
        status: 202,
        schema: RankTriggerRunResponseSchema,
        body: { ok: true, run_id: RUN_ACTIVE, job_id: JOB_1, estimated_cost_usd: 0.066 },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    await user.click(await screen.findByRole('button', { name: /^add keywords$/i }));
    const form = await screen.findByRole('form', { name: /add keywords/i });
    await user.type(within(form).getByLabelText(/keywords \(one per line\)/i), 'seo tool{enter}rank tracker');
    await user.click(within(form).getByRole('button', { name: /add to tracker/i }));

    expect(await screen.findByTestId('rank-add-result')).toHaveTextContent(/added 2 keywords/i);
    const addReq = api.requests().find((r) => r.method === 'POST' && r.url.endsWith('/keywords'));
    expect(addReq?.body).toEqual({ keywords: ['seo tool', 'rank tracker'], match_case: false });
    expect(api.calls('POST', `${rankBase(P1, CFG_OWN)}/runs`)).toBe(0);
    expect(api.calls('POST', `${rankBase(P1, CFG_OWN)}/estimate`)).toBe(0);

    await user.click(screen.getByRole('button', { name: /check now/i }));
    const dialog = await screen.findByRole('dialog', { name: /confirm rank check/i });
    await waitFor(() => {
      expect(api.calls('POST', `${rankBase(P1, CFG_OWN)}/estimate`)).toBe(1);
    });
    expect(await within(dialog).findByTestId('rank-estimate-breakdown')).toHaveTextContent(
      '10 keywords x 2 devices x 2 reads max',
    );
    expect(within(dialog).getByText('$0.0660')).toBeInTheDocument();
    expect(api.calls('POST', `${rankBase(P1, CFG_OWN)}/runs`)).toBe(0);

    await user.click(within(dialog).getByRole('button', { name: /confirm & start check/i }));
    await waitFor(() => {
      expect(api.calls('POST', `${rankBase(P1, CFG_OWN)}/runs`)).toBe(1);
    });
    const runReq = api.requests().find((r) => r.method === 'POST' && r.url.endsWith('/runs'));
    expect(runReq?.body).toEqual({ max_cost_usd: 0.066 });
    // Trigger invalidates the results view (initial load, after add, after trigger).
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(3);
    });
    api.assertPositiveCallBudget();
  });

  it('renders delta badges, google_serp_url links and compare default by cadence', async () => {
    const daily = makeSummary({
      id: CFG_DAILY,
      domain: 'daily.example.com',
      devices: 'desktop',
      schedule_interval: 'daily',
    });
    const monthly = makeSummary({
      id: CFG_MONTHLY,
      domain: 'monthly.example.com',
      devices: 'desktop',
      schedule_interval: 'monthly',
    });
    const rows = [
      makeRow({ keyword_id: KW_A, keyword: 'Nodex', match_case: true, position: 4, previous_position: 12, delta: 8 }),
      makeRow({
        keyword_id: KW_B,
        keyword: 'rank tracker',
        position: 9,
        previous_position: 6,
        delta: -3,
        url: 'javascript:alert(1)',
        google_serp_url: 'javascript:alert(1)',
      }),
    ];
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [makeSummary(), daily, monthly]),
      resultsRoute(CFG_OWN, makeResults({ rows })),
      trendRoute(CFG_OWN),
      resultsRoute(CFG_DAILY, makeResults({ config: daily, compare_period: '1d', rows: [] }), '1d'),
      trendRoute(CFG_DAILY),
      resultsRoute(CFG_MONTHLY, makeResults({ config: monthly, compare_period: '30d', rows: [] }), '30d'),
      trendRoute(CFG_MONTHLY),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    const table = await screen.findByRole('table', { name: /rank tracking results/i });
    const plus = await within(table).findByText('+8');
    expect(plus).toHaveClass('text-emerald-700');
    expect(within(table).getByText('-3')).toHaveClass('text-red-700');

    const rowA = within(table).getByRole('row', { name: /nodex/i });
    expect(within(rowA).getByText('Aa')).toBeInTheDocument();
    const verify = within(rowA).getByRole('link', { name: /verify nodex on google/i });
    expect(verify).toHaveAttribute('href', rows[0]!.google_serp_url);
    expect(verify).toHaveAttribute('target', '_blank');
    expect(verify).toHaveAttribute('rel', 'noopener noreferrer');
    const landing = within(rowA).getByRole('link', { name: /example\.com\/blog\/guide/i });
    expect(landing).toHaveAttribute('target', '_blank');
    expect(landing).toHaveAttribute('rel', 'noopener noreferrer');

    const rowB = within(table).getByRole('row', { name: /rank tracker/i });
    expect(within(rowB).queryByText('Aa')).not.toBeInTheDocument();
    // Unsafe vendor URLs never become links.
    expect(within(rowB).queryByRole('link')).not.toBeInTheDocument();

    const compare = screen.getByRole('group', { name: /compare period/i });
    expect(within(compare).getByRole('button', { name: '7d' })).toHaveAttribute('aria-pressed', 'true');

    const strip = screen.getByRole('list', { name: /rank trackers/i });
    await user.click(within(strip).getByRole('button', { name: /daily\.example\.com/i }));
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_DAILY)}/results`, '?compare=1d')).toBe(1);
    });
    expect(
      within(screen.getByRole('group', { name: /compare period/i })).getByRole('button', { name: '1d' }),
    ).toHaveAttribute('aria-pressed', 'true');

    await user.click(within(strip).getByRole('button', { name: /monthly\.example\.com/i }));
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_MONTHLY)}/results`, '?compare=30d')).toBe(1);
    });
    expect(
      within(screen.getByRole('group', { name: /compare period/i })).getByRole('button', { name: '30d' }),
    ).toHaveAttribute('aria-pressed', 'true');
    api.assertPositiveCallBudget();
  });

  it('shows delayed and stale banners and preserved last_successful_run_at', async () => {
    const delayedCfg = makeSummary({ id: CFG_OTHER, domain: 'example.org', devices: 'desktop' });
    const failedRun = makeRun({
      id: RUN_2,
      status: 'failed',
      keywords_checked: 0,
      error_message: "Our search data provider didn't return results in time.",
      completed_at: '2026-11-29T07:40:00Z',
      last_successful_run_at: '2026-11-28T06:40:00Z',
    });
    const delayedRun = makeRun({
      id: RUN_ACTIVE,
      status: 'running',
      keywords_checked: 0,
      keywords_total: 10,
      completed_at: null,
      is_delayed: true,
      maybe_stale: true,
      stale_reason: 'No keyword was checked 61 minutes after the run started.',
    });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [makeSummary({ devices: 'desktop' }), delayedCfg]),
      resultsRoute(CFG_OWN, makeResults({ run: failedRun })),
      trendRoute(CFG_OWN),
      resultsRoute(CFG_OTHER, makeResults({ config: delayedCfg, run: delayedRun })),
      trendRoute(CFG_OTHER),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    expect(await screen.findByTestId('rank-run-error')).toHaveTextContent(
      "Our search data provider didn't return results in time.",
    );
    expect(screen.getByTestId('rank-last-success')).toHaveTextContent('2026-11-28 06:40 UTC');
    expect(screen.queryByTestId('rank-delayed-banner')).not.toBeInTheDocument();
    expect(screen.queryByTestId('rank-progress-pill')).not.toBeInTheDocument();

    const strip = screen.getByRole('list', { name: /rank trackers/i });
    await user.click(within(strip).getByRole('button', { name: /example\.org/i }));

    expect(await screen.findByTestId('rank-delayed-banner')).toBeInTheDocument();
    expect(screen.getByTestId('rank-stale-banner')).toHaveTextContent(
      'No keyword was checked 61 minutes after the run started.',
    );
    expect(screen.getByTestId('rank-progress-pill')).toHaveTextContent('0 / 10');
    expect(screen.queryByTestId('rank-run-error')).not.toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('filters, pins and removes keywords', async () => {
    const desktopCfg = makeSummary({ devices: 'desktop' });
    const rows = [
      makeRow({ keyword_id: KW_A, keyword: 'seo tool', position: 2, previous_position: 3, delta: 1, pinned_at: '2026-11-25T10:00:00Z' }),
      makeRow({ keyword_id: KW_B, keyword: 'rank tracker', position: 8, previous_position: 8, delta: 0 }),
      makeRow({ keyword_id: KW_C, keyword: 'keyword research', position: null, previous_position: 15, delta: null, url: null }),
      makeRow({ keyword_id: KW_D, keyword: 'serp api', position: 1, previous_position: null, delta: null }),
    ];
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [desktopCfg]),
      resultsRoute(CFG_OWN, makeResults({ config: desktopCfg, rows })),
      trendRoute(CFG_OWN),
      okRoute({
        method: 'PATCH',
        path: `${rankBase(P1, CFG_OWN)}/keywords/pin`,
        schema: RankPinKeywordsResponseSchema,
        body: { updated: 1 },
      }),
      okRoute({
        method: 'DELETE',
        path: `${rankBase(P1, CFG_OWN)}/keywords`,
        schema: RankRemoveKeywordsResponseSchema,
        body: { removed: 1, removed_ids: [KW_C] },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    const table = await screen.findByRole('table', { name: /rank tracking results/i });
    await within(table).findByText('seo tool');
    const visibleKeywords = () =>
      within(table)
        .getAllByTestId('rank-row-keyword')
        .map((el) => el.textContent);
    expect(visibleKeywords()).toEqual(['seo tool', 'rank tracker', 'keyword research', 'serp api']);
    expect(within(table).getByText('Lost')).toBeInTheDocument();
    expect(within(table).getByText('New')).toBeInTheDocument();

    const search = screen.getByLabelText(/search keywords/i);
    await user.type(search, 'rank');
    expect(visibleKeywords()).toEqual(['rank tracker']);
    await user.clear(search);

    await user.selectOptions(screen.getByLabelText(/^position$/i), 'top3');
    expect(visibleKeywords()).toEqual(['seo tool', 'serp api']);
    await user.selectOptions(screen.getByLabelText(/^position$/i), 'all');

    await user.selectOptions(screen.getByLabelText(/^change$/i), 'lost');
    expect(visibleKeywords()).toEqual(['keyword research']);
    await user.selectOptions(screen.getByLabelText(/^change$/i), 'all');

    await user.click(screen.getByLabelText(/pinned only/i));
    expect(visibleKeywords()).toEqual(['seo tool']);
    await user.click(screen.getByLabelText(/pinned only/i));

    await user.click(within(table).getByRole('button', { name: 'Pin rank tracker' }));
    await waitFor(() => {
      expect(api.calls('PATCH', `${rankBase(P1, CFG_OWN)}/keywords/pin`)).toBe(1);
    });
    const pinReq = api.requests().find((r) => r.method === 'PATCH');
    expect(pinReq?.body).toEqual({ keyword_ids: [KW_B], pinned: true });
    // Pin invalidates the results and configs views.
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(2);
      expect(api.calls('GET', `/api/v1/projects/${P1}/rank/configs`)).toBe(2);
    });

    await user.click(within(table).getByRole('checkbox', { name: 'Select keyword research' }));
    await user.click(screen.getByRole('button', { name: /remove selected/i }));
    expect(api.calls('DELETE', `${rankBase(P1, CFG_OWN)}/keywords`)).toBe(0);
    await user.click(screen.getByRole('button', { name: /confirm remove/i }));
    await waitFor(() => {
      expect(api.calls('DELETE', `${rankBase(P1, CFG_OWN)}/keywords`)).toBe(1);
    });
    const removeReq = api.requests().find((r) => r.method === 'DELETE');
    expect(removeReq?.body).toEqual({ keyword_ids: [KW_C] });
    api.assertPositiveCallBudget();
  });

  it('exports formula-safe rank CSV', async () => {
    const csv = toRankCsv([
      makeRow({
        keyword: '=HYPERLINK("x")',
        url: '@evil',
        serp_features: ['featured_snippet', 'people_also_ask'],
      }),
      makeRow({ keyword_id: KW_B, keyword: 'rank tracker', position: null, delta: null, previous_position: null, url: null }),
    ]);
    const lines = csv.split('\r\n');
    expect(lines[0]).toBe(
      'Keyword,Device,Position,Previous Position,Delta,Landing URL,SERP Features,Search Volume,KD,CPC,Checked At,Google SERP URL',
    );
    expect(lines[1]!.startsWith(`"'=HYPERLINK(""x"")",desktop,4,12,8,'@evil,featured_snippet; people_also_ask,1900,41,3.25,`)).toBe(true);
    expect(lines[2]!.startsWith('rank tracker,desktop,,,,,')).toBe(true);
    expect(csv.endsWith('\r\n')).toBe(true);

    let blobText = '';
    const createObjectURL = vi.fn((blob: Blob) => {
      void blob.text().then((text) => {
        blobText = text;
      });
      return 'blob:rank-csv';
    });
    const originalCreate = (URL as { createObjectURL?: unknown }).createObjectURL;
    const originalRevoke = (URL as { revokeObjectURL?: unknown }).revokeObjectURL;
    Object.defineProperty(URL, 'createObjectURL', { value: createObjectURL, configurable: true, writable: true });
    Object.defineProperty(URL, 'revokeObjectURL', { value: vi.fn(), configurable: true, writable: true });
    const anchorClick = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});

    try {
      const desktopCfg = makeSummary({ devices: 'desktop' });
      const api = mockApiRoutes([
        ...shellRoutes(),
        configsRoute(P1, [desktopCfg]),
        resultsRoute(
          CFG_OWN,
          makeResults({ config: desktopCfg, rows: [makeRow({ keyword: '=HYPERLINK("x")' })] }),
        ),
        trendRoute(CFG_OWN),
      ]);

      const user = userEvent.setup();
      render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

      const table = await screen.findByRole('table', { name: /rank tracking results/i });
      await within(table).findByText('=HYPERLINK("x")');
      await user.click(screen.getByRole('button', { name: /export csv/i }));

      await waitFor(() => {
        expect(createObjectURL).toHaveBeenCalledTimes(1);
        expect(anchorClick).toHaveBeenCalledTimes(1);
      });
      await waitFor(() => {
        expect(blobText).toContain(`"'=HYPERLINK(""x"")"`);
      });
      api.assertPositiveCallBudget();
    } finally {
      Object.defineProperty(URL, 'createObjectURL', { value: originalCreate, configurable: true, writable: true });
      Object.defineProperty(URL, 'revokeObjectURL', { value: originalRevoke, configurable: true, writable: true });
    }
  });

  it('history matrix distinguishes not ranked from Not checked', async () => {
    const desktopCfg = makeSummary({ devices: 'desktop' });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [desktopCfg]),
      resultsRoute(CFG_OWN, makeResults({ config: desktopCfg })),
      trendRoute(CFG_OWN),
      okRoute({
        method: 'GET',
        path: `${rankBase(P1, CFG_OWN)}/matrix`,
        search: '?device=desktop&run_limit=12',
        schema: RankMatrixSchema,
        body: {
          device: 'desktop',
          runs: [
            { run_id: RUN_1, checked_at: '2026-11-21T06:30:00Z' },
            { run_id: RUN_2, checked_at: '2026-11-28T06:30:00Z' },
          ],
          keywords: [
            { keyword_id: KW_A, keyword: 'seo tool', removed: false },
            { keyword_id: KW_B, keyword: 'rank tracker', removed: false },
          ],
          cells: [
            { run_id: RUN_1, checked_at: '2026-11-21T06:30:00Z', keyword_id: KW_A, position: 4, checked: true },
            { run_id: RUN_2, checked_at: '2026-11-28T06:30:00Z', keyword_id: KW_A, position: null, checked: true },
            { run_id: RUN_1, checked_at: '2026-11-21T06:30:00Z', keyword_id: KW_B, position: null, checked: false },
            { run_id: RUN_2, checked_at: '2026-11-28T06:30:00Z', keyword_id: KW_B, position: 7, checked: true },
          ],
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    await screen.findByRole('table', { name: /rank tracking results/i });
    await user.click(
      within(screen.getByRole('group', { name: /results view/i })).getByRole('button', { name: 'History' }),
    );

    const matrix = await screen.findByRole('table', { name: /position history matrix/i });
    const rowA = await within(matrix).findByRole('row', { name: /seo tool/i });
    const cellsA = within(rowA).getAllByRole('cell');
    expect(cellsA.map((c) => c.textContent)).toEqual(['4', '—']);
    expect(cellsA[1]).toHaveAttribute('title', 'Not ranked');

    const rowB = within(matrix).getByRole('row', { name: /rank tracker/i });
    const cellsB = within(rowB).getAllByRole('cell');
    expect(cellsB.map((c) => c.textContent)).toEqual(['Not checked', '7']);
    expect(cellsB[0]).toHaveClass('bg-slate-100');
    expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/matrix`, '?device=desktop&run_limit=12')).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('patches the cache from rank.progress via useJobEventStream', async () => {
    const running = (checked: number) =>
      makeRun({
        id: RUN_ACTIVE,
        status: 'running',
        trigger: 'manual',
        keywords_total: 50,
        keywords_checked: checked,
        completed_at: null,
      });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [makeSummary()]),
      resultsRoute(CFG_OWN, makeResults({ run: running(10) }), '7d', true),
      resultsRoute(CFG_OWN, makeResults({ run: running(42) }), '7d', true),
      resultsRoute(CFG_OWN, makeResults({ run: running(42) }), '7d', true),
      resultsRoute(CFG_OWN, makeResults({ run: makeRun({ id: RUN_ACTIVE, keywords_total: 50, keywords_checked: 50 }) })),
      trendRoute(CFG_OWN),
    ]);

    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    const pill = await screen.findByTestId('rank-progress-pill');
    expect(pill).toHaveTextContent('Running');
    expect(pill).toHaveTextContent('10 / 50');
    expect(MockEventSource.instances).toHaveLength(1);

    const event: RankProgressEvent = {
      project_id: P1,
      config_id: CFG_OWN,
      run_id: RUN_ACTIVE,
      job_id: JOB_1,
      phase: 'r1_poll',
      keywords_checked: 42,
      keywords_total: 50,
      pending_tasks: 8,
      stragglers_carried: 0,
      poll_round: 3,
      next_poll_at: '2026-11-24T11:04:00Z',
    };
    act(() => {
      MockEventSource.instances[0]!.emitOpen();
      MockEventSource.instances[0]!.emitNamedEvent('rank.progress', event);
    });

    await waitFor(() => {
      expect(screen.getByTestId('rank-progress-pill')).toHaveTextContent('Polling round 3');
    });
    expect(screen.getByTestId('rank-progress-pill')).toHaveTextContent('42 / 50');
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(2);
    });

    // An unknown future phase falls back to a generic label and never crashes.
    act(() => {
      MockEventSource.instances[0]!.emitNamedEvent('rank.progress', { ...event, phase: 'r9_future' });
    });
    await waitFor(() => {
      expect(screen.getByTestId('rank-progress-pill')).toHaveTextContent('Checking rankings');
    });
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(3);
    });

    act(() => {
      MockEventSource.instances[0]!.emitNamedEvent('rank.progress', {
        ...event,
        phase: 'completed',
        keywords_checked: 50,
        pending_tasks: 0,
      });
    });
    await waitFor(() => {
      expect(screen.queryByTestId('rank-progress-pill')).not.toBeInTheDocument();
    });
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(4);
      // A terminal phase also refreshes the configs strip (last_successful_run_at).
      expect(api.calls('GET', `/api/v1/projects/${P1}/rank/configs`)).toBe(2);
    });
    api.assertPositiveCallBudget(4);
  });

  it('drops stale live progress when the server run finished without a terminal frame', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [makeSummary()]),
      resultsRoute(
        CFG_OWN,
        makeResults({
          run: makeRun({ id: RUN_ACTIVE, status: 'running', keywords_total: 50, keywords_checked: 10, completed_at: null }),
        }),
        '7d',
        true,
      ),
      // The refetch after r1_poll already reports the run finished; no terminal frame ever arrives.
      resultsRoute(CFG_OWN, makeResults({ run: makeRun({ id: RUN_ACTIVE, keywords_total: 50, keywords_checked: 50 }) })),
      trendRoute(CFG_OWN),
    ]);

    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    expect(await screen.findByTestId('rank-progress-pill')).toHaveTextContent('10 / 50');
    expect(screen.getByRole('button', { name: /check now/i })).toBeDisabled();

    act(() => {
      MockEventSource.instances[0]!.emitOpen();
      MockEventSource.instances[0]!.emitNamedEvent('rank.progress', {
        project_id: P1,
        config_id: CFG_OWN,
        run_id: RUN_ACTIVE,
        job_id: JOB_1,
        phase: 'r1_poll',
        keywords_checked: 42,
        keywords_total: 50,
        pending_tasks: 8,
        stragglers_carried: 0,
        poll_round: 3,
        next_poll_at: null,
      } satisfies RankProgressEvent);
    });

    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(2);
    });
    await waitFor(() => {
      expect(screen.queryByTestId('rank-progress-pill')).not.toBeInTheDocument();
    });
    expect(screen.getByRole('button', { name: /check now/i })).toBeEnabled();
    api.assertPositiveCallBudget();
  });

  it('opens keyword history from a history matrix row header', async () => {
    const desktopCfg = makeSummary({ devices: 'desktop' });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [desktopCfg]),
      resultsRoute(CFG_OWN, makeResults({ config: desktopCfg })),
      trendRoute(CFG_OWN),
      okRoute({
        method: 'GET',
        path: `${rankBase(P1, CFG_OWN)}/matrix`,
        search: '?device=desktop&run_limit=12',
        schema: RankMatrixSchema,
        // The unfiltered REST matrix lists tracked keywords only (Spec 3.4 item 4).
        body: {
          device: 'desktop',
          runs: [{ run_id: RUN_1, checked_at: '2026-11-21T06:30:00Z' }],
          keywords: [{ keyword_id: KW_A, keyword: 'seo tool', removed: false }],
          cells: [
            { run_id: RUN_1, checked_at: '2026-11-21T06:30:00Z', keyword_id: KW_A, position: 4, checked: true },
          ],
        },
      }),
      historyRoute(KW_A),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    await screen.findByRole('table', { name: /rank tracking results/i });
    await user.click(
      within(screen.getByRole('group', { name: /results view/i })).getByRole('button', { name: 'History' }),
    );
    const matrix = await screen.findByRole('table', { name: /position history matrix/i });
    const row = await within(matrix).findByRole('row', { name: /seo tool/i });
    await user.click(within(row).getByRole('button', { name: /history for seo tool/i }));

    const drawer = await screen.findByRole('dialog', { name: /position history: seo tool/i });
    const historyTable = await within(drawer).findByRole('table', { name: /keyword position history/i });
    expect(within(historyTable).getByText('2026-11-14 06:30 UTC')).toBeInTheDocument();
    expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/keywords/${KW_A}/history`, '?since_days=365')).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('opens keyword history from a direct link for a removed keyword', async () => {
    const desktopCfg = makeSummary({ devices: 'desktop' });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [desktopCfg]),
      // Neither the results rows nor any other view knows KW_REMOVED: it was removed from the tracker.
      resultsRoute(CFG_OWN, makeResults({ config: desktopCfg, rows: [makeRow({ keyword_id: KW_A })] })),
      trendRoute(CFG_OWN),
      historyRoute(KW_REMOVED),
    ]);

    render(<App initialEntries={[`/projects/${P1}/rank-tracking?keyword=${KW_REMOVED}`]} />);

    const drawer = await screen.findByRole('dialog', { name: /^keyword history$/i });
    const historyTable = await within(drawer).findByRole('table', { name: /keyword position history/i });
    expect(within(historyTable).getByText('2026-11-14 06:30 UTC')).toBeInTheDocument();
    expect(within(historyTable).getByText('11')).toBeInTheDocument();
    expect(within(historyTable).getByText('2026-11-21 06:30 UTC')).toBeInTheDocument();
    expect(
      api.calls('GET', `${rankBase(P1, CFG_OWN)}/keywords/${KW_REMOVED}/history`, '?since_days=365'),
    ).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('shows the not-found copy when a direct keyword link returns 404', async () => {
    const desktopCfg = makeSummary({ devices: 'desktop' });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [desktopCfg]),
      resultsRoute(CFG_OWN, makeResults({ config: desktopCfg })),
      trendRoute(CFG_OWN),
      errorRoute({
        method: 'GET',
        path: `${rankBase(P1, CFG_OWN)}/keywords/${KW_REMOVED}/history`,
        status: 404,
        error: { error: 'not found: raw backend detail', code: 'NOT_FOUND' },
      }),
    ]);

    render(<App initialEntries={[`/projects/${P1}/rank-tracking?keyword=${KW_REMOVED}`]} />);

    const drawer = await screen.findByRole('dialog', { name: /^keyword history$/i });
    expect(await within(drawer).findByRole('alert')).toHaveTextContent(
      'This tracker or keyword no longer exists.',
    );
    expect(drawer).not.toHaveTextContent(/raw backend detail/i);
    api.assertPositiveCallBudget();
  });

  it('writes the keyword param when the history drawer opens from a row and clears it on close', async () => {
    const desktopCfg = makeSummary({ devices: 'desktop' });
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [desktopCfg]),
      resultsRoute(CFG_OWN, makeResults({ config: desktopCfg })),
      trendRoute(CFG_OWN),
      historyRoute(KW_A),
    ]);

    // The browser router reads and writes window.location, so the URL itself is observable.
    window.history.replaceState(null, '', `/projects/${P1}/rank-tracking?compare_note=keep`);
    const user = userEvent.setup();
    render(<App />);

    const table = await screen.findByRole('table', { name: /rank tracking results/i });
    await user.click(await within(table).findByRole('button', { name: 'seo tool' }));

    const drawer = await screen.findByRole('dialog', { name: /position history: seo tool/i });
    await waitFor(() => {
      expect(new URLSearchParams(window.location.search).get('keyword')).toBe(KW_A);
    });
    expect(new URLSearchParams(window.location.search).get('compare_note')).toBe('keep');
    expect(window.location.pathname).toBe(`/projects/${P1}/rank-tracking`);

    await user.click(within(drawer).getByRole('button', { name: /close/i }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /position history/i })).not.toBeInTheDocument();
    });
    expect(new URLSearchParams(window.location.search).has('keyword')).toBe(false);
    expect(new URLSearchParams(window.location.search).get('compare_note')).toBe('keep');
    api.assertPositiveCallBudget();
  });

  it('labels every published rank.progress phase and falls back for unknown phases', () => {
    const base = { poll_round: 2 };
    expect(rankPhaseLabel({ ...base, phase: 'prepare' })).toBe('Posting');
    expect(rankPhaseLabel({ ...base, phase: 'r1_post' })).toBe('Submitting');
    expect(rankPhaseLabel({ ...base, phase: 'r1_poll' })).toBe('Polling round 2');
    expect(rankPhaseLabel({ ...base, phase: 'r2_retry' })).toBe('Retrying SuspectMiss');
    expect(rankPhaseLabel({ ...base, phase: 'goto_unwrap' })).toBe('Unwrapping /goto');
    expect(rankPhaseLabel({ ...base, phase: 'completed' })).toBe('Completed');
    expect(rankPhaseLabel({ ...base, phase: 'partial' })).toBe('Partial');
    expect(rankPhaseLabel({ ...base, phase: 'failed' })).toBe('Failed');
    expect(rankPhaseLabel({ ...base, phase: 'cancelled' })).toBe('Cancelled');
    expect(rankPhaseLabel({ ...base, phase: 'something_else' })).toBe('Checking rankings');
    // The next-poll countdown rounds up and disappears once next_poll_at has passed.
    const now = Date.parse('2026-12-02T10:00:00Z');
    expect(minutesUntil('2026-12-02T10:04:10Z', now)).toBe(5);
    expect(minutesUntil('2026-12-02T09:59:00Z', now)).toBeNull();
    expect(minutesUntil(null, now)).toBeNull();

    // Live progress only wins while the server's latest run is the same active run (or unknown).
    const live = {
      project_id: P1,
      config_id: CFG_OWN,
      run_id: RUN_ACTIVE,
      job_id: JOB_1,
      phase: 'r1_poll',
      keywords_checked: 1,
      keywords_total: 2,
      pending_tasks: 1,
      stragglers_carried: 0,
      poll_round: 1,
      next_poll_at: null,
    } satisfies RankProgressEvent;
    const activeRun = makeRun({ id: RUN_ACTIVE, status: 'running', completed_at: null });
    expect(reconcileLiveProgress(live, null)).toEqual({ live, stale: false });
    expect(reconcileLiveProgress(live, activeRun)).toEqual({ live, stale: false });
    expect(reconcileLiveProgress(live, makeRun({ id: RUN_ACTIVE, status: 'completed' }))).toEqual({
      live: null,
      stale: true,
    });
    // A newer active run proves the entry is from an older run.
    expect(reconcileLiveProgress(live, makeRun({ id: RUN_2, status: 'running', completed_at: null }))).toEqual({
      live: null,
      stale: true,
    });
    // A different finished run is ignored but kept: the frame may belong to a run the results have not caught up with.
    expect(reconcileLiveProgress(live, makeRun({ id: RUN_2, status: 'failed' }))).toEqual({
      live: null,
      stale: false,
    });
    expect(reconcileLiveProgress(null, activeRun)).toEqual({ live: null, stale: false });
  });

  it('shows already running on a 409 trigger and keys error copy off the code', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      configsRoute(P1, [makeSummary()]),
      resultsRoute(CFG_OWN, makeResults()),
      trendRoute(CFG_OWN),
      okRoute({
        method: 'POST',
        path: `${rankBase(P1, CFG_OWN)}/estimate`,
        schema: RankCostEstimateSchema,
        body: {
          estimated_cost_usd: 0.066,
          estimated_cost_credits: 66,
          keyword_count: 10,
          devices_count: 2,
          total_tasks: 20,
          max_reads: 2,
        },
      }),
      errorRoute({
        method: 'POST',
        path: `${rankBase(P1, CFG_OWN)}/runs`,
        status: 409,
        error: { error: `conflict: rank check run ${RUN_ACTIVE} is already active for this tracker`, code: 'CONFLICT' },
      }),
      errorRoute({
        method: 'POST',
        path: `${rankBase(P1, CFG_OWN)}/refresh-metrics`,
        status: 503,
        error: { error: 'vendor said [REDACTED] raw upstream detail', code: 'UPSTREAM_UNAVAILABLE' },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/rank-tracking`]} />);

    await user.click(await screen.findByRole('button', { name: /check now/i }));
    const dialog = await screen.findByRole('dialog', { name: /confirm rank check/i });
    await within(dialog).findByText('$0.0660');
    await user.click(within(dialog).getByRole('button', { name: /confirm & start check/i }));

    const notice = await screen.findByTestId('rank-action-notice');
    expect(notice).toHaveTextContent(/a rank check is already running for this tracker/i);
    expect(notice).not.toHaveTextContent(RUN_ACTIVE);
    await waitFor(() => {
      expect(api.calls('GET', `${rankBase(P1, CFG_OWN)}/results`, '?compare=7d')).toBe(2);
    });

    await user.click(screen.getByRole('button', { name: /refresh metrics/i }));
    await waitFor(() => {
      expect(screen.getByTestId('rank-action-notice')).toHaveTextContent(
        /the search data provider is unavailable/i,
      );
    });
    expect(screen.getByTestId('rank-action-notice')).not.toHaveTextContent(/raw upstream detail/i);
    api.assertPositiveCallBudget();
  });
});
