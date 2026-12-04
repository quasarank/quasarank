// Search Console date presets (spec 5.3 E.2). A custom range set elsewhere
// shows as a disabled indicator; it cannot be picked here.

const SEARCH_CONSOLE_DATE_RANGES: ReadonlyArray<{ value: string; label: string }> = [
  { value: 'last_7_days', label: 'Last 7 days' },
  { value: 'last_28_days', label: 'Last 28 days' },
  { value: 'last_3_months', label: 'Last 3 months' },
  { value: 'last_6_months', label: 'Last 6 months' },
  { value: 'last_12_months', label: 'Last 12 months' },
  { value: 'last_16_months', label: 'Last 16 months' },
];

const CUSTOM_DATE_RANGE = 'custom';

export function dateRangeOf(args: Record<string, unknown>): string {
  if (typeof args.startDate === 'string' && typeof args.endDate === 'string') {
    return CUSTOM_DATE_RANGE;
  }
  return typeof args.dateRange === 'string' ? args.dateRange : 'last_28_days';
}

export function SearchConsoleDateRange({
  value,
  disabled,
  onChange,
}: {
  value: string;
  disabled: boolean;
  onChange: (value: string) => void;
}) {
  return (
    <label className="flex items-center gap-1.5 text-xs text-slate-600">
      Date range
      <select
        aria-label="Date range"
        className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs"
        value={value}
        disabled={disabled}
        onChange={(e) => {
          if (e.target.value !== CUSTOM_DATE_RANGE) {
            onChange(e.target.value);
          }
        }}
      >
        {SEARCH_CONSOLE_DATE_RANGES.map((r) => (
          <option key={r.value} value={r.value}>
            {r.label}
          </option>
        ))}
        <option value={CUSTOM_DATE_RANGE} disabled>
          Custom range (set in Quasarank)
        </option>
      </select>
    </label>
  );
}
