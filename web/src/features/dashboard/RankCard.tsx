import { TrendingUp } from 'lucide-react';
import { formatCount, formatPosition } from '../first-party/format';
import type { RankCard as RankCardData, RankMover } from './api';
import { CardEmptyState, CardShell, Kpi, isCardEmpty } from './CardShell';

function MoverList({ title, movers, tone }: { title: string; movers: RankMover[]; tone: 'up' | 'down' }) {
  return (
    <div>
      <h4 className="text-[11px] font-medium tracking-wide text-slate-500 uppercase">{title}</h4>
      {movers.length === 0 ? (
        <p className="mt-1 text-xs text-slate-500">None this week.</p>
      ) : (
        <ul className="mt-1.5 space-y-1">
          {movers.map((m) => (
            <li key={m.keyword} className="flex items-center justify-between gap-2 text-xs">
              <span className="truncate text-slate-800">{m.keyword}</span>
              <span
                className={[
                  'shrink-0 rounded-full px-2 py-0.5 font-medium tabular-nums',
                  tone === 'up' ? 'bg-emerald-50 text-emerald-700' : 'bg-red-50 text-red-700',
                ].join(' ')}
              >
                {m.delta > 0 ? `+${m.delta}` : String(m.delta)} ({m.previous} &rarr; {m.current})
              </span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function RankCard({ projectId, card }: { projectId: string; card: RankCardData }) {
  const data = card.data;
  const href = `/projects/${projectId}/rank-tracking`;
  return (
    <CardShell
      section="rank"
      title="Rank Tracking"
      icon={<TrendingUp className="h-4 w-4 text-slate-700" aria-hidden="true" />}
      card={card}
      href={href}
      hrefLabel="Open Rank Tracking"
    >
      {isCardEmpty(card, data !== null) || !data ? (
        card.status !== 'error' && (
          <CardEmptyState
            message="Track your keywords to see positions and weekly movers."
            actionLabel="Set up rank tracking"
            actionHref={href}
          />
        )
      ) : (
        <div className="space-y-4">
          <dl className="grid grid-cols-2 gap-2 sm:grid-cols-3">
            <Kpi label="Active trackers" value={formatCount(data.trackers_count)} />
            <Kpi label="Tracked keywords" value={formatCount(data.tracked_keywords_count)} />
            <Kpi label="Avg. Position" value={formatPosition(data.avg_position)} />
            <Kpi label="Top 3" value={formatCount(data.top_3)} />
            <Kpi label="Top 10" value={formatCount(data.top_10)} />
            <Kpi label="Top 20" value={formatCount(data.top_20)} />
          </dl>
          <div className="grid gap-4 sm:grid-cols-2">
            <MoverList title="Top Gainers (7d)" movers={data.top_gainers} tone="up" />
            <MoverList title="Top Losers (7d)" movers={data.top_losers} tone="down" />
          </div>
        </div>
      )}
    </CardShell>
  );
}
