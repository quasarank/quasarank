import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { z } from 'zod';
import { App } from '../App';
import { DashboardResponseSchema } from '../features/dashboard/api';
import {
  CreateEmbedResponseSchema,
  EmbedsListResponseSchema,
  RevokeEmbedResponseSchema,
  type EmbedView,
} from '../features/embeds/api';
import {
  ReportDetailResponseSchema,
  ReportsListResponseSchema,
  SaveReportResponseSchema,
  ShareReportResponseSchema,
  TemplatesListResponseSchema,
  type ReportMetadata,
  type ReportTemplate,
} from '../features/reports/api';
import {
  MAX_REPORT_BYTES,
  TEMPLATE_PREVIEW_CSP,
  applyTemplatePlaceholders,
  authorLabel,
  utf8ByteLength,
  withTemplatePreviewCSP,
} from '../features/reports/reportsUtils';
import {
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  SessionResponseSchema,
  type Project,
} from '../lib/api';
import { mockApiRoutes, okRoute, type ApiRoute } from '../test/api-fixtures';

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

const P1 = '11111111-1111-4111-8111-111111111111';
const REPORT_AGENT = '22222222-2222-4222-8222-222222222221';
const REPORT_MCP = '22222222-2222-4222-8222-222222222222';
const REPORT_USER = '22222222-2222-4222-8222-222222222223';
const PROJECT_TEMPLATE_A = '33333333-3333-4333-8333-333333333331';
const PROJECT_TEMPLATE_B = '33333333-3333-4333-8333-333333333332';
const EMBED_ID = '44444444-4444-4444-8444-444444444444';
const TRACKER_ID = '55555555-5555-4555-8555-555555555555';
const SHARE_TOKEN = 'AbCdEfGhIjKlMnOpQrStUvWxYz012345';
const ROTATED_TOKEN = 'RoTaTeDtOkEnRoTaTeDtOkEnRoTaTeD9';
const EMBED_TOKEN = 'ZyXwVuTsRqPoNmLkJiHgFeDcBa987654';
const BASE = `/api/v1/projects/${P1}`;
const REPORT_SANDBOX_ATTR = 'allow-popups allow-popups-to-escape-sandbox';

