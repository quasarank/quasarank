import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import {
  SUBFOLDER_PATH_REQUIRED_ERROR,
  countRankedKeywordsConditions,
  countRelevantPagesConditions,
  parseCompetitorKeywords,
  validateDomainTarget,
} from '../features/domain/domainValidation';
import {
  DomainEstimateResponseSchema,
  DomainOverviewResponseSchema,
  JobsListResponseSchema,
  KeywordCountriesResponseSchema,
  ProjectsListResponseSchema,
  RankedKeywordsPageSchema,
  RelevantPagesPageSchema,
  SaveKeywordsResponseSchema,
  SerpCompetitorsResponseSchema,
  SessionResponseSchema,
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
}

const acmeProject: Project = {
  id: '22222222-2222-4222-8222-222222222222',
  name: 'Acme SaaS',
  brand_name: 'Acme Cloud',
  domain: 'acme.example.com',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:05:00Z',
  updated_at: '2026-11-24T10:05:00Z',
};

const icelandProject: Project = {
  id: '55555555-5555-4555-8555-555555555555',
  name: 'Nordic Cloud',
  brand_name: 'Nordic Cloud',
  domain: 'nordic.example.is',
  default_country: 'IS',
  location_code: 2352,
  default_language: 'is',
  archived_at: null,
  created_at: '2026-11-24T10:15:00Z',
  updated_at: '2026-11-24T10:15:00Z',
};

const mixedCountriesFixture = {
  countries: [
    {
      code: 2840,
      label: 'United States',
      short_label: 'US',
      iso_country: 'us',
      default_language: 'en',
      provider: 'labs' as const,
      languages: ['en', 'es'],
    },
    {
      code: 2276,
      label: 'Germany',
      short_label: 'DE',
      iso_country: 'de',
      default_language: 'de',
      provider: 'labs' as const,
      languages: ['de'],
    },
    {
      code: 2352,
      label: 'Iceland',
      short_label: 'IS',
      iso_country: 'is',
      default_language: 'is',
      provider: 'google_ads' as const,
      languages: ['is'],
    },
  ],
};

function shellRoutes(projects: Project[] = [acmeProject], extra: ApiRoute[] = []): ApiRoute[] {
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
    ...extra,
  ];
}

