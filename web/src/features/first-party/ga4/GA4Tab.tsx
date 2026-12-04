import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, BarChart3, Loader2, Lock, RefreshCw } from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { useWorkspace } from '../../../components/AppShell';
import { classifyGoogleError, errorText } from '../api';
import { cardClass, secondaryButtonClass } from '../format';
import { ga4ReportQueryPrefix, type GoogleBannerInputs } from '../useGoogleConnection';
import { ga4ApiNameForKind, runGA4Report, type GA4Channel, type GA4ReportKind, type GA4Trend } from './api';
import {
  DEFAULT_GA4_CONTROLS,
  GA4_BREAKDOWN_LABELS,
  GA4_CHANNEL_LABELS,
  GA4_REPORTS,
  GA4_TREND_LABELS,
  buildGA4ReportRequest,
  compareSupported,
  effectiveBreakdown,
  ga4ReportDef,
  type GA4ReportControls,
  type GA4ReportDef,
} from './ga4Reports';
import { GA4ReportView } from './GA4ReportView';

// The GA4 organic analytics tab: a selector over the eight organic analytics reports, the
// controls the selected report accepts (from GA4_REPORTS), and the report. It
// mounts only for an active ga4 grant with a bound property.

const controlLabelClass = 'text-[11px] font-medium tracking-wider text-slate-500 uppercase';
const selectClass =
  'rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none';

function ChannelControl({
  def,
  channel,
  onChange,
}: {
  def: GA4ReportDef;
  channel: GA4Channel;
  onChange: (channel: GA4Channel) => void;
}) {
  if (def.channel === 'none') {
    return null;
  }
  if (def.channel !== 'toggle') {
    return (
      <div className="space-y-1">
        <p className={controlLabelClass}>Channel</p>
        <span
          data-testid="ga4-channel-locked"
          title="This report's channel is fixed"
          className="inline-flex items-center gap-1 rounded-full border border-slate-200 bg-slate-50 px-2.5 py-1 text-xs text-slate-700"
        >
          <Lock className="h-3 w-3 text-slate-400" aria-hidden="true" />
          {GA4_CHANNEL_LABELS[def.channel]}
        </span>
      </div>
    );
  }
  return (
    <div className="space-y-1">
      <p className={controlLabelClass}>Channel</p>
      <div role="radiogroup" aria-label="Channel" className="flex gap-1">
        {(['organic_search', 'all'] as const).map((value) => (
          <label
            key={value}
            className={[
              'inline-flex cursor-pointer items-center gap-1.5 rounded-lg border px-2.5 py-1 text-xs',
              channel === value ? 'border-slate-900 bg-slate-900 text-white' : 'border-slate-300 bg-white text-slate-700',
            ].join(' ')}
          >
            <input
              type="radio"
              name="ga4-channel"
              value={value}
              checked={channel === value}
              onChange={() => onChange(value)}
              className="sr-only"
            />
            {GA4_CHANNEL_LABELS[value]}
          </label>
        ))}
      </div>
    </div>
  );
}

interface GA4TabProps {
  projectId: string;
  propertyId: string | null;
  propertyName: string | null;
  propertyTimeZone: string | null;
  renderBanners: (inputs: GoogleBannerInputs) => ReactNode;
}

