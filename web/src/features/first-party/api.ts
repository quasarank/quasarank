import { z } from 'zod';
import { ApiError, apiFetch } from '../../lib/api';

// Typed clients for the first-party Google OAuth, Search Console, opportunity
// and IndexNow REST routes. Every response is parsed with its schema. Go nil
// slices arrive as JSON null, so list fields normalize null to [].

function list<T extends z.ZodType>(item: T) {
  return z
    .array(item)
    .nullable()
    .transform((value) => value ?? []);
}

function projectBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}`;
}

function withQuery(path: string, params: Record<string, string | number | boolean | undefined>): string {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === '') {
      continue;
    }
    query.set(key, String(value));
  }
  const qs = query.toString();
  return qs ? `${path}?${qs}` : path;
}

// ---------------------------------------------------------------------------
// Google OAuth status, consent start and disconnect
// ---------------------------------------------------------------------------

/** Persisted Google auth statuses (google.AuthStatus* in Go). */
export const GOOGLE_AUTH_STATUSES = ['active', 'requires_reconnect', 'api_disabled'] as const;
export type GoogleAuthStatus = (typeof GOOGLE_AUTH_STATUSES)[number];

export type GoogleProvider = 'gsc' | 'ga4';

export const GscConnectionStatusSchema = z.object({
  connected: z.boolean(),
  auth_status: z.string().nullable(),
  site_url: z.string().nullable(),
  account_email: z.string().nullable(),
  last_error_code: z.string().nullable(),
});
export type GscConnectionStatus = z.infer<typeof GscConnectionStatusSchema>;

export const Ga4ConnectionStatusSchema = z.object({
  connected: z.boolean(),
  auth_status: z.string().nullable(),
  property_id: z.string().nullable(),
  property_display_name: z.string().nullable(),
  property_time_zone: z.string().nullable(),
  property_currency_code: z.string().nullable(),
  account_email: z.string().nullable(),
  last_error_code: z.string().nullable(),
});
export type Ga4ConnectionStatus = z.infer<typeof Ga4ConnectionStatusSchema>;

export const GoogleStatusSchema = z.object({
  oauth_configured: z.boolean(),
  gsc: GscConnectionStatusSchema,
  ga4: Ga4ConnectionStatusSchema,
});
export type GoogleStatus = z.infer<typeof GoogleStatusSchema>;

export const GoogleOAuthStartSchema = z.object({
  authorization_url: z.string(),
  redirect_uri: z.string(),
  state_expires_at: z.string(),
});
export type GoogleOAuthStart = z.infer<typeof GoogleOAuthStartSchema>;

export const GoogleDisconnectSchema = z.object({
  disconnected: z.boolean(),
  token_revoked: z.boolean(),
});
export type GoogleDisconnect = z.infer<typeof GoogleDisconnectSchema>;

export interface StartGoogleOAuthInput {
  provider: GoogleProvider | 'both';
  return_path?: string;
  use_dedicated_callback?: boolean;
}

export async function getGoogleStatus(projectId: string): Promise<GoogleStatus> {
  return apiFetch(`${projectBase(projectId)}/google/status`, GoogleStatusSchema);
}

export async function startGoogleOAuth(
  projectId: string,
  input: StartGoogleOAuthInput,
): Promise<GoogleOAuthStart> {
  return apiFetch(`${projectBase(projectId)}/google/oauth/start`, GoogleOAuthStartSchema, {
    method: 'POST',
    body: input,
  });
}

export async function disconnectGoogle(
  projectId: string,
  provider: GoogleProvider,
): Promise<GoogleDisconnect> {
  return apiFetch(
    `${projectBase(projectId)}/google/${encodeURIComponent(provider)}`,
    GoogleDisconnectSchema,
    { method: 'DELETE' },
  );
}

// ---------------------------------------------------------------------------
// Search Console sites and binding
// ---------------------------------------------------------------------------

export const GscSiteSchema = z.object({
  site_url: z.string(),
  permission_level: z.string(),
  is_selected: z.boolean(),
});
export type GscSite = z.infer<typeof GscSiteSchema>;

export const GscSitesSchema = z.object({
  sites: list(GscSiteSchema),
  selected_site_url: z.string().nullable(),
  cached: z.boolean(),
});
export type GscSites = z.infer<typeof GscSitesSchema>;

export const GscBoundSiteSchema = z.object({
  site_url: z.string(),
  permission_level: z.string(),
  account_email: z.string().nullable(),
});
export type GscBoundSite = z.infer<typeof GscBoundSiteSchema>;

/** A site the account can see but cannot read data for; binding it is a 403. */
export const GSC_UNVERIFIED_PERMISSION = 'siteUnverifiedUser';

export async function listGscSites(
  projectId: string,
  options: { refresh?: boolean } = {},
): Promise<GscSites> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/gsc/sites`, { refresh: options.refresh ? true : undefined }),
    GscSitesSchema,
  );
}