const projectOne: Project = {
  id: P1,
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

function shellRoutes(extra: ApiRoute[]): ApiRoute[] {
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
      body: { projects: [projectOne] },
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

// ---------------------------------------------------------------------------
// Dashboard fixtures
// ---------------------------------------------------------------------------

type DashboardInput = z.input<typeof DashboardResponseSchema>;
type Cards = DashboardInput['cards'];

function notConfigured() {
  return { status: 'not_configured' as const, stale: false, refresh_in_progress: false, data: null };
}

function dashboardBody(cards: Partial<Cards> = {}): DashboardInput {
  return {
    project: {
      id: P1,
      name: 'Acme SaaS',
      brand_name: 'Acme Cloud',
      domain: 'acme.example.com',
      default_country: 'US',
      location_code: 2840,
      default_language: 'en',
    },
    cards: {
      audit: notConfigured(),
      search: notConfigured(),
      rank: notConfigured(),
      ai_vis: notConfigured(),
      ...cards,
    },
    generated_at: new Date(Date.now() - 5 * 60_000).toISOString(),
  };
}

function auditCard(extra: Partial<Cards['audit']> = {}): Cards['audit'] {
  return {
    status: 'ok',
    fetched_at: '2026-12-01T10:00:00Z',
    stale: false,
    refresh_in_progress: false,
    data: {
      audit_id: '66666666-6666-4666-8666-666666666666',
      status: 'completed',
      start_url: 'https://acme.example.com/',
      health_score: 82,
      pages_crawled: 120,
      pages_total: 150,
      current_phase: 'done',
      critical_count: 3,
      warning_count: 12,
      info_count: 40,
      lighthouse_avg: null,
      started_at: '2026-12-01T09:00:00Z',
      completed_at: '2026-12-01T09:30:00Z',
      top_issues: [
        { issue_type: 'missing_title', severity: 'critical', affected_pages: 3 },
        { issue_type: 'thin_content', severity: 'warning', affected_pages: 9 },
      ],
    },
    ...extra,
  };
}

function searchCard(extra: { baseline_truncated?: boolean } = {}): Cards['search'] {
  return {
    status: 'ok',
    fetched_at: '2026-12-01T10:00:00Z',
    stale: false,
    refresh_in_progress: false,
    data: {
      gsc: {
        connected: true,
        site_url: 'sc-domain:acme.example.com',
        window_days: 28,
        clicks: 1200,
        impressions: 54000,
        ctr: 0.0222,
        avg_position: 14.2,
        striking_distance: [
          {
            query: 'soc 2 automation',
            page: 'https://acme.example.com/soc2',
            clicks: 10,
            impressions: 900,
            position: 8.4,
          },
          {
            query: 'evil query',
            page: 'javascript:alert(1)',
            clicks: 1,
            impressions: 50,
            position: 12.1,
          },
        ],
        emerging_queries: [],
        baseline_truncated: extra.baseline_truncated ?? false,
      },
      ga4: {
        connected: true,
        property_display_name: 'Acme GA4',
        organic_sessions: 3400,
        key_events: 120,
      },
    },
  };
}

function rankCard(extra: Partial<Cards['rank']> = {}): Cards['rank'] {
  return {
    status: 'ok',
    fetched_at: '2026-12-01T10:00:00Z',
    stale: false,
    refresh_in_progress: false,
    data: {
      trackers_count: 2,
      tracked_keywords_count: 40,
      last_successful_run_at: '2026-12-01T08:00:00Z',
      top_3: 4,
      top_10: 12,
      top_20: 20,
      not_ranked: 8,
      avg_position: 11.5,
      top_gainers: [{ keyword: 'soc 2 tool', previous: 14, current: 6, delta: 8 }],
      top_losers: [{ keyword: 'audit software', previous: 5, current: 9, delta: -4 }],
    },
    ...extra,
  };
}

function aiVisCard(comparison: 'comparable' | 'incomplete'): Cards['ai_vis'] {
  const comparable = comparison === 'comparable';
  return {
    status: 'ok',
    fetched_at: '2026-12-01T10:00:00Z',
    stale: false,
    refresh_in_progress: false,
    data: {
      tracker_enabled: true,
      active_engines: ['chatgpt', 'perplexity'],
      latest_run_status: 'completed',
      days: 7,
      comparison,
      coverage_pct: comparable ? 96.5 : 72.0,
      mention_rate: 41.2,
      citation_rate: 18.4,
      mention_change: comparable ? 3.1 : null,
      citation_change: comparable ? -1.4 : null,
      evaluator_degraded: false,
    },
  };
}

function dashboardRoute(body: DashboardInput): ApiRoute {
  return okRoute({ method: 'GET', path: `${BASE}/dashboard`, schema: DashboardResponseSchema, body });
}

// ---------------------------------------------------------------------------
// Reports fixtures
// ---------------------------------------------------------------------------

function report(id: string, title: string, createdBy: ReportMetadata['created_by'], extra: Partial<ReportMetadata> = {}): ReportMetadata {
  return {
    id,
    project_id: P1,
    title,
    description: '',
    size_bytes: 20480,
    skill: null,
    template_id: null,
    created_by: createdBy,
    shared: false,
    shared_at: null,
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T11:00:00Z',
    ...extra,
  };
}

function template(id: string, name: string, builtin: boolean, html = '<html><body><h1>{{title}}</h1><p>{{summary}}</p></body></html>'): ReportTemplate {
  return {
    id,
    project_id: builtin ? null : P1,
    name,
    description: `${name} description`,
    instructions: 'Write it.',
    html_template: html,
    created_by: builtin ? 'system' : 'user',
    is_builtin: builtin,
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:00:00Z',
  };
}

const builtinTemplates = [
  template('00000000-0000-4000-8000-000000000001', 'B2B SaaS SEO Audit', true),
  template('00000000-0000-4000-8000-000000000002', 'GEO Visibility Brief', true),
  template('00000000-0000-4000-8000-000000000003', 'Search Performance Review', true),
];
const projectTemplates = [
  template(PROJECT_TEMPLATE_A, 'Quarterly Pipeline', false),
  template(PROJECT_TEMPLATE_B, 'Competitor Watch', false),
];

function templatesRoute(): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${BASE}/templates`,
    schema: TemplatesListResponseSchema,
    body: { templates: [...builtinTemplates, ...projectTemplates], remaining: 8 },
  });
}

function reportsListRoute(reports: ReportMetadata[]): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${BASE}/reports`,
    schema: ReportsListResponseSchema,
    body: { reports, total_count: reports.length, remaining: 10000 - reports.length },
  });
}

