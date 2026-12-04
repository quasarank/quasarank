import { describe, expect, it } from 'vitest';
import { z } from 'zod';
import {
  CardStatusSchema,
  DashboardResponseSchema,
  getDashboard,
  refreshDashboard,
  type DashboardResponse,
} from '../features/dashboard/api';
import {
  CreateEmbedResponseSchema,
  EmbedViewSchema,
  EmbedsListResponseSchema,
  RevokeEmbedResponseSchema,
  createEmbed,
  listEmbeds,
  revokeEmbed,
} from '../features/embeds/api';
import {
  DeleteReportResponseSchema,
  DeleteTemplateResponseSchema,
  ReportDetailResponseSchema,
  ReportMetadataSchema,
  ReportTemplateSchema,
  ReportsListResponseSchema,
  SaveReportResponseSchema,
  SaveTemplateResponseSchema,
  ShareReportResponseSchema,
  TemplatesListResponseSchema,
  UnshareReportResponseSchema,
  UpdateReportResponseSchema,
  UpdateTemplateResponseSchema,
  deleteReport,
  deleteTemplate,
  getReport,
  listReports,
  listTemplates,
  saveReport,
  saveTemplate,
  shareReport,
  unshareReport,
  updateReport,
  updateTemplate,
} from '../features/reports/api';
import { errorRoute, mockApiRoutes, okRoute } from '../test/api-fixtures';

// Fixtures mirror the Go JSON tags exactly:
// - dashboard.DashboardResponse, ProjectMeta, CardEnvelope[T] and the four
//   summaries (internal/app/dashboard/{types,ports}.go);
// - reports.ReportMetadata and reports.ReportTemplate (internal/app/reports/types.go)
//   inside the map[string]any bodies of reports_handlers.go;
// - embeds.EmbedView and embeds.CreateResult (internal/app/embeds/types.go)
//   inside the bodies of embeds_handlers.go.

const PROJECT_ID = '11111111-1111-4111-8111-111111111111';
const REPORT_ID = '22222222-2222-4222-8222-222222222222';
const TEMPLATE_ID = '33333333-3333-4333-8333-333333333333';
const BUILTIN_TEMPLATE_ID = '00000000-0000-4000-8000-000000000001';
const EMBED_ID = '44444444-4444-4444-8444-444444444444';
const AUDIT_ID = '55555555-5555-4555-8555-555555555555';
const SHARE_TOKEN = 'AbCdEfGhIjKlMnOpQrStUvWxYz012345';
const EMBED_TOKEN = 'ZyXwVuTsRqPoNmLkJiHgFeDcBa987654';
const BASE = `/api/v1/projects/${PROJECT_ID}`;

function dashboardFixture(): DashboardResponse {
  return {
    project: {
      id: PROJECT_ID,
      name: 'Acme',
      brand_name: 'Acme Cloud',
      domain: 'acme.io',
      default_country: 'US',
      location_code: 2840,
      default_language: 'en',
    },
    cards: {
      audit: {
        status: 'ok',
        fetched_at: '2026-12-01T10:00:00Z',
        stale: false,
        refresh_in_progress: false,
        data: {
          audit_id: AUDIT_ID,
          status: 'completed',
          start_url: 'https://acme.io/',
          health_score: 87,
          pages_crawled: 120,
          pages_total: 120,
          current_phase: 'done',
          critical_count: 2,
          warning_count: 14,
          info_count: 30,
          lighthouse_avg: { performance: 0.91, accessibility: null, best_practices: 0.88, seo: 0.97 },
          started_at: '2026-12-01T09:00:00Z',
          completed_at: '2026-12-01T09:20:00Z',
          top_issues: [{ issue_type: 'missing_title', severity: 'critical', affected_pages: 2 }],
        },
      },
      search: {
        status: 'stale',
        fetched_at: '2026-11-30T10:00:00Z',
        stale: true,
        refresh_in_progress: false,
        refresh_error: 'search console unavailable',
        data: {
          gsc: {
            connected: true,
            site_url: 'sc-domain:acme.io',
            window_days: 28,
            clicks: 1200,
            impressions: 54000,
            ctr: 0.0222,
            avg_position: null,
            striking_distance: [
              { query: 'b2b saas seo', page: 'https://acme.io/blog', clicks: 4, impressions: 900, position: 8.2 },
            ],
            emerging_queries: [],
            baseline_truncated: true,
          },
          ga4: { connected: false, property_display_name: null, organic_sessions: null, key_events: null },
        },
      },
      rank: {
        status: 'empty',
        stale: false,
        refresh_in_progress: true,
        data: {
          trackers_count: 1,
          tracked_keywords_count: 0,
          last_successful_run_at: null,
          top_3: 0,
          top_10: 0,
          top_20: 0,
          not_ranked: 0,
          avg_position: null,
          top_gainers: [],
          top_losers: [{ keyword: 'soc 2 tool', previous: 4, current: 9, delta: -5 }],
        },
      },
      ai_vis: {
        status: 'not_configured',
        stale: false,
        refresh_in_progress: false,
        data: null,
      },
    },
    generated_at: '2026-12-01T10:00:05Z',
  };
}

