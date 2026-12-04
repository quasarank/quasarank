import { z } from 'zod';
import { apiFetch } from '../../lib/api';

// Typed client for the read-only embed management routes (spec 6.2). The
// schemas mirror embeds.EmbedView and embeds.CreateResult in
// internal/app/embeds/types.go. Only createEmbed ever returns the raw token;
// list and revoke never do.

function embedsBase(projectId: string): string {
  return `/api/v1/projects/${encodeURIComponent(projectId)}/embeds`;
}

/** embeds.WidgetType. */
export const EMBED_WIDGET_TYPES = ['rank_overview', 'search_console_performance', 'serp_results'] as const;
export const EmbedWidgetTypeSchema = z.enum(EMBED_WIDGET_TYPES);
export type EmbedWidgetType = z.infer<typeof EmbedWidgetTypeSchema>;

/** embeds.StatusActive and embeds.StatusRevoked. */
export const EmbedStatusSchema = z.enum(['active', 'revoked']);
export type EmbedStatus = z.infer<typeof EmbedStatusSchema>;

/** embeds.EmbedView; config_json is always an object (never null). */
export const EmbedViewSchema = z.object({
  id: z.string(),
  project_id: z.string(),
  widget_type: EmbedWidgetTypeSchema,
  title: z.string(),
  config_json: z.record(z.string(), z.unknown()),
  status: EmbedStatusSchema,
  revoked_at: z.string().nullable(),
  created_at: z.string(),
});
export type EmbedView = z.infer<typeof EmbedViewSchema>;

/** GET /embeds. */
export const EmbedsListResponseSchema = z.object({
  embeds: z.array(EmbedViewSchema),
});
export type EmbedsListResponse = z.infer<typeof EmbedsListResponseSchema>;

/** POST /embeds (201): the raw token and /e/<token> URL are shown once. */
export const CreateEmbedResponseSchema = z.object({
  embed: EmbedViewSchema,
  token: z.string(),
  embed_url: z.string(),
});
export type CreateEmbedResponse = z.infer<typeof CreateEmbedResponseSchema>;

/** POST /embeds/{embedId}/revoke and its DELETE alias. */
export const RevokeEmbedResponseSchema = z.object({
  embed: EmbedViewSchema,
  revoked: z.boolean(),
});
export type RevokeEmbedResponse = z.infer<typeof RevokeEmbedResponseSchema>;

export interface CreateEmbedInput {
  widget_type: EmbedWidgetType;
  title: string;
  config_json?: Record<string, unknown>;
}

export async function listEmbeds(projectId: string, includeRevoked = false): Promise<EmbedsListResponse> {
  const query = includeRevoked ? '?include_revoked=true' : '';
  return apiFetch(`${embedsBase(projectId)}${query}`, EmbedsListResponseSchema);
}

export async function createEmbed(projectId: string, input: CreateEmbedInput): Promise<CreateEmbedResponse> {
  return apiFetch(embedsBase(projectId), CreateEmbedResponseSchema, {
    method: 'POST',
    body: input,
  });
}

/** Revocation is idempotent; a revoked /e/<token> answers 404 at once. */
export async function revokeEmbed(projectId: string, embedId: string): Promise<RevokeEmbedResponse> {
  return apiFetch(`${embedsBase(projectId)}/${encodeURIComponent(embedId)}/revoke`, RevokeEmbedResponseSchema, {
    method: 'POST',
    body: {},
  });
}
