import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, AlertTriangle, ExternalLink, Loader2, RefreshCw, Trophy } from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import { ApiError } from '../../lib/api';
import { safeExternalHref } from '../../lib/url';
import {
  classifyGoogleError,
  errorText,
  getSearchOpportunities,
  type SearchOpportunities,
  type SearchOpportunityRow,
} from './api';
import { DetailInspectDrawer, type DetailTarget } from './DetailInspectDrawer';
import { ABSENT, RESTRICTED, formatGA4Value } from './ga4/ga4Format';
import {
  cardClass,
  formatCount,
  formatCtr,
  formatPosition,
  secondaryButtonClass,
  tableCellClass,
  tableHeaderCellClass,
} from './format';
import type { GoogleBannerInputs } from './useGoogleConnection';

/** The fixed 50/30/20 component weights (Spec 5.3). */
const SCORE_WEIGHTS_TOOLTIP = 'Demand 50% / BusinessValue 30% / Reachability 20%';

/** REST code for an unavailable or unconfigured scorer slot (D24). */
const SCORER_UNAVAILABLE_CODE = 'SCORER_UNAVAILABLE';

const WARNING_TEXT: Record<string, string> = {
  ga4_not_connected_fallback:
    'GA4 is not connected, so Business Value falls back to Search Console engagement signals and scores use the 0-70 baseline.',
  ga4_metrics_restricted:
    'GA4 restricted some metrics for this property, so Business Value uses the remaining signals.',
  source_time_zones_differ:
    'The GA4 property time zone differs from the Pacific Time that fixes Search Console days, so daily boundaries of the two sources do not line up exactly.',
  end_date_clamped:
    'The end date was moved back to the last complete day in the GA4 property time zone.',
  ga4_no_organic_landing_pages:
    'GA4 returned no organic landing pages for this window, so no page could be joined.',
  ga4_unavailable_fallback:
    'GA4 could not be read, so these scores fall back to the Search Console baseline. This result is not cached.',
};

/** The coverage counts shown as pills, in Spec 20 section 6 order. */
const COVERAGE_PILLS = [
  { key: 'gsc_rows_considered', label: 'GSC rows considered' },
  { key: 'ga4_rows_considered', label: 'GA4 rows considered' },
  { key: 'joined_pages', label: 'Joined pages' },
  { key: 'gsc_only_pages', label: 'GSC-only pages' },
  { key: 'unmatched_ga4_rows', label: 'Unmatched GA4 rows' },
  { key: 'invalid_ga4_rows', label: 'Invalid GA4 rows' },
] as const;

/**
 * One GA4 cell of a leaderboard row: a value GA4 restricted (named in
 * restricted_metrics) renders as RESTRICTED, a value that is absent (an
 * unjoined page) as ABSENT, never 0.
 */
function ga4Cell(row: SearchOpportunityRow, metric: string, value: number | null): string {
  if (value !== null) {
    return formatGA4Value(metric, value);
  }
  return row.restricted_metrics?.includes(metric) ? RESTRICTED : ABSENT;
}

/** The drawer reads the page's own Search Console data for the default view. */
const OPPORTUNITY_DETAIL_FILTER = { type: 'web', range: 'last_28_days' } as const;

export function opportunitiesQueryKey(projectId: string) {
  return ['search-opportunities', projectId] as const;
}

function scoreTitle(row: SearchOpportunityRow): string {
  const c = row.score_components;
  if (!c) {
    return SCORE_WEIGHTS_TOOLTIP;
  }
  return `${SCORE_WEIGHTS_TOOLTIP}. Demand ${c.demand.toFixed(2)}, BusinessValue ${c.business_value.toFixed(2)}, Reachability ${c.reachability.toFixed(2)}`;
}

