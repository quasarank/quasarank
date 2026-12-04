import type { SearchConsoleRow } from './contracts';
import type { WidgetHost } from './host';
import { safeHttpUrl } from './safeUrl';
import { formatNumber, formatPercent, tableClass, tdClass, thClass } from './widgetParts';

// The Search Console rows table (spec 5.3 E.2): one column per dimension,
// then clicks, impressions, CTR and position. A page cell drills down; its
// separate open button goes through host.openLink.

export interface IndexedRow {
  index: number;
  row: SearchConsoleRow;
}

const DIMENSION_LABELS: Record<string, string> = {
  query: 'Query',
  page: 'Page',
  country: 'Country',
  device: 'Device',
  date: 'Date',
  searchAppearance: 'Search appearance',
};

export function queryOf(row: SearchConsoleRow): string | null {
  const q = row.query;
  return typeof q === 'string' && q.trim() !== '' ? q : null;
}

export function SearchConsoleTable({
  host,
  dimensions,
  rows,
  selectable,
  selected,
  onToggle,
  onToggleAll,
  onDrill,
}: {
  host: WidgetHost;
  dimensions: string[];
  rows: IndexedRow[];
  selectable: boolean;
  selected: ReadonlySet<number>;
  onToggle: (index: number) => void;
  onToggleAll: (indexes: number[], checked: boolean) => void;
  onDrill: (page: string) => void;
}) {
  const selectableIndexes = rows.filter((r) => queryOf(r.row) !== null).map((r) => r.index);
  const allChecked = selectableIndexes.length > 0 && selectableIndexes.every((i) => selected.has(i));
  const showSelect = selectable && dimensions.includes('query');

  return (
    <table className={tableClass}>
      <thead>
        <tr>
          {showSelect ? (
            <th className={thClass}>
              <input
                type="checkbox"
                aria-label="Select all rows"
                checked={allChecked}
                disabled={selectableIndexes.length === 0}
                onChange={(e) => onToggleAll(selectableIndexes, e.target.checked)}
              />
            </th>
          ) : null}
          {dimensions.map((d) => (
            <th key={d} className={thClass}>
              {DIMENSION_LABELS[d] ?? d}
            </th>
          ))}
          <th className={thClass}>Clicks</th>
          <th className={thClass}>Impressions</th>
          <th className={thClass}>CTR</th>
          <th className={thClass}>Position</th>
        </tr>
      </thead>
      <tbody>
        {rows.map(({ index, row }) => {
          const query = queryOf(row);
          return (
            <tr key={index}>
              {showSelect ? (
                <td className={tdClass}>
                  {query !== null ? (
                    <input
                      type="checkbox"
                      aria-label={`Select ${query}`}
                      checked={selected.has(index)}
                      onChange={() => onToggle(index)}
                    />
                  ) : null}
                </td>
              ) : null}
              {dimensions.map((d) => {
                const value = row[d];
                const text = value === null || value === undefined ? '' : String(value);
                if (d === 'page') {
                  const safe = safeHttpUrl(text);
                  if (safe !== null) {
                    return (
                      <td key={d} className={`${tdClass} break-all`}>
                        <button
                          type="button"
                          className="text-left text-blue-700 underline-offset-2 hover:underline"
                          aria-label={`Show queries for ${text}`}
                          onClick={() => onDrill(text)}
                        >
                          {text}
                        </button>
                        <button
                          type="button"
                          className="ml-1.5 text-[10px] text-slate-500 underline"
                          aria-label={`Open ${text}`}
                          onClick={() => host.openLink(safe)}
                        >
                          open
                        </button>
                      </td>
                    );
                  }
                }
                return (
                  <td key={d} className={`${tdClass} break-words`}>
                    {text}
                  </td>
                );
              })}
              <td className={tdClass}>{formatNumber(row.clicks)}</td>
              <td className={tdClass}>{formatNumber(row.impressions)}</td>
              <td className={tdClass}>{formatPercent(row.ctr)}</td>
              <td className={tdClass}>{formatNumber(row.position, 1)}</td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}