const reportMetadata = {
  id: REPORT_ID,
  project_id: PROJECT_ID,
  title: 'Q4 SEO review',
  description: 'Quarterly organic summary',
  size_bytes: 2048,
  skill: 'seo-report',
  template_id: BUILTIN_TEMPLATE_ID,
  created_by: 'agent',
  shared: false,
  shared_at: null,
  created_at: '2026-12-01T10:00:00Z',
  updated_at: '2026-12-01T11:00:00Z',
} satisfies z.input<typeof ReportMetadataSchema>;

const sharedReportMetadata = {
  ...reportMetadata,
  skill: null,
  template_id: null,
  created_by: 'user',
  shared: true,
  shared_at: '2026-12-02T08:00:00Z',
} satisfies z.input<typeof ReportMetadataSchema>;

const builtinTemplate = {
  id: BUILTIN_TEMPLATE_ID,
  project_id: null,
  name: 'Executive summary',
  description: 'One-page B2B SaaS SEO and GEO summary',
  instructions: 'Lead with outcomes.',
  html_template: '<!doctype html><html><body><h1>{{title}}</h1></body></html>',
  created_by: 'system',
  is_builtin: true,
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
} satisfies z.input<typeof ReportTemplateSchema>;

const projectTemplate = {
  ...builtinTemplate,
  id: TEMPLATE_ID,
  project_id: PROJECT_ID,
  name: 'Board update',
  created_by: 'user',
  is_builtin: false,
} satisfies z.input<typeof ReportTemplateSchema>;

const activeEmbed = {
  id: EMBED_ID,
  project_id: PROJECT_ID,
  widget_type: 'search_console_performance',
  title: 'Search performance',
  config_json: { date_range: 'last_28_days', dimensions: ['query', 'page'] },
  status: 'active',
  revoked_at: null,
  created_at: '2026-12-01T10:00:00Z',
} satisfies z.input<typeof EmbedViewSchema>;

const revokedEmbed = {
  ...activeEmbed,
  config_json: {},
  status: 'revoked',
  revoked_at: '2026-12-02T10:00:00Z',
} satisfies z.input<typeof EmbedViewSchema>;

