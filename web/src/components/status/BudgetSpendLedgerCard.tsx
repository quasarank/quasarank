import { useMutation } from '@tanstack/react-query';
import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  useReactTable,
} from '@tanstack/react-table';
import { cva } from 'class-variance-authority';
import { AlertTriangle, DollarSign, RefreshCw, Wallet } from 'lucide-react';
import { useMemo } from 'react';
import { twMerge } from 'tailwind-merge';
import {
  ApiError,
  fetchExternalBalance,
  type BudgetSummaryResponse,
  type SpendLedgerEntry,
} from '../../lib/api';

export type LedgerChannelFilter = 'all' | 'paid' | 'free';
export type LedgerProviderFilter = 'all' | 'dataforseo' | 'openrouter';

export interface BudgetSpendLedgerCardProps {
  summary?: BudgetSummaryResponse;
  isLoading?: boolean;
  error?: Error | null;
  channel: LedgerChannelFilter;
  onChannelChange: (channel: LedgerChannelFilter) => void;
  provider: LedgerProviderFilter;
  onProviderChange: (provider: LedgerProviderFilter) => void;
}

const badgeVariants = cva(
  'inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset',
  {
    variants: {
      tone: {
        ok: 'bg-emerald-50 text-emerald-700 ring-emerald-600/20',
        warn: 'bg-amber-50 text-amber-700 ring-amber-600/20',
        error: 'bg-red-50 text-red-700 ring-red-600/20',
        neutral: 'bg-slate-100 text-slate-700 ring-slate-500/20',
      },
    },
    defaultVariants: {
      tone: 'neutral',
    },
  },
);

const CHANNEL_OPTIONS: ReadonlyArray<{ value: LedgerChannelFilter; label: string }> = [
  { value: 'all', label: 'All' },
  { value: 'paid', label: 'Paid' },
  { value: 'free', label: 'Free' },
];

const PROVIDER_OPTIONS: ReadonlyArray<{ value: LedgerProviderFilter; label: string }> = [
  { value: 'all', label: 'All' },
  { value: 'dataforseo', label: 'DataForSEO' },
  { value: 'openrouter', label: 'OpenRouter' },
];

function formatUSD(value: number, decimals = 4): string {
  return `$${value.toFixed(decimals)}`;
}

function formatProviderName(provider: string): string {
  switch (provider) {
    case 'dataforseo':
      return 'DataForSEO';
    case 'openrouter':
      return 'OpenRouter';
    default:
      return provider;
  }
}

function formatUTCTimestamp(raw: string): string {
  const parsed = new Date(raw);
  if (Number.isNaN(parsed.getTime())) {
    return raw;
  }
  return parsed.toISOString().replace('T', ' ').slice(0, 19);
}

function formatBalanceError(error: Error): string {
  if (error instanceof ApiError) {
    if (error.status === 412 || error.code === 'EXTERNAL_NOT_CONFIGURED') {
      return 'Configure QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD in .env';
    }
    return `${error.code}: ${error.message}`;
  }
  return error.message || 'Unable to fetch live account balance.';
}

type ProgressTone = 'neutral' | 'amber' | 'red';

function computeBudgetProgress(
  todaySpendUSD: number,
  dailyLimitUSD: number,
): { percent: number; clampedPercent: number; tone: ProgressTone; capReached: boolean } {
  if (dailyLimitUSD <= 0) {
    return { percent: 100, clampedPercent: 100, tone: 'red', capReached: true };
  }
  const rawPercent = (todaySpendUSD / dailyLimitUSD) * 100;
  const clampedPercent = Math.min(100, Math.max(0, rawPercent));
  if (rawPercent >= 100) {
    return { percent: rawPercent, clampedPercent, tone: 'red', capReached: true };
  }
  if (rawPercent >= 80) {
    return { percent: rawPercent, clampedPercent, tone: 'amber', capReached: false };
  }
  return { percent: rawPercent, clampedPercent, tone: 'neutral', capReached: false };
}

const columnHelper = createColumnHelper<SpendLedgerEntry>();

