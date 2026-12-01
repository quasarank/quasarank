import { keepPreviousData, useQuery } from '@tanstack/react-query';
import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  useReactTable,
} from '@tanstack/react-table';
import { cva } from 'class-variance-authority';
import { Activity, Database, Radio, Server, ShieldAlert, ShieldCheck } from 'lucide-react';
import { useMemo, useState } from 'react';
import { twMerge } from 'tailwind-merge';
import { useOptionalWorkspace } from '../components/AppShell';
import {
  BudgetSpendLedgerCard,
  type LedgerChannelFilter,
  type LedgerProviderFilter,
} from '../components/status/BudgetSpendLedgerCard';
import { ExternalConnectivityCard } from '../components/status/ExternalConnectivityCard';
import { useJobEventStream } from '../hooks/useJobEventStream';
import { UnauthorizedError, checkSession, fetchBudgetSummary, fetchHealth } from '../lib/api';

interface SlotRow {
  slot: string;
  target: string;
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

const SEMVER_PATTERN = /^\d+\.\d+(?:\.\d+)?(?:[-+].*)?$/;

function formatVersion(version?: string): string {
  const trimmed = version?.trim();
  if (!trimmed) {
    return '';
  }
  return SEMVER_PATTERN.test(trimmed) ? `v${trimmed}` : trimmed;
}

const columnHelper = createColumnHelper<SlotRow>();

const slotColumns = [
  columnHelper.accessor('slot', {
    header: 'Placeholder Slot',
    cell: (info) => <span className="font-mono text-xs text-slate-900">{info.getValue()}</span>,
  }),
  columnHelper.accessor('target', {
    header: 'Active Target',
    cell: (info) => {
      const value = info.getValue();
      const tone = value === 'stub' ? 'neutral' : 'ok';
      return <span className={twMerge(badgeVariants({ tone }))}>{value}</span>;
    },
  }),
];

export function StatusShell() {
  const workspace = useOptionalWorkspace();
  const isStandalone = workspace === null;

  const healthQuery = useQuery({
    queryKey: ['health'],
    queryFn: fetchHealth,
  });

  const standaloneSessionQuery = useQuery({
    queryKey: ['session'],
    queryFn: checkSession,
    enabled: isStandalone,
    retry: false,
  });

  const standaloneAuthenticated =
    isStandalone && standaloneSessionQuery.data?.authenticated === true;
  const standaloneLocked =
    isStandalone && standaloneSessionQuery.error instanceof UnauthorizedError;

  const standaloneSse = useJobEventStream(standaloneAuthenticated);

  const isAuthenticated = workspace ? workspace.isAuthenticated : standaloneAuthenticated;
  const isLocked = workspace ? workspace.isLocked : standaloneLocked;
  const sseStatus = workspace ? workspace.sseStatus : standaloneSse.sseStatus;
  const heartbeatCount = workspace ? workspace.heartbeatCount : standaloneSse.heartbeatCount;

  const [ledgerChannel, setLedgerChannel] = useState<LedgerChannelFilter>('all');
  const [ledgerProvider, setLedgerProvider] = useState<LedgerProviderFilter>('all');

  const budgetSummaryQuery = useQuery({
    queryKey: ['budget-summary', { channel: ledgerChannel, provider: ledgerProvider }],
    queryFn: () =>
      fetchBudgetSummary({
        channel: ledgerChannel === 'all' ? undefined : ledgerChannel,
        provider: ledgerProvider === 'all' ? undefined : ledgerProvider,
      }),
    enabled: isAuthenticated,
    placeholderData: keepPreviousData,
    retry: false,
  });

  const slotRows = useMemo<SlotRow[]>(() => {
    const slots = healthQuery.data?.slots ?? {};
    return Object.entries(slots)
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([slot, target]) => ({ slot, target }));
  }, [healthQuery.data?.slots]);

  const table = useReactTable({
    data: slotRows,
    columns: slotColumns,
    getCoreRowModel: getCoreRowModel(),
  });

  const versionLabel = formatVersion(healthQuery.data?.version);
  const healthStatus = healthQuery.data?.status ?? (healthQuery.isError ? 'error' : 'loading');
  const healthTone =
    healthStatus === 'ok'
      ? 'ok'
      : healthStatus === 'degraded'
        ? 'warn'
        : healthStatus === 'error'
          ? 'error'
          : 'neutral';

  const sseTone =
    sseStatus === 'connected'
      ? 'ok'
      : sseStatus === 'connecting' || sseStatus === 'reconnecting'
        ? 'warn'
        : sseStatus === 'error'
          ? 'error'
          : 'neutral';

