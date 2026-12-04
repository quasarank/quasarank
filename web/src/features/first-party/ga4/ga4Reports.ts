import type { GA4Channel, GA4ReportKind, GA4ReportRequest, GA4Trend } from './api';

// The eight organic analytics GA4 reports and the controls each accepts (Spec 20 3.3). The
// UI renders controls from this table only, so a kind's locked channel shows as
// a static pill and unsupported parameters are never sent.

/** toggle: organic_search or all; a fixed value: locked; none: no channel at all. */
type GA4ChannelPolicy = 'toggle' | 'organic_search' | 'all' | 'none';

export interface GA4ReportDef {
  kind: GA4ReportKind;
  label: string;
  channel: GA4ChannelPolicy;
  /** Accepted breakdowns; the first is the default. Empty: no breakdown. */
  breakdowns: readonly string[];
  /** Breakdowns that support compare_previous_period. */
  compareBreakdowns: readonly string[];
  /** Takes trend (daily or weekly). */
  trend?: boolean;
  /** Takes include_date. */
  includeDate?: boolean;
  /** Takes a date range (all but measurement_health). */
  dated: boolean;
  /** Takes limit and offset (not organic_overview or measurement_health). */
  paged: boolean;
  /** One line on what the report answers. */
  description: string;
  /** Dimension columns per breakdown ('' when the report has no breakdown). */
  dimensions: Readonly<Record<string, readonly string[]>>;
  /** Metric columns in display order. */
  metrics: readonly string[];
}

const SESSION_METRICS = ['sessions', 'activeUsers', 'engagedSessions', 'engagementRate', 'keyEvents'] as const;

export const GA4_REPORTS: readonly GA4ReportDef[] = [
  {
    kind: 'organic_overview',
    label: 'Organic Overview',
    channel: 'organic_search',
    breakdowns: [],
    compareBreakdowns: [],
    trend: true,
    dated: true,
    paged: false,
    description: 'Organic totals against the previous period of equal length, with a trend.',
    dimensions: { '': [] },
    metrics: SESSION_METRICS,
  },
  {
    kind: 'organic_landing_pages',
    label: 'Organic Landing Pages',
    channel: 'organic_search',
    breakdowns: [],
    compareBreakdowns: [],
    dated: true,
    paged: true,
    description: 'Landing pages ranked by organic sessions, with key event rates.',
    dimensions: { '': ['hostName', 'landingPage'] },
    metrics: [...SESSION_METRICS, 'sessionKeyEventRate'],
  },
  {
    kind: 'page_performance',
    label: 'Page Performance',
    channel: 'toggle',
    breakdowns: [],
    compareBreakdowns: [],
    includeDate: true,
    dated: true,
    paged: true,
    description: 'Pages ranked by views, with engagement time and key events.',
    dimensions: { '': ['hostName', 'pagePath'] },
    metrics: ['screenPageViews', 'activeUsers', 'userEngagementDuration', 'keyEvents'],
  },
  {
    kind: 'key_events',
    label: 'Key Events',
    channel: 'toggle',
    breakdowns: ['event', 'event_and_landing_page'],
    compareBreakdowns: ['event'],
    dated: true,
    paged: true,
    description: 'Demo requests, signups, lead forms and other key events.',
    dimensions: { event: ['eventName'], event_and_landing_page: ['eventName', 'hostName', 'landingPage'] },
    metrics: ['keyEvents', 'totalUsers'],
  },
  {
    kind: 'traffic_acquisition',
    label: 'Traffic Acquisition',
    channel: 'all',
    breakdowns: ['channel_group', 'source_medium', 'campaign'],
    compareBreakdowns: ['channel_group'],
    dated: true,
    paged: true,
    description: 'Sessions by channel group, source / medium or campaign across all channels.',
    dimensions: {
      channel_group: ['sessionDefaultChannelGroup'],
      source_medium: ['sessionSourceMedium'],
      campaign: ['sessionCampaignName'],
    },
    metrics: SESSION_METRICS,
  },
  {
    kind: 'measurement_health',
    label: 'Measurement Health',
    channel: 'none',
    breakdowns: [],
    compareBreakdowns: [],
    dated: false,
    paged: false,
    description: 'Data streams, enhanced measurement, key events and custom definitions.',
    dimensions: { '': [] },
    metrics: [],
  },
  {
    kind: 'site_search',
    label: 'Site Search',
    channel: 'all',
    breakdowns: [],
    compareBreakdowns: [],
    dated: true,
    paged: true,
    description: 'What visitors search for on your site.',
    dimensions: { '': ['searchTerm'] },
    metrics: ['eventCount', 'activeUsers', 'sessions', 'engagedSessions', 'engagementRate'],
  },
  {
    kind: 'audience',
    label: 'Audience',
    channel: 'toggle',
    breakdowns: ['device', 'country', 'new_vs_returning'],
    compareBreakdowns: ['device', 'new_vs_returning'],
    dated: true,
    paged: true,
    description: 'Active users by device, country or new vs returning.',
    dimensions: {
      device: ['deviceCategory'],
      country: ['country'],
      new_vs_returning: ['newVsReturning'],
    },
    metrics: ['activeUsers', 'sessions', 'engagementRate', 'keyEvents'],
  },
];

