import { z } from 'zod';

// ---------------------------------------------------------------------------
// Error types & global 401 notification bus
// ---------------------------------------------------------------------------

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
  }
}

export class UnauthorizedError extends ApiError {
  constructor(message = 'Session authentication required') {
    super(401, 'UNAUTHORIZED', message);
    this.name = 'UnauthorizedError';
  }
}

const unauthorizedListeners = new Set<() => void>();

export function onUnauthorized(listener: () => void): () => void {
  unauthorizedListeners.add(listener);
  return () => {
    unauthorizedListeners.delete(listener);
  };
}

function emitUnauthorized(): void {
  for (const listener of unauthorizedListeners) {
    listener();
  }
}

export const ApiErrorEnvelopeSchema = z.object({
  error: z.string().optional(),
  code: z.string().optional(),
});

function defaultCodeForStatus(status: number): string {
  switch (status) {
    case 400:
      return 'VALIDATION_ERROR';
    case 401:
      return 'UNAUTHORIZED';
    case 403:
      return 'FORBIDDEN';
    case 404:
      return 'NOT_FOUND';
    case 405:
      return 'METHOD_NOT_ALLOWED';
    case 409:
      return 'CONFLICT';
    case 413:
      return 'PAYLOAD_TOO_LARGE';
    case 422:
      return 'TARGET_BLOCKED';
    default:
      return 'INTERNAL_ERROR';
  }
}

interface ParsedErrorResponse {
  code: string;
  message: string;
  raw: unknown;
}

async function parseErrorResponse(response: Response): Promise<ParsedErrorResponse> {
  const fallbackCode = defaultCodeForStatus(response.status);
  const fallbackMessage = `Request failed with status ${response.status}`;
  let raw: unknown = undefined;
  try {
    raw = await response.json();
    const parsed = ApiErrorEnvelopeSchema.safeParse(raw);
    if (parsed.success) {
      return {
        code: parsed.data.code || fallbackCode,
        message: parsed.data.error || fallbackMessage,
        raw,
      };
    }
  } catch {
    // Non-JSON error body; fall back to status defaults.
  }
  return { code: fallbackCode, message: fallbackMessage, raw };
}

interface ApiFetchOptions {
  method?: string;
  body?: unknown;
  signal?: AbortSignal;
  notifyOn401?: boolean;
  /** Optional hook mapping a non-2xx error body to a richer typed error. */
  mapError?: (status: number, error: ParsedErrorResponse) => ApiError | undefined;
}

async function apiFetch<T>(
  url: string,
  schema: z.ZodType<T>,
  options: ApiFetchOptions = {},
): Promise<T> {
  const { method = 'GET', body, signal, notifyOn401 = true, mapError } = options;
  const headers: Record<string, string> = {};
  let serializedBody: string | undefined;

  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    serializedBody = JSON.stringify(body);
  }

  const response = await fetch(url, {
    method,
    credentials: 'same-origin',
    headers,
    body: serializedBody,
    signal,
  });

  if (response.status === 401) {
    const { message } = await parseErrorResponse(response);
    if (notifyOn401) {
      emitUnauthorized();
    }
    throw new UnauthorizedError(message || 'Session authentication required');
  }

  if (!response.ok) {
    const parsedError = await parseErrorResponse(response);
    const mapped = mapError?.(response.status, parsedError);
    throw mapped ?? new ApiError(response.status, parsedError.code, parsedError.message);
  }

  const payload: unknown = await response.json();
  return schema.parse(payload);
}

// ---------------------------------------------------------------------------
// Iteration 1 Schemas: Health, Session, Auth Exchange
// ---------------------------------------------------------------------------

export const HealthResponseSchema = z.object({
  status: z.string(),
  service: z.string(),
  version: z.string(),
  db: z.string(),
  slots: z.record(z.string(), z.string()),
});

export type HealthResponse = z.infer<typeof HealthResponseSchema>;

export const SessionResponseSchema = z.object({
  authenticated: z.boolean(),
});

export type SessionResponse = z.infer<typeof SessionResponseSchema>;

export const ExchangeResponseSchema = z
  .object({
    authenticated: z.boolean().optional(),
    ok: z.boolean().optional(),
  })
  .refine((v) => v.authenticated === true || v.ok === true, {
    message: 'unauthenticated exchange response',
  });

// ---------------------------------------------------------------------------
// Projects Schemas
// ---------------------------------------------------------------------------

export const ProjectSchema = z.object({
  id: z.string(),
  name: z.string(),
  brand_name: z.string().nullable(),
  domain: z.string().nullable(),
  default_country: z.string(),
  location_code: z.number().int(),
  default_language: z.string(),
  ai_research_keywords: z.string().nullable().optional(),
  archived_at: z.string().nullable(),
  created_at: z.string(),
  updated_at: z.string(),
});

export type Project = z.infer<typeof ProjectSchema>;

export const ProjectsListResponseSchema = z.object({
  projects: z.array(ProjectSchema),
});

export const ProjectResponseSchema = z.object({
  project: ProjectSchema,
});

export const DeletedResponseSchema = z.object({
  deleted: z.boolean(),
  id: z.string(),
});

export type DeletedResponse = z.infer<typeof DeletedResponseSchema>;

export interface CreateProjectInput {
  name: string;
  brand_name?: string;
  domain?: string;
  default_country?: string;
  location_code?: number;
  default_language?: string;
}

export interface UpdateProjectInput {
  name?: string;
  brand_name?: string | null;
  domain?: string | null;
  default_country?: string;
  location_code?: number;
  default_language?: string;
  ai_research_keywords?: string | null;
}

// ---------------------------------------------------------------------------
// Lightweight Scraper Schemas
// ---------------------------------------------------------------------------

export const ScrapedPageSchema = z.object({
  url: z.string(),
  title: z.string().nullable(),
  text: z.string(),
  rendered_via_js: z.boolean(),
});

export type ScrapedPage = z.infer<typeof ScrapedPageSchema>;

export const SiteReadResultSchema = z.object({
  root_url: z.string().optional(),
  blocked: z.boolean(),
  discovered_urls: z.array(z.string()).optional(),
  pages: z.array(ScrapedPageSchema),
});

export type SiteReadResult = z.infer<typeof SiteReadResultSchema>;

export const MapLinksResultSchema = z.object({
  root_url: z.string(),
  blocked: z.boolean(),
  urls: z.array(z.string()),
});

export type MapLinksResult = z.infer<typeof MapLinksResultSchema>;

// ---------------------------------------------------------------------------
// Project Context & Onboarding Save Schemas
// ---------------------------------------------------------------------------

