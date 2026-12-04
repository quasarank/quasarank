import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { z } from 'zod';
import { App } from '../App';
import {
  GoogleOAuthStartSchema,
  GoogleStatusSchema,
  IndexNowKeySchema,
  SearchOpportunitiesSchema,
} from '../features/first-party/api';
import {
  GA4BoundPropertySchema,
  GA4HealthReportSchema,
  GA4OverviewReportSchema,
  GA4PropertiesResponseSchema,
  GA4TabularReportSchema,
  type GA4ReportKind,
} from '../features/first-party/ga4/api';
import { GA4_REPORTS } from '../features/first-party/ga4/ga4Reports';
import { formatGA4Metric, formatGA4Period } from '../features/first-party/ga4/ga4Format';
import { googleConsentNavigator } from '../features/first-party/oauthReturn';
import {
  BudgetSummaryResponseSchema,
  HealthResponseSchema,
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  SessionResponseSchema,
  type Project,
} from '../lib/api';
import { errorRoute, mockApiRoutes, okRoute, type ApiRoute, type MockApi } from '../test/api-fixtures';

class MockEventSource {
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
  }

  addEventListener(): void {}

  removeEventListener(): void {}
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
  name: 'Beta Workflow',
  brand_name: 'Beta SaaS',
  domain: 'beta.example.org',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:10:00Z',
  updated_at: '2026-11-24T10:10:00Z',
};

const SITE_URL = 'sc-domain:acme.example.com';
const PROPERTY_ID = 'properties/123456';
const BASE = `/api/v1/projects/${acmeProject.id}`;

/** Copy that must never appear on a B2B GA4 surface. */
const RETAIL_COMMERCE = /purchase|revenue|transactions|e-?commerce|checkout|add to cart/i;

const REPORT_LABELS = [
  'Organic Overview',
  'Organic Landing Pages',
  'Page Performance',
  'Key Events',
  'Traffic Acquisition',
  'Measurement Health',
  'Site Search',
  'Audience',
];

type GoogleStatus = z.input<typeof GoogleStatusSchema>;
type Overview = z.input<typeof GA4OverviewReportSchema>;
type Tabular = z.input<typeof GA4TabularReportSchema>;
type Health = z.input<typeof GA4HealthReportSchema>;
type Opportunities = z.input<typeof SearchOpportunitiesSchema>;

function googleStatus(
  ga4: Partial<GoogleStatus['ga4']> = {},
  gsc: Partial<GoogleStatus['gsc']> = {},
): GoogleStatus {
  return {
    oauth_configured: true,
    gsc: {
      connected: true,
      auth_status: 'active',
      site_url: SITE_URL,
      account_email: 'owner@acme.example.com',
      last_error_code: null,
      ...gsc,
    },
    ga4: {
      connected: false,
      auth_status: null,
      property_id: null,
      property_display_name: null,
      property_time_zone: null,
      property_currency_code: null,
      account_email: null,
      last_error_code: null,
      ...ga4,
    },
  };
}

const ga4Bound = googleStatus({
  connected: true,
  auth_status: 'active',
  property_id: PROPERTY_ID,
  property_display_name: 'Acme Marketing Site',
  property_time_zone: 'America/New_York',
  property_currency_code: 'USD',
  account_email: 'owner@acme.example.com',
});

function shellRoutes(extra: ApiRoute[], projects: Project[] = [acmeProject]): ApiRoute[] {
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

function statusRoute(body: GoogleStatus, project: Project = acmeProject, once = false): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `/api/v1/projects/${project.id}/google/status`,
    once,
    schema: GoogleStatusSchema,
    body,
  });
}

function reportPath(kind: GA4ReportKind): string {
  return `${BASE}/ga4/reports/${kind}`;
}

function metadata(overrides: Partial<Tabular['report_metadata']> = {}): Tabular['report_metadata'] {
  return {
    data_loss_from_other_row: false,
    subject_to_thresholding: false,
    sampling: [],
    restricted_metrics: [],
    empty_reason: '',
    has_limited_data: false,
    ...overrides,
  };
}

function overviewReport(overrides: Partial<Overview> = {}): Overview {
  return {
    source: 'ga4',
    kind: 'organic_overview',
    request: {
      start_date: '2026-11-03',
      end_date: '2026-11-30',
      previous_start_date: '2026-10-06',
      previous_end_date: '2026-11-02',
      channel: 'organic_search',
      trend: 'daily',
    },
    current: { sessions: 1200, activeUsers: 900, engagedSessions: 700, engagementRate: 0.58, keyEvents: 40 },
    previous: { sessions: 1000, activeUsers: 800, engagedSessions: 600, engagementRate: 0.6, keyEvents: 32 },
    comparison: { sessions: 0.2, activeUsers: 0.125, engagedSessions: 0.1667, engagementRate: -0.033, keyEvents: 0.25 },
    trend: [
      { period: '20261129', metrics: { sessions: 40, activeUsers: 30, engagedSessions: 22, engagementRate: 0.55, keyEvents: 1 } },
      { period: '20261130', metrics: { sessions: 44, activeUsers: 33, engagedSessions: 25, engagementRate: 0.57, keyEvents: 2 } },
    ],
    diagnostics: [],
    report_metadata: metadata(),
    quota: null,
    warnings: [],
    ...overrides,
  };
}

