import { AlertTriangle, ChevronLeft, ChevronRight, Info } from 'lucide-react';
import { formatCount, secondaryButtonClass, tableCellClass, tableHeaderCellClass } from '../format';
import type {
  GA4Diagnostic,
  GA4HealthReport,
  GA4Metrics,
  GA4OverviewReport,
  GA4ReportMetadata,
  GA4ReportResponse,
  GA4TabularReport,
} from './api';
import { ga4DimensionColumns, type GA4ReportDef } from './ga4Reports';
import {
  ABSENT,
  formatGA4Metric,
  formatGA4Period,
  formatPercentChange,
  ga4DimensionLabel,
  ga4MetricLabel,
} from './ga4Format';

// Renders one GA4 report response: the shared notices (end-date clamp, limited
// data, incomplete comparison, other warnings), structured diagnostics, and the
// kind-specific body (overview cards and trend, measurement health, or a
// tabular report with its optional comparison).

function orderedKeys(preferred: readonly string[], maps: Array<Record<string, unknown> | null | undefined>): string[] {
  const seen = new Set(preferred);
  const extra = new Set<string>();
  for (const map of maps) {
    for (const key of Object.keys(map ?? {})) {
      if (!seen.has(key)) {
        extra.add(key);
      }
    }
  }
  return [...preferred, ...[...extra].sort()];
}

function formatDimension(name: string, value: string | undefined): string {
  if (value === undefined) {
    return ABSENT;
  }
  return name === 'date' ? formatGA4Period(value, 'daily') : value;
}

// ---------------------------------------------------------------------------
// Notices and diagnostics
// ---------------------------------------------------------------------------

function limitedDataFlags(metadata: GA4ReportMetadata): string[] {
  const flags: string[] = [];
  if (metadata.subject_to_thresholding) {
    flags.push('GA4 applied thresholding, so low-volume rows may be withheld.');
  }
  if (metadata.sampling.length > 0) {
    const parts = metadata.sampling.map((s) => `${s.samples_read_count} of ${s.sampling_space_size} events`);
    flags.push(`The report is sampled (${parts.join('; ')}).`);
  }
  if (metadata.data_loss_from_other_row) {
    flags.push('Some rows were grouped into the (other) row because of cardinality limits.');
  }
  if (metadata.restricted_metrics.length > 0) {
    flags.push(
      `GA4 restricted ${metadata.restricted_metrics.join(', ')} for this property; restricted values show as Restricted (null).`,
    );
  }
  return flags;
}

interface NoticesProps {
  warnings: string[];
  metadata?: GA4ReportMetadata;
  propertyTimeZone: string | null;
}

function Notices({ warnings, metadata, propertyTimeZone }: NoticesProps) {
  const flags = metadata?.has_limited_data ? limitedDataFlags(metadata) : [];
  const other = warnings.filter((w) => w !== 'end_date_clamped' && w !== 'comparison_incomplete');
  return (
    <>
      {warnings.includes('end_date_clamped') && (
        <div
          data-testid="ga4-end-date-clamped"
          className="flex items-start gap-2 rounded-lg border border-sky-200 bg-sky-50 px-4 py-3 text-xs text-sky-900"
        >
          <Info className="mt-0.5 h-4 w-4 shrink-0 text-sky-600" aria-hidden="true" />
          <span>
            The end date was moved back to the last complete day in the property time zone
            {propertyTimeZone ? ` (${propertyTimeZone})` : ''}, because GA4 data for later days is
            not final yet.
          </span>
        </div>
      )}
      {metadata?.has_limited_data && (
        <div
          data-testid="ga4-limited-data"
          className="flex items-start gap-2 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
        >
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
          <div className="space-y-1">
            <p className="font-semibold">This report has limited data</p>
            {flags.length > 0 ? (
              <ul className="list-disc space-y-0.5 pl-4">
                {flags.map((flag) => (
                  <li key={flag}>{flag}</li>
                ))}
              </ul>
            ) : (
              <p>GA4 reported limitations on this data.</p>
            )}
          </div>
        </div>
      )}
      {warnings.includes('comparison_incomplete') && (
        <div
          data-testid="ga4-comparison-incomplete"
          className="flex items-start gap-2 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
        >
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
          <span>
            The comparison is incomplete: the current or previous period has more than 1,000 rows,
            so keys beyond the first 1,000 of either period are missing from it.
          </span>
        </div>
      )}
      {other.map((warning) => (
        <div
          key={warning}
          data-testid="ga4-warning"
          data-warning={warning}
          className="rounded-lg border border-sky-200 bg-sky-50 px-4 py-3 text-xs text-sky-900"
        >
          <span className="font-mono font-semibold">{warning}</span>
          {warning === 'trend_truncated' && <span>: the trend was cut at 1,000 periods.</span>}
        </div>
      ))}
    </>
  );
}