describe('wire fixtures match the Go response structs', () => {
  it('parses one fixture per schema', () => {
    expect(DashboardResponseSchema.parse(dashboardFixture()).cards.ai_vis.data).toBeNull();
    expect(ReportMetadataSchema.parse(reportMetadata).created_by).toBe('agent');
    expect(
      ReportsListResponseSchema.parse({ reports: [reportMetadata], total_count: 1, remaining: 9999 }).reports,
    ).toHaveLength(1);
    expect(ReportsListResponseSchema.parse({ reports: null, total_count: 0, remaining: 10000 }).reports).toEqual([]);
    expect(SaveReportResponseSchema.parse({ report: reportMetadata, created: true }).created).toBe(true);
    expect(UpdateReportResponseSchema.parse({ report: reportMetadata }).report.id).toBe(REPORT_ID);
    expect(ReportDetailResponseSchema.parse({ report: reportMetadata }).share_url).toBeUndefined();
    expect(
      ReportDetailResponseSchema.parse({
        report: sharedReportMetadata,
        html: '<html></html>',
        share_url: `/r/share/${SHARE_TOKEN}`,
      }).share_url,
    ).toBe(`/r/share/${SHARE_TOKEN}`);
    expect(DeleteReportResponseSchema.parse({ deleted: true, id: REPORT_ID }).id).toBe(REPORT_ID);
    expect(
      ShareReportResponseSchema.parse({
        report: sharedReportMetadata,
        share_token: SHARE_TOKEN,
        share_url: `/r/share/${SHARE_TOKEN}`,
        already_shared: false,
      }).share_token,
    ).toBe(SHARE_TOKEN);
    expect(UnshareReportResponseSchema.parse({ report: reportMetadata, revoked: true }).revoked).toBe(true);
    expect(ReportTemplateSchema.parse(builtinTemplate).is_builtin).toBe(true);
    expect(
      TemplatesListResponseSchema.parse({ templates: [builtinTemplate, projectTemplate], remaining: 9 }).templates,
    ).toHaveLength(2);
    expect(SaveTemplateResponseSchema.parse({ template: projectTemplate, created: false }).created).toBe(false);
    expect(UpdateTemplateResponseSchema.parse({ template: projectTemplate }).template.id).toBe(TEMPLATE_ID);
    expect(DeleteTemplateResponseSchema.parse({ deleted: true, id: TEMPLATE_ID }).deleted).toBe(true);
    expect(EmbedViewSchema.parse(revokedEmbed).status).toBe('revoked');
    expect(EmbedsListResponseSchema.parse({ embeds: [activeEmbed, revokedEmbed] }).embeds).toHaveLength(2);
    expect(
      CreateEmbedResponseSchema.parse({ embed: activeEmbed, token: EMBED_TOKEN, embed_url: `/e/${EMBED_TOKEN}` })
        .embed_url,
    ).toBe(`/e/${EMBED_TOKEN}`);
    expect(RevokeEmbedResponseSchema.parse({ embed: revokedEmbed, revoked: true }).embed.revoked_at).not.toBeNull();
  });

  it('normalizes Go nil slices to empty arrays', () => {
    const fixture = dashboardFixture();
    const wire = structuredClone(fixture) as unknown as {
      cards: { audit: { data: { top_issues: unknown } }; rank: { data: { top_gainers: unknown } } };
    };
    wire.cards.audit.data.top_issues = null;
    wire.cards.rank.data.top_gainers = null;
    const parsed = DashboardResponseSchema.parse(wire);
    expect(parsed.cards.audit.data?.top_issues).toEqual([]);
    expect(parsed.cards.rank.data?.top_gainers).toEqual([]);
  });

  it('rejects values outside the Go enums', () => {
    expect(CardStatusSchema.options).toEqual(['ok', 'empty', 'not_configured', 'stale', 'error']);
    expect(() => ReportMetadataSchema.parse({ ...reportMetadata, created_by: 'system' })).toThrow();
    expect(() => EmbedViewSchema.parse({ ...activeEmbed, widget_type: 'map_grid' })).toThrow();
    expect(() => EmbedViewSchema.parse({ ...activeEmbed, status: 'archived' })).toThrow();
  });
});

describe('dashboard client', () => {
  it('parses the 4-card dashboard and honors force_refresh', async () => {
    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: `${BASE}/dashboard`, search: '', schema: DashboardResponseSchema, body: dashboardFixture() }),
      okRoute({
        method: 'GET',
        path: `${BASE}/dashboard`,
        search: '?force_refresh=true',
        schema: DashboardResponseSchema,
        body: dashboardFixture(),
      }),
      okRoute({ method: 'POST', path: `${BASE}/dashboard/refresh`, schema: DashboardResponseSchema, body: dashboardFixture() }),
    ]);

    const res = await getDashboard(PROJECT_ID);
    expect(Object.keys(res.cards)).toEqual(['audit', 'search', 'rank', 'ai_vis']);
    expect(res.cards.audit.data?.health_score).toBe(87);
    expect(res.cards.search.refresh_error).toBe('search console unavailable');
    expect(res.cards.search.data?.gsc.baseline_truncated).toBe(true);
    expect(res.cards.rank.refresh_in_progress).toBe(true);
    expect(res.cards.ai_vis.status).toBe('not_configured');

    await getDashboard(PROJECT_ID, true);
    await refreshDashboard(PROJECT_ID, ['audit', 'ai_vis']);
    await refreshDashboard(PROJECT_ID);

    const posts = api.requests().filter((r) => r.method === 'POST');
    expect(posts.map((r) => r.body)).toEqual([{ sections: ['audit', 'ai_vis'] }, {}]);
    expect(api.calls('GET', `${BASE}/dashboard`, '?force_refresh=true')).toBe(1);
    api.assertPositiveCallBudget(3);
  });

  it('throws when a card status is outside the enum', async () => {
    const wire = structuredClone(dashboardFixture()) as unknown as { cards: { rank: { status: string } } };
    wire.cards.rank.status = 'bogus';
    const api = mockApiRoutes([
      { method: 'GET', path: `${BASE}/dashboard`, status: 200, body: wire, label: 'GET bogus dashboard' },
    ]);
    await expect(getDashboard(PROJECT_ID)).rejects.toThrow();
    api.assertPositiveCallBudget(3);
  });
});