function tabularReport(kind: Tabular['kind'], overrides: Partial<Tabular> = {}): Tabular {
  return {
    source: 'ga4',
    kind,
    request: {
      start_date: '2026-11-03',
      end_date: '2026-11-30',
      channel: kind === 'traffic_acquisition' || kind === 'site_search' ? 'all' : 'organic_search',
      include_date: false,
      compare_previous_period: false,
      limit: 100,
      offset: 0,
    },
    rows: [],
    row_count: 0,
    total_row_count: 0,
    page_info: { has_more: false, next_offset: null },
    report_metadata: metadata(),
    quota: null,
    warnings: [],
    ...overrides,
  };
}

function healthReport(overrides: Partial<Health> = {}): Health {
  return {
    source: 'ga4',
    kind: 'measurement_health',
    property_id: PROPERTY_ID,
    summary: {
      web_stream_count: 1,
      other_stream_count: 0,
      key_event_count: 0,
      custom_dimension_count: 1,
      custom_metric_count: 0,
      issue_count: 0,
    },
    issues: [],
    web_streams: [
      {
        name: 'properties/123456/dataStreams/1',
        display_name: 'acme.example.com',
        default_uri: 'https://acme.example.com',
        enhanced_measurement: { stream_enabled: true, site_search_enabled: false },
      },
    ],
    other_streams: [],
    key_events: [],
    custom_definitions: {
      dimensions: [{ parameter_name: 'plan_tier', display_name: 'Plan Tier', scope: 'EVENT' }],
      metrics: [],
    },
    warnings: [],
    ...overrides,
  };
}

function overviewRoute(body: Overview = overviewReport(), once = false): ApiRoute {
  return okRoute({
    method: 'POST',
    path: reportPath('organic_overview'),
    once,
    schema: GA4OverviewReportSchema,
    body,
  });
}

function tabularRoute(kind: Tabular['kind'], body: Tabular = tabularReport(kind), once = false): ApiRoute {
  return okRoute({ method: 'POST', path: reportPath(kind), once, schema: GA4TabularReportSchema, body });
}

function healthRoute(body: Health = healthReport(), once = false): ApiRoute {
  return okRoute({
    method: 'POST',
    path: reportPath('measurement_health'),
    once,
    schema: GA4HealthReportSchema,
    body,
  });
}

function allReportRoutes(): ApiRoute[] {
  return [
    overviewRoute(),
    tabularRoute('organic_landing_pages'),
    tabularRoute('page_performance'),
    tabularRoute('key_events'),
    tabularRoute('traffic_acquisition'),
    healthRoute(),
    tabularRoute('site_search'),
    tabularRoute('audience'),
  ];
}

function ga4Path(project: Project = acmeProject): string {
  return `/projects/${project.id}/search-performance?tab=ga4`;
}

function reportBodies(api: MockApi, kind: GA4ReportKind): unknown[] {
  return api
    .requests()
    .filter((request) => request.method === 'POST' && request.url.endsWith(`/ga4/reports/${kind}`))
    .map((request) => request.body);
}

async function selectReport(user: ReturnType<typeof userEvent.setup>, label: string) {
  const selector = await screen.findByRole('tablist', { name: 'GA4 reports' });
  await user.click(within(selector).getByRole('tab', { name: label }));
  await waitFor(() =>
    expect(within(selector).getByRole('tab', { name: label })).toHaveAttribute('aria-selected', 'true'),
  );
}

