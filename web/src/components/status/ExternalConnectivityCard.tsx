import { useMutation } from '@tanstack/react-query';
import { cva } from 'class-variance-authority';
import { AlertTriangle, CheckCircle2, Plug, RefreshCw } from 'lucide-react';
import { twMerge } from 'tailwind-merge';
import {
  ApiError,
  runExternalCheck,
  type BudgetSummaryResponse,
  type ConnectivityCheckResult,
} from '../../lib/api';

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

export interface ExternalConnectivityCardProps {
  providers?: BudgetSummaryResponse['providers'];
}

function formatUSD(value: number, decimals = 2): string {
  return `$${value.toFixed(decimals)}`;
}

function readNumberDetail(
  detail: Record<string, unknown> | undefined,
  key: string,
): number | undefined {
  const val = detail?.[key];
  return typeof val === 'number' && Number.isFinite(val) ? val : undefined;
}

function readStringDetail(
  detail: Record<string, unknown> | undefined,
  key: string,
): string | undefined {
  const val = detail?.[key];
  return typeof val === 'string' && val.trim().length > 0 ? val.trim() : undefined;
}

function formatDiagnosticFallback(code?: string): string {
  switch (code) {
    case 'VALIDATION_ERROR':
      return 'Check that plain DataForSEO login and password are set separately (never a Base64 token).';
    case 'EXTERNAL_NOT_CONFIGURED':
      return 'Provider credentials are not configured in ~/.config/quasarank/.env.';
    case 'EXTERNAL_AUTH_FAILED':
      return 'Authentication failed. Verify your credentials in ~/.config/quasarank/.env.';
    case 'EXTERNAL_BALANCE_DEPLETED':
      return 'Account balance is depleted.';
    case 'RATE_LIMITED':
      return 'Upstream provider rate limit exceeded. Retry shortly.';
    case 'UPSTREAM_UNAVAILABLE':
      return 'Upstream provider is temporarily unavailable.';
    default:
      return 'Connectivity check failed.';
  }
}

function CheckOutcome({
  result,
  error,
}: {
  result?: ConnectivityCheckResult;
  error: Error | null;
}) {
  if (error) {
    const code = error instanceof ApiError ? error.code : 'ERROR';
    const message = error.message || formatDiagnosticFallback(code);
    return (
      <div
        role="alert"
        className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
      >
        <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-red-600" aria-hidden="true" />
        <div className="min-w-0 space-y-0.5">
          <span className="font-mono font-semibold">{code}</span>
          <p>{message}</p>
        </div>
      </div>
    );
  }

  if (!result) {
    return null;
  }

  if (result.ok) {
    const balanceUSD = readNumberDetail(result.detail, 'balance_usd');
    const limitRemainingUSD = readNumberDetail(result.detail, 'limit_remaining_usd');
    const modelsAvailable = readNumberDetail(result.detail, 'models_available');
    const timezone = readStringDetail(result.detail, 'timezone');

    const details: string[] = [`${result.latency_ms} ms`];
    if (balanceUSD !== undefined) {
      details.push(`Balance: ${formatUSD(balanceUSD, 2)}`);
    }
    if (limitRemainingUSD !== undefined) {
      details.push(`Remaining limit: ${formatUSD(limitRemainingUSD, 2)}`);
    } else if (modelsAvailable !== undefined) {
      details.push(`${modelsAvailable} models available`);
    }
    if (timezone) {
      details.push(timezone);
    }

    return (
      <div className="mt-3 flex flex-wrap items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50/70 px-3 py-2 text-xs text-emerald-900">
        <span className={twMerge(badgeVariants({ tone: 'ok' }), 'gap-1')}>
          <CheckCircle2 className="h-3.5 w-3.5" aria-hidden="true" />
          <span>Connected</span>
        </span>
        <span className="font-mono text-emerald-800">{details.join(' · ')}</span>
      </div>
    );
  }

  const tone = result.code === 'EXTERNAL_NOT_CONFIGURED' ? 'warn' : 'error';
  const containerClass =
    tone === 'warn'
      ? 'border-amber-200 bg-amber-50 text-amber-900'
      : 'border-red-200 bg-red-50 text-red-800';
  const iconClass = tone === 'warn' ? 'text-amber-600' : 'text-red-600';

  return (
    <div
      role="alert"
      className={twMerge('mt-3 flex items-start gap-2 rounded-lg border px-3 py-2 text-xs', containerClass)}
    >
      <AlertTriangle className={twMerge('mt-0.5 h-3.5 w-3.5 shrink-0', iconClass)} aria-hidden="true" />
      <div className="min-w-0 space-y-0.5">
        <div className="flex flex-wrap items-center gap-2">
          <span className={twMerge(badgeVariants({ tone }))}>
            {result.code || 'CHECK_FAILED'}
          </span>
          {result.latency_ms > 0 && (
            <span className="font-mono opacity-80">{result.latency_ms} ms</span>
          )}
        </div>
        <p>{result.message || formatDiagnosticFallback(result.code)}</p>
      </div>
    </div>
  );
}

