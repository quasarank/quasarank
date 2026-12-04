import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { KeywordsPage } from '../features/keywords/KeywordsPage';
import { deterministicTagColor, javaHash31 } from '../features/keywords/keywordsUtils';
import {
  BudgetSummaryResponseSchema,
  DeletedResponseSchema,
  EstimateOnlyResponseSchema,
  HealthResponseSchema,
  ImportSavedKeywordsResponseSchema,
  JobsListResponseSchema,
  KeywordCountriesResponseSchema,
  KeywordLocationsResponseSchema,
  KeywordResearchResponseSchema,
  KeywordSuggestionsResponseSchema,
  ProjectsListResponseSchema,
  RefreshSavedMetricsResponseSchema,
  RemoveSavedKeywordsResponseSchema,
  SaveKeywordsResponseSchema,
  SavedKeywordTagResponseSchema,
  SavedKeywordsPageSchema,
  SerpCheckCompletedResponseSchema,
  SerpCheckProcessingResponseSchema,
  SessionResponseSchema,
  type KeywordCountryInfo,
  type Project,
} from '../lib/api';
import { safeExternalHref } from '../lib/url';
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

  addEventListener(): void {
    // No-op in unit tests.
  }

  removeEventListener(): void {
    // No-op in unit tests.
  }
}

const acmeProject: Project = {
  id: '22222222-2222-4222-8222-222222222222',
  name: 'Acme',
  brand_name: 'Acme Inc',
  domain: 'acme.com',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:05:00Z',
  updated_at: '2026-11-24T10:05:00Z',
};

const betaProject: Project = {
  id: '33333333-3333-4333-8333-333333333333',
  name: 'Beta',
  brand_name: 'Beta GmbH',
  domain: 'beta.example',
  default_country: 'DE',
  location_code: 2276,
  default_language: 'de',
  archived_at: null,
  created_at: '2026-11-25T10:05:00Z',
  updated_at: '2026-11-25T10:05:00Z',
};

const sampleCountries: KeywordCountryInfo[] = [
  {
    code: 2840,
    label: 'United States',
    short_label: 'US',
    iso_country: 'us',
    default_language: 'en',
    provider: 'labs',
    languages: ['en', 'es'],
  },
  {
    code: 2352,
    label: 'Iceland',
    short_label: 'IS',
    iso_country: 'is',
    default_language: 'is',
    provider: 'google_ads',
    languages: ['is'],
  },
  {
    code: 2276,
    label: 'Germany',
    short_label: 'DE',
    iso_country: 'de',
    default_language: 'de',
    provider: 'labs',
    languages: ['de'],
  },
];

function shellRoutes(projectsList: Project[] = [acmeProject]): ApiRoute[] {
  return [
    okRoute({
      method: 'GET',
      path: '/api/v1/session',
      schema: SessionResponseSchema,
      body: { authenticated: true },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/health',
      schema: HealthResponseSchema,
      body: {
        status: 'ok',
        service: 'quasarank',
        version: '0.2.0',
        db: 'ok',
        slots: {
          'audit.page_analyzer_ext': 'stub',
          'search.opportunity_scorer': 'local',
          'ai_visibility.evaluator': 'local',
          'content.semantic_processor': 'stub',
          'data.serp_enrichment': 'local',
          'data.js_renderer': 'stub',
        },
      },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/projects',
      schema: ProjectsListResponseSchema,
      body: { projects: projectsList },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/jobs',
      schema: JobsListResponseSchema,
      body: { jobs: [], total: 0 },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/budget/summary',
      schema: BudgetSummaryResponseSchema,
      body: {
        utc_day: '2026-11-30',
        single_call_usd_limit: 2.0,
        daily_usd_limit: 10.0,
        today_spend_usd: 0.25,
        today_settled_usd: 0.25,
        today_reserved_usd: 0,
        remaining_daily_usd: 9.75,
        rolling_30d_spend_usd: 1.5,
        today_paid_call_count: 1,
        today_free_call_count: 2,
        providers: {
          dataforseo: { configured: true, mode: 'direct' },
          openrouter: {
            configured: true,
            base_url: 'https://openrouter.ai/api/v1',
            model: 'openai/gpt-5-mini',
          },
        },
        by_provider_30d: [],
        total_entries: 0,
        recent_entries: [],
      },
    }),
  ];
}

