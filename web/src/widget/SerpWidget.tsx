import { useState } from 'react';
import { SerpResultsSchema, type SerpItem, type SerpQueryResult } from './contracts';
import { projectIdOf, type WidgetHost, type WidgetSnapshot } from './host';
import {
  LinkButton,
  Notice,
  OpenInQuasarank,
  SelectionBar,
  Unreadable,
  primaryButtonClass,
  tableClass,
  tdClass,
  thClass,
} from './widgetParts';

// get_serp_results (MCP) and serp_results (embed), spec 5.3 E.1.

interface Props {
  host: WidgetHost;
  snapshot: WidgetSnapshot;
}

function matches(item: SerpItem, needle: string): boolean {
  if (needle === '') {
    return true;
  }
  return [item.title, item.url, item.description, item.type].some((v) => v.toLowerCase().includes(needle));
}

function marketLabel(result: SerpQueryResult): string {
  const parts: string[] = [];
  if (result.locationName) {
    parts.push(result.locationName);
  } else if (typeof result.locationCode === 'number') {
    parts.push(`Location ${result.locationCode}`);
  }
  if (result.languageCode) {
    parts.push(result.languageCode);
  }
  if (result.device) {
    parts.push(result.device);
  }
  return parts.join(' · ');
}

export function SerpWidget({ host, snapshot }: Props) {
  const parsed = SerpResultsSchema.safeParse(snapshot.data);
  const [seen, setSeen] = useState(snapshot);
  const [queryIndex, setQueryIndex] = useState(0);
  const [filter, setFilter] = useState('');
  const [selected, setSelected] = useState<ReadonlySet<number>>(new Set());

  if (seen !== snapshot) {
    setSeen(snapshot);
    setQueryIndex(0);
    setFilter('');
    setSelected(new Set());
  }

  if (!parsed.success) {
    return <Unreadable />;
  }
  const results = parsed.data.results;
  if (results.length === 0) {
    return (
      <Notice>
        {parsed.data.reason === 'not_configured'
          ? 'This embed has no saved search results.'
          : 'No search results in this snapshot.'}
      </Notice>
    );
  }
  const result = results[Math.min(queryIndex, results.length - 1)] as SerpQueryResult;
  const needle = filter.trim().toLowerCase();
  const rows = result.items.map((item, index) => ({ item, index })).filter((r) => matches(r.item, needle));
  const selectable = !host.readOnly && host.conversation !== undefined;
  const conversation = host.conversation;

  function switchQuery(index: number) {
    setQueryIndex(index);
    setFilter('');
    setSelected(new Set());
  }

  function toggle(index: number) {
    const next = new Set(selected);
    if (next.has(index)) {
      next.delete(index);
    } else {
      next.add(index);
    }
    setSelected(next);
  }

  function compare() {
    if (!conversation) {
      return;
    }
    const picked = result.items
      .filter((_, i) => selected.has(i))
      .map((it) => ({
        type: it.type,
        rank: it.rank ?? null,
        title: it.title,
        url: it.url,
        domain: it.domain ?? null,
        description: it.description,
      }));
    void conversation
      .ask('Compare the selected Google search results and explain what they mean for this project.', {
        projectId: projectIdOf(snapshot),
        keyword: result.keyword,
        request: snapshot.context.arguments,
        rows: picked,
      })
      .catch(() => {
        // The host may decline the message; the selection stays for a retry.
      });
  }

  return (
    <section className="space-y-3" aria-label="Search results">
      <header className="flex flex-wrap items-center gap-2">
        {results.length > 1 ? (
          <label className="flex items-center gap-1.5 text-xs text-slate-600">
            Query
            <select
              aria-label="Query"
              className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs"
              value={String(queryIndex)}
              onChange={(e) => switchQuery(Number(e.target.value))}
            >
              {results.map((r, i) => (
                <option key={`${r.keyword}-${i}`} value={String(i)}>
                  {r.keyword}
                </option>
              ))}
            </select>
          </label>
        ) : (
          <h2 className="text-sm font-semibold text-slate-900">{result.keyword}</h2>
        )}
        <span className="text-xs text-slate-500">{marketLabel(result)}</span>
        <span className="ml-auto">
          <OpenInQuasarank host={host} snapshot={snapshot} />
        </span>
      </header>

      {!result.ok ? (
        <Notice tone="warn">
          <span className="font-semibold">{result.keyword}: </span>
          {result.error ?? 'These results could not be loaded.'}
        </Notice>
      ) : (
        <>
          <input
            type="search"
            aria-label="Filter results"
            placeholder="Filter by title, URL, description or type"
            className="w-full rounded-md border border-slate-300 px-2 py-1 text-xs"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          />
          {selectable && conversation ? (
            <SelectionBar count={selected.size} onClear={() => setSelected(new Set())}>
              <button type="button" className={primaryButtonClass} onClick={compare}>
                Compare in {conversation.clientName}
              </button>
            </SelectionBar>
          ) : null}
          <table className={tableClass}>
            <thead>
              <tr>
                {selectable ? <th className={thClass}>Select</th> : null}
                <th className={thClass}>Organic #</th>
                <th className={thClass}>Page</th>
              </tr>
            </thead>
            <tbody>
              {rows.map(({ item, index }) => {
                const label = item.title || item.url;
                return (
                  <tr key={index}>
                    {selectable ? (
                      <td className={tdClass}>
                        <input
                          type="checkbox"
                          aria-label={`Select ${label}`}
                          checked={selected.has(index)}
                          onChange={() => toggle(index)}
                        />
                      </td>
                    ) : null}
                    <td className={tdClass}>{item.rank ?? '—'}</td>
                    <td className={tdClass}>
                      <div className="flex flex-col gap-0.5">
                        <span className="flex flex-wrap items-center gap-1.5">
                          {item.type !== 'organic' ? (
                            <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] uppercase text-slate-600">
                              {item.type.replaceAll('_', ' ')}
                            </span>
                          ) : null}
                          <LinkButton host={host} url={item.url} label={label} ariaLabel={`Open ${label}`} />
                        </span>
                        {item.domain ? <span className="text-slate-500">{item.domain}</span> : null}
                        {item.description ? <span className="text-slate-600">{item.description}</span> : null}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
          {rows.length === 0 ? <Notice>No results match this filter.</Notice> : null}
        </>
      )}
    </section>
  );
}
