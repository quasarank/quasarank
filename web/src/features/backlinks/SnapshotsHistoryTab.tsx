import { useMutation } from '@tanstack/react-query';
import { AlertCircle, Calendar, Database, Info, Loader2 } from 'lucide-react';
import { useMemo, useState } from 'react';
import {
  fetchBacklinksHistory,
  type BacklinkSnapshot,
  type BacklinksHistoryRequest,
  type BacklinksHistoryResponse,
  type BacklinksScope,
} from '../../lib/api';
import {
  formatBacklinksApiError,
  formatBacklinksNumber,
  formatBacklinksTimestamp,
} from './backlinksValidation';

export interface SnapshotsHistoryTabProps {
  projectId: string;
  target: string;
  scope: BacklinksScope;
  targetValid: boolean;
  snapshots: readonly BacklinkSnapshot[];
  snapshotsLoading: boolean;
  snapshotsError: string | null;
}

function defaultDateRange(): { from: string; to: string } {
  const now = new Date();
  const yesterday = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - 1),
  );
  const yearAgo = new Date(
    Date.UTC(yesterday.getUTCFullYear() - 1, yesterday.getUTCMonth(), yesterday.getUTCDate()),
  );
  return {
    from: yearAgo.toISOString().slice(0, 10),
    to: yesterday.toISOString().slice(0, 10),
  };
}

function formatDeltaPair(added: number | null, lost: number | null): string {
  if (added === null && lost === null) {
    return 'N/A';
  }
  const plus = added !== null ? `+${formatBacklinksNumber(added)}` : '-';
  const minus = lost !== null ? `-${formatBacklinksNumber(lost)}` : '-';
  return `${plus} / ${minus}`;
}