export async function bindGscSite(projectId: string, siteUrl: string): Promise<GscBoundSite> {
  return apiFetch(`${projectBase(projectId)}/gsc/site`, GscBoundSiteSchema, {
    method: 'PUT',
    body: { site_url: siteUrl },
  });
}

// ---------------------------------------------------------------------------
// Search Analytics
// ---------------------------------------------------------------------------

export type GscSearchType = 'web' | 'discover' | 'googleNews';

export interface GscFilter {
  dimension: string;
  operator: string;
  expression: string;
}

export interface GscPerformanceRequest {
  type?: GscSearchType;
  date_range?: string;
  start_date?: string;
  end_date?: string;
  dimensions?: string[];
  filters?: GscFilter[];
  row_limit?: number;
  start_row?: number;
  min_position?: number;
  max_position?: number;
  min_impressions?: number;
  data_state?: string;
  refresh?: boolean;
}

/** One flat performance row: dimension names are keys beside the metrics. */
export const GscPerformanceRowSchema = z
  .object({
    clicks: z.number(),
    impressions: z.number(),
    ctr: z.number(),
    position: z.number().nullable(),
  })
  .catchall(z.string());
export type GscPerformanceRow = z.infer<typeof GscPerformanceRowSchema>;

export const GscPerformanceSchema = z.object({
  site_url: z.string(),
  start_date: z.string(),
  end_date: z.string(),
  dimensions: list(z.string()),
  request: z.record(z.string(), z.unknown()),
  row_count: z.number().int(),
  rows: list(GscPerformanceRowSchema),
  has_more: z.boolean(),
  next_start_row: z.number().int().nullable(),
  cached: z.boolean(),
});
export type GscPerformance = z.infer<typeof GscPerformanceSchema>;

export async function queryGscPerformance(
  projectId: string,
  request: GscPerformanceRequest = {},
): Promise<GscPerformance> {
  return apiFetch(`${projectBase(projectId)}/gsc/performance`, GscPerformanceSchema, {
    method: 'POST',
    body: request,
  });
}

// ---------------------------------------------------------------------------
// Search Performance dashboard (overview, table, changes, detail)
// ---------------------------------------------------------------------------

/** The Spec 4.2 date presets (gsc.PresetLast* in daterange.go). */
export type GscDashboardRange =
  | 'last_7_days'
  | 'last_28_days'
  | 'last_3_months'
  | 'last_6_months'
  | 'last_12_months'
  | 'last_16_months';
export type GscDashboardDimension = 'query' | 'page';

export interface GscDashboardFilter {
  type?: GscSearchType;
  range?: GscDashboardRange;
  device?: string;
  country?: string;
  brand_filter?: 'BRANDED' | 'NON_BRANDED' | '';
  page_text?: string;
  page_match?: string;
  query_text?: string;
  query_match?: string;
  refresh?: boolean;
}

function dashboardParams(
  filter: GscDashboardFilter,
): Record<string, string | number | boolean | undefined> {
  return {
    type: filter.type,
    range: filter.range,
    device: filter.device,
    country: filter.country,
    brand_filter: filter.brand_filter,
    page_text: filter.page_text,
    page_match: filter.page_match,
    query_text: filter.query_text,
    query_match: filter.query_match,
    refresh: filter.refresh ? true : undefined,
  };
}

