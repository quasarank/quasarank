import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQuery } from '@tanstack/react-query';
import { AlertCircle, Loader2, ScanSearch, X } from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
import { useWorkspace } from '../../components/AppShell';
import {
  errorText,
  getGscDetail,
  inspectUrls,
  type GscDashboardDimension,
  type GscDashboardFilter,
  type GscTableRow,
  type GscTotals,
} from './api';
import {
  MISSING,
  formatCount,
  formatCtr,
  formatPosition,
  secondaryButtonClass,
  tableCellClass,
  tableHeaderCellClass,
} from './format';
import { InspectResultsTable } from './InspectTab';
import { TrendChart } from './TrendChart';

/** How many related rows the drawer lists (gsc.DetailRelatedLimit). */
const DETAIL_RELATED_LIMIT = 10;

export interface DetailTarget {
  dimension: GscDashboardDimension;
  key: string;
  /** Run URL Inspection for a page target as soon as the drawer opens. */
  inspectOnOpen?: boolean;
}

interface DetailInspectDrawerProps {
  projectId: string;
  filter: GscDashboardFilter;
  target: DetailTarget | null;
  /** Discover and Google News report no position. */
  showPosition: boolean;
  onClose: () => void;
}

function MiniTotals({ totals, showPosition }: { totals: GscTotals; showPosition: boolean }) {
  const items: Array<[string, string]> = [
    ['Clicks', formatCount(totals.clicks)],
    ['Impressions', formatCount(totals.impressions)],
    ['CTR', formatCtr(totals.ctr)],
  ];
  if (showPosition) {
    items.push(['Position', formatPosition(totals.position)]);
  }
  return (
    <dl className="grid grid-cols-2 gap-3 sm:grid-cols-4">
      {items.map(([label, value]) => (
        <div key={label} className="rounded-lg border border-slate-200 px-3 py-2">
          <dt className="text-[11px] font-medium text-slate-500">{label}</dt>
          <dd className="text-sm font-semibold text-slate-900 tabular-nums">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

function DrawerBody({
  projectId,
  filter,
  target,
  showPosition,
}: Omit<DetailInspectDrawerProps, 'onClose'> & { target: DetailTarget }) {
  const { isAuthenticated } = useWorkspace();
  const [inspectedUrl, setInspectedUrl] = useState<string | null>(null);
  const detailQuery = useQuery({
    queryKey: ['gsc-detail', projectId, filter, target.dimension, target.key],
    queryFn: () => getGscDetail(projectId, { ...filter, dimension: target.dimension, key: target.key }),
    enabled: isAuthenticated,
    staleTime: 5 * 60_000,
  });
  const inspect = useMutation({
    mutationFn: (url: string) => inspectUrls(projectId, { urls: [url] }),
  });

  function runInspect(url: string) {
    setInspectedUrl(url);
    inspect.mutate(url);
  }

  // One-click inspection from an action column: run once per opened target.
  const autoInspected = useRef(false);
  useEffect(() => {
    if (target.inspectOnOpen && target.dimension === 'page' && !autoInspected.current) {
      autoInspected.current = true;
      setInspectedUrl(target.key);
      inspect.mutate(target.key);
    }
  }, [target, inspect]);

  const detail = detailQuery.data;
  const related: GscTableRow[] = (detail?.related ?? []).slice(0, DETAIL_RELATED_LIMIT);
  const relatedLabel = target.dimension === 'page' ? 'Top related queries' : 'Top related pages';

  return (
    <div className="flex-1 space-y-5 overflow-y-auto px-6 py-5">
      {target.dimension === 'page' && (
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => runInspect(target.key)}
            disabled={inspect.isPending}
            className={secondaryButtonClass}
          >
            {inspect.isPending && inspectedUrl === target.key ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <ScanSearch className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Inspect URL</span>
          </button>
        </div>
      )}

      {inspect.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(inspect.error)}</span>
        </p>
      )}
      {inspect.data && <InspectResultsTable projectId={projectId} items={inspect.data.results} />}

      {detailQuery.isPending && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading Search Console detail...
        </p>
      )}
      {detailQuery.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(detailQuery.error)}</span>
        </p>
      )}

      {detail && (
        <>
          <MiniTotals totals={detail.totals} showPosition={showPosition} />
          <section className="space-y-2">
            <h3 className="text-xs font-semibold text-slate-700">Daily clicks</h3>
            <TrendChart points={detail.trend} metric="clicks" />
          </section>
          <section className="space-y-2">
            <h3 className="text-xs font-semibold text-slate-700">{relatedLabel}</h3>
            {related.length === 0 ? (
              <p className="text-xs text-slate-500">No related rows for this filter.</p>
            ) : (
              <div className="overflow-x-auto rounded-lg border border-slate-200">
                <table aria-label={relatedLabel} className="min-w-full divide-y divide-slate-200 text-left">
                  <thead className="bg-slate-50">
                    <tr>
                      <th className={tableHeaderCellClass}>
                        {target.dimension === 'page' ? 'Query' : 'Page'}
                      </th>
                      <th className={tableHeaderCellClass}>Clicks</th>
                      <th className={tableHeaderCellClass}>Impressions</th>
                      <th className={tableHeaderCellClass}>CTR</th>
                      {showPosition && <th className={tableHeaderCellClass}>Position</th>}
                      {target.dimension === 'query' && (
                        <th className={tableHeaderCellClass}>
                          <span className="sr-only">Actions</span>
                        </th>
                      )}
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-100 bg-white">
                    {related.map((row) => (
                      <tr key={row.key} data-testid="detail-related-row">
                        <td className={`${tableCellClass} max-w-xs break-all whitespace-normal`}>{row.key}</td>
                        <td className={tableCellClass}>{formatCount(row.clicks)}</td>
                        <td className={tableCellClass}>{formatCount(row.impressions)}</td>
                        <td className={tableCellClass}>{formatCtr(row.ctr)}</td>
                        {showPosition && <td className={tableCellClass}>{formatPosition(row.position)}</td>}
                        {target.dimension === 'query' && (
                          <td className={tableCellClass}>
                            <button
                              type="button"
                              onClick={() => runInspect(row.key)}
                              disabled={inspect.isPending}
                              aria-label={`Inspect ${row.key}`}
                              className="text-xs font-medium text-slate-900 underline disabled:opacity-50"
                            >
                              Inspect
                            </button>
                          </td>
                        )}
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </section>
        </>
      )}
    </div>
  );
}

/**
 * Row-click drawer: the key's daily trend, its top related queries or pages,
 * and one-click URL Inspection (the page itself, or each related page of a
 * query).
 */
export function DetailInspectDrawer({ projectId, filter, target, showPosition, onClose }: DetailInspectDrawerProps) {
  const title = target?.dimension === 'page' ? 'Page details' : 'Query details';
  return (
    <Dialog.Root
      open={target !== null}
      onOpenChange={(open) => {
        if (!open) {
          onClose();
        }
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-[1px]" />
        <Dialog.Content
          aria-describedby={undefined}
          className="fixed inset-y-0 right-0 z-50 flex w-full max-w-3xl flex-col bg-white shadow-2xl focus:outline-none"
        >
          <header className="flex items-start justify-between gap-3 border-b border-slate-200 px-6 py-4">
            <div className="min-w-0">
              <Dialog.Title className="text-base font-semibold text-slate-900">{title}</Dialog.Title>
              <p className="mt-1 font-mono text-xs break-all text-slate-600">{target?.key ?? MISSING}</p>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close details"
                className="rounded-md p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-700"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </header>
          {target && (
            <DrawerBody
              key={`${target.dimension}:${target.key}`}
              projectId={projectId}
              filter={filter}
              target={target}
              showPosition={showPosition}
            />
          )}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
