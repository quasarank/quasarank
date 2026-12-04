import * as Dialog from '@radix-ui/react-dialog';
import { useQuery } from '@tanstack/react-query';
import { AlertCircle, Loader2, X } from 'lucide-react';
import { useMemo, useState, type FormEvent } from 'react';
import {
  fetchKeywordCountries,
  type CreateRankConfigInput,
  type KeywordCountryInfo,
  type RankConfig,
  type RankDevices,
  type RankScheduleInterval,
  type UpdateRankConfigInput,
} from '../../lib/api';
import { LANGUAGE_LABELS, getLanguageLabel, normalizeClientDomain } from '../../lib/markets';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { rankErrorCopy } from './rankFormat';
import { useRankConfigMutations } from './useRankTracking';

const SERP_DEPTHS = [10, 20, 30, 40, 50, 60, 70, 80, 90, 100];
const DEVICE_OPTIONS: ReadonlyArray<{ value: RankDevices; label: string }> = [
  { value: 'both', label: 'Desktop + Mobile' },
  { value: 'desktop', label: 'Desktop' },
  { value: 'mobile', label: 'Mobile' },
];
const SCHEDULE_OPTIONS: ReadonlyArray<{ value: RankScheduleInterval; label: string }> = [
  { value: 'manual', label: 'Manual' },
  { value: 'daily', label: 'Daily' },
  { value: 'weekly', label: 'Weekly' },
  { value: 'monthly', label: 'Monthly' },
];

const fieldClass =
  'mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none';
const labelClass = 'block text-xs font-medium text-slate-700';

export type RankConfigModalState = { mode: 'create' } | { mode: 'edit'; config: RankConfig };

interface FormValues {
  domain: string;
  locationCode: number | null;
  languageCode: string;
  locationName: string;
  devices: RankDevices;
  serpDepth: number;
  schedule: RankScheduleInterval;
}

function initialValues(
  state: RankConfigModalState,
  defaults: { domain: string | null; locationCode: number | null; languageCode: string | null },
): FormValues {
  if (state.mode === 'edit') {
    const c = state.config;
    return {
      domain: c.domain,
      locationCode: c.location_code,
      languageCode: c.language_code,
      locationName: c.location_name ?? '',
      devices: c.devices,
      serpDepth: c.serp_depth,
      schedule: c.schedule_interval,
    };
  }
  // Locked UI defaults (Spec 3.1): both devices, top 20, weekly.
  return {
    domain: defaults.domain ?? '',
    locationCode: defaults.locationCode,
    languageCode: defaults.languageCode ?? 'en',
    locationName: '',
    devices: 'both',
    serpDepth: 20,
    schedule: 'weekly',
  };
}

/** Every supported SERP language, so a language is chosen independently of the country. */
function languageOptions(country: KeywordCountryInfo | undefined, current: string): string[] {
  const codes = new Set<string>(Object.keys(LANGUAGE_LABELS));
  for (const code of country?.languages ?? []) {
    codes.add(code);
  }
  if (current) {
    codes.add(current);
  }
  return [...codes].sort((a, b) => getLanguageLabel(a).localeCompare(getLanguageLabel(b)));
}

interface RankTrackingConfigModalProps {
  projectId: string;
  state: RankConfigModalState | null;
  defaults: { domain: string | null; locationCode: number | null; languageCode: string | null };
  onClose: () => void;
  onSaved: (config: RankConfig) => void;
  onArchived: (configId: string) => void;
}