export const GscDateRangeSchema = z.object({
  preset: z.string(),
  start_date: z.string(),
  end_date: z.string(),
  prev_start_date: z.string().nullable(),
  prev_end_date: z.string().nullable(),
});
export type GscDateRange = z.infer<typeof GscDateRangeSchema>;

export const GscTotalsSchema = z.object({
  clicks: z.number(),
  impressions: z.number(),
  ctr: z.number(),
  position: z.number().nullable(),
});
export type GscTotals = z.infer<typeof GscTotalsSchema>;

export const GscTrendPointSchema = z.object({
  date: z.string(),
  clicks: z.number(),
  impressions: z.number(),
  ctr: z.number(),
  position: z.number().nullable(),
});
export type GscTrendPoint = z.infer<typeof GscTrendPointSchema>;

export const GscQueryPageRowSchema = z.object({
  query: z.string(),
  page: z.string(),
  clicks: z.number(),
  impressions: z.number(),
  ctr: z.number(),
  position: z.number(),
});
export type GscQueryPageRow = z.infer<typeof GscQueryPageRowSchema>;

export const GscCountryRowSchema = z.object({
  country: z.string(),
  clicks: z.number(),
  impressions: z.number(),
});
export type GscCountryRow = z.infer<typeof GscCountryRowSchema>;

export const GscOverviewSchema = z.object({
  connected: z.boolean(),
  range: GscDateRangeSchema,
  brand_classified: z.boolean().optional(),
  totals: GscTotalsSchema,
  prev_totals: GscTotalsSchema.nullable(),
  trend: list(GscTrendPointSchema),
  prev_trend: list(GscTrendPointSchema),
  striking_distance: list(GscQueryPageRowSchema),
  countries: list(GscCountryRowSchema),
});
export type GscOverview = z.infer<typeof GscOverviewSchema>;

export const GscTableRowSchema = z.object({
  key: z.string(),
  clicks: z.number(),
  impressions: z.number(),
  ctr: z.number(),
  position: z.number().nullable(),
  prev_clicks: z.number().nullable(),
});
export type GscTableRow = z.infer<typeof GscTableRowSchema>;

export const GscTableSchema = z.object({
  connected: z.boolean(),
  dimension: z.string(),
  page: z.number().int(),
  page_size: z.number().int(),
  has_next_page: z.boolean(),
  total_count: z.number().int().nullable(),
  rows: list(GscTableRowSchema),
});
export type GscTable = z.infer<typeof GscTableSchema>;

export const GscClickChangeSchema = z.object({
  key: z.string(),
  current_clicks: z.number(),
  previous_clicks: z.number(),
  delta: z.number(),
});
export type GscClickChange = z.infer<typeof GscClickChangeSchema>;

export const GscChangesSchema = z.object({
  connected: z.boolean(),
  gained: list(GscClickChangeSchema),
  lost: list(GscClickChangeSchema),
});
export type GscChanges = z.infer<typeof GscChangesSchema>;

export const GscDetailSchema = z.object({
  connected: z.boolean(),
  totals: GscTotalsSchema,
  prev_totals: GscTotalsSchema.nullable(),
  trend: list(GscTrendPointSchema),
  prev_trend: list(GscTrendPointSchema),
  related: list(GscTableRowSchema),
});
export type GscDetail = z.infer<typeof GscDetailSchema>;

export async function getGscOverview(
  projectId: string,
  filter: GscDashboardFilter = {},
): Promise<GscOverview> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/gsc/overview`, dashboardParams(filter)),
    GscOverviewSchema,
  );
}

export async function getGscTable(
  projectId: string,
  query: GscDashboardFilter & { dimension?: GscDashboardDimension; page?: number; size?: number } = {},
): Promise<GscTable> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/gsc/table`, {
      ...dashboardParams(query),
      dimension: query.dimension,
      page: query.page,
      size: query.size,
    }),
    GscTableSchema,
  );
}