const ledgerColumns = [
  columnHelper.accessor('created_at', {
    header: 'Time (UTC)',
    cell: (info) => (
      <span className="font-mono text-xs text-slate-600">
        {formatUTCTimestamp(info.getValue())}
      </span>
    ),
  }),
  columnHelper.accessor('provider', {
    header: 'Provider',
    cell: (info) => (
      <span className="text-xs font-medium text-slate-800">
        {formatProviderName(info.getValue())}
      </span>
    ),
  }),
  columnHelper.accessor('channel', {
    header: 'Channel',
    cell: (info) => {
      const value = info.getValue();
      const tone = value === 'paid' ? 'warn' : 'ok';
      return (
        <span className={twMerge(badgeVariants({ tone }))}>
          {value === 'paid' ? 'Paid' : 'Free'}
        </span>
      );
    },
  }),
  columnHelper.accessor('operation', {
    header: 'Operation',
    cell: (info) => (
      <span className="font-mono text-xs text-slate-900" title={info.row.original.endpoint}>
        {info.getValue()}
      </span>
    ),
  }),
  columnHelper.accessor('estimated_usd', {
    header: 'Est. USD',
    cell: (info) => (
      <span className="font-mono text-xs text-slate-700">{formatUSD(info.getValue(), 4)}</span>
    ),
  }),
  columnHelper.accessor('actual_usd', {
    header: 'Actual USD',
    cell: (info) => {
      const val = info.getValue();
      if (val === null) {
        return <span className="font-mono text-xs text-slate-400">Pending</span>;
      }
      return <span className="font-mono text-xs text-slate-900">{formatUSD(val, 4)}</span>;
    },
  }),
  columnHelper.display({
    id: 'status',
    header: 'Status',
    cell: (info) => {
      const row = info.row.original;
      const parts: string[] = [];
      if (row.http_status !== null) {
        parts.push(String(row.http_status));
      }
      if (row.upstream_status_code !== null) {
        parts.push(String(row.upstream_status_code));
      }
      const codeLabel = parts.length > 0 ? parts.join(' / ') : '-';
      return (
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="font-mono text-xs text-slate-700">{codeLabel}</span>
          {row.charged_on_parse_error && (
            <span className={twMerge(badgeVariants({ tone: 'error' }))}>
              Charged (Parse Err)
            </span>
          )}
        </div>
      );
    },
  }),
];