export function SnapshotsHistoryTab({
  projectId,
  target,
  scope,
  targetValid,
  snapshots,
  snapshotsLoading,
  snapshotsError,
}: SnapshotsHistoryTabProps) {
  const defaults = useMemo(() => defaultDateRange(), []);
  const [domainFilter, setDomainFilter] = useState('');
  const [dateFrom, setDateFrom] = useState(defaults.from);
  const [dateTo, setDateTo] = useState(defaults.to);
  const [dateError, setDateError] = useState<string | null>(null);
  const [historyResult, setHistoryResult] = useState<BacklinksHistoryResponse | null>(null);
  const [loadedHistoryQuery, setLoadedHistoryQuery] = useState<{
    target: string;
    displayTarget: string;
    scope: BacklinksScope;
  } | null>(null);
  const [historyError, setHistoryError] = useState<{ code: string; message: string } | null>(null);

  const historySupported = scope === 'subdomains' || scope === 'domain';
  const isHistoryStale =
    loadedHistoryQuery !== null &&
    (target.trim() !== loadedHistoryQuery.target || scope !== loadedHistoryQuery.scope);

  const historyMutation = useMutation({
    mutationFn: (req: BacklinksHistoryRequest) => fetchBacklinksHistory(projectId, req),
    onSuccess: (data, req) => {
      setHistoryResult(data);
      setLoadedHistoryQuery({
        target: req.target,
        displayTarget: data.target || req.target,
        scope: data.scope,
      });
      setHistoryError(null);
    },
    onError: (err) => {
      setHistoryError(formatBacklinksApiError(err));
    },
  });

  const filteredSnapshots = useMemo(() => {
    const q = domainFilter.trim().toLowerCase();
    if (!q) {
      return snapshots;
    }
    return snapshots.filter((snap) => snap.domain.toLowerCase().includes(q));
  }, [snapshots, domainFilter]);

  function handleFetchHistory() {
    if (!historySupported || !targetValid || historyMutation.isPending) {
      return;
    }
    if (dateFrom && dateTo && dateFrom > dateTo) {
      setDateError('From Date must not be after To Date.');
      return;
    }
    setDateError(null);
    setHistoryError(null);
    historyMutation.mutate({
      target: target.trim(),
      scope,
      ...(dateFrom ? { date_from: dateFrom } : {}),
      ...(dateTo ? { date_to: dateTo } : {}),
    });
  }

  return (
    <div className="space-y-6">
      {/* Zero-Cost Retained Snapshots */}
      <section
        data-testid="saved-snapshots-section"
        className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
      >
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200 px-5 py-4">
          <div className="flex items-center gap-2">
            <Database className="h-4 w-4 text-slate-500" aria-hidden="true" />
            <div>
              <h3 className="text-sm font-semibold text-slate-900">
                Saved Backlink Snapshots ({filteredSnapshots.length})
              </h3>
              <p className="text-xs text-slate-500">
                Stored locally in this workspace ($0.00 cost, loaded automatically).
              </p>
            </div>
          </div>

          <input
            type="text"
            aria-label="Filter saved snapshots by domain"
            value={domainFilter}
            onChange={(e) => setDomainFilter(e.target.value)}
            placeholder="Filter by domain..."
            className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
          />
        </div>

        {snapshotsError && (
          <div
            role="alert"
            className="mx-5 mt-4 flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{snapshotsError}</span>
          </div>
        )}

        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50">
              <tr>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Captured (UTC)
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Domain
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Rank
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Backlinks
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Referring Domains
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Broken
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  New / Lost Backlinks
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  New / Lost Domains
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {snapshotsLoading ? (
                <tr>
                  <td colSpan={8} className="px-4 py-6 text-center text-slate-500">
                    Loading saved snapshots...
                  </td>
                </tr>
              ) : filteredSnapshots.length === 0 ? (
                <tr>
                  <td colSpan={8} className="px-4 py-8 text-center text-slate-500">
                    No saved backlink snapshots yet. Analyze a domain and click{' '}
                    <span className="font-semibold">Capture Snapshot</span> to store a baseline.
                  </td>
                </tr>
              ) : (
                filteredSnapshots.map((snap) => (
                  <tr key={snap.id} className="hover:bg-slate-50/70">
                    <td className="px-4 py-3 font-mono whitespace-nowrap text-slate-600">
                      {formatBacklinksTimestamp(snap.captured_at)}
                    </td>
                    <td className="px-4 py-3 font-medium text-slate-900">{snap.domain}</td>
                    <td className="px-4 py-3 font-mono text-slate-800">{snap.rank ?? '-'}</td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatBacklinksNumber(snap.backlinks)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatBacklinksNumber(snap.referring_domains)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-700">
                      {formatBacklinksNumber(snap.broken_backlinks)}
                    </td>
                    <td className="px-4 py-3 font-mono whitespace-nowrap text-slate-700">
                      {formatDeltaPair(snap.new_backlinks, snap.lost_backlinks)}
                    </td>
                    <td className="px-4 py-3 font-mono whitespace-nowrap text-slate-700">
                      {formatDeltaPair(snap.new_referring_domains, snap.lost_referring_domains)}
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </section>

      {/* On-Demand Upstream History */}
      <section
        data-testid="upstream-history-section"
        className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
      >
        <div className="border-b border-slate-200 px-5 py-4">
          <div className="flex items-center gap-2">
            <Calendar className="h-4 w-4 text-slate-500" aria-hidden="true" />
            <div>
              <h3 className="text-sm font-semibold text-slate-900">
                Upstream Historical Series (history/live)
              </h3>
              <p className="text-xs text-slate-500">
                Fetch custom date-range backlink history from DataForSEO on demand (cached for 6
                hours).
              </p>
            </div>
          </div>

          {!historySupported ? (
            <div className="mt-3 flex items-center gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900">
              <Info className="h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
              <span>
                Upstream history is only supported for{' '}
                <span className="font-medium">Domain + Subdomains</span> and{' '}
                <span className="font-medium">Exact Host</span> scopes.
              </span>
            </div>
          ) : (
            <div className="mt-4 flex flex-wrap items-end gap-3">
              <div>
                <label
                  htmlFor="history-date-from"
                  className="block text-xs font-medium text-slate-600"
                >
                  From Date
                </label>
                <input
                  id="history-date-from"
                  type="date"
                  value={dateFrom}
                  onChange={(e) => setDateFrom(e.target.value)}
                  className="mt-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 font-mono text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div>
                <label
                  htmlFor="history-date-to"
                  className="block text-xs font-medium text-slate-600"
                >
                  To Date
                </label>
                <input
                  id="history-date-to"
                  type="date"
                  value={dateTo}
                  onChange={(e) => setDateTo(e.target.value)}
                  className="mt-1 rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 font-mono text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <button
                type="button"
                data-testid="fetch-history-btn"
                disabled={!targetValid || historyMutation.isPending}
                onClick={handleFetchHistory}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {historyMutation.isPending && (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                )}
                <span>{historyMutation.isPending ? 'Fetching...' : 'Fetch History'}</span>
              </button>
            </div>
          )}

          {dateError && (
            <div role="alert" className="mt-3 text-xs font-medium text-red-700">
              {dateError}
            </div>
          )}

          {historyError && (
            <div
              role="alert"
              data-testid="history-fetch-error"
              className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
              <div>
                <span className="font-mono font-semibold">{historyError.code}</span>:{' '}
                <span>{historyError.message}</span>
              </div>
            </div>
          )}
        </div>

        {historyResult && loadedHistoryQuery && (
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 bg-slate-50/60 px-5 py-2.5">
            <div className="flex flex-wrap items-center gap-2">
              <span data-testid="history-result-target" className="text-xs text-slate-600">
                Showing results for{' '}
                <span className="font-mono font-medium text-slate-900">
                  {loadedHistoryQuery.displayTarget}
                </span>{' '}
                (<span className="font-mono">{loadedHistoryQuery.scope}</span>)
              </span>
              {historyResult.cache_hit && (
                <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                  Cached
                </span>
              )}
            </div>
            <span className="font-mono text-[11px] text-slate-500">
              {historyResult.date_from} to {historyResult.date_to}
            </span>
          </div>
        )}

        {isHistoryStale && (
          <div
            role="status"
            data-testid="history-stale-notice"
            className="flex items-center gap-2 border-b border-amber-200 bg-amber-50/70 px-5 py-2 text-xs text-amber-900"
          >
            <Info className="h-3.5 w-3.5 shrink-0 text-amber-600" aria-hidden="true" />
            <span>
              {historySupported
                ? 'Target or scope changed above - click Fetch History to refresh this table.'
                : 'Target or scope changed above - upstream history is unavailable for the selected scope.'}
            </span>
          </div>
        )}

        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50">
              <tr>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Date
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Rank
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Backlinks
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  Referring Domains
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  New / Lost Backlinks
                </th>
                <th className="px-4 py-3 font-medium tracking-wider text-slate-500 uppercase">
                  New / Lost Domains
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {!historyResult ? (
                <tr>
                  <td colSpan={6} className="px-4 py-6 text-center text-slate-500">
                    Choose a date range and click{' '}
                    <span className="font-semibold">Fetch History</span> to load upstream
                    time-series data.
                  </td>
                </tr>
              ) : historyResult.rows.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-4 py-6 text-center text-slate-500">
                    No historical points returned for {historyResult.date_from} to{' '}
                    {historyResult.date_to}.
                  </td>
                </tr>
              ) : (
                historyResult.rows.map((row) => (
                  <tr key={row.date} className="hover:bg-slate-50/70">
                    <td className="px-4 py-3 font-mono text-slate-900">{row.date}</td>
                    <td className="px-4 py-3 font-mono text-slate-800">{row.rank ?? '-'}</td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatBacklinksNumber(row.backlinks)}
                    </td>
                    <td className="px-4 py-3 font-mono text-slate-800">
                      {formatBacklinksNumber(row.referring_domains)}
                    </td>
                    <td className="px-4 py-3 font-mono whitespace-nowrap text-slate-700">
                      {formatDeltaPair(row.new_backlinks, row.lost_backlinks)}
                    </td>
                    <td className="px-4 py-3 font-mono whitespace-nowrap text-slate-700">
                      {formatDeltaPair(row.new_referring_domains, row.lost_referring_domains)}
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  );
}
