import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  getPaginationRowModel,
  useReactTable,
} from '@tanstack/react-table';
import { useEffect, useMemo, useRef, useState } from 'react';
import {
  RankTrackerPageSchema,
  RankTrackerResultSchema,
  type RankRow,
  type RankTracker,
  type RankTrackerPage,
} from './contracts';
import type { WidgetHost, WidgetSnapshot } from './host';
import { LinkButton, Notice, OpenInQuasarank, Unreadable, buttonClass, formatNumber, tableClass, tdClass, thClass } from './widgetParts';

// get_rank_tracker (MCP) and rank_overview (embed), spec 5.3 E.3: auto-opens
// the first tracker of a list, switches trackers, shows Desktop and Mobile
// tabs for devices "both", and pages pinned-first rows 100 at a time.

const RANK_PAGE_SIZE = 100;

type Device = 'desktop' | 'mobile';

const DEVICE_TABS: ReadonlyArray<{ id: Device; label: string }> = [
  { id: 'desktop', label: 'Desktop' },
  { id: 'mobile', label: 'Mobile' },
];

interface Props {
  host: WidgetHost;
  snapshot: WidgetSnapshot;
}

function marketOf(t: RankTracker): string {
  const parts = [t.locationName ?? t.countryCode ?? '', t.languageCode ?? ''].filter((p) => p !== '');
  return parts.join(' · ');
}

export function RankTrackerWidget({ host, snapshot }: Props) {
  const parsed = RankTrackerResultSchema.safeParse(snapshot.data);
  const [trackers, setTrackers] = useState<RankTracker[]>([]);
  const opened = useRef<WidgetSnapshot | null>(null);

  const list = parsed.success && !('tracker' in parsed.data) ? parsed.data.configs : null;
  const call = host.call;

  useEffect(() => {
    const result = RankTrackerResultSchema.safeParse(snapshot.data);
    if (!result.success || 'tracker' in result.data) {
      return;
    }
    const configs = result.data.configs;
    setTrackers(configs);
    const firstId = configs[0]?.id;
    if (firstId !== undefined && opened.current !== snapshot) {
      opened.current = snapshot;
      void call({ tool: snapshot.context.tool, arguments: { ...snapshot.context.arguments, trackerId: firstId } });
    }
  }, [snapshot, call]);

  if (!parsed.success) {
    return <Unreadable />;
  }
  if (list !== null) {
    if (list.length === 0) {
      return (
        <Notice>
          {parsed.data.reason === 'not_configured'
            ? 'Rank tracking data is not available for this view.'
            : 'No rank trackers yet.'}
        </Notice>
      );
    }
    return <Notice>Opening the first rank tracker...</Notice>;
  }
  const page = RankTrackerPageSchema.parse(parsed.data);
  return <RankTrackerPageView host={host} snapshot={snapshot} page={page} trackers={trackers} />;
}