describe('reports and templates client', () => {
  it('shares with rotate:true and reads share_url from the detail', async () => {
    const shareBody = {
      report: sharedReportMetadata,
      share_token: SHARE_TOKEN,
      share_url: `/r/share/${SHARE_TOKEN}`,
      already_shared: false,
    };
    const api = mockApiRoutes([
      okRoute({ method: 'POST', path: `${BASE}/reports/${REPORT_ID}/share`, schema: ShareReportResponseSchema, body: shareBody }),
      okRoute({
        method: 'GET',
        path: `${BASE}/reports/${REPORT_ID}`,
        search: '?include_html=true',
        schema: ReportDetailResponseSchema,
        body: { report: sharedReportMetadata, html: '<html></html>', share_url: `/r/share/${SHARE_TOKEN}` },
      }),
      okRoute({
        method: 'GET',
        path: `${BASE}/reports/${REPORT_ID}`,
        search: '',
        schema: ReportDetailResponseSchema,
        body: { report: reportMetadata },
      }),
      okRoute({
        method: 'DELETE',
        path: `${BASE}/reports/${REPORT_ID}/share`,
        schema: UnshareReportResponseSchema,
        body: { report: reportMetadata, revoked: true },
      }),
    ]);

    const shared = await shareReport(PROJECT_ID, REPORT_ID, true);
    expect(shared.share_url).toBe(`/r/share/${SHARE_TOKEN}`);
    await shareReport(PROJECT_ID, REPORT_ID);
    const detail = await getReport(PROJECT_ID, REPORT_ID, true);
    expect(detail.html).toBe('<html></html>');
    expect(detail.share_url).toBe(`/r/share/${SHARE_TOKEN}`);
    const plain = await getReport(PROJECT_ID, REPORT_ID);
    expect(plain.share_url).toBeUndefined();
    const unshared = await unshareReport(PROJECT_ID, REPORT_ID);
    expect(unshared.report.shared).toBe(false);

    const shareCalls = api.requests().filter((r) => r.url.endsWith('/share') && r.method === 'POST');
    expect(shareCalls[0]!.body).toEqual({ rotate: true });
    expect(shareCalls[1]!.body).toEqual({ rotate: false });
    api.assertPositiveCallBudget(3);
  });

  it('lists, saves, updates and deletes reports with the spec bodies', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'GET',
        path: `${BASE}/reports`,
        search: '?limit=50&offset=100',
        schema: ReportsListResponseSchema,
        body: { reports: [reportMetadata], total_count: 101, remaining: 9899 },
      }),
      okRoute({
        method: 'GET',
        path: `${BASE}/reports`,
        search: '',
        schema: ReportsListResponseSchema,
        body: { reports: [], total_count: 0, remaining: 10000 },
      }),
      okRoute({
        method: 'POST',
        path: `${BASE}/reports`,
        status: 201,
        schema: SaveReportResponseSchema,
        body: { report: reportMetadata, created: true },
      }),
      okRoute({ method: 'PUT', path: `${BASE}/reports/${REPORT_ID}`, schema: UpdateReportResponseSchema, body: { report: reportMetadata } }),
      okRoute({ method: 'DELETE', path: `${BASE}/reports/${REPORT_ID}`, schema: DeleteReportResponseSchema, body: { deleted: true, id: REPORT_ID } }),
    ]);

    const page = await listReports(PROJECT_ID, { limit: 50, offset: 100 });
    expect(page.total_count).toBe(101);
    expect(page.reports[0]).not.toHaveProperty('html');
    await listReports(PROJECT_ID);
    const saved = await saveReport(PROJECT_ID, {
      title: 'Q4 SEO review',
      html: '<!doctype html><html></html>',
      template_id: BUILTIN_TEMPLATE_ID,
    });
    expect(saved.created).toBe(true);
    await updateReport(PROJECT_ID, REPORT_ID, { title: 'Q4 SEO review', html: '<html></html>', template_id: null });
    const deleted = await deleteReport(PROJECT_ID, REPORT_ID);
    expect(deleted).toEqual({ deleted: true, id: REPORT_ID });

    const bodies = api.requests().filter((r) => r.method === 'POST' || r.method === 'PUT').map((r) => r.body);
    expect(bodies).toEqual([
      { title: 'Q4 SEO review', html: '<!doctype html><html></html>', template_id: BUILTIN_TEMPLATE_ID },
      { title: 'Q4 SEO review', html: '<html></html>', template_id: null },
    ]);
    api.assertPositiveCallBudget(3);
  });

  it('lists, saves, updates and deletes templates', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'GET',
        path: `${BASE}/templates`,
        schema: TemplatesListResponseSchema,
        body: { templates: [builtinTemplate, projectTemplate], remaining: 9 },
      }),
      okRoute({
        method: 'POST',
        path: `${BASE}/templates`,
        status: 201,
        schema: SaveTemplateResponseSchema,
        body: { template: projectTemplate, created: true },
      }),
      okRoute({
        method: 'PUT',
        path: `${BASE}/templates/${TEMPLATE_ID}`,
        schema: UpdateTemplateResponseSchema,
        body: { template: projectTemplate },
      }),
      okRoute({
        method: 'DELETE',
        path: `${BASE}/templates/${TEMPLATE_ID}`,
        schema: DeleteTemplateResponseSchema,
        body: { deleted: true, id: TEMPLATE_ID },
      }),
    ]);

    const list = await listTemplates(PROJECT_ID);
    expect(list.templates.map((t) => t.is_builtin)).toEqual([true, false]);
    expect(list.remaining).toBe(9);
    const input = { name: 'Board update', description: 'Monthly', html_template: '<html></html>' };
    await saveTemplate(PROJECT_ID, input);
    await updateTemplate(PROJECT_ID, TEMPLATE_ID, { ...input, instructions: 'Short.' });
    await deleteTemplate(PROJECT_ID, TEMPLATE_ID);

    const bodies = api.requests().filter((r) => r.method === 'POST' || r.method === 'PUT').map((r) => r.body);
    expect(bodies).toEqual([input, { ...input, instructions: 'Short.' }]);
    api.assertPositiveCallBudget(3);
  });

  it('surfaces a built-in template conflict as an error', async () => {
    const api = mockApiRoutes([
      errorRoute({
        method: 'DELETE',
        path: `${BASE}/templates/${BUILTIN_TEMPLATE_ID}`,
        status: 409,
        error: { error: 'built-in templates cannot be deleted', code: 'CONFLICT' },
      }),
    ]);
    await expect(deleteTemplate(PROJECT_ID, BUILTIN_TEMPLATE_ID)).rejects.toMatchObject({ status: 409, code: 'CONFLICT' });
    api.assertPositiveCallBudget(3);
  });
});