export const CanonicalSectionKeySchema = z.enum([
  'business_overview',
  'current_goal',
  'positioning',
  'writing_preferences',
]);

export type CanonicalSectionKey = z.infer<typeof CanonicalSectionKeySchema>;

export const KeyPageRoleSchema = z.enum(['hub', 'spoke', 'money', 'other']);
export type KeyPageRole = z.infer<typeof KeyPageRoleSchema>;

export const ContextSectionSchema = z.object({
  key: z.string(),
  content: z.string(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type ContextSection = z.infer<typeof ContextSectionSchema>;

export const CustomSectionSchema = z.object({
  slug: z.string(),
  title: z.string().nullable(),
  content: z.string(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type CustomSection = z.infer<typeof CustomSectionSchema>;

export const CompetitorSchema = z.object({
  id: z.string(),
  domain: z.string(),
  name: z.string().nullable(),
  notes: z.string().nullable(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type Competitor = z.infer<typeof CompetitorSchema>;

export const KeyPageSchema = z.object({
  id: z.string(),
  url: z.string(),
  role: KeyPageRoleSchema,
  topic: z.string().nullable(),
  notes: z.string().nullable(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type KeyPage = z.infer<typeof KeyPageSchema>;

export const ResearchLogEntrySchema = z.object({
  id: z.string(),
  entry_date: z.string(),
  summary: z.string(),
  created_by: z.string(),
  created_at: z.string(),
});

export type ResearchLogEntry = z.infer<typeof ResearchLogEntrySchema>;

export const ProjectContextSchema = z.object({
  brand_name: z.string().nullable(),
  sections: z.array(ContextSectionSchema),
  missing_sections: z.array(z.string()),
  custom_sections: z.array(CustomSectionSchema),
  competitors: z.array(CompetitorSchema),
  key_pages: z.array(KeyPageSchema),
  research_log: z.array(ResearchLogEntrySchema),
});

export type ProjectContext = z.infer<typeof ProjectContextSchema>;

export const ProjectContextResponseSchema = z.object({
  context: ProjectContextSchema,
  markdown: z.string().optional(),
});

export type ProjectContextResponse = z.infer<typeof ProjectContextResponseSchema>;

export const OnboardingSaveResponseSchema = z.object({
  project: ProjectSchema,
  context: ProjectContextSchema,
});

export type OnboardingSaveResponse = z.infer<typeof OnboardingSaveResponseSchema>;

export const CompetitorInputSchema = z.object({
  domain: z.string(),
  name: z.string().optional(),
  notes: z.string().optional(),
});

export type CompetitorInput = z.infer<typeof CompetitorInputSchema>;

export const KeyPageInputSchema = z.object({
  url: z.string(),
  role: KeyPageRoleSchema.optional(),
  topic: z.string().optional(),
  notes: z.string().optional(),
});

export type KeyPageInput = z.infer<typeof KeyPageInputSchema>;

export interface OnboardingSaveInput {
  name?: string;
  brand_name?: string;
  domain: string;
  default_country?: string;
  location_code?: number;
  default_language?: string;
  business_overview?: string;
  competitors?: CompetitorInput[];
  key_pages?: KeyPageInput[];
}

export const PatchOpSchema = z.discriminatedUnion('op', [
  z.object({ op: z.literal('set_brand_name'), brand_name: z.string() }),
  z.object({ op: z.literal('set_section'), section: CanonicalSectionKeySchema, content: z.string() }),
  z.object({
    op: z.literal('set_custom_section'),
    slug: z.string(),
    title: z.string().optional(),
    content: z.string(),
  }),
  z.object({ op: z.literal('delete_custom_section'), slug: z.string() }),
  z.object({ op: z.literal('add_competitors'), competitors: z.array(CompetitorInputSchema) }),
  z.object({ op: z.literal('remove_competitors'), domains: z.array(z.string()) }),
  z.object({ op: z.literal('add_key_pages'), pages: z.array(KeyPageInputSchema) }),
  z.object({ op: z.literal('remove_key_pages'), urls: z.array(z.string()) }),
  z.object({ op: z.literal('append_research_log'), summary: z.string() }),
  z.object({ op: z.literal('remove_research_log'), ids: z.array(z.string()) }),
]);

export type PatchOp = z.infer<typeof PatchOpSchema>;

// ---------------------------------------------------------------------------
// Jobs, Steps, Schedules & Cron Tick Schemas
// ---------------------------------------------------------------------------

export const JobStatusSchema = z.enum([
  'queued',
  'running',
  'sleeping',
  'finalizing',
  'completed',
  'partial',
  'failed',
  'cancelled',
]);

export type JobStatus = z.infer<typeof JobStatusSchema>;

export function isJobActive(status: JobStatus): boolean {
  return (
    status === 'queued' ||
    status === 'running' ||
    status === 'sleeping' ||
    status === 'finalizing'
  );
}

export function isJobTerminal(status: JobStatus): boolean {
  return (
    status === 'completed' ||
    status === 'partial' ||
    status === 'failed' ||
    status === 'cancelled'
  );
}

export const JobProgressSchema = z.looseObject({
  phase: z.string().optional(),
  completed: z.number().optional(),
  total: z.number().optional(),
  message: z.string().optional(),
  extra: z.record(z.string(), z.unknown()).optional(),
});

export type JobProgress = z.infer<typeof JobProgressSchema>;

export const JobSummarySchema = z.object({
  id: z.string(),
  project_id: z.string().nullable(),
  schedule_id: z.string().nullable(),
  job_type: z.string(),
  status: JobStatusSchema,
  priority: z.number().int().default(0),
  payload_json: z.unknown().optional(),
  checkpoint_json: z.unknown().optional(),
  progress_json: z.unknown().optional(),
  result_summary_json: z.unknown().optional(),
  error_code: z.string().nullable().optional(),
  error_message: z.string().nullable().optional(),
  lease_owner: z.string().nullable().optional(),
  lease_expires_at: z.string().nullable().optional(),
  next_poll_at: z.string().nullable().optional(),
  attempt_count: z.number().int(),
  max_attempts: z.number().int(),
  cancel_requested_at: z.string().nullable().optional(),
  started_at: z.string().nullable().optional(),
  finished_at: z.string().nullable().optional(),
  created_at: z.string(),
  updated_at: z.string(),
});

export type JobSummary = z.infer<typeof JobSummarySchema>;

export const JobDetailSchema = JobSummarySchema;
export type JobDetail = z.infer<typeof JobDetailSchema>;

export const JobsListResponseSchema = z.object({
  jobs: z.array(JobSummarySchema),
  total: z.number().int(),
});

export type JobsListResponse = z.infer<typeof JobsListResponseSchema>;

export const StepKindSchema = z.enum(['general', 'paid_submission', 'poll', 'finalize']);
export type StepKind = z.infer<typeof StepKindSchema>;

export const JobStepSchema = z.object({
  id: z.string(),
  job_id: z.string(),
  step_key: z.string(),
  step_kind: StepKindSchema,
  status: z.enum(['running', 'completed', 'failed', 'skipped']),
  attempts: z.number().int(),
  max_retries: z.number().int(),
  output_json: z.unknown().optional(),
  error_message: z.string().nullable(),
  started_at: z.string(),
  finished_at: z.string().nullable(),
});

export type JobStep = z.infer<typeof JobStepSchema>;

export const JobDetailResponseSchema = z.object({
  job: JobDetailSchema,
  steps: z.array(JobStepSchema),
});

export type JobDetailResponse = z.infer<typeof JobDetailResponseSchema>;

export const JobResponseSchema = z.object({
  job: JobDetailSchema,
});

export const ScheduleKindSchema = z.enum(['cron', 'interval']);
export type ScheduleKind = z.infer<typeof ScheduleKindSchema>;

export const MisfirePolicySchema = z.enum(['coalesce_one', 'skip']);
export type MisfirePolicy = z.infer<typeof MisfirePolicySchema>;

export const ScheduleSchema = z.object({
  id: z.string(),
  project_id: z.string().nullable(),
  name: z.string(),
  job_type: z.string(),
  payload_json: z.unknown().optional(),
  schedule_kind: ScheduleKindSchema,
  cron_expr: z.string().nullable(),
  interval_seconds: z.number().int().nullable(),
  timezone: z.string(),
  enabled: z.boolean(),
  misfire_policy: MisfirePolicySchema,
  next_run_at: z.string(),
  last_run_at: z.string().nullable(),
  last_job_id: z.string().nullable(),
  last_skip_reason: z.string().nullable(),
  created_at: z.string(),
  updated_at: z.string(),
});

export type Schedule = z.infer<typeof ScheduleSchema>;

export const SchedulesListResponseSchema = z.object({
  schedules: z.array(ScheduleSchema),
});

export const ScheduleResponseSchema = z.object({
  schedule: ScheduleSchema,
});

export interface CreateScheduleInput {
  project_id?: string;
  name: string;
  job_type: string;
  payload_json?: Record<string, unknown>;
  schedule_kind: ScheduleKind;
  cron_expr?: string;
  interval_seconds?: number;
  timezone?: string;
  enabled?: boolean;
  misfire_policy?: MisfirePolicy;
  next_run_at?: string;
}

export interface UpdateScheduleInput {
  name?: string;
  payload_json?: Record<string, unknown>;
  schedule_kind?: ScheduleKind;
  cron_expr?: string;
  interval_seconds?: number;
  timezone?: string;
  enabled?: boolean;
  misfire_policy?: MisfirePolicy;
  next_run_at?: string;
}

export const WatchdogReportSchema = z.object({
  lock_acquired: z.boolean(),
  reclaimed: z.number().int(),
  requeued: z.number().int(),
  failed: z.number().int(),
  cancelled: z.number().int(),
});

export type WatchdogReport = z.infer<typeof WatchdogReportSchema>;

export const SchedulerTickReportSchema = z.object({
  lock_acquired: z.boolean(),
  schedules_due: z.number().int(),
  enqueued: z.number().int(),
  skipped: z.number().int(),
});

export type SchedulerTickReport = z.infer<typeof SchedulerTickReportSchema>;

export const CronTickResponseSchema = z.object({
  watchdog: WatchdogReportSchema,
  scheduler: SchedulerTickReportSchema,
});

export type CronTickResponse = z.infer<typeof CronTickResponseSchema>;

export const JobEventPayloadSchema = z.object({
  job_id: z.string(),
  project_id: z.string().nullable(),
  job_type: z.string(),
  status: JobStatusSchema,
  progress: z.unknown().optional(),
  error_code: z.string().nullable().optional(),
  updated_at: z.string(),
});

export type JobEventPayload = z.infer<typeof JobEventPayloadSchema>;

// ---------------------------------------------------------------------------
// Site Audit Schemas (exact camelCase Go JSON contract, Spec §7.1 & §7.2)
// ---------------------------------------------------------------------------

export const AuditStatusSchema = z.enum(['running', 'completed', 'failed', 'cancelled']);
export type AuditStatus = z.infer<typeof AuditStatusSchema>;

export const AuditPhaseSchema = z.enum([
  'start_probe',
  'discovery',
  'crawling',
  'lighthouse',
  'finalizing',
  'completed',
  'failed',
  'cancelled',
]);
export type AuditPhase = z.infer<typeof AuditPhaseSchema>;

export const AuditErrorCodeSchema = z.enum([
  'step_timeout',
  'oom',
  'cpu_limit',
  'db_error',
  'step_output_too_large',
  'workflow_internal',
  'instance_lost',
  'cancelled',
  'unknown',
]);
export type AuditErrorCode = z.infer<typeof AuditErrorCodeSchema>;

export const FetchClassSchema = z.enum(['ok', 'blocked', 'rate_limited', 'error']);
export type FetchClass = z.infer<typeof FetchClassSchema>;

export const IssueSeveritySchema = z.enum(['critical', 'warning', 'info']);
export type IssueSeverity = z.infer<typeof IssueSeveritySchema>;

export const LighthouseStrategySchema = z.enum(['auto', 'none']);
export type LighthouseStrategy = z.infer<typeof LighthouseStrategySchema>;

export const LinksSourceSchema = z.enum(['live', 'cache', 'counts_only']);
export type LinksSource = z.infer<typeof LinksSourceSchema>;

export const AuditCapabilitiesSchema = z.object({
  canRenderJavaScript: z.boolean(),
  canStoreCrawlerAccess: z.boolean(),
  canRunLighthouse: z.boolean(),
  lighthouseProvider: z.string(),
  extAnalyzerMode: z.string(),
});
export type AuditCapabilities = z.infer<typeof AuditCapabilitiesSchema>;

export const AuditConfigSchema = z.object({
  maxPages: z.number().int(),
  lighthouseStrategy: z.string(),
  renderJavaScript: z.boolean(),
  excludePaths: z.array(z.string()).nullable().optional(),
  crawlerCredentialId: z.string().optional(),
  renderCreditCap: z.number().int().optional(),
});
export type AuditConfig = z.infer<typeof AuditConfigSchema>;

export const CrawlThrottleStateSchema = z.object({
  intervalMs: z.number().int(),
  nextRequestAt: z.number().int(),
  pausedUntil: z.number().int(),
  refusals: z.record(z.string(), z.number().int()).nullable().optional(),
  givenUpRun: z.number().int(),
  served: z.number().int(),
  cooldownMs: z.number().int(),
});
export type CrawlThrottleState = z.infer<typeof CrawlThrottleStateSchema>;

export const AuditSchema = z.object({
  id: z.string(),
  projectId: z.string(),
  jobId: z.string().nullable(),
  startUrl: z.string(),
  status: AuditStatusSchema,
  config: AuditConfigSchema,
  robotsTxt: z.string().nullable().optional(),
  throttleState: CrawlThrottleStateSchema.nullable().optional(),
  pagesCrawled: z.number().int(),
  pagesTotal: z.number().int(),
  lighthouseTotal: z.number().int(),
  lighthouseCompleted: z.number().int(),
  lighthouseFailed: z.number().int(),
  currentPhase: AuditPhaseSchema,
  errorCode: AuditErrorCodeSchema.nullable(),
  errorDetail: z.string().nullable(),
  failedPhase: z.string().nullable(),
  startedAt: z.string(),
  completedAt: z.string().nullable(),
});
export type Audit = z.infer<typeof AuditSchema>;

export const AuditListItemSchema = z.object({
  id: z.string(),
  projectId: z.string(),
  jobId: z.string().nullable(),
  startUrl: z.string(),
  status: AuditStatusSchema,
  currentPhase: AuditPhaseSchema,
  pagesCrawled: z.number().int(),
  pagesTotal: z.number().int(),
  lighthouseTotal: z.number().int(),
  lighthouseCompleted: z.number().int(),
  lighthouseFailed: z.number().int(),
  issueCount: z.number().int(),
  criticalCount: z.number().int(),
  warningCount: z.number().int(),
  infoCount: z.number().int(),
  errorCode: AuditErrorCodeSchema.nullable(),
  startedAt: z.string(),
  completedAt: z.string().nullable(),
});
export type AuditListItem = z.infer<typeof AuditListItemSchema>;

export const ListAuditsResponseSchema = z.object({
  audits: z.array(AuditListItemSchema),
  totalCount: z.number().int(),
});
export type ListAuditsResponse = z.infer<typeof ListAuditsResponseSchema>;

export interface StartAuditInput {
  startUrl: string;
  maxPages?: number;
  lighthouseStrategy?: LighthouseStrategy;
  renderJavaScript?: boolean;
  excludePaths?: string[];
}

export const StartAuditResponseSchema = z.object({
  auditId: z.string(),
  jobId: z.string().nullable(),
  status: AuditStatusSchema,
  currentPhase: AuditPhaseSchema,
});
export type StartAuditResponse = z.infer<typeof StartAuditResponseSchema>;

export const IssueGroupCountSchema = z.object({
  issueType: z.string(),
  severity: IssueSeveritySchema,
  count: z.number().int(),
});
export type IssueGroupCount = z.infer<typeof IssueGroupCountSchema>;

export const FetchClassCountsSchema = z.object({
  ok: z.number().int(),
  blocked: z.number().int(),
  rate_limited: z.number().int(),
  error: z.number().int(),
});
export type FetchClassCounts = z.infer<typeof FetchClassCountsSchema>;

export const AuditLighthouseResultSchema = z.object({
  id: z.string(),
  auditId: z.string(),
  pageId: z.string(),
  pageUrl: z.string().optional(),
  strategy: z.enum(['mobile', 'desktop']),
  performanceScore: z.number().int().nullable(),
  accessibilityScore: z.number().int().nullable(),
  bestPracticesScore: z.number().int().nullable(),
  seoScore: z.number().int().nullable(),
  lcpMs: z.number().nullable(),
  cls: z.number().nullable(),
  inpMs: z.number().nullable(),
  ttfbMs: z.number().nullable(),
  errorMessage: z.string().nullable(),
  cacheKey: z.string().nullable(),
  payloadSizeBytes: z.number().int().nullable(),
});
export type AuditLighthouseResult = z.infer<typeof AuditLighthouseResultSchema>;

export const LighthouseExportModeSchema = z.enum(['full', 'issues', 'category']);
export type LighthouseExportMode = z.infer<typeof LighthouseExportModeSchema>;

export const LighthouseCategorySchema = z.enum([
  'performance',
  'accessibility',
  'best-practices',
  'seo',
]);
export type LighthouseCategory = z.infer<typeof LighthouseCategorySchema>;

export const LighthouseExportIssueSchema = z.object({
  category: z.string(),
  auditKey: z.string(),
  title: z.string(),
  description: z.string(),
  score: z.number().int().nullable(),
  scoreDisplayMode: z.string().nullable(),
  displayValue: z.string().nullable(),
  impactMs: z.number().nullable(),
  impactBytes: z.number().nullable(),
  severity: z.string(),
  items: z.array(z.string()).nullable(),
});
export type LighthouseExportIssue = z.infer<typeof LighthouseExportIssueSchema>;

export const LighthouseExportResponseSchema = z.object({
  result: AuditLighthouseResultSchema,
  export: LighthouseExportModeSchema,
  category: z.string().optional(),
  categoryScore: z.number().int().nullable().optional(),
  report: z.unknown().optional(),
  audits: z.record(z.string(), z.unknown()).optional(),
  issues: z.array(LighthouseExportIssueSchema).optional(),
});
export type LighthouseExportResponse = z.infer<typeof LighthouseExportResponseSchema>;

export interface LighthouseExportParams {
  export: LighthouseExportMode;
  category?: LighthouseCategory;
}

export const AuditSummarySchema = z.object({
  audit: AuditSchema,
  pageCount: z.number().int(),
  issueCount: z.number().int(),
  issueGroups: z.array(IssueGroupCountSchema),
  fetchClassCounts: FetchClassCountsSchema,
  averageResponseMs: z.number().int(),
  canonicalHost: z.string(),
  lighthouse: z.array(AuditLighthouseResultSchema),
});
export type AuditSummary = z.infer<typeof AuditSummarySchema>;

export const AuditPageRowSchema = z.object({
  id: z.string(),
  url: z.string(),
  statusCode: z.number().int().nullable(),
  redirectUrl: z.string().nullable(),
  title: z.string().nullable(),
  metaDescription: z.string().nullable(),
  h1Count: z.number().int(),
  wordCount: z.number().int(),
  imagesTotal: z.number().int(),
  imagesMissingAlt: z.number().int(),
  fetchClass: FetchClassSchema,
  responseTimeMs: z.number().int().nullable(),
  isIndexable: z.boolean(),
  crawlDepth: z.number().int().nullable(),
  inSitemap: z.boolean(),
  internalLinkCount: z.number().int(),
  missingTitle: z.boolean(),
});
export type AuditPageRow = z.infer<typeof AuditPageRowSchema>;

export const ListAuditPagesResponseSchema = z.object({
  rows: z.array(AuditPageRowSchema),
  totalCount: z.number().int(),
});
export type ListAuditPagesResponse = z.infer<typeof ListAuditPagesResponseSchema>;

export const AuditPageSchema = z.object({
  id: z.string(),
  auditId: z.string(),
  url: z.string(),
  statusCode: z.number().int().nullable(),
  redirectUrl: z.string().nullable(),
  title: z.string().nullable(),
  metaDescription: z.string().nullable(),
  canonicalUrl: z.string().nullable(),
  robotsMeta: z.string().nullable(),
  ogTitle: z.string().nullable(),
  ogDescription: z.string().nullable(),
  ogImage: z.string().nullable(),
  h1Count: z.number().int(),
  h2Count: z.number().int(),
  h3Count: z.number().int(),
  h4Count: z.number().int(),
  h5Count: z.number().int(),
  h6Count: z.number().int(),
  wordCount: z.number().int(),
  imagesTotal: z.number().int(),
  imagesMissingAlt: z.number().int(),
  internalLinkCount: z.number().int(),
  externalLinkCount: z.number().int(),
  hasStructuredData: z.boolean(),
  isIndexable: z.boolean(),
  xRobotsTag: z.string().nullable(),
  headerCanonicalUrl: z.string().nullable(),
  crawlDepth: z.number().int().nullable(),
  inSitemap: z.boolean(),
  contentHash: z.string().nullable(),
  fetchClass: FetchClassSchema,
  responseTimeMs: z.number().int().nullable(),
});
export type AuditPage = z.infer<typeof AuditPageSchema>;

export const AuditIssueSchema = z.object({
  id: z.string(),
  auditId: z.string(),
  pageId: z.string().nullable(),
  pageUrl: z.string(),
  issueType: z.string(),
  severity: IssueSeveritySchema,
  detailsJson: z.unknown().nullable().optional(),
});
export type AuditIssue = z.infer<typeof AuditIssueSchema>;

export const ListAuditIssuesResponseSchema = z.object({
  rows: z.array(AuditIssueSchema),
  totalCount: z.number().int(),
});
export type ListAuditIssuesResponse = z.infer<typeof ListAuditIssuesResponseSchema>;

export const AuditPageDetailSchema = z.object({
  page: AuditPageSchema,
  issues: z.array(AuditIssueSchema),
  lighthouse: z.array(AuditLighthouseResultSchema),
  inlinks: z.array(z.string()),
  outlinks: z.array(z.string()),
  linksSource: LinksSourceSchema,
});
export type AuditPageDetail = z.infer<typeof AuditPageDetailSchema>;

export const CancelAuditResponseSchema = z.object({
  auditId: z.string(),
  status: AuditStatusSchema,
});
export type CancelAuditResponse = z.infer<typeof CancelAuditResponseSchema>;

export const DeleteAuditResponseSchema = z.object({
  deleted: z.boolean(),
});
export type DeleteAuditResponse = z.infer<typeof DeleteAuditResponseSchema>;

export const AuditRecentPageSchema = z.object({
  url: z.string(),
  statusCode: z.number().int().nullable(),
  title: z.string().nullable(),
  fetchClass: FetchClassSchema,
  crawledAt: z.string(),
});
export type AuditRecentPage = z.infer<typeof AuditRecentPageSchema>;

export const AuditProgressEventSchema = z.object({
  auditId: z.string(),
  projectId: z.string(),
  jobId: z.string().nullable(),
  status: AuditStatusSchema,
  currentPhase: AuditPhaseSchema,
  pagesCrawled: z.number().int(),
  pagesTotal: z.number().int(),
  lighthouseCompleted: z.number().int(),
  lighthouseFailed: z.number().int(),
  lighthouseTotal: z.number().int(),
  recentPages: z
    .array(AuditRecentPageSchema)
    .nullable()
    .optional()
    .transform((v) => v ?? []),
  cooldownUntil: z.string().nullable(),
  errorCode: AuditErrorCodeSchema.nullable(),
  timestamp: z.string(),
});
export type AuditProgressEvent = z.infer<typeof AuditProgressEventSchema>;

export type AuditPagesSortColumn =
  | 'url'
  | 'statusCode'
  | 'title'
  | 'h1Count'
  | 'wordCount'
  | 'images'
  | 'responseTimeMs';

export interface AuditPagesFilter {
  page?: number;
  pageSize?: number;
  sort?: AuditPagesSortColumn;
  order?: 'asc' | 'desc';
  query?: string;
  urlContains?: string;
  status?: 'all' | 'ok' | 'redirect' | 'error' | 'missing';
  statusCode?: number;
  fetchClass?: 'all' | FetchClass;
  minWords?: number;
  maxWords?: number;
  minResponseMs?: number;
  maxResponseMs?: number;
  missingAlt?: 'all' | 'yes' | 'no';
}

export interface AuditIssuesFilter {
  issueType?: string;
  severity?: IssueSeverity;
  page?: number;
  pageSize?: number;
}

// ---------------------------------------------------------------------------
// Crawler Access Credentials (Spec 10/20 Section 5.1; secrets are write-only)
// ---------------------------------------------------------------------------

export const CrawlerCredentialProviderSchema = z.enum(['cookie']);
export type CrawlerCredentialProvider = z.infer<typeof CrawlerCredentialProviderSchema>;

// The provider is parsed leniently: a database written before the cookie-only change can still
// hold a non-cookie row, which the panel lists as a delete-only legacy credential instead of
// failing the whole list. Writes stay restricted to CrawlerCredentialProviderSchema.
export const CrawlerCredentialSummarySchema = z.object({
  id: z.string(),
  projectId: z.string(),
  host: z.string(),
  provider: z.string(),
  createdAt: z.string(),
  expiresAt: z.string().nullable(),
});
export type CrawlerCredentialSummary = z.infer<typeof CrawlerCredentialSummarySchema>;

export const ListCrawlerCredentialsResponseSchema = z.object({
  credentials: z.array(CrawlerCredentialSummarySchema),
});
export type ListCrawlerCredentialsResponse = z.infer<typeof ListCrawlerCredentialsResponseSchema>;

export const CrawlerCredentialResponseSchema = z.object({
  credential: CrawlerCredentialSummarySchema,
});

export const DeleteCrawlerCredentialResponseSchema = z.object({
  deleted: z.boolean(),
});
export type DeleteCrawlerCredentialResponse = z.infer<
  typeof DeleteCrawlerCredentialResponseSchema
>;

export const CrawlerCredentialProblemSchema = z.object({
  reason: z.enum(['expired']),
  host: z.string(),
});
export type CrawlerCredentialProblem = z.infer<typeof CrawlerCredentialProblemSchema>;

const CrawlerCredentialProblemEnvelopeSchema = z.object({
  problem: CrawlerCredentialProblemSchema,
});

/** Thrown by putCrawlerCredential when the backend answers 422 with a structured problem. */
export class CrawlerCredentialProblemError extends ApiError {
  readonly problem: CrawlerCredentialProblem;

  constructor(status: number, code: string, message: string, problem: CrawlerCredentialProblem) {
    super(status, code, message);
    this.name = 'CrawlerCredentialProblemError';
    this.problem = problem;
  }
}

export interface PutCrawlerCredentialInput {
  host: string;
  provider: CrawlerCredentialProvider;
  secretPayload: string;
  expiresAt?: string;
}

// ---------------------------------------------------------------------------
// REST API Fetchers
// ---------------------------------------------------------------------------

export async function fetchHealth(): Promise<HealthResponse> {
  const response = await fetch('/api/v1/health', {
    credentials: 'same-origin',
  });
  if (!response.ok && response.status !== 503) {
    throw new Error(`Health check failed with status ${response.status}`);
  }
  const payload: unknown = await response.json();
  return HealthResponseSchema.parse(payload);
}

export async function checkSession(): Promise<SessionResponse> {
  return apiFetch('/api/v1/session', SessionResponseSchema, { notifyOn401: false });
}

export async function exchangeToken(token: string): Promise<void> {
  const response = await fetch('/api/v1/auth/exchange', {
    method: 'POST',
    credentials: 'same-origin',
    headers: {
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ token }),
  });
  if (response.status === 401) {
    throw new UnauthorizedError('Invalid bootstrap token');
  }
  if (!response.ok) {
    const { code, message } = await parseErrorResponse(response);
    throw new ApiError(response.status, code, message);
  }
  const payload: unknown = await response.json();
  ExchangeResponseSchema.parse(payload);
}

// Projects

export async function listProjects(options?: {
  includeArchived?: boolean;
  ensureDefault?: boolean;
}): Promise<Project[]> {
  const params = new URLSearchParams();
  if (options?.includeArchived) {
    params.set('include_archived', 'true');
  }
  if (options?.ensureDefault === false) {
    params.set('ensure_default', 'false');
  }
  const query = params.toString();
  const url = query ? `/api/v1/projects?${query}` : '/api/v1/projects';
  const res = await apiFetch(url, ProjectsListResponseSchema);
  return res.projects;
}

export async function getProject(
  projectId: string,
  options?: { includeArchived?: boolean },
): Promise<Project> {
  const query = options?.includeArchived ? '?include_archived=true' : '';
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}${query}`,
    ProjectResponseSchema,
  );
  return res.project;
}

export async function createProject(input: CreateProjectInput): Promise<Project> {
  const res = await apiFetch('/api/v1/projects', ProjectResponseSchema, {
    method: 'POST',
    body: input,
  });
  return res.project;
}

export async function updateProject(
  projectId: string,
  patch: UpdateProjectInput,
): Promise<Project> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}`,
    ProjectResponseSchema,
    {
      method: 'PATCH',
      body: patch,
    },
  );
  return res.project;
}

export async function archiveProject(projectId: string): Promise<Project> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/archive`,
    ProjectResponseSchema,
    {
      method: 'POST',
      body: {},
    },
  );
  return res.project;
}

export async function restoreProject(projectId: string): Promise<Project> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/restore`,
    ProjectResponseSchema,
    {
      method: 'POST',
      body: {},
    },
  );
  return res.project;
}

export async function deleteProject(
  projectId: string,
  options?: { force?: boolean },
): Promise<DeletedResponse> {
  const query = options?.force ? '?force=true' : '';
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}${query}`,
    DeletedResponseSchema,
    { method: 'DELETE' },
  );
}

// Scraper

export async function scrapeOnboarding(input: {
  target: string;
  max_pages?: number;
  allow_js_fallback?: boolean;
}): Promise<SiteReadResult> {
  return apiFetch('/api/v1/scrape/onboarding', SiteReadResultSchema, {
    method: 'POST',
    body: input,
  });
}

export async function scrapeMapLinks(input: {
  target: string;
  limit?: number;
}): Promise<MapLinksResult> {
  return apiFetch('/api/v1/scrape/map-links', MapLinksResultSchema, {
    method: 'POST',
    body: input,
  });
}

export async function scrapeReadPages(input: {
  urls: string[];
  max_pages?: number;
  allow_js_fallback?: boolean;
}): Promise<SiteReadResult> {
  return apiFetch('/api/v1/scrape/read-pages', SiteReadResultSchema, {
    method: 'POST',
    body: input,
  });
}

// Onboarding Save & Project Context

export async function saveOnboarding(
  projectId: string,
  input: OnboardingSaveInput,
): Promise<OnboardingSaveResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/onboarding/save`,
    OnboardingSaveResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

export async function getProjectContext(
  projectId: string,
  options?: { includeMarkdown?: boolean },
): Promise<ProjectContextResponse> {
  const query = options?.includeMarkdown ? '?include_markdown=true' : '';
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/context${query}`,
    ProjectContextResponseSchema,
  );
}

export async function patchProjectContext(
  projectId: string,
  updates: PatchOp[],
): Promise<ProjectContext> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/context`,
    ProjectContextResponseSchema,
    {
      method: 'PATCH',
      body: { updates },
    },
  );
  return res.context;
}

// Jobs & Schedules

export interface ListJobsFilter {
  project_id?: string;
  job_type?: string;
  status?: JobStatus | '';
  limit?: number;
  offset?: number;
}

export async function listJobs(filter?: ListJobsFilter): Promise<JobsListResponse> {
  const params = new URLSearchParams();
  if (filter?.project_id) {
    params.set('project_id', filter.project_id);
  }
  if (filter?.job_type) {
    params.set('job_type', filter.job_type);
  }
  if (filter?.status) {
    params.set('status', filter.status);
  }
  if (filter?.limit !== undefined) {
    params.set('limit', String(filter.limit));
  }
  if (filter?.offset !== undefined) {
    params.set('offset', String(filter.offset));
  }
  const query = params.toString();
  const url = query ? `/api/v1/jobs?${query}` : '/api/v1/jobs';
  return apiFetch(url, JobsListResponseSchema);
}

export async function getJob(jobId: string): Promise<JobDetailResponse> {
  return apiFetch(`/api/v1/jobs/${encodeURIComponent(jobId)}`, JobDetailResponseSchema);
}

export async function cancelJob(jobId: string): Promise<JobDetail> {
  const res = await apiFetch(
    `/api/v1/jobs/${encodeURIComponent(jobId)}/cancel`,
    JobResponseSchema,
    { method: 'POST', body: {} },
  );
  return res.job;
}

export async function retryJob(jobId: string): Promise<JobDetail> {
  const res = await apiFetch(
    `/api/v1/jobs/${encodeURIComponent(jobId)}/retry`,
    JobResponseSchema,
    { method: 'POST', body: {} },
  );
  return res.job;
}

export async function listSchedules(filter?: {
  project_id?: string;
  enabled?: boolean;
}): Promise<Schedule[]> {
  const params = new URLSearchParams();
  if (filter?.project_id) {
    params.set('project_id', filter.project_id);
  }
  if (filter?.enabled !== undefined) {
    params.set('enabled', String(filter.enabled));
  }
  const query = params.toString();
  const url = query ? `/api/v1/schedules?${query}` : '/api/v1/schedules';
  const res = await apiFetch(url, SchedulesListResponseSchema);
  return res.schedules;
}

export async function createSchedule(input: CreateScheduleInput): Promise<Schedule> {
  const res = await apiFetch('/api/v1/schedules', ScheduleResponseSchema, {
    method: 'POST',
    body: input,
  });
  return res.schedule;
}

export async function updateSchedule(
  scheduleId: string,
  patch: UpdateScheduleInput,
): Promise<Schedule> {
  const res = await apiFetch(
    `/api/v1/schedules/${encodeURIComponent(scheduleId)}`,
    ScheduleResponseSchema,
    {
      method: 'PATCH',
      body: patch,
    },
  );
  return res.schedule;
}

export async function deleteSchedule(scheduleId: string): Promise<DeletedResponse> {
  return apiFetch(
    `/api/v1/schedules/${encodeURIComponent(scheduleId)}`,
    DeletedResponseSchema,
    { method: 'DELETE' },
  );
}

export async function triggerSchedule(scheduleId: string): Promise<JobDetail> {
  const res = await apiFetch(
    `/api/v1/schedules/${encodeURIComponent(scheduleId)}/trigger`,
    JobResponseSchema,
    { method: 'POST', body: {} },
  );
  return res.job;
}

export async function runCronTick(): Promise<CronTickResponse> {
  return apiFetch('/api/v1/cron/tick', CronTickResponseSchema, {
    method: 'POST',
    body: {},
  });
}

// Site Audits

export async function fetchAuditCapabilities(projectId: string): Promise<AuditCapabilities> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits/capabilities`,
    AuditCapabilitiesSchema,
  );
}

export async function listAudits(
  projectId: string,
  options?: { limit?: number; offset?: number },
): Promise<ListAuditsResponse> {
  const params = new URLSearchParams();
  if (options?.limit !== undefined) {
    params.set('limit', String(options.limit));
  }
  if (options?.offset !== undefined) {
    params.set('offset', String(options.offset));
  }
  const query = params.toString();
  const base = `/api/v1/projects/${encodeURIComponent(projectId)}/audits`;
  return apiFetch(query ? `${base}?${query}` : base, ListAuditsResponseSchema);
}

export async function startAudit(
  projectId: string,
  input: StartAuditInput,
): Promise<StartAuditResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits`,
    StartAuditResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

export async function fetchAuditSummary(
  projectId: string,
  auditId: string,
): Promise<AuditSummary> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}`,
    AuditSummarySchema,
  );
}

export async function fetchAuditPages(
  projectId: string,
  auditId: string,
  filter?: AuditPagesFilter,
): Promise<ListAuditPagesResponse> {
  const params = new URLSearchParams();
  if (filter?.page !== undefined) {
    params.set('page', String(filter.page));
  }
  if (filter?.pageSize !== undefined) {
    params.set('pageSize', String(filter.pageSize));
  }
  if (filter?.sort) {
    params.set('sort', filter.sort);
  }
  if (filter?.order) {
    params.set('order', filter.order);
  }
  if (filter?.query?.trim()) {
    params.set('query', filter.query.trim());
  }
  if (filter?.urlContains?.trim()) {
    params.set('urlContains', filter.urlContains.trim());
  }
  if (filter?.status && filter.status !== 'all') {
    params.set('status', filter.status);
  }
  if (filter?.statusCode !== undefined) {
    params.set('statusCode', String(filter.statusCode));
  }
  if (filter?.fetchClass && filter.fetchClass !== 'all') {
    params.set('fetchClass', filter.fetchClass);
  }
  if (filter?.minWords !== undefined) {
    params.set('minWords', String(filter.minWords));
  }
  if (filter?.maxWords !== undefined) {
    params.set('maxWords', String(filter.maxWords));
  }
  if (filter?.minResponseMs !== undefined) {
    params.set('minResponseMs', String(filter.minResponseMs));
  }
  if (filter?.maxResponseMs !== undefined) {
    params.set('maxResponseMs', String(filter.maxResponseMs));
  }
  if (filter?.missingAlt && filter.missingAlt !== 'all') {
    params.set('missingAlt', filter.missingAlt);
  }

  const query = params.toString();
  const base = `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}/pages`;
  return apiFetch(query ? `${base}?${query}` : base, ListAuditPagesResponseSchema);
}

export async function fetchAuditPageDetail(
  projectId: string,
  auditId: string,
  pageId: string,
): Promise<AuditPageDetail> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}/pages/${encodeURIComponent(pageId)}`,
    AuditPageDetailSchema,
  );
}

export async function fetchAuditIssues(
  projectId: string,
  auditId: string,
  filter?: AuditIssuesFilter,
): Promise<ListAuditIssuesResponse> {
  const params = new URLSearchParams();
  if (filter?.issueType) {
    params.set('issueType', filter.issueType);
  }
  if (filter?.severity) {
    params.set('severity', filter.severity);
  }
  if (filter?.page !== undefined) {
    params.set('page', String(filter.page));
  }
  if (filter?.pageSize !== undefined) {
    params.set('pageSize', String(filter.pageSize));
  }

  const query = params.toString();
  const base = `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}/issues`;
  return apiFetch(query ? `${base}?${query}` : base, ListAuditIssuesResponseSchema);
}

export async function cancelAudit(
  projectId: string,
  auditId: string,
): Promise<CancelAuditResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}/cancel`,
    CancelAuditResponseSchema,
    {
      method: 'POST',
      body: {},
    },
  );
}

export async function deleteAudit(
  projectId: string,
  auditId: string,
): Promise<DeleteAuditResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}`,
    DeleteAuditResponseSchema,
    {
      method: 'DELETE',
    },
  );
}

