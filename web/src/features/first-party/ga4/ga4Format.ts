import { formatCount, formatCtr } from '../format';

// Display rules for GA4 values (Spec 20 5.4 and 6): a metric GA4 restricted
// arrives as null and renders as RESTRICTED, never 0; an absent value (a
// missing key, a missing comparison side, a null percent change, an unscored
// row) renders as ABSENT.

export const RESTRICTED = 'Restricted (null)';
export const ABSENT = '—';

/** GA4 rate metrics, shown as percentages. */
const RATE_METRICS = new Set(['engagementRate', 'sessionKeyEventRate']);

const GA4_METRIC_LABELS: Record<string, string> = {
  sessions: 'Sessions',
  activeUsers: 'Active Users',
  engagedSessions: 'Engaged Sessions',
  engagementRate: 'Engagement Rate',
  keyEvents: 'Key Events',
  sessionKeyEventRate: 'Session Key Event Rate',
  screenPageViews: 'Views',
  userEngagementDuration: 'Engagement Time (s)',
  totalUsers: 'Total Users',
  eventCount: 'Event Count',
};

const GA4_DIMENSION_LABELS: Record<string, string> = {
  hostName: 'Host',
  landingPage: 'Landing Page',
  pagePath: 'Page Path',
  date: 'Date',
  eventName: 'Event',
  sessionDefaultChannelGroup: 'Channel Group',
  sessionSourceMedium: 'Source / Medium',
  sessionCampaignName: 'Campaign',
  searchTerm: 'Search Term',
  deviceCategory: 'Device',
  country: 'Country',
  newVsReturning: 'New vs Returning',
};

export function ga4MetricLabel(name: string): string {
  return GA4_METRIC_LABELS[name] ?? name;
}

export function ga4DimensionLabel(name: string): string {
  return GA4_DIMENSION_LABELS[name] ?? name;
}

/** Formats one present, non-null metric value by its GA4 metric name. */
export function formatGA4Value(name: string, value: number): string {
  if (RATE_METRICS.has(name)) {
    return formatCtr(value);
  }
  if (Number.isInteger(value)) {
    return formatCount(value);
  }
  return value.toLocaleString('en-US', { maximumFractionDigits: 2 });
}

/**
 * Formats metric name from a metric map: RESTRICTED for a present null, ABSENT
 * for a missing key or a missing map, a formatted number otherwise.
 */
export function formatGA4Metric(
  metrics: Record<string, number | null> | null | undefined,
  name: string,
): string {
  if (!metrics || !Object.hasOwn(metrics, name)) {
    return ABSENT;
  }
  const value = metrics[name];
  if (value === null || value === undefined) {
    return RESTRICTED;
  }
  return formatGA4Value(name, value);
}

/** A percent change given as a fraction: ABSENT when null or missing. */
export function formatPercentChange(value: number | null | undefined): string {
  if (value === null || value === undefined) {
    return ABSENT;
  }
  const pct = value * 100;
  const text = `${Math.abs(pct).toFixed(1)}%`;
  return pct > 0 ? `+${text}` : pct < 0 ? `-${text}` : text;
}

/**
 * Formats a trend period without ISO-week parsing: a daily YYYYMMDD becomes
 * YYYY-MM-DD, and a GA4 yearWeek YYYYWW becomes "YYYY week WW". GA4 weeks
 * start on Sunday and are not ISO weeks, so no date is derived from them. Any
 * other shape is shown raw.
 */
export function formatGA4Period(period: string, trend: string): string {
  if (trend === 'weekly' && /^\d{6}$/.test(period)) {
    return `${period.slice(0, 4)} week ${period.slice(4)}`;
  }
  if (trend !== 'weekly' && /^\d{8}$/.test(period)) {
    return `${period.slice(0, 4)}-${period.slice(4, 6)}-${period.slice(6)}`;
  }
  return period;
}
