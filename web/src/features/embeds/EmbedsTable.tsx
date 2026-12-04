import { Ban } from 'lucide-react';
import { tableCellClass, tableHeaderCellClass } from '../first-party/format';
import { formatDateTime } from '../reports/reportsUtils';
import type { EmbedView, EmbedWidgetType } from './api';

export const WIDGET_LABELS: Record<EmbedWidgetType, string> = {
  serp_results: 'SERP Results',
  search_console_performance: 'Search Console Performance',
  rank_overview: 'Rank Overview',
};

interface EmbedsTableProps {
  embeds: EmbedView[];
  onRevoke: (embed: EmbedView) => void;
}

/** Embed metadata only: list responses never carry a token. */
export function EmbedsTable({ embeds, onRevoke }: EmbedsTableProps) {
  return (
    <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
      <table aria-label="Embeds" className="min-w-full divide-y divide-slate-200">
        <thead className="bg-slate-50">
          <tr>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Title
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Widget Type
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Status
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Created
            </th>
            <th scope="col" className={tableHeaderCellClass}>
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100">
          {embeds.map((embed) => {
            const active = embed.status === 'active';
            return (
              <tr key={embed.id}>
                <td className={`${tableCellClass} font-medium text-slate-900`}>{embed.title}</td>
                <td className={tableCellClass}>{WIDGET_LABELS[embed.widget_type]}</td>
                <td className={tableCellClass}>
                  <span
                    className={[
                      'rounded-full px-2 py-0.5 text-[11px] font-medium',
                      active ? 'bg-emerald-50 text-emerald-700' : 'bg-slate-100 text-slate-600',
                    ].join(' ')}
                  >
                    {active ? 'Active' : 'Revoked'}
                  </span>
                </td>
                <td className={tableCellClass}>{formatDateTime(embed.created_at)}</td>
                <td className={`${tableCellClass} text-right`}>
                  {active && (
                    <button
                      type="button"
                      onClick={() => onRevoke(embed)}
                      aria-label={`Revoke ${embed.title}`}
                      className="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-red-700 hover:bg-red-50"
                    >
                      <Ban className="h-3.5 w-3.5" aria-hidden="true" />
                      Revoke
                    </button>
                  )}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