function RankTrackerPageView({
  host,
  snapshot,
  page,
  trackers,
}: Props & { page: RankTrackerPage; trackers: RankTracker[] }) {
  const both = page.tracker.devices === 'both';
  const [device, setDevice] = useState<Device>('desktop');

  const rows = useMemo(() => {
    const filtered = both ? page.rows.filter((r) => r.device === device) : page.rows;
    // Stable sort: pinned rows first, service order kept within each group.
    return [...filtered.filter((r) => r.pinned), ...filtered.filter((r) => !r.pinned)];
  }, [page.rows, both, device]);

  const columns = useMemo(() => {
    const col = createColumnHelper<RankRow>();
    return [
      col.accessor('keyword', {
        header: 'Keyword',
        cell: (info) => (
          <span className="flex items-center gap-1.5">
            <span className="font-medium text-slate-900">{info.getValue()}</span>
            {info.row.original.pinned ? (
              <span className="rounded bg-amber-100 px-1 py-0.5 text-[10px] uppercase text-amber-800">Pinned</span>
            ) : null}
          </span>
        ),
      }),
      col.accessor('position', { header: 'Position', cell: (info) => formatNumber(info.getValue()) }),
      col.accessor('delta', {
        header: 'Change',
        cell: (info) => {
          const v = info.getValue();
          return typeof v === 'number' && v !== 0 ? (v > 0 ? `+${v}` : String(v)) : '—';
        },
      }),
      col.accessor('url', {
        header: 'Ranking URL',
        cell: (info) => {
          const url = info.getValue();
          return url ? <LinkButton host={host} url={url} label={url} ariaLabel={`Open ${url}`} /> : '—';
        },
      }),
      col.accessor('searchVolume', { header: 'Volume', cell: (info) => formatNumber(info.getValue()) }),
    ];
  }, [host]);

  const table = useReactTable({
    data: rows,
    columns,
    getCoreRowModel: getCoreRowModel(),
    getPaginationRowModel: getPaginationRowModel(),
    initialState: { pagination: { pageIndex: 0, pageSize: RANK_PAGE_SIZE } },
    autoResetPageIndex: true,
  });

  function switchTracker(id: string) {
    void host.call({ tool: snapshot.context.tool, arguments: { ...snapshot.context.arguments, trackerId: id } });
  }

  return (
    <section className="space-y-3" aria-label="Rank tracker">
      <header className="flex flex-wrap items-center gap-2">
        {trackers.length > 1 ? (
          <label className="flex items-center gap-1.5 text-xs text-slate-600">
            Tracker
            <select
              aria-label="Tracker"
              className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs"
              value={page.tracker.id}
              disabled={host.busy}
              onChange={(e) => switchTracker(e.target.value)}
            >
              {trackers.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.domain} ({t.devices})
                </option>
              ))}
            </select>
          </label>
        ) : (
          <h2 className="text-sm font-semibold text-slate-900">{page.tracker.domain}</h2>
        )}
        <span className="text-xs text-slate-500">{marketOf(page.tracker)}</span>
        <span className="ml-auto">
          <OpenInQuasarank host={host} snapshot={snapshot} />
        </span>
      </header>

      {both ? (
        <div role="tablist" aria-label="Devices" className="flex gap-1 border-b border-slate-200">
          {DEVICE_TABS.map((t) => (
            <button
              key={t.id}
              type="button"
              role="tab"
              aria-selected={device === t.id}
              className={`px-2.5 py-1 text-xs ${device === t.id ? 'border-b-2 border-slate-900 font-semibold text-slate-900' : 'text-slate-600'}`}
              onClick={() => setDevice(t.id)}
            >
              {t.label}
            </button>
          ))}
        </div>
      ) : null}

      <table className={tableClass}>
        <thead>
          {table.getHeaderGroups().map((hg) => (
            <tr key={hg.id}>
              {hg.headers.map((h) => (
                <th key={h.id} className={thClass}>
                  {flexRender(h.column.columnDef.header, h.getContext())}
                </th>
              ))}
            </tr>
          ))}
        </thead>
        <tbody>
          {table.getRowModel().rows.map((row) => (
            <tr key={row.id}>
              {row.getVisibleCells().map((cell) => (
                <td key={cell.id} className={tdClass}>
                  {flexRender(cell.column.columnDef.cell, cell.getContext())}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      {rows.length === 0 ? <Notice>No ranking rows for this view yet.</Notice> : null}

      {table.getPageCount() > 1 ? (
        <nav aria-label="Rank pages" className="flex items-center gap-2 text-xs">
          <button type="button" className={buttonClass} disabled={!table.getCanPreviousPage()} onClick={() => table.previousPage()}>
            Previous rows
          </button>
          <span className="text-slate-500">
            Page {table.getState().pagination.pageIndex + 1} of {table.getPageCount()}
          </span>
          <button type="button" className={buttonClass} disabled={!table.getCanNextPage()} onClick={() => table.nextPage()}>
            Next rows
          </button>
        </nav>
      ) : null}
    </section>
  );
}