export async function getGscChanges(
  projectId: string,
  query: GscDashboardFilter & { dimension?: GscDashboardDimension } = {},
): Promise<GscChanges> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/gsc/changes`, {
      ...dashboardParams(query),
      dimension: query.dimension,
    }),
    GscChangesSchema,
  );
}

export async function getGscDetail(
  projectId: string,
  query: GscDashboardFilter & { dimension?: GscDashboardDimension; key: string },
): Promise<GscDetail> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/gsc/detail`, {
      ...dashboardParams(query),
      dimension: query.dimension,
      key: query.key,
    }),
    GscDetailSchema,
  );
}

// ---------------------------------------------------------------------------
// URL Inspection
// ---------------------------------------------------------------------------

/** URL Inspection accepts 1..10 URLs per batch (gsc.MaxInspectURLs). */
export const MAX_INSPECT_URLS = 10;

export const GscUrlInspectionSchema = z.object({
  verdict: z.string(),
  indexingState: z.string(),
  coverageState: z.string(),
  googleCanonical: z.string(),
  userCanonical: z.string(),
  lastCrawlTime: z.string(),
  robotsTxtState: z.string(),
  pageFetchState: z.string(),
  crawledAs: z.string(),
  sitemap: list(z.string()),
  referringUrls: list(z.string()),
  mobileUsabilityVerdict: z.string(),
  richResultsVerdict: z.string(),
  inspectionResultLink: z.string(),
});
export type GscUrlInspection = z.infer<typeof GscUrlInspectionSchema>;

/**
 * A failure isolated to one URL. The code is lowercase (for example
 * site_inaccessible or requires_reconnect): it is a row-level hint and never
 * the 424 that drives the global reconnect banner.
 */
export const GscInspectErrorSchema = z.object({
  code: z.string(),
  message: z.string(),
  http_status: z.number().int(),
});
export type GscInspectError = z.infer<typeof GscInspectErrorSchema>;

export const GscInspectItemSchema = z.object({
  url: z.string(),
  result: GscUrlInspectionSchema.nullable(),
  error: GscInspectErrorSchema.nullable().optional(),
});
export type GscInspectItem = z.infer<typeof GscInspectItemSchema>;

export const GscInspectSchema = z.object({
  site_url: z.string(),
  results: list(GscInspectItemSchema),
});
export type GscInspect = z.infer<typeof GscInspectSchema>;

export interface InspectUrlsInput {
  urls: string[];
  language_code?: string;
  refresh?: boolean;
}

export async function inspectUrls(projectId: string, input: InspectUrlsInput): Promise<GscInspect> {
  return apiFetch(`${projectBase(projectId)}/gsc/inspect`, GscInspectSchema, {
    method: 'POST',
    body: input,
  });
}

// ---------------------------------------------------------------------------
// Free seed keywords
// ---------------------------------------------------------------------------

export const GscSeedSchema = z.object({
  keyword: z.string(),
  reason: z.string(),
  page: z.string(),
  position: z.number(),
  impressions: z.number(),
  clicks: z.number(),
});
export type GscSeed = z.infer<typeof GscSeedSchema>;

export const GscSeedsSchema = z.object({
  site_url: z.string(),
  date_range: GscDateRangeSchema,
  seeds: list(GscSeedSchema),
});
export type GscSeeds = z.infer<typeof GscSeedsSchema>;

