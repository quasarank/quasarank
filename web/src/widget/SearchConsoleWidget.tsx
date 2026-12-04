import { useState } from 'react';
import { SearchConsoleResultSchema, type SearchConsoleRow, type SearchConsoleRows } from './contracts';
import {
  SEARCH_CONSOLE_VIEWS,
  projectIdOf,
  searchConsoleViewArguments,
  searchConsoleViewOf,
  type SearchConsoleView,
  type WidgetHost,
  type WidgetSnapshot,
} from './host';
import { SearchConsoleConnection } from './SearchConsoleConnection';
import { SearchConsoleDateRange, dateRangeOf } from './SearchConsoleDateRange';
import { SearchConsoleTable, queryOf, type IndexedRow } from './SearchConsoleTable';
import { Notice, OpenInQuasarank, SelectionBar, Unreadable, buttonClass, primaryButtonClass } from './widgetParts';

// get_search_console_performance (MCP) and search_console_performance
// (embed), spec 5.3 E.2. Tabs, date range, Next page and drill-down go
// through host.call; Back to results, First page and Previous page restore a
// kept snapshot with zero calls.

const MAX_SAVE_KEYWORDS = 100;

interface NavFrame {
  snapshot: WidgetSnapshot;
  pageHistory: WidgetSnapshot[];
}

interface NavState {
  previous: NavFrame[];
  pageHistory: WidgetSnapshot[];
}

const EMPTY_NAV: NavState = { previous: [], pageHistory: [] };

interface Props {
  host: WidgetHost;
  snapshot: WidgetSnapshot;
}

export function SearchConsoleWidget({ host, snapshot }: Props) {
  const parsed = SearchConsoleResultSchema.safeParse(snapshot.data);
  if (!parsed.success) {
    return <Unreadable />;
  }
  if (!parsed.data.ok) {
    return <SearchConsoleConnection host={host} snapshot={snapshot} data={parsed.data} />;
  }
  return <SearchConsoleRowsView host={host} snapshot={snapshot} data={parsed.data} />;
}

function pageFilterOf(args: Record<string, unknown>): string | null {
  const filters = args.filters;
  if (!Array.isArray(filters)) {
    return null;
  }
  for (let i = filters.length - 1; i >= 0; i -= 1) {
    const f: unknown = filters[i];
    if (
      typeof f === 'object' &&
      f !== null &&
      (f as { dimension?: unknown }).dimension === 'page' &&
      typeof (f as { expression?: unknown }).expression === 'string'
    ) {
      return (f as { expression: string }).expression;
    }
  }
  return null;
}

function rowMatches(row: SearchConsoleRow, dimensions: string[], needle: string): boolean {
  if (needle === '') {
    return true;
  }
  return dimensions.some((d) => {
    const v = row[d];
    return typeof v === 'string' && v.toLowerCase().includes(needle);
  });
}

