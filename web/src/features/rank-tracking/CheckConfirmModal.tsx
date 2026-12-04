import * as Dialog from '@radix-ui/react-dialog';
import { useQuery } from '@tanstack/react-query';
import { AlertCircle, Loader2, Play, X } from 'lucide-react';
import { useState } from 'react';
import { estimateRankCheck, rankQueryKeys, type RankCostEstimate } from '../../lib/api';
import { plural, primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { defaultMaxCost, formatUsd4, rankErrorCopy } from './rankFormat';

interface CheckConfirmModalProps {
  open: boolean;
  projectId: string;
  configId: string;
  domain: string;
  pending: boolean;
  error: unknown;
  onOpenChange: (open: boolean) => void;
  onConfirm: (maxCostUsd: number) => void;
}

/**
 * The pre-flight USD confirmation for Check Now (Spec 5.2). It prices the
 * worst case (keywords x devices x 2 reads) before any paid call and posts
 * the max-cost guard with the trigger.
 */
export function CheckConfirmModal(props: CheckConfirmModalProps) {
  const { open, onOpenChange } = props;
  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {open && <CheckConfirmBody {...props} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function CheckConfirmBody({
  projectId,
  configId,
  domain,
  pending,
  error,
  onConfirm,
}: CheckConfirmModalProps) {
  const estimateQuery = useQuery({
    queryKey: rankQueryKeys.estimate(projectId, configId),
    queryFn: () => estimateRankCheck(projectId, configId),
    staleTime: 0,
    gcTime: 0,
    retry: false,
  });

  return (
    <div>
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">
            Confirm rank check
          </Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            Checks every tracked keyword for {domain} now. This is a paid search data request.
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

      {estimateQuery.isLoading && (
        <p className="mt-5 flex items-center gap-2 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          Estimating cost...
        </p>
      )}
      {estimateQuery.isError && (
        <p
          role="alert"
          className="mt-5 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          {rankErrorCopy(estimateQuery.error, 'estimate')}
        </p>
      )}
      {estimateQuery.data && (
        <EstimateForm
          key={estimateQuery.data.estimated_cost_usd}
          estimate={estimateQuery.data}
          pending={pending}
          error={error}
          onConfirm={onConfirm}
        />
      )}
    </div>
  );
}

function EstimateForm({
  estimate,
  pending,
  error,
  onConfirm,
}: {
  estimate: RankCostEstimate;
  pending: boolean;
  error: unknown;
  onConfirm: (maxCostUsd: number) => void;
}) {
  const [maxCost, setMaxCost] = useState(() => String(defaultMaxCost(estimate.estimated_cost_usd)));
  const parsed = Number(maxCost);
  const valid = maxCost.trim() !== '' && Number.isFinite(parsed) && parsed > 0;
  const belowEstimate = valid && parsed < estimate.estimated_cost_usd;

  return (
    <div className="mt-5 space-y-4">
      <div className="rounded-lg border border-slate-200 bg-slate-50 p-4">
        <p data-testid="rank-estimate-breakdown" className="text-xs text-slate-600">
          {plural(estimate.keyword_count, 'keyword')} x {plural(estimate.devices_count, 'device')} x{' '}
          {plural(estimate.max_reads, 'read')} max
        </p>
        <p className="mt-1 text-2xl font-semibold tracking-tight text-slate-900">
          {formatUsd4(estimate.estimated_cost_usd)}
        </p>
        <p className="mt-1 text-[11px] text-slate-500">
          Worst case. Actual spend is usually lower, because the second read only covers suspected
          misses.
        </p>
        {estimate.monthly_projection_usd !== undefined && (
          <p className="mt-1 text-[11px] text-slate-500">
            Scheduled checks project to about {formatUsd4(estimate.monthly_projection_usd)} per
            month.
          </p>
        )}
      </div>

      <div>
        <label htmlFor="rank-check-max-cost" className="block text-xs font-medium text-slate-700">
          Max cost (USD)
        </label>
        <input
          id="rank-check-max-cost"
          type="number"
          min="0"
          step="0.0001"
          inputMode="decimal"
          value={maxCost}
          onChange={(e) => setMaxCost(e.target.value)}
          className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
        />
        {belowEstimate && (
          <p className="mt-1 text-[11px] text-amber-700">
            Below the estimate: the check is refused before any paid request.
          </p>
        )}
      </div>

      {error !== null && error !== undefined && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          {rankErrorCopy(error, 'trigger')}
        </p>
      )}

      <div className="flex justify-end gap-2">
        <Dialog.Close asChild>
          <button type="button" className={secondaryButtonClass}>
            Cancel
          </button>
        </Dialog.Close>
        <button
          type="button"
          className={primaryButtonClass}
          disabled={!valid || pending}
          onClick={() => onConfirm(parsed)}
        >
          {pending ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          ) : (
            <Play className="h-3.5 w-3.5" aria-hidden="true" />
          )}
          Confirm &amp; start check
        </button>
      </div>
    </div>
  );
}
