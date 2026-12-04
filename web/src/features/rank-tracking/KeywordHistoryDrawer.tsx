import * as Dialog from '@radix-ui/react-dialog';
import { AlertCircle, Loader2, X } from 'lucide-react';
import type { RankKeywordHistory } from '../../lib/api';
import { safeExternalHref } from '../../lib/url';
import { tableCellClass, tableHeaderCellClass } from '../first-party/format';
import { DASH, formatUtc, rankErrorCopy } from './rankFormat';
import { useRankKeywordHistory } from './useRankTracking';

const HISTORY_DAYS = 365;
const chartWidth = 480;
const chartHeight = 140;
const pad = 14;
const DEVICE_STROKES: Readonly<Record<string, string>> = { desktop: '#0f172a', mobile: '#2563eb' };

function PositionChart({ points }: { points: RankKeywordHistory['points'] }) {
  const ranked = points.filter((p) => p.position !== null);
  if (ranked.length === 0) {
    return <p className="py-6 text-center text-sm text-slate-500">Not ranked in this period.</p>;
  }
  const times = points.map((p) => Date.parse(p.checked_at));
  const minT = Math.min(...times);
  const spanT = Math.max(1, Math.max(...times) - minT);
  const maxPos = Math.max(10, ...ranked.map((p) => p.position ?? 0));
  const x = (t: number) => pad + ((t - minT) / spanT) * (chartWidth - pad * 2);
  // Position 1 sits at the top.
  const y = (pos: number) => pad + ((pos - 1) / Math.max(1, maxPos - 1)) * (chartHeight - pad * 2);
  const devices = [...new Set(ranked.map((p) => p.device))];

  return (
    <svg
      viewBox={`0 0 ${chartWidth} ${chartHeight}`}
      role="img"
      aria-label="Keyword position history chart"
      className="h-36 w-full"
    >
      {devices.map((device) => {
        const pts = ranked
          .filter((p) => p.device === device)
          .map((p) => `${x(Date.parse(p.checked_at))},${y(p.position ?? 1)}`);
        return (
          <polyline
            key={device}
            fill="none"
            stroke={DEVICE_STROKES[device] ?? '#64748b'}
            strokeWidth="2"
            points={pts.join(' ')}
          />
        );
      })}
    </svg>
  );
}

interface KeywordHistoryDrawerProps {
  projectId: string;
  configId: string;
  /** keyword is null when the text is unknown locally, e.g. a removed keyword opened by direct link. */
  keyword: { id: string; keyword: string | null } | null;
  onClose: () => void;
}

/**
 * The drawer plotting one keyword's position history. It opens from a table row, a
 * matrix row header or a direct `?keyword=<id>` link; the history route serves the
 * preserved snapshots of removed keywords too.
 */
export function KeywordHistoryDrawer({ projectId, configId, keyword, onClose }: KeywordHistoryDrawerProps) {
  const historyQuery = useRankKeywordHistory(projectId, configId, keyword?.id ?? null, HISTORY_DAYS);
  const points = historyQuery.data?.points ?? [];

  return (
    <Dialog.Root
      open={keyword !== null}
      onOpenChange={(open) => {
        if (!open) {
          onClose();
        }
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40" />
        <Dialog.Content className="fixed top-0 right-0 z-50 h-full w-full max-w-xl overflow-y-auto border-l border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          <div className="flex items-start justify-between gap-4">
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                {keyword?.keyword ? `Position history: ${keyword.keyword}` : 'Keyword history'}
              </Dialog.Title>
              <Dialog.Description className="mt-1 text-sm text-slate-600">
                Finished checks over the last {HISTORY_DAYS} days.
                {keyword !== null && keyword.keyword === null &&
                  ' This keyword is not tracked any more; its past snapshots are kept.'}
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close"
                className="rounded-md p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>

          {historyQuery.isLoading && (
            <p className="mt-6 flex items-center gap-2 text-sm text-slate-500">
              <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
              Loading history...
            </p>
          )}
          {historyQuery.isError && (
            <p role="alert" className="mt-6 flex items-start gap-2 text-xs text-red-700">
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              {rankErrorCopy(historyQuery.error, 'load')}
            </p>
          )}
          {historyQuery.data && points.length === 0 && (
            <p className="mt-6 text-sm text-slate-500">No finished checks for this keyword yet.</p>
          )}
          {points.length > 0 && (
            <div className="mt-5 space-y-4">
              <PositionChart points={points} />
              <table aria-label="Keyword position history" className="min-w-full divide-y divide-slate-200 text-left">
                <thead>
                  <tr>
                    <th scope="col" className={tableHeaderCellClass}>Checked</th>
                    <th scope="col" className={tableHeaderCellClass}>Device</th>
                    <th scope="col" className={tableHeaderCellClass}>Position</th>
                    <th scope="col" className={tableHeaderCellClass}>Landing page</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-100">
                  {[...points].reverse().map((p) => {
                    const href = safeExternalHref(p.url);
                    return (
                      <tr key={`${p.device}:${p.checked_at}`}>
                        <td className={tableCellClass}>{formatUtc(p.checked_at)}</td>
                        <td className={tableCellClass}>{p.device}</td>
                        <td className={tableCellClass}>{p.position ?? DASH}</td>
                        <td className={`${tableCellClass} max-w-56 truncate`}>
                          {href ? (
                            <a href={href} target="_blank" rel="noopener noreferrer" className="text-blue-700 hover:underline">
                              {p.url}
                            </a>
                          ) : (
                            (p.url ?? DASH)
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
