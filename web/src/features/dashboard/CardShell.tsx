import { AlertCircle, Loader2 } from 'lucide-react';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import type { CardStatus, DashboardSection } from './api';

/** The envelope fields every card reads, independent of its payload type. */
interface CardEnvelopeView {
  status: CardStatus;
  stale: boolean;
  refresh_in_progress: boolean;
  refresh_error?: string;
  fetched_at?: string;
}

interface CardShellProps {
  section: DashboardSection;
  title: string;
  icon: ReactNode;
  card: CardEnvelopeView;
  /** Deep link into the domain tool behind this card. */
  href: string;
  hrefLabel: string;
  children: ReactNode;
}

export function isCardEmpty(card: CardEnvelopeView, hasData: boolean): boolean {
  return card.status === 'not_configured' || card.status === 'empty' || (!hasData && card.status !== 'error');
}

/**
 * The fault-isolated frame around one dashboard card: a header with the
 * card title, a Stale pill carrying refresh_error as its tooltip, and an
 * inline error when the card failed with nothing cached.
 */
export function CardShell({ section, title, icon, card, href, hrefLabel, children }: CardShellProps) {
  const stale = card.stale || card.status === 'stale';
  return (
    <section
      data-testid={`dashboard-card-${section}`}
      data-status={card.status}
      aria-label={title}
      className="flex flex-col gap-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
    >
      <header className="flex items-start justify-between gap-3">
        <div className="flex items-center gap-2">
          {icon}
          <h3 className="text-sm font-semibold text-slate-900">{title}</h3>
          {stale && (
            <span
              title={card.refresh_error ?? 'Showing the last successful data.'}
              className="rounded-full bg-amber-100 px-2 py-0.5 text-[11px] font-medium text-amber-800"
            >
              Stale
            </span>
          )}
          {card.refresh_in_progress && (
            <Loader2 className="h-3.5 w-3.5 animate-spin text-slate-400" aria-label="Refreshing" />
          )}
        </div>
        <Link to={href} className="text-xs font-medium text-slate-600 hover:text-slate-900">
          {hrefLabel}
        </Link>
      </header>
      {card.status === 'error' && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>{card.refresh_error ?? 'This card could not load. Try Refresh.'}</span>
        </p>
      )}
      {children}
    </section>
  );
}

/** The actionable empty state shared by the four cards. */
export function CardEmptyState({ message, actionLabel, actionHref }: { message: string; actionLabel: string; actionHref: string }) {
  return (
    <div className="rounded-lg border border-dashed border-slate-300 bg-slate-50 p-5 text-center">
      <p className="text-sm text-slate-600">{message}</p>
      <Link
        to={actionHref}
        className="mt-3 inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white shadow-xs hover:bg-slate-800"
      >
        {actionLabel}
      </Link>
    </div>
  );
}

/** One labelled KPI. */
export function Kpi({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className="rounded-lg bg-slate-50 px-3 py-2">
      <dt className="text-[11px] font-medium tracking-wide text-slate-500 uppercase">{label}</dt>
      <dd className="mt-0.5 text-lg font-semibold text-slate-900 tabular-nums">{value}</dd>
    </div>
  );
}