export async function fetchLighthouseExport(
  projectId: string,
  auditId: string,
  resultId: string,
  params: LighthouseExportParams,
): Promise<LighthouseExportResponse> {
  const query = new URLSearchParams();
  query.set('export', params.export);
  if (params.category) {
    query.set('category', params.category);
  }
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/audits/${encodeURIComponent(auditId)}/lighthouse/${encodeURIComponent(resultId)}?${query.toString()}`,
    LighthouseExportResponseSchema,
  );
}

// Crawler Access Credentials

function crawlerCredentialsBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/crawler-credentials`;
}

export async function listCrawlerCredentials(
  projectId: string,
): Promise<ListCrawlerCredentialsResponse> {
  return apiFetch(crawlerCredentialsBase(projectId), ListCrawlerCredentialsResponseSchema);
}

export async function putCrawlerCredential(
  projectId: string,
  input: PutCrawlerCredentialInput,
): Promise<CrawlerCredentialSummary> {
  const response = await apiFetch(
    crawlerCredentialsBase(projectId),
    CrawlerCredentialResponseSchema,
    {
      method: 'PUT',
      body: input,
      mapError: (status, error) => {
        if (status !== 422) {
          return undefined;
        }
        const envelope = CrawlerCredentialProblemEnvelopeSchema.safeParse(error.raw);
        if (!envelope.success) {
          return undefined;
        }
        return new CrawlerCredentialProblemError(
          status,
          error.code,
          error.message,
          envelope.data.problem,
        );
      },
    },
  );
  return response.credential;
}

