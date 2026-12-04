import { z } from 'zod';

// ---------------------------------------------------------------------------
// Error types & global 401 notification bus
// ---------------------------------------------------------------------------

const AIVisCSVRowErrorSchema = z.object({
  row: z.number().int(),
  reason: z.string(),
});

export type AIVisCSVRowError = z.infer<typeof AIVisCSVRowErrorSchema>;

interface ApiErrorDetails {
  runId?: string;
  fieldErrors?: AIVisCSVRowError[];
  retryable?: boolean;
  retryAfterSeconds?: number;
  /** The decoded JSON error body, when there was one; read by mapError hooks. */
  body?: unknown;
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly runId?: string;
  readonly fieldErrors?: AIVisCSVRowError[];
  readonly retryable?: boolean;
  readonly retryAfterSeconds?: number;
  readonly body?: unknown;

  constructor(status: number, code: string, message: string, details?: ApiErrorDetails) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.runId = details?.runId;
    this.fieldErrors = details?.fieldErrors;
    this.retryable = details?.retryable;
    this.retryAfterSeconds = details?.retryAfterSeconds;
    this.body = details?.body;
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

/**
 * Reports whether an error response means the local lab_session is missing or
 * expired. Only this case opens UnlockModal: any other 401 code, and every
 * upstream failure such as 424 REQUIRES_RECONNECT, stays a component error.
 */
export function isSessionUnauthorized(status: number, code: string): boolean {
  if (status !== 401) {
    return false;
  }
  return code === 'UNAUTHORIZED';
}

export const ApiErrorEnvelopeSchema = z.object({
  error: z.string().optional(),
  code: z.string().optional(),
  run_id: z.string().optional(),
  errors: z.array(AIVisCSVRowErrorSchema).optional(),
  retryable: z.boolean().optional(),
  retry_after_seconds: z.number().optional(),
});

function defaultCodeForStatus(status: number): string {
  switch (status) {
    case 400:
      return 'VALIDATION_ERROR';
    case 401:
      return 'UNAUTHORIZED';
    case 402:
      return 'BUDGET_EXCEEDED';
    case 403:
      return 'FORBIDDEN';
    case 404:
      return 'NOT_FOUND';
    case 405:
      return 'METHOD_NOT_ALLOWED';
    case 409:
      return 'CONFLICT';
    case 410:
      return 'EXPORT_EXPIRED';
    case 412:
      return 'EXTERNAL_NOT_CONFIGURED';
    case 413:
      return 'PAYLOAD_TOO_LARGE';
    case 422:
      return 'TARGET_BLOCKED';
    case 424:
      return 'REQUIRES_RECONNECT';
    case 429:
      return 'RATE_LIMITED';
    case 501:
      return 'ENDPOINT_UNSUPPORTED';
    case 502:
      return 'EXTERNAL_AUTH_FAILED';
    case 503:
      return 'UPSTREAM_UNAVAILABLE';
    default:
      return 'INTERNAL_ERROR';
  }
}

interface ParsedErrorResponse {
  code: string;
  message: string;
  runId?: string;
  fieldErrors?: AIVisCSVRowError[];
  retryable?: boolean;
  retryAfterSeconds?: number;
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
        runId: parsed.data.run_id,
        fieldErrors: parsed.data.errors,
        retryable: parsed.data.retryable,
        retryAfterSeconds: parsed.data.retry_after_seconds,
        raw,
      };
    }
  } catch {
    // Non-JSON error body; fall back to status defaults.
  }
  return { code: fallbackCode, message: fallbackMessage, raw };
}

interface ThrowForErrorResponseOptions {
  /** Notify the onUnauthorized listeners when the session is unauthorized. */
  notifyOn401: boolean;
  /** Optional hook mapping the ApiError to a richer typed error. */
  mapError?: (err: ApiError) => Error;
}

/**
 * The single error path for every non-2xx response that is not the bootstrap
 * token exchange. It parses the flat envelope, applies the strict session guard
 * (only 401 UNAUTHORIZED notifies and throws UnauthorizedError), and otherwise
 * throws an ApiError carrying the retry metadata, passed through mapError.
 */
async function throwForErrorResponse(
  res: Response,
  opts: ThrowForErrorResponseOptions,
): Promise<never> {
  const parsed = await parseErrorResponse(res);
  if (isSessionUnauthorized(res.status, parsed.code)) {
    if (opts.notifyOn401) {
      emitUnauthorized();
    }
    throw new UnauthorizedError(parsed.message || 'Session authentication required');
  }
  const err = new ApiError(res.status, parsed.code, parsed.message, {
    runId: parsed.runId,
    fieldErrors: parsed.fieldErrors,
    retryable: parsed.retryable,
    retryAfterSeconds: parsed.retryAfterSeconds,
    body: parsed.raw,
  });
  throw opts.mapError ? opts.mapError(err) : err;
}

export interface ApiFetchOptions {
  method?: string;
  body?: unknown;
  signal?: AbortSignal;
  notifyOn401?: boolean;
  /** Optional hook mapping a non-2xx ApiError to a richer typed error. */
  mapError?: (err: ApiError) => Error;
}

export async function apiFetch<T>(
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

  if (!response.ok) {
    await throwForErrorResponse(response, { notifyOn401, mapError });
  }

  const payload: unknown = await response.json();
  return schema.parse(payload);
}

async function apiFetchText(
  url: string,
  options: { signal?: AbortSignal; notifyOn401?: boolean } = {},
): Promise<{ content: string; contentType: string; fileName: string | null }> {
  const { signal, notifyOn401 = true } = options;
  const response = await fetch(url, {
    method: 'GET',
    credentials: 'same-origin',
    signal,
  });

  if (!response.ok) {
    await throwForErrorResponse(response, { notifyOn401 });
  }

  const content = await response.text();
  const contentType = response.headers.get('Content-Type') ?? 'text/plain; charset=utf-8';
  const disposition = response.headers.get('Content-Disposition') ?? '';
  const match = /filename="?([^";\r\n]+)"?/i.exec(disposition);
  return {
    content,
    contentType,
    fileName: match?.[1] ?? null,
  };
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