describe('domainValidation helpers', () => {
  it('validates 4-scope targets and enforces subfolder path error verbatim', () => {
    expect(validateDomainTarget('example.com', 'subdomains')).toEqual({ valid: true, error: null });
    expect(validateDomainTarget('example.com', 'domain')).toEqual({ valid: true, error: null });
    expect(validateDomainTarget('example.com/blog', 'subfolder')).toEqual({
      valid: true,
      error: null,
    });
    expect(validateDomainTarget('https://example.com/blog/post', 'exact_url')).toEqual({
      valid: true,
      error: null,
    });

    const bareSubfolder = validateDomainTarget('example.com', 'subfolder');
    expect(bareSubfolder.valid).toBe(false);
    expect(bareSubfolder.error).toBe(SUBFOLDER_PATH_REQUIRED_ERROR);
    expect(bareSubfolder.error).toBe('Add a path to use Subfolder (e.g. example.com/blog)');

    const rootSlashSubfolder = validateDomainTarget('https://example.com/', 'subfolder');
    expect(rootSlashSubfolder.valid).toBe(false);
    expect(rootSlashSubfolder.error).toBe('Add a path to use Subfolder (e.g. example.com/blog)');

    expect(validateDomainTarget('', 'subdomains').valid).toBe(false);
    expect(validateDomainTarget('127.0.0.1', 'subdomains').valid).toBe(false);
    expect(validateDomainTarget('localhost', 'subdomains').valid).toBe(false);
    expect(validateDomainTarget('example.com:8443', 'subdomains').valid).toBe(false);
    expect(validateDomainTarget('user:pass@example.com', 'subdomains').valid).toBe(false);
  });

  it('rejects protocol-relative // targets across scopes', () => {
    for (const candidate of ['//example.com', '//example.com/blog', '///example.com']) {
      for (const scope of ['subdomains', 'domain', 'subfolder', 'exact_url'] as const) {
        const res = validateDomainTarget(candidate, scope);
        expect(res.valid, `${candidate} (${scope}) should be rejected`).toBe(false);
        expect(res.error).toBeTruthy();
      }
    }
  });

  it('computes exact DataForSEO filter condition slot budgets for Ranked Keywords and Top Pages', () => {
    // Ranked Keywords scope baselines: subdomains=0, domain=1, subfolder=4, exact_url=4
    expect(countRankedKeywordsConditions('subdomains')).toBe(0);
    expect(countRankedKeywordsConditions('domain')).toBe(1);
    expect(countRankedKeywordsConditions('subfolder')).toBe(4);
    expect(countRankedKeywordsConditions('exact_url')).toBe(4);

    // Search = 2 slots, comma/plus split on include/exclude, numeric ranges = 1 each
    expect(
      countRankedKeywordsConditions(
        'subfolder',
        { include: 'crm, erp' },
        'saas',
      ),
    ).toBe(8);
    expect(
      countRankedKeywordsConditions(
        'subfolder',
        { include: 'crm, b2b+saas', min_vol: 100 },
        'cloud',
      ),
    ).toBe(10);
    expect(
      countRankedKeywordsConditions('domain', {
        exclude: 'free+trial, cheap',
        min_cpc: 1.5,
        max_kd: 60,
        min_rank: 1,
        max_rank: 20,
      }),
    ).toBe(8);

    // Top Pages scope baselines: subdomains=0, domain=2, subfolder=4, exact_url=4; search=1
    expect(countRelevantPagesConditions('subdomains')).toBe(0);
    expect(countRelevantPagesConditions('domain')).toBe(2);
    expect(countRelevantPagesConditions('subfolder')).toBe(4);
    expect(countRelevantPagesConditions('exact_url')).toBe(4);
    expect(
      countRelevantPagesConditions(
        'subfolder',
        { include: 'blog, docs+api', min_traffic: 50 },
        'pricing',
      ),
    ).toBe(9);
  });

  it('parses, deduplicates, and validates SERP competitor keywords (1..100, <= 120 chars)', () => {
    const parsed = parseCompetitorKeywords('B2B CRM, cloud erp\nb2b crm\n  sales ops  ');
    expect(parsed.valid).toBe(true);
    expect(parsed.keywords).toEqual(['b2b crm', 'cloud erp', 'sales ops']);

    expect(parseCompetitorKeywords('   , \n  ').valid).toBe(false);

    const tooMany = Array.from({ length: 101 }, (_, i) => `keyword-${i + 1}`).join('\n');
    expect(parseCompetitorKeywords(tooMany).valid).toBe(false);

    const tooLong = 'a'.repeat(121);
    expect(parseCompetitorKeywords(tooLong).valid).toBe(false);
  });
});