export async function deleteCrawlerCredential(
  projectId: string,
  credentialId: string,
): Promise<DeleteCrawlerCredentialResponse> {
  return apiFetch(
    `${crawlerCredentialsBase(projectId)}/${encodeURIComponent(credentialId)}`,
    DeleteCrawlerCredentialResponseSchema,
    { method: 'DELETE' },
  );
}

// ---------------------------------------------------------------------------
// Server-Sent Events Subscription (Single Shared EventSource)
// ---------------------------------------------------------------------------

export type SseConnectionStatus = 'idle' | 'connecting' | 'connected' | 'reconnecting' | 'error';

export type JobEventName = 'job.updated' | 'job.progress' | 'job.completed';

export type AuditProgressListener = (payload: AuditProgressEvent) => void;

const auditProgressListeners = new Set<AuditProgressListener>();

export function subscribeAuditProgress(listener: AuditProgressListener): () => void {
  auditProgressListeners.add(listener);
  return () => {
    auditProgressListeners.delete(listener);
  };
}

function emitAuditProgress(payload: AuditProgressEvent): void {
  for (const listener of auditProgressListeners) {
    listener(payload);
  }
}

export interface SseEventHandlers {
  onMessage?: (event: MessageEvent) => void;
  onJobEvent?: (type: JobEventName, payload: JobEventPayload, raw: MessageEvent) => void;
  onJobUpdated?: (payload: JobEventPayload, raw: MessageEvent) => void;
  onJobProgress?: (payload: JobEventPayload, raw: MessageEvent) => void;
  onJobCompleted?: (payload: JobEventPayload, raw: MessageEvent) => void;
  onAuditProgress?: (payload: AuditProgressEvent, raw: MessageEvent) => void;
}