export function RankTrackingConfigModal(props: RankTrackingConfigModalProps) {
  const { state, onClose } = props;
  return (
    <Dialog.Root
      open={state !== null}
      onOpenChange={(open) => {
        if (!open) {
          onClose();
        }
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-lg -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {state && <ConfigForm {...props} state={state} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function ConfigForm({
  projectId,
  state,
  defaults,
  onSaved,
  onArchived,
}: RankTrackingConfigModalProps & { state: RankConfigModalState }) {
  const [values, setValues] = useState<FormValues>(() => initialValues(state, defaults));
  const [localError, setLocalError] = useState<string | null>(null);
  const { create, update, archive } = useRankConfigMutations(projectId);

  const countriesQuery = useQuery({
    queryKey: ['keyword-countries', projectId],
    queryFn: () => fetchKeywordCountries(projectId),
    staleTime: Infinity,
    retry: false,
  });
  const countries = useMemo(() => countriesQuery.data?.countries ?? [], [countriesQuery.data]);
  const selectedCountry = countries.find((c) => c.code === values.locationCode);
  // A new tracker falls back to the first market; an edit never moves the stored market.
  const fallbackCountry = state.mode === 'create' ? countries[0] : undefined;
  const effectiveCountry = selectedCountry ?? fallbackCountry;
  const effectiveLocation = effectiveCountry?.code ?? values.locationCode;
  const languages = languageOptions(effectiveCountry, values.languageCode);

  const isEdit = state.mode === 'edit';
  const saving = create.isPending || update.isPending;
  const mutationError = create.error ?? update.error ?? archive.error;

  function set<K extends keyof FormValues>(key: K, value: FormValues[K]) {
    setValues((prev) => ({ ...prev, [key]: value }));
  }

  function handleCountryChange(code: number) {
    const country = countries.find((c) => c.code === code);
    setValues((prev) => ({
      ...prev,
      locationCode: code,
      languageCode: country?.default_language ?? prev.languageCode,
    }));
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setLocalError(null);
    const domain = normalizeClientDomain(values.domain);
    if (!domain) {
      setLocalError('Enter a valid public domain, for example example.com.');
      return;
    }
    const countryCode =
      effectiveCountry?.iso_country ?? (state.mode === 'edit' ? state.config.country_code : null);
    if (countryCode === null || effectiveLocation === null) {
      setLocalError('Choose a country.');
      return;
    }
    const locationName = values.locationName.trim();
    const full: CreateRankConfigInput = {
      domain,
      country_code: countryCode,
      location_code: effectiveLocation,
      language_code: values.languageCode,
      ...(locationName ? { location_name: locationName } : {}),
      devices: values.devices,
      serp_depth: values.serpDepth,
      schedule_interval: values.schedule,
    };

    if (state.mode === 'create') {
      create.mutate(full, { onSuccess: (res) => onSaved(res.config) });
      return;
    }

    // PATCH only the changed fields, so an unchanged market never re-runs the location probe.
    const current = state.config;
    const patch: UpdateRankConfigInput = {};
    if (full.domain !== current.domain) {
      patch.domain = full.domain;
    }
    if (full.location_code !== current.location_code) {
      patch.location_code = full.location_code;
      patch.country_code = full.country_code;
    }
    if (full.language_code !== current.language_code) {
      patch.language_code = full.language_code;
    }
    if (locationName !== (current.location_name ?? '')) {
      patch.location_name = locationName;
    }
    if (full.devices !== current.devices) {
      patch.devices = full.devices;
    }
    if (full.serp_depth !== current.serp_depth) {
      patch.serp_depth = full.serp_depth;
    }
    if (full.schedule_interval !== current.schedule_interval) {
      patch.schedule_interval = full.schedule_interval;
    }
    if (Object.keys(patch).length === 0) {
      onSaved(current);
      return;
    }
    update.mutate({ configId: current.id, patch }, { onSuccess: (res) => onSaved(res.config) });
  }

  return (
    <form onSubmit={handleSubmit} noValidate>
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">
            {isEdit ? 'Edit rank tracker' : 'Add rank tracker'}
          </Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            Track organic Google positions for one domain in one market. Saving never starts a paid
            check.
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

      <div className="mt-5 grid grid-cols-2 gap-4">
        <div className="col-span-2">
          <label htmlFor="rank-config-domain" className={labelClass}>
            Domain
          </label>
          <input
            id="rank-config-domain"
            type="text"
            value={values.domain}
            onChange={(e) => set('domain', e.target.value)}
            className={fieldClass}
            autoComplete="off"
          />
        </div>

        <div>
          <label htmlFor="rank-config-country" className={labelClass}>
            Country
          </label>
          <select
            id="rank-config-country"
            value={effectiveLocation ?? ''}
            onChange={(e) => handleCountryChange(Number(e.target.value))}
            disabled={countries.length === 0}
            className={fieldClass}
          >
            {countries.map((c) => (
              <option key={c.code} value={c.code}>
                {c.label}
              </option>
            ))}
          </select>
          {countriesQuery.isLoading && (
            <p className="mt-1 flex items-center gap-1 text-[11px] text-slate-500">
              <Loader2 className="h-3 w-3 animate-spin" aria-hidden="true" />
              Loading markets...
            </p>
          )}
        </div>

        <div>
          <label htmlFor="rank-config-language" className={labelClass}>
            SERP language
          </label>
          <select
            id="rank-config-language"
            value={values.languageCode}
            onChange={(e) => set('languageCode', e.target.value)}
            className={fieldClass}
          >
            {languages.map((code) => (
              <option key={code} value={code}>
                {getLanguageLabel(code)} ({code})
              </option>
            ))}
          </select>
        </div>

        <div className="col-span-2">
          <label htmlFor="rank-config-city" className={labelClass}>
            City (optional)
          </label>
          <input
            id="rank-config-city"
            type="text"
            placeholder="Austin,Texas,United States"
            value={values.locationName}
            onChange={(e) => set('locationName', e.target.value)}
            className={fieldClass}
            autoComplete="off"
          />
        </div>

        <div>
          <label htmlFor="rank-config-devices" className={labelClass}>
            Devices
          </label>
          <select
            id="rank-config-devices"
            value={values.devices}
            onChange={(e) => set('devices', e.target.value as RankDevices)}
            className={fieldClass}
          >
            {DEVICE_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        </div>

        <div>
          <label htmlFor="rank-config-depth" className={labelClass}>
            SERP depth
          </label>
          <select
            id="rank-config-depth"
            value={values.serpDepth}
            onChange={(e) => set('serpDepth', Number(e.target.value))}
            className={fieldClass}
          >
            {SERP_DEPTHS.map((d) => (
              <option key={d} value={d}>
                Top {d}
              </option>
            ))}
          </select>
        </div>

        <div className="col-span-2">
          <label htmlFor="rank-config-schedule" className={labelClass}>
            Schedule
          </label>
          <select
            id="rank-config-schedule"
            value={values.schedule}
            onChange={(e) => set('schedule', e.target.value as RankScheduleInterval)}
            className={fieldClass}
          >
            {SCHEDULE_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        </div>
      </div>

      {(localError || mutationError) && (
        <p
          role="alert"
          data-testid="rank-config-error"
          className="mt-4 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>{localError ?? rankErrorCopy(mutationError, 'config')}</span>
        </p>
      )}

      <div className="mt-6 flex items-center justify-between gap-2">
        {state.mode === 'edit' ? (
          <button
            type="button"
            className={secondaryButtonClass}
            disabled={archive.isPending}
            onClick={() =>
              archive.mutate(state.config.id, { onSuccess: () => onArchived(state.config.id) })
            }
          >
            Archive tracker
          </button>
        ) : (
          <span />
        )}
        <div className="flex items-center gap-2">
          <Dialog.Close asChild>
            <button type="button" className={secondaryButtonClass}>
              Cancel
            </button>
          </Dialog.Close>
          <button type="submit" className={primaryButtonClass} disabled={saving}>
            {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
            {isEdit ? 'Save tracker' : 'Create tracker'}
          </button>
        </div>
      </div>
    </form>
  );
}