export function BudgetSpendLedgerCard({
  summary,
  isLoading = false,
  error = null,
  channel,
  onChannelChange,
  provider,
  onProviderChange,
}: BudgetSpendLedgerCardProps) {
  const balanceMutation = useMutation({
    mutationFn: fetchExternalBalance,
  });

  const entries = useMemo<SpendLedgerEntry[]>(
    () => summary?.recent_entries ?? [],
    [summary?.recent_entries],
  );

  const table = useReactTable({
    data: entries,
    columns: ledgerColumns,
    getCoreRowModel: getCoreRowModel(),
  });

  const todaySpendUSD = summary?.today_spend_usd ?? 0;
  const dailyLimitUSD = summary?.daily_usd_limit ?? 0;
  const remainingDailyUSD = summary?.remaining_daily_usd ?? 0;
  const singleCallLimitUSD = summary?.single_call_usd_limit ?? 0;
  const rolling30dSpendUSD = summary?.rolling_30d_spend_usd ?? 0;
  const todayReservedUSD = summary?.today_reserved_usd ?? 0;

  const progress = summary
    ? computeBudgetProgress(todaySpendUSD, dailyLimitUSD)
    : { percent: 0, clampedPercent: 0, tone: 'neutral' as ProgressTone, capReached: false };

  const progressFillClass =
    progress.tone === 'red'
      ? 'bg-red-600'
      : progress.tone === 'amber'
        ? 'bg-amber-500'
        : 'bg-slate-800';

  return (
    <section
      data-testid="budget-spend-ledger-card"
      className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
    >
      <div className="border-b border-slate-200 px-6 py-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <DollarSign className="h-4 w-4 text-slate-500" aria-hidden="true" />
            <h2 className="text-sm font-semibold text-slate-900">Budget &amp; Spend Ledger</h2>
          </div>
          {summary?.utc_day && (
            <span className="font-mono text-xs text-slate-500">UTC Day: {summary.utc_day}</span>
          )}
        </div>
        <p className="mt-0.5 text-xs text-slate-500">
          Local USD caps and auditable external API spend across paid and free auxiliary channels.
        </p>
      </div>

      <div className="space-y-5 p-6">
        {error && !isLoading && (
          <div
            role="alert"
            className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-800"
          >
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
            <span>{error.message || 'Unable to load budget summary.'}</span>
          </div>
        )}

        {/* 1. Budget Usage Strip */}
        <div className="rounded-lg border border-slate-200 bg-slate-50/50 p-4">
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <div>
              <span className="text-xs font-medium text-slate-500">Today (UTC)</span>
              <p className="mt-0.5 font-mono text-sm font-semibold text-slate-900">
                {summary
                  ? `${formatUSD(todaySpendUSD, 4)} / ${formatUSD(dailyLimitUSD, 2)}`
                  : isLoading
                    ? 'Loading...'
                    : '$0.0000 / $0.00'}
              </p>
            </div>
            {todayReservedUSD > 0 && (
              <span
                data-testid="budget-reserved-badge"
                className={twMerge(badgeVariants({ tone: 'warn' }), 'font-mono')}
              >
                In-flight reserved: {formatUSD(todayReservedUSD, 4)}
              </span>
            )}
          </div>

          <div className="mt-3 h-2 w-full overflow-hidden rounded-full bg-slate-200">
            <div
              role="progressbar"
              data-testid="budget-progress-bar"
              data-tone={progress.tone}
              aria-label="Daily budget usage"
              aria-valuemin={0}
              aria-valuemax={100}
              aria-valuenow={Math.round(progress.clampedPercent)}
              style={{ width: `${progress.clampedPercent}%` }}
              className={twMerge('h-full rounded-full transition-all', progressFillClass)}
            />
          </div>

          {progress.capReached && summary && (
            <div
              role="alert"
              data-testid="daily-cap-reached-notice"
              className="mt-3 flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs font-medium text-red-800"
            >
              <AlertTriangle className="h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
              <span>Daily cap reached — paid calls blocked; free auxiliary channels remain open</span>
            </div>
          )}

          <div className="mt-4 grid gap-3 sm:grid-cols-3">
            <div className="rounded-lg border border-slate-200 bg-white px-3 py-2.5">
              <span className="text-[11px] font-medium text-slate-500">Remaining Today</span>
              <p className="mt-1 font-mono text-sm font-semibold text-slate-900">
                {formatUSD(remainingDailyUSD, 4)}
              </p>
            </div>
            <div className="rounded-lg border border-slate-200 bg-white px-3 py-2.5">
              <span className="text-[11px] font-medium text-slate-500">Single-Call Limit</span>
              <p className="mt-1 font-mono text-sm font-semibold text-slate-900">
                {formatUSD(singleCallLimitUSD, 2)}
              </p>
            </div>
            <div className="rounded-lg border border-slate-200 bg-white px-3 py-2.5">
              <span className="text-[11px] font-medium text-slate-500">30-Day Spend</span>
              <p className="mt-1 font-mono text-sm font-semibold text-slate-900">
                {formatUSD(rolling30dSpendUSD, 4)}
              </p>
            </div>
          </div>
        </div>

        {/* 2. Live Account Balance Bar */}
        <div className="rounded-lg border border-slate-200 bg-white p-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex items-center gap-2">
              <Wallet className="h-4 w-4 text-slate-500" aria-hidden="true" />
              <div>
                <h3 className="text-xs font-semibold text-slate-900">Live Account Balance</h3>
                <p className="text-xs text-slate-500">
                  On-demand direct DataForSEO balance snapshot ($0.00 cost, never auto-fetched).
                </p>
              </div>
            </div>
            <button
              type="button"
              data-testid="check-live-balance-btn"
              disabled={balanceMutation.isPending}
              onClick={() => balanceMutation.mutate()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs transition-colors hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-60"
            >
              <RefreshCw
                className={twMerge('h-3.5 w-3.5', balanceMutation.isPending && 'animate-spin')}
                aria-hidden="true"
              />
              <span>
                {balanceMutation.isPending ? 'Checking Balance...' : 'Check Live Balance (Free)'}
              </span>
            </button>
          </div>

          {balanceMutation.isSuccess && balanceMutation.data && (
            <div
              data-testid="live-balance-result"
              className="mt-3 grid gap-3 rounded-lg border border-emerald-200 bg-emerald-50/60 p-3 text-xs sm:grid-cols-4"
            >
              <div>
                <span className="text-[11px] font-medium text-emerald-800/80">Balance</span>
                <p className="mt-0.5 font-mono font-semibold text-emerald-950">
                  {formatUSD(balanceMutation.data.balance_usd, 2)}
                </p>
              </div>
              <div>
                <span className="text-[11px] font-medium text-emerald-800/80">Total Deposited</span>
                <p className="mt-0.5 font-mono font-semibold text-emerald-950">
                  {formatUSD(balanceMutation.data.total_deposited_usd, 2)}
                </p>
              </div>
              <div>
                <span className="text-[11px] font-medium text-emerald-800/80">Account Login</span>
                <p className="mt-0.5 truncate font-mono text-emerald-950">
                  {balanceMutation.data.login || '-'}
                </p>
              </div>
              <div>
                <span className="text-[11px] font-medium text-emerald-800/80">Checked (UTC)</span>
                <p className="mt-0.5 font-mono text-emerald-950">
                  {formatUTCTimestamp(balanceMutation.data.checked_at)}
                </p>
              </div>
            </div>
          )}

          {balanceMutation.isError && balanceMutation.error instanceof Error && (
            <div
              role="alert"
              data-testid="live-balance-error"
              className="mt-3 flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-900"
            >
              <AlertTriangle
                className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600"
                aria-hidden="true"
              />
              <span>{formatBalanceError(balanceMutation.error)}</span>
            </div>
          )}
        </div>

        {/* 3. Spend Ledger Filters & Table */}
        <div className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div
              role="group"
              aria-label="Filter by channel"
              className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
            >
              {CHANNEL_OPTIONS.map((opt) => {
                const active = channel === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    aria-pressed={active}
                    onClick={() => onChannelChange(opt.value)}
                    className={twMerge(
                      'rounded-md px-3 py-1 text-xs font-medium transition-colors',
                      active
                        ? 'bg-slate-900 text-white shadow-xs'
                        : 'text-slate-600 hover:text-slate-900',
                    )}
                  >
                    {opt.label}
                  </button>
                );
              })}
            </div>

            <div className="flex items-center gap-2">
              <label
                htmlFor="ledger-provider-filter"
                className="text-xs font-medium text-slate-500"
              >
                Provider
              </label>
              <select
                id="ledger-provider-filter"
                aria-label="Filter by provider"
                value={provider}
                onChange={(event) => onProviderChange(event.target.value as LedgerProviderFilter)}
                className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              >
                {PROVIDER_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>
          </div>

          <div className="overflow-x-auto rounded-lg border border-slate-200">
            <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
              <thead className="bg-slate-50">
                {table.getHeaderGroups().map((headerGroup) => (
                  <tr key={headerGroup.id}>
                    {headerGroup.headers.map((header) => (
                      <th
                        key={header.id}
                        scope="col"
                        className="px-4 py-2.5 text-xs font-medium tracking-wider text-slate-500 uppercase"
                      >
                        {header.isPlaceholder
                          ? null
                          : flexRender(header.column.columnDef.header, header.getContext())}
                      </th>
                    ))}
                  </tr>
                ))}
              </thead>
              <tbody className="divide-y divide-slate-200 bg-white">
                {table.getRowModel().rows.length === 0 ? (
                  <tr>
                    <td colSpan={7} className="px-4 py-6 text-center text-xs text-slate-500">
                      {isLoading && !summary
                        ? 'Loading budget summary and spend ledger...'
                        : 'No external API calls recorded yet. Paid requests are estimated and checked against your local USD caps before leaving this machine.'}
                    </td>
                  </tr>
                ) : (
                  table.getRowModel().rows.map((row) => (
                    <tr key={row.id}>
                      {row.getVisibleCells().map((cell) => (
                        <td key={cell.id} className="px-4 py-2.5 whitespace-nowrap">
                          {flexRender(cell.column.columnDef.cell, cell.getContext())}
                        </td>
                      ))}
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </section>
  );
}
