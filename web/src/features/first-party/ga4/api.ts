import { z } from 'zod';
import { apiFetch } from '../../../lib/api';

// Typed clients for the read-only GA4 REST routes: property listing, property
// binding and the eight allowlisted reports. The wire is snake_case; metric
// maps keep GA4's own metric names (keyEvents). A restricted metric arrives as
// JSON null and stays null, never 0. Go nil slices arrive as null, so list
// fields normalize null to [].

function list<T extends z.ZodType>(item: T) {
  return z
    .array(item)
    .nullable()
    .transform((value) => value ?? []);
}

function projectBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}`;
}

/** The exact report allowlist (ga4.ReportKinds in Go), in selector order. */
export const GA4_REPORT_KINDS = [
  'organic_overview',
  'organic_landing_pages',
  'page_performance',
  'key_events',
  'traffic_acquisition',
  'measurement_health',
  'site_search',
  'audience',
] as const;
export type GA4ReportKind = (typeof GA4_REPORT_KINDS)[number];

/** The six row-oriented kinds that share the tabular envelope. */
export const GA4_TABULAR_KINDS = [
  'organic_landing_pages',
  'page_performance',
  'key_events',
  'traffic_acquisition',
  'site_search',
  'audience',
] as const;
export type GA4TabularKind = (typeof GA4_TABULAR_KINDS)[number];

export type GA4Channel = 'organic_search' | 'all';
export type GA4Trend = 'daily' | 'weekly';

/** The human API names the API_DISABLED banner shows (google.APIError.API). */
export const GA4_ADMIN_API = 'Google Analytics Admin API';
export const GA4_DATA_API = 'Google Analytics Data API';

/**
 * The API a report call reaches: measurement_health reads Admin API metadata,
 * every other kind runs a Data API report.
 */
export function ga4ApiNameForKind(kind: GA4ReportKind): string {
  return kind === 'measurement_health' ? GA4_ADMIN_API : GA4_DATA_API;
}

/**
 * A report request body. kind comes from the URL path only and is never sent;
 * limit and offset are only valid on the paged kinds.
 */
export interface GA4ReportRequest {
  start_date?: string;
  end_date?: string;
  channel?: GA4Channel;
  breakdown?: string;
  trend?: GA4Trend;
  include_date?: boolean;
  compare_previous_period?: boolean;
  limit?: number;
  offset?: number;
  refresh?: boolean;
}

// ---------------------------------------------------------------------------
// Properties and binding
// ---------------------------------------------------------------------------

export const GA4PropertySchema = z.object({
  property_id: z.string(),
  display_name: z.string(),
  account_display_name: z.string(),
  is_selected: z.boolean(),
});
export type GA4Property = z.infer<typeof GA4PropertySchema>;

export const GA4PropertiesResponseSchema = z.object({
  properties: list(GA4PropertySchema),
  cached: z.boolean(),
});
export type GA4PropertiesResponse = z.infer<typeof GA4PropertiesResponseSchema>;

export const GA4BoundPropertySchema = z.object({
  property_id: z.string(),
  property_display_name: z.string(),
  property_time_zone: z.string(),
  property_currency_code: z.string(),
});
export type GA4BoundProperty = z.infer<typeof GA4BoundPropertySchema>;

// ---------------------------------------------------------------------------
// Report envelopes
// ---------------------------------------------------------------------------

/** A metric map: a null value is a restricted metric, a missing key is absent. */
export const GA4MetricsSchema = z.record(z.string(), z.number().nullable());
export type GA4Metrics = z.infer<typeof GA4MetricsSchema>;

export const GA4ReportMetadataSchema = z.object({
  data_loss_from_other_row: z.boolean(),
  subject_to_thresholding: z.boolean(),
  sampling: list(
    z.object({
      samples_read_count: z.string(),
      sampling_space_size: z.string(),
    }),
  ),
  restricted_metrics: list(z.string()),
  empty_reason: z.string(),
  has_limited_data: z.boolean(),
});
export type GA4ReportMetadata = z.infer<typeof GA4ReportMetadataSchema>;

export const GA4DiagnosticSchema = z.object({
  code: z.string(),
  severity: z.string(),
  message: z.string(),
  hosts: list(z.string()).optional(),
});
export type GA4Diagnostic = z.infer<typeof GA4DiagnosticSchema>;

export const GA4RowSchema = z.object({
  dimensions: z.record(z.string(), z.string()),
  metrics: GA4MetricsSchema,
});
export type GA4Row = z.infer<typeof GA4RowSchema>;

export const GA4ComparisonRowSchema = z.object({
  key: z.record(z.string(), z.string()),
  /** null when the key is missing from that period. */
  current: GA4MetricsSchema.nullable(),
  previous: GA4MetricsSchema.nullable(),
  percent_change: GA4MetricsSchema,
});
export type GA4ComparisonRow = z.infer<typeof GA4ComparisonRowSchema>;

export const GA4ResolvedRequestSchema = z.object({
  start_date: z.string(),
  end_date: z.string(),
  channel: z.string(),
  breakdown: z.string().optional(),
  trend: z.string().optional(),
  include_date: z.boolean(),
  compare_previous_period: z.boolean(),
  limit: z.number().int(),
  offset: z.number().int(),
});
export type GA4ResolvedRequest = z.infer<typeof GA4ResolvedRequestSchema>;

export const GA4DiagnosticCoverageSchema = z.object({
  complete: z.boolean(),
  limited_data: z.boolean(),
  fetched_row_count: z.number().int(),
  total_row_count: z.number().int(),
});
export type GA4DiagnosticCoverage = z.infer<typeof GA4DiagnosticCoverageSchema>;

export const GA4TabularReportSchema = z.object({
  source: z.literal('ga4'),
  kind: z.enum(GA4_TABULAR_KINDS),
  request: GA4ResolvedRequestSchema,
  rows: list(GA4RowSchema),
  row_count: z.number().int(),
  total_row_count: z.number().int(),
  page_info: z.object({
    has_more: z.boolean(),
    next_offset: z.number().int().nullable(),
  }),
  report_metadata: GA4ReportMetadataSchema,
  quota: z.unknown(),
  warnings: list(z.string()),
  diagnostics: list(GA4DiagnosticSchema).optional(),
  diagnostic_coverage: GA4DiagnosticCoverageSchema.optional(),
  comparison: z
    .object({
      previous_start_date: z.string(),
      previous_end_date: z.string(),
      rows: list(GA4ComparisonRowSchema),
    })
    .optional(),
  site_search_activity: z.object({ status: z.string() }).optional(),
});
export type GA4TabularReport = z.infer<typeof GA4TabularReportSchema>;

export const GA4TrendPointSchema = z.object({
  /** GA4's raw date (YYYYMMDD) or yearWeek (YYYYWW, not an ISO week). */
  period: z.string(),
  metrics: GA4MetricsSchema,
});
export type GA4TrendPoint = z.infer<typeof GA4TrendPointSchema>;

export const GA4OverviewReportSchema = z.object({
  source: z.literal('ga4'),
  kind: z.literal('organic_overview'),
  request: z.object({
    start_date: z.string(),
    end_date: z.string(),
    previous_start_date: z.string(),
    previous_end_date: z.string(),
    channel: z.string(),
    trend: z.string(),
  }),
  current: GA4MetricsSchema.nullable(),
  previous: GA4MetricsSchema.nullable(),
  /** Percent change per metric as a fraction; null when not computable. */
  comparison: GA4MetricsSchema.nullable(),
  trend: list(GA4TrendPointSchema),
  diagnostics: list(GA4DiagnosticSchema),
  report_metadata: GA4ReportMetadataSchema,
  quota: z.unknown(),
  warnings: list(z.string()),
});
export type GA4OverviewReport = z.infer<typeof GA4OverviewReportSchema>;

export const GA4CustomDefinitionSchema = z.object({
  parameter_name: z.string(),
  display_name: z.string(),
  scope: z.string(),
});
export type GA4CustomDefinition = z.infer<typeof GA4CustomDefinitionSchema>;

export const GA4HealthReportSchema = z.object({
  source: z.literal('ga4'),
  kind: z.literal('measurement_health'),
  property_id: z.string(),
  summary: z.object({
    web_stream_count: z.number().int(),
    other_stream_count: z.number().int(),
    key_event_count: z.number().int(),
    custom_dimension_count: z.number().int(),
    custom_metric_count: z.number().int(),
    issue_count: z.number().int(),
  }),
  issues: list(GA4DiagnosticSchema),
  web_streams: list(
    z.object({
      name: z.string(),
      display_name: z.string(),
      default_uri: z.string(),
      enhanced_measurement: z.object({
        stream_enabled: z.boolean(),
        site_search_enabled: z.boolean(),
      }),
    }),
  ),
  other_streams: list(
    z.object({
      name: z.string(),
      display_name: z.string(),
      type: z.string(),
    }),
  ),
  key_events: list(z.object({ event_name: z.string() })),
  custom_definitions: z.object({
    dimensions: list(GA4CustomDefinitionSchema),
    metrics: list(GA4CustomDefinitionSchema),
  }),
  warnings: list(z.string()),
});
export type GA4HealthReport = z.infer<typeof GA4HealthReportSchema>;

/** The polymorphic report response, keyed by kind. */
export const GA4ReportResponseSchema = z.discriminatedUnion('kind', [
  GA4OverviewReportSchema,
  GA4HealthReportSchema,
  GA4TabularReportSchema,
]);
export type GA4ReportResponse = z.infer<typeof GA4ReportResponseSchema>;

// ---------------------------------------------------------------------------
// Fetchers
// ---------------------------------------------------------------------------

export async function listGA4Properties(
  projectId: string,
  refresh = false,
): Promise<GA4PropertiesResponse> {
  const query = refresh ? '?refresh=true' : '';
  return apiFetch(`${projectBase(projectId)}/ga4/properties${query}`, GA4PropertiesResponseSchema);
}

export async function bindGA4Property(
  projectId: string,
  propertyId: string,
): Promise<GA4BoundProperty> {
  return apiFetch(`${projectBase(projectId)}/ga4/property`, GA4BoundPropertySchema, {
    method: 'PUT',
    body: { property_id: propertyId },
  });
}

/**
 * Runs one report. The body is always a JSON object (an empty body is a 400),
 * and kind travels in the path only.
 */
export async function runGA4Report(
  projectId: string,
  kind: GA4ReportKind,
  body: GA4ReportRequest = {},
): Promise<GA4ReportResponse> {
  return apiFetch(
    `${projectBase(projectId)}/ga4/reports/${encodeURIComponent(kind)}`,
    GA4ReportResponseSchema,
    { method: 'POST', body },
  );
}
