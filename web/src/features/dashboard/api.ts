import { z } from 'zod';
import { apiFetch } from '../../lib/api';

// Typed client for the project dashboard REST routes (spec 6.2). The schemas
// mirror internal/app/dashboard/{types,ports}.go JSON tags. Go nil slices
// arrive as JSON null, so list fields normalize null to [].

function list<T extends z.ZodType>(item: T) {
  return z
    .array(item)
    .nullable()
    .transform((value) => value ?? []);
}

function dashboardBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/dashboard`;
}

/** dashboard.CardStatus. */
export const CardStatusSchema = z.enum(['ok', 'empty', 'not_configured', 'stale', 'error']);
export type CardStatus = z.infer<typeof CardStatusSchema>;

/** dashboard.Section, in canonical order. */
export const DASHBOARD_SECTIONS = ['audit', 'search', 'rank', 'ai_vis'] as const;
export type DashboardSection = (typeof DASHBOARD_SECTIONS)[number];

/** dashboard.ProjectMeta. */
export const DashboardProjectSchema = z.object({
  id: z.string(),
  name: z.string(),
  brand_name: z.string().nullable(),
  domain: z.string().nullable(),
  default_country: z.string(),
  location_code: z.number().int(),
  default_language: z.string(),
});
export type DashboardProject = z.infer<typeof DashboardProjectSchema>;

/** dashboard.CardEnvelope[T]: fetched_at and refresh_error are omitempty. */
function cardEnvelope<T extends z.ZodType>(data: T) {
  return z.object({
    status: CardStatusSchema,
    fetched_at: z.string().optional(),
    stale: z.boolean(),
    refresh_in_progress: z.boolean(),
    refresh_error: z.string().optional(),
    data: data.nullable(),
  });
}

export const LighthouseAveragesSchema = z.object({
  performance: z.number().nullable(),
  accessibility: z.number().nullable(),
  best_practices: z.number().nullable(),
  seo: z.number().nullable(),
});

export const TopIssueSchema = z.object({
  issue_type: z.string(),
  severity: z.string(),
  affected_pages: z.number().int(),
});
export type TopIssue = z.infer<typeof TopIssueSchema>;

export const AuditSummarySchema = z.object({
  audit_id: z.string(),
  status: z.string(),
  start_url: z.string(),
  health_score: z.number().int().nullable(),
  pages_crawled: z.number().int(),
  pages_total: z.number().int(),
  current_phase: z.string(),
  critical_count: z.number().int(),
  warning_count: z.number().int(),
  info_count: z.number().int(),
  lighthouse_avg: LighthouseAveragesSchema.nullable(),
  started_at: z.string(),
  completed_at: z.string().nullable(),
  top_issues: list(TopIssueSchema),
});
export type AuditSummary = z.infer<typeof AuditSummarySchema>;

export const OpportunityItemSchema = z.object({
  query: z.string(),
  page: z.string(),
  clicks: z.number(),
  impressions: z.number(),
  position: z.number(),
});
export type OpportunityItem = z.infer<typeof OpportunityItemSchema>;

export const EmergingQuerySchema = z.object({
  query: z.string(),
  impressions: z.number(),
});
export type EmergingQuery = z.infer<typeof EmergingQuerySchema>;

export const GscSummarySchema = z.object({
  connected: z.boolean(),
  site_url: z.string().nullable(),
  window_days: z.number().int(),
  clicks: z.number(),
  impressions: z.number(),
  ctr: z.number(),
  avg_position: z.number().nullable(),
  striking_distance: list(OpportunityItemSchema),
  emerging_queries: list(EmergingQuerySchema),
  baseline_truncated: z.boolean(),
});

export const Ga4SummarySchema = z.object({
  connected: z.boolean(),
  property_display_name: z.string().nullable(),
  organic_sessions: z.number().nullable(),
  key_events: z.number().nullable(),
});

export const SearchSummarySchema = z.object({
  gsc: GscSummarySchema,
  ga4: Ga4SummarySchema,
});
export type SearchSummary = z.infer<typeof SearchSummarySchema>;

export const RankMoverSchema = z.object({
  keyword: z.string(),
  previous: z.number().int(),
  current: z.number().int(),
  delta: z.number().int(),
});
export type RankMover = z.infer<typeof RankMoverSchema>;

export const RankSummarySchema = z.object({
  trackers_count: z.number().int(),
  tracked_keywords_count: z.number().int(),
  last_successful_run_at: z.string().nullable(),
  top_3: z.number().int(),
  top_10: z.number().int(),
  top_20: z.number().int(),
  not_ranked: z.number().int(),
  avg_position: z.number().nullable(),
  top_gainers: list(RankMoverSchema),
  top_losers: list(RankMoverSchema),
});
export type RankSummary = z.infer<typeof RankSummarySchema>;

/**
 * dashboard.AIVisSummary. comparison is a plain string on the wire; the
 * coverage gate is "mention_change and citation_change are null unless
 * comparison === 'comparable'".
 */
export const AIVisSummarySchema = z.object({
  tracker_enabled: z.boolean(),
  active_engines: list(z.string()),
  latest_run_status: z.string().nullable(),
  days: z.number().int(),
  comparison: z.string(),
  coverage_pct: z.number(),
  mention_rate: z.number().nullable(),
  citation_rate: z.number().nullable(),
  mention_change: z.number().nullable(),
  citation_change: z.number().nullable(),
  evaluator_degraded: z.boolean(),
});
export type AIVisSummary = z.infer<typeof AIVisSummarySchema>;

export const AuditCardSchema = cardEnvelope(AuditSummarySchema);
export const SearchCardSchema = cardEnvelope(SearchSummarySchema);
export const RankCardSchema = cardEnvelope(RankSummarySchema);
export const AIVisCardSchema = cardEnvelope(AIVisSummarySchema);
export type AuditCard = z.infer<typeof AuditCardSchema>;
export type SearchCard = z.infer<typeof SearchCardSchema>;
export type RankCard = z.infer<typeof RankCardSchema>;
export type AIVisCard = z.infer<typeof AIVisCardSchema>;

/** dashboard.DashboardResponse. */
export const DashboardResponseSchema = z.object({
  project: DashboardProjectSchema,
  cards: z.object({
    audit: AuditCardSchema,
    search: SearchCardSchema,
    rank: RankCardSchema,
    ai_vis: AIVisCardSchema,
  }),
  generated_at: z.string(),
});
export type DashboardResponse = z.infer<typeof DashboardResponseSchema>;

/** GET /dashboard; force_refresh=true bypasses the freshness window. */
export async function getDashboard(projectId: string, forceRefresh = false): Promise<DashboardResponse> {
  const query = forceRefresh ? '?force_refresh=true' : '';
  return apiFetch(`${dashboardBase(projectId)}${query}`, DashboardResponseSchema);
}

/** POST /dashboard/refresh; omitted sections refresh every card. */
export async function refreshDashboard(
  projectId: string,
  sections?: ReadonlyArray<DashboardSection>,
): Promise<DashboardResponse> {
  const body = sections && sections.length > 0 ? { sections: [...sections] } : {};
  return apiFetch(`${dashboardBase(projectId)}/refresh`, DashboardResponseSchema, {
    method: 'POST',
    body,
  });
}
