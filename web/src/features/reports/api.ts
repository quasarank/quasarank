import { z } from 'zod';
import { DeletedResponseSchema, apiFetch } from '../../lib/api';

// Typed client for the reports and report-template REST routes (spec 6.2).
// The schemas mirror reports.ReportMetadata and reports.ReportTemplate in
// internal/app/reports/types.go, wrapped in the bodies written by
// internal/transport/http/reports_handlers.go. Report metadata never carries
// html or the encrypted share token; html arrives only from getReport with
// includeHtml, and the raw share token only from shareReport.

function list<T extends z.ZodType>(item: T) {
  return z
    .array(item)
    .nullable()
    .transform((value) => value ?? []);
}

function projectBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}`;
}

function reportPath(projectId: string, reportId: string): string {
  return `${projectBase(projectId)}/reports/${encodeURIComponent(reportId)}`;
}

function templatePath(projectId: string, templateId: string): string {
  return `${projectBase(projectId)}/templates/${encodeURIComponent(templateId)}`;
}

// ---------------------------------------------------------------------------
// Reports
// ---------------------------------------------------------------------------

/** reports.CreatedBy for reports (the reports.created_by CHECK). */
export const ReportCreatedBySchema = z.enum(['user', 'agent', 'mcp']);
export type ReportCreatedBy = z.infer<typeof ReportCreatedBySchema>;

/** reports.ReportMetadata. */
export const ReportMetadataSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  title: z.string(),
  description: z.string(),
  size_bytes: z.number().int(),
  skill: z.string().nullable(),
  template_id: z.string().nullable(),
  created_by: ReportCreatedBySchema,
  shared: z.boolean(),
  shared_at: z.string().nullable(),
  created_at: z.string(),
  updated_at: z.string(),
});
export type ReportMetadata = z.infer<typeof ReportMetadataSchema>;

/** GET /reports. */
export const ReportsListResponseSchema = z.object({
  reports: list(ReportMetadataSchema),
  total_count: z.number().int(),
  remaining: z.number().int(),
});
export type ReportsListResponse = z.infer<typeof ReportsListResponseSchema>;

/** POST /reports (201 created, 200 overwrite). */
export const SaveReportResponseSchema = z.object({
  report: ReportMetadataSchema,
  created: z.boolean(),
});
export type SaveReportResponse = z.infer<typeof SaveReportResponseSchema>;

/** PUT /reports/{reportId}. */
export const UpdateReportResponseSchema = z.object({
  report: ReportMetadataSchema,
});
export type UpdateReportResponse = z.infer<typeof UpdateReportResponseSchema>;

/**
 * GET /reports/{reportId}. html is present only with include_html=true;
 * share_url (/r/share/<token>) is present only while the report is shared.
 */
export const ReportDetailResponseSchema = z.object({
  report: ReportMetadataSchema,
  html: z.string().optional(),
  share_url: z.string().optional(),
});
export type ReportDetailResponse = z.infer<typeof ReportDetailResponseSchema>;

/** DELETE /reports/{reportId}. */
export const DeleteReportResponseSchema = DeletedResponseSchema;
export type DeleteReportResponse = z.infer<typeof DeleteReportResponseSchema>;

/** POST /reports/{reportId}/share. */
export const ShareReportResponseSchema = z.object({
  report: ReportMetadataSchema,
  share_token: z.string(),
  share_url: z.string(),
  already_shared: z.boolean(),
});
export type ShareReportResponse = z.infer<typeof ShareReportResponseSchema>;

/** DELETE /reports/{reportId}/share. */
export const UnshareReportResponseSchema = z.object({
  report: ReportMetadataSchema,
  revoked: z.boolean(),
});
export type UnshareReportResponse = z.infer<typeof UnshareReportResponseSchema>;

export interface ListReportsParams {
  /** 1..100; the server defaults to 20. */
  limit?: number;
  offset?: number;
}

/**
 * POST /reports body. skill and template_id: omit to keep the stored value
 * on overwrite, null to clear it.
 */
export interface SaveReportInput {
  id?: string;
  title: string;
  description?: string;
  html: string;
  skill?: string | null;
  template_id?: string | null;
}

/** PUT /reports/{reportId} body; same omit-keeps, null-clears rule. */
export type UpdateReportInput = Omit<SaveReportInput, 'id'>;

export async function listReports(
  projectId: string,
  params: ListReportsParams = {},
): Promise<ReportsListResponse> {
  const query = new URLSearchParams();
  if (params.limit !== undefined) {
    query.set('limit', String(params.limit));
  }
  if (params.offset !== undefined) {
    query.set('offset', String(params.offset));
  }
  const qs = query.toString();
  return apiFetch(`${projectBase(projectId)}/reports${qs ? `?${qs}` : ''}`, ReportsListResponseSchema);
}

export async function saveReport(projectId: string, input: SaveReportInput): Promise<SaveReportResponse> {
  return apiFetch(`${projectBase(projectId)}/reports`, SaveReportResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function updateReport(
  projectId: string,
  reportId: string,
  input: UpdateReportInput,
): Promise<UpdateReportResponse> {
  return apiFetch(reportPath(projectId, reportId), UpdateReportResponseSchema, {
    method: 'PUT',
    body: input,
  });
}

export async function getReport(
  projectId: string,
  reportId: string,
  includeHtml = false,
): Promise<ReportDetailResponse> {
  const query = includeHtml ? '?include_html=true' : '';
  return apiFetch(`${reportPath(projectId, reportId)}${query}`, ReportDetailResponseSchema);
}

export async function deleteReport(projectId: string, reportId: string): Promise<DeleteReportResponse> {
  return apiFetch(reportPath(projectId, reportId), DeleteReportResponseSchema, { method: 'DELETE' });
}

/**
 * POST /share. Without rotate an already shared report returns its active
 * link (already_shared: true); rotate: true invalidates the old link.
 */
export async function shareReport(
  projectId: string,
  reportId: string,
  rotate = false,
): Promise<ShareReportResponse> {
  return apiFetch(`${reportPath(projectId, reportId)}/share`, ShareReportResponseSchema, {
    method: 'POST',
    body: { rotate },
  });
}

export async function unshareReport(projectId: string, reportId: string): Promise<UnshareReportResponse> {
  return apiFetch(`${reportPath(projectId, reportId)}/share`, UnshareReportResponseSchema, {
    method: 'DELETE',
  });
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

/** reports.CreatedBy for templates; built-in templates are 'system'. */
export const TemplateCreatedBySchema = z.enum(['system', 'user', 'agent', 'mcp']);

/** reports.ReportTemplate; project_id is null for built-in templates. */
export const ReportTemplateSchema = z.object({
  id: z.string(),
  project_id: z.string().nullable(),
  name: z.string(),
  description: z.string(),
  instructions: z.string(),
  html_template: z.string(),
  created_by: TemplateCreatedBySchema,
  is_builtin: z.boolean(),
  created_at: z.string(),
  updated_at: z.string(),
});
export type ReportTemplate = z.infer<typeof ReportTemplateSchema>;

/** GET /templates: built-in plus project templates; remaining is the project cap headroom. */
export const TemplatesListResponseSchema = z.object({
  templates: list(ReportTemplateSchema),
  remaining: z.number().int(),
});
export type TemplatesListResponse = z.infer<typeof TemplatesListResponseSchema>;

/** POST /templates (201 created, 200 overwrite). */
export const SaveTemplateResponseSchema = z.object({
  template: ReportTemplateSchema,
  created: z.boolean(),
});
export type SaveTemplateResponse = z.infer<typeof SaveTemplateResponseSchema>;

/** PUT /templates/{templateId}. */
export const UpdateTemplateResponseSchema = z.object({
  template: ReportTemplateSchema,
});
export type UpdateTemplateResponse = z.infer<typeof UpdateTemplateResponseSchema>;

/** DELETE /templates/{templateId}; built-in templates answer 409. */
export const DeleteTemplateResponseSchema = DeletedResponseSchema;
export type DeleteTemplateResponse = z.infer<typeof DeleteTemplateResponseSchema>;

export interface SaveTemplateInput {
  id?: string;
  name: string;
  description: string;
  instructions?: string;
  html_template: string;
}

export type UpdateTemplateInput = Omit<SaveTemplateInput, 'id'>;

export async function listTemplates(projectId: string): Promise<TemplatesListResponse> {
  return apiFetch(`${projectBase(projectId)}/templates`, TemplatesListResponseSchema);
}

export async function saveTemplate(projectId: string, input: SaveTemplateInput): Promise<SaveTemplateResponse> {
  return apiFetch(`${projectBase(projectId)}/templates`, SaveTemplateResponseSchema, {
    method: 'POST',
    body: input,
  });
}

export async function updateTemplate(
  projectId: string,
  templateId: string,
  input: UpdateTemplateInput,
): Promise<UpdateTemplateResponse> {
  return apiFetch(templatePath(projectId, templateId), UpdateTemplateResponseSchema, {
    method: 'PUT',
    body: input,
  });
}

export async function deleteTemplate(projectId: string, templateId: string): Promise<DeleteTemplateResponse> {
  return apiFetch(templatePath(projectId, templateId), DeleteTemplateResponseSchema, { method: 'DELETE' });
}