export function GA4Tab({ projectId, propertyId, propertyName, propertyTimeZone, renderBanners }: GA4TabProps) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const [kind, setKind] = useState<GA4ReportKind>(GA4_REPORTS[0]!.kind);
  const [controls, setControls] = useState<GA4ReportControls>(DEFAULT_GA4_CONTROLS);

  const def = ga4ReportDef(kind);
  const body = buildGA4ReportRequest(def, controls);
  // The bound property is part of the key, so a rebind never serves the old
  // property's cached report.
  const queryKey = [...ga4ReportQueryPrefix(projectId), propertyId, kind, body] as const;

  const query = useQuery({
    queryKey,
    queryFn: () => runGA4Report(projectId, kind, body),
    enabled: isAuthenticated,
    staleTime: 5 * 60_000,
  });
  const refresh = useMutation({
    mutationFn: () => runGA4Report(projectId, kind, { ...body, refresh: true }),
    onSuccess: (data) => queryClient.setQueryData(queryKey, data),
  });

  function update(patch: Partial<GA4ReportControls>) {
    refresh.reset();
    setControls((prev) => ({ ...prev, offset: 0, ...patch }));
  }

  function selectKind(next: GA4ReportKind) {
    if (next === kind) {
      return;
    }
    refresh.reset();
    setKind(next);
    setControls((prev) => ({
      ...prev,
      breakdown: '',
      includeDate: false,
      comparePreviousPeriod: false,
      offset: 0,
    }));
  }

  const error = refresh.error ?? query.error;
  const showInlineError = error !== null && classifyGoogleError(error) === 'other';
  const result = query.data;
  const breakdown = effectiveBreakdown(def, controls.breakdown);

  return (
    <div className="space-y-4">
      {renderBanners({ bannerOnlyErrors: error ? [error] : [], apiName: ga4ApiNameForKind(kind) })}

      <section className={`${cardClass} space-y-4`}>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="flex items-center gap-2">
              <BarChart3 className="h-4 w-4 text-slate-700" aria-hidden="true" />
              <h2 className="text-sm font-semibold text-slate-900">Google Analytics 4</h2>
            </div>
            <p className="mt-1 text-xs text-slate-600">
              {propertyName ?? propertyId}
              {propertyId && propertyName && <span className="ml-1 font-mono text-slate-500">{propertyId}</span>}
              {propertyTimeZone && (
                <span className="text-slate-500"> - dates follow the property time zone ({propertyTimeZone})</span>
              )}
            </p>
          </div>
          <button
            type="button"
            onClick={() => refresh.mutate()}
            disabled={refresh.isPending || query.isFetching}
            className={secondaryButtonClass}
          >
            {refresh.isPending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Refresh</span>
          </button>
        </div>

        <div role="tablist" aria-label="GA4 reports" className="flex flex-wrap gap-1">
          {GA4_REPORTS.map((report) => {
            const selected = report.kind === kind;
            return (
              <button
                key={report.kind}
                type="button"
                role="tab"
                aria-selected={selected}
                onClick={() => selectKind(report.kind)}
                className={[
                  'rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors',
                  selected
                    ? 'border-slate-900 bg-slate-900 text-white'
                    : 'border-slate-200 bg-white text-slate-600 hover:border-slate-300 hover:text-slate-900',
                ].join(' ')}
              >
                {report.label}
              </button>
            );
          })}
        </div>
        <p className="text-xs text-slate-600">{def.description}</p>

        <div className="flex flex-wrap items-end gap-4">
          <ChannelControl def={def} channel={controls.channel} onChange={(channel) => update({ channel })} />

          {def.breakdowns.length > 0 && (
            <label className="space-y-1">
              <span className={`block ${controlLabelClass}`}>Breakdown</span>
              <select
                aria-label="Breakdown"
                value={breakdown}
                onChange={(event) => update({ breakdown: event.target.value, comparePreviousPeriod: false })}
                className={selectClass}
              >
                {def.breakdowns.map((value) => (
                  <option key={value} value={value}>
                    {GA4_BREAKDOWN_LABELS[value] ?? value}
                  </option>
                ))}
              </select>
            </label>
          )}

          {def.trend && (
            <label className="space-y-1">
              <span className={`block ${controlLabelClass}`}>Trend</span>
              <select
                aria-label="Trend"
                value={controls.trend}
                onChange={(event) => update({ trend: event.target.value as GA4Trend })}
                className={selectClass}
              >
                {(Object.keys(GA4_TREND_LABELS) as GA4Trend[]).map((value) => (
                  <option key={value} value={value}>
                    {GA4_TREND_LABELS[value]}
                  </option>
                ))}
              </select>
            </label>
          )}

          {def.dated && (
            <>
              <label className="space-y-1">
                <span className={`block ${controlLabelClass}`}>Start date</span>
                <input
                  type="date"
                  aria-label="Start date"
                  value={controls.startDate}
                  onChange={(event) => update({ startDate: event.target.value })}
                  className={selectClass}
                />
              </label>
              <label className="space-y-1">
                <span className={`block ${controlLabelClass}`}>End date</span>
                <input
                  type="date"
                  aria-label="End date"
                  value={controls.endDate}
                  onChange={(event) => update({ endDate: event.target.value })}
                  className={selectClass}
                />
              </label>
            </>
          )}

          {def.includeDate && (
            <label className="inline-flex items-center gap-1.5 text-xs text-slate-700">
              <input
                type="checkbox"
                checked={controls.includeDate}
                onChange={(event) => update({ includeDate: event.target.checked })}
              />
              Include date
            </label>
          )}

          {compareSupported(def, controls.breakdown) && (
            <label className="inline-flex items-center gap-1.5 text-xs text-slate-700">
              <input
                type="checkbox"
                checked={controls.comparePreviousPeriod}
                onChange={(event) => update({ comparePreviousPeriod: event.target.checked })}
              />
              Compare previous period
            </label>
          )}
        </div>
        {def.dated && (
          <p className="text-[11px] text-slate-500">
            Leave both dates empty for the last 28 complete days. A range needs both dates.
          </p>
        )}
      </section>

      {query.isPending && isAuthenticated && !error && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Running {def.label}...
        </p>
      )}

      {showInlineError && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(error)}</span>
        </div>
      )}

      {result && result.kind === kind && (
        <GA4ReportView
          def={def}
          report={result}
          propertyTimeZone={propertyTimeZone}
          onPage={(offset) => {
            refresh.reset();
            setControls((prev) => ({ ...prev, offset }));
          }}
        />
      )}
    </div>
  );
}
