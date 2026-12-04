import * as Dialog from '@radix-ui/react-dialog';
import { AlertCircle, Loader2, X } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { errorText } from '../first-party/api';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { EMBED_WIDGET_TYPES, type CreateEmbedInput, type EmbedWidgetType } from './api';
import { WIDGET_LABELS } from './EmbedsTable';

const TITLE_MAX = 120;
const DATE_RANGES = [
  'last_7_days',
  'last_28_days',
  'last_3_months',
  'last_6_months',
  'last_12_months',
  'last_16_months',
] as const;
const GSC_DIMENSIONS = ['query', 'page', 'country', 'device', 'date', 'searchAppearance'] as const;

const inputClass =
  'mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none';

interface CreateEmbedModalProps {
  open: boolean;
  pending: boolean;
  error: unknown;
  onOpenChange: (open: boolean) => void;
  onCreate: (input: CreateEmbedInput) => void;
}

export function CreateEmbedModal({ open, pending, error, onOpenChange, onCreate }: CreateEmbedModalProps) {
  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-lg -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {open && <CreateEmbedForm pending={pending} error={error} onCreate={onCreate} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function CreateEmbedForm({
  pending,
  error,
  onCreate,
}: {
  pending: boolean;
  error: unknown;
  onCreate: (input: CreateEmbedInput) => void;
}) {
  const [title, setTitle] = useState('');
  const [widgetType, setWidgetType] = useState<EmbedWidgetType>('rank_overview');
  const [trackerId, setTrackerId] = useState('');
  const [dateRange, setDateRange] = useState<string>('last_28_days');
  const [dimensions, setDimensions] = useState<string[]>(['query']);
  const [snapshotKey, setSnapshotKey] = useState('');

  const canCreate = title.trim() !== '' && !pending;

  function buildConfig(): Record<string, unknown> {
    switch (widgetType) {
      case 'rank_overview':
        return trackerId.trim() ? { tracker_id: trackerId.trim() } : {};
      case 'search_console_performance':
        return dimensions.length > 0 ? { date_range: dateRange, dimensions } : { date_range: dateRange };
      case 'serp_results':
        return snapshotKey.trim() ? { snapshot_key: snapshotKey.trim() } : {};
    }
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canCreate) {
      return;
    }
    const config = buildConfig();
    onCreate({
      widget_type: widgetType,
      title: title.trim(),
      ...(Object.keys(config).length > 0 ? { config_json: config } : {}),
    });
  }

  function toggleDimension(dimension: string) {
    setDimensions((prev) => (prev.includes(dimension) ? prev.filter((d) => d !== dimension) : [...prev, dimension]));
  }

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">New embed</Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            A read-only widget you can place on an internal page or a client portal.
          </Dialog.Description>
        </div>
        <Dialog.Close asChild>
          <button
            type="button"
            aria-label="Close"
            className="rounded-md p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
          >
            <X className="h-4 w-4" aria-hidden="true" />
          </button>
        </Dialog.Close>
      </div>

      <div>
        <label htmlFor="embed-title" className="block text-xs font-medium text-slate-700">
          Title
        </label>
        <input
          id="embed-title"
          value={title}
          maxLength={TITLE_MAX}
          onChange={(e) => setTitle(e.target.value)}
          className={inputClass}
        />
      </div>

      <div>
        <label htmlFor="embed-widget-type" className="block text-xs font-medium text-slate-700">
          Widget type
        </label>
        <select
          id="embed-widget-type"
          value={widgetType}
          onChange={(e) => setWidgetType(e.target.value as EmbedWidgetType)}
          className={inputClass}
        >
          {EMBED_WIDGET_TYPES.map((type) => (
            <option key={type} value={type}>
              {WIDGET_LABELS[type]}
            </option>
          ))}
        </select>
      </div>

      {widgetType === 'rank_overview' && (
        <div>
          <label htmlFor="embed-tracker-id" className="block text-xs font-medium text-slate-700">
            Tracker ID (tracker_id)
          </label>
          <input
            id="embed-tracker-id"
            value={trackerId}
            onChange={(e) => setTrackerId(e.target.value)}
            placeholder="Optional; defaults to the project's first tracker"
            className={`${inputClass} font-mono`}
          />
        </div>
      )}

      {widgetType === 'search_console_performance' && (
        <>
          <div>
            <label htmlFor="embed-date-range" className="block text-xs font-medium text-slate-700">
              Default date range (date_range)
            </label>
            <select
              id="embed-date-range"
              value={dateRange}
              onChange={(e) => setDateRange(e.target.value)}
              className={inputClass}
            >
              {DATE_RANGES.map((range) => (
                <option key={range} value={range}>
                  {range}
                </option>
              ))}
            </select>
          </div>
          <fieldset>
            <legend className="block text-xs font-medium text-slate-700">Default dimensions (dimensions)</legend>
            <div className="mt-1 flex flex-wrap gap-3">
              {GSC_DIMENSIONS.map((dimension) => (
                <label key={dimension} className="inline-flex items-center gap-1.5 text-xs text-slate-700">
                  <input
                    type="checkbox"
                    checked={dimensions.includes(dimension)}
                    onChange={() => toggleDimension(dimension)}
                  />
                  {dimension}
                </label>
              ))}
            </div>
          </fieldset>
        </>
      )}

      {widgetType === 'serp_results' && (
        <div>
          <label htmlFor="embed-snapshot-key" className="block text-xs font-medium text-slate-700">
            Snapshot key (snapshot_key)
          </label>
          <input
            id="embed-snapshot-key"
            value={snapshotKey}
            onChange={(e) => setSnapshotKey(e.target.value)}
            placeholder="A recent SERP result id; results expire after 1 hour"
            className={`${inputClass} font-mono`}
          />
        </div>
      )}

      {error !== null && error !== undefined && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          {errorText(error)}
        </p>
      )}

      <div className="flex justify-end gap-2">
        <Dialog.Close asChild>
          <button type="button" className={secondaryButtonClass}>
            Cancel
          </button>
        </Dialog.Close>
        <button type="submit" disabled={!canCreate} className={primaryButtonClass}>
          {pending && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
          Create embed
        </button>
      </div>
    </form>
  );
}
