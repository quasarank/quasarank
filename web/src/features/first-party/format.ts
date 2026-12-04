// Display helpers for first-party metrics. A missing value (null position,
// unknown previous clicks, unscored row) always renders as MISSING, never as 0.

export const MISSING = '-';

export function formatCount(value: number | null | undefined): string {
  return value === null || value === undefined ? MISSING : value.toLocaleString('en-US');
}

export function formatCtr(value: number | null | undefined): string {
  return value === null || value === undefined ? MISSING : `${(value * 100).toFixed(2)}%`;
}

export function formatPosition(value: number | null | undefined): string {
  return value === null || value === undefined ? MISSING : value.toFixed(1);
}

export function formatSignedCount(value: number): string {
  const text = Math.abs(value).toLocaleString('en-US');
  return value > 0 ? `+${text}` : value < 0 ? `-${text}` : '0';
}

export function plural(count: number, singular: string, pluralForm = `${singular}s`): string {
  return `${count.toLocaleString('en-US')} ${count === 1 ? singular : pluralForm}`;
}

/** Splits a multi-line input into trimmed, non-empty, de-duplicated lines. */
export function parseUrlLines(text: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const line of text.split(/\r?\n/)) {
    const value = line.trim();
    if (value && !seen.has(value)) {
      seen.add(value);
      out.push(value);
    }
  }
  return out;
}

/** The badge for a Google connection's state (gsc or ga4 section of /google/status). */
export function googleAuthLabel(status: { connected: boolean; auth_status: string | null }): {
  label: string;
  className: string;
} {
  if (!status.connected) {
    return { label: 'Not connected', className: 'bg-slate-100 text-slate-600' };
  }
  switch (status.auth_status) {
    case 'requires_reconnect':
      return { label: 'Reconnect required', className: 'bg-amber-50 text-amber-800' };
    case 'api_disabled':
      return { label: 'API disabled', className: 'bg-red-50 text-red-700' };
    default:
      return { label: 'Connected', className: 'bg-emerald-50 text-emerald-700' };
  }
}

export const tableHeaderCellClass =
  'px-3 py-2 text-[11px] font-medium tracking-wider whitespace-nowrap text-slate-500 uppercase';
export const tableCellClass = 'px-3 py-2 text-xs whitespace-nowrap text-slate-700 tabular-nums';
export const primaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white shadow-xs hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50';
export const secondaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50';
export const cardClass = 'rounded-xl border border-slate-200 bg-white p-5 shadow-xs';
