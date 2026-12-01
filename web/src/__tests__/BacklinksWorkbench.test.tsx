import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import {
  countBacklinksFilterConditions,
  countReferringDomainsFilterConditions,
  countTopPagesFilterConditions,
  serializeBacklinksCSV,
  validateBacklinksFilterDraft,
  validateBacklinksTarget,
  validateReferringDomainsFilterDraft,
  validateTopPagesFilterDraft,
} from '../features/backlinks/backlinksValidation';
import {
  BacklinkSnapshotsResponseSchema,
  BacklinksEstimateResponseSchema,
  BacklinksHistoryResponseSchema,
  BacklinksListResponseSchema,
  BacklinksSummaryResponseSchema,
  CaptureSnapshotResponseSchema,
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  ReferringDomainsResponseSchema,
  SessionResponseSchema,
  TopPagesResponseSchema,
  type BacklinkRow,
  type BacklinkSnapshot,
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

const betaProject: Project = {
  id: '33333333-3333-4333-8333-333333333333',
  name: 'Beta Analytics',
  brand_name: 'Beta SaaS',
  domain: 'beta.example.org',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:10:00Z',
  updated_at: '2026-11-24T10:10:00Z',
};

const sampleSnapshot: BacklinkSnapshot = {
  id: '99999999-9999-4999-8999-999999999999',
  project_id: acmeProject.id,
  domain: 'acme.example.com',
  rank: 68,
  backlinks: 14200,
  referring_domains: 520,
  broken_backlinks: 19,
  new_backlinks: 120,
  lost_backlinks: 35,
  new_referring_domains: 18,
  lost_referring_domains: 4,
  captured_at: '2026-11-29T08:00:00Z',
};

const sampleSubdomainsOverview = {
  overview: {
    target: 'acme.example.com',
    display_target: 'acme.example.com',
    scope: 'subdomains' as const,
    include_subdomains: true,
    path: '',
    has_data: true,
    summary: {
      rank: 72,
      backlinks: 18450,
      referring_domains: 640,
      referring_main_domains: 610,
      referring_pages: 9200,
      referring_ips: 590,
      referring_subnets: 540,
      broken_backlinks: 24,
      broken_pages: 6,
      spam_score: 11,
      first_seen: '2022-03-14T00:00:00Z',
      new_backlinks: 215,
      lost_backlinks: 42,
      new_referring_domains: 29,
      lost_referring_domains: 7,
    },
    trends: [
      { date: '2026-09-01', backlinks: 15200, referring_domains: 540, rank: 68 },
      { date: '2026-10-01', backlinks: 16900, referring_domains: 590, rank: 70 },
      { date: '2026-11-01', backlinks: 18450, referring_domains: 640, rank: 72 },
    ],
    new_lost_trends: [
      {
        date: '2026-09-01',
        new_backlinks: 140,
        lost_backlinks: 30,
        new_referring_domains: 15,
        lost_referring_domains: 4,
      },
      {
        date: '2026-10-01',
        new_backlinks: 180,
        lost_backlinks: 55,
        new_referring_domains: 22,
        lost_referring_domains: 6,
      },
      {
        date: '2026-11-01',
        new_backlinks: 215,
        lost_backlinks: 42,
        new_referring_domains: 29,
        lost_referring_domains: 7,
      },
    ],
    fetched_at: '2026-11-30T05:00:00Z',
    cache_hit: false,
  },
  cache_hit: false,
};

const sampleSubfolderOverview = {
  overview: {
    target: 'acme.example.com',
    display_target: 'acme.example.com/docs',
    scope: 'subfolder' as const,
    include_subdomains: false,
    path: '/docs',
    has_data: true,
    summary: {
      rank: null,
      backlinks: 3250,
      referring_domains: 215,
      referring_main_domains: null,
      referring_pages: null,
      referring_ips: null,
      referring_subnets: null,
      broken_backlinks: null,
      broken_pages: null,
      spam_score: null,
      first_seen: null,
      new_backlinks: null,
      lost_backlinks: null,
      new_referring_domains: null,
      lost_referring_domains: null,
    },
    trends: [],
    new_lost_trends: [],
    fetched_at: '2026-11-30T05:05:00Z',
    cache_hit: false,
  },
  cache_hit: false,
};

const sampleBacklinkRows: BacklinkRow[] = [
  {
    type: 'anchor',
    domain_from: 'partner.example.org',
    url_from: 'https://partner.example.org/b2b-saas-stack',
    url_to: 'https://acme.example.com/docs/api',
    domain_from_rank: 76,
    page_from_rank: 54,
    rank: 61,
    spam_score: 12,
    dofollow: true,
    anchor: 'Acme API guide',
    page_from_title: 'Modern B2B SaaS Stack',
    first_seen: '2026-06-01T00:00:00Z',
    last_seen: '2026-11-28T00:00:00Z',
    lost_date: null,
    is_new: false,
    is_lost: false,
    is_broken: false,
    rel_attributes: ['noopener'],
  },
  {
    type: 'anchor',
    domain_from: 'directory.example.net',
    url_from: 'https://directory.example.net/tools/acme',
    url_to: 'https://acme.example.com/docs/legacy',
    domain_from_rank: 42,
    page_from_rank: 28,
    rank: 31,
    spam_score: 48,
    dofollow: false,
    anchor: '=HYPERLINK("https://example.net","Click")',
    page_from_title: 'Legacy Tool Directory',
    first_seen: '2025-11-10T00:00:00Z',
    last_seen: '2026-10-12T00:00:00Z',
    lost_date: '2026-10-12T00:00:00Z',
    is_new: false,
    is_lost: true,
    is_broken: true,
    rel_attributes: ['ugc', 'sponsored'],
  },
];

function shellRoutes(
  projects: Project[] = [acmeProject, betaProject],
  extra: ApiRoute[] = [],
): ApiRoute[] {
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

describe('backlinksValidation helpers', () => {
  it('validates 4-scope targets identically to backend NormalizeTarget rules', () => {
    expect(validateBacklinksTarget('acme.example.com', 'subdomains')).toEqual({
      valid: true,
      error: null,
    });
    expect(validateBacklinksTarget('acme.example.com', 'domain')).toEqual({
      valid: true,
      error: null,
    });
    expect(validateBacklinksTarget('acme.example.com/docs', 'subfolder')).toEqual({
      valid: true,
      error: null,
    });
    expect(validateBacklinksTarget('https://www.acme.example.com/blog/post/', 'exact_url')).toEqual(
      {
        valid: true,
        error: null,
      },
    );

    const exactQuery = validateBacklinksTarget('https://acme.example.com/pricing?utm=1', 'exact_url');
    expect(exactQuery.valid).toBe(false);
    expect(exactQuery.error).toBe(
      'Remove the query string or fragment (? or #) to look up an exact page',
    );

    const exactHash = validateBacklinksTarget('https://acme.example.com/pricing#faq', 'exact_url');
    expect(exactHash.valid).toBe(false);
    expect(exactHash.error).toBe(
      'Remove the query string or fragment (? or #) to look up an exact page',
    );

    const bareSubfolder = validateBacklinksTarget('acme.example.com', 'subfolder');
    expect(bareSubfolder.valid).toBe(false);
    expect(bareSubfolder.error).toMatch(/non-root path/i);

    const rootSlashSubfolder = validateBacklinksTarget('https://acme.example.com/', 'subfolder');
    expect(rootSlashSubfolder.valid).toBe(false);

    expect(validateBacklinksTarget('127.0.0.1', 'subdomains').valid).toBe(false);
    expect(validateBacklinksTarget('u:p@example.com', 'subdomains').valid).toBe(false);
    expect(validateBacklinksTarget('acme.example.com:8443', 'subdomains').valid).toBe(false);
    expect(validateBacklinksTarget('', 'subdomains').valid).toBe(false);
  });

  it('computes exact DataForSEO filter condition slot budgets across all three tabs', () => {
    // Backlinks: subfolder = 4, hide_spam = 2
    expect(countBacklinksFilterConditions('subdomains', true, {})).toBe(2);
    expect(countBacklinksFilterConditions('subdomains', false, {})).toBe(0);
    expect(countBacklinksFilterConditions('subfolder', true, {})).toBe(6);
    expect(
      countBacklinksFilterConditions('subfolder', true, {
        link_type: 'dofollow',
        hide_lost: true,
        hide_broken: true,
      }),
    ).toBe(9);
    expect(
      countBacklinksFilterConditions('domain', false, {
        include: 'docs, blog',
        exclude: 'spam',
        min_domain_rank: 30,
        max_domain_rank: 90,
        domain_from: 'partner.example.org',
      }),
    ).toBe(6);

    // Referring domains: hide_spam = 1
    expect(countReferringDomainsFilterConditions(true, {})).toBe(1);
    expect(countReferringDomainsFilterConditions(false, {})).toBe(0);
    expect(
      countReferringDomainsFilterConditions(true, {
        include: 'saas, cloud',
        min_backlinks: 5,
        min_rank: 40,
      }),
    ).toBe(5);

    // Top pages: subfolder = 4
    expect(countTopPagesFilterConditions('subdomains', {})).toBe(0);
    expect(countTopPagesFilterConditions('subfolder', {})).toBe(4);
    expect(
      countTopPagesFilterConditions('subfolder', {
        include: 'api, pricing',
        min_backlinks: 10,
        min_referring_domains: 3,
        min_rank: 20,
      }),
    ).toBe(9);
  });

  it('serializes CSV per RFC 4180 and neutralizes formula injection prefixes including leading whitespace', () => {
    const csv = serializeBacklinksCSV([
      {
        ...sampleBacklinkRows[1]!,
        anchor: '=HYPERLINK("https://example.net","Click")',
      },
      {
        ...sampleBacklinkRows[0]!,
        anchor: '+cmd|\' /C calc\'!A0',
        url_from: 'https://partner.example.org/path?a=1,2',
      },
      {
        ...sampleBacklinkRows[0]!,
        anchor: '  =1+1',
      },
      {
        ...sampleBacklinkRows[0]!,
        anchor: '@SUM(A1:A2)',
      },
      {
        ...sampleBacklinkRows[0]!,
        anchor: '-2+3',
      },
      {
        ...sampleBacklinkRows[0]!,
        anchor: '\t=2+2',
      },
    ]);

    const lines = csv.split('\r\n');
    expect(lines[0]).toContain('domain_from,url_from,url_to,anchor');
    expect(lines[1]).toContain('"\'=HYPERLINK(""https://example.net"",""Click"")"');
    expect(lines[2]).toContain("'+cmd|' /C calc'!A0");
    expect(lines[2]).toContain('"https://partner.example.org/path?a=1,2"');
    expect(lines[3]).toContain("'  =1+1");
    expect(lines[4]).toContain("'@SUM(A1:A2)");
    expect(lines[5]).toContain("'-2+3");
    expect(lines[6]).toContain("'\t=2+2");
  });

  it('validates numeric filter drafts and min/max bounds across Backlinks, Referring Domains, and Top Pages', () => {
    const emptyBacklinks = validateBacklinksFilterDraft({
      include: '',
      exclude: '',
      minDomainRank: '',
      maxDomainRank: '',
      minLinkAuthority: '',
      maxLinkAuthority: '',
      minSpamScore: '',
      maxSpamScore: '',
      linkType: '',
      hideLost: false,
      hideBroken: false,
      domainFrom: '',
    });
    expect(emptyBacklinks.valid).toBe(true);
    expect(emptyBacklinks.errors).toEqual([]);
    expect(emptyBacklinks.filters).toEqual({});

    const validBacklinks = validateBacklinksFilterDraft({
      include: 'docs',
      exclude: '',
      minDomainRank: '0',
      maxDomainRank: '100',
      minLinkAuthority: '40',
      maxLinkAuthority: '40',
      minSpamScore: '0',
      maxSpamScore: '25',
      linkType: 'dofollow',
      hideLost: false,
      hideBroken: false,
      domainFrom: '',
    });
    expect(validBacklinks.valid).toBe(true);
    expect(validBacklinks.filters).toMatchObject({
      include: 'docs',
      min_domain_rank: 0,
      max_domain_rank: 100,
      min_link_authority: 40,
      max_link_authority: 40,
      min_spam_score: 0,
      max_spam_score: 25,
      link_type: 'dofollow',
    });

    const invalidBacklinks = validateBacklinksFilterDraft({
      include: '',
      exclude: '',
      minDomainRank: '150',
      maxDomainRank: '50.5',
      minLinkAuthority: '80',
      maxLinkAuthority: '20',
      minSpamScore: '-1',
      maxSpamScore: '1e2',
      linkType: '',
      hideLost: false,
      hideBroken: false,
      domainFrom: '',
    });
    expect(invalidBacklinks.valid).toBe(false);
    expect(invalidBacklinks.errors.length).toBeGreaterThanOrEqual(5);
    expect(invalidBacklinks.errors.some((e) => /Min DR.*0.*100/i.test(e))).toBe(true);
    expect(invalidBacklinks.errors.some((e) => /Max DR.*integer/i.test(e))).toBe(true);
    expect(invalidBacklinks.errors.some((e) => /Min Rank.*must not exceed.*Max Rank/i.test(e))).toBe(true);
    expect(invalidBacklinks.errors.some((e) => /Min Spam.*0.*100/i.test(e))).toBe(true);
    expect(invalidBacklinks.errors.some((e) => /Max Spam.*integer/i.test(e))).toBe(true);

    const invalidDomains = validateReferringDomainsFilterDraft({
      include: '',
      exclude: '',
      minBacklinks: '50',
      maxBacklinks: '10',
      minRank: '-2',
      maxRank: '101',
      minSpamScore: '60',
      maxSpamScore: '20',
    });
    expect(invalidDomains.valid).toBe(false);
    expect(invalidDomains.errors.some((e) => /Min Backlinks.*must not exceed.*Max Backlinks/i.test(e))).toBe(true);
    expect(invalidDomains.errors.some((e) => /Min Rank.*0.*100/i.test(e))).toBe(true);
    expect(invalidDomains.errors.some((e) => /Max Rank.*0.*100/i.test(e))).toBe(true);
    expect(invalidDomains.errors.some((e) => /Min Spam.*must not exceed.*Max Spam/i.test(e))).toBe(true);

    const invalidTopPages = validateTopPagesFilterDraft({
      include: '',
      exclude: '',
      minBacklinks: '-5',
      maxBacklinks: '',
      minReferringDomains: '25',
      maxReferringDomains: '5',
      minRank: 'abc',
      maxRank: '90',
    });
    expect(invalidTopPages.valid).toBe(false);
    expect(invalidTopPages.errors.some((e) => /Min Backlinks.*at least 0/i.test(e))).toBe(true);
    expect(invalidTopPages.errors.some((e) => /Min Domains.*must not exceed.*Max Domains/i.test(e))).toBe(true);
    expect(invalidTopPages.errors.some((e) => /Min Rank.*integer/i.test(e))).toBe(true);
  });
});

describe('BacklinksWorkbench (/projects/:projectId/backlinks)', () => {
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

  it('mounts with ONLY zero-cost GET .../backlinks/snapshots and zero paid POST requests', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject, betaProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [sampleSnapshot] },
        }),
      ]),
    );

    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    expect(await screen.findByRole('heading', { name: /backlinks intelligence/i })).toBeInTheDocument();
    const targetInput = screen.getByLabelText(/target domain or url/i);
    await waitFor(() => {
      expect(targetInput).toHaveValue('acme.example.com');
    });

    await waitFor(() => {
      expect(api.calls('GET', `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`)).toBe(1);
    });

    const paidCalls = api
      .requests()
      .filter((req) => req.method === 'POST' && req.url.includes('/backlinks/'));
    expect(paidCalls).toHaveLength(0);
    api.assertPositiveCallBudget();
  });

  it('validates exact_url ?/# and subfolder non-root path inline with zero network requests', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Exact URL with query string
    await user.click(screen.getByRole('radio', { name: /exact url/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'https://acme.example.com/pricing?utm=1');
    await user.click(screen.getByRole('button', { name: /analyze/i }));

    expect(await screen.findByTestId('target-validation-error')).toHaveTextContent(
      'Remove the query string or fragment (? or #) to look up an exact page',
    );

    // Exact URL with fragment
    await user.clear(targetInput);
    await user.type(targetInput, 'https://acme.example.com/pricing#faq');
    await user.click(screen.getByRole('button', { name: /estimate/i }));
    expect(screen.getByTestId('target-validation-error')).toHaveTextContent(
      'Remove the query string or fragment (? or #) to look up an exact page',
    );

    // Subfolder with bare host
    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com');
    await user.click(screen.getByRole('button', { name: /analyze/i }));
    expect(screen.getByTestId('target-validation-error')).toHaveTextContent(/non-root path/i);

    const paidCalls = api
      .requests()
      .filter((req) => req.method === 'POST' && req.url.includes('/backlinks/'));
    expect(paidCalls).toHaveLength(0);
    api.assertPositiveCallBudget();
  });

  it('shows pre-flight USD estimate pill, analyzes subdomains with 6 KPI cards + both SVG charts, and captures snapshot', async () => {
    const capturedSnapshot: BacklinkSnapshot = {
      ...sampleSnapshot,
      id: '88888888-8888-4888-8888-888888888888',
      rank: 72,
      backlinks: 18450,
      referring_domains: 640,
      captured_at: '2026-11-30T05:10:00Z',
    };

    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          once: true,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [sampleSnapshot] },
        }),
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [capturedSnapshot, sampleSnapshot] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/summary`,
          once: true,
          schema: BacklinksEstimateResponseSchema,
          body: {
            estimate_only: true,
            estimate: {
              operation: 'backlinks.summary',
              provider: 'dataforseo',
              endpoint: '/v3/backlinks/summary/live',
              estimated_usd: 0.0612,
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
          path: `/api/v1/projects/${acmeProject.id}/backlinks/summary`,
          once: true,
          schema: BacklinksSummaryResponseSchema,
          body: sampleSubdomainsOverview,
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          status: 201,
          once: true,
          schema: CaptureSnapshotResponseSchema,
          body: { snapshot: capturedSnapshot },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // 1. Pre-flight estimate pill
    await user.click(screen.getByRole('button', { name: /estimate/i }));
    const estimatePill = await screen.findByTestId('backlinks-estimate-pill');
    expect(estimatePill).toHaveTextContent('$0.0612');
    expect(estimatePill).toHaveTextContent('$9.50');

    const estimateReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/backlinks/summary'));
    expect(estimateReq?.body).toMatchObject({
      target: 'acme.example.com',
      scope: 'subdomains',
      estimate_only: true,
    });

    // 2. Analyze subdomains
    await user.click(screen.getByRole('button', { name: /analyze/i }));

    expect(await screen.findByTestId('kpi-rank')).toHaveTextContent('72');
    expect(screen.getByTestId('kpi-backlinks')).toHaveTextContent('18,450');
    expect(screen.getByTestId('kpi-referring-domains')).toHaveTextContent('640');
    expect(screen.getByTestId('kpi-broken-backlinks')).toHaveTextContent('24');
    expect(screen.getByTestId('kpi-spam-score')).toHaveTextContent('11');
    expect(screen.getByTestId('kpi-new-lost')).toHaveTextContent('+215');
    expect(screen.getByTestId('kpi-new-lost')).toHaveTextContent('-42');

    // Both pure-SVG charts rendered
    const trendChart = screen.getByRole('img', { name: /backlinks & referring domains/i });
    const newLostChart = screen.getByRole('img', { name: /new vs lost/i });
    expect(trendChart.tagName.toLowerCase()).toBe('svg');
    expect(newLostChart.tagName.toLowerCase()).toBe('svg');

    // 3. Capture Snapshot (POST 201)
    await user.click(screen.getByRole('button', { name: /capture snapshot/i }));
    expect(await screen.findByTestId('snapshot-captured-banner')).toHaveTextContent(
      /acme\.example\.com/i,
    );
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`)).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('renders subfolder overview banner and guards Referring Domains tab with zero fetches', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/summary`,
          once: true,
          schema: BacklinksSummaryResponseSchema,
          body: sampleSubfolderOverview,
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com/docs');
    await user.click(screen.getByRole('button', { name: /analyze/i }));

    const subfolderBanner = await screen.findByTestId('subfolder-overview-banner');
    expect(subfolderBanner).toHaveTextContent(/rank/i);
    expect(subfolderBanner).toHaveTextContent(/filtered backlink totals/i);
    expect(screen.getByTestId('kpi-backlinks')).toHaveTextContent('3,250');
    expect(screen.getByTestId('kpi-referring-domains')).toHaveTextContent('215');
    expect(screen.queryByRole('img', { name: /backlinks & referring domains/i })).toBeNull();

    // Switch to Referring Domains tab -> guidance empty state and 0 calls
    await user.click(screen.getByRole('tab', { name: /referring domains/i }));
    const emptyState = await screen.findByTestId('referring-domains-subfolder-empty');
    expect(emptyState).toHaveTextContent(/subfolder/i);
    expect(
      api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/referring-domains`),
    ).toBe(0);
    api.assertPositiveCallBudget();
  });

  it('enforces Backlinks tab mode/hide-spam/8-condition cap, renders badges, exports CSV, and shows 402 BUDGET_EXCEEDED', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/list`,
          once: true,
          schema: BacklinksListResponseSchema,
          body: {
            target: 'acme.example.com',
            display_target: 'acme.example.com/docs',
            scope: 'subfolder',
            mode: 'as_is',
            status: 'live',
            hide_spam: false,
            rows: sampleBacklinkRows,
            total_count: 2,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:15:00Z',
            cache_hit: false,
          },
        }),
        errorRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/list`,
          once: true,
          status: 402,
          error: {
            error: 'budget exceeded (daily) for backlinks.rows: estimated $0.0258 exceeds remaining $0.0100',
            code: 'BUDGET_EXCEEDED',
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Default subdomains + hide_spam ON -> 2 / 8 conditions
    expect(screen.getByTestId('backlinks-condition-counter')).toHaveTextContent('2 / 8 conditions');
    const hideSpamSwitch = screen.getByRole('switch', { name: /hide spam/i });
    expect(hideSpamSwitch).toHaveAttribute('aria-checked', 'true');

    // Switch to subfolder with non-root path -> 4 + 2 = 6 / 8
    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com/docs');
    expect(screen.getByTestId('backlinks-condition-counter')).toHaveTextContent('6 / 8 conditions');

    // Toggle All links mode
    await user.click(screen.getByRole('button', { name: /all links/i }));
    expect(screen.getByRole('button', { name: /all links/i })).toHaveAttribute(
      'aria-pressed',
      'true',
    );

    // Add 3 filters -> 6 + 3 = 9 / 8 -> Apply button disabled
    await user.selectOptions(screen.getByLabelText(/link type/i), 'dofollow');
    await user.click(screen.getByLabelText(/hide lost/i));
    await user.click(screen.getByLabelText(/hide broken/i));

    expect(screen.getByTestId('backlinks-condition-counter')).toHaveTextContent('9 / 8 conditions');
    const applyBtn = screen.getByTestId('backlinks-apply-btn');
    expect(applyBtn).toBeDisabled();

    // Turning Hide Spam OFF drops counter from 9 -> 7 / 8 and re-enables Apply
    await user.click(hideSpamSwitch);
    expect(screen.getByTestId('backlinks-condition-counter')).toHaveTextContent('7 / 8 conditions');
    expect(applyBtn).toBeEnabled();

    await user.click(applyBtn);

    // Verify rendered rows and badges inside the results table
    expect(await screen.findByText('partner.example.org')).toBeInTheDocument();
    const table = screen.getByRole('table');
    expect(within(table).getByText('directory.example.net')).toBeInTheDocument();
    expect(within(table).getByText('Dofollow')).toBeInTheDocument();
    expect(within(table).getByText('Nofollow')).toBeInTheDocument();
    expect(within(table).getByText('Lost')).toBeInTheDocument();
    expect(within(table).getByText('Broken')).toBeInTheDocument();
    expect(within(table).getByText(/Spam: 12/i)).toBeInTheDocument();
    expect(within(table).getByText(/Spam: 48/i)).toBeInTheDocument();
    expect(within(table).getByText('noopener')).toBeInTheDocument();
    expect(within(table).getByText('ugc')).toBeInTheDocument();
    expect(within(table).getByText('sponsored')).toBeInTheDocument();

    // Verify CSV export button is enabled and triggers formula-neutralized Blob download
    const exportBtn = screen.getByTestId('backlinks-export-csv-btn');
    expect(exportBtn).toBeEnabled();
    const capturedBlobs: Blob[] = [];
    const origCreateObjectURL = URL.createObjectURL;
    const origRevokeObjectURL = URL.revokeObjectURL;
    const createObjectUrlSpy = vi.fn((blob: Blob | MediaSource) => {
      if (blob instanceof Blob) {
        capturedBlobs.push(blob);
      }
      return 'blob:backlinks-export';
    });
    const revokeObjectUrlSpy = vi.fn();
    URL.createObjectURL = createObjectUrlSpy;
    URL.revokeObjectURL = revokeObjectUrlSpy;
    const anchorClickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    try {
      await user.click(exportBtn);
      expect(createObjectUrlSpy).toHaveBeenCalledTimes(1);
      expect(anchorClickSpy).toHaveBeenCalledTimes(1);
      expect(revokeObjectUrlSpy).toHaveBeenCalledWith('blob:backlinks-export');
      expect(capturedBlobs).toHaveLength(1);
      const exportedText = await capturedBlobs[0]!.text();
      expect(exportedText).toContain('"\'=HYPERLINK(""https://example.net"",""Click"")"');
      expect(exportedText).not.toContain(',"=HYPERLINK');
    } finally {
      URL.createObjectURL = origCreateObjectURL;
      URL.revokeObjectURL = origRevokeObjectURL;
      anchorClickSpy.mockRestore();
    }

    // Second Apply triggers 402 BUDGET_EXCEEDED error banner
    await user.click(applyBtn);
    const errBanner = await screen.findByTestId('backlinks-list-error');
    expect(errBanner).toHaveAttribute('role', 'alert');
    expect(errBanner).toHaveTextContent(/BUDGET_EXCEEDED/);
    expect(errBanner).toHaveTextContent(/budget exceeded/i);
    api.assertPositiveCallBudget();
  });

  it('supports Referring Domains Hide Spam (1/8) and expandable row calling POST .../backlinks/list with filters.domain_from', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/referring-domains`,
          once: true,
          schema: ReferringDomainsResponseSchema,
          body: {
            target: 'acme.example.com',
            display_target: 'acme.example.com',
            scope: 'subdomains',
            hide_spam: true,
            rows: [
              {
                domain: 'partner.example.org',
                rank: 76,
                backlinks: 14,
                referring_pages: 9,
                spam_score: 8,
                broken_backlinks: 1,
                first_seen: '2025-08-01T00:00:00Z',
              },
            ],
            total_count: 1,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:20:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/list`,
          once: true,
          schema: BacklinksListResponseSchema,
          body: {
            target: 'acme.example.com',
            display_target: 'acme.example.com',
            scope: 'subdomains',
            mode: 'as_is',
            status: 'live',
            hide_spam: true,
            rows: [sampleBacklinkRows[0]!],
            total_count: 1,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:21:00Z',
            cache_hit: false,
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    await user.click(screen.getByRole('tab', { name: /referring domains/i }));
    expect(screen.getByTestId('domains-condition-counter')).toHaveTextContent('1 / 8 conditions');

    await user.click(screen.getByTestId('domains-apply-btn'));
    expect(await screen.findByText('partner.example.org')).toBeInTheDocument();

    // Expand referring domain row -> fetches POST .../backlinks/list with filters.domain_from
    await user.click(
      screen.getByRole('button', { name: /inspect backlinks from partner\.example\.org/i }),
    );
    expect(await screen.findByText(/Acme API guide/)).toBeInTheDocument();

    const listReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/backlinks/list'));
    expect(listReq?.body).toMatchObject({
      target: 'acme.example.com',
      scope: 'subdomains',
      filters: { domain_from: 'partner.example.org' },
    });
    api.assertPositiveCallBudget();
  });

  it('supports Top Pages subfolder 4/8 counter and Snapshots & History zero-cost snapshots + on-demand history fetch', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [sampleSnapshot] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/pages`,
          once: true,
          schema: TopPagesResponseSchema,
          body: {
            target: 'acme.example.com',
            display_target: 'acme.example.com/docs',
            scope: 'subfolder',
            rows: [
              {
                url: 'https://acme.example.com/docs/api',
                rank: 64,
                backlinks: 420,
                referring_domains: 85,
                broken_backlinks: 2,
              },
            ],
            total_count: 1,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:25:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/history`,
          once: true,
          schema: BacklinksHistoryResponseSchema,
          body: {
            target: 'acme.example.com',
            scope: 'subdomains',
            date_from: '2026-01-01',
            date_to: '2026-11-29',
            rows: [
              {
                date: '2026-10-01',
                rank: 70,
                backlinks: 16900,
                referring_domains: 590,
                new_backlinks: 180,
                lost_backlinks: 55,
                new_referring_domains: 22,
                lost_referring_domains: 6,
              },
            ],
            fetched_at: '2026-11-30T05:26:00Z',
            cache_hit: false,
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // Top Pages under subfolder -> 4 / 8 conditions
    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com/docs');

    await user.click(screen.getByRole('tab', { name: /top pages/i }));
    expect(screen.getByTestId('top-pages-condition-counter')).toHaveTextContent('4 / 8 conditions');

    await user.click(screen.getByTestId('top-pages-apply-btn'));
    expect(await screen.findByText('https://acme.example.com/docs/api')).toBeInTheDocument();

    // Switch back to subdomains and inspect Snapshots & History
    await user.click(screen.getByRole('radio', { name: /domain \+ subdomains/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com');

    await user.click(screen.getByRole('tab', { name: /snapshots & history/i }));
    const snapshotsSection = await screen.findByTestId('saved-snapshots-section');
    expect(within(snapshotsSection).getByText('acme.example.com')).toBeInTheDocument();
    expect(within(snapshotsSection).getByText('14,200')).toBeInTheDocument();
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/history`)).toBe(0);

    // On-demand history date-range fetch
    const fromInput = screen.getByLabelText(/from date/i);
    const toInput = screen.getByLabelText(/to date/i);
    await user.clear(fromInput);
    await user.type(fromInput, '2026-01-01');
    await user.clear(toInput);
    await user.type(toInput, '2026-11-29');
    await user.click(screen.getByTestId('fetch-history-btn'));

    expect(await screen.findByText('2026-10-01')).toBeInTheDocument();
    const historyReq = api
      .requests()
      .find((r) => r.method === 'POST' && r.url.endsWith('/backlinks/history'));
    expect(historyReq?.body).toMatchObject({
      target: 'acme.example.com',
      scope: 'subdomains',
      date_from: '2026-01-01',
      date_to: '2026-11-29',
    });
    api.assertPositiveCallBudget();
  });

  it('resets transient fetched state cleanly when switching projects via AppShell without paid calls', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject, betaProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [sampleSnapshot] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/summary`,
          once: true,
          schema: BacklinksSummaryResponseSchema,
          body: sampleSubdomainsOverview,
        }),
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${betaProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    await user.click(screen.getByRole('button', { name: /analyze/i }));
    expect(await screen.findByTestId('kpi-backlinks')).toHaveTextContent('18,450');

    // Switch active project to Beta via AppShell switcher
    const switcher = screen.getByTestId('project-switcher');
    await user.selectOptions(switcher, betaProject.id);

    await waitFor(() => {
      expect(screen.getByLabelText(/target domain or url/i)).toHaveValue('beta.example.org');
    });
    // Acme's fetched KPIs must NOT leak into Beta's workbench
    expect(screen.queryByTestId('kpi-backlinks')).toBeNull();
    expect(api.calls('GET', `/api/v1/projects/${betaProject.id}/backlinks/snapshots`)).toBe(1);
    const betaPaidCalls = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.includes(`/projects/${betaProject.id}/backlinks/`));
    expect(betaPaidCalls).toHaveLength(0);
    api.assertPositiveCallBudget();
  });

  it('rejects out-of-range, non-integer, and inverted numeric filter drafts with role="alert" and 0 paid POST calls across paginated tabs', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // 1. Backlinks tab: out-of-range, float, negative, inverted bounds
    const blApply = screen.getByTestId('backlinks-apply-btn');
    const minDr = screen.getByLabelText(/min dr/i);
    const minRank = screen.getByLabelText(/min rank/i);
    const maxRank = screen.getByLabelText(/max rank/i);

    await user.type(minDr, '150');
    let blAlert = await screen.findByTestId('backlinks-filter-validation-error');
    expect(blAlert).toHaveAttribute('role', 'alert');
    expect(blAlert).toHaveTextContent(/min dr/i);
    expect(blApply).toBeDisabled();

    await user.clear(minDr);
    await user.type(minDr, '50.5');
    blAlert = screen.getByTestId('backlinks-filter-validation-error');
    expect(blAlert).toHaveAttribute('role', 'alert');
    expect(blAlert).toHaveTextContent(/integer/i);
    expect(blApply).toBeDisabled();

    await user.clear(minDr);
    await user.type(minDr, '-1');
    blAlert = screen.getByTestId('backlinks-filter-validation-error');
    expect(blAlert).toHaveAttribute('role', 'alert');
    expect(blApply).toBeDisabled();

    await user.clear(minDr);
    await user.type(minRank, '80');
    await user.type(maxRank, '20');
    blAlert = screen.getByTestId('backlinks-filter-validation-error');
    expect(blAlert).toHaveAttribute('role', 'alert');
    expect(blAlert).toHaveTextContent(/must not exceed/i);
    expect(blApply).toBeDisabled();

    // Fixing inverted bounds clears alert and re-enables Apply without fetching
    await user.clear(maxRank);
    await user.type(maxRank, '90');
    expect(screen.queryByTestId('backlinks-filter-validation-error')).toBeNull();
    expect(blApply).toBeEnabled();

    // 2. Referring Domains tab: inverted backlinks range & out-of-range spam score
    await user.click(screen.getByRole('tab', { name: /referring domains/i }));
    const rdApply = screen.getByTestId('domains-apply-btn');
    await user.type(screen.getByLabelText(/min backlinks/i), '50');
    await user.type(screen.getByLabelText(/max backlinks/i), '10');
    const rdAlert = await screen.findByTestId('domains-filter-validation-error');
    expect(rdAlert).toHaveAttribute('role', 'alert');
    expect(rdAlert).toHaveTextContent(/must not exceed/i);
    expect(rdApply).toBeDisabled();

    // 3. Top Pages tab: negative min domains & inverted rank
    await user.click(screen.getByRole('tab', { name: /top pages/i }));
    const tpApply = screen.getByTestId('top-pages-apply-btn');
    await user.type(screen.getByLabelText(/min domains/i), '-5');
    const tpAlert = await screen.findByTestId('top-pages-filter-validation-error');
    expect(tpAlert).toHaveAttribute('role', 'alert');
    expect(tpAlert).toHaveTextContent(/min domains/i);
    expect(tpApply).toBeDisabled();

    const paidCalls = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.includes('/backlinks/'));
    expect(paidCalls).toHaveLength(0);
    api.assertPositiveCallBudget();
  });

  it('labels loaded result target/scope, flags stale top-bar changes without auto-fetching, and shows over-budget alerts on Referring Domains and Top Pages', async () => {
    const api = mockApiRoutes(
      shellRoutes([acmeProject], [
        okRoute({
          method: 'GET',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/snapshots`,
          schema: BacklinkSnapshotsResponseSchema,
          body: { snapshots: [] },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/list`,
          once: true,
          schema: BacklinksListResponseSchema,
          body: {
            target: 'acme.example.com',
            display_target: 'acme.example.com',
            scope: 'subdomains',
            mode: 'one_per_domain',
            status: 'live',
            hide_spam: true,
            rows: [sampleBacklinkRows[0]!],
            total_count: 1,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:30:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/referring-domains`,
          once: true,
          schema: ReferringDomainsResponseSchema,
          body: {
            target: 'competitor.example.org',
            display_target: 'competitor.example.org',
            scope: 'subdomains',
            hide_spam: true,
            rows: [
              {
                domain: 'partner.example.org',
                rank: 76,
                backlinks: 14,
                referring_pages: 9,
                spam_score: 8,
                broken_backlinks: 1,
                first_seen: '2025-08-01T00:00:00Z',
              },
            ],
            total_count: 1,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:31:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/pages`,
          once: true,
          schema: TopPagesResponseSchema,
          body: {
            target: 'acme.example.com',
            display_target: 'acme.example.com/docs',
            scope: 'subfolder',
            rows: [
              {
                url: 'https://acme.example.com/docs/api',
                rank: 64,
                backlinks: 420,
                referring_domains: 85,
                broken_backlinks: 2,
              },
            ],
            total_count: 1,
            has_more: false,
            page: 1,
            page_size: 50,
            fetched_at: '2026-11-30T05:32:00Z',
            cache_hit: false,
          },
        }),
        okRoute({
          method: 'POST',
          path: `/api/v1/projects/${acmeProject.id}/backlinks/history`,
          once: true,
          schema: BacklinksHistoryResponseSchema,
          body: {
            target: 'acme.example.com',
            scope: 'subdomains',
            date_from: '2026-01-01',
            date_to: '2026-11-29',
            rows: [
              {
                date: '2026-10-01',
                rank: 70,
                backlinks: 16900,
                referring_domains: 590,
                new_backlinks: 180,
                lost_backlinks: 55,
                new_referring_domains: 22,
                lost_referring_domains: 6,
              },
            ],
            fetched_at: '2026-11-30T05:33:00Z',
            cache_hit: false,
          },
        }),
      ]),
    );

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/backlinks`]} />);

    const targetInput = await screen.findByLabelText(/target domain or url/i);
    await waitFor(() => expect(targetInput).toHaveValue('acme.example.com'));

    // 1. Backlinks tab header & stale notice
    await user.click(screen.getByTestId('backlinks-apply-btn'));
    const blTargetHeader = await screen.findByTestId('backlinks-result-target');
    expect(blTargetHeader).toHaveTextContent(/acme\.example\.com/);
    expect(blTargetHeader).toHaveTextContent(/subdomains/);
    expect(screen.queryByTestId('backlinks-stale-notice')).toBeNull();

    await user.clear(targetInput);
    await user.type(targetInput, 'competitor.example.org');
    expect(screen.getByTestId('backlinks-stale-notice')).toHaveTextContent(/changed above/i);
    expect(screen.getByTestId('backlinks-result-target')).toHaveTextContent(/acme\.example\.com/);
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/list`)).toBe(1);

    // 2. Referring Domains tab header, stale notice, and over-budget role="alert"
    await user.click(screen.getByRole('tab', { name: /referring domains/i }));
    await user.click(screen.getByTestId('domains-apply-btn'));
    const rdTargetHeader = await screen.findByTestId('domains-result-target');
    expect(rdTargetHeader).toHaveTextContent(/competitor\.example\.org/);
    expect(rdTargetHeader).toHaveTextContent(/subdomains/);
    expect(screen.queryByTestId('domains-stale-notice')).toBeNull();

    await user.clear(targetInput);
    await user.type(targetInput, 'other.example.net');
    expect(screen.getByTestId('domains-stale-notice')).toHaveTextContent(/changed above/i);
    expect(
      api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/referring-domains`),
    ).toBe(1);

    // Push Referring Domains over 8 conditions (1 hide_spam + 8 include terms = 9 / 8)
    await user.type(screen.getByLabelText(/include domains/i), 'a,b,c,d,e,f,g,h');
    expect(screen.getByTestId('domains-condition-counter')).toHaveTextContent('9 / 8 conditions');
    const rdBudgetAlert = screen.getByTestId('domains-budget-error');
    expect(rdBudgetAlert).toHaveAttribute('role', 'alert');
    expect(rdBudgetAlert).toHaveTextContent(/9 \/ 8/);
    expect(screen.getByTestId('domains-apply-btn')).toBeDisabled();

    // 3. Top Pages tab header, stale notice, and over-budget role="alert"
    await user.click(screen.getByRole('radio', { name: /subfolder/i }));
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com/docs');
    await user.click(screen.getByRole('tab', { name: /top pages/i }));
    await user.click(screen.getByTestId('top-pages-apply-btn'));
    const tpTargetHeader = await screen.findByTestId('top-pages-result-target');
    expect(tpTargetHeader).toHaveTextContent(/acme\.example\.com\/docs/);
    expect(tpTargetHeader).toHaveTextContent(/subfolder/);
    expect(screen.queryByTestId('top-pages-stale-notice')).toBeNull();

    // Push Top Pages over 8 conditions (4 subfolder + 5 include terms = 9 / 8)
    await user.type(screen.getByLabelText(/include urls/i), 'a,b,c,d,e');
    expect(screen.getByTestId('top-pages-condition-counter')).toHaveTextContent('9 / 8 conditions');
    const tpBudgetAlert = screen.getByTestId('top-pages-budget-error');
    expect(tpBudgetAlert).toHaveAttribute('role', 'alert');
    expect(tpBudgetAlert).toHaveTextContent(/9 \/ 8/);
    expect(screen.getByTestId('top-pages-apply-btn')).toBeDisabled();

    // Changing scope surfaces stale notice without auto-fetching
    await user.click(screen.getByRole('radio', { name: /domain \+ subdomains/i }));
    expect(screen.getByTestId('top-pages-stale-notice')).toHaveTextContent(/changed above/i);
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/pages`)).toBe(1);

    // 4. Snapshots & History tab upstream history header & stale notice
    await user.clear(targetInput);
    await user.type(targetInput, 'acme.example.com');
    await user.click(screen.getByRole('tab', { name: /snapshots & history/i }));
    await user.click(screen.getByTestId('fetch-history-btn'));
    const histTargetHeader = await screen.findByTestId('history-result-target');
    expect(histTargetHeader).toHaveTextContent(/acme\.example\.com/);
    expect(histTargetHeader).toHaveTextContent(/subdomains/);
    expect(screen.queryByTestId('history-stale-notice')).toBeNull();

    await user.clear(targetInput);
    await user.type(targetInput, 'competitor.example.org');
    expect(screen.getByTestId('history-stale-notice')).toHaveTextContent(/changed above/i);
    expect(api.calls('POST', `/api/v1/projects/${acmeProject.id}/backlinks/history`)).toBe(1);

    api.assertPositiveCallBudget();
  });
});
