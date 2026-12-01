import '@testing-library/jest-dom/vitest';
import { act, cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { ExchangeResponseSchema } from '../lib/api';

interface MockEventSourceInstance {
  url: string;
  readyState: number;
  onopen: ((event: Event) => void) | null;
  onmessage: ((event: MessageEvent) => void) | null;
  onerror: ((event: Event) => void) | null;
  addEventListener: (type: string, listener: EventListenerOrEventListenerObject) => void;
  removeEventListener: (type: string, listener: EventListenerOrEventListenerObject) => void;
  close: ReturnType<typeof vi.fn>;
  emitOpen: () => void;
  emitMessage: (data?: string) => void;
  emitNamedEvent: (type: string, payload: unknown) => void;
}

class MockEventSource implements MockEventSourceInstance {
  static instances: MockEventSource[] = [];

  url: string;
  readyState = 0;
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  private listeners = new Map<string, Set<EventListenerOrEventListenerObject>>();
  close = vi.fn(() => {
    this.readyState = 2;
  });

  constructor(url: string | URL) {
    this.url = typeof url === 'string' ? url : url.toString();
    MockEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: EventListenerOrEventListenerObject): void {
    let bucket = this.listeners.get(type);
    if (!bucket) {
      bucket = new Set();
      this.listeners.set(type, bucket);
    }
    bucket.add(listener);
  }

  removeEventListener(type: string, listener: EventListenerOrEventListenerObject): void {
    this.listeners.get(type)?.delete(listener);
  }

  emitOpen(): void {
    this.readyState = 1;
    this.onopen?.(new Event('open'));
  }

  emitMessage(data = 'ping'): void {
    this.onmessage?.(new MessageEvent('message', { data }));
  }

  emitNamedEvent(type: string, payload: unknown): void {
    const data = typeof payload === 'string' ? payload : JSON.stringify(payload);
    const event = new MessageEvent(type, { data });
    const bucket = this.listeners.get(type);
    if (!bucket) {
      return;
    }
    for (const listener of bucket) {
      if (typeof listener === 'function') {
        listener(event);
      } else {
        listener.handleEvent(event);
      }
    }
  }
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const sampleHealth = {
  status: 'ok',
  service: 'quasarank',
  version: '0.1.0',
  db: 'ok',
  slots: {
    'audit.page_analyzer_ext': 'stub',
    'search.opportunity_scorer': 'local',
    'ai_visibility.evaluator': 'local',
    'content.semantic_processor': 'stub',
    'data.serp_enrichment': 'local',
    'data.js_renderer': 'local',
  },
};

const sampleBudgetSummary = {
  utc_day: '2026-11-24',
  single_call_usd_limit: 2.0,
  daily_usd_limit: 10.0,
  today_spend_usd: 0.0,
  today_settled_usd: 0.0,
  today_reserved_usd: 0.0,
  remaining_daily_usd: 10.0,
  rolling_30d_spend_usd: 0.0,
  today_paid_call_count: 0,
  today_free_call_count: 0,
  providers: {
    dataforseo: { configured: false, mode: 'none' },
    openrouter: {
      configured: false,
      base_url: 'https://openrouter.ai/api/v1',
      model: 'openai/gpt-5.6-luna',
    },
  },
  by_provider_30d: [],
  total_entries: 0,
  recent_entries: [],
};

describe('StatusShell', () => {
  beforeEach(() => {
    MockEventSource.instances = [];
    vi.stubGlobal('EventSource', MockEventSource);
  });

  afterEach(() => {
    cleanup();
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('renders health status, service name, slot routing table, and SSE connected state when authenticated', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth, 200);
      }
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true }, 200);
      }
      if (url.startsWith('/api/v1/budget/summary')) {
        return jsonResponse(sampleBudgetSummary, 200);
      }
      return jsonResponse({ error: 'not found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/status']} />);

    expect(await screen.findByText('quasarank')).toBeInTheDocument();
    expect(screen.getByText(/Quasarank Lite · SEO & GEO for B2B SaaS · workbench status · v0\.1\.0/)).toBeInTheDocument();
    expect(screen.getByTestId('health-status-badge')).toHaveTextContent('ok');
    expect(screen.getByText('audit.page_analyzer_ext')).toBeInTheDocument();
    expect(screen.getByText('search.opportunity_scorer')).toBeInTheDocument();
    expect(screen.getByText('ai_visibility.evaluator')).toBeInTheDocument();
    expect(screen.getByText('content.semantic_processor')).toBeInTheDocument();
    expect(screen.getByText('data.serp_enrichment')).toBeInTheDocument();
    expect(screen.getByText('data.js_renderer')).toBeInTheDocument();

    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });
    expect(MockEventSource.instances[0]?.url).toBe('/api/v1/events');

    act(() => {
      MockEventSource.instances[0]?.emitOpen();
    });
    expect(await screen.findByTestId('sse-status')).toHaveTextContent(/connected/i);
    expect(screen.getByTestId('sse-heartbeat-count')).toHaveTextContent('1');

    act(() => {
      MockEventSource.instances[0]?.emitMessage('ping');
    });
    expect(screen.getByTestId('sse-heartbeat-count')).toHaveTextContent('2');
  });

  it('opens UnlockModal on 401 session, exchanges bootstrap token, closes modal, and re-fetches session', async () => {
    let authenticated = false;
    let sessionFetchCount = 0;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth, 200);
      }
      if (url === '/api/v1/session') {
        sessionFetchCount += 1;
        if (!authenticated) {
          return jsonResponse({ error: 'unauthorized' }, 401);
        }
        return jsonResponse({ authenticated: true }, 200);
      }
      if (url === '/api/v1/auth/exchange' && init?.method === 'POST') {
        const parsed = JSON.parse(String(init.body ?? '{}')) as { token?: string };
        if (parsed.token === 'abc123') {
          authenticated = true;
          return jsonResponse({ authenticated: true }, 200);
        }
        return jsonResponse({ error: 'unauthorized' }, 401);
      }
      if (url.startsWith('/api/v1/budget/summary')) {
        return jsonResponse(sampleBudgetSummary, 200);
      }
      return jsonResponse({ error: 'not found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/status']} />);

    const dialog = await screen.findByRole('dialog');
    expect(dialog).toBeInTheDocument();

    // Unauthenticated view must never issue budget or external probes.
    const preAuthExternalCalls = fetchMock.mock.calls.filter(([reqUrl]) => {
      const target = typeof reqUrl === 'string' ? reqUrl : reqUrl.toString();
      return target.startsWith('/api/v1/budget/') || target.startsWith('/api/v1/external/');
    });
    expect(preAuthExternalCalls).toHaveLength(0);

    const input = screen.getByLabelText(/bootstrap token/i);
    await user.type(input, 'abc123');
    await user.click(screen.getByRole('button', { name: /unlock/i }));

    await waitFor(() => {
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });

    const exchangeCall = fetchMock.mock.calls.find(
      ([url, init]) => url === '/api/v1/auth/exchange' && init?.method === 'POST',
    );
    expect(exchangeCall).toBeDefined();
    expect(JSON.parse(String(exchangeCall?.[1]?.body))).toEqual({ token: 'abc123' });

    await waitFor(() => {
      expect(sessionFetchCount).toBeGreaterThanOrEqual(2);
    });
  });

  it('shows inline error feedback in UnlockModal when token exchange fails with 401', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth, 200);
      }
      if (url === '/api/v1/session') {
        return jsonResponse({ error: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/auth/exchange' && init?.method === 'POST') {
        return jsonResponse({ error: 'unauthorized' }, 401);
      }
      return jsonResponse({ error: 'not found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/status']} />);

    await screen.findByRole('dialog');
    await user.type(screen.getByLabelText(/bootstrap token/i), 'wrong-token');
    await user.click(screen.getByRole('button', { name: /unlock/i }));

    expect(await screen.findByRole('alert')).toHaveTextContent(/invalid bootstrap token/i);
    expect(screen.getByRole('dialog')).toBeInTheDocument();

    const externalCalls = fetchMock.mock.calls.filter(([reqUrl]) => {
      const target = typeof reqUrl === 'string' ? reqUrl : reqUrl.toString();
      return target.startsWith('/api/v1/budget/') || target.startsWith('/api/v1/external/');
    });
    expect(externalCalls).toHaveLength(0);
  });

  it('renders non-numeric dev version without a redundant v prefix', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/health') {
        return jsonResponse({ ...sampleHealth, version: 'dev' }, 200);
      }
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true }, 200);
      }
      if (url.startsWith('/api/v1/budget/summary')) {
        return jsonResponse(sampleBudgetSummary, 200);
      }
      return jsonResponse({ error: 'not found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/status']} />);

    expect(await screen.findByText('quasarank')).toBeInTheDocument();
    expect(screen.getByText('Quasarank Lite · SEO & GEO for B2B SaaS · workbench status · dev')).toBeInTheDocument();
    expect(screen.queryByText(/vdev/i)).not.toBeInTheDocument();
  });

  it('auto-exchanges URL ?token= on mount, strips it from address bar, and avoids UnlockModal flash', async () => {
    window.history.replaceState(null, '', '/status?view=status&token=url-dev-token-123#section');

    let authenticated = false;
    let resolveExchange: (() => void) | null = null;
    const exchangeGate = new Promise<void>((resolve) => {
      resolveExchange = resolve;
    });

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth, 200);
      }
      if (url === '/api/v1/auth/exchange' && init?.method === 'POST') {
        await exchangeGate;
        const parsed = JSON.parse(String(init.body ?? '{}')) as { token?: string };
        if (parsed.token === 'url-dev-token-123') {
          authenticated = true;
          return jsonResponse({ authenticated: true }, 200);
        }
        return jsonResponse({ error: 'unauthorized' }, 401);
      }
      if (url === '/api/v1/session') {
        if (!authenticated) {
          return jsonResponse({ error: 'unauthorized' }, 401);
        }
        return jsonResponse({ authenticated: true }, 200);
      }
      if (url.startsWith('/api/v1/budget/summary')) {
        return jsonResponse(sampleBudgetSummary, 200);
      }
      return jsonResponse({ error: 'not found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/status']} />);

    await waitFor(() => {
      expect(window.location.search).toBe('?view=status');
    });
    expect(window.location.hash).toBe('#section');
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();

    const exchangeCall = fetchMock.mock.calls.find(
      ([url, init]) => url === '/api/v1/auth/exchange' && init?.method === 'POST',
    );
    expect(exchangeCall).toBeDefined();
    expect(JSON.parse(String(exchangeCall?.[1]?.body))).toEqual({ token: 'url-dev-token-123' });

    act(() => {
      resolveExchange?.();
    });

    expect(await screen.findByText('Authenticated')).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });
  });

  it('rejects unauthenticated or empty exchange payloads in ExchangeResponseSchema', () => {
    expect(ExchangeResponseSchema.safeParse({}).success).toBe(false);
    expect(ExchangeResponseSchema.safeParse({ authenticated: false }).success).toBe(false);
    expect(ExchangeResponseSchema.safeParse({ ok: false }).success).toBe(false);
    expect(ExchangeResponseSchema.safeParse({ authenticated: true }).success).toBe(true);
    expect(ExchangeResponseSchema.safeParse({ ok: true }).success).toBe(true);
  });
});
