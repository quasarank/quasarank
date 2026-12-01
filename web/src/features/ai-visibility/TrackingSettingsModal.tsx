import * as Dialog from '@radix-ui/react-dialog';
import { AlertCircle, AlertTriangle, Loader2, Plus, Trash2, X } from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  saveAIVisTracker,
  setAIVisSchedule,
  type AIVisEngine,
  type AIVisEngineCapability,
  type AIVisScheduleInterval,
  type AIVisTrackerCompetitor,
  type AIVisTrackerState,
} from '../../lib/api';
import {
  DEFAULT_LANGUAGE,
  DEFAULT_LOCATION_CODE,
  DEFAULT_MARKET_COUNTRY,
} from '../../lib/markets';
import { formatEngineLabel } from './AnswerEvidenceDrawer';
import {
  ALL_LANGUAGE_LABELS,
  ALL_MARKET_OPTIONS,
  getAnyMarketByLocationCode,
} from './aivisMarkets';

const ALL_ENGINES: readonly AIVisEngine[] = [
  'chatgpt',
  'gemini',
  'google_ai_overview',
  'google_ai_mode',
  'claude',
  'perplexity',
];

export interface TrackingSettingsModalProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  projectId: string;
  trackerState: AIVisTrackerState;
  defaultCountry?: string;
  defaultLocationCode?: number;
  defaultLanguage?: string;
  onSaved: () => void;
}