// ---------------------------------------------------------------------------
// Embeds fixtures
// ---------------------------------------------------------------------------

function embed(extra: Partial<EmbedView> = {}): EmbedView {
  return {
    id: EMBED_ID,
    project_id: P1,
    widget_type: 'rank_overview',
    title: 'Pipeline ranks',
    config_json: {},
    status: 'active',
    revoked_at: null,
    created_at: '2026-12-01T10:00:00Z',
    ...extra,
  };
}

function embedsListRoute(embeds: EmbedView[]): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${BASE}/embeds`,
    search: '?include_revoked=true',
    schema: EmbedsListResponseSchema,
    body: { embeds },
  });
}

function assertNoScriptSandbox(): void {
  for (const el of Array.from(document.querySelectorAll('[sandbox]'))) {
    expect(el.getAttribute('sandbox') ?? '').not.toMatch(/allow-scripts/);
    expect(el.getAttribute('sandbox') ?? '').not.toMatch(/allow-same-origin/);
  }
}

describe('reportsUtils', () => {
  it('counts UTF-8 bytes, not UTF-16 units', () => {
    expect(MAX_REPORT_BYTES).toBe(512_000);
    expect(utf8ByteLength('')).toBe(0);
    expect(utf8ByteLength('abc')).toBe(3);
    expect(utf8ByteLength('é')).toBe(2);
    expect(utf8ByteLength('€')).toBe(3);
    expect(utf8ByteLength('\u{1F600}')).toBe(4);
    expect(utf8ByteLength('\ud800')).toBe(3);
  });

  it('maps created_by to a display label and never SAM', () => {
    expect(authorLabel('user')).toBe('User');
    expect(authorLabel('agent')).toBe('Agent');
    expect(authorLabel('mcp')).toBe('MCP');
  });

  it('replaces every {{title}} and {{summary}} with HTML-escaped values', () => {
    const out = applyTemplatePlaceholders('<title>{{title}}</title><h1>{{title}}</h1><p>{{summary}}</p>', {
      title: 'A & B <Q4>',
      summary: 'Grew "fast"',
    });
    expect(out).toBe(
      '<title>A &amp; B &lt;Q4&gt;</title><h1>A &amp; B &lt;Q4&gt;</h1><p>Grew &quot;fast&quot;</p>',
    );
  });

  it('puts the preview CSP first in the head, whatever the template shape', () => {
    for (const html of [
      '<!doctype html><html><head><link rel="stylesheet" href="x.css"></head><body></body></html>',
      '<html><body><img src="x.png"></body></html>',
      '<!-- <head> --><html><head><style>p{}</style></head><body></body></html>',
      '<p>fragment</p>',
      '  <!DOCTYPE html>\n<head><title>t</title></head>',
    ]) {
      const doc = new DOMParser().parseFromString(withTemplatePreviewCSP(html), 'text/html');
      const first = doc.head.firstElementChild;
      expect(first?.tagName, html).toBe('META');
      expect(first?.getAttribute('http-equiv'), html).toBe('Content-Security-Policy');
      expect(first?.getAttribute('content'), html).toBe(TEMPLATE_PREVIEW_CSP);
    }
    expect(withTemplatePreviewCSP('<!doctype html><html></html>').startsWith('<!doctype html><meta ')).toBe(true);
  });
});

describe('Dashboard, Reports and Embeds pages', () => {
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

  // -------------------------------------------------------------------------
  // Dashboard
  // -------------------------------------------------------------------------

  it('renders four not_configured cards with actionable empty states and the project header', async () => {
    const api = mockApiRoutes(shellRoutes([dashboardRoute(dashboardBody())]));
    render(<App initialEntries={[`/projects/${P1}/dashboard`]} />);

    expect(await screen.findByText('Run your first audit')).toBeInTheDocument();
    const page = screen.getByTestId('dashboard-page');
    expect(page).toHaveAttribute('data-project-id', P1);
    expect(within(page).getByRole('link', { name: 'Connect GSC / GA4' })).toHaveAttribute(
      'href',
      `/projects/${P1}/integrations`,
    );
    expect(within(page).getByRole('heading', { level: 1, name: 'Dashboard' })).toBeInTheDocument();
    expect(within(page).getByRole('heading', { level: 2, name: 'Acme SaaS' })).toBeInTheDocument();
    expect(within(page).getByText('acme.example.com')).toBeInTheDocument();
    expect(within(page).getByTestId('dashboard-market-pill')).toHaveTextContent('US');
    expect(within(page).getByText(/Last updated/)).toBeInTheDocument();
    expect(within(page).getAllByTestId(/^dashboard-card-/)).toHaveLength(4);
    expect(document.body.textContent ?? '').not.toMatch(/\bAEO\b/);
    api.assertPositiveCallBudget();
  });

  it('shows stale pills, the refresh-in-progress banner, the truncation note and inert unsafe links', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        dashboardRoute(
          dashboardBody({
            audit: auditCard({ status: 'stale', stale: true, refresh_error: 'audit summary timed out' }),
            search: searchCard({ baseline_truncated: true }),
            rank: rankCard({ refresh_in_progress: true }),
          }),
        ),
      ]),
    );
    render(<App initialEntries={[`/projects/${P1}/dashboard`]} />);

    const auditSection = await screen.findByTestId('dashboard-card-audit');
    const stale = within(auditSection).getByText('Stale');
    expect(stale).toHaveAttribute('title', 'audit summary timed out');
    // The last successful KPIs stay visible under the stale pill.
    expect(within(auditSection).getByText('82')).toBeInTheDocument();

    expect(screen.getByText('Refresh already running in another tab')).toBeInTheDocument();
    expect(
      screen.getByText('Baseline exceeded 25,000 queries; emerging queries are hidden.'),
    ).toBeInTheDocument();

    const searchSection = screen.getByTestId('dashboard-card-search');
    const safe = within(searchSection).getByText('https://acme.example.com/soc2').closest('a');
    expect(safe).toHaveAttribute('href', 'https://acme.example.com/soc2');
    expect(safe).toHaveAttribute('rel', 'noopener noreferrer');
    const unsafe = within(searchSection).getByText('javascript:alert(1)');
    expect(unsafe.tagName).toBe('SPAN');
    expect(unsafe.closest('a')).toBeNull();
    expect(searchSection.querySelector('a[href^="javascript"]')).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('suppresses AI visibility delta arrows when coverage is incomplete and shows them when comparable', async () => {
    const first = mockApiRoutes(shellRoutes([dashboardRoute(dashboardBody({ ai_vis: aiVisCard('incomplete') }))]));
    const view = render(<App initialEntries={[`/projects/${P1}/dashboard`]} />);
    const incomplete = await screen.findByTestId('dashboard-card-ai_vis');
    await within(incomplete).findByText('41.2%');
    expect(within(incomplete).queryAllByTestId('aivis-delta')).toHaveLength(0);
    const warning = within(incomplete).getByTestId('aivis-coverage-warning');
    expect(warning).toHaveTextContent(/90%/);
    expect(warning.className).toMatch(/amber/);
    first.assertPositiveCallBudget();
    view.unmount();

    const second = mockApiRoutes(shellRoutes([dashboardRoute(dashboardBody({ ai_vis: aiVisCard('comparable') }))]));
    render(<App initialEntries={[`/projects/${P1}/dashboard`]} />);
    const comparable = await screen.findByTestId('dashboard-card-ai_vis');
    await waitFor(() => {
      expect(within(comparable).getAllByTestId('aivis-delta')).toHaveLength(2);
    });
    expect(within(comparable).queryByTestId('aivis-coverage-warning')).toBeNull();
    second.assertPositiveCallBudget();
  });

  it('POSTs /dashboard/refresh when Refresh is clicked', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        dashboardRoute(dashboardBody()),
        okRoute({
          method: 'POST',
          path: `${BASE}/dashboard/refresh`,
          schema: DashboardResponseSchema,
          body: dashboardBody({ audit: auditCard() }),
        }),
      ]),
    );
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/dashboard`]} />);

    await screen.findByText('Run your first audit');
    await user.click(screen.getByRole('button', { name: /refresh/i }));

    await waitFor(() => {
      expect(api.calls('POST', `${BASE}/dashboard/refresh`)).toBe(1);
    });
    const post = api.requests().find((r) => r.method === 'POST');
    expect(post?.body).toEqual({});
    expect(await within(screen.getByTestId('dashboard-card-audit')).findByText('82')).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  // -------------------------------------------------------------------------
  // Reports
  // -------------------------------------------------------------------------

  it('lists report metadata with Agent, MCP and User authors and never SAM', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        reportsListRoute([
          report(REPORT_AGENT, 'Agent audit', 'agent', { template_id: PROJECT_TEMPLATE_A, shared: true }),
          report(REPORT_MCP, 'MCP brief', 'mcp'),
          report(REPORT_USER, 'User upload', 'user'),
        ]),
        templatesRoute(),
      ]),
    );
    render(<App initialEntries={[`/projects/${P1}/reports`]} />);

    const table = await screen.findByRole('table', { name: /reports/i });
    const agentRow = (await within(table).findByRole('link', { name: 'Agent audit' })).closest('tr')!;
    expect(within(table).getByRole('link', { name: 'Agent audit' })).toHaveAttribute(
      'href',
      `/projects/${P1}/reports/${REPORT_AGENT}`,
    );
    expect(within(agentRow).getByText('Agent')).toBeInTheDocument();
    expect(within(agentRow).getByText('Shared')).toBeInTheDocument();
    expect(within(agentRow).getByText('20.0')).toBeInTheDocument();
    await within(agentRow).findByText('Quarterly Pipeline');
    expect(within(within(table).getByRole('link', { name: 'MCP brief' }).closest('tr')!).getByText('MCP')).toBeInTheDocument();
    expect(within(within(table).getByRole('link', { name: 'User upload' }).closest('tr')!).getByText('User')).toBeInTheDocument();
    expect(document.body.textContent ?? '').not.toMatch(/\bSAM\b/);
    api.assertPositiveCallBudget();
  });

  it('counts UTF-8 bytes live and prefills {{title}} and {{summary}} from a template', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        reportsListRoute([]),
        templatesRoute(),
        okRoute({
          method: 'POST',
          path: `${BASE}/reports`,
          status: 201,
          schema: SaveReportResponseSchema,
          body: {
            report: report(REPORT_USER, 'Q4 Pipeline', 'user', { template_id: PROJECT_TEMPLATE_A }),
            created: true,
          },
        }),
      ]),
    );
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/reports`]} />);

    await user.click(await screen.findByRole('button', { name: /save report/i }));
    const dialog = await screen.findByRole('dialog', { name: /save report/i });

    const html = within(dialog).getByLabelText(/^HTML/);
    await user.type(html, '<html>é</html>');
    expect(within(dialog).getByTestId('report-byte-counter')).toHaveTextContent('15 / 512,000 B');

    await user.clear(html);
    await user.type(within(dialog).getByLabelText(/^Title/), 'Q4 Pipeline');
    await user.type(within(dialog).getByLabelText(/^Summary/), 'Strong quarter');
    await user.selectOptions(within(dialog).getByLabelText(/^Template/), PROJECT_TEMPLATE_A);
    await user.click(within(dialog).getByRole('button', { name: /prefill from template/i }));

    const value = (html as HTMLTextAreaElement).value;
    expect(value).toContain('<h1>Q4 Pipeline</h1>');
    expect(value).toContain('<p>Strong quarter</p>');
    expect(value).not.toContain('{{');

    await user.click(within(dialog).getByRole('button', { name: /^save$/i }));
    await waitFor(() => {
      expect(api.calls('POST', `${BASE}/reports`)).toBe(1);
    });
    const post = api.requests().find((r) => r.method === 'POST');
    expect(post?.body).toMatchObject({
      title: 'Q4 Pipeline',
      description: 'Strong quarter',
      template_id: PROJECT_TEMPLATE_A,
    });
    expect(post?.body).toHaveProperty('html', expect.stringContaining('<h1>Q4 Pipeline</h1>'));
    api.assertPositiveCallBudget();
  });

  it('blocks saving HTML over 512,000 UTF-8 bytes', async () => {
    mockApiRoutes(shellRoutes([reportsListRoute([]), templatesRoute()]));
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/reports`]} />);

    await user.click(await screen.findByRole('button', { name: /save report/i }));
    const dialog = await screen.findByRole('dialog', { name: /save report/i });
    await user.type(within(dialog).getByLabelText(/^Title/), 'Too big');
    const html = within(dialog).getByLabelText(/^HTML/);
    // 256,000 two-byte characters plus the wrapper exceed the cap by bytes, not by characters.
    await user.click(html);
    await user.paste(`<html>${'é'.repeat(256_000)}</html>`);
    expect(within(dialog).getByTestId('report-byte-counter')).toHaveTextContent('512,013 / 512,000 B');
    expect(within(dialog).getByRole('alert')).toHaveTextContent(/500 KiB/);
    expect(within(dialog).getByRole('button', { name: /^save$/i })).toBeDisabled();
  });

  it('views a report in the sandbox frame, exports PDF and manages the local loopback share link', async () => {
    const shared = report(REPORT_AGENT, 'Agent audit', 'agent', { shared: true, shared_at: '2026-12-01T12:00:00Z' });
    const api = mockApiRoutes(
      shellRoutes([
        templatesRoute(),
        okRoute({
          method: 'GET',
          path: `${BASE}/reports/${REPORT_AGENT}`,
          schema: ReportDetailResponseSchema,
          body: { report: shared, share_url: `/r/share/${SHARE_TOKEN}` },
        }),
        okRoute({
          method: 'POST',
          path: `${BASE}/reports/${REPORT_AGENT}/share`,
          once: true,
          schema: ShareReportResponseSchema,
          body: {
            report: shared,
            share_token: SHARE_TOKEN,
            share_url: `/r/share/${SHARE_TOKEN}`,
            already_shared: true,
          },
        }),
        okRoute({
          method: 'POST',
          path: `${BASE}/reports/${REPORT_AGENT}/share`,
          once: true,
          schema: ShareReportResponseSchema,
          body: {
            report: shared,
            share_token: ROTATED_TOKEN,
            share_url: `/r/share/${ROTATED_TOKEN}`,
            already_shared: false,
          },
        }),
      ]),
    );
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/reports/${REPORT_AGENT}`]} />);

    const frame = await screen.findByTitle('Agent audit');
    expect(frame.tagName).toBe('IFRAME');
    expect(frame).toHaveAttribute('src', `/r/${REPORT_AGENT}`);
    expect(frame).toHaveAttribute('sandbox', REPORT_SANDBOX_ATTR);
    expect(frame).toHaveAttribute('referrerpolicy', 'no-referrer');
    expect(frame).not.toHaveAttribute('srcdoc');
    expect(screen.getByText('Agent', { selector: '[data-testid="report-author"]' })).toBeInTheDocument();
    assertNoScriptSandbox();

    expect(screen.getByRole('link', { name: /open in new tab/i })).toHaveAttribute('href', `/r/${REPORT_AGENT}`);
    await user.click(screen.getByRole('button', { name: /export pdf/i }));
    expect(openSpy).toHaveBeenCalledWith(`/r/${REPORT_AGENT}?print=1`, '_blank', 'noopener,noreferrer');

    await user.click(screen.getByRole('button', { name: /local share link/i }));
    const dialog = await screen.findByRole('dialog', { name: /local share link/i });
    expect(dialog).toHaveTextContent(/local loopback revocable link/i);
    expect(dialog).toHaveTextContent('quasarank report export-html');
    // The detail response carried share_url, but the modal shows a URL only from a share response.
    expect(dialog.textContent ?? '').not.toContain(SHARE_TOKEN);

    await user.click(within(dialog).getByRole('button', { name: /show active link/i }));
    expect(await within(dialog).findByTestId('share-url')).toHaveTextContent(new RegExp(`/r/share/${SHARE_TOKEN}$`));

    await user.click(within(dialog).getByRole('button', { name: /rotate link/i }));
    expect(await within(dialog).findByText(new RegExp(`/r/share/${ROTATED_TOKEN}$`))).toBeInTheDocument();
    const bodies = api
      .requests()
      .filter((r) => r.method === 'POST' && r.url.endsWith('/share'))
      .map((r) => r.body);
    expect(bodies).toEqual([{ rotate: false }, { rotate: true }]);
    assertNoScriptSandbox();
    api.assertPositiveCallBudget();
  });

  it('shows built-in templates read-only with a scriptless preview and the project template cap pill', async () => {
    const api = mockApiRoutes(shellRoutes([reportsListRoute([]), templatesRoute()]));
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/reports`]} />);

    await user.click(await screen.findByRole('tab', { name: 'Templates' }));
    expect(await screen.findByTestId('template-cap-pill')).toHaveTextContent('2 / 10');

    const builtinRow = screen.getByText('B2B SaaS SEO Audit').closest('[data-testid="template-row"]') as HTMLElement;
    expect(within(builtinRow).getByText('Built-in')).toBeInTheDocument();
    expect(within(builtinRow).queryByRole('button', { name: /edit/i })).toBeNull();
    expect(within(builtinRow).queryByRole('button', { name: /delete/i })).toBeNull();

    const projectRow = screen.getByText('Quarterly Pipeline').closest('[data-testid="template-row"]') as HTMLElement;
    expect(within(projectRow).queryByText('Built-in')).toBeNull();
    expect(within(projectRow).getByRole('button', { name: /edit/i })).toBeInTheDocument();

    await user.click(within(builtinRow).getByRole('button', { name: /preview/i }));
    const preview = await screen.findByTitle('Preview: B2B SaaS SEO Audit');
    expect(preview.tagName).toBe('IFRAME');
    expect(preview.getAttribute('sandbox')).toBe('');
    expect(preview.getAttribute('srcdoc')).toContain('{{title}}');
    // The preview document carries the report CSP as its first head element,
    // so a template cannot load remote images, styles, fonts or connections.
    const previewDoc = new DOMParser().parseFromString(preview.getAttribute('srcdoc') ?? '', 'text/html');
    const firstHead = previewDoc.head.firstElementChild;
    expect(firstHead?.tagName).toBe('META');
    expect(firstHead?.getAttribute('http-equiv')).toBe('Content-Security-Policy');
    expect(firstHead?.getAttribute('content')).toBe(
      "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; object-src 'none'",
    );
    expect(preview).not.toHaveAttribute('src');
    assertNoScriptSandbox();
    api.assertPositiveCallBudget();
  });

  // -------------------------------------------------------------------------
  // Embeds
  // -------------------------------------------------------------------------

  it('creates an embed, shows the one-time secret panel and discards the token on close', async () => {
    const created = embed({ config_json: { tracker_id: TRACKER_ID } });
    const api = mockApiRoutes(
      shellRoutes([
        embedsListRoute([]),
        okRoute({
          method: 'POST',
          path: `${BASE}/embeds`,
          status: 201,
          schema: CreateEmbedResponseSchema,
          body: { embed: created, token: EMBED_TOKEN, embed_url: `/e/${EMBED_TOKEN}` },
        }),
      ]),
    );
    const consoleSpies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((m) =>
      vi.spyOn(console, m),
    );
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/embeds`]} />);

    await user.click(await screen.findByRole('button', { name: /new embed/i }));
    const dialog = await screen.findByRole('dialog', { name: /new embed/i });
    const typeSelect = within(dialog).getByLabelText(/^Widget type/);

    await user.selectOptions(typeSelect, 'search_console_performance');
    expect(within(dialog).getByLabelText(/date_range/)).toBeInTheDocument();
    expect(within(dialog).getByText(/dimensions/)).toBeInTheDocument();
    expect(within(dialog).queryByLabelText(/tracker_id/)).toBeNull();

    await user.selectOptions(typeSelect, 'serp_results');
    expect(within(dialog).getByLabelText(/snapshot_key/)).toBeInTheDocument();
    expect(within(dialog).queryByLabelText(/date_range/)).toBeNull();

    await user.selectOptions(typeSelect, 'rank_overview');
    expect(within(dialog).queryByLabelText(/snapshot_key/)).toBeNull();
    await user.type(within(dialog).getByLabelText(/^Title/), 'Pipeline ranks');
    await user.type(within(dialog).getByLabelText(/tracker_id/), TRACKER_ID);
    await user.click(within(dialog).getByRole('button', { name: /create embed/i }));

    const panel = await screen.findByRole('dialog', { name: /embed created/i });
    const post = api.requests().find((r) => r.method === 'POST');
    expect(post?.body).toEqual({
      widget_type: 'rank_overview',
      title: 'Pipeline ranks',
      config_json: { tracker_id: TRACKER_ID },
    });

    const absoluteUrl = `${window.location.origin}/e/${EMBED_TOKEN}`;
    expect(within(panel).getByTestId('embed-url')).toHaveTextContent(absoluteUrl);
    expect(within(panel).getByTestId('embed-url').textContent ?? '').toMatch(new RegExp(`/e/${EMBED_TOKEN}$`));
    expect(within(panel).getByTestId('embed-snippet').textContent).toBe(
      `<iframe src="${absoluteUrl}" width="100%" height="640" style="border:0" loading="lazy" referrerpolicy="no-referrer"></iframe>`,
    );
    const preview = within(panel).getByTitle('Embed preview');
    expect(preview).toHaveAttribute('src', `/e/${EMBED_TOKEN}`);
    expect(preview).toHaveAttribute('referrerpolicy', 'no-referrer');
    expect(panel).toHaveTextContent(/shown once/i);
    expect(panel).toHaveTextContent(/404/);
    assertNoScriptSandbox();

    await user.click(within(panel).getByRole('button', { name: /^done$/i }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /embed created/i })).toBeNull();
    });
    expect(document.body.innerHTML).not.toContain(EMBED_TOKEN);
    for (const store of [localStorage, sessionStorage]) {
      for (let i = 0; i < store.length; i += 1) {
        const key = store.key(i) ?? '';
        expect(`${key}=${store.getItem(key) ?? ''}`).not.toContain(EMBED_TOKEN);
      }
    }
    for (const spy of consoleSpies) {
      for (const call of spy.mock.calls) {
        expect(JSON.stringify(call)).not.toContain(EMBED_TOKEN);
      }
    }
    api.assertPositiveCallBudget();
  });

  it('revokes an embed after confirmation and shows the row as Revoked', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        embedsListRoute([embed()]),
        okRoute({
          method: 'POST',
          path: `${BASE}/embeds/${EMBED_ID}/revoke`,
          schema: RevokeEmbedResponseSchema,
          body: {
            embed: embed({ status: 'revoked', revoked_at: '2026-12-02T10:00:00Z' }),
            revoked: true,
          },
        }),
      ]),
    );
    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${P1}/embeds`]} />);

    const table = await screen.findByRole('table', { name: /embeds/i });
    const row = (await within(table).findByText('Pipeline ranks')).closest('tr')!;
    expect(within(row).getByText('Rank Overview')).toBeInTheDocument();
    expect(within(row).getByText('Active')).toBeInTheDocument();

    await user.click(within(row).getByRole('button', { name: /revoke/i }));
    const confirm = await screen.findByRole('dialog', { name: /revoke embed/i });
    expect(api.calls('POST', `${BASE}/embeds/${EMBED_ID}/revoke`)).toBe(0);
    await user.click(within(confirm).getByRole('button', { name: /^revoke$/i }));

    await waitFor(() => {
      expect(api.calls('POST', `${BASE}/embeds/${EMBED_ID}/revoke`)).toBe(1);
    });
    await waitFor(() => {
      expect(within(row).getByText('Revoked')).toBeInTheDocument();
    });
    expect(within(row).queryByRole('button', { name: /revoke/i })).toBeNull();
    api.assertPositiveCallBudget();
  });
});