  return (
    <div className="px-6 py-8 text-slate-900">
      <div className="mx-auto max-w-4xl space-y-6">
        <header className="flex flex-wrap items-center justify-between gap-4 rounded-xl border border-slate-200 bg-white p-6 shadow-xs">
          <div className="flex items-center gap-3">
            <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-slate-900 text-white">
              <Server className="h-5 w-5" aria-hidden="true" />
            </div>
            <div>
              <h1 className="text-lg font-semibold text-slate-900">
                {healthQuery.data?.service ?? 'Loading service...'}
              </h1>
              <p className="text-sm text-slate-500">
                Quasarank Lite · SEO &amp; GEO for B2B SaaS · workbench status
                {versionLabel ? ` · ${versionLabel}` : ''}
              </p>
            </div>
          </div>

          <div className="flex items-center gap-2">
            <span
              data-testid="health-status-badge"
              className={twMerge(badgeVariants({ tone: healthTone }))}
            >
              {healthStatus}
            </span>
          </div>
        </header>

        <section className="grid gap-4 sm:grid-cols-3">
          <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
            <div className="flex items-center justify-between text-xs font-medium text-slate-500">
              <span>Database</span>
              <Database className="h-4 w-4 text-slate-400" aria-hidden="true" />
            </div>
            <p className="mt-2 font-mono text-sm font-semibold text-slate-900">
              {healthQuery.data?.db ?? 'checking'}
            </p>
          </div>

          <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
            <div className="flex items-center justify-between text-xs font-medium text-slate-500">
              <span>Session</span>
              {isAuthenticated ? (
                <ShieldCheck className="h-4 w-4 text-emerald-600" aria-hidden="true" />
              ) : (
                <ShieldAlert className="h-4 w-4 text-amber-600" aria-hidden="true" />
              )}
            </div>
            <p className="mt-2 text-sm font-semibold text-slate-900">
              {isAuthenticated ? 'Authenticated' : isLocked ? 'Locked' : 'Checking'}
            </p>
          </div>

          <div className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
            <div className="flex items-center justify-between text-xs font-medium text-slate-500">
              <span>Event Stream</span>
              <Radio className="h-4 w-4 text-slate-400" aria-hidden="true" />
            </div>
            <div className="mt-2 flex items-center justify-between gap-2">
              <span data-testid="sse-status" className={twMerge(badgeVariants({ tone: sseTone }))}>
                {sseStatus}
              </span>
              <span
                data-testid="sse-heartbeat-count"
                className="inline-flex items-center gap-1 font-mono text-xs text-slate-500"
              >
                <Activity className="h-3.5 w-3.5" aria-hidden="true" />
                {heartbeatCount}
              </span>
            </div>
          </div>
        </section>

        <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
          <div className="border-b border-slate-200 px-6 py-4">
            <h2 className="text-sm font-semibold text-slate-900">Placeholder API Slot Routing</h2>
            <p className="mt-0.5 text-xs text-slate-500">
              Live snapshot from /api/v1/health showing local stub vs configured external API slots.
            </p>
          </div>

          <div className="overflow-x-auto">
            <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
              <thead className="bg-slate-50">
                {table.getHeaderGroups().map((headerGroup) => (
                  <tr key={headerGroup.id}>
                    {headerGroup.headers.map((header) => (
                      <th
                        key={header.id}
                        scope="col"
                        className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase"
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
                    <td colSpan={2} className="px-6 py-6 text-center text-xs text-slate-500">
                      {healthQuery.isLoading ? 'Loading slot routing...' : 'No slots reported.'}
                    </td>
                  </tr>
                ) : (
                  table.getRowModel().rows.map((row) => (
                    <tr key={row.id}>
                      {row.getVisibleCells().map((cell) => (
                        <td key={cell.id} className="px-6 py-3 whitespace-nowrap">
                          {flexRender(cell.column.columnDef.cell, cell.getContext())}
                        </td>
                      ))}
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
        </section>

        {isAuthenticated && (
          <>
            <ExternalConnectivityCard providers={budgetSummaryQuery.data?.providers} />
            <BudgetSpendLedgerCard
              summary={budgetSummaryQuery.data}
              isLoading={budgetSummaryQuery.isLoading}
              error={budgetSummaryQuery.error instanceof Error ? budgetSummaryQuery.error : null}
              channel={ledgerChannel}
              onChannelChange={setLedgerChannel}
              provider={ledgerProvider}
              onProviderChange={setLedgerProvider}
            />
          </>
        )}
      </div>
    </div>
  );
}