describe('embeds client', () => {
  it('lists, creates and revokes embeds', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'GET',
        path: `${BASE}/embeds`,
        search: '?include_revoked=true',
        schema: EmbedsListResponseSchema,
        body: { embeds: [activeEmbed, revokedEmbed] },
      }),
      okRoute({ method: 'GET', path: `${BASE}/embeds`, search: '', schema: EmbedsListResponseSchema, body: { embeds: [activeEmbed] } }),
      okRoute({
        method: 'POST',
        path: `${BASE}/embeds`,
        status: 201,
        schema: CreateEmbedResponseSchema,
        body: { embed: activeEmbed, token: EMBED_TOKEN, embed_url: `/e/${EMBED_TOKEN}` },
      }),
      okRoute({
        method: 'POST',
        path: `${BASE}/embeds/${EMBED_ID}/revoke`,
        schema: RevokeEmbedResponseSchema,
        body: { embed: revokedEmbed, revoked: true },
      }),
    ]);

    expect((await listEmbeds(PROJECT_ID, true)).embeds).toHaveLength(2);
    expect((await listEmbeds(PROJECT_ID)).embeds).toHaveLength(1);
    const created = await createEmbed(PROJECT_ID, {
      widget_type: 'search_console_performance',
      title: 'Search performance',
      config_json: { date_range: 'last_28_days' },
    });
    expect(created.embed_url).toBe(`/e/${EMBED_TOKEN}`);
    const revoked = await revokeEmbed(PROJECT_ID, EMBED_ID);
    expect(revoked.embed.status).toBe('revoked');

    const posts = api.requests().filter((r) => r.method === 'POST').map((r) => r.body);
    expect(posts).toEqual([
      { widget_type: 'search_console_performance', title: 'Search performance', config_json: { date_range: 'last_28_days' } },
      {},
    ]);
    api.assertPositiveCallBudget(3);
  });
});
