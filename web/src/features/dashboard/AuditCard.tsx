import { FileSearch } from 'lucide-react';
import { formatCount } from '../first-party/format';
import type { AuditCard as AuditCardData } from './api';
import { CardEmptyState, CardShell, isCardEmpty } from './CardShell';

function HealthRing({ score }: { score: number | null }) {
  const radius = 26;
  const circumference = 2 * Math.PI * radius;
  const value = score ?? 0;
  const color = value >= 80 ? 'stroke-emerald-500' : value >= 50 ? 'stroke-amber-500' : 'stroke-red-500';
  return (
    <div className="relative h-16 w-16 shrink-0" aria-label={`Health score ${score ?? 'not available'}`}>
      <svg viewBox="0 0 64 64" className="h-16 w-16 -rotate-90" aria-hidden="true">
        <circle cx="32" cy="32" r={radius} className="fill-none stroke-slate-100" strokeWidth="6" />
        {score !== null && (
          <circle
            cx="32"
            cy="32"
            r={radius}
            className={`fill-none ${color}`}
            strokeWidth="6"
            strokeLinecap="round"
            strokeDasharray={circumference}
            strokeDashoffset={circumference * (1 - value / 100)}
          />
        )}
      </svg>
      <span className="absolute inset-0 flex items-center justify-center text-base font-semibold text-slate-900 tabular-nums">
        {score === null ? '-' : String(score)}
      </span>
    </div>
  );
}

const SEVERITY_CLASS: Record<string, string> = {
  critical: 'bg-red-50 text-red-700',
  warning: 'bg-amber-50 text-amber-800',
  info: 'bg-sky-50 text-sky-700',
};

export function AuditCard({ projectId, card }: { projectId: string; card: AuditCardData }) {
  const data = card.data;
  const auditsHref = `/projects/${projectId}/audits`;
  return (
    <CardShell
      section="audit"
      title="Site Health"
      icon={<FileSearch className="h-4 w-4 text-slate-700" aria-hidden="true" />}
      card={card}
      href={data ? `${auditsHref}/${data.audit_id}` : auditsHref}
      hrefLabel="Open Site Audit"
    >
      {isCardEmpty(card, data !== null) || !data ? (
        card.status !== 'error' && (
          <CardEmptyState
            message="No completed site audit for this project yet."
            actionLabel="Run your first audit"
            actionHref={auditsHref}
          />
        )
      ) : (
        <div className="space-y-4">
          <div className="flex items-center gap-4">
            <HealthRing score={data.health_score} />
            <div className="space-y-1 text-xs text-slate-600">
              <p>
                <span className="font-semibold text-slate-900 tabular-nums">
                  {formatCount(data.pages_crawled)} / {formatCount(data.pages_total)}
                </span>{' '}
                pages crawled
              </p>
              <p className="flex flex-wrap gap-1.5">
                <span className="rounded-full bg-red-50 px-2 py-0.5 font-medium text-red-700">
                  Critical {formatCount(data.critical_count)}
                </span>
                <span className="rounded-full bg-amber-50 px-2 py-0.5 font-medium text-amber-800">
                  Warning {formatCount(data.warning_count)}
                </span>
                <span className="rounded-full bg-sky-50 px-2 py-0.5 font-medium text-sky-700">
                  Info {formatCount(data.info_count)}
                </span>
              </p>
            </div>
          </div>
          {data.top_issues.length > 0 && (
            <div>
              <h4 className="text-[11px] font-medium tracking-wide text-slate-500 uppercase">Top issues</h4>
              <ul className="mt-1.5 space-y-1">
                {data.top_issues.slice(0, 3).map((issue) => (
                  <li key={issue.issue_type} className="flex items-center justify-between gap-2 text-xs">
                    <span className="flex items-center gap-1.5">
                      <span
                        className={`rounded px-1.5 py-0.5 text-[10px] font-medium ${SEVERITY_CLASS[issue.severity] ?? 'bg-slate-100 text-slate-700'}`}
                      >
                        {issue.severity}
                      </span>
                      <span className="font-mono text-slate-800">{issue.issue_type}</span>
                    </span>
                    <span className="text-slate-500 tabular-nums">{formatCount(issue.affected_pages)} pages</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}
    </CardShell>
  );
}
