import '@testing-library/jest-dom/vitest';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ApiError,
  BudgetSummaryResponseSchema,
  DataForSEOReadinessSchema,
  ExternalBalanceResponseSchema,
  ExternalCheckResponseSchema,
  HealthResponseSchema,
  SessionResponseSchema,
  SpendLedgerProviderSchema,
  fetchExternalBalance,
  type BudgetSummaryResponse,
} from '../../lib/api';
import { StatusShell } from '../../pages/StatusShell';
import { errorRoute, mockApiRoutes, okRoute } from '../../test/api-fixtures';
import { BudgetSpendLedgerCard } from './BudgetSpendLedgerCard';
import { ExternalConnectivityCard } from './ExternalConnectivityCard';

class StubEventSource {
  url: string;
  readyState = 1;
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  close = vi.fn(() => {
    this.readyState = 2;
  });

  constructor(url: string | URL) {
    this.url = typeof url === 'string' ? url : url.toString();
  }

  addEventListener(): void {}
  removeEventListener(): void {}
}

function renderWithQueryClient(ui: ReactNode) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
  return render(<QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>);
}

const sampleHealth = {
  status: 'ok',
  service: 'quasarank',
  version: '0.2.0',
  db: 'ok',
  slots: {
    'data.serp_enrichment': 'local',
    'audit.page_analyzer_ext': 'stub',
  },
};

function makeSummary(overrides: Partial<BudgetSummaryResponse> = {}): BudgetSummaryResponse {
  return {
    utc_day: '2026-11-24',
    single_call_usd_limit: 2.0,
    daily_usd_limit: 10.0,
    today_spend_usd: 0.1452,
    today_settled_usd: 0.1452,
    today_reserved_usd: 0.0,
    remaining_daily_usd: 9.8548,
    rolling_30d_spend_usd: 3.421,
    today_paid_call_count: 4,
    today_free_call_count: 6,
    providers: {
      dataforseo: { configured: true, mode: 'direct' },
      openrouter: {
        configured: true,
        base_url: 'https://openrouter.ai/api/v1',
        model: 'openai/gpt-5.6-luna',
      },
    },
    by_provider_30d: [
      { provider: 'dataforseo', spend_usd: 3.12, call_count: 42 },
      { provider: 'openrouter', spend_usd: 0.301, call_count: 11 },
    ],
    total_entries: 2,
    recent_entries: [
      {
        id: '01935c1a-0000-7000-8000-000000000001',
        project_id: null,
        provider: 'dataforseo',
        endpoint: '/v3/dataforseo_labs/google/keyword_overview/live',
        operation: 'labs.keyword_overview',
        channel: 'paid',
        estimated_usd: 0.0132,
        actual_usd: 0.0126,
        charged_on_parse_error: false,
        http_status: 200,
        upstream_status_code: 20000,
        request_id: 'req_001',
        idempotency_key: null,
        created_at: '2026-11-24T10:15:00Z',
      },
      {
        id: '01935c1a-0000-7000-8000-000000000002',
        project_id: null,
        provider: 'dataforseo',
        endpoint: '/v3/backlinks/summary/live',
        operation: 'backlinks.summary',
        channel: 'paid',
        estimated_usd: 0.025,
        actual_usd: 0.0245,
        charged_on_parse_error: true,
        http_status: 200,
        upstream_status_code: 20000,
        request_id: 'req_002',
        idempotency_key: null,
        created_at: '2026-11-24T10:12:00Z',
      },
    ],
    ...overrides,
  };
}

