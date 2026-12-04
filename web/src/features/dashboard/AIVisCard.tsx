import { AlertTriangle, ArrowDown, ArrowUp, Sparkles } from 'lucide-react';
import type { AIVisCard as AIVisCardData } from './api';
import { CardEmptyState, CardShell, Kpi, isCardEmpty } from './CardShell';

function formatRate(value: number | null): string {
  return value === null ? '-' : `${value.toFixed(1)}%`;
}

/**
 * A period-over-period arrow. Rendered only for a non-null change, which the
 * server reports only when comparison === "comparable" (the 90% coverage gate).
 */
function Delta({ change }: { change: number }) {
  const up = change >= 0;
  return (
    <span
      data-testid="aivis-delta"
      className={[
        'ml-1.5 inline-flex items-center gap-0.5 rounded-full px-1.5 py-0.5 text-[11px] font-medium',
        up ? 'bg-emerald-50 text-emerald-700' : 'bg-red-50 text-red-700',
      ].join(' ')}
    >
      {up ? <ArrowUp className="h-3 w-3" aria-hidden="true" /> : <ArrowDown className="h-3 w-3" aria-hidden="true" />}
      {up ? '+' : ''}
      {change.toFixed(1)} pp
    </span>
  );
}

export function AIVisCard({ projectId, card }: { projectId: string; card: AIVisCardData }) {
  const data = card.data;
  const href = `/projects/${projectId}/ai-visibility`;
  const comparable = data?.comparison === 'comparable';
  return (
    <CardShell
      section="ai_vis"
      title="AI Visibility (GEO)"
      icon={<Sparkles className="h-4 w-4 text-slate-700" aria-hidden="true" />}
      card={card}
      href={href}
      hrefLabel="Open AI Visibility"
    >
      {isCardEmpty(card, data !== null) || !data ? (
        card.status !== 'error' && (
          <CardEmptyState
            message="Track how AI answer engines mention and cite your brand."
            actionLabel="Set up AI visibility tracking"
            actionHref={href}
          />
        )
      ) : (
        <div className="space-y-3">
          <dl className="grid grid-cols-2 gap-2">
            <Kpi
              label="Mention Rate"
              value={
                <>
                  {formatRate(data.mention_rate)}
                  {comparable && data.mention_change !== null && <Delta change={data.mention_change} />}
                </>
              }
            />
            <Kpi
              label="Citation Rate"
              value={
                <>
                  {formatRate(data.citation_rate)}
                  {comparable && data.citation_change !== null && <Delta change={data.citation_change} />}
                </>
              }
            />
          </dl>
          {data.comparison === 'incomplete' && (
            <p
              data-testid="aivis-coverage-warning"
              className="flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800"
            >
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>
                Coverage is {data.coverage_pct.toFixed(1)}%, below the 90% needed to compare with the previous{' '}
                {data.days} days, so changes are hidden.
              </span>
            </p>
          )}
          <p className="text-[11px] text-slate-500">
            {data.days}-day matched cells
            {data.active_engines.length > 0 ? ` · ${data.active_engines.join(', ')}` : ''}
            {data.evaluator_degraded ? ' · evaluator degraded' : ''}
          </p>
        </div>
      )}
    </CardShell>
  );
}