export function ExternalConnectivityCard({ providers }: ExternalConnectivityCardProps) {
  const dataForSEOCheck = useMutation({
    mutationFn: () => runExternalCheck('dataforseo'),
  });

  const openRouterCheck = useMutation({
    mutationFn: () => runExternalCheck('openrouter'),
  });

  const dfsMode = providers?.dataforseo.mode ?? 'none';
  const dfsLabel = dfsMode === 'direct' ? 'DataForSEO: Direct' : 'DataForSEO: Not Configured';
  const dfsTone = dfsMode === 'none' ? 'neutral' : 'ok';

  const openRouterConfigured = providers?.openrouter.configured === true;
  const openRouterLabel = openRouterConfigured
    ? 'OpenRouter: Configured'
    : 'OpenRouter: Not Configured';
  const openRouterTone = openRouterConfigured ? 'ok' : 'neutral';

  const dfsResult =
    dataForSEOCheck.data?.checks.find((item) => item.provider === 'dataforseo') ??
    dataForSEOCheck.data?.checks[0];

  const openRouterResult =
    openRouterCheck.data?.checks.find((item) => item.provider === 'openrouter') ??
    openRouterCheck.data?.checks[0];

  return (
    <section
      data-testid="external-connectivity-card"
      className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
    >
      <div className="border-b border-slate-200 px-6 py-4">
        <div className="flex items-center gap-2">
          <Plug className="h-4 w-4 text-slate-500" aria-hidden="true" />
          <h2 className="text-sm font-semibold text-slate-900">
            External Provider Status &amp; Zero-Cost Self-Check
          </h2>
        </div>
        <p className="mt-1 text-xs text-slate-500">
          Configure QUASARANK_DATAFORSEO_LOGIN + QUASARANK_DATAFORSEO_PASSWORD (plain credentials,
          never a Base64 token) and QUASARANK_OPENROUTER_API_KEY in ~/.config/quasarank/.env.
        </p>
      </div>

      <div className="grid gap-4 p-6 sm:grid-cols-2">
        <div className="rounded-lg border border-slate-200 bg-slate-50/50 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className={twMerge(badgeVariants({ tone: dfsTone }))}>{dfsLabel}</span>
            <button
              type="button"
              data-testid="check-dataforseo-btn"
              disabled={dataForSEOCheck.isPending}
              onClick={() => dataForSEOCheck.mutate()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs transition-colors hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-60"
            >
              <RefreshCw
                className={twMerge('h-3.5 w-3.5', dataForSEOCheck.isPending && 'animate-spin')}
                aria-hidden="true"
              />
              <span>{dataForSEOCheck.isPending ? 'Checking...' : 'Check Connection (Free)'}</span>
            </button>
          </div>
          <p className="mt-2 text-xs text-slate-500">
            Verifies DataForSEO direct credentials at $0.00 cost.
          </p>
          <CheckOutcome
            result={dfsResult}
            error={dataForSEOCheck.error instanceof Error ? dataForSEOCheck.error : null}
          />
        </div>

        <div className="rounded-lg border border-slate-200 bg-slate-50/50 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className={twMerge(badgeVariants({ tone: openRouterTone }))}>
              {openRouterLabel}
            </span>
            <button
              type="button"
              data-testid="check-openrouter-btn"
              disabled={openRouterCheck.isPending}
              onClick={() => openRouterCheck.mutate()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs transition-colors hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-60"
            >
              <RefreshCw
                className={twMerge('h-3.5 w-3.5', openRouterCheck.isPending && 'animate-spin')}
                aria-hidden="true"
              />
              <span>{openRouterCheck.isPending ? 'Checking...' : 'Check Connection (Free)'}</span>
            </button>
          </div>
          <p className="mt-2 text-xs text-slate-500">
            {providers?.openrouter.model
              ? `Model: ${providers.openrouter.model}`
              : 'Verifies OpenRouter or custom OpenAI-compatible key at $0.00 cost.'}
          </p>
          <CheckOutcome
            result={openRouterResult}
            error={openRouterCheck.error instanceof Error ? openRouterCheck.error : null}
          />
        </div>
      </div>
    </section>
  );
}