export function ga4ReportDef(kind: GA4ReportKind): GA4ReportDef {
  const def = GA4_REPORTS.find((report) => report.kind === kind);
  if (!def) {
    throw new Error(`unknown GA4 report kind ${kind}`);
  }
  return def;
}

export const GA4_CHANNEL_LABELS: Record<GA4Channel, string> = {
  organic_search: 'Organic Search',
  all: 'All Channels',
};

export const GA4_BREAKDOWN_LABELS: Record<string, string> = {
  event: 'Event',
  event_and_landing_page: 'Event and landing page',
  channel_group: 'Channel group',
  source_medium: 'Source / medium',
  campaign: 'Campaign',
  device: 'Device',
  country: 'Country',
  new_vs_returning: 'New vs returning',
};

export const GA4_TREND_LABELS: Record<GA4Trend, string> = {
  daily: 'Daily',
  weekly: 'Weekly',
};

/** The control values the GA4 tab holds for the selected report. */
export interface GA4ReportControls {
  channel: GA4Channel;
  breakdown: string;
  trend: GA4Trend;
  includeDate: boolean;
  comparePreviousPeriod: boolean;
  startDate: string;
  endDate: string;
  offset: number;
}

export const DEFAULT_GA4_CONTROLS: GA4ReportControls = {
  channel: 'organic_search',
  breakdown: '',
  trend: 'daily',
  includeDate: false,
  comparePreviousPeriod: false,
  startDate: '',
  endDate: '',
  offset: 0,
};

/** The breakdown in effect: the chosen one when accepted, else the default. */
export function effectiveBreakdown(def: GA4ReportDef, breakdown: string): string {
  if (def.breakdowns.length === 0) {
    return '';
  }
  return def.breakdowns.includes(breakdown) ? breakdown : def.breakdowns[0]!;
}

/** Whether compare_previous_period is offered for this report and breakdown. */
export function compareSupported(def: GA4ReportDef, breakdown: string): boolean {
  return def.compareBreakdowns.includes(effectiveBreakdown(def, breakdown));
}

/**
 * Builds the request body from the controls, sending only what the report
 * accepts: the channel only when it can be toggled, dates only as a pair,
 * offset only when paging past the first page, and never limit or kind.
 */
export function buildGA4ReportRequest(def: GA4ReportDef, controls: GA4ReportControls): GA4ReportRequest {
  const body: GA4ReportRequest = {};
  if (def.dated && controls.startDate && controls.endDate) {
    body.start_date = controls.startDate;
    body.end_date = controls.endDate;
  }
  if (def.channel === 'toggle') {
    body.channel = controls.channel;
  }
  const breakdown = effectiveBreakdown(def, controls.breakdown);
  if (breakdown) {
    body.breakdown = breakdown;
  }
  if (def.trend) {
    body.trend = controls.trend;
  }
  if (def.includeDate && controls.includeDate) {
    body.include_date = true;
  }
  if (controls.comparePreviousPeriod && compareSupported(def, controls.breakdown)) {
    body.compare_previous_period = true;
  }
  if (def.paged && controls.offset > 0) {
    body.offset = controls.offset;
  }
  return body;
}

/** Dimension columns for the report and request. */
export function ga4DimensionColumns(def: GA4ReportDef, breakdown: string, includeDate: boolean): string[] {
  const dims = [...(def.dimensions[effectiveBreakdown(def, breakdown)] ?? [])];
  if (def.includeDate && includeDate) {
    dims.push('date');
  }
  return dims;
}