function SearchConsoleRowsView({ host, snapshot, data }: Props & { data: SearchConsoleRows }) {
  const [nav, setNav] = useState<NavState>(EMPTY_NAV);
  const [filter, setFilter] = useState('');
  const [selected, setSelected] = useState<ReadonlySet<number>>(new Set());
  const [confirming, setConfirming] = useState(false);
  const [saveStatus, setSaveStatus] = useState<string | null>(null);
  // pending: the navigation a call applies once its result replaces base.
  // restoreTarget: the snapshot a no-network restore is about to show.
  const [pending, setPending] = useState<{ base: WidgetSnapshot; nav: NavState } | null>(null);
  const [restoreTarget, setRestoreTarget] = useState<WidgetSnapshot | null>(null);
  const [seenSnapshot, setSeenSnapshot] = useState(snapshot);
  const [seenError, setSeenError] = useState(host.error);

  // Adjusting state while rendering (not in an effect) commits the new
  // snapshot and its navigation together, so no click can see a stale stack.
  if (seenSnapshot !== snapshot) {
    setSeenSnapshot(snapshot);
    setSelected(new Set());
    setConfirming(false);
    setSaveStatus(null);
    if (restoreTarget === snapshot) {
      setRestoreTarget(null);
    } else {
      setNav(pending !== null && pending.base !== snapshot ? pending.nav : EMPTY_NAV);
      setPending(null);
      setRestoreTarget(null);
    }
  }
  if (seenError !== host.error) {
    setSeenError(host.error);
    if (host.error !== null && pending !== null) {
      setPending(null);
    }
  }

  const args = snapshot.context.arguments;
  const conversation = host.readOnly ? undefined : host.conversation;
  const projectId = projectIdOf(snapshot);
  const rootArgs = nav.previous[0]?.snapshot.context.arguments ?? args;
  const view = searchConsoleViewOf(rootArgs);
  const drilledPage = nav.previous.length > 0 ? pageFilterOf(args) : null;
  const needle = filter.trim().toLowerCase();
  const indexed: IndexedRow[] = data.rows.map((row, index) => ({ index, row }));
  const visible = indexed.filter((r) => rowMatches(r.row, data.dimensions, needle));
  const selectedRows = indexed.filter((r) => selected.has(r.index)).map((r) => r.row);
  const selectedQueries = [...new Set(selectedRows.map(queryOf).filter((q): q is string => q !== null))];
  const toSave = selectedQueries.slice(0, MAX_SAVE_KEYWORDS);

  function go(nextArgs: Record<string, unknown>, nextNav: NavState) {
    setPending({ base: snapshot, nav: nextNav });
    void host.call({ tool: snapshot.context.tool, arguments: nextArgs });
  }

  function back(target: WidgetSnapshot, nextNav: NavState) {
    setPending(null);
    setRestoreTarget(target);
    setNav(nextNav);
    host.restore(target);
  }

  function selectView(next: SearchConsoleView) {
    go(searchConsoleViewArguments(next, args), EMPTY_NAV);
  }

  function changeDateRange(value: string) {
    const nextArgs: Record<string, unknown> = { ...args, dateRange: value, startRow: 0 };
    delete nextArgs.startDate;
    delete nextArgs.endDate;
    go(nextArgs, { previous: nav.previous, pageHistory: [] });
  }

  function drill(page: string) {
    const filters = Array.isArray(args.filters) ? args.filters : [];
    go(
      {
        ...args,
        dimensions: ['query'],
        filters: [...filters, { dimension: 'page', operator: 'equals', expression: page }],
        startRow: 0,
      },
      { previous: [...nav.previous, { snapshot, pageHistory: nav.pageHistory }], pageHistory: [] },
    );
  }

  function backToResults() {
    const last = nav.previous[nav.previous.length - 1];
    if (last) {
      back(last.snapshot, { previous: nav.previous.slice(0, -1), pageHistory: last.pageHistory });
    }
  }

  function nextPage() {
    if (data.nextStartRow === null) {
      return;
    }
    go({ ...args, startRow: data.nextStartRow }, { previous: nav.previous, pageHistory: [...nav.pageHistory, snapshot] });
  }

  function previousPage() {
    const last = nav.pageHistory[nav.pageHistory.length - 1];
    if (last) {
      back(last, { previous: nav.previous, pageHistory: nav.pageHistory.slice(0, -1) });
    }
  }

  function firstPage() {
    const first = nav.pageHistory[0];
    if (first) {
      back(first, { previous: nav.previous, pageHistory: [] });
    }
  }

  function toggle(index: number) {
    const next = new Set(selected);
    if (next.has(index)) {
      next.delete(index);
    } else {
      next.add(index);
    }
    setSelected(next);
    setConfirming(false);
  }

  function toggleAll(indexes: number[], checked: boolean) {
    const next = new Set(selected);
    for (const i of indexes) {
      if (checked) {
        next.add(i);
      } else {
        next.delete(i);
      }
    }
    setSelected(next);
    setConfirming(false);
  }

  function confirmSave() {
    if (!conversation || toSave.length === 0) {
      return;
    }
    setConfirming(false);
    const count = toSave.length;
    conversation
      .saveKeywords(projectId, toSave)
      .then(() => setSaveStatus(`Saved ${count} keywords.`))
      .catch(() => setSaveStatus('The keywords could not be saved.'));
  }

  function askForPlan() {
    if (!conversation) {
      return;
    }
    void conversation
      .ask('Suggest an SEO plan for this project based on the selected Search Console rows.', {
        projectId,
        request: args,
        rows: selectedRows,
      })
      .catch(() => {
        // The host may decline the message; the selection stays for a retry.
      });
  }

  return (
    <section className="space-y-3" aria-label="Search Console performance">
      <header className="flex flex-wrap items-center gap-2">
        <div className="flex flex-col">
          <span className="text-sm font-semibold text-slate-900">{data.siteUrl}</span>
          <span className="text-xs text-slate-500">
            {data.startDate} to {data.endDate}
          </span>
        </div>
        <span className="ml-auto flex flex-wrap items-center gap-2">
          <SearchConsoleDateRange value={dateRangeOf(args)} disabled={host.busy} onChange={changeDateRange} />
          <OpenInQuasarank host={host} snapshot={snapshot} />
        </span>
      </header>

      <div role="tablist" aria-label="Search Console views" className="flex gap-1 border-b border-slate-200">
        {SEARCH_CONSOLE_VIEWS.map((v) => (
          <button
            key={v.id}
            type="button"
            role="tab"
            aria-selected={view === v.id}
            className={`px-2.5 py-1 text-xs ${view === v.id ? 'border-b-2 border-slate-900 font-semibold text-slate-900' : 'text-slate-600'}`}
            disabled={host.busy}
            onClick={() => selectView(v.id)}
          >
            {v.label}
          </button>
        ))}
      </div>

      {nav.previous.length > 0 ? (
        <div className="flex flex-wrap items-center gap-2 text-xs">
          <button type="button" className={buttonClass} onClick={backToResults}>
            Back to results
          </button>
          {drilledPage !== null ? <span className="break-all text-slate-600">Queries for {drilledPage}</span> : null}
        </div>
      ) : null}

      <div className="flex flex-wrap items-center gap-2">
        <input
          type="search"
          aria-label="Filter rows"
          placeholder="Filter returned rows"
          className="min-w-0 flex-1 rounded-md border border-slate-300 px-2 py-1 text-xs"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
        <span className="text-xs text-slate-500">
          {visible.length} of {data.rows.length} returned rows
        </span>
      </div>

      {conversation ? (
        <SelectionBar
          count={selected.size}
          onClear={() => {
            setSelected(new Set());
            setConfirming(false);
          }}
        >
          {projectId !== '' ? (
            <button
              type="button"
              className={buttonClass}
              disabled={toSave.length === 0}
              onClick={() => {
                setSaveStatus(null);
                setConfirming(true);
              }}
            >
              Save keywords
            </button>
          ) : null}
          <button type="button" className={primaryButtonClass} onClick={askForPlan}>
            Ask {conversation.clientName} for a plan
          </button>
        </SelectionBar>
      ) : null}

      {conversation && confirming ? (
        <div className="space-y-2 rounded-md border border-slate-300 bg-white px-3 py-2 text-xs" role="group" aria-label="Confirm save">
          <p className="text-slate-800">Save {toSave.length} keywords to this project?</p>
          {selectedQueries.length > MAX_SAVE_KEYWORDS ? (
            <p className="text-amber-800">
              Only the first {MAX_SAVE_KEYWORDS} of {selectedQueries.length} selected queries will be saved.
            </p>
          ) : null}
          <div className="flex gap-2">
            <button type="button" className={primaryButtonClass} onClick={confirmSave}>
              Confirm save
            </button>
            <button type="button" className={buttonClass} onClick={() => setConfirming(false)}>
              Cancel
            </button>
          </div>
        </div>
      ) : null}
      {saveStatus !== null ? <Notice>{saveStatus}</Notice> : null}

      <SearchConsoleTable
        host={host}
        dimensions={data.dimensions}
        rows={visible}
        selectable={conversation !== undefined}
        selected={selected}
        onToggle={toggle}
        onToggleAll={toggleAll}
        onDrill={drill}
      />
      {data.rows.length === 0 ? <Notice>No rows match this query.</Notice> : null}

      <nav aria-label="Pages" className="flex flex-wrap gap-2">
        <button type="button" className={buttonClass} disabled={nav.pageHistory.length === 0} onClick={firstPage}>
          First page
        </button>
        <button type="button" className={buttonClass} disabled={nav.pageHistory.length === 0} onClick={previousPage}>
          Previous page
        </button>
        <button
          type="button"
          className={buttonClass}
          disabled={host.busy || !data.hasMore || data.nextStartRow === null}
          onClick={nextPage}
        >
          Next page
        </button>
      </nav>
    </section>
  );
}
