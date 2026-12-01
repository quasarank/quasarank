import { ExternalLink, Loader2, ShieldAlert } from 'lucide-react';
import type {
  AIVisBrandSummary,
  AIVisSourceGroupBy,
  AIVisSourceOwnership,
  AIVisSourcesResponse,
} from '../../lib/api';
import { formatEngineLabel, isSafeHttpUrl } from './AnswerEvidenceDrawer';

function formatRate(value: number | null): string {
  if (value === null) {
    return '—';
  }
  return `${value.toFixed(1)}%`;
}

function formatPosition(value: number | null): string {
  if (value === null) {
    return '—';
  }
  return `#${value.toFixed(1)}`;
}

export interface CompetitorsTabProps {
  summaries: AIVisBrandSummary[];
  competitorGap: boolean;
  onCompetitorGapChange: (next: boolean) => void;
  isLoading: boolean;
}

export function CompetitorsTab({
  summaries,
  competitorGap,
  onCompetitorGapChange,
  isLoading,
}: CompetitorsTabProps) {
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="text-sm font-semibold text-slate-900">Brand &amp; Competitor Comparison</h3>
          <p className="text-xs text-slate-500">
            Visibility rates computed strictly across answered observations.
          </p>
        </div>

        <label className="inline-flex cursor-pointer items-center gap-2 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-medium text-slate-700">
          <input
            type="checkbox"
            checked={competitorGap}
            onChange={(e) => onCompetitorGapChange(e.target.checked)}
            className="h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
          />
          <span>Competitor Gap Only</span>
        </label>
      </div>

      {isLoading ? (
        <div className="flex items-center justify-center gap-2 py-8 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          <span>Loading brand summary...</span>
        </div>
      ) : summaries.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-slate-50 p-8 text-center text-sm text-slate-500">
          No answered brand observations match the current filter.
        </div>
      ) : (
        <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white">
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50 text-slate-500">
              <tr>
                <th className="px-4 py-2.5 font-medium">Brand</th>
                <th className="px-4 py-2.5 font-medium">Answers</th>
                <th className="px-4 py-2.5 font-medium">Mention Rate</th>
                <th className="px-4 py-2.5 font-medium">Citation Rate</th>
                <th className="px-4 py-2.5 font-medium">Avg First-Mention Rank</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-100 text-slate-800">
              {summaries.map((summary) => (
                <tr key={`${summary.brand_domain}-${summary.brand_name}`}>
                  <td className="px-4 py-3">
                    <div className="flex items-center gap-2">
                      <span className="font-semibold text-slate-900">{summary.brand_name}</span>
                      {summary.is_target_brand && (
                        <span className="rounded-full bg-slate-900 px-2 py-0.5 text-[10px] font-semibold text-white">
                          You
                        </span>
                      )}
                    </div>
                    <p className="mt-0.5 font-mono text-[11px] text-slate-500">
                      {summary.brand_domain}
                    </p>
                  </td>
                  <td className="px-4 py-3 font-mono">{summary.answers}</td>
                  <td className="px-4 py-3 font-mono">
                    {formatRate(summary.mention_rate)}{' '}
                    <span className="text-slate-400">({summary.mentions})</span>
                  </td>
                  <td className="px-4 py-3 font-mono">
                    {formatRate(summary.citation_rate)}{' '}
                    <span className="text-slate-400">({summary.citations})</span>
                  </td>
                  <td className="px-4 py-3 font-mono">{formatPosition(summary.avg_position)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

const OWNERSHIP_OPTIONS: readonly { value: AIVisSourceOwnership; label: string }[] = [
  { value: 'all', label: 'All' },
  { value: 'own', label: 'Own' },
  { value: 'competitor', label: 'Competitor' },
  { value: 'other', label: 'Other' },
];

export interface CitationsTabProps {
  sources: AIVisSourcesResponse | undefined;
  groupBy: AIVisSourceGroupBy;
  onGroupByChange: (next: AIVisSourceGroupBy) => void;
  ownership: AIVisSourceOwnership;
  onOwnershipChange: (next: AIVisSourceOwnership) => void;
  isLoading: boolean;
  error: Error | null;
}

export function CitationsTab({
  sources,
  groupBy,
  onGroupByChange,
  ownership,
  onOwnershipChange,
  isLoading,
  error,
}: CitationsTabProps) {
  const rows = sources?.rows ?? [];

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div
          role="group"
          aria-label="Group citations by"
          className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
        >
          <button
            type="button"
            aria-pressed={groupBy === 'url'}
            onClick={() => onGroupByChange('url')}
            className={[
              'rounded-md px-3 py-1 text-xs font-medium',
              groupBy === 'url' ? 'bg-slate-900 text-white' : 'text-slate-600 hover:text-slate-900',
            ].join(' ')}
          >
            Group by URL
          </button>
          <button
            type="button"
            aria-pressed={groupBy === 'domain'}
            onClick={() => onGroupByChange('domain')}
            className={[
              'rounded-md px-3 py-1 text-xs font-medium',
              groupBy === 'domain'
                ? 'bg-slate-900 text-white'
                : 'text-slate-600 hover:text-slate-900',
            ].join(' ')}
          >
            Group by Domain
          </button>
        </div>

        <div
          role="group"
          aria-label="Citation ownership filter"
          className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
        >
          {OWNERSHIP_OPTIONS.map((opt) => (
            <button
              key={opt.value}
              type="button"
              aria-pressed={ownership === opt.value}
              onClick={() => onOwnershipChange(opt.value)}
              className={[
                'rounded-md px-2.5 py-1 text-xs font-medium',
                ownership === opt.value
                  ? 'bg-slate-900 text-white'
                  : 'text-slate-600 hover:text-slate-900',
              ].join(' ')}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      {error && (
        <div
          role="alert"
          className="rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-700"
        >
          {error.message}
        </div>
      )}

      {isLoading ? (
        <div className="flex items-center justify-center gap-2 py-8 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          <span>Loading cited sources...</span>
        </div>
      ) : rows.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-slate-50 p-8 text-center text-sm text-slate-500">
          No cited sources match the selected filter.
        </div>
      ) : (
        <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white">
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50 text-slate-500">
              <tr>
                <th className="px-4 py-2.5 font-medium">
                  {groupBy === 'domain' ? 'Domain' : 'Cited Source'}
                </th>
                <th className="px-4 py-2.5 font-medium">Ownership</th>
                <th className="px-4 py-2.5 font-medium">Answers</th>
                <th className="px-4 py-2.5 font-medium">Prompts</th>
                <th className="px-4 py-2.5 font-medium">Engines</th>
                <th className="px-4 py-2.5 font-medium">Avg Rank</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-100 text-slate-800">
              {rows.map((row, idx) => {
                const rawUrl = row.url ?? null;
                const safeLink = rawUrl !== null && isSafeHttpUrl(rawUrl);
                const label = row.title?.trim() || rawUrl || row.domain;
                return (
                  <tr key={`${row.domain}-${rawUrl ?? idx}`}>
                    <td className="max-w-md px-4 py-3">
                      {groupBy === 'url' && rawUrl !== null ? (
                        safeLink ? (
                          <a
                            href={rawUrl}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="inline-flex items-center gap-1 break-all font-medium text-blue-700 hover:underline"
                          >
                            <span>{label}</span>
                            <ExternalLink className="h-3 w-3 shrink-0" aria-hidden="true" />
                          </a>
                        ) : (
                          <div className="space-y-1">
                            <span className="block break-all font-medium text-slate-700">
                              {label}
                            </span>
                            <span className="inline-flex items-center gap-1 rounded bg-red-50 px-1.5 py-0.5 text-[10px] font-semibold text-red-700">
                              <ShieldAlert className="h-3 w-3" aria-hidden="true" />
                              <span>Blocked unsafe URL</span>
                            </span>
                          </div>
                        )
                      ) : (
                        <span className="font-mono font-medium text-slate-900">{row.domain}</span>
                      )}
                      {groupBy === 'url' && (
                        <p className="mt-0.5 font-mono text-[11px] text-slate-500">{row.domain}</p>
                      )}
                    </td>
                    <td className="px-4 py-3">
                      <span className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium capitalize text-slate-700">
                        {row.ownership}
                      </span>
                    </td>
                    <td className="px-4 py-3 font-mono">{row.answer_count}</td>
                    <td className="px-4 py-3 font-mono">{row.prompt_count}</td>
                    <td className="px-4 py-3">
                      <div className="flex flex-wrap gap-1">
                        {Object.entries(row.engine_counts).map(([eng, count]) => (
                          <span
                            key={eng}
                            className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-700"
                          >
                            {formatEngineLabel(eng)}: {count}
                          </span>
                        ))}
                      </div>
                    </td>
                    <td className="px-4 py-3 font-mono">#{row.avg_rank.toFixed(1)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
