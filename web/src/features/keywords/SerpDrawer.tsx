import * as Dialog from '@radix-ui/react-dialog';
import {
  AlertCircle,
  Clock,
  ExternalLink,
  Layers,
  Loader2,
  RefreshCw,
  X,
} from 'lucide-react';
import { useCallback, useEffect, useRef, useState } from 'react';
import {
  ApiError,
  checkSerp,
  isEstimateOnlyResponse,
  type CostEstimateReport,
  type SerpCheckCompletedResponse,
  type SerpCheckInput,
  type SerpCheckProcessingResponse,
} from '../../lib/api';
import { safeExternalHref } from '../../lib/url';
import { formatDisplayLocationName, formatUsd } from './keywordsUtils';

export interface SerpDrawerTarget {
  keyword: string;
  locationCode: number;
  languageCode: string;
  locationName?: string;
}

interface SerpDrawerProps {
  projectId: string;
  target: SerpDrawerTarget | null;
  onClose: () => void;
}

function seenInBadgeClass(seenIn: number): string {
  if (seenIn >= 3) {
    return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
  }
  if (seenIn === 2) {
    return 'bg-sky-50 text-sky-700 ring-sky-600/20';
  }
  return 'bg-amber-50 text-amber-800 ring-amber-600/20';
}

export function SerpDrawer({ projectId, target, onClose }: SerpDrawerProps) {
  const [device, setDevice] = useState<'desktop' | 'mobile'>('desktop');
  const [depth, setDepth] = useState<10 | 100>(10);
  const [loading, setLoading] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [completed, setCompleted] = useState<SerpCheckCompletedResponse | null>(null);
  const [processing, setProcessing] = useState<SerpCheckProcessingResponse | null>(null);

  const [top100EstimateLoading, setTop100EstimateLoading] = useState(false);
  const [top100Estimate, setTop100Estimate] = useState<CostEstimateReport | null>(null);
  const [top100EstimateError, setTop100EstimateError] = useState<string | null>(null);

  const lastParamsRef = useRef<SerpCheckInput | null>(null);
  const requestSeqRef = useRef(0);

  const executeSerpCheck = useCallback(
    async (params: SerpCheckInput) => {
      const seq = requestSeqRef.current + 1;
      requestSeqRef.current = seq;
      lastParamsRef.current = params;
      setLoading(true);
      setErrorMessage(null);
      setTop100EstimateLoading(false);
      setTop100Estimate(null);
      setTop100EstimateError(null);

      try {
        const res = await checkSerp(projectId, params);
        if (seq !== requestSeqRef.current) {
          return;
        }
        if (isEstimateOnlyResponse(res)) {
          setErrorMessage('Unexpected estimate response while loading SERP.');
          return;
        }
        if (res.status === 'processing') {
          setProcessing(res);
          setCompleted(null);
        } else {
          setProcessing(null);
          setCompleted(res);
          setDepth(res.depth >= 100 ? 100 : 10);
        }
      } catch (err) {
        if (seq !== requestSeqRef.current) {
          return;
        }
        setProcessing(null);
        if (err instanceof ApiError) {
          setErrorMessage(err.message);
        } else if (err instanceof Error) {
          setErrorMessage(err.message);
        } else {
          setErrorMessage('Unable to load SERP results.');
        }
      } finally {
        if (seq === requestSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [projectId],
  );

  useEffect(() => {
    if (!target) {
      requestSeqRef.current += 1;
      setLoading(false);
      setCompleted(null);
      setProcessing(null);
      setErrorMessage(null);
      setTop100EstimateLoading(false);
      setTop100Estimate(null);
      setTop100EstimateError(null);
      setDepth(10);
      setDevice('desktop');
      return;
    }

    const initialParams: SerpCheckInput = {
      keyword: target.keyword,
      location_code: target.locationCode,
      language_code: target.languageCode,
      ...(target.locationName ? { location_name: target.locationName } : {}),
      depth: 10,
      device: 'desktop',
    };
    setDepth(10);
    setDevice('desktop');
    void executeSerpCheck(initialParams);
  }, [target, executeSerpCheck]);

  function handleRetryFree() {
    if (!lastParamsRef.current) {
      return;
    }
    void executeSerpCheck({ ...lastParamsRef.current });
  }

  function handleDeviceChange(nextDevice: 'desktop' | 'mobile') {
    if (!target || nextDevice === device) {
      return;
    }
    setDevice(nextDevice);
    void executeSerpCheck({
      keyword: target.keyword,
      location_code: target.locationCode,
      language_code: target.languageCode,
      ...(target.locationName ? { location_name: target.locationName } : {}),
      depth,
      device: nextDevice,
    });
  }

  async function handleEstimateTop100() {
    if (!target) {
      return;
    }
    const seq = requestSeqRef.current + 1;
    requestSeqRef.current = seq;
    setTop100EstimateLoading(true);
    setTop100EstimateError(null);
    setTop100Estimate(null);
    try {
      const res = await checkSerp(projectId, {
        keyword: target.keyword,
        location_code: target.locationCode,
        language_code: target.languageCode,
        ...(target.locationName ? { location_name: target.locationName } : {}),
        depth: 100,
        device,
        estimate_only: true,
      });
      if (seq !== requestSeqRef.current) {
        return;
      }
      if (isEstimateOnlyResponse(res)) {
        setTop100Estimate(res.estimate);
      } else if (res.status === 'completed') {
        // Already cached at depth 100 at zero cost.
        setErrorMessage(null);
        setCompleted(res);
        setProcessing(null);
        setDepth(100);
      }
    } catch (err) {
      if (seq !== requestSeqRef.current) {
        return;
      }
      setTop100EstimateError(
        err instanceof Error ? err.message : 'Unable to estimate Top 100 SERP cost.',
      );
    } finally {
      if (seq === requestSeqRef.current) {
        setTop100EstimateLoading(false);
      }
    }
  }

  function handleConfirmTop100() {
    if (!target) {
      return;
    }
    void executeSerpCheck({
      keyword: target.keyword,
      location_code: target.locationCode,
      language_code: target.languageCode,
      ...(target.locationName ? { location_name: target.locationName } : {}),
      depth: 100,
      device,
    });
  }

  const areaLabel = formatDisplayLocationName(target?.locationName);

  return (
    <Dialog.Root
      open={target !== null}
      onOpenChange={(open) => {
        if (!open) {
          onClose();
        }
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-[1px]" />
        <Dialog.Content
          aria-describedby={undefined}
          className="fixed inset-y-0 right-0 z-50 flex w-full max-w-2xl flex-col bg-white shadow-2xl focus:outline-none"
        >
          <header className="flex items-start justify-between gap-3 border-b border-slate-200 px-6 py-4">
            <div className="min-w-0">
              <Dialog.Title className="flex items-center gap-2 text-base font-semibold text-slate-900">
                <Layers className="h-4 w-4 text-slate-700" aria-hidden="true" />
                <span>SERP Analysis</span>
              </Dialog.Title>
              {target && (
                <p className="mt-1 truncate text-xs text-slate-600">
                  <span className="font-mono font-medium text-slate-900">{target.keyword}</span>
                  <span>
                    {' '}
                    · Code {target.locationCode} · {target.languageCode}
                    {areaLabel ? ` · ${areaLabel}` : ''}
                  </span>
                </p>
              )}
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close SERP drawer"
                className="rounded-lg p-1.5 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </header>

          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 bg-slate-50 px-6 py-2.5">
            <div className="flex items-center gap-1.5">
              <span className="text-xs font-medium text-slate-500">Device:</span>
              {(['desktop', 'mobile'] as const).map((option) => (
                <button
                  key={option}
                  type="button"
                  disabled={loading}
                  onClick={() => handleDeviceChange(option)}
                  className={[
                    'rounded-md px-2.5 py-1 text-xs font-medium capitalize',
                    device === option
                      ? 'bg-slate-900 text-white'
                      : 'border border-slate-300 bg-white text-slate-700 hover:bg-slate-100',
                  ].join(' ')}
                >
                  {option}
                </button>
              ))}
              {completed && (
                <span className="ml-2 rounded-full bg-white px-2 py-0.5 text-[11px] font-medium text-slate-600 ring-1 ring-slate-200 ring-inset">
                  Top {completed.depth} · {completed.cache_hit ? 'Cached' : '3-Read RRF'}
                </span>
              )}
            </div>

            {depth < 100 && (
              <button
                type="button"
                disabled={loading || top100EstimateLoading}
                onClick={() => void handleEstimateTop100()}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1 text-xs font-medium text-slate-700 hover:bg-slate-100 disabled:opacity-50"
              >
                {top100EstimateLoading && (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                )}
                <span>Load Top 100</span>
              </button>
            )}
          </div>

          <div className="flex-1 space-y-4 overflow-y-auto px-6 py-4">
            {top100Estimate && (
              <div
                data-testid="serp-top100-estimate-banner"
                className="space-y-2.5 rounded-lg border border-indigo-200 bg-indigo-50 p-3.5 text-xs text-indigo-950"
              >
                <p className="font-semibold">
                  Pre-flight estimate for Top 100 3-read SERP: {formatUsd(top100Estimate.estimated_usd)}
                </p>
                <p className="text-indigo-800">
                  Today spend: {formatUsd(top100Estimate.today_spend_usd)} · Remaining daily budget:{' '}
                  {formatUsd(top100Estimate.remaining_daily_usd)}
                </p>
                {(top100Estimate.would_exceed_single_call || top100Estimate.would_exceed_daily) && (
                  <p className="font-semibold text-red-700">
                    This request exceeds your configured local USD budget limit.
                  </p>
                )}
                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    disabled={
                      loading ||
                      top100Estimate.would_exceed_single_call ||
                      top100Estimate.would_exceed_daily
                    }
                    onClick={handleConfirmTop100}
                    className="rounded-md bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                  >
                    Confirm Load Top 100
                  </button>
                  <button
                    type="button"
                    onClick={() => setTop100Estimate(null)}
                    className="rounded-md border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Cancel
                  </button>
                </div>
              </div>
            )}

            {top100EstimateError && (
              <div
                role="alert"
                className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{top100EstimateError}</span>
              </div>
            )}

            {loading && (
              <div className="flex items-center justify-center gap-2.5 rounded-lg border border-slate-200 bg-slate-50 px-6 py-12 text-sm text-slate-600">
                <Loader2 className="h-5 w-5 animate-spin text-slate-700" aria-hidden="true" />
                <span>Running 3-read SERP RRF consensus check...</span>
              </div>
            )}

            {!loading && errorMessage && (
              <div
                role="alert"
                className="flex items-start gap-2.5 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{errorMessage}</span>
              </div>
            )}

            {!loading && processing && (
              <div
                role="status"
                data-testid="serp-processing-banner"
                className="space-y-3 rounded-lg border border-amber-300 bg-amber-50 p-4 text-sm text-amber-950"
              >
                <div className="flex items-start gap-2.5">
                  <Clock className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
                  <div>
                    <p className="font-semibold">SERP reads still processing ({processing.code})</p>
                    <p className="mt-1 text-xs text-amber-900">{processing.message}</p>
                  </div>
                </div>
                <button
                  type="button"
                  data-testid="serp-retry-free-btn"
                  onClick={handleRetryFree}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800"
                >
                  <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Retry Free</span>
                </button>
              </div>
            )}

            {!loading && completed && completed.organic_items.length === 0 && (
              <div className="rounded-lg border border-slate-200 bg-slate-50 p-6 text-center text-sm text-slate-600">
                No organic SERP results returned
                {completed.reason ? ` (${completed.reason})` : ''}.
              </div>
            )}

            {!loading && completed && completed.organic_items.length > 0 && (
              <ol className="divide-y divide-slate-200 rounded-xl border border-slate-200 bg-white">
                {completed.organic_items.map((item) => {
                  const safeUrl = safeExternalHref(item.url);
                  return (
                    <li key={`${item.rank}-${item.url}`} className="p-4">
                      <div className="flex items-start justify-between gap-3">
                        <div className="flex min-w-0 items-start gap-3">
                          <span className="inline-flex h-6 w-7 shrink-0 items-center justify-center rounded-md bg-slate-100 font-mono text-xs font-semibold text-slate-800">
                            #{item.rank}
                          </span>
                          <div className="min-w-0 space-y-1">
                            <div className="flex flex-wrap items-center gap-2">
                              {safeUrl ? (
                                <a
                                  href={safeUrl}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  className="inline-flex items-center gap-1 text-sm font-semibold text-slate-900 hover:underline"
                                >
                                  <span>{item.title || item.url}</span>
                                  <ExternalLink className="h-3.5 w-3.5 shrink-0 text-slate-400" aria-hidden="true" />
                                </a>
                              ) : (
                                <span className="text-sm font-semibold text-slate-900">
                                  {item.title || item.url}
                                </span>
                              )}
                            </div>
                            <p className="truncate font-mono text-xs text-slate-500">
                              {item.domain ?? item.url}
                            </p>
                            {item.description && (
                              <p className="text-xs leading-relaxed text-slate-600">
                                {item.description}
                              </p>
                            )}
                          </div>
                        </div>
                        <span
                          data-testid="serp-seen-in-badge"
                          title={`Seen in ${item.seen_in} of 3 independent SERP reads (best position #${item.best_position})`}
                          className={[
                            'inline-flex shrink-0 items-center rounded-full px-2 py-0.5 font-mono text-xs font-semibold ring-1 ring-inset',
                            seenInBadgeClass(item.seen_in),
                          ].join(' ')}
                        >
                          {item.seen_in}/3
                        </span>
                      </div>
                    </li>
                  );
                })}
              </ol>
            )}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