describe('ExternalConnectivityCard and BudgetSpendLedgerCard', () => {
  beforeEach(() => {
    vi.stubGlobal('EventSource', StubEventSource);
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('emits zero budget or external calls when standalone StatusShell is unauthenticated', async () => {
    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: '/api/v1/health', schema: HealthResponseSchema, body: sampleHealth }),
      errorRoute({
        method: 'GET',
        path: '/api/v1/session',
        status: 401,
        error: { error: 'unauthorized', code: 'UNAUTHORIZED' },
      }),
    ]);

    renderWithQueryClient(<StatusShell />);

    expect(await screen.findByText('Locked')).toBeInTheDocument();
    expect(api.calls('GET', '/api/v1/budget/summary')).toBe(0);
    expect(api.calls('GET', '/api/v1/external/balance')).toBe(0);
    expect(api.calls('POST', '/api/v1/external/check')).toBe(0);
    expect(screen.queryByTestId('external-connectivity-card')).not.toBeInTheDocument();
    expect(screen.queryByTestId('budget-spend-ledger-card')).not.toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('fetches /api/v1/budget/summary once on authenticated mount with zero mount-time external calls', async () => {
    const summary = makeSummary();
    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: '/api/v1/health', schema: HealthResponseSchema, body: sampleHealth }),
      okRoute({
        method: 'GET',
        path: '/api/v1/session',
        schema: SessionResponseSchema,
        body: { authenticated: true },
      }),
      okRoute({
        method: 'GET',
        path: '/api/v1/budget/summary',
        schema: BudgetSummaryResponseSchema,
        body: summary,
      }),
    ]);

    renderWithQueryClient(<StatusShell />);

    expect(await screen.findByTestId('external-connectivity-card')).toBeInTheDocument();
    expect(await screen.findByTestId('budget-spend-ledger-card')).toBeInTheDocument();

    expect(screen.getByText('DataForSEO: Direct')).toBeInTheDocument();
    expect(screen.getByText('OpenRouter: Configured')).toBeInTheDocument();
    expect(
      screen.getByText(
        /Configure QUASARANK_DATAFORSEO_LOGIN \+ QUASARANK_DATAFORSEO_PASSWORD \(plain credentials, never a Base64 token\) and QUASARANK_OPENROUTER_API_KEY in ~\/\.config\/quasarank\/\.env\./,
      ),
    ).toBeInTheDocument();

    // Existing slot routing card remains intact.
    expect(screen.getByText('Placeholder API Slot Routing')).toBeInTheDocument();
    expect(screen.getByText('data.serp_enrichment')).toBeInTheDocument();

    // Single shared summary fetch and zero mount-time external probes.
    expect(api.calls('GET', '/api/v1/budget/summary')).toBe(1);
    expect(api.calls('GET', '/api/v1/external/balance')).toBe(0);
    expect(api.calls('POST', '/api/v1/external/check')).toBe(0);
    api.assertPositiveCallBudget();
  });

  it('renders redacted readiness badge variants for Direct and Not Configured and rejects removed proxy mode', () => {
    expect(
      DataForSEOReadinessSchema.safeParse({ configured: true, mode: 'tr' + 'eg' }).success,
    ).toBe(false);
    expect(SpendLedgerProviderSchema.safeParse('tr' + 'eg').success).toBe(false);

    const { rerender } = renderWithQueryClient(
      <ExternalConnectivityCard
        providers={{
          dataforseo: { configured: true, mode: 'direct' },
          openrouter: {
            configured: false,
            base_url: 'https://openrouter.ai/api/v1',
            model: 'openai/gpt-5.6-luna',
          },
        }}
      />,
    );

    expect(screen.getByText('DataForSEO: Direct')).toBeInTheDocument();
    expect(screen.getByText('OpenRouter: Not Configured')).toBeInTheDocument();

    rerender(
      <QueryClientProvider client={new QueryClient()}>
        <ExternalConnectivityCard
          providers={{
            dataforseo: { configured: false, mode: 'none' },
            openrouter: {
              configured: false,
              base_url: 'https://openrouter.ai/api/v1',
              model: 'openai/gpt-5.6-luna',
            },
          }}
        />
      </QueryClientProvider>,
    );

    expect(screen.getByText('DataForSEO: Not Configured')).toBeInTheDocument();
  });

  it('runs user-initiated zero-cost Check Connection (Free) for DataForSEO and OpenRouter', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        schema: ExternalCheckResponseSchema,
        body: {
          checks: [
            {
              provider: 'dataforseo',
              configured: true,
              ok: true,
              latency_ms: 142,
              detail: { mode: 'direct', balance_usd: 42.75, timezone: 'UTC' },
              checked_at: '2026-11-24T10:21:00Z',
            },
          ],
        },
      }),
      okRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        schema: ExternalCheckResponseSchema,
        body: {
          checks: [
            {
              provider: 'openrouter',
              configured: true,
              ok: true,
              latency_ms: 98,
              detail: {
                base_url: 'https://openrouter.ai/api/v1',
                model: 'openai/gpt-5.6-luna',
                limit_remaining_usd: 18.4,
                is_free_tier: false,
              },
              checked_at: '2026-11-24T10:21:05Z',
            },
          ],
        },
      }),
    ]);

    const user = userEvent.setup();
    renderWithQueryClient(<ExternalConnectivityCard providers={makeSummary().providers} />);

    expect(api.calls('POST', '/api/v1/external/check')).toBe(0);

    await user.click(screen.getByTestId('check-dataforseo-btn'));
    expect(await screen.findByText(/142 ms/)).toBeInTheDocument();
    expect(screen.getByText(/\$42\.75/)).toBeInTheDocument();

    await user.click(screen.getByTestId('check-openrouter-btn'));
    expect(await screen.findByText(/98 ms/)).toBeInTheDocument();
    expect(screen.getByText(/\$18\.40/)).toBeInTheDocument();

    expect(api.requests()).toEqual([
      { method: 'POST', url: '/api/v1/external/check', body: { provider: 'dataforseo' } },
      { method: 'POST', url: '/api/v1/external/check', body: { provider: 'openrouter' } },
    ]);
    api.assertPositiveCallBudget();
  });

  it('displays actionable diagnostics on failed connectivity checks (400/401/402/412 and HTTP 502)', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        schema: ExternalCheckResponseSchema,
        body: {
          checks: [
            {
              provider: 'dataforseo',
              configured: true,
              ok: false,
              code: 'VALIDATION_ERROR',
              message:
                'Enter your plain DataForSEO API login (email) and API password separately — do not paste a Base64 token.',
              latency_ms: 0,
              checked_at: '2026-11-24T10:21:00Z',
            },
          ],
        },
      }),
      okRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        schema: ExternalCheckResponseSchema,
        body: {
          checks: [
            {
              provider: 'openrouter',
              configured: false,
              ok: false,
              code: 'EXTERNAL_NOT_CONFIGURED',
              message: 'QUASARANK_OPENROUTER_API_KEY is not configured',
              latency_ms: 0,
              checked_at: '2026-11-24T10:21:01Z',
            },
          ],
        },
      }),
      okRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        schema: ExternalCheckResponseSchema,
        body: {
          checks: [
            {
              provider: 'dataforseo',
              configured: true,
              ok: false,
              code: 'EXTERNAL_BALANCE_DEPLETED',
              message: 'DataForSEO account balance is depleted',
              latency_ms: 75,
              checked_at: '2026-11-24T10:21:02Z',
            },
          ],
        },
      }),
      errorRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        status: 502,
        error: { error: 'invalid OpenRouter API key', code: 'EXTERNAL_AUTH_FAILED' },
      }),
    ]);

    const user = userEvent.setup();
    renderWithQueryClient(<ExternalConnectivityCard providers={makeSummary().providers} />);

    // 400 Base64 paste diagnostic
    await user.click(screen.getByTestId('check-dataforseo-btn'));
    expect(await screen.findByText(/do not paste a Base64 token/i)).toBeInTheDocument();

    // 412 not configured diagnostic
    await user.click(screen.getByTestId('check-openrouter-btn'));
    expect(
      await screen.findByText(/QUASARANK_OPENROUTER_API_KEY is not configured/i),
    ).toBeInTheDocument();

    // 402 DataForSEO balance depleted
    await user.click(screen.getByTestId('check-dataforseo-btn'));
    expect(
      await screen.findByText(/DataForSEO account balance is depleted/i),
    ).toBeInTheDocument();

    // HTTP 502 EXTERNAL_AUTH_FAILED error envelope
    await user.click(screen.getByTestId('check-openrouter-btn'));
    expect(await screen.findByText(/invalid OpenRouter API key/i)).toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('renders budget progress bar tones (<80% neutral, 80-99% amber, >=100% red with cap notice) and reserved badge', () => {
    const noop = () => {};
    const { rerender } = renderWithQueryClient(
      <BudgetSpendLedgerCard
        summary={makeSummary({
          daily_usd_limit: 10.0,
          today_spend_usd: 2.5,
          today_settled_usd: 2.5,
          today_reserved_usd: 0,
          remaining_daily_usd: 7.5,
        })}
        channel="all"
        onChannelChange={noop}
        provider="all"
        onProviderChange={noop}
      />,
    );

    expect(screen.getByTestId('budget-progress-bar')).toHaveAttribute('data-tone', 'neutral');
    expect(screen.queryByTestId('daily-cap-reached-notice')).not.toBeInTheDocument();
    expect(screen.queryByTestId('budget-reserved-badge')).not.toBeInTheDocument();

    // 80%..99% amber + in-flight reserved > 0
    rerender(
      <QueryClientProvider client={new QueryClient()}>
        <BudgetSpendLedgerCard
          summary={makeSummary({
            daily_usd_limit: 10.0,
            today_spend_usd: 8.5,
            today_settled_usd: 8.25,
            today_reserved_usd: 0.25,
            remaining_daily_usd: 1.5,
          })}
          channel="all"
          onChannelChange={noop}
          provider="all"
          onProviderChange={noop}
        />
      </QueryClientProvider>,
    );

    expect(screen.getByTestId('budget-progress-bar')).toHaveAttribute('data-tone', 'amber');
    expect(screen.queryByTestId('daily-cap-reached-notice')).not.toBeInTheDocument();
    expect(screen.getByTestId('budget-reserved-badge')).toHaveTextContent('$0.2500');

    // >= 100% red + exact daily cap notice
    rerender(
      <QueryClientProvider client={new QueryClient()}>
        <BudgetSpendLedgerCard
          summary={makeSummary({
            daily_usd_limit: 10.0,
            today_spend_usd: 10.0,
            today_settled_usd: 10.0,
            today_reserved_usd: 0,
            remaining_daily_usd: 0,
          })}
          channel="all"
          onChannelChange={noop}
          provider="all"
          onProviderChange={noop}
        />
      </QueryClientProvider>,
    );

    expect(screen.getByTestId('budget-progress-bar')).toHaveAttribute('data-tone', 'red');
    expect(screen.getByTestId('daily-cap-reached-notice')).toHaveTextContent(
      'Daily cap reached — paid calls blocked; free auxiliary channels remain open',
    );

    // $0.00 daily limit boundary also displays red cap-reached state
    rerender(
      <QueryClientProvider client={new QueryClient()}>
        <BudgetSpendLedgerCard
          summary={makeSummary({
            daily_usd_limit: 0,
            today_spend_usd: 0,
            today_settled_usd: 0,
            today_reserved_usd: 0,
            remaining_daily_usd: 0,
          })}
          channel="all"
          onChannelChange={noop}
          provider="all"
          onProviderChange={noop}
        />
      </QueryClientProvider>,
    );

    expect(screen.getByTestId('budget-progress-bar')).toHaveAttribute('data-tone', 'red');
    expect(screen.getByTestId('daily-cap-reached-notice')).toBeInTheDocument();
  });

  it('handles Check Live Balance (Free) across 200, 412 EXTERNAL_NOT_CONFIGURED, and 503', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'GET',
        path: '/api/v1/external/balance',
        once: true,
        schema: ExternalBalanceResponseSchema,
        body: {
          provider: 'dataforseo',
          login: 'ac***@example.com',
          timezone: 'UTC',
          balance_usd: 42.75,
          total_deposited_usd: 100.0,
          day_stats: {},
          minute_stats: {},
          checked_at: '2026-11-24T10:20:00Z',
        },
      }),
      errorRoute({
        method: 'GET',
        path: '/api/v1/external/balance',
        once: true,
        status: 412,
        error: { error: 'external provider not configured', code: 'EXTERNAL_NOT_CONFIGURED' },
      }),
      errorRoute({
        method: 'GET',
        path: '/api/v1/external/balance',
        once: true,
        status: 503,
        error: { error: 'upstream timed out', code: 'UPSTREAM_UNAVAILABLE' },
      }),
    ]);

    const user = userEvent.setup();
    const noop = () => {};
    renderWithQueryClient(
      <BudgetSpendLedgerCard
        summary={makeSummary()}
        channel="all"
        onChannelChange={noop}
        provider="all"
        onProviderChange={noop}
      />,
    );

    expect(api.calls('GET', '/api/v1/external/balance')).toBe(0);

    // 200 OK
    await user.click(screen.getByTestId('check-live-balance-btn'));
    expect(await screen.findByText(/\$42\.75/)).toBeInTheDocument();
    expect(screen.getByText(/\$100\.00/)).toBeInTheDocument();
    expect(screen.getByText(/ac\*\*\*@example\.com/)).toBeInTheDocument();

    // 412 EXTERNAL_NOT_CONFIGURED
    await user.click(screen.getByTestId('check-live-balance-btn'));
    expect(
      await screen.findByText(
        /Configure QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD in \.env/,
      ),
    ).toBeInTheDocument();

    // 503 UPSTREAM_UNAVAILABLE
    await user.click(screen.getByTestId('check-live-balance-btn'));
    expect(await screen.findByText(/upstream timed out/i)).toBeInTheDocument();

    api.assertPositiveCallBudget();
  });

  it('filters spend ledger by channel pills and provider dropdown, shows Charged (Parse Err) badge and empty state', async () => {
    const initialSummary = makeSummary();
    const emptyFilteredSummary = makeSummary({
      total_entries: 0,
      recent_entries: [],
    });

    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: '/api/v1/health', schema: HealthResponseSchema, body: sampleHealth }),
      okRoute({
        method: 'GET',
        path: '/api/v1/session',
        schema: SessionResponseSchema,
        body: { authenticated: true },
      }),
      okRoute({
        method: 'GET',
        path: '/api/v1/budget/summary',
        search: '',
        schema: BudgetSummaryResponseSchema,
        body: initialSummary,
      }),
      okRoute({
        method: 'GET',
        path: '/api/v1/budget/summary',
        search: '?channel=free',
        schema: BudgetSummaryResponseSchema,
        body: emptyFilteredSummary,
      }),
      okRoute({
        method: 'GET',
        path: '/api/v1/budget/summary',
        search: '?provider=openrouter&channel=free',
        schema: BudgetSummaryResponseSchema,
        body: emptyFilteredSummary,
      }),
    ]);

    const user = userEvent.setup();
    renderWithQueryClient(<StatusShell />);

    expect(await screen.findByText('labs.keyword_overview')).toBeInTheDocument();
    expect(screen.getByText('backlinks.summary')).toBeInTheDocument();
    expect(screen.getByText('Charged (Parse Err)')).toBeInTheDocument();

    // Switch channel filter pill to Free
    await user.click(screen.getByRole('button', { name: 'Free' }));
    expect(
      await screen.findByText(
        'No external API calls recorded yet. Paid requests are estimated and checked against your local USD caps before leaving this machine.',
      ),
    ).toBeInTheDocument();

    // Switch provider select to OpenRouter
    await user.selectOptions(screen.getByLabelText(/filter by provider/i), 'openrouter');
    await waitFor(() => {
      expect(
        api.calls('GET', '/api/v1/budget/summary', '?provider=openrouter&channel=free'),
      ).toBe(1);
    });

    api.assertPositiveCallBudget();
  });

  it('preserves previous provider badges and spend metrics while filtered ledger refetch is in flight', async () => {
    const initialSummary = makeSummary();
    const filteredSummary = makeSummary({
      total_entries: 0,
      recent_entries: [],
    });

    let resolveFiltered!: () => void;
    const filteredGate = new Promise<void>((resolve) => {
      resolveFiltered = resolve;
    });

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/health') {
        return new Response(JSON.stringify(sampleHealth), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url === '/api/v1/session') {
        return new Response(JSON.stringify({ authenticated: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url === '/api/v1/budget/summary') {
        return new Response(JSON.stringify(initialSummary), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url === '/api/v1/budget/summary?channel=free') {
        await filteredGate;
        return new Response(JSON.stringify(filteredSummary), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return new Response(JSON.stringify({ error: 'not found' }), {
        status: 404,
        headers: { 'Content-Type': 'application/json' },
      });
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    renderWithQueryClient(<StatusShell />);

    expect(await screen.findByText('DataForSEO: Direct')).toBeInTheDocument();
    expect(screen.getByText('OpenRouter: Configured')).toBeInTheDocument();
    expect(screen.getByText('labs.keyword_overview')).toBeInTheDocument();

    // Trigger filter switch; refetch is still pending behind filteredGate.
    await user.click(screen.getByRole('button', { name: 'Free' }));

    // Previous connectivity badges and rows must stay rendered without flashing Not Configured / Loading.
    expect(screen.getByText('DataForSEO: Direct')).toBeInTheDocument();
    expect(screen.getByText('OpenRouter: Configured')).toBeInTheDocument();
    expect(screen.queryByText('DataForSEO: Not Configured')).not.toBeInTheDocument();
    expect(screen.queryByText('Loading budget summary...')).not.toBeInTheDocument();

    resolveFiltered();
    expect(
      await screen.findByText(
        'No external API calls recorded yet. Paid requests are estimated and checked against your local USD caps before leaving this machine.',
      ),
    ).toBeInTheDocument();
  });

  it('renders custom OpenAI-compatible models_available check, pending reservation row, summary error alert, and default HTTP error codes', async () => {
    const api = mockApiRoutes([
      okRoute({
        method: 'POST',
        path: '/api/v1/external/check',
        once: true,
        schema: ExternalCheckResponseSchema,
        body: {
          checks: [
            {
              provider: 'openrouter',
              configured: true,
              ok: true,
              latency_ms: 88,
              detail: { models_available: 6 },
              checked_at: '2026-11-24T10:22:00Z',
            },
          ],
        },
      }),
    ]);

    const user = userEvent.setup();
    renderWithQueryClient(
      <>
        <ExternalConnectivityCard
          providers={{
            dataforseo: { configured: false, mode: 'none' },
            openrouter: {
              configured: true,
              base_url: 'http://127.0.0.1:11434/v1',
              model: 'openai/gpt-5.6-luna',
            },
          }}
        />
        <BudgetSpendLedgerCard
          summary={makeSummary({
            recent_entries: [
              {
                id: '01935c1a-0000-7000-8000-000000000003',
                project_id: null,
                provider: 'openrouter',
                endpoint: '/chat/completions',
                operation: 'llm.chat_completions',
                channel: 'paid',
                estimated_usd: 0.05,
                actual_usd: null,
                charged_on_parse_error: false,
                http_status: null,
                upstream_status_code: null,
                request_id: 'req_003',
                created_at: '2026-11-24T10:25:00Z',
              },
            ],
          })}
          error={new Error('budget summary temporarily unavailable')}
          channel="all"
          onChannelChange={() => {}}
          provider="all"
          onProviderChange={() => {}}
        />
      </>,
    );

    await user.click(screen.getByTestId('check-openrouter-btn'));
    expect(await screen.findByText(/6 models available/)).toBeInTheDocument();
    expect(screen.getByText('Pending')).toBeInTheDocument();
    expect(screen.getByText('budget summary temporarily unavailable')).toBeInTheDocument();
    api.assertPositiveCallBudget();

    // Verify defaultCodeForStatus mappings for 402/412/429/501/502/503 when server omits `code`
    const statusCodeExpectations: Array<[number, string]> = [
      [402, 'BUDGET_EXCEEDED'],
      [412, 'EXTERNAL_NOT_CONFIGURED'],
      [429, 'RATE_LIMITED'],
      [501, 'ENDPOINT_UNSUPPORTED'],
      [502, 'EXTERNAL_AUTH_FAILED'],
      [503, 'UPSTREAM_UNAVAILABLE'],
    ];

    for (const [status, expectedCode] of statusCodeExpectations) {
      vi.stubGlobal(
        'fetch',
        vi.fn(
          async () =>
            new Response(JSON.stringify({ error: `status ${status}` }), {
              status,
              headers: { 'Content-Type': 'application/json' },
            }),
        ),
      );
      let caught: unknown;
      try {
        await fetchExternalBalance();
      } catch (err) {
        caught = err;
      }
      expect(caught).toBeInstanceOf(ApiError);
      expect((caught as ApiError).status).toBe(status);
      expect((caught as ApiError).code).toBe(expectedCode);
    }
  });
});