describe('DomainWorkbench (/projects/:projectId/domain)', () => {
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

  it('makes zero paid calls on mount, filters country selector strictly to Labs-only markets, and snaps non-Labs project defaults to US (2840)', async () => {
    const api = mockApiRoutes(
      shellRoutes([icelandProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${icelandProject.id}/keywords/countries`,
          schema: KeywordCountriesResponseSchema,
          body: mixedCountriesFixture,
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${icelandProject.id}/domain`]} />);

    expect(await screen.findByTestId('domain-route')).toBeInTheDocument();
    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${icelandProject.id}/keywords/countries`)).toBe(1);
    });

    const countrySelect = screen.getByLabelText(/market/i);
    await waitFor(() => {
      expect(countrySelect).toHaveValue('2840');
    });

    const optionTexts = within(countrySelect)
      .getAllByRole('option')
      .map((opt) => opt.textContent ?? '');
    expect(optionTexts.some((t) => /United States/i.test(t))).toBe(true);
    expect(optionTexts.some((t) => /Germany/i.test(t))).toBe(true);
    expect(optionTexts.some((t) => /Iceland/i.test(t))).toBe(false);

    // Non-blocking informational hint explains snapping from Iceland to US
    expect(await screen.findByTestId('labs-market-snap-hint')).toHaveTextContent(/Iceland/i);

    // Multi-language selector available for US (en, es)
    const langSelect = screen.getByLabelText(/language/i);
    expect(langSelect).toHaveValue('en');
    await user.selectOptions(langSelect, 'es');
    expect(langSelect).toHaveValue('es');

    // Switching to single-language Labs country (Germany) resets language to 'de'
    await user.selectOptions(countrySelect, '2276');
    expect(countrySelect).toHaveValue('2276');

    const paidCalls = api
      .requests()
      .filter((req) => req.method === 'POST' && req.url.includes('/domain/'));
    expect(paidCalls).toHaveLength(0);
    api.assertPositiveCallBudget();
  });

  it('renders pre-flight USD estimate pill and amber Domain-wide badge with tooltip on narrow scopes', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
          schema: KeywordCountriesResponseSchema,
          body: mixedCountriesFixture,
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/overview`,
          once: true,
          schema: DomainEstimateResponseSchema,
          body: {
            estimate_only: true,
            estimate: {
              operation: 'labs.domain_rank_overview',
              provider: 'dataforseo',
              endpoint: '/v3/dataforseo_labs/google/domain_rank_overview/live',
              estimated_usd: 0.0105,
              single_call_limit_usd: 2.0,
              daily_limit_usd: 10.0,
              today_spend_usd: 0.5,
              remaining_daily_usd: 9.5,
              would_exceed_single_call: false,
              would_exceed_daily: false,
            },
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/overview`,
          once: true,
          schema: DomainOverviewResponseSchema,
          body: {
            domain: 'example.com',
            display_target: 'example.com/blog',
            scope: 'subfolder',
            domain_wide: true,
            organic_traffic: 48200,
            organic_keywords: 3150,
            has_data: true,
            fetched_at: '2026-11-30T10:00:00Z',
            cache_hit: false,
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/domain`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Root target under subfolder blocks submission with exact validation message
    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'example.com');
    await user.click(screen.getByTestId('domain-analyze-btn'));

    expect(await screen.findByTestId('domain-target-validation-error')).toHaveTextContent(
      'Add a path to use Subfolder (e.g. example.com/blog)',
    );
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/domain/overview`)).toBe(0);

    // Valid subfolder path -> Estimate -> Analyze
    await user.clear(targetInput);
    await user.type(targetInput, 'example.com/blog');

    await user.click(screen.getByTestId('domain-estimate-btn'));
    const estimatePill = await screen.findByTestId('domain-estimate-pill');
    expect(estimatePill).toHaveTextContent('$0.0105');
    expect(estimatePill).toHaveTextContent('$9.50');

    const estimateReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/domain/overview'));
    expect(estimateReq?.body).toMatchObject({
      domain: 'example.com/blog',
      scope: 'subfolder',
      location_code: 2840,
      language_code: 'en',
      estimate_only: true,
    });

    await user.click(screen.getByTestId('domain-analyze-btn'));

    expect(await screen.findByTestId('kpi-organic-traffic')).toHaveTextContent('48,200');
    expect(screen.getByTestId('kpi-organic-keywords')).toHaveTextContent('3,150');

    const badge = screen.getByTestId('domain-wide-badge');
    expect(badge).toHaveTextContent('Domain-wide');
    expect(badge.className).toMatch(/amber/);
    const tooltip = screen.getByRole('tooltip');
    expect(tooltip).toHaveTextContent(/domain_rank_overview/i);
    expect(tooltip).toHaveTextContent(/filtered/i);

    api.assertPositiveCallBudget();
  });

  it('enforces N / 8 filter conditions counter on Ranked Keywords and Top Pages tabs and saves selected keywords', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
          schema: KeywordCountriesResponseSchema,
          body: mixedCountriesFixture,
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/ranked-keywords`,
          once: true,
          schema: RankedKeywordsPageSchema,
          body: {
            domain: 'acme.example.com',
            display_target: 'acme.example.com/blog',
            scope: 'subfolder',
            page: 1,
            page_size: 50,
            total_count: 2,
            has_more: false,
            keywords: [
              {
                keyword: 'b2b crm platform',
                item_type: 'ai_overview_reference',
                rank: 3,
                url: 'https://acme.example.com/blog/b2b-crm',
                relative_url: '/blog/b2b-crm',
                title: 'B2B CRM Platform Guide',
                search_volume: 4400,
                cpc: 12.5,
                competition: 0.78,
                keyword_difficulty: 62,
                intent: 'commercial',
                traffic: 840.4,
              },
              {
                keyword: 'enterprise erp workflow',
                item_type: 'organic',
                rank: 7,
                url: 'https://acme.example.com/blog/erp-workflow',
                relative_url: '/blog/erp-workflow',
                title: 'Enterprise ERP Workflow',
                search_volume: 1900,
                cpc: 8.2,
                competition: 0.54,
                keyword_difficulty: 48,
                intent: 'informational',
                traffic: 210.0,
              },
            ],
            fetched_at: '2026-11-30T10:10:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/saved-keywords`,
          status: 201,
          once: true,
          schema: SaveKeywordsResponseSchema,
          body: {
            saved_keyword_ids: ['aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'],
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/relevant-pages`,
          once: true,
          schema: RelevantPagesPageSchema,
          body: {
            domain: 'acme.example.com',
            display_target: 'acme.example.com/blog',
            scope: 'subfolder',
            page: 1,
            page_size: 50,
            total_count: 1,
            has_more: false,
            pages: [
              {
                page: 'https://acme.example.com/blog/b2b-crm',
                relative_path: '/blog/b2b-crm',
                organic_traffic: 3200,
                keywords: 145,
              },
            ],
            fetched_at: '2026-11-30T10:15:00Z',
            cache_hit: false,
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/domain`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Set subfolder target
    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com/blog');

    // Open Ranked Keywords collapsible filter panel -> 4 / 8 baseline
    await user.click(screen.getByTestId('rk-filters-toggle'));
    expect(screen.getByTestId('rk-condition-counter')).toHaveTextContent('4 / 8 filter conditions');
    const rkApplyBtn = screen.getByTestId('rk-apply-btn');
    expect(rkApplyBtn).toBeEnabled();

    // Add search (+2 -> 6/8) + include "crm, erp" (+2 -> 8/8, Apply enabled)
    await user.type(screen.getByLabelText(/search keyword or url/i), 'saas');
    await user.type(screen.getByLabelText(/include keywords/i), 'crm, erp');
    expect(screen.getByTestId('rk-condition-counter')).toHaveTextContent('8 / 8 filter conditions');
    expect(rkApplyBtn).toBeEnabled();

    // Add min_vol (+1 -> 9/8, Apply disabled)
    const minVolInput = screen.getByLabelText(/min vol/i);
    await user.type(minVolInput, '100');
    expect(screen.getByTestId('rk-condition-counter')).toHaveTextContent('9 / 8 filter conditions');
    expect(rkApplyBtn).toBeDisabled();

    // Clear min_vol -> back to 8/8, Apply enabled
    await user.clear(minVolInput);
    expect(screen.getByTestId('rk-condition-counter')).toHaveTextContent('8 / 8 filter conditions');
    expect(rkApplyBtn).toBeEnabled();

    // Select item-type pill ai_overview_reference & Apply
    await user.click(screen.getByTestId('rk-item-type-ai_overview_reference'));
    await user.click(rkApplyBtn);

    expect(await screen.findByText('b2b crm platform')).toBeInTheDocument();
    const rkReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/domain/ranked-keywords'));
    expect(rkReq?.body).toMatchObject({
      domain: 'acme.example.com/blog',
      scope: 'subfolder',
      item_types: expect.arrayContaining(['organic', 'ai_overview_reference']),
      search: 'saas',
      filters: { include: 'crm, erp' },
    });

    // Select first keyword row and Save to Keywords
    const rowCheckbox = screen.getByRole('checkbox', { name: /select b2b crm platform/i });
    await user.click(rowCheckbox);
    await user.click(screen.getByRole('button', { name: /save to keywords/i }));

    expect(await screen.findByTestId('rk-save-success')).toHaveTextContent(/saved 1 keyword/i);
    const saveReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/saved-keywords'));
    expect(saveReq?.body).toMatchObject({
      keywords: ['b2b crm platform'],
      location_code: 2840,
      language_code: 'en',
    });

    // Switch to Top Pages tab and test domain (2/8) & subfolder (4/8) baselines + >8 disable
    await user.click(screen.getByRole('tab', { name: /top pages/i }));
    await user.click(screen.getByTestId('tp-filters-toggle'));
    expect(screen.getByTestId('tp-condition-counter')).toHaveTextContent('4 / 8 filter conditions');

    await user.click(screen.getByRole('radio', { name: /exact host/i }));
    expect(screen.getByTestId('tp-condition-counter')).toHaveTextContent('2 / 8 filter conditions');

    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    expect(screen.getByTestId('tp-condition-counter')).toHaveTextContent('4 / 8 filter conditions');

    const tpApplyBtn = screen.getByTestId('tp-apply-btn');
    await user.type(screen.getByLabelText(/search page url/i), 'crm');
    await user.type(screen.getByLabelText(/include page urls/i), 'blog, docs, api, pricing');
    expect(screen.getByTestId('tp-condition-counter')).toHaveTextContent('9 / 8 filter conditions');
    expect(tpApplyBtn).toBeDisabled();

    await user.clear(screen.getByLabelText(/include page urls/i));
    await user.type(screen.getByLabelText(/include page urls/i), 'blog');
    expect(screen.getByTestId('tp-condition-counter')).toHaveTextContent('6 / 8 filter conditions');
    expect(tpApplyBtn).toBeEnabled();

    await user.click(tpApplyBtn);
    const tpPanel = screen.getByRole('tabpanel', { name: /top pages/i });
    expect(await within(tpPanel).findByText('/blog/b2b-crm')).toBeVisible();
    expect(within(tpPanel).getByText('3,200')).toBeVisible();
    expect(within(tpPanel).getByText('145')).toBeVisible();

    api.assertPositiveCallBudget();
  });

  it('runs SERP Competitors tab with pre-filled project exclusion, keyword count validation, sorting, and 402/503 error banners', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
          schema: KeywordCountriesResponseSchema,
          body: mixedCountriesFixture,
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`,
          once: true,
          schema: DomainEstimateResponseSchema,
          body: {
            estimate_only: true,
            estimate: {
              operation: 'labs.serp_competitors',
              provider: 'dataforseo',
              endpoint: '/v3/dataforseo_labs/google/serp_competitors/live',
              estimated_usd: 0.015,
              single_call_limit_usd: 2.0,
              daily_limit_usd: 10.0,
              today_spend_usd: 0.5,
              remaining_daily_usd: 9.5,
              would_exceed_single_call: false,
              would_exceed_daily: false,
            },
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`,
          once: true,
          schema: SerpCompetitorsResponseSchema,
          body: {
            competitors: [
              {
                domain: 'alpha-rival.example.org',
                keywords_count: 18,
                avg_position: 4.2,
                median_position: 3.5,
                rating: 82,
                visibility: 0.64,
                etv: 12400.5,
                relevant_serp_items: 22,
              },
              {
                domain: 'beta-rival.example.net',
                keywords_count: 32,
                avg_position: 2.1,
                median_position: 2.0,
                rating: 91,
                visibility: 0.88,
                etv: 29800.0,
                relevant_serp_items: 40,
              },
            ],
            cache_hit: false,
          },
        }),
        errorRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`,
          once: true,
          status: 402,
          error: {
            error: 'daily USD budget exceeded for labs.serp_competitors',
            code: 'BUDGET_EXCEEDED',
          },
        }),
        errorRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`,
          once: true,
          status: 503,
          error: {
            error: 'upstream DataForSEO Labs temporarily unavailable',
            code: 'UPSTREAM_UNAVAILABLE',
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/domain`]} />);

    expect(await screen.findByTestId('domain-route')).toBeInTheDocument();
    await user.click(screen.getByRole('tab', { name: /serp competitors/i }));

    // Exclude Domains pre-filled with active project domain
    const excludeInput = screen.getByLabelText(/exclude domains/i);
    await waitFor(() => expect(excludeInput).toHaveValue('acme.example.com'));

    // Empty keywords validation blocks submit with 0 network calls
    await user.click(screen.getByTestId('sc-submit-btn'));
    expect(await screen.findByTestId('sc-validation-error')).toHaveTextContent(/at least 1/i);
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`)).toBe(0);

    // Enter newline & comma separated keywords, toggle Include Subdomains and item-type pill
    const kwTextarea = screen.getByLabelText(/seed keywords/i);
    await user.type(kwTextarea, 'b2b crm, cloud erp{enter}sales automation');
    expect(screen.getByTestId('sc-keyword-count')).toHaveTextContent('3 / 100');

    await user.click(screen.getByTestId('sc-include-subdomains'));
    await user.click(screen.getByTestId('sc-item-type-featured_snippet'));

    // Pre-flight estimate
    await user.click(screen.getByTestId('sc-estimate-btn'));
    expect(await screen.findByTestId('sc-estimate-pill')).toHaveTextContent('$0.0150');

    // Submit & render table
    await user.click(screen.getByTestId('sc-submit-btn'));
    expect(await screen.findByText('alpha-rival.example.org')).toBeInTheDocument();
    expect(screen.getByText('beta-rival.example.net')).toBeInTheDocument();

    const compReqs = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/domain/serp-competitors'));
    expect(compReqs[1]?.body).toMatchObject({
      keywords: ['b2b crm', 'cloud erp', 'sales automation'],
      exclude_domains: ['acme.example.com'],
      include_subdomains: false,
      item_types: expect.arrayContaining(['organic', 'local_pack', 'featured_snippet']),
    });

    // Sort table by Avg Pos ascending (beta-rival 2.1 before alpha-rival 4.2) without extra network call
    await user.click(screen.getByRole('button', { name: /avg pos/i }));
    const tableBody = screen.getByTestId('sc-table-body');
    const sortedRows = within(tableBody).getAllByRole('row');
    expect(sortedRows[0]).toHaveTextContent('beta-rival.example.net');
    expect(sortedRows[1]).toHaveTextContent('alpha-rival.example.org');

    // 402 BUDGET_EXCEEDED error banner
    await user.click(screen.getByTestId('sc-submit-btn'));
    expect(await screen.findByTestId('sc-api-error')).toHaveTextContent('BUDGET_EXCEEDED');

    // 503 UPSTREAM_UNAVAILABLE error banner
    await user.click(screen.getByTestId('sc-submit-btn'));
    expect(await screen.findByTestId('sc-api-error')).toHaveTextContent('UPSTREAM_UNAVAILABLE');

    api.assertPositiveCallBudget();
  });

  it('hides Domain-wide badge when domain_wide is false and surfaces 402/503 and filter-range errors cleanly', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
          schema: KeywordCountriesResponseSchema,
          body: mixedCountriesFixture,
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/overview`,
          once: true,
          schema: DomainOverviewResponseSchema,
          body: {
            domain: 'acme.example.com',
            display_target: 'acme.example.com',
            scope: 'subdomains',
            domain_wide: false,
            organic_traffic: 92000,
            organic_keywords: 6400,
            has_data: true,
            fetched_at: '2026-11-30T10:20:00Z',
            cache_hit: true,
          },
        }),
        errorRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/overview`,
          once: true,
          status: 402,
          error: {
            error: 'daily budget exceeded for labs.domain_rank_overview',
            code: 'BUDGET_EXCEEDED',
          },
        }),
        errorRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/ranked-keywords`,
          once: true,
          status: 503,
          error: {
            error: 'upstream labs service unavailable',
            code: 'UPSTREAM_UNAVAILABLE',
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/domain`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Subdomains scope -> domain_wide: false -> no Domain-wide badge
    await user.click(screen.getByTestId('domain-analyze-btn'));
    expect(await screen.findByTestId('kpi-organic-traffic')).toHaveTextContent('92,000');
    expect(screen.queryByTestId('domain-wide-badge')).toBeNull();

    // Second Analyze hits 402 BUDGET_EXCEEDED
    await user.click(screen.getByTestId('domain-analyze-btn'));
    expect(await screen.findByTestId('domain-overview-error')).toHaveTextContent('BUDGET_EXCEEDED');

    // Invalid numeric range in Ranked Keywords filter panel disables Apply
    await user.click(screen.getByTestId('rk-filters-toggle'));
    const minKd = screen.getByLabelText(/min kd/i);
    const maxKd = screen.getByLabelText(/max kd/i);
    await user.type(minKd, '80');
    await user.type(maxKd, '20');
    expect(screen.getByTestId('rk-filter-validation-error')).toHaveTextContent(/must not exceed/i);
    expect(screen.getByTestId('rk-apply-btn')).toBeDisabled();

    // Clear invalid range and trigger 503 UPSTREAM_UNAVAILABLE on Ranked Keywords
    await user.clear(minKd);
    await user.clear(maxKd);
    await user.click(screen.getByTestId('rk-apply-btn'));
    expect(await screen.findByTestId('rk-api-error')).toHaveTextContent('UPSTREAM_UNAVAILABLE');

    api.assertPositiveCallBudget();
  });

  it('preserves loaded results, filter drafts, and SERP competitor inputs across tab switches without duplicate requests', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
          schema: KeywordCountriesResponseSchema,
          body: mixedCountriesFixture,
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/ranked-keywords`,
          once: true,
          schema: RankedKeywordsPageSchema,
          body: {
            domain: 'acme.example.com',
            display_target: 'acme.example.com',
            scope: 'subdomains',
            page: 1,
            page_size: 50,
            total_count: 1,
            has_more: false,
            keywords: [
              {
                keyword: 'saas workflow engine',
                item_type: 'featured_snippet',
                rank: 2,
                url: 'https://acme.example.com/workflow-engine',
                relative_url: '/workflow-engine',
                title: 'SaaS Workflow Engine',
                search_volume: 2900,
                cpc: 14.0,
                competition: 0.72,
                keyword_difficulty: 51,
                intent: 'commercial',
                traffic: 610.5,
              },
            ],
            fetched_at: '2026-11-30T11:00:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`,
          once: true,
          schema: SerpCompetitorsResponseSchema,
          body: {
            competitors: [
              {
                domain: 'rival-workflow.example.org',
                keywords_count: 14,
                avg_position: 3.1,
                median_position: 3.0,
                rating: 85,
                visibility: 0.74,
                etv: 19400,
                relevant_serp_items: 18,
              },
            ],
            cache_hit: false,
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/domain`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Verify ARIA tab <-> tabpanel linkage and visibility toggling via hidden attribute
    const rkTab = screen.getByRole('tab', { name: /ranked keywords/i });
    const tpTab = screen.getByRole('tab', { name: /top pages/i });
    const scTab = screen.getByRole('tab', { name: /serp competitors/i });
    expect(rkTab).toHaveAttribute('aria-controls', 'domain-tabpanel-ranked_keywords');
    expect(tpTab).toHaveAttribute('aria-controls', 'domain-tabpanel-top_pages');
    expect(scTab).toHaveAttribute('aria-controls', 'domain-tabpanel-serp_competitors');

    const rkPanel = screen.getByRole('tabpanel', { name: /ranked keywords/i });
    expect(rkPanel).toBeVisible();

    // Mutate Ranked Keywords filters + item-type pill and load results
    await user.click(screen.getByTestId('rk-filters-toggle'));
    await user.type(within(rkPanel).getByLabelText(/search keyword or url/i), 'workflow');
    await user.click(screen.getByTestId('rk-item-type-featured_snippet'));
    await user.click(screen.getByTestId('rk-apply-btn'));

    expect(await within(rkPanel).findByText('saas workflow engine')).toBeVisible();
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/domain/ranked-keywords`)).toBe(1);

    // Switch to SERP Competitors: Ranked Keywords panel becomes hidden, SERP panel becomes visible
    await user.click(scTab);
    expect(rkPanel).not.toBeVisible();
    const scPanel = screen.getByRole('tabpanel', { name: /serp competitors/i });
    expect(scPanel).toBeVisible();

    const kwTextarea = within(scPanel).getByLabelText(/seed keywords/i);
    const excludeInput = within(scPanel).getByLabelText(/exclude domains/i);
    await user.type(kwTextarea, 'b2b workflow, revops software');
    await user.clear(excludeInput);
    await user.type(excludeInput, 'acme.example.com, g2.com');
    await user.click(screen.getByTestId('sc-submit-btn'));

    expect(await within(scPanel).findByText('rival-workflow.example.org')).toBeVisible();
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`)).toBe(1);

    // Switch to Top Pages, then back to Ranked Keywords -> state and loaded results stay intact
    await user.click(tpTab);
    expect(scPanel).not.toBeVisible();
    expect(screen.getByRole('tabpanel', { name: /top pages/i })).toBeVisible();

    await user.click(rkTab);
    expect(rkPanel).toBeVisible();
    expect(within(rkPanel).getByLabelText(/search keyword or url/i)).toHaveValue('workflow');
    expect(screen.getByTestId('rk-item-type-featured_snippet')).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(within(rkPanel).getByText('saas workflow engine')).toBeVisible();
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/domain/ranked-keywords`)).toBe(1);

    // Switch back to SERP Competitors -> typed seeds, exclusions, and results stay intact
    await user.click(scTab);
    expect(scPanel).toBeVisible();
    expect(within(scPanel).getByLabelText(/seed keywords/i)).toHaveValue(
      'b2b workflow, revops software',
    );
    expect(within(scPanel).getByLabelText(/exclude domains/i)).toHaveValue(
      'acme.example.com, g2.com',
    );
    expect(within(scPanel).getByText('rival-workflow.example.org')).toBeVisible();
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/domain/serp-competitors`)).toBe(1);

    api.assertPositiveCallBudget();
  });

  it('shows a non-blocking US fallback warning when countries catalog fails and exposes aria-sort on Ranked Keywords and Top Pages headers', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        errorRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/keywords/countries`,
          status: 503,
          error: {
            error: 'countries catalog temporarily unavailable',
            code: 'UPSTREAM_UNAVAILABLE',
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/domain`]} />);

    expect(await screen.findByTestId('domain-route')).toBeInTheDocument();
    const fallbackNotice = await screen.findByTestId('labs-countries-fallback-notice');
    expect(fallbackNotice).toHaveAttribute('role', 'status');
    expect(fallbackNotice).toHaveTextContent(/United States/i);
    expect(screen.getByLabelText(/market/i)).toHaveValue('2840');
    expect(screen.getByTestId('domain-analyze-btn')).toBeEnabled();

    // Verify aria-sort on Ranked Keywords sortable headers (defaults to Traffic desc)
    const rkPanel = screen.getByRole('tabpanel', { name: /ranked keywords/i });
    const rkTrafficHeader = within(rkPanel).getByRole('columnheader', { name: /^traffic$/i });
    const rkRankHeader = within(rkPanel).getByRole('columnheader', { name: /^rank$/i });
    const rkVolHeader = within(rkPanel).getByRole('columnheader', { name: /^volume$/i });
    const rkKdHeader = within(rkPanel).getByRole('columnheader', { name: /^kd$/i });
    const rkCpcHeader = within(rkPanel).getByRole('columnheader', { name: /^cpc$/i });

    expect(rkTrafficHeader).toHaveAttribute('aria-sort', 'descending');
    expect(rkRankHeader).toHaveAttribute('aria-sort', 'none');
    expect(rkVolHeader).toHaveAttribute('aria-sort', 'none');
    expect(rkKdHeader).toHaveAttribute('aria-sort', 'none');
    expect(rkCpcHeader).toHaveAttribute('aria-sort', 'none');

    await user.click(within(rkRankHeader).getByRole('button', { name: /^rank$/i }));
    expect(rkRankHeader).toHaveAttribute('aria-sort', 'ascending');
    expect(rkTrafficHeader).toHaveAttribute('aria-sort', 'none');

    // Switch to Top Pages and verify aria-sort on sortable headers (defaults to Est. Traffic desc)
    await user.click(screen.getByRole('tab', { name: /top pages/i }));
    const tpPanel = screen.getByRole('tabpanel', { name: /top pages/i });
    const tpTrafficHeader = within(tpPanel).getByRole('columnheader', { name: /^est\. traffic$/i });
    const tpKeywordsHeader = within(tpPanel).getByRole('columnheader', { name: /^keywords$/i });

    expect(tpTrafficHeader).toHaveAttribute('aria-sort', 'descending');
    expect(tpKeywordsHeader).toHaveAttribute('aria-sort', 'none');

    await user.click(within(tpKeywordsHeader).getByRole('button', { name: /^keywords$/i }));
    expect(tpKeywordsHeader).toHaveAttribute('aria-sort', 'descending');
    expect(tpTrafficHeader).toHaveAttribute('aria-sort', 'none');

    api.assertPositiveCallBudget();
  });
});