describe('GA4 workbench (GA4 tab, cross-source opportunities, property card)', () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    vi.stubGlobal('EventSource', MockEventSource);
  });

  afterEach(() => {
    cleanup();
    localStorage.clear();
    sessionStorage.clear();
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('keeps the Integrations nav, /status StatusShell, and switcher preservation for search-performance and integrations', async () => {
    const api = mockApiRoutes(
      shellRoutes(
        [
          statusRoute(googleStatus(), acmeProject),
          statusRoute(googleStatus(), betaProject),
          okRoute({
            method: 'GET',
            path: `/api/v1/projects/${acmeProject.id}/indexnow`,
            schema: IndexNowKeySchema,
            body: { domain: 'acme.example.com', key: null },
          }),
          okRoute({
            method: 'GET',
            path: `/api/v1/projects/${betaProject.id}/indexnow`,
            schema: IndexNowKeySchema,
            body: { domain: 'beta.example.org', key: null },
          }),
          okRoute({
            method: 'GET',
            path: '/api/v1/health',
            schema: HealthResponseSchema,
            body: {
              status: 'ok',
              service: 'quasarank',
              version: '0.1.0',
              db: 'ok',
              slots: { 'search.opportunity_scorer': 'local' },
            },
          }),
          okRoute({
            method: 'GET',
            path: '/api/v1/budget/summary',
            schema: BudgetSummaryResponseSchema,
            body: {
              utc_day: '2026-12-02',
              single_call_usd_limit: 2,
              daily_usd_limit: 10,
              today_spend_usd: 0,
              today_settled_usd: 0,
              today_reserved_usd: 0,
              remaining_daily_usd: 10,
              rolling_30d_spend_usd: 0,
              today_paid_call_count: 0,
              today_free_call_count: 0,
              providers: {
                dataforseo: { configured: false, mode: 'none' },
                openrouter: { configured: false, base_url: 'https://openrouter.example.com/api/v1', model: 'm' },
              },
              by_provider_30d: [],
              total_entries: 0,
              recent_entries: [],
            },
          }),
        ],
        [acmeProject, betaProject],
      ),
    );
    const user = userEvent.setup();

    const first = render(<App initialEntries={[ga4Path()]} />);
    const nav = await screen.findByRole('navigation', { name: /workspace navigation/i });
    await waitFor(() =>
      expect(within(nav).getByRole('link', { name: 'Integrations' })).toHaveAttribute(
        'href',
        `/projects/${acmeProject.id}/integrations`,
      ),
    );
    expect(within(nav).queryByRole('link', { name: /settings/i })).toBeNull();
    expect(await screen.findByRole('tab', { name: 'Google Analytics 4' })).toHaveAttribute(
      'aria-selected',
      'true',
    );
    const switcher = screen.getByTestId('project-switcher');
    await waitFor(() => expect(switcher).not.toBeDisabled());
    await user.selectOptions(switcher, betaProject.id);
    await waitFor(() =>
      expect(screen.getByTestId('search-performance-page')).toHaveAttribute('data-project-id', betaProject.id),
    );
    expect(screen.getByRole('tab', { name: 'Google Analytics 4' })).toHaveAttribute('aria-selected', 'true');
    first.unmount();

    const second = render(<App initialEntries={[`/projects/${acmeProject.id}/integrations`]} />);
    expect(await screen.findByTestId('integrations-page')).toHaveAttribute('data-project-id', acmeProject.id);
    const secondSwitcher = screen.getByTestId('project-switcher');
    await waitFor(() => expect(secondSwitcher).not.toBeDisabled());
    await user.selectOptions(secondSwitcher, betaProject.id);
    await waitFor(() =>
      expect(screen.getByTestId('integrations-page')).toHaveAttribute('data-project-id', betaProject.id),
    );
    second.unmount();

    render(<App initialEntries={['/status']} />);
    expect(await screen.findByTestId('health-status-badge')).toHaveTextContent('ok');
    api.assertPositiveCallBudget();
  });

  it('renders exactly 8 B2B GA4 reports with the channel toggle only on page_performance, key_events, and audience', async () => {
    expect(GA4_REPORTS.map((report) => report.label)).toEqual(REPORT_LABELS);
    const api = mockApiRoutes(shellRoutes([statusRoute(ga4Bound), ...allReportRoutes()]));
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);

    const selector = await screen.findByRole('tablist', { name: 'GA4 reports' });
    expect(within(selector).getAllByRole('tab').map((tab) => tab.textContent)).toEqual(REPORT_LABELS);

    const expectations: Record<string, 'toggle' | 'Organic Search' | 'All Channels' | 'none'> = {
      'Organic Overview': 'Organic Search',
      'Organic Landing Pages': 'Organic Search',
      'Page Performance': 'toggle',
      'Key Events': 'toggle',
      'Traffic Acquisition': 'All Channels',
      'Measurement Health': 'none',
      'Site Search': 'All Channels',
      Audience: 'toggle',
    };
    for (const label of REPORT_LABELS) {
      await selectReport(user, label);
      const expected = expectations[label] ?? 'none';
      const toggle = screen.queryByRole('radiogroup', { name: 'Channel' });
      const locked = screen.queryByTestId('ga4-channel-locked');
      if (expected === 'toggle') {
        expect(toggle, label).not.toBeNull();
        expect(locked, label).toBeNull();
      } else if (expected === 'none') {
        expect(toggle, label).toBeNull();
        expect(locked, label).toBeNull();
      } else {
        expect(toggle, label).toBeNull();
        expect(locked, label).toHaveTextContent(expected);
      }
    }
    expect(document.body.textContent ?? '').not.toMatch(RETAIL_COMMERCE);

    // Every kind was requested once, with a body that never names the kind;
    // the unpaged kinds never send limit or offset.
    for (const report of GA4_REPORTS) {
      const bodies = reportBodies(api, report.kind);
      expect(bodies, report.kind).toHaveLength(1);
      expect(bodies[0], report.kind).toBeTypeOf('object');
      expect(bodies[0], report.kind).not.toHaveProperty('kind');
    }
    for (const kind of ['organic_overview', 'measurement_health'] as const) {
      expect(reportBodies(api, kind)[0]).not.toHaveProperty('limit');
      expect(reportBodies(api, kind)[0]).not.toHaveProperty('offset');
    }
    expect(reportBodies(api, 'measurement_health')[0]).toEqual({});

    await selectReport(user, 'Audience');
    await user.click(within(screen.getByRole('radiogroup', { name: 'Channel' })).getByRole('radio', { name: 'All Channels' }));
    await waitFor(() => expect(reportBodies(api, 'audience')).toHaveLength(2));
    expect(reportBodies(api, 'audience')[1]).toMatchObject({ channel: 'all', breakdown: 'device' });
    api.assertPositiveCallBudget();
  });

  it('renders restricted metrics as Restricted (null) and absent comparison values as —', async () => {
    expect(formatGA4Metric({ keyEvents: null }, 'keyEvents')).toBe('Restricted (null)');
    expect(formatGA4Metric({ sessions: 4 }, 'keyEvents')).toBe('—');
    expect(formatGA4Metric(null, 'keyEvents')).toBe('—');
    expect(formatGA4Metric({ sessions: 1200 }, 'sessions')).toBe('1,200');

    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        overviewRoute(
          overviewReport({
            current: { sessions: 1200, activeUsers: 900, engagedSessions: 700, engagementRate: 0.58, keyEvents: null },
            comparison: { sessions: 0.2, activeUsers: 0.125, engagedSessions: 0.1667, engagementRate: -0.033, keyEvents: null },
            report_metadata: metadata({ restricted_metrics: ['keyEvents'], has_limited_data: true }),
          }),
        ),
        tabularRoute(
          'key_events',
          tabularReport('key_events', {
            request: {
              start_date: '2026-11-03',
              end_date: '2026-11-30',
              channel: 'organic_search',
              breakdown: 'event',
              include_date: false,
              compare_previous_period: true,
              limit: 100,
              offset: 0,
            },
            rows: [
              { dimensions: { eventName: 'demo_request' }, metrics: { keyEvents: 18, totalUsers: 15 } },
              { dimensions: { eventName: 'trial_signup' }, metrics: { keyEvents: null, totalUsers: 9 } },
            ],
            row_count: 2,
            total_row_count: 2,
            comparison: {
              previous_start_date: '2026-10-06',
              previous_end_date: '2026-11-02',
              rows: [
                {
                  key: { eventName: 'demo_request' },
                  current: { keyEvents: 18, totalUsers: 15 },
                  previous: null,
                  percent_change: { keyEvents: null, totalUsers: null },
                },
                {
                  key: { eventName: 'contact_sales' },
                  current: null,
                  previous: { keyEvents: 4, totalUsers: 4 },
                  percent_change: { keyEvents: null, totalUsers: null },
                },
              ],
            },
          }),
        ),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);

    const keyEventsCard = await screen.findByTestId('ga4-overview-metric-keyEvents');
    expect(within(keyEventsCard).getByTestId('ga4-overview-current')).toHaveTextContent('Restricted (null)');
    expect(within(keyEventsCard).getByTestId('ga4-overview-previous')).toHaveTextContent('32');
    expect(within(keyEventsCard).getByTestId('ga4-overview-change')).toHaveTextContent(/^—$/);
    const sessionsCard = screen.getByTestId('ga4-overview-metric-sessions');
    expect(within(sessionsCard).getByTestId('ga4-overview-change')).toHaveTextContent('+20.0%');

    await selectReport(user, 'Key Events');
    await user.click(screen.getByRole('checkbox', { name: 'Compare previous period' }));
    await waitFor(() => expect(reportBodies(api, 'key_events')).toHaveLength(2));
    expect(reportBodies(api, 'key_events')[1]).toEqual({
      channel: 'organic_search',
      breakdown: 'event',
      compare_previous_period: true,
    });

    const table = await screen.findByRole('table', { name: 'Key Events report' });
    const trialRow = within(table).getByText('trial_signup').closest('tr');
    expect(trialRow).not.toBeNull();
    expect(within(trialRow!).getByText('Restricted (null)')).toBeInTheDocument();
    expect(within(trialRow!).queryByText(/^0$/)).toBeNull();

    const comparison = screen.getByRole('table', { name: 'Key Events comparison' });
    const rows = within(comparison).getAllByTestId('ga4-comparison-row');
    expect(rows).toHaveLength(2);
    expect(within(rows[0]!).getByText('demo_request')).toBeInTheDocument();
    expect(within(rows[0]!).getAllByText('—').length).toBeGreaterThanOrEqual(4);
    expect(within(rows[1]!).getByText('contact_sales')).toBeInTheDocument();
    expect(within(rows[1]!).queryByText('Restricted (null)')).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('shows hasLimitedData, end_date_clamped, and comparison_incomplete banners', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        overviewRoute(
          overviewReport({
            warnings: ['end_date_clamped'],
            report_metadata: metadata({
              subject_to_thresholding: true,
              sampling: [{ samples_read_count: '1000', sampling_space_size: '5000' }],
              data_loss_from_other_row: true,
              restricted_metrics: ['keyEvents'],
              has_limited_data: true,
            }),
          }),
        ),
        tabularRoute('audience', tabularReport('audience', { warnings: ['comparison_incomplete'] })),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);

    const clamped = await screen.findByTestId('ga4-end-date-clamped');
    expect(clamped).toHaveTextContent('America/New_York');
    const limited = screen.getByTestId('ga4-limited-data');
    expect(limited).toHaveTextContent(/thresholding/i);
    expect(limited).toHaveTextContent(/sampl/i);
    expect(limited).toHaveTextContent('(other)');
    expect(limited).toHaveTextContent('keyEvents');
    expect(screen.queryByTestId('ga4-comparison-incomplete')).toBeNull();

    await selectReport(user, 'Audience');
    expect(await screen.findByTestId('ga4-comparison-incomplete')).toHaveTextContent(/1,000/);
    expect(screen.queryByTestId('ga4-limited-data')).toBeNull();
    expect(screen.queryByTestId('ga4-end-date-clamped')).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('renders site_search unknown vs none, source_medium diagnostics gated by diagnostic_coverage, measurement health issues, and key_events_sharp_decline', async () => {
    const referral = {
      code: 'internal_referral_traffic_detected',
      severity: 'warning',
      message: 'Sessions arrive from internal or self-referral hosts.',
      hosts: ['localhost:3000 / referral'],
    };
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        overviewRoute(
          overviewReport({
            diagnostics: [
              {
                code: 'key_events_sharp_decline',
                severity: 'warning',
                message: 'Organic key events fell by 50% or more against the previous period.',
              },
            ],
          }),
        ),
        tabularRoute(
          'site_search',
          tabularReport('site_search', {
            site_search_activity: { status: 'unknown' },
            report_metadata: metadata({ subject_to_thresholding: true, has_limited_data: true }),
          }),
          true,
        ),
        tabularRoute(
          'site_search',
          tabularReport('site_search', {
            site_search_activity: { status: 'none' },
            diagnostics: [
              {
                code: 'no_site_search_activity',
                severity: 'info',
                message: 'No site search activity was recorded in this window.',
              },
            ],
          }),
        ),
        tabularRoute('traffic_acquisition', tabularReport('traffic_acquisition'), true),
        tabularRoute(
          'traffic_acquisition',
          tabularReport('traffic_acquisition', {
            diagnostic_coverage: { complete: false, limited_data: false, fetched_row_count: 1000, total_row_count: 1400 },
            diagnostics: [referral],
          }),
          true,
        ),
        tabularRoute(
          'traffic_acquisition',
          tabularReport('traffic_acquisition', {
            diagnostic_coverage: { complete: true, limited_data: false, fetched_row_count: 12, total_row_count: 12 },
            diagnostics: [referral],
          }),
        ),
        healthRoute(
          healthReport({
            summary: {
              web_stream_count: 1,
              other_stream_count: 0,
              key_event_count: 0,
              custom_dimension_count: 1,
              custom_metric_count: 0,
              issue_count: 2,
            },
            issues: [
              {
                code: 'site_search_measurement_disabled',
                severity: 'warning',
                message: 'No web stream measures site search.',
              },
              {
                code: 'no_key_events_configured',
                severity: 'warning',
                message: 'The property has no key events configured.',
              },
            ],
          }),
        ),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);

    const decline = await screen.findByTestId('ga4-diagnostic');
    expect(decline).toHaveAttribute('data-code', 'key_events_sharp_decline');
    expect(screen.queryByTestId('ga4-warning')).toBeNull();

    await selectReport(user, 'Site Search');
    expect(await screen.findByTestId('ga4-site-search-unknown')).toBeInTheDocument();
    expect(screen.queryByTestId('ga4-site-search-none')).toBeNull();
    expect(screen.queryByTestId('ga4-diagnostic')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByTestId('ga4-site-search-none')).toBeInTheDocument();
    expect(screen.queryByTestId('ga4-site-search-unknown')).toBeNull();
    expect(screen.getByTestId('ga4-diagnostic')).toHaveAttribute('data-code', 'no_site_search_activity');
    expect(reportBodies(api, 'site_search').at(-1)).toEqual({ refresh: true });

    await selectReport(user, 'Traffic Acquisition');
    await user.selectOptions(screen.getByRole('combobox', { name: 'Breakdown' }), 'source_medium');
    const suppressed = await screen.findByTestId('ga4-diagnostics-suppressed');
    expect(suppressed).toHaveTextContent('1,000');
    expect(suppressed).toHaveTextContent('1,400');
    expect(screen.queryByTestId('ga4-diagnostic')).toBeNull();
    expect(reportBodies(api, 'traffic_acquisition')[1]).toEqual({ breakdown: 'source_medium' });
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    const diagnostic = await screen.findByTestId('ga4-diagnostic');
    expect(diagnostic).toHaveAttribute('data-code', 'internal_referral_traffic_detected');
    expect(diagnostic).toHaveTextContent('localhost:3000 / referral');
    expect(screen.queryByTestId('ga4-diagnostics-suppressed')).toBeNull();

    await selectReport(user, 'Measurement Health');
    const issues = await screen.findAllByTestId('ga4-health-issue');
    expect(issues.map((issue) => issue.getAttribute('data-code'))).toEqual([
      'site_search_measurement_disabled',
      'no_key_events_configured',
    ]);
    expect(screen.getByText('Plan Tier')).toBeInTheDocument();
    expect(screen.queryByLabelText('Start date')).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('shows the Reconnect banner on 424 REQUIRES_RECONNECT without opening UnlockModal', async () => {
    const authorizationUrl = 'https://accounts.example.com/o/oauth2/auth?state=fixture-state';
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        errorRoute({
          method: 'POST',
          path: reportPath('organic_overview'),
          status: 424,
          error: { error: 'Google connection requires reconnect', code: 'REQUIRES_RECONNECT' },
        }),
        okRoute({
          method: 'POST',
          path: `${BASE}/google/oauth/start`,
          schema: GoogleOAuthStartSchema,
          body: {
            authorization_url: authorizationUrl,
            redirect_uri: 'http://127.0.0.1:7810/api/v1/oauth/google/callback',
            state_expires_at: '2026-12-02T10:10:00Z',
          },
        }),
      ]),
    );
    const openConsent = vi.spyOn(googleConsentNavigator, 'open').mockImplementation(() => undefined);
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);

    const banner = await screen.findByTestId('google-reconnect-banner');
    expect(banner).toHaveTextContent(/Google Analytics 4/);
    expect(screen.queryByRole('dialog', { name: /unlock local session/i })).toBeNull();
    expect(screen.queryByText(/Google connection requires reconnect/)).toBeNull();

    await user.click(within(banner).getByRole('button', { name: 'Reconnect Google' }));
    await waitFor(() => expect(openConsent).toHaveBeenCalledWith(authorizationUrl));
    const start = api
      .requests()
      .find((request) => request.method === 'POST' && request.url.endsWith('/google/oauth/start'));
    expect(start?.body).toEqual({
      provider: 'ga4',
      return_path: `/projects/${acmeProject.id}/search-performance?tab=ga4`,
    });
    expect(screen.queryByRole('dialog', { name: /unlock local session/i })).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('shows the API_DISABLED banner naming Google Analytics Data API with Retry and no Reconnect', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        errorRoute({
          method: 'POST',
          path: reportPath('organic_overview'),
          once: true,
          status: 503,
          error: { error: 'The Google Analytics Data API is disabled for this project.', code: 'API_DISABLED' },
        }),
        overviewRoute(),
        okRoute({
          method: 'GET',
          path: `${BASE}/ga4/properties`,
          search: '?refresh=true',
          schema: GA4PropertiesResponseSchema,
          body: {
            properties: [
              {
                property_id: PROPERTY_ID,
                display_name: 'Acme Marketing Site',
                account_display_name: 'Acme',
                is_selected: true,
              },
            ],
            cached: false,
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);

    const banner = await screen.findByTestId('google-api-disabled-banner');
    expect(banner).toHaveTextContent('Google Analytics Data API');
    expect(banner).not.toHaveTextContent('Search Console');
    expect(within(banner).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /reconnect/i })).toBeNull();
    expect(screen.queryByTestId('google-reconnect-banner')).toBeNull();

    await user.click(within(banner).getByRole('button', { name: 'Retry' }));
    await waitFor(() =>
      expect(api.calls('GET', `${BASE}/ga4/properties`, '?refresh=true')).toBe(1),
    );
    await waitFor(() => expect(screen.queryByTestId('google-api-disabled-banner')).toBeNull());
    expect(await screen.findByTestId('ga4-overview-metric-sessions')).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('binds a GA4 property from the searchable picker and shows time zone and currency pills', async () => {
    const unbound = googleStatus({
      connected: true,
      auth_status: 'active',
      account_email: 'owner@acme.example.com',
    });
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(unbound, acmeProject, true),
        statusRoute(ga4Bound),
        okRoute({
          method: 'GET',
          path: `${BASE}/indexnow`,
          schema: IndexNowKeySchema,
          body: { domain: 'acme.example.com', key: null },
        }),
        okRoute({
          method: 'GET',
          path: `${BASE}/ga4/properties`,
          schema: GA4PropertiesResponseSchema,
          body: {
            properties: [
              {
                property_id: 'properties/111111',
                display_name: 'Acme Docs',
                account_display_name: 'Acme',
                is_selected: true,
              },
              {
                property_id: PROPERTY_ID,
                display_name: 'Acme Marketing Site',
                account_display_name: 'Acme',
                is_selected: false,
              },
              {
                property_id: 'properties/999999',
                display_name: 'Beta App',
                account_display_name: 'Beta Holdings',
                is_selected: false,
              },
            ],
            cached: true,
          },
        }),
        okRoute({
          method: 'PUT',
          path: `${BASE}/ga4/property`,
          schema: GA4BoundPropertySchema,
          body: {
            property_id: PROPERTY_ID,
            property_display_name: 'Acme Marketing Site',
            property_time_zone: 'America/New_York',
            property_currency_code: 'USD',
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[`/projects/${acmeProject.id}/integrations`]} />);

    const card = await screen.findByTestId('google-ga4-card');
    expect(screen.queryByText(/later release/i)).toBeNull();
    await user.click(await within(card).findByRole('button', { name: 'Choose property' }));

    const picker = await within(card).findByRole('region', { name: 'GA4 property picker' });
    const options = await within(picker).findAllByRole('radio');
    expect(options).toHaveLength(3);
    expect(within(picker).getByText('properties/111111').closest('label')).toHaveTextContent('Selected');

    await user.type(within(picker).getByRole('searchbox', { name: 'Search GA4 properties' }), 'marketing');
    expect(within(picker).getAllByRole('radio')).toHaveLength(1);
    expect(within(picker).getByText(PROPERTY_ID)).toBeInTheDocument();
    expect(within(picker).getByText(/Acme Marketing Site/)).toBeInTheDocument();
    await user.click(within(picker).getByRole('radio'));
    await user.click(within(picker).getByRole('button', { name: 'Use this property' }));

    await waitFor(() => expect(api.calls('PUT', `${BASE}/ga4/property`)).toBe(1));
    const bind = api.requests().find((request) => request.method === 'PUT');
    expect(bind?.body).toEqual({ property_id: PROPERTY_ID });

    expect(await within(card).findByTestId('ga4-time-zone-pill')).toHaveTextContent('America/New_York');
    expect(within(card).getByTestId('ga4-currency-pill')).toHaveTextContent('USD');
    await waitFor(() => expect(within(card).queryByRole('region', { name: 'GA4 property picker' })).toBeNull());
    expect(within(card).getByText(/Acme Marketing Site/)).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('renders cross-source opportunities with both time zones, coverage pills, Engagement Fallback, score_data_limited, Degraded (Local Fallback), and — for unscored rows', async () => {
    const body: Opportunities = {
      source: 'gsc_ga4',
      request: {
        start_date: '2026-11-02',
        end_date: '2026-11-29',
        gsc_time_zone: 'America/Los_Angeles',
        ga4_time_zone: 'Europe/Berlin',
        site_url: SITE_URL,
        ga4_property_id: PROPERTY_ID,
        limit: 50,
        require_ga4: false,
      },
      row_count: 2,
      total_candidate_rows: 2,
      rows: [
        {
          url: 'https://acme.example.com/pricing',
          normalized_page: 'acme.example.com/pricing',
          join_status: 'joined',
          score: 81,
          scored: true,
          score_components: { demand: 0.9, business_value: 0.7, reachability: 0.6 },
          impressions: 4200,
          clicks: 40,
          ctr: 0.0095,
          position: 9.4,
          sessions: 120,
          engagement_rate: 0.61,
          key_events: null,
          session_key_event_rate: 0.083,
          restricted_metrics: ['keyEvents'],
        },
        {
          url: 'https://acme.example.com/docs',
          normalized_page: 'acme.example.com/docs',
          join_status: 'gsc_only',
          score: null,
          scored: false,
          score_components: null,
          impressions: 300,
          clicks: 2,
          ctr: 0.0067,
          position: 14.2,
          sessions: null,
          engagement_rate: null,
          key_events: null,
          session_key_event_rate: null,
        },
      ],
      scoring: {
        formula: 'round(100 * (0.5*demand + 0.3*business_value + 0.2*reachability))',
        business_value_metric: 'engagementRate',
        engagement_fallback: true,
        ga4_connected: true,
        score_data_limited: true,
        ceiling: 100,
      },
      coverage: {
        gsc_rows_considered: 140,
        ga4_rows_considered: 37,
        gsc_candidate_pages: 2,
        joined_pages: 1,
        gsc_only_pages: 1,
        unmatched_ga4_rows: 33,
        invalid_ga4_rows: 3,
      },
      truncated: { gsc: false, ga4: false, candidates: false },
      warnings: ['source_time_zones_differ', 'end_date_clamped', 'ga4_no_organic_landing_pages'],
      meta: { provider_version: 'local-baseline-1.0.0', latency_ms: 12, degraded: true },
      cached: false,
    };
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        okRoute({ method: 'GET', path: `${BASE}/search-opportunities`, schema: SearchOpportunitiesSchema, body }),
      ]),
    );

    render(<App initialEntries={[`/projects/${acmeProject.id}/search-performance?tab=opportunities`]} />);

    expect(await screen.findByTestId('opportunities-gsc-time-zone')).toHaveTextContent('America/Los_Angeles');
    expect(screen.getByTestId('opportunities-ga4-time-zone')).toHaveTextContent('Europe/Berlin');
    const pills = screen.getAllByTestId('opportunities-coverage-pill');
    const pillText = Object.fromEntries(pills.map((pill) => [pill.getAttribute('data-key'), pill.textContent]));
    expect(Object.keys(pillText)).toEqual([
      'gsc_rows_considered',
      'ga4_rows_considered',
      'joined_pages',
      'gsc_only_pages',
      'unmatched_ga4_rows',
      'invalid_ga4_rows',
    ]);
    expect(pillText.gsc_rows_considered).toContain('140');
    expect(pillText.ga4_rows_considered).toContain('37');
    expect(pillText.unmatched_ga4_rows).toContain('33');
    expect(pillText.invalid_ga4_rows).toContain('3');
    expect(screen.getByTestId('opportunities-engagement-fallback')).toHaveTextContent('Engagement Fallback');
    expect(screen.getByTestId('opportunities-score-data-limited')).toBeInTheDocument();
    expect(screen.getByTestId('opportunities-degraded')).toHaveTextContent('Degraded (Local Fallback)');
    const warnings = screen.getAllByTestId('opportunities-warning').map((w) => w.getAttribute('data-warning'));
    expect(warnings).toEqual(['source_time_zones_differ', 'end_date_clamped', 'ga4_no_organic_landing_pages']);

    const leaderboard = screen.getByRole('table', { name: 'Opportunity leaderboard' });
    for (const header of ['Sessions', 'Key Events', 'Session Key Event Rate', 'Engagement Rate']) {
      expect(within(leaderboard).getByRole('columnheader', { name: header })).toBeInTheDocument();
    }
    const rows = within(leaderboard).getAllByTestId('opportunity-row');
    expect(within(rows[0]!).getByTestId('opportunity-score')).toHaveTextContent('81');
    expect(within(rows[0]!).getByTestId('opportunity-key-events')).toHaveTextContent('Restricted (null)');
    expect(within(rows[0]!).getByTestId('opportunity-sessions')).toHaveTextContent('120');
    expect(within(rows[0]!).getByTestId('opportunity-session-key-event-rate')).toHaveTextContent('8.30%');
    expect(within(rows[0]!).getByTestId('opportunity-engagement-rate')).toHaveTextContent('61.00%');
    expect(within(rows[1]!).getByTestId('opportunity-score')).toHaveTextContent(/^—$/);
    expect(within(rows[1]!).getByTestId('opportunity-sessions')).toHaveTextContent(/^—$/);
    expect(within(rows[1]!).getByTestId('opportunity-key-events')).toHaveTextContent(/^—$/);
    api.assertPositiveCallBudget();
  });

  it('re-runs the GA4 report after the property is rebound on Integrations', async () => {
    const gscOff = { connected: false, auth_status: null, site_url: null, account_email: null, last_error_code: null };
    const boundToDocs = googleStatus(
      {
        connected: true,
        auth_status: 'active',
        property_id: 'properties/111111',
        property_display_name: 'Acme Docs',
        property_time_zone: 'Europe/Berlin',
        property_currency_code: 'EUR',
        account_email: 'owner@acme.example.com',
      },
      gscOff,
    );
    const boundToMarketing = googleStatus({ ...ga4Bound.ga4 }, gscOff);
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(boundToDocs, acmeProject, true),
        statusRoute(boundToDocs, acmeProject, true),
        statusRoute(boundToMarketing),
        overviewRoute(),
        okRoute({
          method: 'GET',
          path: `${BASE}/indexnow`,
          schema: IndexNowKeySchema,
          body: { domain: 'acme.example.com', key: null },
        }),
        okRoute({
          method: 'GET',
          path: `${BASE}/ga4/properties`,
          schema: GA4PropertiesResponseSchema,
          body: {
            properties: [
              { property_id: 'properties/111111', display_name: 'Acme Docs', account_display_name: 'Acme', is_selected: true },
              { property_id: PROPERTY_ID, display_name: 'Acme Marketing Site', account_display_name: 'Acme', is_selected: false },
            ],
            cached: false,
          },
        }),
        okRoute({
          method: 'PUT',
          path: `${BASE}/ga4/property`,
          schema: GA4BoundPropertySchema,
          body: {
            property_id: PROPERTY_ID,
            property_display_name: 'Acme Marketing Site',
            property_time_zone: 'America/New_York',
            property_currency_code: 'USD',
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[ga4Path()]} />);
    expect(await screen.findByTestId('ga4-overview-metric-sessions')).toBeInTheDocument();
    expect(api.calls('POST', reportPath('organic_overview'))).toBe(1);

    const nav = screen.getByRole('navigation', { name: /workspace navigation/i });
    await user.click(within(nav).getByRole('link', { name: 'Integrations' }));
    const card = await screen.findByTestId('google-ga4-card');
    await user.click(await within(card).findByRole('button', { name: 'Change property' }));
    const picker = await within(card).findByRole('region', { name: 'GA4 property picker' });
    const marketing = (await within(picker).findByText(PROPERTY_ID)).closest('label');
    await user.click(within(marketing!).getByRole('radio'));
    await user.click(within(picker).getByRole('button', { name: 'Use this property' }));
    expect(await within(card).findByTestId('ga4-currency-pill')).toHaveTextContent('USD');

    await user.click(within(nav).getByRole('link', { name: 'Search Performance' }));
    await user.click(await screen.findByRole('tab', { name: 'Google Analytics 4' }));
    expect(await screen.findByTestId('ga4-overview-metric-sessions')).toBeInTheDocument();
    await waitFor(() => expect(api.calls('POST', reportPath('organic_overview'))).toBe(2));
    api.assertPositiveCallBudget(6);
  });

  it('formats weekly GA4 yearWeek periods raw, never as ISO weeks or dates', async () => {
    expect(formatGA4Period('202640', 'weekly')).toBe('2026 week 40');
    expect(formatGA4Period('202601', 'weekly')).toBe('2026 week 01');
    expect(formatGA4Period('202653', 'weekly')).toBe('2026 week 53');
    expect(formatGA4Period('202640', 'weekly')).not.toMatch(/W\d|^\d{4}-\d{2}-\d{2}$/);
    expect(formatGA4Period('20261130', 'daily')).toBe('2026-11-30');

    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(ga4Bound),
        overviewRoute(
          overviewReport({
            request: {
              start_date: '2026-09-27',
              end_date: '2026-11-30',
              previous_start_date: '2026-07-25',
              previous_end_date: '2026-09-26',
              channel: 'organic_search',
              trend: 'weekly',
            },
            trend: [{ period: '202640', metrics: { sessions: 300 } }],
          }),
        ),
      ]),
    );

    render(<App initialEntries={[ga4Path()]} />);
    const trend = await screen.findByRole('table', { name: 'Organic Overview trend' });
    const cell = within(trend).getByText('2026 week 40');
    expect(cell).toHaveAttribute('title', '202640');
    expect(within(trend).queryByText(/^\d{4}-\d{2}-\d{2}$/)).toBeNull();
    api.assertPositiveCallBudget();
  });
});
