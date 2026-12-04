import type { ReactNode } from 'react';
import type { WidgetHost, WidgetSnapshot } from './host';
import { safeHttpUrl } from './safeUrl';

// Small presentational pieces shared by the widget views. Every URL a user can
// open goes through safeHttpUrl and host.openLink; nothing renders an href.

export const buttonClass =
  'rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50';
export const primaryButtonClass =
  'rounded-md bg-slate-900 px-2.5 py-1 text-xs font-medium text-white hover:bg-slate-700 disabled:cursor-not-allowed disabled:opacity-50';
export const tableClass = 'w-full border-collapse text-left text-xs';
export const thClass = 'border-b border-slate-200 px-2 py-1.5 font-semibold text-slate-600';
export const tdClass = 'border-b border-slate-100 px-2 py-1.5 align-top text-slate-800';

/** "Open in Quasarank" from the forwarded meta url; hidden when absent or unsafe (m13). */
export function OpenInQuasarank({ host, snapshot }: { host: WidgetHost; snapshot: WidgetSnapshot }) {
  const url = safeHttpUrl(snapshot.meta?.url);
  if (url === null) {
    return null;
  }
  return (
    <button type="button" className={buttonClass} onClick={() => host.openLink(url)}>
      Open in Quasarank
    </button>
  );
}

/** A link-styled button for an external URL, or plain text when the URL is unsafe. */
export function LinkButton({
  host,
  url,
  label,
  ariaLabel,
}: {
  host: WidgetHost;
  url: string | null | undefined;
  label: ReactNode;
  ariaLabel: string;
}) {
  const safe = safeHttpUrl(url);
  if (safe === null) {
    return <span className="font-medium text-slate-900">{label}</span>;
  }
  return (
    <button
      type="button"
      className="text-left font-medium text-blue-700 underline-offset-2 hover:underline"
      aria-label={ariaLabel}
      onClick={() => host.openLink(safe)}
    >
      {label}
    </button>
  );
}

export function Notice({ children, tone = 'info' }: { children: ReactNode; tone?: 'info' | 'warn' }) {
  const cls =
    tone === 'warn'
      ? 'rounded-md border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900'
      : 'rounded-md border border-slate-200 bg-slate-50 px-3 py-2 text-xs text-slate-700';
  return (
    <p role="status" className={cls}>
      {children}
    </p>
  );
}

export function Unreadable() {
  return <Notice tone="warn">This result could not be displayed.</Notice>;
}

export function SelectionBar({
  count,
  onClear,
  children,
}: {
  count: number;
  onClear: () => void;
  children: ReactNode;
}) {
  if (count === 0) {
    return null;
  }
  return (
    <div className="flex flex-wrap items-center gap-2 rounded-md bg-slate-50 px-2 py-1.5 text-xs">
      <span className="font-medium text-slate-700">{count} selected</span>
      <button type="button" className={buttonClass} onClick={onClear}>
        Clear
      </button>
      {children}
    </div>
  );
}

export function formatNumber(value: unknown, digits = 0): string {
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    return '—';
  }
  return value.toLocaleString('en-US', { maximumFractionDigits: digits, minimumFractionDigits: 0 });
}

export function formatPercent(value: unknown): string {
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    return '—';
  }
  return `${(value * 100).toFixed(1)}%`;
}