describe('Keywords & SERP Workbench (/projects/:projectId/keywords)', () => {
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

  it('mounts with zero paid POST calls (GET suggestions and GET countries only)', async () => {
    expect(KeywordsPage).toBeDefined();
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: {
          suggestions: [
            { keyword: 'b2b crm', reason: 'from_your_site' },
            { keyword: 'workflow automation', reason: 'close_to_top_three' },
          ],
          can_generate: true,
          search_console_connected: false,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
    ]);

    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    expect(await screen.findByRole('heading', { name: /keywords/i })).toBeInTheDocument();
    expect(await screen.findByRole('button', { name: /b2b crm/i })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /generate suggestions/i })).toBeInTheDocument();

    const paidPosts = api.requests().filter((req) => req.method === 'POST');
    expect(paidPosts).toHaveLength(0);
    expect(api.calls('GET', `/api/v1/projects/${acmeProject.id}/keywords/suggestions`)).toBe(1);
    expect(api.calls('GET', `/api/v1/projects/${acmeProject.id}/keywords/countries`)).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('enforces 211-country Labs vs Google Ads controls, Clickstream warning, localized Volume (<Area>) without national fallback, and omits metrics when saving localized rows', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: {
          suggestions: [{ keyword: 'b2b crm', reason: 'from_your_site' }],
          can_generate: false,
          search_console_connected: false,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/locations`,
        search: '?location_code=2840&q=Austin',
        schema: KeywordLocationsResponseSchema,
        body: {
          locations: [
            {
              location_code: 1026339,
              location_name: 'Austin,Texas,United States',
              location_type: 'City',
              display_label: 'Austin, Texas, United States',
            },
          ],
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        once: true,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            operation: 'keywords.research',
            provider: 'dataforseo',
            endpoint: '/v3/keywords_data/google_ads/search_volume/live',
            estimated_usd: 0.145,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: KeywordResearchResponseSchema,
        body: {
          rows: [
            {
              keyword: 'b2b crm software',
              search_volume: 320,
              cpc: 14.5,
              competition: 0.78,
              keyword_difficulty: 62,
              intent: 'commercial',
              trend: [
                { year: 2026, month: 1, search_volume: 260 },
                { year: 2026, month: 2, search_volume: 290 },
                { year: 2026, month: 3, search_volume: 320 },
              ],
            },
            {
              keyword: 'b2b crm \uD83D\uDE80 guide',
              search_volume: null,
              cpc: null,
              competition: null,
              keyword_difficulty: 34,
              intent: 'informational',
              trend: [],
            },
          ],
          source: 'blended',
          used_fallback: false,
          provider: 'labs',
          localized: true,
          location_name: 'Austin,Texas,United States',
          cache_hit: false,
          estimated_cost_usd: 0.145,
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        status: 201,
        schema: SaveKeywordsResponseSchema,
        body: { saved_keyword_ids: ['aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'] },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    const countrySelect = await screen.findByLabelText(/^country$/i);
    await waitFor(() => {
      expect(countrySelect).toHaveValue('2840');
    });
    expect(screen.getByTestId('country-provider-pill')).toHaveTextContent(/^Labs$/);

    const modeSelect = screen.getByLabelText(/research mode/i);
    const clickstreamCheckbox = screen.getByLabelText(/clickstream/i);
    expect(modeSelect).toBeEnabled();
    expect(clickstreamCheckbox).toBeEnabled();

    // Switch to Google Ads-only country (Iceland 2352): Mode & Clickstream disabled + pill updates
    await user.selectOptions(countrySelect, '2352');
    expect(screen.getByTestId('country-provider-pill')).toHaveTextContent(
      /Google Ads · No KD\/Intent/i,
    );
    expect(modeSelect).toBeDisabled();
    expect(clickstreamCheckbox).toBeDisabled();

    // Switch back to US (2840) and toggle Clickstream (2x cost) to verify warning
    await user.selectOptions(countrySelect, '2840');
    expect(clickstreamCheckbox).toBeEnabled();
    await user.click(clickstreamCheckbox);
    expect(clickstreamCheckbox).toBeChecked();
    expect(screen.getByTestId('clickstream-cost-warning')).toHaveTextContent(/2x/i);

    // Search and pick local city/county location: Clickstream becomes disabled & unchecked
    const localInput = screen.getByLabelText(/local city or county/i);
    await user.type(localInput, 'Austin');
    const locationOption = await screen.findByRole('button', {
      name: /Austin, Texas, United States/i,
    });
    await user.click(locationOption);

    expect(clickstreamCheckbox).toBeDisabled();
    expect(clickstreamCheckbox).not.toBeChecked();

    // Type seed keyword, wait for live estimate_only pill, then run research
    const seedInput = screen.getByLabelText(/seed keyword/i);
    await user.type(seedInput, 'b2b crm');

    expect(await screen.findByTestId('research-estimate-pill')).toHaveTextContent(/\$0\.145/);

    await user.click(screen.getByRole('button', { name: /research keywords/i }));

    // Localized column header shows Volume (Austin, Texas, United States) and null renders em-dash
    expect(
      await screen.findByText(/Volume \(Austin, Texas, United States\)/i),
    ).toBeInTheDocument();
    const table = screen.getByRole('table');
    expect(within(table).getByText('b2b crm software')).toBeInTheDocument();
    expect(within(table).getByText('320')).toBeInTheDocument();
    expect(within(table).getByRole('img', { name: /12-month volume trend/i })).toBeInTheDocument();

    const missingRow = within(table)
      .getByText(/b2b crm .* guide/i)
      .closest('tr');
    expect(missingRow).not.toBeNull();
    expect(within(missingRow!).getAllByText('\u2014').length).toBeGreaterThanOrEqual(3);

    // Review Focus #2: Save Selected MUST omit metrics when localized === true
    const selectRowCheckbox = within(table).getByLabelText(/select b2b crm software/i);
    await user.click(selectRowCheckbox);
    await user.click(screen.getByRole('button', { name: /save selected/i }));

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/saved-keywords`)).toBe(1);
    });
    const saveReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords'));
    expect(saveReq).toBeDefined();
    expect(saveReq?.body).toEqual({
      keywords: ['b2b crm software'],
      location_code: 2840,
      language_code: 'en',
    });
    expect(saveReq?.body).not.toHaveProperty('metrics');
    api.assertPositiveCallBudget();
  });

  it('opens SERP slide-over drawer, handles 202 SERP_PROCESSING with Retry Free, renders 3/3 consensus badges, and estimates Load Top 100', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: {
          suggestions: [],
          can_generate: false,
          search_console_connected: false,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: KeywordResearchResponseSchema,
        body: {
          rows: [
            {
              keyword: 'enterprise workflow crm',
              search_volume: 1200,
              cpc: 9.25,
              competition: 0.65,
              keyword_difficulty: 48,
              intent: 'commercial',
              trend: [{ year: 2026, month: 1, search_volume: 1200 }],
            },
          ],
          source: 'blended',
          used_fallback: false,
          provider: 'labs',
          localized: false,
          cache_hit: true,
          estimated_cost_usd: 0,
        },
      }),
      // First SERP check returns 202 SERP_PROCESSING
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        status: 202,
        schema: SerpCheckProcessingResponseSchema,
        body: {
          status: 'processing',
          code: 'SERP_PROCESSING',
          message: 'Retry with identical parameters to collect at zero cost.',
        },
      }),
      // Second SERP check (Retry Free) returns 200 completed with RRF rows
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'enterprise workflow crm',
          depth: 10,
          items: [],
          organic_items: [
            {
              rank: 1,
              best_position: 1,
              seen_in: 3,
              domain: 'acme.com',
              title: 'Acme Enterprise Workflow CRM',
              url: 'https://acme.com/workflow-crm',
              description: 'Workflow automation built for B2B SaaS teams.',
            },
            {
              rank: 2,
              best_position: 3,
              seen_in: 2,
              domain: 'rival.io',
              title: 'Rival CRM Suite',
              url: 'https://rival.io/crm',
              description: 'CRM platform overview.',
            },
          ],
          cache_hit: false,
        },
      }),
      // Third SERP call: Load Top 100 pre-flight estimate
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            operation: 'serp.reads.task_post',
            provider: 'dataforseo',
            endpoint: '/v3/serp/google/organic/task_post',
            estimated_usd: 0.0279,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    const seedInput = await screen.findByLabelText(/seed keyword/i);
    await user.type(seedInput, 'enterprise workflow crm');
    await user.click(screen.getByRole('button', { name: /research keywords/i }));

    const serpButton = await screen.findByRole('button', {
      name: /inspect serp for enterprise workflow crm/i,
    });
    await user.click(serpButton);

    // 202 SERP_PROCESSING banner with Retry Free button
    const drawer = await screen.findByRole('dialog', { name: /serp analysis/i });
    expect(
      await within(drawer).findByText(/retry with identical parameters to collect at zero cost/i),
    ).toBeInTheDocument();

    const retryBtn = within(drawer).getByRole('button', { name: /retry free/i });
    await user.click(retryBtn);

    // Renders RRF organic rows with 3/3 consensus badges
    expect(await within(drawer).findByText('Acme Enterprise Workflow CRM')).toBeInTheDocument();
    expect(within(drawer).getByText('3/3')).toBeInTheDocument();
    expect(within(drawer).getByText('2/3')).toBeInTheDocument();

    // Verify Retry Free sent identical parameters to initial SERP call
    const serpReqs = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/serp/check'));
    expect(serpReqs).toHaveLength(2);
    expect(serpReqs[1]?.body).toEqual(serpReqs[0]?.body);

    // Load Top 100 triggers pre-flight estimate_only: true
    await user.click(within(drawer).getByRole('button', { name: /load top 100/i }));
    expect(await within(drawer).findByText(/\$0\.0279/)).toBeInTheDocument();

    const serpReqsAfterEstimate = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/serp/check'));
    expect(serpReqsAfterEstimate[2]?.body).toMatchObject({
      keyword: 'enterprise workflow crm',
      depth: 100,
      estimate_only: true,
    });
    api.assertPositiveCallBudget();
  });

  it('supports Saved Keywords zero-cost filters, 8-swatch Tag Manager with inline TAG_IN_USE 409 warning, CSV paste import, and Refresh All Metrics pre-flight cost confirmation', async () => {
    const tagId = '99999999-9999-4999-8999-999999999999';
    const savedId = '88888888-8888-4888-8888-888888888888';

    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: {
          suggestions: [],
          can_generate: false,
          search_console_connected: false,
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [
            {
              id: savedId,
              project_id: acmeProject.id,
              keyword: 'saas billing api',
              location_code: 2840,
              language_code: 'en',
              created_at: '2026-11-29T10:00:00Z',
              search_volume: 880,
              cpc: 12.4,
              competition: 0.72,
              keyword_difficulty: 55,
              intent: 'commercial',
              monthly_searches: [
                { year: 2026, month: 1, search_volume: 800 },
                { year: 2026, month: 2, search_volume: 880 },
              ],
              fetched_at: '2026-11-29T10:00:00Z',
              tags: [
                {
                  id: tagId,
                  project_id: acmeProject.id,
                  name: 'high-intent',
                  normalized_name: 'high-intent',
                  color: 'emerald',
                  created_at: '2026-11-29T09:00:00Z',
                },
              ],
            },
          ],
          total_count: 1,
          page: 1,
          page_size: 50,
          tags: [
            {
              id: tagId,
              name: 'high-intent',
              normalized_name: 'high-intent',
              color: 'emerald',
              keyword_count: 1,
            },
          ],
        },
      }),
      okRoute({
        method: 'PATCH',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/tags/${tagId}`,
        schema: SavedKeywordTagResponseSchema,
        body: {
          tag: {
            id: tagId,
            project_id: acmeProject.id,
            name: 'high-intent',
            normalized_name: 'high-intent',
            color: 'sky',
            created_at: '2026-11-29T09:00:00Z',
          },
        },
      }),
      errorRoute({
        method: 'DELETE',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/tags/${tagId}`,
        status: 409,
        error: {
          error: 'tag is assigned to 1 saved keyword',
          code: 'TAG_IN_USE',
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/import`,
        status: 201,
        schema: ImportSavedKeywordsResponseSchema,
        body: {
          imported_count: 2,
          saved_keyword_ids: [
            '77777777-7777-4777-8777-777777777777',
            '66666666-6666-4666-8666-666666666666',
          ],
          metrics_refreshed: 0,
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/refresh-metrics`,
        once: true,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            operation: 'keywords.refresh_saved_metrics',
            provider: 'dataforseo',
            endpoint: '/v3/dataforseo_labs/google/keyword_overview/live',
            estimated_usd: 0.0121,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/refresh-metrics`,
        once: true,
        schema: RefreshSavedMetricsResponseSchema,
        body: {
          updated: 1,
          estimated_cost_usd: 0.0121,
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords?tab=saved`]} />);

    expect(await screen.findByText('saas billing api')).toBeInTheDocument();

    // Open Tag Manager, update swatch to sky, and trigger 409 TAG_IN_USE on delete
    await user.click(screen.getByRole('button', { name: /tag manager/i }));
    const tagDialog = await screen.findByRole('dialog', { name: /tag manager/i });

    const skySwatch = within(tagDialog).getByRole('button', {
      name: /set color sky for high-intent/i,
    });
    await user.click(skySwatch);
    await waitFor(() => {
      expect(
        api.calls('PATCH', `/api/v1/projects/${acmeProject.id}/saved-keywords/tags/${tagId}`),
      ).toBe(1);
    });

    const deleteTagBtn = within(tagDialog).getByRole('button', {
      name: /delete tag high-intent/i,
    });
    await user.click(deleteTagBtn);
    expect(await within(tagDialog).findByRole('alert')).toHaveTextContent(
      /tag is assigned to 1 saved keyword/i,
    );
    await user.click(within(tagDialog).getByRole('button', { name: /close/i }));

    // Import CSV paste dialog
    await user.click(screen.getByRole('button', { name: /import csv/i }));
    const importDialog = await screen.findByRole('dialog', { name: /import keywords/i });
    const pasteArea = within(importDialog).getByLabelText(/paste keywords or csv/i);
    await user.type(pasteArea, 'enterprise analytics\nb2b seo platform');
    await user.click(within(importDialog).getByRole('button', { name: /^import$/i }));

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/saved-keywords/import`)).toBe(1);
    });
    const importReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords/import'));
    expect(importReq?.body).toMatchObject({
      csv_text: 'enterprise analytics\nb2b seo platform',
      fetch_metrics: false,
    });

    // Refresh All Metrics opens pre-flight cost confirmation modal (estimate_only: true BEFORE paid submit)
    await user.click(screen.getByRole('button', { name: /refresh all metrics/i }));
    const refreshDialog = await screen.findByRole('dialog', { name: /refresh keyword metrics/i });
    expect(await within(refreshDialog).findByText(/\$0\.0121/)).toBeInTheDocument();

    const refreshReqsBeforeConfirm = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords/refresh-metrics'));
    expect(refreshReqsBeforeConfirm).toHaveLength(1);
    expect(refreshReqsBeforeConfirm[0]?.body).toMatchObject({ estimate_only: true });

    await user.click(within(refreshDialog).getByRole('button', { name: /confirm refresh/i }));
    await waitFor(() => {
      expect(
        api.calls('POST', `/api/v1/projects/${acmeProject.id}/saved-keywords/refresh-metrics`),
      ).toBe(2);
    });
    const refreshReqsAfterConfirm = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords/refresh-metrics'));
    expect(refreshReqsAfterConfirm[1]?.body).toMatchObject({ estimate_only: false });

    api.assertPositiveCallBudget(5);
  });

  it('includes national metrics on non-localized Save Selected, applies zero-cost client filters, sanitizes unsafe URLs, and matches Go javaHash31 tag color fallback', async () => {
    // Deterministic javaHash31 parity & unsafe URL guard unit checks
    expect(javaHash31('abc')).toBe(96354);
    expect(deterministicTagColor('99999999-9999-4999-8999-999999999999')).toMatch(
      /^(slate|rose|amber|lime|emerald|sky|violet|fuchsia)$/,
    );
    expect(safeExternalHref('https://acme.com/pricing')).toBe('https://acme.com/pricing');
    expect(safeExternalHref('javascript:alert(1)')).toBeNull();
    expect(safeExternalHref('data:text/html,evil')).toBeNull();

    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: KeywordResearchResponseSchema,
        body: {
          rows: [
            {
              keyword: 'b2b crm pricing',
              search_volume: 1500,
              cpc: 18.0,
              competition: 0.85,
              keyword_difficulty: 70,
              intent: 'transactional',
              trend: [{ year: 2026, month: 1, search_volume: 1500 }],
            },
            {
              keyword: 'free crm template',
              search_volume: 400,
              cpc: 2.0,
              competition: 0.25,
              keyword_difficulty: 20,
              intent: 'informational',
              trend: [],
            },
          ],
          source: 'blended',
          used_fallback: false,
          provider: 'labs',
          localized: false,
          cache_hit: false,
          estimated_cost_usd: 0.04,
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        status: 201,
        schema: SaveKeywordsResponseSchema,
        body: { saved_keyword_ids: ['12121212-1212-4212-8212-121212121212'] },
      }),
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        status: 402,
        error: {
          error: 'budget exceeded (daily) for serp.reads.task_post',
          code: 'BUDGET_EXCEEDED',
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    await user.type(await screen.findByLabelText(/seed keyword/i), 'b2b crm');
    await user.click(screen.getByRole('button', { name: /research keywords/i }));

    expect(await screen.findByText('b2b crm pricing')).toBeInTheDocument();
    expect(screen.getByText('free crm template')).toBeInTheDocument();

    // Client-side exclude filter hides "free crm template" with zero extra network calls
    await user.type(screen.getByLabelText(/filter exclude terms/i), 'free');
    expect(screen.queryByText('free crm template')).not.toBeInTheDocument();
    expect(screen.getByText('b2b crm pricing')).toBeInTheDocument();

    // National Save Selected includes metrics payload
    await user.click(screen.getByLabelText(/select b2b crm pricing/i));
    await user.click(screen.getByRole('button', { name: /save selected/i }));

    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/saved-keywords`)).toBe(1);
    });
    const saveReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords'));
    expect(saveReq?.body).toMatchObject({
      keywords: ['b2b crm pricing'],
      location_code: 2840,
      language_code: 'en',
      metrics: [
        {
          keyword: 'b2b crm pricing',
          search_volume: 1500,
          cpc: 18.0,
          keyword_difficulty: 70,
          intent: 'transactional',
        },
      ],
    });

    // SERP 402 BUDGET_EXCEEDED renders accessible alert inside drawer
    await user.click(screen.getByRole('button', { name: /inspect serp for b2b crm pricing/i }));
    const drawer = await screen.findByRole('dialog', { name: /serp analysis/i });
    expect(await within(drawer).findByRole('alert')).toHaveTextContent(/budget exceeded/i);

    api.assertPositiveCallBudget();
  });

  it('preserves depth 10 after a failed Top 100 confirm and ignores stale in-flight Top 100 estimates on device switch', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: KeywordResearchResponseSchema,
        body: {
          rows: [
            {
              keyword: 'b2b analytics',
              search_volume: 900,
              cpc: 8.5,
              competition: 0.5,
              keyword_difficulty: 45,
              intent: 'commercial',
              trend: [],
            },
          ],
          source: 'blended',
          used_fallback: false,
          provider: 'labs',
          localized: false,
          cache_hit: true,
          estimated_cost_usd: 0,
        },
      }),
      // 1) Initial desktop depth=10 check
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'b2b analytics',
          depth: 10,
          items: [],
          organic_items: [
            {
              rank: 1,
              best_position: 1,
              seen_in: 3,
              domain: 'desktop-initial.example',
              title: 'Desktop Initial Result',
              url: 'https://desktop-initial.example',
              description: 'Initial desktop result.',
            },
          ],
          cache_hit: false,
        },
      }),
      // 2) First Load Top 100 estimate_only
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            operation: 'serp.reads.task_post',
            provider: 'dataforseo',
            endpoint: '/v3/serp/google/organic/task_post',
            estimated_usd: 0.0279,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
      // 3) Confirm Load Top 100 fails with 402 BUDGET_EXCEEDED
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        status: 402,
        error: {
          error: 'budget exceeded for depth 100 serp check',
          code: 'BUDGET_EXCEEDED',
        },
      }),
      // 4) Switch to mobile must still request depth=10 (NOT locked at 100)
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'b2b analytics',
          depth: 10,
          items: [],
          organic_items: [
            {
              rank: 1,
              best_position: 1,
              seen_in: 3,
              domain: 'mobile-res.example',
              title: 'Mobile Depth 10 Result',
              url: 'https://mobile-res.example',
              description: 'Mobile result.',
            },
          ],
          cache_hit: false,
        },
      }),
      // 5) Second Load Top 100 estimate_only (deferred in test wrapper) returns a cached completed payload
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'b2b analytics',
          depth: 100,
          items: [],
          organic_items: [
            {
              rank: 1,
              best_position: 1,
              seen_in: 3,
              domain: 'stale-mobile-top100.example',
              title: 'Stale Mobile Top 100 Result',
              url: 'https://stale-mobile-top100.example',
              description: 'Must be discarded after switching back to desktop.',
            },
          ],
          cache_hit: true,
        },
      }),
      // 6) Switch back to desktop while mobile Top 100 estimate is in flight
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'b2b analytics',
          depth: 10,
          items: [],
          organic_items: [
            {
              rank: 1,
              best_position: 1,
              seen_in: 3,
              domain: 'desktop-final.example',
              title: 'Desktop Final Result',
              url: 'https://desktop-final.example',
              description: 'Authoritative desktop result.',
            },
          ],
          cache_hit: false,
        },
      }),
    ]);

    // Defer the 5th SERP check (mobile Load Top 100 estimate) until after switching back to desktop.
    const baseFetch = api.fetch;
    let serpCallIndex = 0;
    let releaseStaleEstimate: (() => void) | null = null;
    const staleEstimateGate = new Promise<void>((resolve) => {
      releaseStaleEstimate = resolve;
    });
    vi.stubGlobal(
      'fetch',
      vi.fn<typeof fetch>(async (input, init) => {
        const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/serp/check') && init?.method === 'POST') {
          serpCallIndex += 1;
          if (serpCallIndex === 5) {
            const response = await baseFetch(input, init);
            await staleEstimateGate;
            return response;
          }
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    await user.type(await screen.findByLabelText(/seed keyword/i), 'b2b analytics');
    await user.click(screen.getByRole('button', { name: /research keywords/i }));
    await user.click(
      await screen.findByRole('button', { name: /inspect serp for b2b analytics/i }),
    );

    const drawer = await screen.findByRole('dialog', { name: /serp analysis/i });
    expect(await within(drawer).findByText('Desktop Initial Result')).toBeInTheDocument();

    // (a) Trigger Load Top 100 -> Confirm -> fails with 402; Load Top 100 MUST remain visible and depth stays 10
    await user.click(within(drawer).getByRole('button', { name: /load top 100/i }));
    await user.click(await within(drawer).findByRole('button', { name: /confirm load top 100/i }));
    expect(await within(drawer).findByRole('alert')).toHaveTextContent(
      /budget exceeded for depth 100 serp check/i,
    );
    expect(within(drawer).getByRole('button', { name: /load top 100/i })).toBeInTheDocument();

    // Switching device to mobile must send depth: 10 (not locked at 100)
    await user.click(within(drawer).getByRole('button', { name: /^mobile$/i }));
    expect(await within(drawer).findByText('Mobile Depth 10 Result')).toBeInTheDocument();
    const serpReqsAfterMobile = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/serp/check'));
    expect(serpReqsAfterMobile[3]?.body).toMatchObject({
      keyword: 'b2b analytics',
      depth: 10,
      device: 'mobile',
    });

    // (b) Start mobile Load Top 100 estimate (deferred), immediately switch back to desktop, then release stale estimate
    await user.click(within(drawer).getByRole('button', { name: /load top 100/i }));
    await user.click(within(drawer).getByRole('button', { name: /^desktop$/i }));
    expect(await within(drawer).findByText('Desktop Final Result')).toBeInTheDocument();

    act(() => {
      releaseStaleEstimate?.();
    });
    await new Promise((resolve) => setTimeout(resolve, 25));

    // Stale mobile Top 100 response must be completely ignored
    expect(within(drawer).getByText('Desktop Final Result')).toBeInTheDocument();
    expect(within(drawer).queryByText('Stale Mobile Top 100 Result')).not.toBeInTheDocument();
    expect(within(drawer).queryByTestId('serp-top100-estimate-banner')).not.toBeInTheDocument();
    expect(within(drawer).getByRole('button', { name: /load top 100/i })).toBeInTheDocument();

    api.assertPositiveCallBudget(6);
  });

  it('clamps Saved Keywords pagination back to page 1 after deleting the last row on page 2', async () => {
    const pageOneRowId = '11111111-1111-4111-8111-111111111110';
    const pageTwoRowId = '22222222-2222-4222-8222-222222222220';

    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      // Initial page 1 (51 total -> 2 pages)
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=1&page_size=50&sort=created_at&order=desc',
        once: true,
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [
            {
              id: pageOneRowId,
              project_id: acmeProject.id,
              keyword: 'page-one-keyword',
              location_code: 2840,
              language_code: 'en',
              created_at: '2026-11-29T10:00:00Z',
              search_volume: 500,
              cpc: 5.0,
              competition: 0.4,
              keyword_difficulty: 30,
              intent: 'commercial',
              monthly_searches: [],
              fetched_at: '2026-11-29T10:00:00Z',
              tags: [],
            },
          ],
          total_count: 51,
          page: 1,
          page_size: 50,
          tags: [],
        },
      }),
      // Navigate to page 2 (1 row)
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=2&page_size=50&sort=created_at&order=desc',
        once: true,
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [
            {
              id: pageTwoRowId,
              project_id: acmeProject.id,
              keyword: 'page-two-keyword',
              location_code: 2840,
              language_code: 'en',
              created_at: '2026-11-28T10:00:00Z',
              search_volume: 200,
              cpc: 3.0,
              competition: 0.3,
              keyword_difficulty: 25,
              intent: 'informational',
              monthly_searches: [],
              fetched_at: '2026-11-28T10:00:00Z',
              tags: [],
            },
          ],
          total_count: 51,
          page: 2,
          page_size: 50,
          tags: [],
        },
      }),
      // Delete last row on page 2
      okRoute({
        method: 'DELETE',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        schema: RemoveSavedKeywordsResponseSchema,
        body: { deleted_count: 1 },
      }),
      // Refetch of page 2 after deletion returns 0 rows and total_count=50 (now 1 page total)
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=2&page_size=50&sort=created_at&order=desc',
        once: true,
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [],
          total_count: 50,
          page: 2,
          page_size: 50,
          tags: [],
        },
      }),
      // Clamped page 1 fetch returns page 1 keyword cleanly
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=1&page_size=50&sort=created_at&order=desc',
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [
            {
              id: pageOneRowId,
              project_id: acmeProject.id,
              keyword: 'page-one-keyword',
              location_code: 2840,
              language_code: 'en',
              created_at: '2026-11-29T10:00:00Z',
              search_volume: 500,
              cpc: 5.0,
              competition: 0.4,
              keyword_difficulty: 30,
              intent: 'commercial',
              monthly_searches: [],
              fetched_at: '2026-11-29T10:00:00Z',
              tags: [],
            },
          ],
          total_count: 50,
          page: 1,
          page_size: 50,
          tags: [],
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords?tab=saved`]} />);

    expect(await screen.findByText('page-one-keyword')).toBeInTheDocument();
    expect(screen.getByText(/page 1 of 2/i)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /^next$/i }));
    expect(await screen.findByText('page-two-keyword')).toBeInTheDocument();
    expect(screen.getByText(/page 2 of 2/i)).toBeInTheDocument();

    await user.click(screen.getByLabelText(/select saved keyword page-two-keyword/i));
    await user.click(screen.getByRole('button', { name: /delete selected/i }));

    // Automatically clamps back to page 1 and displays page-one-keyword instead of an empty trapped page 2
    expect(await screen.findByText('page-one-keyword')).toBeInTheDocument();
    expect(
      api.calls(
        'GET',
        `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        '?page=1&page_size=50&sort=created_at&order=desc',
      ),
    ).toBe(2);

    api.assertPositiveCallBudget();
  });

  it('surfaces inline role="alert" error when /keywords/locations returns 412 or 503', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      errorRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/locations`,
        search: '?location_code=2840&q=Austin',
        status: 412,
        error: {
          error: 'DataForSEO credentials are not configured',
          code: 'EXTERNAL_NOT_CONFIGURED',
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    const localInput = await screen.findByLabelText(/local city or county/i);
    await user.type(localInput, 'Austin');

    const alert = await screen.findByTestId('locations-error-alert');
    expect(alert).toHaveAttribute('role', 'alert');
    expect(alert).toHaveTextContent(/DataForSEO credentials are not configured/i);

    api.assertPositiveCallBudget();
  });

  it('closes SerpDrawer on project switch without issuing POST .../serp/check to the new project and clears prior error on cached Top 100', async () => {
    const api = mockApiRoutes([
      ...shellRoutes([acmeProject, betaProject]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${betaProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${betaProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: KeywordResearchResponseSchema,
        body: {
          rows: [
            {
              keyword: 'b2b pipeline software',
              search_volume: 1400,
              cpc: 9.5,
              competition: 0.45,
              keyword_difficulty: 34,
              intent: 'commercial',
              trend: [],
            },
          ],
          source: 'suggestions',
          used_fallback: false,
          provider: 'labs',
          localized: false,
          cache_hit: false,
          estimated_cost_usd: 0.04,
        },
      }),
      // Initial depth=10 SERP check fails with 503 so errorMessage is displayed.
      errorRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        status: 503,
        error: { error: 'Transient upstream error', code: 'UPSTREAM_UNAVAILABLE' },
      }),
      // Load Top 100 estimate_only returns an already-cached depth=100 completed response.
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/serp/check`,
        once: true,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'b2b pipeline software',
          depth: 100,
          items: [],
          organic_items: [
            {
              rank: 1,
              best_position: 1,
              seen_in: 3,
              domain: 'cached-top100.example',
              title: 'Cached Top 100 Result',
              url: 'https://cached-top100.example',
              description: 'Served from depth=100 cache.',
            },
          ],
          cache_hit: true,
        },
      }),
      // Stub Project B serp/check so any unintended paid call is captured cleanly and asserted === 0.
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${betaProject.id}/serp/check`,
        schema: SerpCheckCompletedResponseSchema,
        body: {
          status: 'completed',
          requested_keyword: 'b2b pipeline software',
          depth: 10,
          items: [],
          organic_items: [],
          cache_hit: false,
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    await user.type(await screen.findByLabelText(/seed keyword/i), 'b2b pipeline software');
    await user.click(screen.getByRole('button', { name: /research keywords/i }));
    await user.click(
      await screen.findByRole('button', { name: /inspect serp for b2b pipeline software/i }),
    );

    const drawer = await screen.findByRole('dialog', { name: /serp analysis/i });
    expect(await within(drawer).findByRole('alert')).toHaveTextContent(/transient upstream error/i);

    // Load Top 100 returns cached completed response -> MUST clear the prior error alert!
    await user.click(within(drawer).getByRole('button', { name: /load top 100/i }));
    expect(await within(drawer).findByText('Cached Top 100 Result')).toBeInTheDocument();
    expect(within(drawer).queryByRole('alert')).not.toBeInTheDocument();

    // Switch active project while SerpDrawer is open -> drawer MUST close and emit 0 POST .../serp/check to Project B!
    const switcher = screen.getByTestId('project-switcher');
    fireEvent.change(switcher, { target: { value: betaProject.id } });

    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /serp analysis/i })).not.toBeInTheDocument();
    });
    expect(
      api.calls('GET', `/api/v1/projects/${betaProject.id}/keywords/countries`),
    ).toBeGreaterThanOrEqual(1);
    expect(api.calls('POST', `/api/v1/projects/${betaProject.id}/serp/check`)).toBe(0);

    api.assertPositiveCallBudget(4);
  });

  it('prunes deleted active filter tag from SavedKeywordsTab and restores visible rows', async () => {
    const kwId = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1';
    const tagId = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1';
    const baseRow = {
      id: kwId,
      project_id: acmeProject.id,
      keyword: 'enterprise workflow automation',
      location_code: 2840,
      language_code: 'en',
      created_at: '2026-11-29T10:00:00Z',
      search_volume: 900,
      cpc: 6.2,
      competition: 0.5,
      keyword_difficulty: 38,
      intent: 'commercial',
      monthly_searches: [],
      fetched_at: '2026-11-29T10:00:00Z',
      tags: [],
    };
    const unusedTag = {
      id: tagId,
      project_id: acmeProject.id,
      name: 'legacy-unused',
      normalized_name: 'legacy-unused',
      color: 'amber' as const,
      keyword_count: 0,
      created_at: '2026-11-29T09:00:00Z',
    };

    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      // Initial unfiltered list (with unused tag present)
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=1&page_size=50&sort=created_at&order=desc',
        once: true,
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [baseRow],
          total_count: 1,
          page: 1,
          page_size: 50,
          tags: [unusedTag],
        },
      }),
      // Filtered by unusedTag -> 0 rows
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: `?tag_ids=${tagId}&page=1&page_size=50&sort=created_at&order=desc`,
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [],
          total_count: 0,
          page: 1,
          page_size: 50,
          tags: [unusedTag],
        },
      }),
      // Delete unusedTag succeeds
      okRoute({
        method: 'DELETE',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/tags/${tagId}`,
        schema: DeletedResponseSchema,
        body: { deleted: true, id: tagId },
      }),
      // Post-deletion unfiltered list (tag pruned from filter) -> restores visible row
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=1&page_size=50&sort=created_at&order=desc',
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [baseRow],
          total_count: 1,
          page: 1,
          page_size: 50,
          tags: [],
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords?tab=saved`]} />);

    expect(await screen.findByText('enterprise workflow automation')).toBeInTheDocument();

    // Activate filter pill for unused tag -> 0 rows visible
    await user.click(screen.getByRole('button', { name: /legacy-unused/i }));
    expect(
      await screen.findByText(/no saved keywords match your current filters/i),
    ).toBeInTheDocument();

    // Open Tag Manager and delete the active filter tag
    await user.click(screen.getByRole('button', { name: /tag manager/i }));
    const tagDialog = await screen.findByRole('dialog', { name: /tag manager/i });
    await user.click(within(tagDialog).getByRole('button', { name: /delete tag legacy-unused/i }));
    await user.click(within(tagDialog).getByRole('button', { name: /^close$/i }));

    // Deleted tag must be pruned from selectedTagIds so visible rows are restored immediately!
    expect(await screen.findByText('enterprise workflow automation')).toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('clears selectedRowIds on filter/page changes and resets CSV import file on close or clear', async () => {
    const p1RowId = 'cccccccc-cccc-4ccc-8ccc-ccccccccccc1';
    const p2RowId = 'cccccccc-cccc-4ccc-8ccc-ccccccccccc2';
    const mkRow = (id: string, keyword: string) => ({
      id,
      project_id: acmeProject.id,
      keyword,
      location_code: 2840,
      language_code: 'en',
      created_at: '2026-11-29T10:00:00Z',
      search_volume: 600,
      cpc: 4.5,
      competition: 0.35,
      keyword_difficulty: 28,
      intent: 'commercial',
      monthly_searches: [],
      fetched_at: '2026-11-29T10:00:00Z',
      tags: [],
    });

    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=1&page_size=50&sort=created_at&order=desc',
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [mkRow(p1RowId, 'alpha crm')],
          total_count: 51,
          page: 1,
          page_size: 50,
          tags: [],
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?search=z&page=1&page_size=50&sort=created_at&order=desc',
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [],
          total_count: 0,
          page: 1,
          page_size: 50,
          tags: [],
        },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=2&page_size=50&sort=created_at&order=desc',
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [mkRow(p2RowId, 'beta erp')],
          total_count: 51,
          page: 2,
          page_size: 50,
          tags: [],
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords?tab=saved`]} />);

    expect(await screen.findByText('alpha crm')).toBeInTheDocument();

    // Select row on page 1 -> bulk action bar visible
    await user.click(screen.getByLabelText(/select saved keyword alpha crm/i));
    expect(screen.getByTestId('saved-bulk-actions')).toHaveTextContent(/1 selected/i);

    // Changing search filter MUST clear selectedRowIds
    const searchInput = screen.getByLabelText(/search saved keywords/i);
    await user.type(searchInput, 'z');
    await waitFor(() => {
      expect(screen.queryByTestId('saved-bulk-actions')).not.toBeInTheDocument();
    });

    // Clear search, re-select row on page 1, navigate to page 2 -> MUST clear selectedRowIds
    await user.clear(searchInput);
    expect(await screen.findByText('alpha crm')).toBeInTheDocument();
    await user.click(screen.getByLabelText(/select saved keyword alpha crm/i));
    expect(screen.getByTestId('saved-bulk-actions')).toHaveTextContent(/1 selected/i);

    await user.click(screen.getByRole('button', { name: /^next$/i }));
    expect(await screen.findByText('beta erp')).toBeInTheDocument();
    expect(screen.queryByTestId('saved-bulk-actions')).not.toBeInTheDocument();

    // Import CSV modal: uploading a file shows Clear file button, and closing modal resets importFile
    await user.click(screen.getByRole('button', { name: /import csv/i }));
    const importDialog = await screen.findByRole('dialog', { name: /import keywords/i });
    const fileInput = within(importDialog).getByLabelText(/csv \/ text file/i);
    const textarea = within(importDialog).getByLabelText(/paste keywords or csv/i);
    const csvFile = new File(['Keyword\nb2b crm\n'], 'keywords.csv', { type: 'text/csv' });

    await user.upload(fileInput, csvFile);
    expect(textarea).toBeDisabled();
    const clearBtn = within(importDialog).getByRole('button', { name: /clear file/i });
    await user.click(clearBtn);
    expect(textarea).toBeEnabled();

    await user.upload(fileInput, csvFile);
    expect(textarea).toBeDisabled();
    await user.click(within(importDialog).getByRole('button', { name: /^cancel$/i }));

    await user.click(screen.getByRole('button', { name: /import csv/i }));
    const reopenedDialog = await screen.findByRole('dialog', { name: /import keywords/i });
    expect(within(reopenedDialog).getByLabelText(/paste keywords or csv/i)).toBeEnabled();

    api.assertPositiveCallBudget();
  });

  it('clears KeywordResearchTab seed input on project switch without emitting estimate_only POST to the new project', async () => {
    const api = mockApiRoutes([
      ...shellRoutes([acmeProject, betaProject]),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${betaProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${betaProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            provider: 'dataforseo',
            endpoint: '/v3/dataforseo_labs/google/keyword_suggestions/live',
            operation: 'keywords.research',
            estimated_usd: 0.08,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${betaProject.id}/keywords/research`,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            provider: 'dataforseo',
            endpoint: '/v3/dataforseo_labs/google/keyword_suggestions/live',
            operation: 'keywords.research',
            estimated_usd: 0.08,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    const seedInput = await screen.findByLabelText(/seed keyword/i);
    await user.type(seedInput, 'b2b crm');

    // Wait for debounced estimate_only POST on Project A
    expect(await screen.findByTestId('research-estimate-pill')).toHaveTextContent(/est\. \$0\.08/i);
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/keywords/research`)).toBe(1);

    // Switch to Project B -> seed input clears and ZERO estimate_only POSTs go to Project B!
    await user.selectOptions(screen.getByTestId('project-switcher'), betaProject.id);

    await waitFor(() => {
      expect(screen.getByLabelText(/seed keyword/i)).toHaveValue('');
    });
    await new Promise((resolve) => setTimeout(resolve, 350));

    expect(screen.queryByTestId('research-estimate-pill')).not.toBeInTheDocument();
    expect(api.calls('POST', `/api/v1/projects/${betaProject.id}/keywords/research`)).toBe(0);

    api.assertPositiveCallBudget();
  });

  it('excludes hidden filtered-out rows from KeywordResearchTab Save Selected count and POST .../saved-keywords payload', async () => {
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/keywords/research`,
        schema: KeywordResearchResponseSchema,
        body: {
          rows: [
            {
              keyword: 'enterprise crm',
              search_volume: 1200,
              cpc: 8.5,
              competition: 0.4,
              keyword_difficulty: 32,
              intent: 'commercial',
              trend: [],
            },
            {
              keyword: 'budget widget',
              search_volume: 150,
              cpc: 1.2,
              competition: 0.2,
              keyword_difficulty: 18,
              intent: 'informational',
              trend: [],
            },
          ],
          source: 'suggestions',
          used_fallback: false,
          provider: 'labs',
          localized: false,
          cache_hit: false,
          estimated_cost_usd: 0.04,
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        schema: SaveKeywordsResponseSchema,
        body: { saved_keyword_ids: ['dddddddd-dddd-4ddd-8ddd-ddddddddddd1'] },
      }),
    ]);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords`]} />);

    await user.type(await screen.findByLabelText(/seed keyword/i), 'enterprise crm');
    await user.click(screen.getByRole('button', { name: /research keywords/i }));

    expect(await screen.findByText('enterprise crm')).toBeInTheDocument();
    expect(screen.getByText('budget widget')).toBeInTheDocument();

    // Select both rows -> Save Selected (2)
    await user.click(screen.getByLabelText(/^select enterprise crm$/i));
    await user.click(screen.getByLabelText(/^select budget widget$/i));
    expect(screen.getByRole('button', { name: /save selected \(2\)/i })).toBeEnabled();

    // Filter out 'budget widget' -> button MUST update to Save Selected (1)
    await user.type(screen.getByLabelText(/filter include terms/i), 'crm');
    expect(screen.queryByText('budget widget')).not.toBeInTheDocument();
    const saveBtn = screen.getByRole('button', { name: /save selected \(1\)/i });
    expect(saveBtn).toBeEnabled();

    // Clicking Save Selected must ONLY send visible row ('enterprise crm') in payload!
    await user.click(saveBtn);
    await waitFor(() => {
      expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/saved-keywords`)).toBe(1);
    });
    const saveReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords'));
    expect(saveReq?.body).toMatchObject({
      keywords: ['enterprise crm'],
      location_code: 2840,
      language_code: 'en',
    });
    expect((saveReq?.body as { metrics?: unknown[] })?.metrics).toHaveLength(1);

    api.assertPositiveCallBudget();
  });

  it('discards stale Refresh Metrics estimate when modal is closed before estimate resolves', async () => {
    const rowId = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee1';
    const api = mockApiRoutes([
      ...shellRoutes(),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/suggestions`,
        schema: KeywordSuggestionsResponseSchema,
        body: { suggestions: [], can_generate: false, search_console_connected: false },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
        schema: KeywordCountriesResponseSchema,
        body: { countries: sampleCountries },
      }),
      okRoute({
        method: 'GET',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
        search: '?page=1&page_size=50&sort=created_at&order=desc',
        schema: SavedKeywordsPageSchema,
        body: {
          rows: [
            {
              id: rowId,
              project_id: acmeProject.id,
              keyword: 'stale refresh guard',
              location_code: 2840,
              language_code: 'en',
              created_at: '2026-11-29T10:00:00Z',
              search_volume: 400,
              cpc: 3.0,
              competition: 0.3,
              keyword_difficulty: 22,
              intent: 'commercial',
              monthly_searches: [],
              fetched_at: '2026-11-29T10:00:00Z',
              tags: [],
            },
          ],
          total_count: 1,
          page: 1,
          page_size: 50,
          tags: [],
        },
      }),
      // First (stale) refresh estimate returns $0.99; second (current) refresh estimate returns $0.05.
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/refresh-metrics`,
        once: true,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            provider: 'dataforseo',
            endpoint: '/v3/dataforseo_labs/google/keyword_overview/live',
            operation: 'keywords.refresh_saved_metrics',
            estimated_usd: 0.99,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
      okRoute({
        method: 'POST',
        path: `/api/v1/projects/${acmeProject.id}/saved-keywords/refresh-metrics`,
        once: true,
        schema: EstimateOnlyResponseSchema,
        body: {
          estimate_only: true,
          estimate: {
            provider: 'dataforseo',
            endpoint: '/v3/dataforseo_labs/google/keyword_overview/live',
            operation: 'keywords.refresh_saved_metrics',
            estimated_usd: 0.05,
            single_call_limit_usd: 2.0,
            daily_limit_usd: 10.0,
            today_spend_usd: 0.25,
            remaining_daily_usd: 9.75,
            would_exceed_single_call: false,
            would_exceed_daily: false,
          },
        },
      }),
    ]);

    const baseFetch = api.fetch;
    let refreshCalls = 0;
    let releaseFirst: (() => void) | null = null;
    const firstGate = new Promise<void>((resolve) => {
      releaseFirst = resolve;
    });
    vi.stubGlobal(
      'fetch',
      vi.fn<typeof fetch>(async (input, init) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/saved-keywords/refresh-metrics') && init?.method === 'POST') {
          refreshCalls += 1;
          if (refreshCalls === 1) {
            const resp = await baseFetch(input, init);
            await firstGate;
            return resp;
          }
        }
        return baseFetch(input, init);
      }),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/keywords?tab=saved`]} />);
    expect(await screen.findByText('stale refresh guard')).toBeInTheDocument();

    // Open refresh modal (1st estimate deferred), close it, reopen (2nd estimate resolves to $0.05)
    await user.click(screen.getByRole('button', { name: /refresh all metrics/i }));
    const firstDialog = await screen.findByRole('dialog', { name: /refresh keyword metrics/i });
    await user.click(within(firstDialog).getByRole('button', { name: /^cancel$/i }));

    await user.click(screen.getByRole('button', { name: /refresh all metrics/i }));
    const secondDialog = await screen.findByRole('dialog', { name: /refresh keyword metrics/i });
    expect(await within(secondDialog).findByText('$0.0500')).toBeInTheDocument();

    // Now release the stale $0.99 response -> MUST be discarded!
    act(() => {
      releaseFirst?.();
    });
    await new Promise((resolve) => setTimeout(resolve, 25));

    expect(within(secondDialog).getByText('$0.0500')).toBeInTheDocument();
    expect(within(secondDialog).queryByText(/\$0\.99/)).not.toBeInTheDocument();

    api.assertPositiveCallBudget();
  });
});
