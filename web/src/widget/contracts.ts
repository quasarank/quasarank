import { z } from 'zod';

// Wire contracts of the dual-host widget (spec 5.1-5.3). Each schema mirrors
// a shipped Go producer; objects are loose so additive producer fields never
// break the widget.

const EMBED_TOKEN_RE = /^[A-Za-z0-9_-]{32}$/;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const EMBED_WIDGET_TYPES = ['serp_results', 'search_console_performance', 'rank_overview'] as const;
const EmbedWidgetTypeSchema = z.enum(EMBED_WIDGET_TYPES);
export type EmbedWidgetType = z.infer<typeof EmbedWidgetTypeSchema>;

/**
 * The non-executable `<script id="quasarank-embed" type="application/json">`
 * block (embeds.EmbedHostConfig, spec 5.2 A.3). data_url must be exactly the
 * relative `/e/<token>/data` of the same token, so embed mode can only ever
 * read its own origin.
 */
export const EmbedHostConfigSchema = z
  .object({
    mode: z.literal('embed'),
    read_only: z.literal(true),
    token: z.string().regex(EMBED_TOKEN_RE),
    embed_id: z.string().regex(UUID_RE),
    widget_type: EmbedWidgetTypeSchema,
    title: z.string(),
    data_url: z.string(),
    config: z.record(z.string(), z.unknown()),
  })
  .refine((cfg) => cfg.data_url === `/e/${cfg.token}/data`, {
    message: 'data_url must be the relative data path of the embed token',
    path: ['data_url'],
  });
export type EmbedHostConfig = z.infer<typeof EmbedHostConfigSchema>;

/** The three widget source tools (mcptransport tool names). */
const WIDGET_TOOLS = ['get_serp_results', 'get_search_console_performance', 'get_rank_tracker'] as const;

/**
 * mcptransport.WidgetSnapshot: {context:{tool, arguments}, data, text, meta?}.
 * meta keeps only the forwarded page url.
 */
export const WidgetSnapshotSchema = z.object({
  context: z.object({
    tool: z.enum(WIDGET_TOOLS),
    arguments: z
      .record(z.string(), z.unknown())
      .nullish()
      .transform((v) => v ?? {}),
  }),
  data: z.unknown(),
  text: z.string().default(''),
  meta: z.looseObject({ url: z.string().optional() }).optional(),
});

// ---------------------------------------------------------------------------
// get_serp_results (serpQueryResultDTO / serpResultRowDTO) and the frozen
// serp_results embed snapshot, which is the same structured content.

const SerpItemSchema = z.looseObject({
  type: z.string().default('organic'),
  rank: z.number().nullable().optional(),
  bestPosition: z.number().optional(),
  seenIn: z.number().optional(),
  title: z.string().default(''),
  url: z.string().default(''),
  domain: z.string().nullable().optional(),
  description: z.string().default(''),
});
export type SerpItem = z.infer<typeof SerpItemSchema>;

const SerpQueryResultSchema = z.looseObject({
  status: z.string().optional(),
  ok: z.boolean(),
  keyword: z.string(),
  depth: z.number().optional(),
  device: z.string().optional(),
  locationCode: z.number().optional(),
  locationName: z.string().optional(),
  languageCode: z.string().optional(),
  items: z.array(SerpItemSchema).default([]),
  reason: z.string().optional(),
  error: z.string().optional(),
  cacheHit: z.boolean().optional(),
});
export type SerpQueryResult = z.infer<typeof SerpQueryResultSchema>;

/** Also accepts the embed not-configured payload {ok:false, reason, results:[]}. */
export const SerpResultsSchema = z.looseObject({
  ok: z.boolean().optional(),
  reason: z.string().optional(),
  results: z.array(SerpQueryResultSchema),
  resultId: z.string().optional(),
});

// ---------------------------------------------------------------------------
// get_search_console_performance (mcptransport.SearchConsoleStructuredContent)

const SearchConsoleRowSchema = z.record(z.string(), z.union([z.string(), z.number(), z.null()]));
export type SearchConsoleRow = z.infer<typeof SearchConsoleRowSchema>;

const SearchConsoleRowsSchema = z.looseObject({
  ok: z.literal(true),
  siteUrl: z.string(),
  startDate: z.string(),
  endDate: z.string(),
  dimensions: z.array(z.string()),
  rowCount: z.number(),
  rows: z.array(SearchConsoleRowSchema),
  hasMore: z.boolean(),
  nextStartRow: z.number().nullable(),
  resultId: z.string().optional(),
});
export type SearchConsoleRows = z.infer<typeof SearchConsoleRowsSchema>;

/**
 * Not connected: the MCP prompt {ok:false, reason, connectionRequired:true,
 * connectUrl?} or the public embed shape {ok:false, connected:false, reason,
 * rows:[]}, which never carries a connectUrl.
 */
const SearchConsoleNotConnectedSchema = z.looseObject({
  ok: z.literal(false),
  reason: z.string().optional(),
  connectionRequired: z.boolean().optional(),
  connectUrl: z.string().optional(),
  connected: z.boolean().optional(),
});
export type SearchConsoleNotConnected = z.infer<typeof SearchConsoleNotConnectedSchema>;

export const SearchConsoleResultSchema = z.discriminatedUnion('ok', [
  SearchConsoleRowsSchema,
  SearchConsoleNotConnectedSchema,
]);

// ---------------------------------------------------------------------------
// get_rank_tracker (mcptransport.RankTrackerStructuredContentPage)

const RankTrackerSchema = z.looseObject({
  id: z.string(),
  domain: z.string(),
  countryCode: z.string().optional(),
  locationCode: z.number().optional(),
  languageCode: z.string().optional(),
  locationName: z.string().nullable().optional(),
  devices: z.string(),
});
export type RankTracker = z.infer<typeof RankTrackerSchema>;

const RankRowSchema = z.looseObject({
  keywordId: z.string(),
  keyword: z.string(),
  device: z.string(),
  position: z.number().nullable().optional(),
  previousPosition: z.number().nullable().optional(),
  delta: z.number().nullable().optional(),
  url: z.string().nullable().optional(),
  pinned: z.boolean().default(false),
  searchVolume: z.number().nullable().optional(),
});
export type RankRow = z.infer<typeof RankRowSchema>;

const RankTrackerListSchema = z.looseObject({
  ok: z.boolean().optional(),
  reason: z.string().optional(),
  configs: z.array(RankTrackerSchema),
});

export const RankTrackerPageSchema = z.looseObject({
  tracker: RankTrackerSchema,
  comparePeriod: z.string().optional(),
  run: z.unknown().optional(),
  rows: z.array(RankRowSchema),
  offset: z.number(),
  limit: z.number(),
  total: z.number(),
});
export type RankTrackerPage = z.infer<typeof RankTrackerPageSchema>;

/** The list form {configs} (or the embed not-configured payload) or one tracker page. */
export const RankTrackerResultSchema = z.union([RankTrackerPageSchema, RankTrackerListSchema]);

// ---------------------------------------------------------------------------
// MCP Apps bridge payloads

export const CallToolResultSchema = z.looseObject({
  content: z.array(z.unknown()).optional(),
  structuredContent: z.unknown().optional(),
  isError: z.boolean().optional(),
  _meta: z.record(z.string(), z.unknown()).optional(),
});
