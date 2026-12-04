import { Loader2 } from 'lucide-react';
import type { RankMatrix } from '../../lib/api';
import { tableCellClass, tableHeaderCellClass } from '../first-party/format';
import { DASH, formatUtcDate } from './rankFormat';

const MATRIX_RUN_LIMITS: readonly number[] = [12, 26];

interface RankTrackingHistoryMatrixProps {
  matrix: RankMatrix | undefined;
  loading: boolean;
  runLimit: number;
  onRunLimitChange: (limit: number) => void;
  /** Opens the keyword history drawer; works for removed keywords, whose snapshots survive. */
  onOpenHistory: (keyword: { id: string; keyword: string }) => void;
}

/**
 * Keywords x the last 12 or 26 finished checks. A checked cell without a
 * position is not ranked (the em dash); a cell the run never checked is a grey
 * "Not checked" cell, so the two are never confused.
 */
export function RankTrackingHistoryMatrix({
  matrix,
  loading,
  runLimit,
  onRunLimitChange,
  onOpenHistory,
}: RankTrackingHistoryMatrixProps) {
  const cells = new Map<string, { position: number | null; checked: boolean }>();
  for (const cell of matrix?.cells ?? []) {
    cells.set(`${cell.run_id}:${cell.keyword_id}`, cell);
  }

  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between gap-3">
        <p className="text-xs text-slate-500">
          {DASH} not ranked within the tracked depth · Not checked: the run has no reading for that
          keyword
        </p>
        <div
          role="group"
          aria-label="Matrix runs"
          className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
        >
          {MATRIX_RUN_LIMITS.map((limit) => (
            <button
              key={limit}
              type="button"
              aria-pressed={runLimit === limit}
              onClick={() => onRunLimitChange(limit)}
              className={[
                'rounded-md px-2.5 py-1 text-xs font-medium transition-colors',
                runLimit === limit
                  ? 'bg-slate-900 text-white shadow-xs'
                  : 'text-slate-600 hover:text-slate-900',
              ].join(' ')}
            >
              Last {limit}
            </button>
          ))}
        </div>
      </div>

      {loading && (
        <div className="flex items-center justify-center gap-2 py-8 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          <span>Loading history...</span>
        </div>
      )}

      {!loading && matrix && matrix.runs.length === 0 && (
        <p className="py-8 text-center text-sm text-slate-500">No finished checks yet.</p>
      )}

      {!loading && matrix && matrix.runs.length > 0 && (
        <div className="overflow-x-auto rounded-lg border border-slate-200">
          <table aria-label="Position history matrix" className="min-w-full divide-y divide-slate-200 text-left">
            <thead className="bg-slate-50">
              <tr>
                <th scope="col" className={tableHeaderCellClass}>
                  Keyword
                </th>
                {matrix.runs.map((run) => (
                  <th key={run.run_id} scope="col" className={tableHeaderCellClass}>
                    {formatUtcDate(run.checked_at)}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-100 bg-white">
              {matrix.keywords.map((kw) => (
                <tr key={kw.keyword_id}>
                  <th scope="row" className={`${tableCellClass} font-medium text-slate-900`}>
                    <button
                      type="button"
                      aria-label={`Show position history for ${kw.keyword}`}
                      onClick={() => onOpenHistory({ id: kw.keyword_id, keyword: kw.keyword })}
                      className="font-medium text-slate-900 hover:underline"
                    >
                      {kw.keyword}
                    </button>
                    {kw.removed && (
                      <span className="ml-1.5 rounded bg-slate-100 px-1 py-0.5 text-[10px] text-slate-500">
                        Removed
                      </span>
                    )}
                  </th>
                  {matrix.runs.map((run) => {
                    const cell = cells.get(`${run.run_id}:${kw.keyword_id}`);
                    if (!cell || !cell.checked) {
                      return (
                        <td
                          key={run.run_id}
                          title="This run did not check this keyword"
                          className={`${tableCellClass} bg-slate-100 text-slate-400`}
                        >
                          {cell ? 'Not checked' : ''}
                        </td>
                      );
                    }
                    if (cell.position === null) {
                      return (
                        <td key={run.run_id} title="Not ranked" className={`${tableCellClass} text-slate-400`}>
                          {DASH}
                        </td>
                      );
                    }
                    return (
                      <td key={run.run_id} className={`${tableCellClass} font-medium text-slate-900`}>
                        {cell.position}
                      </td>
                    );
                  })}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