function Diagnostics({ diagnostics, testId = 'ga4-diagnostic' }: { diagnostics: GA4Diagnostic[]; testId?: string }) {
  if (diagnostics.length === 0) {
    return null;
  }
  return (
    <ul className="space-y-2">
      {diagnostics.map((d) => (
        <li
          key={`${d.code}:${d.message}`}
          data-testid={testId}
          data-code={d.code}
          className={[
            'rounded-lg border px-4 py-3 text-xs',
            d.severity === 'info'
              ? 'border-slate-200 bg-slate-50 text-slate-700'
              : 'border-amber-300 bg-amber-50 text-amber-900',
          ].join(' ')}
        >
          <p>
            <span className="font-mono font-semibold">{d.code}</span>
            <span>: {d.message}</span>
          </p>
          {d.hosts && d.hosts.length > 0 && (
            <ul className="mt-1 flex flex-wrap gap-1">
              {d.hosts.map((host) => (
                <li key={host} className="rounded border border-amber-200 bg-white px-1.5 py-0.5 font-mono text-[11px]">
                  {host}
                </li>
              ))}
            </ul>
          )}
        </li>
      ))}
    </ul>
  );
}

// ---------------------------------------------------------------------------
// organic_overview
// ---------------------------------------------------------------------------

function OverviewView({ def, report }: { def: GA4ReportDef; report: GA4OverviewReport }) {
  const metrics = orderedKeys(def.metrics, [report.current, report.previous]);
  const trendMetrics = orderedKeys(def.metrics, report.trend.map((p) => p.metrics));
  const trend = report.request.trend || 'daily';
  return (
    <div className="space-y-4">
      <p className="text-xs text-slate-600">
        <span className="font-mono">{`${report.request.start_date} to ${report.request.end_date}`}</span>
        <span className="text-slate-500">
          {' '}
          vs previous{' '}
          <span className="font-mono">{`${report.request.previous_start_date} to ${report.request.previous_end_date}`}</span>
        </span>
      </p>
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-5">
        {metrics.map((m) => (
          <div
            key={m}
            data-testid={`ga4-overview-metric-${m}`}
            className="space-y-1 rounded-lg border border-slate-200 bg-white px-3 py-2.5"
          >
            <p className="text-[11px] font-medium tracking-wider text-slate-500 uppercase">{ga4MetricLabel(m)}</p>
            <p data-testid="ga4-overview-current" className="text-base font-semibold text-slate-900 tabular-nums">
              {formatGA4Metric(report.current, m)}
            </p>
            <p className="text-[11px] text-slate-500">
              Previous <span data-testid="ga4-overview-previous" className="tabular-nums">{formatGA4Metric(report.previous, m)}</span>
            </p>
            <p className="text-[11px] text-slate-500">
              Change <span data-testid="ga4-overview-change" className="tabular-nums">{formatPercentChange(report.comparison?.[m])}</span>
            </p>
          </div>
        ))}
      </div>
      <Diagnostics diagnostics={report.diagnostics} />
      {report.trend.length > 0 && (
        <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
          <table aria-label="Organic Overview trend" className="min-w-full divide-y divide-slate-200 text-left">
            <thead className="bg-slate-50">
              <tr>
                <th className={tableHeaderCellClass}>{trend === 'weekly' ? 'Week (GA4 yearWeek)' : 'Date'}</th>
                {trendMetrics.map((m) => (
                  <th key={m} className={tableHeaderCellClass}>
                    {ga4MetricLabel(m)}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-100">
              {report.trend.map((point) => (
                <tr key={point.period}>
                  <td className={`${tableCellClass} font-mono`} title={point.period}>
                    {formatGA4Period(point.period, trend)}
                  </td>
                  {trendMetrics.map((m) => (
                    <td key={m} className={tableCellClass}>
                      {formatGA4Metric(point.metrics, m)}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// measurement_health
// ---------------------------------------------------------------------------

function OnOff({ on }: { on: boolean }) {
  return (
    <span className={on ? 'text-emerald-700' : 'text-red-700'}>{on ? 'On' : 'Off'}</span>
  );
}

function HealthView({ report }: { report: GA4HealthReport }) {
  const s = report.summary;
  const definitions = [
    ...report.custom_definitions.dimensions.map((d) => ({ ...d, type: 'Dimension' })),
    ...report.custom_definitions.metrics.map((d) => ({ ...d, type: 'Metric' })),
  ];
  return (
    <div className="space-y-4">
      <dl className="grid gap-3 text-xs sm:grid-cols-3 lg:grid-cols-6">
        {[
          ['Issues', s.issue_count],
          ['Web streams', s.web_stream_count],
          ['Other streams', s.other_stream_count],
          ['Key events', s.key_event_count],
          ['Custom dimensions', s.custom_dimension_count],
          ['Custom metrics', s.custom_metric_count],
        ].map(([label, value]) => (
          <div key={label} className="rounded-lg border border-slate-200 bg-white px-3 py-2">
            <dt className="text-[11px] font-medium tracking-wider text-slate-500 uppercase">{label}</dt>
            <dd className="text-base font-semibold text-slate-900 tabular-nums">{formatCount(value as number)}</dd>
          </div>
        ))}
      </dl>

      {report.issues.length > 0 ? (
        <Diagnostics diagnostics={report.issues} testId="ga4-health-issue" />
      ) : (
        <p className="rounded-lg border border-emerald-200 bg-emerald-50 px-4 py-3 text-xs text-emerald-800">
          No measurement issues found.
        </p>
      )}

      <section className="space-y-2">
        <h3 className="text-xs font-semibold text-slate-800">Web streams</h3>
        {report.web_streams.length === 0 ? (
          <p className="text-xs text-slate-500">No web stream.</p>
        ) : (
          <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
            <table aria-label="Web streams" className="min-w-full divide-y divide-slate-200 text-left">
              <thead className="bg-slate-50">
                <tr>
                  <th className={tableHeaderCellClass}>Stream</th>
                  <th className={tableHeaderCellClass}>Default URI</th>
                  <th className={tableHeaderCellClass}>Enhanced Measurement</th>
                  <th className={tableHeaderCellClass}>Site Search</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-100">
                {report.web_streams.map((stream) => (
                  <tr key={stream.name}>
                    <td className={tableCellClass}>{stream.display_name || stream.name}</td>
                    <td className={`${tableCellClass} font-mono text-[11px]`}>{stream.default_uri || ABSENT}</td>
                    <td className={tableCellClass}>
                      <OnOff on={stream.enhanced_measurement.stream_enabled} />
                    </td>
                    <td className={tableCellClass}>
                      <OnOff on={stream.enhanced_measurement.stream_enabled && stream.enhanced_measurement.site_search_enabled} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {report.other_streams.length > 0 && (
          <p className="text-xs text-slate-600">
            Other streams:{' '}
            {report.other_streams.map((stream) => `${stream.display_name || stream.name} (${stream.type})`).join(', ')}
          </p>
        )}
      </section>

      <section className="space-y-2">
        <h3 className="text-xs font-semibold text-slate-800">Key events</h3>
        {report.key_events.length === 0 ? (
          <p className="text-xs text-slate-500">No key events configured.</p>
        ) : (
          <ul className="flex flex-wrap gap-1.5">
            {report.key_events.map((event) => (
              <li key={event.event_name} className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-[11px] text-slate-700">
                {event.event_name}
              </li>
            ))}
          </ul>
        )}
      </section>

      <section className="space-y-2">
        <h3 className="text-xs font-semibold text-slate-800">Custom definitions</h3>
        {definitions.length === 0 ? (
          <p className="text-xs text-slate-500">No custom dimensions or metrics.</p>
        ) : (
          <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
            <table aria-label="Custom definitions" className="min-w-full divide-y divide-slate-200 text-left">
              <thead className="bg-slate-50">
                <tr>
                  <th className={tableHeaderCellClass}>Name</th>
                  <th className={tableHeaderCellClass}>Parameter</th>
                  <th className={tableHeaderCellClass}>Scope</th>
                  <th className={tableHeaderCellClass}>Type</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-100">
                {definitions.map((d) => (
                  <tr key={`${d.type}:${d.parameter_name}`}>
                    <td className={tableCellClass}>{d.display_name}</td>
                    <td className={`${tableCellClass} font-mono text-[11px]`}>{d.parameter_name}</td>
                    <td className={tableCellClass}>{d.scope}</td>
                    <td className={tableCellClass}>{d.type}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Tabular reports
// ---------------------------------------------------------------------------

function SiteSearchStatus({ status }: { status: string }) {
  if (status === 'unknown') {
    return (
      <div
        data-testid="ga4-site-search-unknown"
        className="flex items-start gap-2 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-xs text-amber-900"
      >
        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
        <span>
          Site search activity is unknown: the report is limited or incomplete, so an empty or short
          list does not prove visitors do not search.
        </span>
      </div>
    );
  }
  if (status === 'none') {
    return (
      <div
        data-testid="ga4-site-search-none"
        className="flex items-start gap-2 rounded-lg border border-slate-200 bg-slate-50 px-4 py-3 text-xs text-slate-700"
      >
        <Info className="mt-0.5 h-4 w-4 shrink-0 text-slate-500" aria-hidden="true" />
        <span>
          No site search activity in this window. Check that site search measurement is on in
          Measurement Health.
        </span>
      </div>
    );
  }
  return (
    <p data-testid="ga4-site-search-detected" className="text-xs text-slate-600">
      Site search activity detected.
    </p>
  );
}

function MetricsTable({
  label,
  dims,
  metrics,
  rows,
}: {
  label: string;
  dims: string[];
  metrics: string[];
  rows: Array<{ dimensions: Record<string, string>; metrics: GA4Metrics }>;
}) {
  return (
    <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
      <table aria-label={label} className="min-w-full divide-y divide-slate-200 text-left">
        <thead className="bg-slate-50">
          <tr>
            {dims.map((d) => (
              <th key={d} className={tableHeaderCellClass}>
                {ga4DimensionLabel(d)}
              </th>
            ))}
            {metrics.map((m) => (
              <th key={m} className={tableHeaderCellClass}>
                {ga4MetricLabel(m)}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100">
          {rows.map((row, index) => (
            <tr key={index} data-testid="ga4-report-row">
              {dims.map((d) => (
                <td key={d} className={`${tableCellClass} max-w-md break-all whitespace-normal`}>
                  {formatDimension(d, row.dimensions[d])}
                </td>
              ))}
              {metrics.map((m) => (
                <td key={m} className={tableCellClass}>
                  {formatGA4Metric(row.metrics, m)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function ComparisonTable({ def, report, dims, metrics }: { def: GA4ReportDef; report: GA4TabularReport; dims: string[]; metrics: string[] }) {
  const comparison = report.comparison;
  if (!comparison) {
    return null;
  }
  return (
    <section className="space-y-2">
      <h3 className="text-xs font-semibold text-slate-800">
        Compared with{' '}
        <span className="font-mono">{`${comparison.previous_start_date} to ${comparison.previous_end_date}`}</span>
      </h3>
      <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
        <table aria-label={`${def.label} comparison`} className="min-w-full divide-y divide-slate-200 text-left">
          <thead className="bg-slate-50">
            <tr>
              {dims.map((d) => (
                <th key={d} className={tableHeaderCellClass}>
                  {ga4DimensionLabel(d)}
                </th>
              ))}
              {metrics.map((m) => (
                <th key={m} colSpan={3} className={tableHeaderCellClass}>
                  {ga4MetricLabel(m)} (current / previous / change)
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {comparison.rows.map((row, index) => (
              <tr key={index} data-testid="ga4-comparison-row">
                {dims.map((d) => (
                  <td key={d} className={tableCellClass}>
                    {formatDimension(d, row.key[d])}
                  </td>
                ))}
                {metrics.map((m) => [
                  <td key={`${m}:c`} className={tableCellClass}>
                    {formatGA4Metric(row.current, m)}
                  </td>,
                  <td key={`${m}:p`} className={`${tableCellClass} text-slate-500`}>
                    {formatGA4Metric(row.previous, m)}
                  </td>,
                  <td key={`${m}:d`} className={tableCellClass}>
                    {formatPercentChange(row.percent_change[m])}
                  </td>,
                ])}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

function TabularView({
  def,
  report,
  onPage,
}: {
  def: GA4ReportDef;
  report: GA4TabularReport;
  onPage: (offset: number) => void;
}) {
  const dims = orderedKeys(
    ga4DimensionColumns(def, report.request.breakdown ?? '', report.request.include_date),
    report.rows.map((r) => r.dimensions),
  );
  const metrics = orderedKeys(def.metrics, report.rows.map((r) => r.metrics));
  const coverage = report.diagnostic_coverage;
  const diagnosticsGated = coverage !== undefined && (!coverage.complete || coverage.limited_data);
  const { offset, limit } = report.request;
  const first = report.rows.length > 0 ? offset + 1 : 0;
  const last = offset + report.rows.length;

  return (
    <div className="space-y-4">
      {report.site_search_activity && <SiteSearchStatus status={report.site_search_activity.status} />}
      {diagnosticsGated && coverage && (
        <div
          data-testid="ga4-diagnostics-suppressed"
          className="rounded-lg border border-slate-300 bg-slate-50 px-4 py-3 text-xs text-slate-700"
        >
          Attribution diagnostics are withheld because they need the complete, unlimited report:
          fetched {formatCount(coverage.fetched_row_count)} of {formatCount(coverage.total_row_count)} rows
          {coverage.limited_data ? ', with limited data' : ''}.
        </div>
      )}
      {!diagnosticsGated && <Diagnostics diagnostics={report.diagnostics ?? []} />}

      {report.rows.length === 0 ? (
        <p className="rounded-xl border border-dashed border-slate-300 bg-white px-5 py-6 text-center text-xs text-slate-500">
          No rows for this window.
          {report.report_metadata.empty_reason ? ` GA4: ${report.report_metadata.empty_reason}` : ''}
        </p>
      ) : (
        <MetricsTable label={`${def.label} report`} dims={dims} metrics={metrics} rows={report.rows} />
      )}

      {(offset > 0 || report.page_info.has_more) && (
        <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-slate-600">
          <span>
            Rows {formatCount(first)} to {formatCount(last)} of {formatCount(report.total_row_count)}
          </span>
          <div className="flex gap-2">
            <button
              type="button"
              onClick={() => onPage(Math.max(0, offset - limit))}
              disabled={offset === 0}
              className={secondaryButtonClass}
            >
              <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Previous page</span>
            </button>
            <button
              type="button"
              onClick={() => report.page_info.next_offset !== null && onPage(report.page_info.next_offset)}
              disabled={!report.page_info.has_more || report.page_info.next_offset === null}
              className={secondaryButtonClass}
            >
              <span>Next page</span>
              <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
            </button>
          </div>
        </div>
      )}

      <ComparisonTable
        def={def}
        report={report}
        dims={orderedKeys(dims, report.comparison?.rows.map((r) => r.key) ?? [])}
        metrics={metrics}
      />
    </div>
  );
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

interface GA4ReportViewProps {
  def: GA4ReportDef;
  report: GA4ReportResponse;
  propertyTimeZone: string | null;
  onPage: (offset: number) => void;
}

export function GA4ReportView({ def, report, propertyTimeZone, onPage }: GA4ReportViewProps) {
  if (report.kind === 'measurement_health') {
    return (
      <div className="space-y-3">
        <Notices warnings={report.warnings} propertyTimeZone={propertyTimeZone} />
        <HealthView report={report} />
      </div>
    );
  }
  if (report.kind === 'organic_overview') {
    return (
      <div className="space-y-3">
        <Notices warnings={report.warnings} metadata={report.report_metadata} propertyTimeZone={propertyTimeZone} />
        <OverviewView def={def} report={report} />
      </div>
    );
  }
  return (
    <div className="space-y-3">
      <Notices warnings={report.warnings} metadata={report.report_metadata} propertyTimeZone={propertyTimeZone} />
      <TabularView def={def} report={report} onPage={onPage} />
    </div>
  );
}