const ProjectSchema = z.object({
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

const ScrapedPageSchema = z.object({
  url: z.string(),
  title: z.string().nullable(),
  text: z.string(),
  rendered_via_js: z.boolean(),
});

export const SiteReadResultSchema = z.object({
  root_url: z.string().optional(),
  blocked: z.boolean(),
  discovered_urls: z.array(z.string()).optional(),
  pages: z.array(ScrapedPageSchema),
});

export type SiteReadResult = z.infer<typeof SiteReadResultSchema>;

// ---------------------------------------------------------------------------
// Project Context & Onboarding Save Schemas
// ---------------------------------------------------------------------------

const CanonicalSectionKeySchema = z.enum([
  'business_overview',
  'current_goal',
  'positioning',
  'writing_preferences',
]);

export type CanonicalSectionKey = z.infer<typeof CanonicalSectionKeySchema>;

const KeyPageRoleSchema = z.enum(['hub', 'spoke', 'money', 'other']);
export type KeyPageRole = z.infer<typeof KeyPageRoleSchema>;

const ContextSectionSchema = z.object({
  key: z.string(),
  content: z.string(),
  updated_at: z.string(),
  updated_by: z.string(),
});

const CustomSectionSchema = z.object({
  slug: z.string(),
  title: z.string().nullable(),
  content: z.string(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type CustomSection = z.infer<typeof CustomSectionSchema>;

const CompetitorSchema = z.object({
  id: z.string(),
  domain: z.string(),
  name: z.string().nullable(),
  notes: z.string().nullable(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type Competitor = z.infer<typeof CompetitorSchema>;

const KeyPageSchema = z.object({
  id: z.string(),
  url: z.string(),
  role: KeyPageRoleSchema,
  topic: z.string().nullable(),
  notes: z.string().nullable(),
  updated_at: z.string(),
  updated_by: z.string(),
});

export type KeyPage = z.infer<typeof KeyPageSchema>;

const ResearchLogEntrySchema = z.object({
  id: z.string(),
  entry_date: z.string(),
  summary: z.string(),
  created_by: z.string(),
  created_at: z.string(),
});

const ProjectContextSchema = z.object({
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

const OnboardingSaveResponseSchema = z.object({
  project: ProjectSchema,
  context: ProjectContextSchema,
});

export type OnboardingSaveResponse = z.infer<typeof OnboardingSaveResponseSchema>;

const CompetitorInputSchema = z.object({
  domain: z.string(),
  name: z.string().optional(),
  notes: z.string().optional(),
});

export type CompetitorInput = z.infer<typeof CompetitorInputSchema>;

const KeyPageInputSchema = z.object({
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

const PatchOpSchema = z.discriminatedUnion('op', [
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

const JobStatusSchema = z.enum([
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

export const JobProgressSchema = z.looseObject({
  phase: z.string().optional(),
  completed: z.number().optional(),
  total: z.number().optional(),
  message: z.string().optional(),
  extra: z.record(z.string(), z.unknown()).optional(),
});

const JobSummarySchema = z.object({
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

const JobDetailSchema = JobSummarySchema;
export type JobDetail = z.infer<typeof JobDetailSchema>;

export const JobsListResponseSchema = z.object({
  jobs: z.array(JobSummarySchema),
  total: z.number().int(),
});

export type JobsListResponse = z.infer<typeof JobsListResponseSchema>;

const StepKindSchema = z.enum(['general', 'paid_submission', 'poll', 'finalize']);

const JobStepSchema = z.object({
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

const JobDetailResponseSchema = z.object({
  job: JobDetailSchema,
  steps: z.array(JobStepSchema),
});

export type JobDetailResponse = z.infer<typeof JobDetailResponseSchema>;

const JobResponseSchema = z.object({
  job: JobDetailSchema,
});

const ScheduleKindSchema = z.enum(['cron', 'interval']);
export type ScheduleKind = z.infer<typeof ScheduleKindSchema>;

const MisfirePolicySchema = z.enum(['coalesce_one', 'skip']);
export type MisfirePolicy = z.infer<typeof MisfirePolicySchema>;

const ScheduleSchema = z.object({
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

const SchedulesListResponseSchema = z.object({
  schedules: z.array(ScheduleSchema),
});

const ScheduleResponseSchema = z.object({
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

const WatchdogReportSchema = z.object({
  lock_acquired: z.boolean(),
  reclaimed: z.number().int(),
  requeued: z.number().int(),
  failed: z.number().int(),
  cancelled: z.number().int(),
});

const SchedulerTickReportSchema = z.object({
  lock_acquired: z.boolean(),
  schedules_due: z.number().int(),
  enqueued: z.number().int(),
  skipped: z.number().int(),
});

const CronTickResponseSchema = z.object({
  watchdog: WatchdogReportSchema,
  scheduler: SchedulerTickReportSchema,
});

export type CronTickResponse = z.infer<typeof CronTickResponseSchema>;

const JobEventPayloadSchema = z.object({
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

const AuditStatusSchema = z.enum(['running', 'completed', 'failed', 'cancelled']);
export type AuditStatus = z.infer<typeof AuditStatusSchema>;

const AuditPhaseSchema = z.enum([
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

const AuditErrorCodeSchema = z.enum([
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

const FetchClassSchema = z.enum(['ok', 'blocked', 'rate_limited', 'error']);
export type FetchClass = z.infer<typeof FetchClassSchema>;

const IssueSeveritySchema = z.enum(['critical', 'warning', 'info']);
export type IssueSeverity = z.infer<typeof IssueSeveritySchema>;

const LighthouseStrategySchema = z.enum(['auto', 'none']);
export type LighthouseStrategy = z.infer<typeof LighthouseStrategySchema>;

const LinksSourceSchema = z.enum(['live', 'cache', 'counts_only']);
export type LinksSource = z.infer<typeof LinksSourceSchema>;

const AuditCapabilitiesSchema = z.object({
  canRenderJavaScript: z.boolean(),
  canStoreCrawlerAccess: z.boolean(),
  canRunLighthouse: z.boolean(),
  lighthouseProvider: z.string(),
  extAnalyzerMode: z.string(),
});
export type AuditCapabilities = z.infer<typeof AuditCapabilitiesSchema>;

const AuditConfigSchema = z.object({
  maxPages: z.number().int(),
  lighthouseStrategy: z.string(),
  renderJavaScript: z.boolean(),
  excludePaths: z.array(z.string()).nullable().optional(),
  crawlerCredentialId: z.string().optional(),
  renderCreditCap: z.number().int().optional(),
});

const CrawlThrottleStateSchema = z.object({
  intervalMs: z.number().int(),
  nextRequestAt: z.number().int(),
  pausedUntil: z.number().int(),
  refusals: z.record(z.string(), z.number().int()).nullable().optional(),
  givenUpRun: z.number().int(),
  served: z.number().int(),
  cooldownMs: z.number().int(),
});

const AuditSchema = z.object({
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

const AuditListItemSchema = z.object({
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

const ListAuditsResponseSchema = z.object({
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

const StartAuditResponseSchema = z.object({
  auditId: z.string(),
  jobId: z.string().nullable(),
  status: AuditStatusSchema,
  currentPhase: AuditPhaseSchema,
});
export type StartAuditResponse = z.infer<typeof StartAuditResponseSchema>;

const IssueGroupCountSchema = z.object({
  issueType: z.string(),
  severity: IssueSeveritySchema,
  count: z.number().int(),
});
export type IssueGroupCount = z.infer<typeof IssueGroupCountSchema>;

const FetchClassCountsSchema = z.object({
  ok: z.number().int(),
  blocked: z.number().int(),
  rate_limited: z.number().int(),
  error: z.number().int(),
});

const AuditLighthouseResultSchema = z.object({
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

const LighthouseExportModeSchema = z.enum(['full', 'issues', 'category']);
export type LighthouseExportMode = z.infer<typeof LighthouseExportModeSchema>;

const LighthouseCategorySchema = z.enum([
  'performance',
  'accessibility',
  'best-practices',
  'seo',
]);
export type LighthouseCategory = z.infer<typeof LighthouseCategorySchema>;

const LighthouseExportIssueSchema = z.object({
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

const LighthouseExportResponseSchema = z.object({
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

const AuditSummarySchema = z.object({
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

const AuditPageRowSchema = z.object({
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

const ListAuditPagesResponseSchema = z.object({
  rows: z.array(AuditPageRowSchema),
  totalCount: z.number().int(),
});
export type ListAuditPagesResponse = z.infer<typeof ListAuditPagesResponseSchema>;

const AuditPageSchema = z.object({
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

const AuditIssueSchema = z.object({
  id: z.string(),
  auditId: z.string(),
  pageId: z.string().nullable(),
  pageUrl: z.string(),
  issueType: z.string(),
  severity: IssueSeveritySchema,
  detailsJson: z.unknown().nullable().optional(),
});
export type AuditIssue = z.infer<typeof AuditIssueSchema>;

const ListAuditIssuesResponseSchema = z.object({
  rows: z.array(AuditIssueSchema),
  totalCount: z.number().int(),
});
export type ListAuditIssuesResponse = z.infer<typeof ListAuditIssuesResponseSchema>;

const AuditPageDetailSchema = z.object({
  page: AuditPageSchema,
  issues: z.array(AuditIssueSchema),
  lighthouse: z.array(AuditLighthouseResultSchema),
  inlinks: z.array(z.string()),
  outlinks: z.array(z.string()),
  linksSource: LinksSourceSchema,
});
export type AuditPageDetail = z.infer<typeof AuditPageDetailSchema>;

const CancelAuditResponseSchema = z.object({
  auditId: z.string(),
  status: AuditStatusSchema,
});
export type CancelAuditResponse = z.infer<typeof CancelAuditResponseSchema>;

const DeleteAuditResponseSchema = z.object({
  deleted: z.boolean(),
});
export type DeleteAuditResponse = z.infer<typeof DeleteAuditResponseSchema>;

const AuditRecentPageSchema = z.object({
  url: z.string(),
  statusCode: z.number().int().nullable(),
  title: z.string().nullable(),
  fetchClass: FetchClassSchema,
  crawledAt: z.string(),
});
export type AuditRecentPage = z.infer<typeof AuditRecentPageSchema>;

const AuditProgressEventSchema = z.object({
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

const CrawlerCredentialProviderSchema = z.enum(['cookie']);
type CrawlerCredentialProvider = z.infer<typeof CrawlerCredentialProviderSchema>;

// The provider is parsed leniently: a database written before the cookie-only change can still
// hold a non-cookie row, which the panel lists as a delete-only legacy credential instead of
// failing the whole list. Writes stay restricted to CrawlerCredentialProviderSchema.
const CrawlerCredentialSummarySchema = z.object({
  id: z.string(),
  projectId: z.string(),
  host: z.string(),
  provider: z.string(),
  createdAt: z.string(),
  expiresAt: z.string().nullable(),
});
export type CrawlerCredentialSummary = z.infer<typeof CrawlerCredentialSummarySchema>;

const ListCrawlerCredentialsResponseSchema = z.object({
  credentials: z.array(CrawlerCredentialSummarySchema),
});
export type ListCrawlerCredentialsResponse = z.infer<typeof ListCrawlerCredentialsResponseSchema>;

const CrawlerCredentialResponseSchema = z.object({
  credential: CrawlerCredentialSummarySchema,
});

const DeleteCrawlerCredentialResponseSchema = z.object({
  deleted: z.boolean(),
});
export type DeleteCrawlerCredentialResponse = z.infer<
  typeof DeleteCrawlerCredentialResponseSchema
>;

const CrawlerCredentialProblemSchema = z.object({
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
      mapError: (err) => {
        if (err.status !== 422) {
          return err;
        }
        const envelope = CrawlerCredentialProblemEnvelopeSchema.safeParse(err.body);
        if (!envelope.success) {
          return err;
        }
        return new CrawlerCredentialProblemError(
          err.status,
          err.code,
          err.message,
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
// External Commercial Gateway & Local Budget Guard Schemas & API Helpers
// ---------------------------------------------------------------------------

export const SpendLedgerProviderSchema = z.enum(['dataforseo', 'openrouter']);

const SpendLedgerChannelSchema = z.enum(['paid', 'free']);

const SpendLedgerEntrySchema = z.object({
  id: z.string(),
  project_id: z.string().nullable(),
  provider: SpendLedgerProviderSchema,
  endpoint: z.string(),
  operation: z.string(),
  channel: SpendLedgerChannelSchema,
  estimated_usd: z.number(),
  actual_usd: z.number().nullable(),
  charged_on_parse_error: z.boolean(),
  http_status: z.number().int().nullable(),
  upstream_status_code: z.number().int().nullable(),
  request_id: z.string(),
  idempotency_key: z.string().nullable().optional(),
  created_at: z.string(),
});
export type SpendLedgerEntry = z.infer<typeof SpendLedgerEntrySchema>;

export const DataForSEOReadinessSchema = z.object({
  configured: z.boolean(),
  mode: z.enum(['direct', 'none']),
});

const OpenRouterReadinessSchema = z.object({
  configured: z.boolean(),
  base_url: z.string(),
  model: z.string(),
});

const ProviderReadinessSchema = z.object({
  dataforseo: DataForSEOReadinessSchema,
  openrouter: OpenRouterReadinessSchema,
});

const ProviderSpend30dSchema = z.object({
  provider: z.string(),
  spend_usd: z.number(),
  call_count: z.number().int(),
});

export const BudgetSummaryResponseSchema = z.object({
  utc_day: z.string(),
  single_call_usd_limit: z.number(),
  daily_usd_limit: z.number(),
  today_spend_usd: z.number(),
  today_settled_usd: z.number(),
  today_reserved_usd: z.number(),
  remaining_daily_usd: z.number(),
  rolling_30d_spend_usd: z.number(),
  today_paid_call_count: z.number().int(),
  today_free_call_count: z.number().int(),
  providers: ProviderReadinessSchema,
  by_provider_30d: z.array(ProviderSpend30dSchema),
  total_entries: z.number().int(),
  recent_entries: z.array(SpendLedgerEntrySchema),
});
export type BudgetSummaryResponse = z.infer<typeof BudgetSummaryResponseSchema>;

export const ExternalBalanceResponseSchema = z.object({
  provider: z.string(),
  login: z.string(),
  timezone: z.string(),
  total_deposited_usd: z.number(),
  balance_usd: z.number(),
  day_stats: z.record(z.string(), z.unknown()),
  minute_stats: z.record(z.string(), z.unknown()),
  checked_at: z.string(),
});
export type ExternalBalanceResponse = z.infer<typeof ExternalBalanceResponseSchema>;

const ConnectivityCheckResultSchema = z.object({
  provider: z.string(),
  configured: z.boolean(),
  ok: z.boolean(),
  code: z.string().optional(),
  message: z.string().optional(),
  latency_ms: z.number().int(),
  detail: z.record(z.string(), z.unknown()).optional(),
  checked_at: z.string(),
});
export type ConnectivityCheckResult = z.infer<typeof ConnectivityCheckResultSchema>;

export const ExternalCheckResponseSchema = z.object({
  checks: z.array(ConnectivityCheckResultSchema),
});
export type ExternalCheckResponse = z.infer<typeof ExternalCheckResponseSchema>;

export interface BudgetSummaryQueryParams {
  projectId?: string;
  provider?: string;
  channel?: string;
  limit?: number;
  offset?: number;
}

export async function fetchBudgetSummary(
  params?: BudgetSummaryQueryParams,
): Promise<BudgetSummaryResponse> {
  const query = new URLSearchParams();
  if (params?.projectId) {
    query.set('project_id', params.projectId);
  }
  if (params?.provider && params.provider !== 'all') {
    query.set('provider', params.provider);
  }
  if (params?.channel && params.channel !== 'all') {
    query.set('channel', params.channel);
  }
  if (params?.limit !== undefined) {
    query.set('limit', String(params.limit));
  }
  if (params?.offset !== undefined) {
    query.set('offset', String(params.offset));
  }
  const qs = query.toString();
  const url = qs ? `/api/v1/budget/summary?${qs}` : '/api/v1/budget/summary';
  return apiFetch(url, BudgetSummaryResponseSchema);
}

export async function fetchExternalBalance(): Promise<ExternalBalanceResponse> {
  return apiFetch('/api/v1/external/balance', ExternalBalanceResponseSchema);
}

export async function runExternalCheck(
  provider: 'dataforseo' | 'openrouter' | 'all',
): Promise<ExternalCheckResponse> {
  return apiFetch('/api/v1/external/check', ExternalCheckResponseSchema, {
    method: 'POST',
    body: { provider },
  });
}

// ---------------------------------------------------------------------------
// AI Search Visibility Prompt Tracking Schemas & API Helpers (17 Endpoints)
// ---------------------------------------------------------------------------

const AIVisEngineSchema = z.enum([
  'chatgpt',
  'gemini',
  'google_ai_overview',
  'google_ai_mode',
  'claude',
  'perplexity',
]);
export type AIVisEngine = z.infer<typeof AIVisEngineSchema>;

const AIVisScheduleIntervalSchema = z.enum(['daily', 'weekly', 'monthly']);
export type AIVisScheduleInterval = z.infer<typeof AIVisScheduleIntervalSchema>;

const AIVisRunTriggerSchema = z.enum(['manual', 'baseline', 'scheduled']);

const AIVisRunStatusSchema = z.enum(['queued', 'running', 'completed', 'partial', 'failed']);

const AIVisBrandedFilterSchema = z.enum(['neutral', 'branded', 'all']);
export type AIVisBrandedFilter = z.infer<typeof AIVisBrandedFilterSchema>;

const AIVisSourceGroupBySchema = z.enum(['url', 'domain']);
export type AIVisSourceGroupBy = z.infer<typeof AIVisSourceGroupBySchema>;

const AIVisSourceOwnershipSchema = z.enum(['all', 'own', 'competitor', 'other']);
export type AIVisSourceOwnership = z.infer<typeof AIVisSourceOwnershipSchema>;

const AIVisComparisonStatusSchema = z.enum([
  'comparable',
  'incomplete',
  'scope_changed',
  'no_previous',
  'no_data',
]);

const AIVisTextSpanSchema = z.object({
  start: z.number().int(),
  end: z.number().int(),
});
export type AIVisTextSpan = z.infer<typeof AIVisTextSpanSchema>;

const AIVisTrackerCompetitorSchema = z.object({
  name: z.string(),
  domain: z.string(),
  aliases: z.array(z.string()).optional(),
});
export type AIVisTrackerCompetitor = z.infer<typeof AIVisTrackerCompetitorSchema>;

const AIVisTrackerSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  target_brand_name: z.string().nullable().optional(),
  target_brand_domain: z.string().nullable().optional(),
  brand_aliases: z.array(z.string()),
  competitors: z.array(AIVisTrackerCompetitorSchema),
  enabled: z.boolean(),
  active_engines: z.array(AIVisEngineSchema),
  country_code: z.string(),
  location_code: z.number().int(),
  language_code: z.string(),
  schedule_interval: AIVisScheduleIntervalSchema,
  schedule_id: z.string().nullable().optional(),
  next_check_at: z.string().nullable().optional(),
  last_skip_reason: z.string().nullable().optional(),
  created_at: z.string(),
  updated_at: z.string(),
});

const AIVisPromptViewSchema = z.object({
  id: z.string(),
  topic: z.string(),
  text: z.string(),
  paused: z.boolean(),
  branded: z.boolean(),
  archived_at: z.string().nullable().optional(),
  replaces_prompt_id: z.string().nullable().optional(),
  created_at: z.string(),
  updated_at: z.string(),
});
export type AIVisPromptView = z.infer<typeof AIVisPromptViewSchema>;

const AIVisBrandViewSchema = z.object({
  name: z.string(),
  domain: z.string(),
  aliases: z.array(z.string()).optional(),
  is_target: z.boolean(),
});

const AIVisEngineCapabilitySchema = z.object({
  engine: AIVisEngineSchema,
  track: z.string(),
  scheduled_cost_usd: z.number(),
  live_cost_usd: z.number(),
  unsupported_location_codes: z.array(z.number().int()),
});
export type AIVisEngineCapability = z.infer<typeof AIVisEngineCapabilitySchema>;

const AIVisEngineRunCountsSchema = z.object({
  expected: z.number().int(),
  answered: z.number().int(),
  no_answer: z.number().int(),
  failed: z.number().int(),
  pending: z.number().int(),
});

const AIVisRunViewSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  tracker_id: z.string(),
  job_id: z.string().nullable().optional(),
  trigger: AIVisRunTriggerSchema,
  status: AIVisRunStatusSchema,
  country_code: z.string(),
  location_code: z.number().int(),
  language_code: z.string(),
  engines: z.array(AIVisEngineSchema),
  expected_count: z.number().int(),
  answered_count: z.number().int(),
  no_answer_count: z.number().int(),
  failed_count: z.number().int(),
  pending_count: z.number().int(),
  engine_counts: z.record(z.string(), AIVisEngineRunCountsSchema),
  evaluator_mode: z.string(),
  evaluator_degraded: z.boolean(),
  late_read_deadline_at: z.string(),
  poll_after_seconds: z.number().int().nullable().optional(),
  created_at: z.string(),
  completed_at: z.string().nullable().optional(),
});
export type AIVisRunView = z.infer<typeof AIVisRunViewSchema>;

export const AIVisTrackerStateSchema = z.object({
  configured: z.boolean(),
  tracker: AIVisTrackerSchema.nullable(),
  topics: z.array(z.string()),
  prompts: z.array(AIVisPromptViewSchema),
  brands: z.array(AIVisBrandViewSchema),
  engines: z.array(AIVisEngineSchema),
  capabilities: z.array(AIVisEngineCapabilitySchema),
  recent_runs: z.array(AIVisRunViewSchema),
  provider_configured: z.boolean(),
  next_step: z.string().optional(),
});
export type AIVisTrackerState = z.infer<typeof AIVisTrackerStateSchema>;

interface AIVisPromptPatchItem {
  id?: string;
  text: string;
  topic?: string;
  paused?: boolean;
}

export interface SaveAIVisTrackerInput {
  target_brand_name?: string | null;
  target_brand_domain?: string | null;
  brand_aliases?: string[];
  competitors?: AIVisTrackerCompetitor[];
  engines?: AIVisEngine[];
  country_code?: string;
  location_code?: number;
  language_code?: string;
  prompts?: AIVisPromptPatchItem[];
  archive_prompt_ids?: string[];
}

export const SaveAIVisTrackerResponseSchema = z.object({
  state: AIVisTrackerStateSchema,
  created: z.number().int(),
  updated: z.number().int(),
  restored: z.number().int().optional(),
  skipped: z.number().int(),
  archived: z.number().int().optional(),
});
export type SaveAIVisTrackerResponse = z.infer<typeof SaveAIVisTrackerResponseSchema>;

export interface GenerateAIVisPromptsInput {
  topic?: string;
  exclude_prompts?: string[];
  location_code: number;
  language_code: string;
  estimate_only?: boolean;
  max_cost_usd?: number;
}

const GenerateAIVisPromptsResponseSchema = z.object({
  topic: z.string(),
  prompts: z.array(z.string()),
  estimated_cost_usd: z.number().optional(),
  actual_cost_usd: z.number().optional(),
});
export type GenerateAIVisPromptsResponse = z.infer<typeof GenerateAIVisPromptsResponseSchema>;

interface AIVisScheduleTimeInput {
  hour: number;
  minute: number;
  weekday?: number;
  time_zone?: string;
}

export interface SetAIVisScheduleInput {
  enabled: boolean;
  schedule_interval?: AIVisScheduleInterval;
  schedule_time?: AIVisScheduleTimeInput;
}

const SetAIVisScheduleResponseSchema = z.object({
  state: AIVisTrackerStateSchema,
  baseline_run: AIVisRunViewSchema.nullable(),
});
export type SetAIVisScheduleResponse = z.infer<typeof SetAIVisScheduleResponseSchema>;

export const ImportAIVisPromptsResponseSchema = z.object({
  created: z.number().int(),
  restored: z.number().int(),
  skipped: z.number().int(),
  errors: z.array(AIVisCSVRowErrorSchema).optional(),
  state: AIVisTrackerStateSchema,
});
export type ImportAIVisPromptsResponse = z.infer<typeof ImportAIVisPromptsResponseSchema>;

interface AIVisTrackerPatchInput {
  engines?: AIVisEngine[];
  country_code?: string;
  location_code?: number;
  language_code?: string;
  schedule_interval?: AIVisScheduleInterval;
  prompts?: AIVisPromptPatchItem[];
  archive_prompt_ids?: string[];
}

export interface EstimateAIVisCostInput {
  schedule_interval?: AIVisScheduleInterval;
  patch?: AIVisTrackerPatchInput;
  prompt_ids?: string[];
}

const AIVisCostEstimateSchema = z.object({
  prompt_count: z.number().int(),
  engine_count: z.number().int(),
  observations: z.number().int(),
  scheduled_cost_usd: z.number(),
  run_now_cost_usd: z.number(),
  cost_credits: z.number().int(),
  run_now_cost_credits: z.number().int(),
  schedule_interval: AIVisScheduleIntervalSchema,
  checks_per_month: z.number().int(),
  monthly_cost_usd: z.number(),
  currency: z.string(),
  warnings: z.array(z.string()),
});
export type AIVisCostEstimate = z.infer<typeof AIVisCostEstimateSchema>;

export const EstimateAIVisCostResponseSchema = z.object({
  estimate: AIVisCostEstimateSchema,
});
export type EstimateAIVisCostResponse = z.infer<typeof EstimateAIVisCostResponseSchema>;

export interface RunAIVisCheckInput {
  max_cost_usd: number;
  prompt_ids?: string[];
}

export const RunAIVisCheckResponseSchema = z.object({
  run: AIVisRunViewSchema,
  job_id: z.string(),
});
export type RunAIVisCheckResponse = z.infer<typeof RunAIVisCheckResponseSchema>;

export const GetAIVisRunResponseSchema = z.object({
  run: AIVisRunViewSchema,
});
export type GetAIVisRunResponse = z.infer<typeof GetAIVisRunResponseSchema>;

const AIVisEvaluatorMetaSchema = z.object({
  evaluator_mode: z.string().optional(),
  provider_version: z.string().optional(),
  latency_ms: z.number().int().optional(),
  degraded: z.boolean().optional(),
});

const AIVisBrandSummarySchema = z.object({
  brand_name: z.string(),
  brand_domain: z.string(),
  is_target_brand: z.boolean(),
  answers: z.number().int(),
  mentions: z.number().int(),
  citations: z.number().int(),
  mention_rate: z.number().nullable(),
  citation_rate: z.number().nullable(),
  avg_position: z.number().nullable(),
  position_total: z.number().int(),
  position_count: z.number().int(),
});
export type AIVisBrandSummary = z.infer<typeof AIVisBrandSummarySchema>;

const AIVisCoverageViewSchema = z.object({
  expected: z.number().int(),
  answered: z.number().int(),
  no_answer: z.number().int(),
  failed: z.number().int(),
  pending: z.number().int(),
  coverage_rate: z.number(),
});

const AIVisBrandMatchViewSchema = z.object({
  brand_name: z.string(),
  brand_domain: z.string(),
  is_target_brand: z.boolean(),
  mentioned: z.boolean(),
  cited: z.boolean(),
  match_source: z.string(),
  first_mention_offset: z.number().int().nullable().optional(),
  spans: z.array(AIVisTextSpanSchema),
  sentiment: z.string().nullable().optional(),
  score: z.number().nullable().optional(),
});
export type AIVisBrandMatchView = z.infer<typeof AIVisBrandMatchViewSchema>;

const AIVisObservationRowSchema = z.object({
  id: z.string(),
  run_id: z.string(),
  prompt_id: z.string(),
  prompt_text: z.string(),
  topic: z.string(),
  prompt_archived_at: z.string().nullable().optional(),
  engine: AIVisEngineSchema,
  branded: z.boolean(),
  collection_status: z.string(),
  outcome_status: z.string().nullable(),
  status: z.string(),
  model_name: z.string().nullable().optional(),
  error_code: z.string().nullable().optional(),
  error_message: z.string().nullable().optional(),
  run_trigger: z.string(),
  run_status: z.string(),
  run_created_at: z.string(),
  collected_at: z.string().nullable().optional(),
  created_at: z.string(),
  target_mentioned: z.boolean(),
  target_cited: z.boolean(),
  competitor_mentions: z.number().int(),
  source_count: z.number().int(),
  matches: z.array(AIVisBrandMatchViewSchema),
});
export type AIVisObservationRow = z.infer<typeof AIVisObservationRowSchema>;

const AIVisAppliedResultsFiltersSchema = z.object({
  run_id: z.string().nullable().optional(),
  topic: z.string().optional(),
  engines: z.array(AIVisEngineSchema).optional(),
  prompt_id: z.string().nullable().optional(),
  include_history: z.boolean(),
  competitor_gap: z.boolean(),
  branded: z.string(),
  limit: z.number().int(),
  offset: z.number().int(),
});

export const AIVisResultsResponseSchema = z.object({
  run_id: z.string().nullable(),
  run: AIVisRunViewSchema.nullable(),
  rows: z.array(AIVisObservationRowSchema),
  total_count: z.number().int(),
  next_cursor: z.string().nullable(),
  summaries: z.array(AIVisBrandSummarySchema),
  coverage: AIVisCoverageViewSchema,
  applied_filters: AIVisAppliedResultsFiltersSchema,
  truncated: z.boolean(),
  meta: AIVisEvaluatorMetaSchema,
});
export type AIVisResultsResponse = z.infer<typeof AIVisResultsResponseSchema>;

const AIVisSourceViewSchema = z.object({
  id: z.string(),
  url: z.string(),
  domain: z.string(),
  title: z.string().nullable().optional(),
  rank: z.number().int(),
  source_origin: z.string(),
  ownership: z.string().optional(),
});

export const AIVisAnswerDetailResponseSchema = z.object({
  observation: AIVisObservationRowSchema,
  answer_text: z.string().nullable(),
  answer_markdown: z.string().nullable(),
  sources: z.array(AIVisSourceViewSchema),
  mentions: z.array(AIVisBrandMatchViewSchema),
  requested_location_code: z.number().int(),
  requested_language_code: z.string(),
  truncated: z.boolean(),
  meta: AIVisEvaluatorMetaSchema,
});
export type AIVisAnswerDetailResponse = z.infer<typeof AIVisAnswerDetailResponseSchema>;

const AIVisAggregatedSourceRowSchema = z.object({
  url: z.string().nullable().optional(),
  domain: z.string(),
  title: z.string().nullable().optional(),
  ownership: z.string(),
  citations: z.number().int(),
  answer_count: z.number().int(),
  prompt_count: z.number().int(),
  url_count: z.number().int(),
  engine_counts: z.record(z.string(), z.number().int()),
  avg_rank: z.number(),
  supporting_observation_ids: z.array(z.string()),
});

export const AIVisSourcesResponseSchema = z.object({
  run_id: z.string().nullable(),
  rows: z.array(AIVisAggregatedSourceRowSchema),
  total_count: z.number().int(),
  next_cursor: z.string().nullable(),
  coverage: AIVisCoverageViewSchema,
  group_by: AIVisSourceGroupBySchema,
  ownership: AIVisSourceOwnershipSchema.optional(),
  truncated: z.boolean(),
});
export type AIVisSourcesResponse = z.infer<typeof AIVisSourcesResponseSchema>;

const AIVisTrendPeriodSchema = z.object({
  runs: z.number().int(),
  expected: z.number().int(),
  answered: z.number().int(),
  no_answer: z.number().int(),
  failed: z.number().int(),
  cells: z.number().int(),
  matched_cells: z.number().int(),
  coverage: z.number(),
  from: z.string(),
  to: z.string(),
});

const AIVisTrendMetricSchema = z.object({
  current: z.number().nullable(),
  previous: z.number().nullable(),
  change: z.number().nullable(),
});
export type AIVisTrendMetric = z.infer<typeof AIVisTrendMetricSchema>;

const AIVisEngineTrendSchema = z.object({
  engine: AIVisEngineSchema,
  comparison: AIVisComparisonStatusSchema,
  current_coverage: z.number(),
  previous_coverage: z.number(),
  matched_cells: z.number().int(),
  mentions: AIVisTrendMetricSchema,
  citations: AIVisTrendMetricSchema,
});

const AIVisTrendRunPointSchema = z.object({
  run_id: z.string(),
  created_at: z.string(),
  status: z.string(),
  answered: z.number().int(),
  expected: z.number().int(),
  mention_rate: z.number().nullable(),
  citation_rate: z.number().nullable(),
});

export const AIVisTrendResponseSchema = z.object({
  days: z.number().int(),
  branded: z.string().optional(),
  comparison: AIVisComparisonStatusSchema,
  current: AIVisTrendPeriodSchema,
  previous: AIVisTrendPeriodSchema,
  mentions: AIVisTrendMetricSchema,
  citations: AIVisTrendMetricSchema,
  engines: z.array(AIVisEngineTrendSchema),
  runs: z.array(AIVisTrendRunPointSchema),
  meta: AIVisEvaluatorMetaSchema,
});
export type AIVisTrendResponse = z.infer<typeof AIVisTrendResponseSchema>;

interface AIVisBrandSpecInput {
  name: string;
  domain: string;
  aliases?: string[];
  is_target?: boolean;
}

export interface ReEvaluateAIVisRunInput {
  brand_specs?: AIVisBrandSpecInput[];
}

const ReEvaluateAIVisRunResponseSchema = z.object({
  run: AIVisRunViewSchema,
  evaluated_observations: z.number().int(),
  summaries: z.array(AIVisBrandSummarySchema).optional(),
  meta: AIVisEvaluatorMetaSchema,
});
export type ReEvaluateAIVisRunResponse = z.infer<typeof ReEvaluateAIVisRunResponseSchema>;

export interface CreateAIVisExportInput {
  run_id?: string;
  topic?: string;
  engines?: AIVisEngine[];
  prompt_id?: string;
  competitor_gap?: boolean;
  branded?: AIVisBrandedFilter;
  format: 'json' | 'csv';
}

export const AIVisExportMetadataSchema = z.object({
  export_id: z.string(),
  project_id: z.string().optional(),
  run_id: z.string().optional(),
  download_url: z.string(),
  expires_at: z.string(),
  format: z.enum(['json', 'csv']),
  row_count: z.number().int().optional(),
});
export type AIVisExportMetadata = z.infer<typeof AIVisExportMetadataSchema>;

const AIVisProgressEventSchema = z.object({
  project_id: z.string(),
  run_id: z.string(),
  job_id: z.string(),
  phase: z.string(),
  status: AIVisRunStatusSchema,
  expected: z.number().int(),
  answered: z.number().int(),
  no_answer: z.number().int(),
  failed: z.number().int(),
  pending: z.number().int(),
  engine_counts: z.record(z.string(), AIVisEngineRunCountsSchema),
  late_read_round: z.number().int(),
  late_read_deadline_at: z.string(),
  evaluator_degraded: z.boolean(),
  updated_at: z.string(),
});
export type AIVisProgressEvent = z.infer<typeof AIVisProgressEventSchema>;

export interface AIVisResultsQueryParams {
  run_id?: string;
  topic?: string;
  engines?: AIVisEngine[];
  prompt_id?: string;
  include_history?: boolean;
  competitor_gap?: boolean;
  branded?: AIVisBrandedFilter;
  cursor?: string;
  limit?: number;
}

export interface AIVisSourcesQueryParams extends AIVisResultsQueryParams {
  group_by?: AIVisSourceGroupBy;
  ownership?: AIVisSourceOwnership;
}

function aiVisBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/ai-visibility`;
}

function buildAIVisFilterSearch(filter?: AIVisResultsQueryParams): URLSearchParams {
  const params = new URLSearchParams();
  if (!filter) {
    return params;
  }
  if (filter.run_id) {
    params.set('run_id', filter.run_id);
  }
  if (filter.topic) {
    params.set('topic', filter.topic);
  }
  if (filter.engines && filter.engines.length > 0) {
    params.set('engines', filter.engines.join(','));
  }
  if (filter.prompt_id) {
    params.set('prompt_id', filter.prompt_id);
  }
  if (filter.include_history) {
    params.set('include_history', 'true');
  }
  if (filter.competitor_gap) {
    params.set('competitor_gap', 'true');
  }
  if (filter.branded) {
    params.set('branded', filter.branded);
  }
  if (filter.cursor) {
    params.set('cursor', filter.cursor);
  }
  if (filter.limit !== undefined) {
    params.set('limit', String(filter.limit));
  }
  return params;
}

export async function fetchAIVisTracker(projectId: string): Promise<AIVisTrackerState> {
  return apiFetch(`${aiVisBase(projectId)}/tracker`, AIVisTrackerStateSchema);
}

export async function saveAIVisTracker(
  projectId: string,
  input: SaveAIVisTrackerInput,
): Promise<SaveAIVisTrackerResponse> {
  return apiFetch(`${aiVisBase(projectId)}/tracker`, SaveAIVisTrackerResponseSchema, {
    method: 'PUT',
    body: input,
  });
}

export async function generateAIVisPrompts(
  projectId: string,
  input: GenerateAIVisPromptsInput,
): Promise<GenerateAIVisPromptsResponse> {
  return apiFetch(`${aiVisBase(projectId)}/prompts/generate`, GenerateAIVisPromptsResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function setAIVisSchedule(
  projectId: string,
  input: SetAIVisScheduleInput,
): Promise<SetAIVisScheduleResponse> {
  return apiFetch(`${aiVisBase(projectId)}/schedule`, SetAIVisScheduleResponseSchema, {
    method: 'PATCH',
    body: input,
  });
}

export async function importAIVisPrompts(
  projectId: string,
  csv: string,
): Promise<ImportAIVisPromptsResponse> {
  return apiFetch(`${aiVisBase(projectId)}/prompts/import`, ImportAIVisPromptsResponseSchema, {
    method: 'POST',
    body: { csv },
  });
}

export async function exportAIVisPromptsCSV(
  projectId: string,
  includeArchived = false,
): Promise<string> {
  const base = `${aiVisBase(projectId)}/prompts/export`;
  const url = includeArchived ? `${base}?include_archived=true` : base;
  const result = await apiFetchText(url);
  return result.content;
}

export async function estimateAIVisCost(
  projectId: string,
  input: EstimateAIVisCostInput = {},
): Promise<EstimateAIVisCostResponse> {
  return apiFetch(`${aiVisBase(projectId)}/estimate`, EstimateAIVisCostResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function startAIVisRun(
  projectId: string,
  input: RunAIVisCheckInput,
): Promise<RunAIVisCheckResponse> {
  return apiFetch(`${aiVisBase(projectId)}/runs`, RunAIVisCheckResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function reEvaluateAIVisRun(
  projectId: string,
  runId: string,
  input: ReEvaluateAIVisRunInput = {},
): Promise<ReEvaluateAIVisRunResponse> {
  return apiFetch(
    `${aiVisBase(projectId)}/runs/${encodeURIComponent(runId)}/re-evaluate`,
    ReEvaluateAIVisRunResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

export async function fetchAIVisResults(
  projectId: string,
  filter?: AIVisResultsQueryParams,
): Promise<AIVisResultsResponse> {
  const params = buildAIVisFilterSearch(filter);
  const qs = params.toString();
  const base = `${aiVisBase(projectId)}/results`;
  return apiFetch(qs ? `${base}?${qs}` : base, AIVisResultsResponseSchema);
}

export async function fetchAIVisObservation(
  projectId: string,
  observationId: string,
  full = false,
): Promise<AIVisAnswerDetailResponse> {
  const base = `${aiVisBase(projectId)}/observations/${encodeURIComponent(observationId)}`;
  const url = full ? `${base}?full=true` : base;
  return apiFetch(url, AIVisAnswerDetailResponseSchema);
}

export async function fetchAIVisSources(
  projectId: string,
  filter?: AIVisSourcesQueryParams,
): Promise<AIVisSourcesResponse> {
  const params = buildAIVisFilterSearch(filter);
  if (filter?.group_by) {
    params.set('group_by', filter.group_by);
  }
  if (filter?.ownership) {
    params.set('ownership', filter.ownership);
  }
  const qs = params.toString();
  const base = `${aiVisBase(projectId)}/sources`;
  return apiFetch(qs ? `${base}?${qs}` : base, AIVisSourcesResponseSchema);
}

export async function fetchAIVisTrend(
  projectId: string,
  options?: { days?: 7 | 28 | 90; branded?: AIVisBrandedFilter },
): Promise<AIVisTrendResponse> {
  const params = new URLSearchParams();
  if (options?.days !== undefined) {
    params.set('days', String(options.days));
  }
  if (options?.branded) {
    params.set('branded', options.branded);
  }
  const qs = params.toString();
  const base = `${aiVisBase(projectId)}/trend`;
  return apiFetch(qs ? `${base}?${qs}` : base, AIVisTrendResponseSchema);
}

export async function createAIVisExport(
  projectId: string,
  input: CreateAIVisExportInput,
): Promise<AIVisExportMetadata> {
  return apiFetch(`${aiVisBase(projectId)}/export`, AIVisExportMetadataSchema, {
    method: 'POST',
    body: input,
  });
}

export async function downloadAIVisExport(
  projectId: string,
  exportId: string,
): Promise<{ content: string; contentType: string; fileName: string | null }> {
  return apiFetchText(`${aiVisBase(projectId)}/exports/${encodeURIComponent(exportId)}`);
}

// ---------------------------------------------------------------------------
// Organic Rank Tracking Schemas & API Helpers (Wave 30 Spec 4.1, 4.2)
// ---------------------------------------------------------------------------

const RankDevicesSchema = z.enum(['both', 'desktop', 'mobile']);
export type RankDevices = z.infer<typeof RankDevicesSchema>;

const RankDeviceSchema = z.enum(['desktop', 'mobile']);
export type RankDevice = z.infer<typeof RankDeviceSchema>;

const RankScheduleIntervalSchema = z.enum(['manual', 'daily', 'weekly', 'monthly']);
export type RankScheduleInterval = z.infer<typeof RankScheduleIntervalSchema>;

const RankComparePeriodSchema = z.enum(['1d', '7d', '30d', '90d']);
export type RankComparePeriod = z.infer<typeof RankComparePeriodSchema>;

export const RankRunStateSchema = z.enum([
  'pending',
  'running',
  'completed',
  'partial',
  'failed',
  'cancelled',
]);

const RankConfigSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  domain: z.string(),
  country_code: z.string(),
  location_code: z.number().int(),
  language_code: z.string(),
  location_name: z.string().nullable(),
  devices: RankDevicesSchema,
  serp_depth: z.number().int(),
  schedule_interval: RankScheduleIntervalSchema,
  schedule_id: z.string().nullable(),
  schedule_timezone: z.string(),
  cron_expr: z.string().nullable(),
  is_active: z.boolean(),
  last_successful_run_at: z.string().nullable(),
  next_check_at: z.string().nullable(),
  last_skip_reason: z.string().nullable(),
  created_at: z.string(),
  updated_at: z.string(),
});
export type RankConfig = z.infer<typeof RankConfigSchema>;

const RankConfigSummarySchema = RankConfigSchema.extend({
  keyword_count: z.number().int(),
});
export type RankConfigSummary = z.infer<typeof RankConfigSummarySchema>;

const RankRunStatusSchema = z.object({
  id: z.string(),
  job_id: z.string().nullable(),
  trigger: z.string(),
  status: RankRunStateSchema,
  keywords_total: z.number().int(),
  keywords_checked: z.number().int(),
  keyword_count: z.number().int(),
  estimated_cost_usd: z.number(),
  actual_cost_usd: z.number(),
  error_message: z.string().nullable(),
  started_at: z.string(),
  completed_at: z.string().nullable(),
  last_successful_run_at: z.string().nullable(),
  last_run_completed_at: z.string().nullable(),
  last_run_incomplete: z.boolean(),
  is_delayed: z.boolean(),
  maybe_stale: z.boolean(),
  stale_reason: z.string().nullable(),
});
export type RankRunStatus = z.infer<typeof RankRunStatusSchema>;

const RankResultRowSchema = z.object({
  keyword_id: z.string(),
  keyword: z.string(),
  match_case: z.boolean(),
  device: RankDeviceSchema,
  position: z.number().int().nullable(),
  previous_position: z.number().int().nullable(),
  delta: z.number().int().nullable(),
  url: z.string().nullable(),
  serp_features: z.array(z.string()),
  checked_at: z.string().nullable(),
  pinned_at: z.string().nullable(),
  search_volume: z.number().int().nullable(),
  keyword_difficulty: z.number().int().nullable(),
  cpc: z.number().nullable(),
  google_serp_url: z.string(),
});
export type RankResultRow = z.infer<typeof RankResultRowSchema>;

export const RankLatestResultsSchema = z.object({
  config: RankConfigSchema,
  compare_period: RankComparePeriodSchema,
  run: RankRunStatusSchema.nullable(),
  rows: z.array(RankResultRowSchema),
});
export type RankLatestResults = z.infer<typeof RankLatestResultsSchema>;

export const RankCostEstimateSchema = z.object({
  estimated_cost_usd: z.number(),
  estimated_cost_credits: z.number().int(),
  keyword_count: z.number().int(),
  devices_count: z.number().int(),
  total_tasks: z.number().int(),
  max_reads: z.number().int(),
  monthly_projection_usd: z.number().optional(),
});
export type RankCostEstimate = z.infer<typeof RankCostEstimateSchema>;

const RankTrendPointSchema = z.object({
  run_id: z.string(),
  checked_at: z.string(),
  keywords_total: z.number().int(),
  top3: z.number().int(),
  top4to10: z.number().int(),
  top11to20: z.number().int(),
  not_ranking: z.number().int(),
  not_checked: z.number().int(),
});
export type RankTrendPoint = z.infer<typeof RankTrendPointSchema>;

export const RankTrendSchema = z.object({
  points: z.array(RankTrendPointSchema),
});
export type RankTrend = z.infer<typeof RankTrendSchema>;

export const RankMatrixSchema = z.object({
  device: RankDeviceSchema,
  runs: z.array(z.object({ run_id: z.string(), checked_at: z.string() })),
  keywords: z.array(
    z.object({ keyword_id: z.string(), keyword: z.string(), removed: z.boolean() }),
  ),
  cells: z.array(
    z.object({
      run_id: z.string(),
      checked_at: z.string(),
      keyword_id: z.string(),
      position: z.number().int().nullable(),
      checked: z.boolean(),
    }),
  ),
});
export type RankMatrix = z.infer<typeof RankMatrixSchema>;

export const RankKeywordHistorySchema = z.object({
  keyword_id: z.string(),
  points: z.array(
    z.object({
      device: RankDeviceSchema,
      checked_at: z.string(),
      position: z.number().int().nullable(),
      url: z.string().nullable(),
    }),
  ),
});
export type RankKeywordHistory = z.infer<typeof RankKeywordHistorySchema>;

/**
 * The rank.progress phases the backend publishes (Spec 4.2, D21): r2_plan,
 * r2_post, r2_poll and drop_misses publish r2_retry, finalize publishes the
 * terminal run status, and cancelled is additive.
 */
const RankProgressPhaseSchema = z.enum([
  'prepare',
  'r1_post',
  'r1_poll',
  'r2_retry',
  'goto_unwrap',
  'completed',
  'partial',
  'failed',
  'cancelled',
]);

export const RANK_TERMINAL_PHASES: readonly string[] = ['completed', 'partial', 'failed', 'cancelled'];

const RankProgressEventSchema = z.object({
  project_id: z.string(),
  config_id: z.string(),
  run_id: z.string(),
  job_id: z.string(),
  // A phase outside the D21 set still parses, so a newer backend never breaks the stream.
  phase: z.union([RankProgressPhaseSchema, z.string().min(1)]),
  keywords_checked: z.number().int(),
  keywords_total: z.number().int(),
  pending_tasks: z.number().int(),
  stragglers_carried: z.number().int(),
  poll_round: z.number().int(),
  next_poll_at: z.string().nullable(),
});
export type RankProgressEvent = z.infer<typeof RankProgressEventSchema>;

export const RankConfigsResponseSchema = z.object({
  configs: z.array(RankConfigSummarySchema),
});
export type RankConfigsResponse = z.infer<typeof RankConfigsResponseSchema>;

export const RankConfigResponseSchema = z.object({
  config: RankConfigSchema,
});
export type RankConfigResponse = z.infer<typeof RankConfigResponseSchema>;

const RankDeleteConfigResponseSchema = z.object({
  archived: z.boolean(),
  deleted: z.boolean(),
  id: z.string(),
});
export type RankDeleteConfigResponse = z.infer<typeof RankDeleteConfigResponseSchema>;

export const RankAddKeywordsResponseSchema = z.object({
  added: z.number().int(),
  added_ids: z.array(z.string()),
  over_limit: z.object({ limit: z.number().int(), not_added: z.number().int() }).optional(),
});
export type RankAddKeywordsResponse = z.infer<typeof RankAddKeywordsResponseSchema>;

export const RankRemoveKeywordsResponseSchema = z.object({
  removed: z.number().int(),
  removed_ids: z.array(z.string()),
});
export type RankRemoveKeywordsResponse = z.infer<typeof RankRemoveKeywordsResponseSchema>;

export const RankPinKeywordsResponseSchema = z.object({
  updated: z.number().int(),
});
export type RankPinKeywordsResponse = z.infer<typeof RankPinKeywordsResponseSchema>;

const RankRefreshMetricsResponseSchema = z.object({
  updated: z.number().int(),
  missing: z.number().int(),
  degraded: z.boolean(),
});
export type RankRefreshMetricsResponse = z.infer<typeof RankRefreshMetricsResponseSchema>;

export const RankTriggerRunResponseSchema = z.object({
  ok: z.literal(true),
  run_id: z.string(),
  job_id: z.string(),
  estimated_cost_usd: z.number(),
});
export type RankTriggerRunResponse = z.infer<typeof RankTriggerRunResponseSchema>;

interface RankScheduleTimeInput {
  weekday?: number;
  hour: number;
  minute: number;
  timezone: string;
}

export interface CreateRankConfigInput {
  domain: string;
  country_code?: string;
  location_code?: number;
  language_code?: string;
  location_name?: string;
  devices?: RankDevices;
  serp_depth?: number;
  schedule_interval?: RankScheduleInterval;
  schedule_time?: RankScheduleTimeInput;
}

export type UpdateRankConfigInput = Partial<CreateRankConfigInput> & { is_active?: boolean };

export interface AddRankKeywordsInput {
  keywords: string[];
  match_case?: boolean;
}

export interface RankKeywordSubsetInput {
  keyword_ids?: string[];
  max_cost_usd?: number;
}

export interface EstimateRankCheckInput {
  additional_keywords?: string[];
  keyword_ids?: string[];
}

/**
 * TanStack Query keys for rank tracking. Every key carries each identity that
 * changes its payload; everything config-scoped sits under config(), so one
 * invalidation of ['rank', projectId, configId] refreshes the whole workbench.
 * The estimate and live-progress keys sit outside that prefix on purpose: an
 * SSE refresh must not re-post an estimate or wipe the live pill.
 */
export const rankQueryKeys = {
  all: (projectId: string) => ['rank', projectId] as const,
  configs: (projectId: string) => ['rank', projectId, 'configs'] as const,
  config: (projectId: string, configId: string) => ['rank', projectId, configId] as const,
  keywords: (projectId: string, configId: string) =>
    ['rank', projectId, configId, 'keywords'] as const,
  resultsAll: (projectId: string, configId: string) =>
    ['rank', projectId, configId, 'results'] as const,
  results: (projectId: string, configId: string, compare: RankComparePeriod) =>
    ['rank', projectId, configId, 'results', compare] as const,
  runsAll: (projectId: string, configId: string) => ['rank', projectId, configId, 'runs'] as const,
  trend: (projectId: string, configId: string, device: RankDevice, sinceDays: number) =>
    ['rank', projectId, configId, 'trend', device, sinceDays] as const,
  matrix: (projectId: string, configId: string, device: RankDevice, runLimit: number) =>
    ['rank', projectId, configId, 'matrix', device, runLimit] as const,
  history: (projectId: string, configId: string, keywordId: string, sinceDays: number) =>
    ['rank', projectId, configId, 'history', keywordId, sinceDays] as const,
  estimate: (projectId: string, configId: string) =>
    ['rank', projectId, 'estimate', configId] as const,
  liveProgress: (projectId: string, configId: string) =>
    ['rank', projectId, 'live-progress', configId] as const,
};

function rankBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/rank`;
}

function rankConfigBase(projectId: string, configId: string): string {
  return `${rankBase(projectId)}/configs/${encodeURIComponent(configId)}`;
}

export async function fetchRankConfigs(projectId: string): Promise<RankConfigsResponse> {
  return apiFetch(`${rankBase(projectId)}/configs`, RankConfigsResponseSchema);
}

export async function createRankConfig(
  projectId: string,
  input: CreateRankConfigInput,
): Promise<RankConfigResponse> {
  return apiFetch(`${rankBase(projectId)}/configs`, RankConfigResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function updateRankConfig(
  projectId: string,
  configId: string,
  input: UpdateRankConfigInput,
): Promise<RankConfigResponse> {
  return apiFetch(rankConfigBase(projectId, configId), RankConfigResponseSchema, {
    method: 'PATCH',
    body: input,
  });
}

export async function deleteRankConfig(
  projectId: string,
  configId: string,
  options: { permanent?: boolean } = {},
): Promise<RankDeleteConfigResponse> {
  const search = options.permanent ? '?permanent=true' : '';
  return apiFetch(`${rankConfigBase(projectId, configId)}${search}`, RankDeleteConfigResponseSchema, {
    method: 'DELETE',
  });
}

export async function addRankKeywords(
  projectId: string,
  configId: string,
  input: AddRankKeywordsInput,
): Promise<RankAddKeywordsResponse> {
  return apiFetch(`${rankConfigBase(projectId, configId)}/keywords`, RankAddKeywordsResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function removeRankKeywords(
  projectId: string,
  configId: string,
  keywordIds: string[],
): Promise<RankRemoveKeywordsResponse> {
  return apiFetch(
    `${rankConfigBase(projectId, configId)}/keywords`,
    RankRemoveKeywordsResponseSchema,
    { method: 'DELETE', body: { keyword_ids: keywordIds } },
  );
}

export async function pinRankKeywords(
  projectId: string,
  configId: string,
  keywordIds: string[],
  pinned: boolean,
): Promise<RankPinKeywordsResponse> {
  return apiFetch(
    `${rankConfigBase(projectId, configId)}/keywords/pin`,
    RankPinKeywordsResponseSchema,
    { method: 'PATCH', body: { keyword_ids: keywordIds, pinned } },
  );
}

export async function refreshRankMetrics(
  projectId: string,
  configId: string,
  input: RankKeywordSubsetInput = {},
): Promise<RankRefreshMetricsResponse> {
  return apiFetch(
    `${rankConfigBase(projectId, configId)}/refresh-metrics`,
    RankRefreshMetricsResponseSchema,
    { method: 'POST', body: input },
  );
}

export async function estimateRankCheck(
  projectId: string,
  configId: string,
  input: EstimateRankCheckInput = {},
): Promise<RankCostEstimate> {
  return apiFetch(`${rankConfigBase(projectId, configId)}/estimate`, RankCostEstimateSchema, {
    method: 'POST',
    body: input,
  });
}

export async function triggerRankRun(
  projectId: string,
  configId: string,
  input: RankKeywordSubsetInput = {},
): Promise<RankTriggerRunResponse> {
  return apiFetch(`${rankConfigBase(projectId, configId)}/runs`, RankTriggerRunResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function fetchRankResults(
  projectId: string,
  configId: string,
  compare: RankComparePeriod,
): Promise<RankLatestResults> {
  const params = new URLSearchParams({ compare });
  return apiFetch(
    `${rankConfigBase(projectId, configId)}/results?${params.toString()}`,
    RankLatestResultsSchema,
  );
}

export async function fetchRankTrend(
  projectId: string,
  configId: string,
  device: RankDevice,
  sinceDays: number,
): Promise<RankTrend> {
  const params = new URLSearchParams({ device, since_days: String(sinceDays) });
  return apiFetch(`${rankConfigBase(projectId, configId)}/trend?${params.toString()}`, RankTrendSchema);
}

export async function fetchRankMatrix(
  projectId: string,
  configId: string,
  device: RankDevice,
  runLimit: number,
): Promise<RankMatrix> {
  const params = new URLSearchParams({ device, run_limit: String(runLimit) });
  return apiFetch(
    `${rankConfigBase(projectId, configId)}/matrix?${params.toString()}`,
    RankMatrixSchema,
  );
}

export async function fetchRankKeywordHistory(
  projectId: string,
  configId: string,
  keywordId: string,
  sinceDays: number,
): Promise<RankKeywordHistory> {
  const params = new URLSearchParams({ since_days: String(sinceDays) });
  return apiFetch(
    `${rankConfigBase(projectId, configId)}/keywords/${encodeURIComponent(keywordId)}/history?${params.toString()}`,
    RankKeywordHistorySchema,
  );
}

// ---------------------------------------------------------------------------
// Backlinks Intelligence Schemas & API Helpers (Spec §5.1)
// ---------------------------------------------------------------------------

const BacklinksScopeSchema = z.enum(['subdomains', 'domain', 'subfolder', 'exact_url']);
export type BacklinksScope = z.infer<typeof BacklinksScopeSchema>;

const BacklinksModeSchema = z.enum(['one_per_domain', 'as_is']);
export type BacklinksMode = z.infer<typeof BacklinksModeSchema>;

const BacklinksStatusSchema = z.enum(['live', 'lost', 'all']);
export type BacklinksStatus = z.infer<typeof BacklinksStatusSchema>;

const BacklinksSortOrderSchema = z.enum(['asc', 'desc']);
export type BacklinksSortOrder = z.infer<typeof BacklinksSortOrderSchema>;

const BacklinksListSortFieldSchema = z.enum([
  'rank',
  'domain_rank',
  'spam_score',
  'first_seen',
]);
export type BacklinksListSortField = z.infer<typeof BacklinksListSortFieldSchema>;

const ReferringDomainsSortFieldSchema = z.enum([
  'domain',
  'backlinks',
  'referring_pages',
  'rank',
  'spam_score',
  'first_seen',
  'broken_backlinks',
]);
export type ReferringDomainsSortField = z.infer<typeof ReferringDomainsSortFieldSchema>;

const TopPagesSortFieldSchema = z.enum([
  'backlinks',
  'referring_domains',
  'rank',
  'broken_backlinks',
]);
export type TopPagesSortField = z.infer<typeof TopPagesSortFieldSchema>;

const CostEstimateReportSchema = z.object({
  operation: z.string(),
  provider: z.string(),
  endpoint: z.string(),
  estimated_usd: z.number(),
  single_call_limit_usd: z.number(),
  daily_limit_usd: z.number(),
  today_spend_usd: z.number(),
  remaining_daily_usd: z.number(),
  would_exceed_single_call: z.boolean(),
  would_exceed_daily: z.boolean(),
});
export type CostEstimateReport = z.infer<typeof CostEstimateReportSchema>;

export const BacklinksEstimateResponseSchema = z.object({
  estimate_only: z.literal(true),
  estimate: CostEstimateReportSchema,
});
export type BacklinksEstimateResponse = z.infer<typeof BacklinksEstimateResponseSchema>;

const BacklinksSummaryMetricsSchema = z.object({
  rank: z.number().int().nullable(),
  backlinks: z.number().int().nullable(),
  referring_domains: z.number().int().nullable(),
  referring_main_domains: z.number().int().nullable(),
  referring_pages: z.number().int().nullable(),
  referring_ips: z.number().int().nullable(),
  referring_subnets: z.number().int().nullable(),
  broken_backlinks: z.number().int().nullable(),
  broken_pages: z.number().int().nullable(),
  spam_score: z.number().int().nullable(),
  first_seen: z.string().nullable(),
  new_backlinks: z.number().int().nullable(),
  lost_backlinks: z.number().int().nullable(),
  new_referring_domains: z.number().int().nullable(),
  lost_referring_domains: z.number().int().nullable(),
  referring_links_types: z.record(z.string(), z.number().int()).nullable().optional(),
  referring_links_attributes: z.record(z.string(), z.number().int()).nullable().optional(),
  referring_links_tld: z.record(z.string(), z.number().int()).nullable().optional(),
});

const BacklinksTrendPointSchema = z.object({
  date: z.string(),
  backlinks: z.number().int().nullable(),
  referring_domains: z.number().int().nullable(),
  rank: z.number().int().nullable(),
});
export type BacklinksTrendPoint = z.infer<typeof BacklinksTrendPointSchema>;

const BacklinksNewLostPointSchema = z.object({
  date: z.string(),
  new_backlinks: z.number().int().nullable(),
  lost_backlinks: z.number().int().nullable(),
  new_referring_domains: z.number().int().nullable(),
  lost_referring_domains: z.number().int().nullable(),
});
export type BacklinksNewLostPoint = z.infer<typeof BacklinksNewLostPointSchema>;

const BacklinksOverviewResultSchema = z.object({
  target: z.string(),
  display_target: z.string(),
  scope: BacklinksScopeSchema,
  include_subdomains: z.boolean(),
  path: z.string(),
  has_data: z.boolean(),
  summary: BacklinksSummaryMetricsSchema,
  trends: z.array(BacklinksTrendPointSchema),
  new_lost_trends: z.array(BacklinksNewLostPointSchema),
  snapshot_id: z.string().nullable().optional(),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});

export const BacklinksSummaryResponseSchema = z.object({
  overview: BacklinksOverviewResultSchema,
  snapshot_id: z.string().nullable().optional(),
  cache_hit: z.boolean(),
});
export type BacklinksSummaryResponse = z.infer<typeof BacklinksSummaryResponseSchema>;

const BacklinkRowSchema = z.object({
  type: z.string().optional(),
  domain_from: z.string(),
  url_from: z.string(),
  url_to: z.string(),
  domain_from_rank: z.number().int().nullable(),
  page_from_rank: z.number().int().nullable(),
  rank: z.number().int().nullable(),
  spam_score: z.number().int().nullable(),
  dofollow: z.boolean(),
  anchor: z.string(),
  page_from_title: z.string().optional(),
  first_seen: z.string().nullable(),
  last_seen: z.string().nullable(),
  lost_date: z.string().nullable(),
  is_new: z.boolean(),
  is_lost: z.boolean(),
  is_broken: z.boolean(),
  rel_attributes: z.array(z.string()),
  links_count: z.number().int().nullable().optional(),
});
export type BacklinkRow = z.infer<typeof BacklinkRowSchema>;

export const BacklinksListResponseSchema = z.object({
  target: z.string(),
  display_target: z.string(),
  scope: BacklinksScopeSchema,
  mode: BacklinksModeSchema,
  status: BacklinksStatusSchema,
  hide_spam: z.boolean(),
  rows: z.array(BacklinkRowSchema),
  total_count: z.number().int().nullable(),
  has_more: z.boolean(),
  page: z.number().int(),
  page_size: z.number().int(),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type BacklinksListResponse = z.infer<typeof BacklinksListResponseSchema>;

const ReferringDomainRowSchema = z.object({
  domain: z.string(),
  rank: z.number().int().nullable(),
  backlinks: z.number().int().nullable(),
  referring_pages: z.number().int().nullable(),
  referring_ips: z.number().int().nullable().optional(),
  referring_subnets: z.number().int().nullable().optional(),
  spam_score: z.number().int().nullable(),
  broken_backlinks: z.number().int().nullable(),
  broken_pages: z.number().int().nullable().optional(),
  first_seen: z.string().nullable(),
  lost_date: z.string().nullable().optional(),
});

export const ReferringDomainsResponseSchema = z.object({
  target: z.string(),
  display_target: z.string(),
  scope: BacklinksScopeSchema,
  hide_spam: z.boolean(),
  rows: z.array(ReferringDomainRowSchema),
  total_count: z.number().int().nullable(),
  has_more: z.boolean(),
  page: z.number().int(),
  page_size: z.number().int(),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type ReferringDomainsResponse = z.infer<typeof ReferringDomainsResponseSchema>;

const TopPageRowSchema = z.object({
  url: z.string(),
  rank: z.number().int().nullable(),
  backlinks: z.number().int().nullable(),
  referring_domains: z.number().int().nullable(),
  referring_main_domains: z.number().int().nullable().optional(),
  referring_pages: z.number().int().nullable().optional(),
  broken_backlinks: z.number().int().nullable(),
  spam_score: z.number().int().nullable().optional(),
  first_seen: z.string().nullable().optional(),
});

export const TopPagesResponseSchema = z.object({
  target: z.string(),
  display_target: z.string(),
  scope: BacklinksScopeSchema,
  rows: z.array(TopPageRowSchema),
  total_count: z.number().int().nullable(),
  has_more: z.boolean(),
  page: z.number().int(),
  page_size: z.number().int(),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type TopPagesResponse = z.infer<typeof TopPagesResponseSchema>;

const BacklinksHistoryRowSchema = z.object({
  date: z.string(),
  rank: z.number().int().nullable(),
  backlinks: z.number().int().nullable(),
  referring_domains: z.number().int().nullable(),
  referring_main_domains: z.number().int().nullable().optional(),
  referring_pages: z.number().int().nullable().optional(),
  broken_backlinks: z.number().int().nullable().optional(),
  spam_score: z.number().int().nullable().optional(),
  new_backlinks: z.number().int().nullable(),
  lost_backlinks: z.number().int().nullable(),
  new_referring_domains: z.number().int().nullable(),
  lost_referring_domains: z.number().int().nullable(),
});

export const BacklinksHistoryResponseSchema = z.object({
  target: z.string(),
  scope: BacklinksScopeSchema,
  date_from: z.string(),
  date_to: z.string(),
  rows: z.array(BacklinksHistoryRowSchema),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type BacklinksHistoryResponse = z.infer<typeof BacklinksHistoryResponseSchema>;

const BacklinkSnapshotSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  domain: z.string(),
  rank: z.number().int().nullable(),
  backlinks: z.number().int().nullable(),
  referring_domains: z.number().int().nullable(),
  broken_backlinks: z.number().int().nullable(),
  new_backlinks: z.number().int().nullable(),
  lost_backlinks: z.number().int().nullable(),
  new_referring_domains: z.number().int().nullable(),
  lost_referring_domains: z.number().int().nullable(),
  captured_at: z.string(),
});
export type BacklinkSnapshot = z.infer<typeof BacklinkSnapshotSchema>;

export const BacklinkSnapshotsResponseSchema = z.object({
  snapshots: z.array(BacklinkSnapshotSchema),
});
export type BacklinkSnapshotsResponse = z.infer<typeof BacklinkSnapshotsResponseSchema>;

export const CaptureSnapshotResponseSchema = z.object({
  snapshot: BacklinkSnapshotSchema,
});
export type CaptureSnapshotResponse = z.infer<typeof CaptureSnapshotResponseSchema>;

export interface BacklinksListFilter {
  include?: string;
  exclude?: string;
  min_domain_rank?: number;
  max_domain_rank?: number;
  min_link_authority?: number;
  max_link_authority?: number;
  min_spam_score?: number;
  max_spam_score?: number;
  link_type?: 'dofollow' | 'nofollow';
  hide_lost?: boolean;
  hide_broken?: boolean;
  domain_from?: string;
}

export interface ReferringDomainsFilter {
  include?: string;
  exclude?: string;
  min_backlinks?: number;
  max_backlinks?: number;
  min_rank?: number;
  max_rank?: number;
  min_spam_score?: number;
  max_spam_score?: number;
}

export interface TopPagesFilter {
  include?: string;
  exclude?: string;
  min_backlinks?: number;
  max_backlinks?: number;
  min_referring_domains?: number;
  max_referring_domains?: number;
  min_rank?: number;
  max_rank?: number;
}

export interface BacklinksSummaryRequest {
  target: string;
  scope?: BacklinksScope;
  save_snapshot?: boolean;
  max_cost_usd?: number;
}

export interface BacklinksEstimateRequest {
  target: string;
  scope?: BacklinksScope;
  max_cost_usd?: number;
}

export interface BacklinksListRequest {
  target: string;
  scope?: BacklinksScope;
  page?: number;
  page_size?: 50 | 100 | 200;
  sort_field?: BacklinksListSortField;
  sort_order?: BacklinksSortOrder;
  mode?: BacklinksMode;
  status?: BacklinksStatus;
  hide_spam?: boolean;
  filters?: BacklinksListFilter;
  max_cost_usd?: number;
}

export interface ReferringDomainsRequest {
  target: string;
  scope?: BacklinksScope;
  page?: number;
  page_size?: 50 | 100 | 200;
  sort_field?: ReferringDomainsSortField;
  sort_order?: BacklinksSortOrder;
  hide_spam?: boolean;
  filters?: ReferringDomainsFilter;
  max_cost_usd?: number;
}

export interface TopPagesRequest {
  target: string;
  scope?: BacklinksScope;
  page?: number;
  page_size?: 50 | 100 | 200;
  sort_field?: TopPagesSortField;
  sort_order?: BacklinksSortOrder;
  filters?: TopPagesFilter;
  max_cost_usd?: number;
}

export interface BacklinksHistoryRequest {
  target: string;
  scope?: BacklinksScope;
  date_from?: string;
  date_to?: string;
  max_cost_usd?: number;
}

export interface CaptureSnapshotRequest {
  target: string;
  scope?: BacklinksScope;
  max_cost_usd?: number;
}

function backlinksBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/backlinks`;
}

export async function fetchBacklinksSummary(
  projectId: string,
  input: BacklinksSummaryRequest,
): Promise<BacklinksSummaryResponse> {
  return apiFetch(`${backlinksBase(projectId)}/summary`, BacklinksSummaryResponseSchema, {
    method: 'POST',
    body: {
      target: input.target,
      ...(input.scope ? { scope: input.scope } : {}),
      ...(input.save_snapshot !== undefined ? { save_snapshot: input.save_snapshot } : {}),
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
    },
  });
}

export async function estimateBacklinksSummary(
  projectId: string,
  input: BacklinksEstimateRequest,
): Promise<BacklinksEstimateResponse> {
  return apiFetch(`${backlinksBase(projectId)}/summary`, BacklinksEstimateResponseSchema, {
    method: 'POST',
    body: {
      target: input.target,
      ...(input.scope ? { scope: input.scope } : {}),
      estimate_only: true,
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
    },
  });
}

export async function fetchBacklinksList(
  projectId: string,
  input: BacklinksListRequest,
): Promise<BacklinksListResponse> {
  return apiFetch(`${backlinksBase(projectId)}/list`, BacklinksListResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function fetchReferringDomains(
  projectId: string,
  input: ReferringDomainsRequest,
): Promise<ReferringDomainsResponse> {
  return apiFetch(
    `${backlinksBase(projectId)}/referring-domains`,
    ReferringDomainsResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

export async function fetchBacklinksTopPages(
  projectId: string,
  input: TopPagesRequest,
): Promise<TopPagesResponse> {
  return apiFetch(`${backlinksBase(projectId)}/pages`, TopPagesResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function fetchBacklinksHistory(
  projectId: string,
  input: BacklinksHistoryRequest,
): Promise<BacklinksHistoryResponse> {
  return apiFetch(`${backlinksBase(projectId)}/history`, BacklinksHistoryResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function listBacklinkSnapshots(
  projectId: string,
  options?: { domain?: string; limit?: number },
): Promise<BacklinkSnapshotsResponse> {
  const params = new URLSearchParams();
  if (options?.domain?.trim()) {
    params.set('domain', options.domain.trim());
  }
  if (options?.limit !== undefined) {
    params.set('limit', String(options.limit));
  }
  const qs = params.toString();
  const base = `${backlinksBase(projectId)}/snapshots`;
  return apiFetch(qs ? `${base}?${qs}` : base, BacklinkSnapshotsResponseSchema);
}

export async function captureBacklinkSnapshot(
  projectId: string,
  input: CaptureSnapshotRequest,
): Promise<CaptureSnapshotResponse> {
  return apiFetch(`${backlinksBase(projectId)}/snapshots`, CaptureSnapshotResponseSchema, {
    method: 'POST',
    body: input,
  });
}

// ---------------------------------------------------------------------------
// Website Research, Keyword Research, Saved Keywords, Tags, CSV & SERP RRF
// ---------------------------------------------------------------------------

export const EstimateOnlyResponseSchema = z.object({
  estimate_only: z.literal(true),
  estimate: CostEstimateReportSchema,
});
export type EstimateOnlyResponse = z.infer<typeof EstimateOnlyResponseSchema>;

export function isEstimateOnlyResponse(value: unknown): value is EstimateOnlyResponse {
  return (
    typeof value === 'object' &&
    value !== null &&
    'estimate_only' in value &&
    (value as { estimate_only?: unknown }).estimate_only === true
  );
}

// 1-2. Project Website Research & Setup

const VerifiedCompetitorDraftSchema = z.object({
  name: z.string(),
  domain: z.string(),
  notes: z.string(),
  source_url: z.string().optional(),
});
export type VerifiedCompetitorDraft = z.infer<typeof VerifiedCompetitorDraftSchema>;

const SuggestedTopicDraftSchema = z.object({
  name: z.string(),
  prompts: z.array(z.string()),
});
export type SuggestedTopicDraft = z.infer<typeof SuggestedTopicDraftSchema>;

export const WebsiteResearchResponseSchema = z.object({
  name: z.string(),
  domain: z.string(),
  overview: z.string(),
  competitors: z.array(VerifiedCompetitorDraftSchema),
  preserve_competitors: z.boolean(),
  suggested_topics: z.array(SuggestedTopicDraftSchema),
  suggested_keywords: z.array(z.string()),
});
export type WebsiteResearchResponse = z.infer<typeof WebsiteResearchResponseSchema>;

const WebsiteResearchOrEstimateSchema = z.union([
  EstimateOnlyResponseSchema,
  WebsiteResearchResponseSchema,
]);
export type WebsiteResearchOrEstimate = z.infer<typeof WebsiteResearchOrEstimateSchema>;

export interface WebsiteResearchInput {
  website: string;
  estimate_only?: boolean;
  max_cost_usd?: number;
}

interface WebsiteSetupCompetitorInput {
  name: string;
  domain: string;
  notes?: string;
  source_url?: string;
}

interface WebsiteSetupKeyPageInput {
  url: string;
  role?: KeyPageRole;
  topic?: string;
  notes?: string;
}

export interface WebsiteSetupInput {
  name: string;
  domain: string;
  overview: string;
  competitors: WebsiteSetupCompetitorInput[];
  suggested_topics?: SuggestedTopicDraft[];
  suggested_keywords?: string[];
  key_pages?: WebsiteSetupKeyPageInput[];
  run_seeded_tracking?: boolean;
}

export const WebsiteSetupResponseSchema = z.object({
  project: ProjectSchema,
  seeded_tracking: z.boolean(),
  keywords_ignored: z.boolean(),
});
export type WebsiteSetupResponse = z.infer<typeof WebsiteSetupResponseSchema>;

export async function researchProjectWebsite(
  projectId: string,
  input: WebsiteResearchInput,
  options?: { signal?: AbortSignal },
): Promise<WebsiteResearchOrEstimate> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/website/research`,
    WebsiteResearchOrEstimateSchema,
    {
      method: 'POST',
      body: input,
      signal: options?.signal,
    },
  );
}

export async function saveProjectWebsiteSetup(
  projectId: string,
  input: WebsiteSetupInput,
): Promise<WebsiteSetupResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/website/setup`,
    WebsiteSetupResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

// 3-8. Keyword Suggestions, 211 Countries, Sub-Country Locations, Research & Metrics

const SuggestionReasonSchema = z.enum([
  'close_to_top_three',
  'close_to_page_one',
  'from_your_site',
]);
export type SuggestionReason = z.infer<typeof SuggestionReasonSchema>;

const SuggestedKeywordSchema = z.object({
  keyword: z.string(),
  reason: SuggestionReasonSchema,
});

export const KeywordSuggestionsResponseSchema = z.object({
  suggestions: z.array(SuggestedKeywordSchema),
  can_generate: z.boolean(),
  search_console_connected: z.boolean(),
});
export type KeywordSuggestionsResponse = z.infer<typeof KeywordSuggestionsResponseSchema>;

const GenerateKeywordSuggestionsResponseSchema = z.object({
  suggestions: z.array(SuggestedKeywordSchema),
  generated: z.boolean(),
});

const GenerateKeywordSuggestionsOrEstimateSchema = z.union([
  EstimateOnlyResponseSchema,
  GenerateKeywordSuggestionsResponseSchema,
]);
export type GenerateKeywordSuggestionsOrEstimate = z.infer<
  typeof GenerateKeywordSuggestionsOrEstimateSchema
>;

export interface GenerateKeywordSuggestionsInput {
  estimate_only?: boolean;
  max_cost_usd?: number;
}

const KeywordDataProviderSchema = z.enum(['labs', 'google_ads']);

const KeywordCountryInfoSchema = z.object({
  code: z.number().int(),
  label: z.string(),
  short_label: z.string(),
  iso_country: z.string(),
  default_language: z.string(),
  provider: KeywordDataProviderSchema,
  languages: z.array(z.string()),
});
export type KeywordCountryInfo = z.infer<typeof KeywordCountryInfoSchema>;

export const KeywordCountriesResponseSchema = z.object({
  countries: z.array(KeywordCountryInfoSchema),
});
export type KeywordCountriesResponse = z.infer<typeof KeywordCountriesResponseSchema>;

const SerpLocationEntrySchema = z.object({
  location_code: z.number().int(),
  location_name: z.string(),
  location_type: z.string(),
  display_label: z.string(),
});
export type SerpLocationEntry = z.infer<typeof SerpLocationEntrySchema>;

export const KeywordLocationsResponseSchema = z.object({
  locations: z.array(SerpLocationEntrySchema),
});
export type KeywordLocationsResponse = z.infer<typeof KeywordLocationsResponseSchema>;

const KeywordResearchModeSchema = z.enum(['auto', 'suggestions', 'ideas', 'related']);
export type KeywordResearchMode = z.infer<typeof KeywordResearchModeSchema>;

const MonthlySearchPointSchema = z.object({
  year: z.number().int(),
  month: z.number().int(),
  search_volume: z.number().int(),
});
export type MonthlySearchPoint = z.infer<typeof MonthlySearchPointSchema>;

const KeywordResearchRowSchema = z.object({
  keyword: z.string(),
  search_volume: z.number().int().nullable(),
  cpc: z.number().nullable(),
  competition: z.number().nullable(),
  keyword_difficulty: z.number().int().nullable(),
  intent: z.string(),
  trend: z.array(MonthlySearchPointSchema),
});
export type KeywordResearchRow = z.infer<typeof KeywordResearchRowSchema>;

export interface KeywordResearchInput {
  keywords: string[];
  location_code?: number;
  language_code?: string;
  location_name?: string;
  result_limit?: 150 | 300 | 500;
  mode?: KeywordResearchMode;
  include_clickstream?: boolean;
  group_keywords?: boolean;
  estimate_only?: boolean;
  max_cost_usd?: number;
}

export const KeywordResearchResponseSchema = z.object({
  rows: z.array(KeywordResearchRowSchema),
  source: z.string(),
  used_fallback: z.boolean(),
  provider: KeywordDataProviderSchema,
  localized: z.boolean(),
  location_name: z.string().optional(),
  cache_hit: z.boolean(),
  estimated_cost_usd: z.number(),
});
export type KeywordResearchResponse = z.infer<typeof KeywordResearchResponseSchema>;

const KeywordResearchOrEstimateSchema = z.union([
  EstimateOnlyResponseSchema,
  KeywordResearchResponseSchema,
]);
export type KeywordResearchOrEstimate = z.infer<typeof KeywordResearchOrEstimateSchema>;

export async function fetchKeywordSuggestions(
  projectId: string,
): Promise<KeywordSuggestionsResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/keywords/suggestions`,
    KeywordSuggestionsResponseSchema,
  );
}

export async function generateKeywordSuggestions(
  projectId: string,
  input?: GenerateKeywordSuggestionsInput,
): Promise<GenerateKeywordSuggestionsOrEstimate> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/keywords/suggestions/generate`,
    GenerateKeywordSuggestionsOrEstimateSchema,
    {
      method: 'POST',
      body: input ?? {},
    },
  );
}

export async function fetchKeywordCountries(
  projectId: string,
): Promise<KeywordCountriesResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/keywords/countries`,
    KeywordCountriesResponseSchema,
  );
}

export async function searchKeywordLocations(
  projectId: string,
  params: { location_code?: number; q: string },
  options?: { signal?: AbortSignal },
): Promise<KeywordLocationsResponse> {
  const query = new URLSearchParams();
  if (params.location_code !== undefined) {
    query.set('location_code', String(params.location_code));
  }
  query.set('q', params.q);
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/keywords/locations?${query.toString()}`,
    KeywordLocationsResponseSchema,
    { signal: options?.signal },
  );
}

export async function researchKeywords(
  projectId: string,
  input: KeywordResearchInput,
  options?: { signal?: AbortSignal },
): Promise<KeywordResearchOrEstimate> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/keywords/research`,
    KeywordResearchOrEstimateSchema,
    {
      method: 'POST',
      body: input,
      signal: options?.signal,
    },
  );
}

// 9-17. Saved Keywords, 8-Color Tags, Metric Refresh & CSV Import/Export

const TagColorSchema = z.enum([
  'slate',
  'rose',
  'amber',
  'lime',
  'emerald',
  'sky',
  'violet',
  'fuchsia',
]);
export type TagColor = z.infer<typeof TagColorSchema>;

export const TAG_COLOR_PALETTE: readonly TagColor[] = [
  'slate',
  'rose',
  'amber',
  'lime',
  'emerald',
  'sky',
  'violet',
  'fuchsia',
];

const SavedKeywordTagSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  name: z.string(),
  normalized_name: z.string(),
  color: TagColorSchema.nullable(),
  created_at: z.string(),
});
export type SavedKeywordTag = z.infer<typeof SavedKeywordTagSchema>;

export const SavedKeywordTagResponseSchema = z.object({
  tag: SavedKeywordTagSchema,
});

const SavedKeywordTagSummarySchema = z.object({
  id: z.string(),
  name: z.string(),
  normalized_name: z.string(),
  color: TagColorSchema.nullable(),
  keyword_count: z.number().int(),
});

const SavedKeywordRowSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  keyword: z.string(),
  location_code: z.number().int(),
  language_code: z.string(),
  created_at: z.string(),
  search_volume: z.number().int().nullable(),
  cpc: z.number().nullable(),
  competition: z.number().nullable(),
  keyword_difficulty: z.number().int().nullable(),
  intent: z.string().nullable(),
  monthly_searches: z.array(MonthlySearchPointSchema),
  fetched_at: z.string().nullable(),
  tags: z.array(SavedKeywordTagSchema),
});
export type SavedKeywordRow = z.infer<typeof SavedKeywordRowSchema>;

export const SavedKeywordsPageSchema = z.object({
  rows: z.array(SavedKeywordRowSchema),
  total_count: z.number().int(),
  page: z.number().int(),
  page_size: z.number().int(),
  tags: z.array(SavedKeywordTagSummarySchema),
});
export type SavedKeywordsPage = z.infer<typeof SavedKeywordsPageSchema>;

export type SavedKeywordsSortColumn =
  | 'created_at'
  | 'keyword'
  | 'search_volume'
  | 'cpc'
  | 'competition'
  | 'keyword_difficulty'
  | 'fetched_at';

export interface SavedKeywordsFilter {
  search?: string;
  include_terms?: string[];
  exclude_terms?: string[];
  min_volume?: number;
  max_volume?: number;
  min_cpc?: number;
  max_cpc?: number;
  min_difficulty?: number;
  max_difficulty?: number;
  tag_ids?: string[];
  tag_names?: string[];
  page?: number;
  page_size?: 50 | 100 | 250;
  sort?: SavedKeywordsSortColumn;
  order?: 'asc' | 'desc';
}

interface SaveKeywordMetricInput {
  keyword: string;
  location_code?: number;
  language_code?: string;
  search_volume?: number | null;
  cpc?: number | null;
  competition?: number | null;
  keyword_difficulty?: number | null;
  intent?: string | null;
  monthly_searches?: MonthlySearchPoint[];
  trend?: MonthlySearchPoint[];
  fetched_at?: string;
}

export interface SaveKeywordsInput {
  keywords: string[];
  location_code?: number;
  language_code?: string;
  tags?: string[];
  tag_mode?: 'append' | 'replace';
  metrics?: SaveKeywordMetricInput[];
}

export const SaveKeywordsResponseSchema = z.object({
  saved_keyword_ids: z.array(z.string()),
});
export type SaveKeywordsResponse = z.infer<typeof SaveKeywordsResponseSchema>;

export const RemoveSavedKeywordsResponseSchema = z.object({
  deleted_count: z.number().int(),
});
export type RemoveSavedKeywordsResponse = z.infer<typeof RemoveSavedKeywordsResponseSchema>;

export interface RefreshSavedMetricsInput {
  saved_keyword_ids?: string[];
  estimate_only?: boolean;
  max_cost_usd?: number;
}

export const RefreshSavedMetricsResponseSchema = z.object({
  updated: z.number().int(),
  estimated_cost_usd: z.number(),
});

const RefreshSavedMetricsOrEstimateSchema = z.union([
  EstimateOnlyResponseSchema,
  RefreshSavedMetricsResponseSchema,
]);
export type RefreshSavedMetricsOrEstimate = z.infer<typeof RefreshSavedMetricsOrEstimateSchema>;

export interface ManageSavedKeywordTagsInput {
  saved_keyword_ids: string[];
  add_tags?: string[];
  remove_tag_ids?: string[];
}

const ManageSavedKeywordTagsResponseSchema = z.object({
  tagged_count: z.number().int(),
  added_tags: z.array(SavedKeywordTagSchema),
  removed_tag_ids: z.array(z.string()),
  removed_assignments: z.number().int(),
});
export type ManageSavedKeywordTagsResponse = z.infer<typeof ManageSavedKeywordTagsResponseSchema>;

export interface UpdateSavedKeywordTagInput {
  name?: string;
  color?: TagColor | null;
}

interface ImportSavedKeywordsJsonInput {
  csv_text: string;
  default_tag?: string;
  fetch_metrics?: boolean;
  location_code?: number;
  language_code?: string;
  estimate_only?: boolean;
  max_cost_usd?: number;
}

interface ImportSavedKeywordsFileInput {
  file: File;
  default_tag?: string;
  fetch_metrics?: boolean;
  location_code?: number;
  language_code?: string;
  estimate_only?: boolean;
  max_cost_usd?: number;
}

export type ImportSavedKeywordsInput = ImportSavedKeywordsJsonInput | ImportSavedKeywordsFileInput;

export const ImportSavedKeywordsResponseSchema = z.object({
  imported_count: z.number().int(),
  saved_keyword_ids: z.array(z.string()),
  metrics_refreshed: z.number().int(),
});

const ImportSavedKeywordsOrEstimateSchema = z.union([
  EstimateOnlyResponseSchema,
  ImportSavedKeywordsResponseSchema,
]);
export type ImportSavedKeywordsOrEstimate = z.infer<typeof ImportSavedKeywordsOrEstimateSchema>;

function buildSavedKeywordsQuery(
  filter?: SavedKeywordsFilter,
  options?: { includePaging?: boolean; bom?: boolean },
): string {
  const params = new URLSearchParams();
  if (filter?.search?.trim()) {
    params.set('search', filter.search.trim());
  }
  if (filter?.include_terms && filter.include_terms.length > 0) {
    params.set('include_terms', filter.include_terms.join(','));
  }
  if (filter?.exclude_terms && filter.exclude_terms.length > 0) {
    params.set('exclude_terms', filter.exclude_terms.join(','));
  }
  if (filter?.min_volume !== undefined) {
    params.set('min_volume', String(filter.min_volume));
  }
  if (filter?.max_volume !== undefined) {
    params.set('max_volume', String(filter.max_volume));
  }
  if (filter?.min_cpc !== undefined) {
    params.set('min_cpc', String(filter.min_cpc));
  }
  if (filter?.max_cpc !== undefined) {
    params.set('max_cpc', String(filter.max_cpc));
  }
  if (filter?.min_difficulty !== undefined) {
    params.set('min_difficulty', String(filter.min_difficulty));
  }
  if (filter?.max_difficulty !== undefined) {
    params.set('max_difficulty', String(filter.max_difficulty));
  }
  if (filter?.tag_ids && filter.tag_ids.length > 0) {
    params.set('tag_ids', filter.tag_ids.join(','));
  }
  if (filter?.tag_names && filter.tag_names.length > 0) {
    params.set('tag_names', filter.tag_names.join(','));
  }
  if (options?.includePaging !== false) {
    if (filter?.page !== undefined) {
      params.set('page', String(filter.page));
    }
    if (filter?.page_size !== undefined) {
      params.set('page_size', String(filter.page_size));
    }
  }
  if (filter?.sort) {
    params.set('sort', filter.sort);
  }
  if (filter?.order) {
    params.set('order', filter.order);
  }
  if (options?.bom) {
    params.set('bom', '1');
  }
  return params.toString();
}

export async function listSavedKeywords(
  projectId: string,
  filter?: SavedKeywordsFilter,
): Promise<SavedKeywordsPage> {
  const qs = buildSavedKeywordsQuery(filter, { includePaging: true });
  const base = `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords`;
  return apiFetch(qs ? `${base}?${qs}` : base, SavedKeywordsPageSchema);
}

export async function saveKeywords(
  projectId: string,
  input: SaveKeywordsInput,
): Promise<SaveKeywordsResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords`,
    SaveKeywordsResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

export async function removeSavedKeywords(
  projectId: string,
  savedKeywordIds: string[],
): Promise<RemoveSavedKeywordsResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords`,
    RemoveSavedKeywordsResponseSchema,
    {
      method: 'DELETE',
      body: { saved_keyword_ids: savedKeywordIds },
    },
  );
}

export async function refreshSavedKeywordMetrics(
  projectId: string,
  input?: RefreshSavedMetricsInput,
): Promise<RefreshSavedMetricsOrEstimate> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords/refresh-metrics`,
    RefreshSavedMetricsOrEstimateSchema,
    {
      method: 'POST',
      body: input ?? {},
    },
  );
}

export async function manageSavedKeywordTags(
  projectId: string,
  input: ManageSavedKeywordTagsInput,
): Promise<ManageSavedKeywordTagsResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords/tags`,
    ManageSavedKeywordTagsResponseSchema,
    {
      method: 'POST',
      body: input,
    },
  );
}

export async function updateSavedKeywordTag(
  projectId: string,
  tagId: string,
  patch: UpdateSavedKeywordTagInput,
): Promise<SavedKeywordTag> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords/tags/${encodeURIComponent(tagId)}`,
    SavedKeywordTagResponseSchema,
    {
      method: 'PATCH',
      body: patch,
    },
  );
  return res.tag;
}

export async function deleteSavedKeywordTag(
  projectId: string,
  tagId: string,
): Promise<DeletedResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords/tags/${encodeURIComponent(tagId)}`,
    DeletedResponseSchema,
    {
      method: 'DELETE',
    },
  );
}

export async function importSavedKeywords(
  projectId: string,
  input: ImportSavedKeywordsInput,
): Promise<ImportSavedKeywordsOrEstimate> {
  const url = `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords/import`;
  if ('file' in input) {
    const formData = new FormData();
    formData.append('file', input.file);
    if (input.default_tag?.trim()) {
      formData.append('default_tag', input.default_tag.trim());
    }
    if (input.fetch_metrics !== undefined) {
      formData.append('fetch_metrics', String(input.fetch_metrics));
    }
    if (input.location_code !== undefined) {
      formData.append('location_code', String(input.location_code));
    }
    if (input.language_code) {
      formData.append('language_code', input.language_code);
    }
    if (input.estimate_only !== undefined) {
      formData.append('estimate_only', String(input.estimate_only));
    }
    if (input.max_cost_usd !== undefined) {
      formData.append('max_cost_usd', String(input.max_cost_usd));
    }
    const response = await fetch(url, {
      method: 'POST',
      credentials: 'same-origin',
      body: formData,
    });
    if (!response.ok) {
      await throwForErrorResponse(response, { notifyOn401: true });
    }
    const payload: unknown = await response.json();
    return ImportSavedKeywordsOrEstimateSchema.parse(payload);
  }

  return apiFetch(url, ImportSavedKeywordsOrEstimateSchema, {
    method: 'POST',
    body: input,
  });
}

export async function exportSavedKeywordsCsv(
  projectId: string,
  filter?: SavedKeywordsFilter,
  options?: { bom?: boolean },
): Promise<string> {
  const qs = buildSavedKeywordsQuery(filter, { includePaging: false, bom: options?.bom });
  const base = `/api/v1/projects/${encodeURIComponent(projectId)}/saved-keywords/export`;
  const response = await fetch(qs ? `${base}?${qs}` : base, {
    method: 'GET',
    credentials: 'same-origin',
  });
  if (!response.ok) {
    await throwForErrorResponse(response, { notifyOn401: true });
  }
  return response.text();
}

// 18. 3-Read SERP RRF Check

const MergedSerpItemSchema = z.object({
  type: z.string(),
  rank: z.number().int().nullable().optional(),
  best_position: z.number().int(),
  seen_in: z.number().int(),
  score: z.number(),
  title: z.string(),
  url: z.string(),
  domain: z.string().nullable(),
  description: z.string(),
});

const SerpResultItemSchema = z.object({
  rank: z.number().int(),
  best_position: z.number().int(),
  seen_in: z.number().int(),
  domain: z.string().nullable(),
  title: z.string(),
  url: z.string(),
  description: z.string(),
});

export const SerpCheckCompletedResponseSchema = z.object({
  status: z.literal('completed'),
  requested_keyword: z.string(),
  depth: z.number().int(),
  items: z.array(MergedSerpItemSchema),
  organic_items: z.array(SerpResultItemSchema),
  reason: z.string().optional(),
  cache_hit: z.boolean(),
});
export type SerpCheckCompletedResponse = z.infer<typeof SerpCheckCompletedResponseSchema>;

export const SerpCheckProcessingResponseSchema = z.object({
  status: z.literal('processing'),
  code: z.string(),
  message: z.string(),
});
export type SerpCheckProcessingResponse = z.infer<typeof SerpCheckProcessingResponseSchema>;

const SerpCheckResponseSchema = z.union([
  EstimateOnlyResponseSchema,
  SerpCheckProcessingResponseSchema,
  SerpCheckCompletedResponseSchema,
]);
export type SerpCheckResponse = z.infer<typeof SerpCheckResponseSchema>;

export interface SerpCheckInput {
  keyword: string;
  location_code?: number;
  language_code?: string;
  location_name?: string;
  depth?: 10 | 100;
  device?: 'desktop' | 'mobile';
  final_urls?: boolean;
  include_features?: boolean;
  estimate_only?: boolean;
  max_cost_usd?: number;
}

export async function checkSerp(
  projectId: string,
  input: SerpCheckInput,
  options?: { signal?: AbortSignal },
): Promise<SerpCheckResponse> {
  return apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/serp/check`,
    SerpCheckResponseSchema,
    {
      method: 'POST',
      body: input,
      signal: options?.signal,
    },
  );
}

// ---------------------------------------------------------------------------
// Domain Competitive Intelligence (DataForSEO Labs)
// ---------------------------------------------------------------------------

const DomainScopeSchema = z.enum(['subdomains', 'domain', 'subfolder', 'exact_url']);
export type DomainScope = z.infer<typeof DomainScopeSchema>;

const RankedKeywordItemTypeSchema = z.enum([
  'organic',
  'paid',
  'featured_snippet',
  'local_pack',
  'ai_overview_reference',
]);
export type RankedKeywordItemType = z.infer<typeof RankedKeywordItemTypeSchema>;

const SerpCompetitorItemTypeSchema = z.enum([
  'organic',
  'paid',
  'featured_snippet',
  'local_pack',
]);
export type SerpCompetitorItemType = z.infer<typeof SerpCompetitorItemTypeSchema>;

const RankedKeywordsSortModeSchema = z.enum([
  'rank',
  'traffic',
  'volume',
  'score',
  'cpc',
]);
export type RankedKeywordsSortMode = z.infer<typeof RankedKeywordsSortModeSchema>;

const RelevantPagesSortModeSchema = z.enum(['traffic', 'keywords']);
export type RelevantPagesSortMode = z.infer<typeof RelevantPagesSortModeSchema>;

const SerpCompetitorsSortBySchema = z.enum([
  'visibility',
  'traffic_estimate',
  'avg_position',
  'keyword_count',
]);
export type SerpCompetitorsSortBy = z.infer<typeof SerpCompetitorsSortBySchema>;

const DomainSortOrderSchema = z.enum(['asc', 'desc']);
export type DomainSortOrder = z.infer<typeof DomainSortOrderSchema>;

export const DomainEstimateResponseSchema = EstimateOnlyResponseSchema;
export type DomainEstimateResponse = EstimateOnlyResponse;

export const DomainOverviewResponseSchema = z.object({
  domain: z.string(),
  display_target: z.string(),
  scope: DomainScopeSchema,
  domain_wide: z.boolean(),
  organic_traffic: z.number().int().nullable(),
  organic_keywords: z.number().int().nullable(),
  has_data: z.boolean(),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type DomainOverviewResponse = z.infer<typeof DomainOverviewResponseSchema>;

const RankedKeywordRowSchema = z.object({
  keyword: z.string(),
  item_type: z.string(),
  rank: z.number().int().nullable(),
  url: z.string(),
  relative_url: z.string(),
  title: z.string(),
  search_volume: z.number().int().nullable(),
  cpc: z.number().nullable(),
  competition: z.number().nullable(),
  keyword_difficulty: z.number().int().nullable(),
  intent: z.string(),
  traffic: z.number().nullable(),
});
export type RankedKeywordRow = z.infer<typeof RankedKeywordRowSchema>;

export const RankedKeywordsPageSchema = z.object({
  domain: z.string(),
  display_target: z.string(),
  scope: DomainScopeSchema,
  page: z.number().int(),
  page_size: z.number().int(),
  total_count: z.number().int().nullable(),
  has_more: z.boolean(),
  keywords: z.array(RankedKeywordRowSchema),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type RankedKeywordsPage = z.infer<typeof RankedKeywordsPageSchema>;

const RelevantPageRowSchema = z.object({
  page: z.string(),
  relative_path: z.string(),
  organic_traffic: z.number().int().nullable(),
  keywords: z.number().int().nullable(),
});

export const RelevantPagesPageSchema = z.object({
  domain: z.string(),
  display_target: z.string(),
  scope: DomainScopeSchema,
  page: z.number().int(),
  page_size: z.number().int(),
  total_count: z.number().int().nullable(),
  has_more: z.boolean(),
  pages: z.array(RelevantPageRowSchema),
  fetched_at: z.string(),
  cache_hit: z.boolean(),
});
export type RelevantPagesPage = z.infer<typeof RelevantPagesPageSchema>;

const SerpCompetitorRowSchema = z.object({
  domain: z.string(),
  keywords_count: z.number().int().nullable(),
  avg_position: z.number().nullable(),
  median_position: z.number().nullable(),
  rating: z.number().int().nullable(),
  visibility: z.number().nullable(),
  etv: z.number().nullable(),
  relevant_serp_items: z.number().int().nullable(),
});
export type SerpCompetitorRow = z.infer<typeof SerpCompetitorRowSchema>;

export const SerpCompetitorsResponseSchema = z.object({
  competitors: z.array(SerpCompetitorRowSchema),
  cache_hit: z.boolean(),
});
export type SerpCompetitorsResponse = z.infer<typeof SerpCompetitorsResponseSchema>;

export interface DomainRankedKeywordsFilter {
  include?: string;
  exclude?: string;
  min_vol?: number;
  max_vol?: number;
  min_traffic?: number;
  max_traffic?: number;
  min_cpc?: number;
  max_cpc?: number;
  min_kd?: number;
  max_kd?: number;
  min_rank?: number;
  max_rank?: number;
  exclude_brand_terms?: string[];
}

export interface DomainRelevantPagesFilter {
  include?: string;
  exclude?: string;
  min_traffic?: number;
  max_traffic?: number;
  min_vol?: number;
  max_vol?: number;
}

export interface DomainOverviewRequest {
  domain: string;
  scope?: DomainScope;
  location_code?: number;
  language_code?: string;
  max_cost_usd?: number;
}

export interface DomainRankedKeywordsRequest {
  domain: string;
  scope?: DomainScope;
  location_code?: number;
  language_code?: string;
  item_types?: RankedKeywordItemType[];
  page?: number;
  page_size?: 50 | 100 | 200;
  sort_mode?: RankedKeywordsSortMode;
  sort_order?: DomainSortOrder;
  filters?: DomainRankedKeywordsFilter;
  search?: string;
  max_cost_usd?: number;
}

export interface DomainRelevantPagesRequest {
  domain: string;
  scope?: DomainScope;
  location_code?: number;
  language_code?: string;
  page?: number;
  page_size?: 50 | 100 | 200;
  sort_mode?: RelevantPagesSortMode;
  sort_order?: DomainSortOrder;
  filters?: DomainRelevantPagesFilter;
  search?: string;
  max_cost_usd?: number;
}

export interface SerpCompetitorsRequest {
  keywords: string[];
  location_code?: number;
  language_code?: string;
  item_types?: SerpCompetitorItemType[];
  include_subdomains?: boolean;
  exclude_domains?: string[];
  sort_by?: SerpCompetitorsSortBy;
  limit?: number;
  offset?: number;
  max_cost_usd?: number;
}

function domainIntelBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/domain`;
}

export async function fetchDomainOverview(
  projectId: string,
  input: DomainOverviewRequest,
): Promise<DomainOverviewResponse> {
  return apiFetch(`${domainIntelBase(projectId)}/overview`, DomainOverviewResponseSchema, {
    method: 'POST',
    body: {
      domain: input.domain,
      ...(input.scope ? { scope: input.scope } : {}),
      ...(input.location_code !== undefined ? { location_code: input.location_code } : {}),
      ...(input.language_code ? { language_code: input.language_code } : {}),
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
    },
  });
}

export async function estimateDomainOverview(
  projectId: string,
  input: DomainOverviewRequest,
): Promise<DomainEstimateResponse> {
  return apiFetch(`${domainIntelBase(projectId)}/overview`, DomainEstimateResponseSchema, {
    method: 'POST',
    body: {
      domain: input.domain,
      ...(input.scope ? { scope: input.scope } : {}),
      ...(input.location_code !== undefined ? { location_code: input.location_code } : {}),
      ...(input.language_code ? { language_code: input.language_code } : {}),
      estimate_only: true,
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
    },
  });
}

export async function fetchDomainRankedKeywords(
  projectId: string,
  input: DomainRankedKeywordsRequest,
): Promise<RankedKeywordsPage> {
  return apiFetch(`${domainIntelBase(projectId)}/ranked-keywords`, RankedKeywordsPageSchema, {
    method: 'POST',
    body: input,
  });
}

export async function fetchDomainRelevantPages(
  projectId: string,
  input: DomainRelevantPagesRequest,
): Promise<RelevantPagesPage> {
  return apiFetch(`${domainIntelBase(projectId)}/relevant-pages`, RelevantPagesPageSchema, {
    method: 'POST',
    body: input,
  });
}

export async function fetchSerpCompetitors(
  projectId: string,
  input: SerpCompetitorsRequest,
): Promise<SerpCompetitorsResponse> {
  return apiFetch(`${domainIntelBase(projectId)}/serp-competitors`, SerpCompetitorsResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function estimateSerpCompetitors(
  projectId: string,
  input: SerpCompetitorsRequest,
): Promise<DomainEstimateResponse> {
  return apiFetch(`${domainIntelBase(projectId)}/serp-competitors`, DomainEstimateResponseSchema, {
    method: 'POST',
    body: {
      ...input,
      estimate_only: true,
    },
  });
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
  onAIVisProgress?: (payload: AIVisProgressEvent, raw: MessageEvent) => void;
  onRankProgress?: (payload: RankProgressEvent, raw: MessageEvent) => void;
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

    const aivisListener: EventListener = (rawEvent) => {
      onStatus('connected');
      const messageEvent = rawEvent as MessageEvent;
      try {
        const decoded: unknown = JSON.parse(String(messageEvent.data ?? ''));
        const parsed = AIVisProgressEventSchema.safeParse(decoded);
        if (!parsed.success) {
          return;
        }
        resolvedHandlers.onAIVisProgress?.(parsed.data, messageEvent);
      } catch {
        // Ignore malformed event payloads so a single bad frame never breaks the stream.
      }
    };
    source.addEventListener('aivis.progress', aivisListener);
    registeredListeners.push(['aivis.progress', aivisListener]);

    const rankListener: EventListener = (rawEvent) => {
      onStatus('connected');
      const messageEvent = rawEvent as MessageEvent;
      try {
        const decoded: unknown = JSON.parse(String(messageEvent.data ?? ''));
        const parsed = RankProgressEventSchema.safeParse(decoded);
        if (!parsed.success) {
          return;
        }
        resolvedHandlers.onRankProgress?.(parsed.data, messageEvent);
      } catch {
        // Ignore malformed event payloads so a single bad frame never breaks the stream.
      }
    };
    source.addEventListener('rank.progress', rankListener);
    registeredListeners.push(['rank.progress', rankListener]);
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

// ---------------------------------------------------------------------------
// AI Search Visibility Stateless Suite (Prompt Research, Explorer, Brand Lookup)
// ---------------------------------------------------------------------------

const AIVisCapabilityMetaSchema = z.object({
  provider_version: z.string().optional(),
  latency_ms: z.number().int().optional(),
  degraded: z.boolean().optional(),
});

// 1-2. Research Keywords (GET / PATCH /ai-visibility/research/keywords)

export const AIVisResearchKeywordsSchema = z.object({
  keywords: z.array(z.string()),
  tracked_topics: z.array(z.string()),
});
export type AIVisResearchKeywords = z.infer<typeof AIVisResearchKeywordsSchema>;

export interface UpdateAIVisResearchKeywordsInput {
  add?: string[];
  remove?: string[];
}

export async function fetchAIVisResearchKeywords(
  projectId: string,
): Promise<AIVisResearchKeywords> {
  return apiFetch(`${aiVisBase(projectId)}/research/keywords`, AIVisResearchKeywordsSchema);
}

export async function updateAIVisResearchKeywords(
  projectId: string,
  input: UpdateAIVisResearchKeywordsInput,
): Promise<AIVisResearchKeywords> {
  return apiFetch(`${aiVisBase(projectId)}/research/keywords`, AIVisResearchKeywordsSchema, {
    method: 'PATCH',
    body: {
      ...(input.add !== undefined ? { add: input.add } : {}),
      ...(input.remove !== undefined ? { remove: input.remove } : {}),
    },
  });
}

// 3. Research Setup (POST /ai-visibility/research/setup)

const AIVisResearchSetupStatusSchema = z.enum([
  'ready',
  'running',
  'review',
  'failed',
  'none',
]);

const AIVisResearchSetupResultSchema = z.object({
  keywords: z.array(z.string()),
  status: AIVisResearchSetupStatusSchema,
  review: WebsiteResearchResponseSchema.nullable(),
});

export const AIVisResearchSetupResponseSchema = z.union([
  EstimateOnlyResponseSchema,
  AIVisResearchSetupResultSchema,
]);
export type AIVisResearchSetupResponse = z.infer<typeof AIVisResearchSetupResponseSchema>;

export interface StartAIVisResearchSetupInput {
  estimate_only?: boolean;
  max_cost_usd?: number;
  run_seeded_tracking?: boolean;
}

export async function startAIVisResearchSetup(
  projectId: string,
  input: StartAIVisResearchSetupInput = {},
): Promise<AIVisResearchSetupResponse> {
  return apiFetch(`${aiVisBase(projectId)}/research/setup`, AIVisResearchSetupResponseSchema, {
    method: 'POST',
    body: input,
  });
}

// 4. Prompt Research (POST /ai-visibility/research)

const AIVisResearchedPromptSourceSchema = z.object({
  url: z.string(),
  domain: z.string(),
  title: z.string().nullable().optional(),
  own: z.boolean(),
});

const AIVisResearchedPromptSchema = z.object({
  text: z.string(),
  variants: z.array(z.string()),
  sources: z.array(AIVisResearchedPromptSourceSchema),
  own_domain_cited: z.boolean(),
  brand_mentioned: z.boolean(),
  tracked: z.boolean(),
});
export type AIVisResearchedPrompt = z.infer<typeof AIVisResearchedPromptSchema>;

const AIVisPromptResearchCacheHitSchema = z.object({
  stage1: z.boolean(),
  stage2: z.boolean(),
});

export const AIVisPromptResearchResponseSchema = z.object({
  keyword: z.string(),
  prompts: z.array(AIVisResearchedPromptSchema),
  cache_hit: AIVisPromptResearchCacheHitSchema,
  semantic_topics: z.array(z.string()).optional(),
  estimated_cost_usd: z.number(),
  meta: AIVisCapabilityMetaSchema,
});
export type AIVisPromptResearchResponse = z.infer<typeof AIVisPromptResearchResponseSchema>;

export interface RunAIVisPromptResearchInput {
  keyword: string;
  max_cost_usd?: number;
  estimate_only?: boolean;
}

export async function runAIVisPromptResearch(
  projectId: string,
  input: RunAIVisPromptResearchInput,
): Promise<AIVisPromptResearchResponse> {
  return apiFetch(`${aiVisBase(projectId)}/research`, AIVisPromptResearchResponseSchema, {
    method: 'POST',
    body: {
      keyword: input.keyword,
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
      ...(input.estimate_only !== undefined ? { estimate_only: input.estimate_only } : {}),
    },
  });
}

// 5. Prompt Explorer (POST /ai-visibility/explore)

const AIVisExploreModelSlugSchema = z.enum([
  'chat_gpt',
  'claude',
  'gemini',
  'perplexity',
]);
export type AIVisExploreModelSlug = z.infer<typeof AIVisExploreModelSlugSchema>;

const AIVisExplorerCitationSchema = z.object({
  url: z.string(),
  domain: z.string(),
  title: z.string().nullable().optional(),
  matched_brand: z.boolean(),
});

const AIVisExplorerModelResultSchema = z.object({
  model: AIVisExploreModelSlugSchema,
  model_name: z.string().optional(),
  status: z.enum(['ok', 'error']),
  text: z.string().optional(),
  citations: z.array(AIVisExplorerCitationSchema),
  fan_out_queries: z.array(z.string()),
  output_tokens: z.number().int(),
  web_search: z.boolean(),
  web_search_country_code: z.string().nullable().optional(),
  brand_mentioned: z.boolean(),
  highlight_spans: z.array(AIVisTextSpanSchema),
  cache_hit: z.boolean(),
  error_code: z.string().optional(),
  message: z.string().optional(),
});
export type AIVisExplorerModelResult = z.infer<typeof AIVisExplorerModelResultSchema>;

export const AIVisPromptExplorerResponseSchema = z.object({
  prompt: z.string(),
  highlight_brand: z.string().nullable(),
  fetched_at: z.string(),
  results: z.array(AIVisExplorerModelResultSchema),
  estimated_cost_usd: z.number(),
});
export type AIVisPromptExplorerResponse = z.infer<typeof AIVisPromptExplorerResponseSchema>;

export interface ExploreAIVisPromptInput {
  prompt: string;
  models?: AIVisExploreModelSlug[];
  web_search?: boolean;
  web_search_country_code?: string;
  highlight_brand?: string;
  max_cost_usd?: number;
  estimate_only?: boolean;
}

export async function exploreAIVisPrompt(
  projectId: string,
  input: ExploreAIVisPromptInput,
): Promise<AIVisPromptExplorerResponse> {
  return apiFetch(`${aiVisBase(projectId)}/explore`, AIVisPromptExplorerResponseSchema, {
    method: 'POST',
    body: {
      prompt: input.prompt,
      ...(input.models !== undefined ? { models: input.models } : {}),
      ...(input.web_search !== undefined ? { web_search: input.web_search } : {}),
      ...(input.web_search_country_code !== undefined
        ? { web_search_country_code: input.web_search_country_code }
        : {}),
      ...(input.highlight_brand !== undefined ? { highlight_brand: input.highlight_brand } : {}),
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
      ...(input.estimate_only !== undefined ? { estimate_only: input.estimate_only } : {}),
    },
  });
}

// 6. Brand Lookup (POST /ai-visibility/brand-lookup)

const AIVisBrandLookupScopeSchema = z.enum([
  'subdomains',
  'domain',
  'subfolder',
  'exact_url',
]);
export type AIVisBrandLookupScope = z.infer<typeof AIVisBrandLookupScopeSchema>;

const AIVisBrandLookupTopPageSchema = z.object({
  url: z.string(),
  domain: z.string(),
  title: z.string().nullable().optional(),
  mentions: z.number().int(),
  sample_prompts: z.array(z.string()),
});
export type AIVisBrandLookupTopPage = z.infer<typeof AIVisBrandLookupTopPageSchema>;

const AIVisBrandLookupQuerySourceSchema = z.object({
  url: z.string(),
  domain: z.string(),
  title: z.string().nullable().optional(),
});

const AIVisBrandLookupTopQuerySchema = z.object({
  question: z.string(),
  answer_snippet: z.string().optional(),
  platform: z.string(),
  sources: z.array(AIVisBrandLookupQuerySourceSchema),
  mentioned_brands: z.array(z.string()),
});
export type AIVisBrandLookupTopQuery = z.infer<typeof AIVisBrandLookupTopQuerySchema>;

const AIVisBrandLookupPlatformResultSchema = z.object({
  platform: z.string(),
  location_code: z.number().int(),
  language_code: z.string(),
  mentions: z.number().int().nullable(),
  included_in_totals: z.boolean(),
  scope_note: z.string().optional(),
  top_pages: z.array(AIVisBrandLookupTopPageSchema),
  top_queries: z.array(AIVisBrandLookupTopQuerySchema),
  error: z.string().optional(),
});
export type AIVisBrandLookupPlatformResult = z.infer<typeof AIVisBrandLookupPlatformResultSchema>;

const AIVisShareOfVoiceEntrySchema = z.object({
  label: z.string(),
  target: z.string(),
  is_target: z.boolean(),
  mentions: z.number().int().nullable(),
  share_pct: z.number().nullable(),
});

const AIVisBrandLookupResultSchema = z.object({
  query: z.string(),
  target_type: z.enum(['domain', 'keyword']),
  target_value: z.string(),
  scope: AIVisBrandLookupScopeSchema.optional(),
  display_target: z.string(),
  competitors: z.array(z.string()),
  location_code: z.number().int(),
  language_code: z.string(),
  total_mentions: z.number().int().nullable(),
  has_data: z.boolean(),
  aggregates_are_domain_level: z.boolean(),
  per_platform: z.array(AIVisBrandLookupPlatformResultSchema),
  share_of_voice: z.array(AIVisShareOfVoiceEntrySchema),
  fetched_at: z.string(),
});

export const AIVisBrandLookupResponseSchema = z.object({
  result: AIVisBrandLookupResultSchema,
  cache_hit: z.boolean(),
  estimated_cost_usd: z.number(),
});
export type AIVisBrandLookupResponse = z.infer<typeof AIVisBrandLookupResponseSchema>;

export interface RunAIVisBrandLookupInput {
  query: string;
  competitors?: string[];
  scope?: AIVisBrandLookupScope;
  max_cost_usd?: number;
  estimate_only?: boolean;
}

export async function runAIVisBrandLookup(
  projectId: string,
  input: RunAIVisBrandLookupInput,
): Promise<AIVisBrandLookupResponse> {
  return apiFetch(`${aiVisBase(projectId)}/brand-lookup`, AIVisBrandLookupResponseSchema, {
    method: 'POST',
    body: {
      query: input.query,
      ...(input.competitors !== undefined ? { competitors: input.competitors } : {}),
      ...(input.scope !== undefined ? { scope: input.scope } : {}),
      ...(input.max_cost_usd !== undefined ? { max_cost_usd: input.max_cost_usd } : {}),
      ...(input.estimate_only !== undefined ? { estimate_only: input.estimate_only } : {}),
    },
  });
}
