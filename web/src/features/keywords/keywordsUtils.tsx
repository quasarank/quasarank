import {
  TAG_COLOR_PALETTE,
  type KeywordResearchRow,
  type MonthlySearchPoint,
  type SavedKeywordRow,
  type TagColor,
} from '../../lib/api';

export { safeExternalHref } from '../../lib/url';

export const EM_DASH = '\u2014';

export function javaHash31(s: string): number {
  let h = 0;
  for (let i = 0; i < s.length; i += 1) {
    h = (Math.imul(h, 31) + s.charCodeAt(i)) | 0;
  }
  return h;
}

export function deterministicTagColor(tagId: string): TagColor {
  const idx = Math.abs(javaHash31(tagId)) % TAG_COLOR_PALETTE.length;
  return TAG_COLOR_PALETTE[idx] ?? 'slate';
}

export function resolveTagColor(tagId: string, color: TagColor | null | undefined): TagColor {
  return color ?? deterministicTagColor(tagId);
}

export const TAG_COLOR_BADGE_CLASSES: Readonly<Record<TagColor, string>> = {
  slate: 'bg-slate-100 text-slate-700 ring-slate-500/20',
  rose: 'bg-rose-50 text-rose-700 ring-rose-600/20',
  amber: 'bg-amber-50 text-amber-800 ring-amber-600/20',
  lime: 'bg-lime-50 text-lime-800 ring-lime-600/20',
  emerald: 'bg-emerald-50 text-emerald-700 ring-emerald-600/20',
  sky: 'bg-sky-50 text-sky-700 ring-sky-600/20',
  violet: 'bg-violet-50 text-violet-700 ring-violet-600/20',
  fuchsia: 'bg-fuchsia-50 text-fuchsia-700 ring-fuchsia-600/20',
};

export const TAG_COLOR_SWATCH_CLASSES: Readonly<Record<TagColor, string>> = {
  slate: 'bg-slate-500',
  rose: 'bg-rose-500',
  amber: 'bg-amber-500',
  lime: 'bg-lime-500',
  emerald: 'bg-emerald-500',
  sky: 'bg-sky-500',
  violet: 'bg-violet-500',
  fuchsia: 'bg-fuchsia-500',
};

export function formatDisplayLocationName(raw: string | null | undefined): string {
  if (!raw) {
    return '';
  }
  return raw
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0)
    .join(', ');
}

export function formatVolume(val: number | null | undefined): string {
  if (val === null || val === undefined) {
    return EM_DASH;
  }
  return val.toLocaleString('en-US');
}

export function formatCpc(val: number | null | undefined): string {
  if (val === null || val === undefined) {
    return EM_DASH;
  }
  return `$${val.toFixed(2)}`;
}

export function formatCompetition(val: number | null | undefined): string {
  if (val === null || val === undefined) {
    return EM_DASH;
  }
  return val.toFixed(2);
}

export function formatUsd(val: number): string {
  if (val === 0) {
    return '$0.00';
  }
  if (val < 0.1) {
    return `$${val.toFixed(4)}`;
  }
  if (val < 1) {
    return `$${val.toFixed(3)}`;
  }
  return `$${val.toFixed(2)}`;
}

export function kdBadgeClass(kd: number | null | undefined): string {
  if (kd === null || kd === undefined) {
    return 'bg-slate-100 text-slate-500 ring-slate-400/20';
  }
  if (kd <= 29) {
    return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
  }
  if (kd <= 59) {
    return 'bg-amber-50 text-amber-800 ring-amber-600/20';
  }
  return 'bg-rose-50 text-rose-700 ring-rose-600/20';
}

export function intentBadgeClass(intent: string | null | undefined): string {
  switch (intent) {
    case 'informational':
      return 'bg-sky-50 text-sky-700 ring-sky-600/20';
    case 'commercial':
      return 'bg-violet-50 text-violet-700 ring-violet-600/20';
    case 'transactional':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
    case 'navigational':
      return 'bg-amber-50 text-amber-800 ring-amber-600/20';
    default:
      return 'bg-slate-100 text-slate-600 ring-slate-500/20';
  }
}

export function parseCsvTermList(raw: string): string[] {
  return raw
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0);
}

export function parseOptionalInt(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed) {
    return undefined;
  }
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) {
    return undefined;
  }
  return n;
}

export function parseOptionalFloat(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed) {
    return undefined;
  }
  const n = Number(trimmed);
  if (!Number.isFinite(n) || n < 0) {
    return undefined;
  }
  return n;
}

function sanitizeCsvCell(raw: string): string {
  const clean = raw.replace(/\0/g, '');
  if (clean.length > 0 && /^[=+\-@\t\r\n]/.test(clean)) {
    return `'${clean}`;
  }
  return clean;
}