export function TrackingSettingsModal({
  open,
  onOpenChange,
  projectId,
  trackerState,
  defaultCountry = DEFAULT_MARKET_COUNTRY,
  defaultLocationCode = DEFAULT_LOCATION_CODE,
  defaultLanguage = DEFAULT_LANGUAGE,
  onSaved,
}: TrackingSettingsModalProps) {
  const tracker = trackerState.tracker;

  const [targetBrandName, setTargetBrandName] = useState('');
  const [targetBrandDomain, setTargetBrandDomain] = useState('');
  const [aliasesInput, setAliasesInput] = useState('');
  const [competitors, setCompetitors] = useState<AIVisTrackerCompetitor[]>([]);
  const [selectedEngines, setSelectedEngines] = useState<AIVisEngine[]>(['chatgpt', 'gemini']);
  const [locationCode, setLocationCode] = useState<number>(defaultLocationCode);
  const [countryCode, setCountryCode] = useState<string>(defaultCountry);
  const [languageCode, setLanguageCode] = useState<string>(defaultLanguage);
  const [scheduleEnabled, setScheduleEnabled] = useState<boolean>(true);
  const [scheduleInterval, setScheduleInterval] = useState<AIVisScheduleInterval>('weekly');
  const [saving, setSaving] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const wasOpenRef = useRef(false);

  useEffect(() => {
    if (!open) {
      wasOpenRef.current = false;
      return;
    }
    if (wasOpenRef.current) {
      return;
    }
    wasOpenRef.current = true;
    setTargetBrandName(tracker?.target_brand_name ?? '');
    setTargetBrandDomain(tracker?.target_brand_domain ?? '');
    setAliasesInput((tracker?.brand_aliases ?? []).join(', '));
    setCompetitors(tracker?.competitors ?? []);
    setSelectedEngines(
      tracker?.active_engines && tracker.active_engines.length > 0
        ? [...tracker.active_engines]
        : trackerState.engines.length > 0
          ? [...trackerState.engines]
          : ['chatgpt', 'gemini'],
    );
    setLocationCode(tracker?.location_code ?? defaultLocationCode);
    setCountryCode(tracker?.country_code ?? defaultCountry);
    setLanguageCode(tracker?.language_code ?? defaultLanguage);
    setScheduleEnabled(tracker?.enabled ?? true);
    setScheduleInterval(tracker?.schedule_interval ?? 'weekly');
    setErrorMessage(null);
  }, [open, tracker, trackerState.engines, defaultLocationCode, defaultCountry, defaultLanguage]);

  const capabilityByEngine = useMemo(() => {
    const map = new Map<AIVisEngine, AIVisEngineCapability>();
    for (const cap of trackerState.capabilities) {
      map.set(cap.engine, cap);
    }
    return map;
  }, [trackerState.capabilities]);

  const isEngineUnsupported = (engine: AIVisEngine, loc: number): boolean => {
    const cap = capabilityByEngine.get(engine);
    if (!cap) {
      return false;
    }
    return cap.unsupported_location_codes.includes(loc);
  };

  const selectedMarketOption = getAnyMarketByLocationCode(locationCode);

  const handleMarketChange = (nextLocStr: string) => {
    const nextLoc = Number(nextLocStr);
    if (!Number.isInteger(nextLoc) || nextLoc <= 0) {
      return;
    }
    setLocationCode(nextLoc);
    const opt = getAnyMarketByLocationCode(nextLoc);
    if (opt) {
      setCountryCode(opt.country);
      if (!opt.googleAdsOnly && !opt.languages.includes(languageCode)) {
        setLanguageCode(opt.defaultLanguage);
      }
    }
  };

  const toggleEngine = (engine: AIVisEngine) => {
    if (isEngineUnsupported(engine, locationCode)) {
      return;
    }
    setSelectedEngines((prev) =>
      prev.includes(engine) ? prev.filter((e) => e !== engine) : [...prev, engine],
    );
  };

  const addCompetitorRow = () => {
    setCompetitors((prev) => [...prev, { name: '', domain: '' }]);
  };

  const updateCompetitor = (index: number, field: 'name' | 'domain', value: string) => {
    setCompetitors((prev) =>
      prev.map((item, i) => (i === index ? { ...item, [field]: value } : item)),
    );
  };

  const removeCompetitor = (index: number) => {
    setCompetitors((prev) => prev.filter((_, i) => i !== index));
  };

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setErrorMessage(null);

    const supportedSelected = selectedEngines.filter((eng) => !isEngineUnsupported(eng, locationCode));
    if (supportedSelected.length === 0) {
      setErrorMessage('Select at least one engine supported in the chosen target market.');
      return;
    }

    const aliases = aliasesInput
      .split(',')
      .map((s) => s.trim())
      .filter((s) => s.length > 0);

    const cleanedCompetitors = competitors
      .map((c) => ({
        name: c.name.trim(),
        domain: c.domain.trim(),
        ...(c.aliases && c.aliases.length > 0 ? { aliases: c.aliases } : {}),
      }))
      .filter((c) => c.name.length > 0 && c.domain.length > 0);

    setSaving(true);
    let trackerSaved = false;
    try {
      await saveAIVisTracker(projectId, {
        target_brand_name: targetBrandName.trim() || null,
        target_brand_domain: targetBrandDomain.trim() || null,
        brand_aliases: aliases,
        competitors: cleanedCompetitors,
        engines: supportedSelected,
        country_code: countryCode,
        location_code: locationCode,
        language_code: languageCode,
      });
      trackerSaved = true;

      if (
        !tracker ||
        tracker.enabled !== scheduleEnabled ||
        tracker.schedule_interval !== scheduleInterval
      ) {
        await setAIVisSchedule(projectId, {
          enabled: scheduleEnabled,
          schedule_interval: scheduleInterval,
        });
      }

      onSaved();
      onOpenChange(false);
    } catch (err) {
      if (trackerSaved) {
        onSaved();
      }
      setErrorMessage(err instanceof Error ? err.message : 'Unable to save tracking settings.');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 flex max-h-[90vh] w-full max-w-2xl -translate-x-1/2 -translate-y-1/2 flex-col rounded-xl border border-slate-200 bg-white shadow-2xl focus:outline-none">
          <div className="flex items-center justify-between border-b border-slate-200 px-6 py-4">
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Tracking Settings
              </Dialog.Title>
              <Dialog.Description className="mt-0.5 text-xs text-slate-500">
                Configure target brand identity, tracked competitors, market, engines, and schedule.
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close"
                className="rounded-lg p-1.5 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>

          <form onSubmit={handleSubmit} className="flex flex-1 flex-col overflow-hidden">
            <div className="flex-1 space-y-5 overflow-y-auto px-6 py-5">
              {errorMessage && (
                <div
                  role="alert"
                  className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
                >
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                  <span>{errorMessage}</span>
                </div>
              )}

              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="aivis-brand-name"
                    className="block text-xs font-medium text-slate-700"
                  >
                    Target Brand Override
                  </label>
                  <input
                    id="aivis-brand-name"
                    type="text"
                    value={targetBrandName}
                    onChange={(e) => setTargetBrandName(e.target.value)}
                    placeholder="Inherits project brand"
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="aivis-brand-domain"
                    className="block text-xs font-medium text-slate-700"
                  >
                    Target Brand Domain
                  </label>
                  <input
                    id="aivis-brand-domain"
                    type="text"
                    value={targetBrandDomain}
                    onChange={(e) => setTargetBrandDomain(e.target.value)}
                    placeholder="acme.io"
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>

              <div>
                <label
                  htmlFor="aivis-brand-aliases"
                  className="block text-xs font-medium text-slate-700"
                >
                  Brand Aliases (comma-separated, max 20)
                </label>
                <input
                  id="aivis-brand-aliases"
                  type="text"
                  value={aliasesInput}
                  onChange={(e) => setAliasesInput(e.target.value)}
                  placeholder="Acme Cloud, Acme Platform"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div>
                <div className="flex items-center justify-between">
                  <span className="text-xs font-medium text-slate-700">Competitors</span>
                  <button
                    type="button"
                    onClick={addCompetitorRow}
                    className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                    <span>Add Competitor</span>
                  </button>
                </div>
                {competitors.length > 0 && (
                  <div className="mt-2 space-y-2">
                    {competitors.map((comp, idx) => (
                      <div key={idx} className="flex items-center gap-2">
                        <input
                          type="text"
                          aria-label={`Competitor ${idx + 1} name`}
                          value={comp.name}
                          onChange={(e) => updateCompetitor(idx, 'name', e.target.value)}
                          placeholder="Competitor name"
                          className="w-1/2 rounded-lg border border-slate-300 px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                        />
                        <input
                          type="text"
                          aria-label={`Competitor ${idx + 1} domain`}
                          value={comp.domain}
                          onChange={(e) => updateCompetitor(idx, 'domain', e.target.value)}
                          placeholder="competitor.com"
                          className="w-1/2 rounded-lg border border-slate-300 px-2.5 py-1.5 font-mono text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                        />
                        <button
                          type="button"
                          aria-label={`Remove competitor ${idx + 1}`}
                          onClick={() => removeCompetitor(idx)}
                          className="rounded-lg p-1.5 text-slate-400 hover:bg-red-50 hover:text-red-600"
                        >
                          <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                        </button>
                      </div>
                    ))}
                  </div>
                )}
              </div>

              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="aivis-market-select"
                    className="block text-xs font-medium text-slate-700"
                  >
                    Target Market
                  </label>
                  <select
                    id="aivis-market-select"
                    aria-label="Target market"
                    value={String(locationCode)}
                    onChange={(e) => handleMarketChange(e.target.value)}
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  >
                    {!selectedMarketOption && (
                      <option value={String(locationCode)}>
                        {countryCode} (Location {locationCode})
                      </option>
                    )}
                    {ALL_MARKET_OPTIONS.map((opt) => (
                      <option key={opt.locationCode} value={String(opt.locationCode)}>
                        {opt.label} ({opt.country})
                      </option>
                    ))}
                  </select>
                </div>

                <div>
                  <label
                    htmlFor="aivis-language-select"
                    className="block text-xs font-medium text-slate-700"
                  >
                    Language
                  </label>
                  <select
                    id="aivis-language-select"
                    aria-label="Language"
                    value={languageCode}
                    onChange={(e) => setLanguageCode(e.target.value)}
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  >
                    {!(languageCode in ALL_LANGUAGE_LABELS) && (
                      <option value={languageCode}>{languageCode}</option>
                    )}
                    {Object.entries(ALL_LANGUAGE_LABELS).map(([code, label]) => (
                      <option key={code} value={code}>
                        {label} ({code})
                      </option>
                    ))}
                  </select>
                </div>
              </div>

              <div>
                <span className="block text-xs font-medium text-slate-700">AI Engines (1–6)</span>
                <div className="mt-2 grid grid-cols-1 gap-2 sm:grid-cols-2">
                  {ALL_ENGINES.map((engine) => {
                    const cap = capabilityByEngine.get(engine);
                    const unsupported = isEngineUnsupported(engine, locationCode);
                    const checked = !unsupported && selectedEngines.includes(engine);
                    return (
                      <label
                        key={engine}
                        className={[
                          'flex items-start gap-2.5 rounded-lg border p-3 text-xs transition-colors',
                          unsupported
                            ? 'cursor-not-allowed border-amber-200 bg-amber-50/60 text-slate-500'
                            : checked
                              ? 'cursor-pointer border-slate-900 bg-slate-50 text-slate-900'
                              : 'cursor-pointer border-slate-200 bg-white text-slate-700 hover:bg-slate-50',
                        ].join(' ')}
                      >
                        <input
                          type="checkbox"
                          checked={checked}
                          disabled={unsupported}
                          onChange={() => toggleEngine(engine)}
                          className="mt-0.5 h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900 disabled:opacity-50"
                        />
                        <div className="min-w-0 flex-1">
                          <span className="block font-semibold">{formatEngineLabel(engine)}</span>
                          {cap && (
                            <span className="block text-[11px] text-slate-500">
                              Scheduled ${cap.scheduled_cost_usd.toFixed(4)} · Live $
                              {cap.live_cost_usd.toFixed(4)}
                            </span>
                          )}
                          {unsupported && (
                            <span className="mt-1 inline-flex items-center gap-1 text-[11px] font-medium text-amber-800">
                              <AlertTriangle className="h-3 w-3 shrink-0" aria-hidden="true" />
                              <span>Unsupported in selected market</span>
                            </span>
                          )}
                        </div>
                      </label>
                    );
                  })}
                </div>
              </div>

              <div className="rounded-lg border border-slate-200 bg-slate-50 p-4">
                <div className="flex flex-wrap items-center justify-between gap-3">
                  <label className="inline-flex cursor-pointer items-center gap-2 text-xs font-medium text-slate-800">
                    <input
                      type="checkbox"
                      checked={scheduleEnabled}
                      onChange={(e) => setScheduleEnabled(e.target.checked)}
                      className="h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
                    />
                    <span>Enable recurring schedule</span>
                  </label>

                  <select
                    aria-label="Schedule interval"
                    value={scheduleInterval}
                    onChange={(e) => setScheduleInterval(e.target.value as AIVisScheduleInterval)}
                    disabled={!scheduleEnabled}
                    className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
                  >
                    <option value="daily">Daily</option>
                    <option value="weekly">Weekly</option>
                    <option value="monthly">Monthly</option>
                  </select>
                </div>
              </div>
            </div>

            <div className="flex items-center justify-end gap-2 border-t border-slate-200 px-6 py-3.5">
              <button
                type="button"
                onClick={() => onOpenChange(false)}
                className="rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
              >
                Cancel
              </button>
              <button
                type="submit"
                disabled={saving}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
              >
                {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
                <span>Save Settings</span>
              </button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