function truncatedParts(result: SearchOpportunities): string[] {
  const parts: string[] = [];
  if (result.truncated.gsc) {
    parts.push('Search Console rows');
  }
  if (result.truncated.ga4) {
    parts.push('GA4 rows');
  }
  if (result.truncated.candidates) {
    parts.push('candidate pages');
  }
  return parts;
}

function ScorerUnavailable({ message }: { message: string }) {
  return (
    <div
      data-testid="opportunities-scorer-unavailable"
      className="flex items-start gap-3 rounded-xl border border-slate-300 bg-slate-50 px-5 py-4 text-sm text-slate-800"
    >
      <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-slate-600" aria-hidden="true" />
      <div className="space-y-1">
        <p className="font-semibold">Opportunity scorer unavailable</p>
        <p className="text-xs text-slate-700">{message}</p>
        <p className="text-xs">
          Review the <span className="font-mono">search.opportunity_scorer</span> slot on{' '}
          <Link to="/status" className="font-medium text-slate-900 underline">
            System Status
          </Link>
          , then refresh.
        </p>
      </div>
    </div>
  );
}

function Leaderboard({
  result,
  onInspect,
}: {
  result: SearchOpportunities;
  onInspect: (url: string) => void;
}) {
  if (result.rows.length === 0) {
    return (
      <p className="rounded-xl border border-dashed border-slate-300 bg-white px-5 py-6 text-center text-xs text-slate-500">
        No opportunity candidates in this window.
      </p>
    );
  }
  return (
    <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
      <table aria-label="Opportunity leaderboard" className="min-w-full divide-y divide-slate-200 text-left">
        <thead className="bg-slate-50">
          <tr>
            <th className={tableHeaderCellClass} title={SCORE_WEIGHTS_TOOLTIP}>
              Score (0-70 baseline / 0-100 with GA4)
            </th>
            <th className={tableHeaderCellClass}>Page</th>
            <th className={tableHeaderCellClass}>Position</th>
            <th className={tableHeaderCellClass}>Impressions</th>
            <th className={tableHeaderCellClass}>Clicks</th>
            <th className={tableHeaderCellClass}>CTR</th>
            <th className={tableHeaderCellClass}>Sessions</th>
            <th className={tableHeaderCellClass}>Key Events</th>
            <th className={tableHeaderCellClass}>Session Key Event Rate</th>
            <th className={tableHeaderCellClass}>Engagement Rate</th>
            <th className={tableHeaderCellClass}>Join Status</th>
            <th className={tableHeaderCellClass}>
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100 bg-white">
          {result.rows.map((row) => {
            const href = safeExternalHref(row.url);
            return (
              <tr key={row.url} data-testid="opportunity-row">
                <td data-testid="opportunity-score" title={scoreTitle(row)} className={`${tableCellClass} font-semibold text-slate-900`}>
                  {row.score === null ? ABSENT : row.score.toFixed(1)}
                </td>
                <td className={`${tableCellClass} max-w-md font-mono text-[11px] break-all whitespace-normal`}>
                  {row.url}
                  {href && (
                    <a
                      href={href}
                      target="_blank"
                      rel="noopener noreferrer"
                      aria-label={`Open ${row.url} in a new tab`}
                      className="ml-1 inline-flex align-middle text-slate-400 hover:text-slate-700"
                    >
                      <ExternalLink className="h-3 w-3" aria-hidden="true" />
                    </a>
                  )}
                </td>
                <td className={tableCellClass}>{formatPosition(row.position)}</td>
                <td className={tableCellClass}>{formatCount(row.impressions)}</td>
                <td className={tableCellClass}>{formatCount(row.clicks)}</td>
                <td className={tableCellClass}>{formatCtr(row.ctr)}</td>
                <td data-testid="opportunity-sessions" className={tableCellClass}>
                  {ga4Cell(row, 'sessions', row.sessions)}
                </td>
                <td data-testid="opportunity-key-events" className={tableCellClass}>
                  {ga4Cell(row, 'keyEvents', row.key_events)}
                </td>
                <td data-testid="opportunity-session-key-event-rate" className={tableCellClass}>
                  {ga4Cell(row, 'sessionKeyEventRate', row.session_key_event_rate)}
                </td>
                <td data-testid="opportunity-engagement-rate" className={tableCellClass}>
                  {ga4Cell(row, 'engagementRate', row.engagement_rate)}
                </td>
                <td className={`${tableCellClass} font-mono text-[11px]`}>{row.join_status}</td>
                <td className={tableCellClass}>
                  <button
                    type="button"
                    onClick={() => onInspect(row.url)}
                    className="text-xs font-medium text-slate-900 underline"
                  >
                    Inspect
                  </button>
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

interface OpportunitiesTabProps {
  projectId: string;
  renderBanners: (inputs: GoogleBannerInputs) => ReactNode;
}

export function OpportunitiesTab({ projectId, renderBanners }: OpportunitiesTabProps) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const [detailTarget, setDetailTarget] = useState<DetailTarget | null>(null);

  const query = useQuery({
    queryKey: opportunitiesQueryKey(projectId),
    queryFn: () => getSearchOpportunities(projectId),
    enabled: isAuthenticated,
    staleTime: 5 * 60_000,
  });
  const refresh = useMutation({
    mutationFn: () => getSearchOpportunities(projectId, { refresh: true }),
    onSuccess: (data) => queryClient.setQueryData(opportunitiesQueryKey(projectId), data),
  });

  const error = refresh.error ?? query.error;
  const scorerUnavailable = error instanceof ApiError && error.code === SCORER_UNAVAILABLE_CODE;
  const showInlineError = error !== null && !scorerUnavailable && classifyGoogleError(error) === 'other';
  const result = query.data;

  return (
    <div className="space-y-4">
      {renderBanners({ bannerOnlyErrors: error ? [error] : [] })}

      <section className={`${cardClass} space-y-3`}>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="flex items-center gap-2">
              <Trophy className="h-4 w-4 text-slate-700" aria-hidden="true" />
              <h2 className="text-sm font-semibold text-slate-900">Opportunity leaderboard</h2>
            </div>
            <p className="mt-1 text-xs text-slate-600">
              Pages ranked by the 50/30/20 score: Demand and Reachability from Search Console, and
              Business Value from GA4 Key Events (demo requests, signups, lead forms) when GA4 is
              connected, else from Search Console engagement signals.
            </p>
          </div>
          <button
            type="button"
            onClick={() => refresh.mutate()}
            disabled={refresh.isPending || query.isFetching}
            className={secondaryButtonClass}
          >
            {refresh.isPending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Refresh</span>
          </button>
        </div>

        {result && (
          <dl className="grid gap-x-6 gap-y-1 text-xs sm:grid-cols-[auto_1fr]">
            <dt className="font-medium text-slate-500">Window</dt>
            <dd className="font-mono text-slate-900">{`${result.request.start_date} to ${result.request.end_date}`}</dd>
            <dt className="font-medium text-slate-500">Search Console time zone</dt>
            <dd data-testid="opportunities-gsc-time-zone" className="font-mono text-slate-900">
              {result.request.gsc_time_zone}
            </dd>
            <dt className="font-medium text-slate-500">GA4 time zone</dt>
            <dd data-testid="opportunities-ga4-time-zone" className="font-mono text-slate-900">
              {result.request.ga4_time_zone ?? <span className="font-sans text-slate-500">Not connected</span>}
            </dd>
            <dt className="font-medium text-slate-500">Scorer</dt>
            <dd className="text-slate-900">
              <span className="font-mono">{result.meta.provider_version}</span>
              <span className="text-slate-500">
                {' '}
                - {result.scoring.formula}, ceiling {result.scoring.ceiling}
                {result.cached ? ', cached' : ''}
              </span>
            </dd>
            <dt className="font-medium text-slate-500">Candidates</dt>
            <dd className="text-slate-900">
              {formatCount(result.row_count)} shown of {formatCount(result.total_candidate_rows)}
            </dd>
          </dl>
        )}

        {result && (
          <ul aria-label="Coverage" className="flex flex-wrap gap-1.5">
            {COVERAGE_PILLS.map((pill) => (
              <li
                key={pill.key}
                data-testid="opportunities-coverage-pill"
                data-key={pill.key}
                className="inline-flex items-center gap-1 rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] text-slate-700"
              >
                <span>{pill.label}</span>
                <span className="font-semibold text-slate-900 tabular-nums">
                  {formatCount(result.coverage[pill.key])}
                </span>
              </li>
            ))}
          </ul>
        )}
      </section>

      {query.isPending && isAuthenticated && !error && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Scoring opportunities...
        </p>
      )}

      {scorerUnavailable && error && <ScorerUnavailable message={error.message} />}

      {showInlineError && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(error)}</span>
        </div>
      )}

      {result && !scorerUnavailable && (
        <>
          {result.meta.degraded && (
            <div
              data-testid="opportunities-degraded"
              className="flex flex-wrap items-center gap-2 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
            >
              <span className="inline-flex items-center rounded-full border border-amber-400 bg-white px-2 py-0.5 text-[11px] font-semibold">
                Degraded (Local Fallback)
              </span>
              <span>
                The configured remote scorer failed, so the local baseline (
                <span className="font-mono">{result.meta.provider_version}</span>) scored these
                pages. Degraded results are never cached.
              </span>
            </div>
          )}
          {(result.scoring.engagement_fallback || result.scoring.score_data_limited) && (
            <div className="flex flex-wrap items-center gap-2 text-xs text-slate-700">
              {result.scoring.engagement_fallback && (
                <span
                  data-testid="opportunities-engagement-fallback"
                  title={
                    result.scoring.ga4_connected
                      ? 'Every joined page had zero key events, so Business Value uses the GA4 engagement rate.'
                      : 'GA4 is not connected, so Business Value uses Search Console engagement signals.'
                  }
                  className="inline-flex items-center rounded-full border border-sky-300 bg-sky-50 px-2 py-0.5 text-[11px] font-semibold text-sky-900"
                >
                  Engagement Fallback
                </span>
              )}
              {result.scoring.score_data_limited && (
                <span
                  data-testid="opportunities-score-data-limited"
                  className="inline-flex items-center rounded-full border border-amber-300 bg-amber-50 px-2 py-0.5 text-[11px] font-semibold text-amber-900"
                >
                  Score data limited: GA4 reported thresholding, sampling or restricted metrics
                </span>
              )}
            </div>
          )}
          {result.warnings.map((warning) => (
            <div
              key={warning}
              data-testid="opportunities-warning"
              data-warning={warning}
              className="rounded-lg border border-sky-200 bg-sky-50 px-4 py-3 text-xs text-sky-900"
            >
              <span className="font-mono font-semibold">{warning}</span>
              {WARNING_TEXT[warning] && <span>: {WARNING_TEXT[warning]}</span>}
            </div>
          ))}
          {truncatedParts(result).length > 0 && (
            <div
              data-testid="opportunities-truncated"
              className="rounded-lg border border-slate-300 bg-slate-50 px-4 py-3 text-xs text-slate-700"
            >
              Results were truncated ({truncatedParts(result).join(', ')}). Lower-ranked pages may be
              missing from this leaderboard.
            </div>
          )}
          <Leaderboard
            result={result}
            onInspect={(url) => setDetailTarget({ dimension: 'page', key: url, inspectOnOpen: true })}
          />
        </>
      )}

      <DetailInspectDrawer
        projectId={projectId}
        filter={OPPORTUNITY_DETAIL_FILTER}
        target={detailTarget}
        showPosition
        onClose={() => setDetailTarget(null)}
      />
    </div>
  );
}
