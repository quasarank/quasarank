import { AlertTriangle, ChartLine } from 'lucide-react';
import { useState } from 'react';
import { SafeExternalLink } from '../../components/SafeExternalLink';
import { MISSING, formatCount, formatCtr, formatPosition } from '../first-party/format';
import type { SearchCard as SearchCardData, SearchSummary } from './api';
import { CardEmptyState, CardShell, Kpi, isCardEmpty } from './CardShell';

type SearchTab = 'striking' | 'emerging';

const TABS: ReadonlyArray<{ id: SearchTab; label: string }> = [
  { id: 'striking', label: 'Top Striking Distance (Pos 5-20)' },
  { id: 'emerging', label: 'Emerging Queries' },
];

function SearchTables({ summary }: { summary: SearchSummary }) {
  const [tab, setTab] = useState<SearchTab>('striking');
  const { gsc } = summary;
  return (
    <div>
      <div role="tablist" aria-label="Search opportunities" className="flex gap-1 border-b border-slate-200">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            role="tab"
            aria-selected={tab === t.id}
            onClick={() => setTab(t.id)}
            className={[
              '-mb-px border-b-2 px-2.5 py-1.5 text-xs font-medium',
              tab === t.id
                ? 'border-slate-900 text-slate-900'
                : 'border-transparent text-slate-500 hover:text-slate-800',
            ].join(' ')}
          >
            {t.label}
          </button>
        ))}
      </div>
      {tab === 'striking' ? (
        gsc.striking_distance.length === 0 ? (
          <p className="py-3 text-xs text-slate-500">No queries at positions 5-20 in this window.</p>
        ) : (
          <ul className="divide-y divide-slate-100">
            {gsc.striking_distance.map((item) => (
              <li key={`${item.query}|${item.page}`} className="flex items-start justify-between gap-3 py-2 text-xs">
                <div className="min-w-0">
                  <p className="truncate font-medium text-slate-900">{item.query}</p>
                  <SafeExternalLink
                    url={item.page}
                    label={item.page}
                    className="block truncate text-slate-500 hover:text-slate-800"
                  />
                </div>
                <span className="shrink-0 text-slate-600 tabular-nums">
                  Pos {formatPosition(item.position)} · {formatCount(item.impressions)} impr.
                </span>
              </li>
            ))}
          </ul>
        )
      ) : gsc.emerging_queries.length === 0 ? (
        <p className="py-3 text-xs text-slate-500">No emerging queries in the last 7 days.</p>
      ) : (
        <ul className="divide-y divide-slate-100">
          {gsc.emerging_queries.map((item) => (
            <li key={item.query} className="flex items-center justify-between gap-3 py-2 text-xs">
              <span className="truncate font-medium text-slate-900">{item.query}</span>
              <span className="shrink-0 text-slate-600 tabular-nums">{formatCount(item.impressions)} impr.</span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function SearchCard({ projectId, card }: { projectId: string; card: SearchCardData }) {
  const data = card.data;
  const integrationsHref = `/projects/${projectId}/integrations`;
  const notConfigured = card.status === 'not_configured' || (data !== null && !data.gsc.connected && !data.ga4.connected);
  return (
    <CardShell
      section="search"
      title="Search Performance"
      icon={<ChartLine className="h-4 w-4 text-slate-700" aria-hidden="true" />}
      card={card}
      href={`/projects/${projectId}/search-performance`}
      hrefLabel="Open Search Performance"
    >
      {notConfigured ? (
        <CardEmptyState
          message="Connect Google Search Console and GA4 to see clicks, impressions and organic sessions."
          actionLabel="Connect GSC / GA4"
          actionHref={integrationsHref}
        />
      ) : isCardEmpty(card, data !== null) || !data ? (
        card.status !== 'error' && (
          <CardEmptyState
            message="No Search Console data for this window yet."
            actionLabel="Open Integrations"
            actionHref={integrationsHref}
          />
        )
      ) : (
        <div className="space-y-4">
          <dl className="grid grid-cols-2 gap-2 sm:grid-cols-3">
            <Kpi label={`Clicks (${data.gsc.window_days}d)`} value={data.gsc.connected ? formatCount(data.gsc.clicks) : MISSING} />
            <Kpi label="Impressions" value={data.gsc.connected ? formatCount(data.gsc.impressions) : MISSING} />
            <Kpi label="CTR" value={data.gsc.connected ? formatCtr(data.gsc.ctr) : MISSING} />
            <Kpi label="Avg. Position" value={data.gsc.connected ? formatPosition(data.gsc.avg_position) : MISSING} />
            <Kpi
              label="GA4 Organic Sessions"
              value={data.ga4.connected ? formatCount(data.ga4.organic_sessions) : 'Not connected'}
            />
            <Kpi label="Key Events" value={data.ga4.connected ? formatCount(data.ga4.key_events) : 'Not connected'} />
          </dl>
          {data.gsc.baseline_truncated && (
            <p className="flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>Baseline exceeded 25,000 queries; emerging queries are hidden.</span>
            </p>
          )}
          {data.gsc.connected && <SearchTables summary={data} />}
        </div>
      )}
    </CardShell>
  );
}