function escapeCsvCell(raw: string): string {
  const neutralized = sanitizeCsvCell(raw);
  if (/[",\r\n]/.test(neutralized)) {
    return `"${neutralized.replace(/"/g, '""')}"`;
  }
  return neutralized;
}

export function buildResearchCsv(
  rows: readonly KeywordResearchRow[],
  localizedLabel?: string,
): string {
  const area = localizedLabel?.trim();
  const headers = area
    ? [
        'Keyword',
        `Volume (${area})`,
        `CPC (${area})`,
        `Competition (${area})`,
        'Score',
        'Intent',
      ]
    : ['Keyword', 'Volume', 'CPC', 'Competition', 'Score', 'Intent'];

  const lines = [headers.map(escapeCsvCell).join(',')];
  for (const row of rows) {
    lines.push(
      [
        row.keyword,
        row.search_volume !== null ? String(row.search_volume) : '',
        row.cpc !== null ? row.cpc.toFixed(2) : '',
        row.competition !== null ? row.competition.toFixed(2) : '',
        row.keyword_difficulty !== null ? String(row.keyword_difficulty) : '',
        row.intent || 'unknown',
      ]
        .map(escapeCsvCell)
        .join(','),
    );
  }
  return `${lines.join('\n')}\n`;
}

export function buildSavedKeywordsCsv(rows: readonly SavedKeywordRow[]): string {
  const headers = [
    'Keyword',
    'Volume',
    'CPC',
    'Competition',
    'Score',
    'Intent',
    'Tags',
    'Fetched At',
  ];
  const lines = [headers.map(escapeCsvCell).join(',')];
  for (const row of rows) {
    const sortedTags = [...row.tags]
      .map((t) => t.name)
      .sort((a, b) => a.localeCompare(b))
      .join(', ');
    lines.push(
      [
        row.keyword,
        row.search_volume !== null ? String(row.search_volume) : '',
        row.cpc !== null ? row.cpc.toFixed(2) : '',
        row.competition !== null ? row.competition.toFixed(2) : '',
        row.keyword_difficulty !== null ? String(row.keyword_difficulty) : '',
        row.intent ?? '',
        sortedTags,
        row.fetched_at ?? '',
      ]
        .map(escapeCsvCell)
        .join(','),
    );
  }
  return `${lines.join('\n')}\n`;
}

export function triggerCsvDownload(csvText: string, filename: string): void {
  const blob = new Blob([csvText], { type: 'text/csv;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
  URL.revokeObjectURL(url);
}

export interface TrendSparklineProps {
  points: readonly MonthlySearchPoint[];
  keyword: string;
}

export function TrendSparkline({ points, keyword }: TrendSparklineProps) {
  if (!points || points.length === 0) {
    return <span className="text-xs text-slate-400">{EM_DASH}</span>;
  }

  const ordered = [...points]
    .sort((a, b) => (a.year !== b.year ? a.year - b.year : a.month - b.month))
    .slice(-12);

  const width = 84;
  const height = 24;
  const padX = 2;
  const padY = 3;
  const innerW = width - padX * 2;
  const innerH = height - padY * 2;

  const volumes = ordered.map((p) => Math.max(0, p.search_volume));
  const minVol = Math.min(...volumes);
  const maxVol = Math.max(...volumes);
  const span = maxVol - minVol;

  const coords = ordered.map((point, index) => {
    const x =
      ordered.length === 1
        ? width / 2
        : padX + (index / (ordered.length - 1)) * innerW;
    const normalized = span === 0 ? 0.5 : (Math.max(0, point.search_volume) - minVol) / span;
    const y = padY + innerH - normalized * innerH;
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  });

  const latest = ordered[ordered.length - 1];
  const label = `12-month volume trend for ${keyword}: min ${minVol.toLocaleString('en-US')}, max ${maxVol.toLocaleString('en-US')}`;

  return (
    <svg
      viewBox={`0 0 ${width} ${height}`}
      width={width}
      height={height}
      role="img"
      aria-label={label}
      className="inline-block overflow-visible text-slate-700"
    >
      <title>{label}</title>
      {ordered.length === 1 ? (
        <circle cx={width / 2} cy={height / 2} r={2.5} fill="currentColor" />
      ) : (
        <polyline
          fill="none"
          stroke="currentColor"
          strokeWidth={1.75}
          strokeLinecap="round"
          strokeLinejoin="round"
          points={coords.join(' ')}
        />
      )}
      {latest && ordered.length > 1 && (
        <circle
          cx={Number(coords[coords.length - 1]?.split(',')[0] ?? width - padX)}
          cy={Number(coords[coords.length - 1]?.split(',')[1] ?? height / 2)}
          r={2}
          className="fill-slate-900"
        />
      )}
    </svg>
  );
}