export async function getGscSeeds(
  projectId: string,
  options: { refresh?: boolean } = {},
): Promise<GscSeeds> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/gsc/seeds`, { refresh: options.refresh ? true : undefined }),
    GscSeedsSchema,
  );
}

// ---------------------------------------------------------------------------
// Search opportunities (50/30/20 leaderboard)
// ---------------------------------------------------------------------------

export const OpportunityScoreComponentsSchema = z.object({
  demand: z.number(),
  business_value: z.number(),
  reachability: z.number(),
});
export type OpportunityScoreComponents = z.infer<typeof OpportunityScoreComponentsSchema>;

export const SearchOpportunityRowSchema = z.object({
  url: z.string(),
  normalized_page: z.string(),
  join_status: z.string(),
  action: z.string().optional(),
  score: z.number().nullable(),
  scored: z.boolean(),
  score_components: OpportunityScoreComponentsSchema.nullable(),
  impressions: z.number(),
  clicks: z.number(),
  ctr: z.number(),
  position: z.number(),
  sessions: z.number().nullable(),
  engagement_rate: z.number().nullable(),
  key_events: z.number().nullable(),
  session_key_event_rate: z.number().nullable(),
  /** GA4 metric names (keyEvents, sessionKeyEventRate, engagementRate) GA4 restricted. */
  restricted_metrics: z.array(z.string()).optional(),
});
export type SearchOpportunityRow = z.infer<typeof SearchOpportunityRowSchema>;

export const SearchOpportunitiesSchema = z.object({
  source: z.string(),
  request: z.object({
    start_date: z.string(),
    end_date: z.string(),
    /** Search Console day boundaries are fixed to Pacific Time. */
    gsc_time_zone: z.string(),
    /** The bound GA4 property's time zone; null when GA4 is not bound. */
    ga4_time_zone: z.string().nullable(),
    site_url: z.string(),
    ga4_property_id: z.string().nullable(),
    limit: z.number().int(),
    require_ga4: z.boolean(),
  }),
  row_count: z.number().int(),
  total_candidate_rows: z.number().int(),
  rows: list(SearchOpportunityRowSchema),
  scoring: z.object({
    formula: z.string(),
    business_value_metric: z.string(),
    engagement_fallback: z.boolean(),
    ga4_connected: z.boolean(),
    score_data_limited: z.boolean(),
    ceiling: z.number().int(),
  }),
  coverage: z.object({
    gsc_rows_considered: z.number().int(),
    ga4_rows_considered: z.number().int(),
    gsc_candidate_pages: z.number().int(),
    joined_pages: z.number().int(),
    gsc_only_pages: z.number().int(),
    unmatched_ga4_rows: z.number().int(),
    invalid_ga4_rows: z.number().int(),
  }),
  truncated: z.object({
    gsc: z.boolean(),
    ga4: z.boolean(),
    candidates: z.boolean(),
  }),
  warnings: list(z.string()),
  report_metadata: z.unknown().optional(),
  quota: z.unknown().optional(),
  meta: z.object({
    provider_version: z.string(),
    latency_ms: z.number(),
    degraded: z.boolean(),
  }),
  cached: z.boolean(),
});
export type SearchOpportunities = z.infer<typeof SearchOpportunitiesSchema>;

export interface SearchOpportunitiesQuery {
  start_date?: string;
  end_date?: string;
  limit?: number;
  require_ga4?: boolean;
  refresh?: boolean;
}

export async function getSearchOpportunities(
  projectId: string,
  query: SearchOpportunitiesQuery = {},
): Promise<SearchOpportunities> {
  return apiFetch(
    withQuery(`${projectBase(projectId)}/search-opportunities`, {
      start_date: query.start_date,
      end_date: query.end_date,
      limit: query.limit,
      require_ga4: query.require_ga4 ? true : undefined,
      refresh: query.refresh ? true : undefined,
    }),
    SearchOpportunitiesSchema,
  );
}

// ---------------------------------------------------------------------------
// IndexNow
// ---------------------------------------------------------------------------

/**
 * The seven key-file verification states, in Spec 6.2 order. They match the
 * indexnow.State* constants in Go exactly.
 */
export const INDEXNOW_VERIFICATION_STATES = [
  'found',
  'missing',
  'wrong_content',
  'moved',
  'redirects',
  'unreachable',
  'unknown',
] as const;
export type IndexNowVerificationState = (typeof INDEXNOW_VERIFICATION_STATES)[number];

/** Mirrors indexnow.SubmitAllowed: only found and unknown hosts are submitted. */
export function indexNowSubmitAllowed(state: string): boolean {
  return state === 'found' || state === 'unknown';
}

export const IndexNowKeySchema = z.object({
  domain: z.string(),
  key: z.string().nullable(),
});
export type IndexNowKey = z.infer<typeof IndexNowKeySchema>;

export const IndexNowEnsureKeySchema = z.object({
  domain: z.string(),
  key: z.string(),
  created: z.boolean(),
});
export type IndexNowEnsureKey = z.infer<typeof IndexNowEnsureKeySchema>;

export const IndexNowHostVerificationSchema = z.object({
  host: z.string(),
  status: z.enum(INDEXNOW_VERIFICATION_STATES),
  url: z.string(),
  remediation: z.string().optional(),
});
export type IndexNowHostVerification = z.infer<typeof IndexNowHostVerificationSchema>;

export const IndexNowVerifySchema = z.object({
  domain: z.string(),
  key: z.string(),
  hosts: list(IndexNowHostVerificationSchema),
});
export type IndexNowVerify = z.infer<typeof IndexNowVerifySchema>;

export const IndexNowHostSubmissionSchema = z.object({
  host: z.string(),
  url_count: z.number().int(),
  key_file_status: z.string(),
  status: z.string(),
  engine: z.string().optional(),
  http_status: z.number().int().optional(),
  message: z.string(),
});
export type IndexNowHostSubmission = z.infer<typeof IndexNowHostSubmissionSchema>;

export const IndexNowSkippedUrlSchema = z.object({
  url: z.string(),
  reason: z.string(),
});
export type IndexNowSkippedUrl = z.infer<typeof IndexNowSkippedUrlSchema>;

export const IndexNowSubmitSchema = z.object({
  key: z.string(),
  key_created: z.boolean(),
  hosts: list(IndexNowHostSubmissionSchema),
  skipped: list(IndexNowSkippedUrlSchema),
});
export type IndexNowSubmit = z.infer<typeof IndexNowSubmitSchema>;

/** One submit call accepts 1..10,000 URLs (indexnow.MaxSubmitURLs). */
export const MAX_INDEXNOW_SUBMIT_URLS = 10000;

export async function getIndexNowKey(projectId: string): Promise<IndexNowKey> {
  return apiFetch(`${projectBase(projectId)}/indexnow`, IndexNowKeySchema);
}

export async function ensureIndexNowKey(projectId: string): Promise<IndexNowEnsureKey> {
  return apiFetch(`${projectBase(projectId)}/indexnow/key`, IndexNowEnsureKeySchema, {
    method: 'POST',
    body: {},
  });
}

export async function verifyIndexNow(projectId: string): Promise<IndexNowVerify> {
  return apiFetch(`${projectBase(projectId)}/indexnow/verify`, IndexNowVerifySchema);
}

export async function submitIndexNow(projectId: string, urls: string[]): Promise<IndexNowSubmit> {
  return apiFetch(`${projectBase(projectId)}/indexnow/submit`, IndexNowSubmitSchema, {
    method: 'POST',
    body: { urls },
  });
}

// ---------------------------------------------------------------------------
// Error classification for the Google banners
// ---------------------------------------------------------------------------

export type GoogleErrorKind =
  | 'config_missing'
  | 'reconnect'
  | 'api_disabled'
  | 'site_inaccessible'
  | 'property_inaccessible'
  | 'other';

/**
 * Classifies a thrown first-party error for the banners. Only the 424
 * REQUIRES_RECONNECT envelope means reconnect; an inline per-URL
 * requires_reconnect inside a 200 inspection batch never reaches here.
 */
export function classifyGoogleError(err: unknown): GoogleErrorKind | null {
  if (!(err instanceof ApiError)) {
    return err ? 'other' : null;
  }
  if (err.status === 424 && err.code === 'REQUIRES_RECONNECT') {
    return 'reconnect';
  }
  switch (err.code) {
    case 'AUTH_CONFIG_MISSING':
      return 'config_missing';
    case 'API_DISABLED':
      return 'api_disabled';
    case 'SITE_INACCESSIBLE':
      return 'site_inaccessible';
    case 'PROPERTY_INACCESSIBLE':
      return 'property_inaccessible';
    default:
      return 'other';
  }
}

/** One-line text for a first-party error: `CODE: message` for an ApiError. */
export function errorText(err: unknown): string {
  if (err instanceof ApiError) {
    return `${err.code}: ${err.message}`;
  }
  return err instanceof Error ? err.message : 'Request failed.';
}