const JOB_EVENT_NAMES: readonly JobEventName[] = [
  'job.updated',
  'job.progress',
  'job.completed',
];

export function subscribeEvents(
  onStatus: (status: SseConnectionStatus) => void,
  handlers?: SseEventHandlers | ((event: MessageEvent) => void),
): () => void {
  const resolvedHandlers: SseEventHandlers =
    typeof handlers === 'function' ? { onMessage: handlers } : (handlers ?? {});

  onStatus('connecting');
  const source = new EventSource('/api/v1/events');

  source.onopen = () => {
    onStatus('connected');
  };

  source.onmessage = (event) => {
    onStatus('connected');
    resolvedHandlers.onMessage?.(event);
  };

  source.onerror = () => {
    onStatus(source.readyState === 2 ? 'error' : 'reconnecting');
  };

  const registeredListeners: Array<[string, EventListener]> = [];

  if (typeof source.addEventListener === 'function') {
    for (const eventName of JOB_EVENT_NAMES) {
      const listener: EventListener = (rawEvent) => {
        onStatus('connected');
        const messageEvent = rawEvent as MessageEvent;
        try {
          const decoded: unknown = JSON.parse(String(messageEvent.data ?? ''));
          const parsed = JobEventPayloadSchema.safeParse(decoded);
          if (!parsed.success) {
            return;
          }
          if (eventName === 'job.updated') {
            resolvedHandlers.onJobUpdated?.(parsed.data, messageEvent);
          } else if (eventName === 'job.progress') {
            resolvedHandlers.onJobProgress?.(parsed.data, messageEvent);
          } else if (eventName === 'job.completed') {
            resolvedHandlers.onJobCompleted?.(parsed.data, messageEvent);
          }
          resolvedHandlers.onJobEvent?.(eventName, parsed.data, messageEvent);
        } catch {
          // Ignore malformed event payloads so a single bad frame never breaks the stream.
        }
      };
      source.addEventListener(eventName, listener);
      registeredListeners.push([eventName, listener]);
    }

    const auditListener: EventListener = (rawEvent) => {
      onStatus('connected');
      const messageEvent = rawEvent as MessageEvent;
      try {
        const decoded: unknown = JSON.parse(String(messageEvent.data ?? ''));
        const parsed = AuditProgressEventSchema.safeParse(decoded);
        if (!parsed.success) {
          return;
        }
        resolvedHandlers.onAuditProgress?.(parsed.data, messageEvent);
        emitAuditProgress(parsed.data);
      } catch {
        // Ignore malformed event payloads so a single bad frame never breaks the stream.
      }
    };
    source.addEventListener('audit.progress', auditListener);
    registeredListeners.push(['audit.progress', auditListener]);
  }

  return () => {
    if (typeof source.removeEventListener === 'function') {
      for (const [eventName, listener] of registeredListeners) {
        source.removeEventListener(eventName, listener);
      }
    }
    source.close();
  };
}
