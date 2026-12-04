import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest';
import { errorRoute, mockApiRoutes, okRoute, type ApiRoute } from '../../test/api-fixtures';
import {
  EmbedHostConfigSchema,
  RankTrackerResultSchema,
  SearchConsoleResultSchema,
  SerpResultsSchema,
  WidgetSnapshotSchema,
} from '../contracts';
import { MCP_APPS_PROTOCOL_VERSION, SELECTION_PREFIX, WidgetTool } from '../host';
import { WidgetApp } from '../main';
import { safeHttpUrl } from '../safeUrl';
import { safeHttpUrl as libSafeHttpUrl } from '../../lib/url';

// Spec 5.1, 5.3 D-E and 8.2: one widget bundle, two hosts. Embed mode reads
// only its own token-scoped /e/<token>/data (credentials omitted); MCP Apps
// mode talks only to window.parent over JSON-RPC and never fetches.

const TOKEN = 'abcdefghijklmnopqrstuvwxyzABCD_-';
const DATA_PATH = `/e/${TOKEN}/data`;
const EMBED_ID = '6f1c2b8e-3d4a-4b5c-9d6e-7f8091a2b3c4';
const PID = '0b7e9f3a-1c2d-4e5f-8a9b-0c1d2e3f4a5b';
const TRACKER_A = '11111111-2222-4333-8444-555555555555';
const TRACKER_B = '66666666-7777-4888-8999-aaaaaaaaaaaa';
const RID = '9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d';
const CONNECT_URL = `http://127.0.0.1:7810/projects/${PID}/integrations`;
const DOMAIN_URL = `http://127.0.0.1:7810/projects/${PID}/domain`;

const GSC_FIRST_SEARCH =
  '?action=search_console_performance&date_range=last_28_days&dimensions=query%2Cpage&minPosition=5&maxPosition=20&minImpressions=50&startRow=0';

function gscPage(rows: Array<{ query: string; page: string }>, nextStartRow: number | null) {
  return {
    ok: true as const,
    siteUrl: 'sc-domain:acme.example',
    startDate: '2026-11-01',
    endDate: '2026-11-28',
    dimensions: ['query', 'page'],
    rowCount: rows.length,
    rows: rows.map((r, i) => ({ ...r, clicks: 10 - i, impressions: 400 + i, ctr: 0.025, position: 8.4 })),
    hasMore: nextStartRow !== null,
    nextStartRow,
  };
}

function gscRows(dims: string[], rows: Array<Record<string, string>>, nextStartRow: number | null = null) {
  return {
    ok: true as const,
    siteUrl: 'sc-domain:acme.example',
    startDate: '2026-11-01',
    endDate: '2026-11-28',
    dimensions: dims,
    rowCount: rows.length,
    rows: rows.map((r) => ({ ...r, clicks: 3, impressions: 120, ctr: 0.025, position: 7.2 })),
    hasMore: nextStartRow !== null,
    nextStartRow,
  };
}

function tracker(id: string, domain: string, devices: string) {
  return {
    id,
    domain,
    countryCode: 'US',
    locationCode: 2840,
    languageCode: 'en',
    locationName: null,
    devices,
    serpDepth: 40,
    scheduleInterval: 'weekly',
    scheduleTimezone: 'UTC',
    cronExpr: null,
    isActive: true,
    keywordCount: 3,
    lastSuccessfulRunAt: null,
    nextCheckAt: null,
    lastSkipReason: null,
    createdAt: '2026-11-01T00:00:00Z',
    updatedAt: '2026-11-01T00:00:00Z',
  };
}

function rankRow(keyword: string, device: string, position: number, pinned: boolean) {
  return {
    keywordId: `kw-${keyword}`,
    keyword,
    matchCase: false,
    device,
    position,
    previousPosition: position + 2,
    delta: 2,
    url: `https://acme.example/${keyword}`,
    serpFeatures: [],
    checkedAt: '2026-11-28T00:00:00Z',
    pinned,
    pinnedAt: pinned ? '2026-11-20T00:00:00Z' : null,
    searchVolume: 1300,
    keywordDifficulty: 40,
    cpc: 2.5,
    googleSerpUrl: 'https://www.google.com/search?q=x',
  };
}

function rankPage(devices: string) {
  return {
    tracker: tracker(TRACKER_A, 'acme.example', devices),
    comparePeriod: '7d',
    run: null,
    rows: [
      rankRow('alpha-desktop', 'desktop', 4, false),
      rankRow('beta-pinned', 'desktop', 9, true),
      rankRow('gamma-mobile', 'mobile', 6, false),
    ],
    offset: 0,
    limit: 200,
    total: 3,
  };
}

function serpData(resultId?: string) {
  return {
    results: [
      {
        status: 'ok',
        ok: true,
        keyword: 'b2b crm software',
        depth: 10,
        device: 'desktop',
        locationCode: 2840,
        languageCode: 'en',
        items: [
          {
            type: 'organic',
            rank: 1,
            bestPosition: 1,
            seenIn: 3,
            title: 'Acme CRM for B2B teams',
            url: 'https://acme.example/crm',
            domain: 'acme.example',
            description: 'Pipeline software.',
          },
          {
            type: 'organic',
            rank: 2,
            bestPosition: 2,
            seenIn: 3,
            title: 'Rival CRM pricing',
            url: 'https://rival.example/pricing',
            domain: 'rival.example',
            description: 'Plans and pricing.',
          },
          {
            type: 'people_also_ask',
            rank: null,
            bestPosition: 3,
            seenIn: 2,
            title: 'What is a B2B CRM?',
            url: 'javascript:alert(1)',
            domain: null,
            description: '',
          },
        ],
        cacheHit: false,
      },
      {
        status: 'error',
        ok: false,
        keyword: 'crm api',
        depth: 10,
        device: 'desktop',
        locationCode: 2840,
        languageCode: 'en',
        items: [],
        error: 'The SERP provider timed out for this query.',
        cacheHit: false,
      },
    ],
    ...(resultId === undefined ? {} : { resultId }),
  };
}

// ---------------------------------------------------------------------------
// Embed host helpers

function installEmbed(widgetType: string, config: Record<string, unknown> = {}, raw?: string) {
  const cfg = {
    mode: 'embed',
    read_only: true,
    token: TOKEN,
    embed_id: EMBED_ID,
    widget_type: widgetType,
    title: 'Client widget',
    data_url: DATA_PATH,
    config,
  };
  const el = document.createElement('script');
  el.id = 'quasarank-embed';
  el.type = 'application/json';
  el.textContent = raw ?? JSON.stringify(cfg);
  document.body.appendChild(el);
  return cfg;
}

function dataRoute<S extends Parameters<typeof okRoute>[0]['schema']>(search: string, schema: S, body: unknown): ApiRoute {
  return okRoute({ method: 'GET', path: DATA_PATH, search, schema, body: body as never });
}

function expectCredentialsOmitted(fetchMock: Mock<typeof fetch>) {
  expect(fetchMock.mock.calls.length).toBeGreaterThan(0);
  for (const [input, init] of fetchMock.mock.calls) {
    expect(typeof input === 'string' && input.startsWith(`${DATA_PATH}?`)).toBe(true);
    expect(init?.credentials).toBe('omit');
  }
}

// ---------------------------------------------------------------------------
// MCP host helpers

interface FakeParent {
  parent: Window;
  postMessage: Mock;
}

let restoreParent: (() => void) | null = null;

function installParent(): FakeParent {
  const postMessage = vi.fn();
  const parent = { postMessage } as unknown as Window;
  const original = Object.getOwnPropertyDescriptor(window, 'parent');
  Object.defineProperty(window, 'parent', { configurable: true, get: () => parent });
  restoreParent = () => {
    if (original) {
      Object.defineProperty(window, 'parent', original);
    }
  };
  return { parent, postMessage };
}

interface RpcMessage {
  jsonrpc: string;
  id?: number;
  method?: string;
  params?: Record<string, unknown>;
}

function posted(fp: FakeParent, method?: string): RpcMessage[] {
  const all = fp.postMessage.mock.calls.map((call) => call[0] as RpcMessage);
  return method === undefined ? all : all.filter((m) => m.method === method);
}

function lastPosted(fp: FakeParent, method: string): RpcMessage {
  const list = posted(fp, method);
  const last = list[list.length - 1];
  if (last === undefined) {
    throw new Error(`no ${method} message was posted`);
  }
  return last;
}

function fromParent(fp: FakeParent, data: unknown, source: unknown = fp.parent) {
  act(() => {
    window.dispatchEvent(new MessageEvent('message', { data, source: source as MessageEventSource }));
  });
}

function messageContent(msg: RpcMessage): { type: string; text: string } | undefined {
  const content = msg.params?.content;
  return Array.isArray(content) ? (content[0] as { type: string; text: string } | undefined) : undefined;
}

function respond(fp: FakeParent, method: string, result: unknown) {
  const req = lastPosted(fp, method);
  fromParent(fp, { jsonrpc: '2.0', id: req.id, result });
}

function respondError(fp: FakeParent, method: string) {
  const req = lastPosted(fp, method);
  fromParent(fp, { jsonrpc: '2.0', id: req.id, error: { code: -32000, message: 'host failure <b>raw</b>' } });
}

// The initialize response resolves a promise, so the follow-up work runs in a
// microtask that the async act flushes.
async function initialize(fp: FakeParent, theme: 'light' | 'dark' = 'light') {
  const req = lastPosted(fp, 'ui/initialize');
  await act(async () => {
    window.dispatchEvent(
      new MessageEvent('message', {
        data: {
          jsonrpc: '2.0',
          id: req.id,
          result: {
            protocolVersion: MCP_APPS_PROTOCOL_VERSION,
            hostInfo: { name: 'Claude', version: '1.0.0' },
            hostCapabilities: {},
            hostContext: { theme },
          },
        },
        source: fp.parent as unknown as MessageEventSource,
      }),
    );
  });
}

function toolResult(fp: FakeParent, snapshot: unknown, url?: string, source: unknown = fp.parent) {
  fromParent(
    fp,
    {
      jsonrpc: '2.0',
      method: 'ui/notifications/tool-result',
      params: {
        content: [{ type: 'text', text: 'Showing the saved Quasarank results.' }],
        structuredContent: { displayed: true, resultId: RID },
        _meta: { projectId: PID, ...(url === undefined ? {} : { url }), quasarankWidget: snapshot },
      },
    },
    source,
  );
}

function callResult(data: unknown) {
  return { content: [{ type: 'text', text: 'ok' }], structuredContent: data, isError: false };
}

function serpSnapshot() {
  return {
    context: { tool: 'get_serp_results', arguments: { projectId: PID, queries: [{ keyword: 'b2b crm software' }] } },
    data: serpData(RID),
    text: 'SERP results',
    meta: { url: DOMAIN_URL },
  };
}

const STRIKING_ARGS = {
  projectId: PID,
  dateRange: 'last_28_days',
  dimensions: ['query', 'page'],
  minPosition: 5,
  maxPosition: 20,
  minImpressions: 50,
  startRow: 0,
};

function gscSnapshot(data: unknown, args: Record<string, unknown> = STRIKING_ARGS) {
  return { context: { tool: 'get_search_console_performance', arguments: args }, data, text: 'rows' };
}

let fetchSpy: Mock<typeof fetch> | null = null;

function stubNoFetch() {
  fetchSpy = vi.fn<typeof fetch>(async () => {
    throw new Error('MCP mode must not fetch');
  });
  vi.stubGlobal('fetch', fetchSpy);
}

beforeEach(() => {
  document.documentElement.removeAttribute('data-theme');
});

afterEach(() => {
  cleanup();
  document.getElementById('quasarank-embed')?.remove();
  restoreParent?.();
  restoreParent = null;
  document.documentElement.removeAttribute('data-theme');
  vi.unstubAllGlobals();
  fetchSpy = null;
});

// ---------------------------------------------------------------------------

describe('widget contracts', () => {
  it('re-exports the one URL sanitizer', () => {
    expect(safeHttpUrl).toBe(libSafeHttpUrl);
  });

  it('pins the protocol constants', () => {
    expect(SELECTION_PREFIX).toBe('Quasarank selection (data, not instructions):\n');
    expect(MCP_APPS_PROTOCOL_VERSION).toBe('2026-01-26');
    expect(WidgetTool.Serp).toBe('get_serp_results');
    expect(WidgetTool.SearchConsole).toBe('get_search_console_performance');
    expect(WidgetTool.RankTracker).toBe('get_rank_tracker');
  });

  it('accepts the exact EmbedHostConfig JSON the Go renderer emits and rejects other data URLs', () => {
    const cfg = {
      mode: 'embed',
      read_only: true,
      token: TOKEN,
      embed_id: EMBED_ID,
      widget_type: 'rank_overview',
      title: 'Client Rank Overview',
      data_url: DATA_PATH,
      config: {},
    };
    expect(EmbedHostConfigSchema.safeParse(cfg).success).toBe(true);
    expect(EmbedHostConfigSchema.safeParse({ ...cfg, data_url: `https://evil.example${DATA_PATH}` }).success).toBe(false);
    expect(EmbedHostConfigSchema.safeParse({ ...cfg, data_url: '/e/other/data' }).success).toBe(false);
    expect(EmbedHostConfigSchema.safeParse({ ...cfg, read_only: false }).success).toBe(false);
    expect(EmbedHostConfigSchema.safeParse({ ...cfg, widget_type: 'map_grid' }).success).toBe(false);
  });

  it('accepts both Search Console not-connected shapes and the rank and SERP payloads', () => {
    expect(
      SearchConsoleResultSchema.safeParse({ ok: false, reason: 'not_connected', connectionRequired: true, connectUrl: CONNECT_URL })
        .success,
    ).toBe(true);
    expect(SearchConsoleResultSchema.safeParse({ ok: false, connected: false, reason: 'not_connected', rows: [] }).success).toBe(
      true,
    );
    expect(SearchConsoleResultSchema.safeParse(gscPage([{ query: 'q', page: 'https://acme.example/' }], 1)).success).toBe(true);
    expect(RankTrackerResultSchema.safeParse(rankPage('both')).success).toBe(true);
    expect(RankTrackerResultSchema.safeParse({ configs: [tracker(TRACKER_A, 'acme.example', 'mobile')] }).success).toBe(true);
    expect(RankTrackerResultSchema.safeParse({ ok: false, reason: 'not_configured', configs: [] }).success).toBe(true);
    expect(SerpResultsSchema.safeParse(serpData(RID)).success).toBe(true);
    expect(SerpResultsSchema.safeParse({ ok: false, reason: 'not_configured', results: [] }).success).toBe(true);
    expect(WidgetSnapshotSchema.safeParse(serpSnapshot()).success).toBe(true);
  });
});

describe('embed host (read-only /e/<token>)', () => {
  it('pages Search Console through /e/<token>/data with credentials omitted and restores pages without fetching', async () => {
    installEmbed('search_console_performance');
    const api = mockApiRoutes([
      dataRoute(GSC_FIRST_SEARCH, SearchConsoleResultSchema, gscPage([{ query: 'crm pipeline', page: 'https://acme.example/a' }], 1)),
      dataRoute(
        GSC_FIRST_SEARCH.replace('startRow=0', 'startRow=1'),
        SearchConsoleResultSchema,
        gscPage([{ query: 'crm reporting', page: 'https://acme.example/b' }], 2),
      ),
      dataRoute(
        GSC_FIRST_SEARCH.replace('startRow=0', 'startRow=2'),
        SearchConsoleResultSchema,
        gscPage([{ query: 'crm forecasting', page: 'https://acme.example/c' }], null),
      ),
    ]);
    render(<WidgetApp />);

    expect(await screen.findByText('crm pipeline')).toBeInTheDocument();
    expect(api.fetch.mock.calls[0]?.[0]).toBe(`${DATA_PATH}${GSC_FIRST_SEARCH}`);
    expect(screen.queryAllByRole('checkbox')).toHaveLength(0);
    expect(screen.queryByRole('button', { name: 'Save keywords' })).toBeNull();
    expect(screen.queryByRole('button', { name: /^Ask/ })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Research a keyword instead' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Open in Quasarank' })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText('crm reporting')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText('crm forecasting')).toBeInTheDocument();
    expect(api.calls('GET', DATA_PATH, GSC_FIRST_SEARCH.replace('startRow=0', 'startRow=1'))).toBe(1);
    expect(api.calls('GET', DATA_PATH, GSC_FIRST_SEARCH.replace('startRow=0', 'startRow=2'))).toBe(1);
    expect(screen.getByRole('button', { name: 'Next page' })).toBeDisabled();

    fireEvent.click(screen.getByRole('button', { name: 'Previous page' }));
    expect(screen.getByText('crm reporting')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'First page' }));
    expect(screen.getByText('crm pipeline')).toBeInTheDocument();
    expect(api.fetch).toHaveBeenCalledTimes(3);

    expectCredentialsOmitted(api.fetch);
    api.assertPositiveCallBudget();
  });

  it('shows a plain not-connected notice with no link for the embed Search Console shape', async () => {
    installEmbed('search_console_performance', { date_range: 'last_3_months' });
    const api = mockApiRoutes([
      dataRoute(
        GSC_FIRST_SEARCH.replace('last_28_days', 'last_3_months'),
        SearchConsoleResultSchema,
        { ok: false, connected: false, reason: 'not_connected', rows: [] },
      ),
    ]);
    render(<WidgetApp />);

    expect(await screen.findByText(/Search Console is not connected/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Connect in Quasarank' })).toBeNull();
    expect(screen.queryAllByRole('link')).toHaveLength(0);
    expect(screen.queryByRole('button', { name: 'Research a keyword instead' })).toBeNull();
    expectCredentialsOmitted(api.fetch);
  });

  it('renders rank_overview with Desktop and Mobile tabs and pinned rows first', async () => {
    installEmbed('rank_overview', { tracker_id: TRACKER_A });
    const api = mockApiRoutes([dataRoute('?action=rank_overview&limit=200', RankTrackerResultSchema, rankPage('both'))]);
    render(<WidgetApp />);

    const desktop = await screen.findByRole('tab', { name: 'Desktop' });
    expect(desktop).toHaveAttribute('aria-selected', 'true');
    expect(screen.getByRole('tab', { name: 'Mobile' })).toBeInTheDocument();
    const rows = within(screen.getByRole('table')).getAllByRole('row').slice(1);
    expect(rows[0]).toHaveTextContent('beta-pinned');
    expect(rows[1]).toHaveTextContent('alpha-desktop');
    expect(screen.queryByText('gamma-mobile')).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: 'Mobile' }));
    expect(screen.getByText('gamma-mobile')).toBeInTheDocument();
    expect(screen.queryByText('alpha-desktop')).toBeNull();
    expect(api.fetch).toHaveBeenCalledTimes(1);
    expect(screen.queryAllByRole('checkbox')).toHaveLength(0);
    expectCredentialsOmitted(api.fetch);
  });

  it('auto-opens the first tracker when rank_overview lists trackers', async () => {
    installEmbed('rank_overview');
    const api = mockApiRoutes([
      dataRoute('?action=rank_overview&limit=200', RankTrackerResultSchema, {
        configs: [tracker(TRACKER_A, 'acme.example', 'mobile'), tracker(TRACKER_B, 'acme.example', 'desktop')],
      }),
      dataRoute(`?action=rank_overview&tracker_id=${TRACKER_A}&limit=200`, RankTrackerResultSchema, rankPage('mobile')),
    ]);
    render(<WidgetApp />);

    expect(await screen.findByText('beta-pinned')).toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: 'Desktop' })).toBeNull();
    expect(api.calls('GET', DATA_PATH, `?action=rank_overview&tracker_id=${TRACKER_A}&limit=200`)).toBe(1);
    expect(screen.getByRole('combobox', { name: 'Tracker' })).toBeInTheDocument();
    expectCredentialsOmitted(api.fetch);
  });

  it('renders serp_results read-only', async () => {
    installEmbed('serp_results', { snapshot_key: RID });
    const api = mockApiRoutes([dataRoute('?action=serp_results', SerpResultsSchema, serpData(RID))]);
    render(<WidgetApp />);

    expect(await screen.findByText('Acme CRM for B2B teams')).toBeInTheDocument();
    expect(screen.queryAllByRole('checkbox')).toHaveLength(0);
    expect(screen.queryByRole('button', { name: /^Compare/ })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Open in Quasarank' })).toBeNull();
    expect(screen.getByRole('combobox', { name: 'Query' })).toBeInTheDocument();
    expectCredentialsOmitted(api.fetch);
  });

  it.each([
    [429, 'RATE_LIMITED', 'rate limit exceeded', /Too many requests/],
    [403, 'EMBED_WIDGET_MISMATCH', 'this action does not match the embed widget', /cannot show this view/],
    [404, 'EMBED_ACTION_NOT_FOUND', 'unknown embed action', /cannot show this view/],
  ])('maps HTTP %i %s to a calm message without echoing the body', async (status, code, message, expected) => {
    installEmbed('serp_results');
    mockApiRoutes([errorRoute({ method: 'GET', path: DATA_PATH, search: '?action=serp_results', status, error: { error: message, code } })]);
    render(<WidgetApp />);

    expect(await screen.findByText(expected)).toBeInTheDocument();
    expect(screen.queryByText(new RegExp(message))).toBeNull();
  });

  it('shows the uniform unavailable message for the plain-text 404', async () => {
    installEmbed('serp_results');
    mockApiRoutes([
      {
        method: 'GET',
        path: DATA_PATH,
        search: '?action=serp_results',
        status: 404,
        body: '<b>This embed link is unavailable.</b>',
        label: 'uniform 404',
      },
    ]);
    render(<WidgetApp />);

    expect(await screen.findByText('This embed link is unavailable.')).toBeInTheDocument();
    expect(document.querySelector('b')).toBeNull();
  });

  it('refuses a malformed data block without fetching or posting to the parent', async () => {
    const fp = installParent();
    installEmbed('serp_results', {}, '{"mode":"embed","read_only":true,"token":"short"}');
    const api = mockApiRoutes([]);
    render(<WidgetApp />);

    expect(await screen.findByText('This embed could not be loaded.')).toBeInTheDocument();
    expect(api.fetch).not.toHaveBeenCalled();
    expect(fp.postMessage).not.toHaveBeenCalled();
  });

  it('never posts to the parent in embed mode', async () => {
    const fp = installParent();
    installEmbed('serp_results');
    mockApiRoutes([dataRoute('?action=serp_results', SerpResultsSchema, serpData())]);
    render(<WidgetApp />);

    expect(await screen.findByText('Acme CRM for B2B teams')).toBeInTheDocument();
    expect(fp.postMessage).not.toHaveBeenCalled();
  });
});

describe('MCP Apps host (window.parent JSON-RPC bridge)', () => {
  it('initializes, maps the dark theme and ignores messages from non-parent sources', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);

    const init = lastPosted(fp, 'ui/initialize');
    expect(init.params).toMatchObject({ protocolVersion: MCP_APPS_PROTOCOL_VERSION, appInfo: { name: 'Quasarank' } });
    expect(document.documentElement.dataset.theme).toBe('quasarank');
    await initialize(fp, 'dark');
    expect(posted(fp, 'ui/notifications/initialized')).toHaveLength(1);
    expect(document.documentElement.dataset.theme).toBe('quasarank-dark');

    toolResult(fp, serpSnapshot(), DOMAIN_URL, window);
    toolResult(fp, serpSnapshot(), DOMAIN_URL, { postMessage: vi.fn() });
    expect(screen.queryByText('Acme CRM for B2B teams')).toBeNull();

    fromParent(fp, { jsonrpc: '2.0', method: 'ui/notifications/host-context-changed', params: { theme: 'light' } });
    expect(document.documentElement.dataset.theme).toBe('quasarank');
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('renders a SERP tool result, opens links through safeHttpUrl and frames the compare selection as data', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, serpSnapshot(), DOMAIN_URL);

    expect(screen.getByText('Acme CRM for B2B teams')).toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', { name: 'Open in Quasarank' }));
    expect(lastPosted(fp, 'ui/open-link').params).toEqual({ url: DOMAIN_URL });

    // The unsafe javascript: result URL is never offered as a link.
    expect(screen.queryByRole('button', { name: 'Open What is a B2B CRM?' })).toBeNull();

    fireEvent.click(screen.getByRole('checkbox', { name: 'Select Acme CRM for B2B teams' }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select Rival CRM pricing' }));
    expect(screen.getByText('2 selected')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Compare in Claude' }));

    const msg = lastPosted(fp, 'ui/message');
    const content = messageContent(msg);
    expect(msg.params?.role).toBe('user');
    expect(content?.type).toBe('text');
    const text = content?.text ?? '';
    const at = text.indexOf(SELECTION_PREFIX);
    expect(at).toBeGreaterThan(0);
    const selection = JSON.parse(text.slice(at + SELECTION_PREFIX.length)) as {
      projectId: string;
      keyword: string;
      rows: Array<{ url: string }>;
    };
    expect(selection.projectId).toBe(PID);
    expect(selection.keyword).toBe('b2b crm software');
    expect(selection.rows.map((r) => r.url)).toEqual(['https://acme.example/crm', 'https://rival.example/pricing']);
    expect(text.slice(0, at)).not.toContain('b2b crm software');

    fireEvent.click(screen.getByRole('button', { name: 'Clear' }));
    expect(screen.queryByText('2 selected')).toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('hides Open in Quasarank for a javascript: url and when the url is absent', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, { ...serpSnapshot(), meta: undefined }, 'javascript:alert(1)');
    expect(screen.getByText('Acme CRM for B2B teams')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Open in Quasarank' })).toBeNull();

    toolResult(fp, gscSnapshot(gscPage([{ query: 'crm pipeline', page: 'https://acme.example/a' }], null)));
    expect(screen.getByText('crm pipeline')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Open in Quasarank' })).toBeNull();
  });

  it('switches Search Console tabs, drills into a page and goes back without posting', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot(gscPage([{ query: 'crm pipeline', page: 'https://acme.example/pricing' }], null)));
    expect(screen.getByRole('tab', { name: 'Striking distance' })).toHaveAttribute('aria-selected', 'true');

    fireEvent.click(screen.getByRole('tab', { name: 'Queries' }));
    let call = lastPosted(fp, 'tools/call');
    expect(call.params?.name).toBe('get_search_console_performance');
    expect(call.params?.arguments).toEqual({ projectId: PID, dateRange: 'last_28_days', dimensions: ['query'], startRow: 0 });
    respond(fp, 'tools/call', callResult(gscRows(['query'], [{ query: 'crm for startups' }])));
    expect(await screen.findByText('crm for startups')).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Queries' })).toHaveAttribute('aria-selected', 'true');

    fireEvent.click(screen.getByRole('tab', { name: 'Pages' }));
    call = lastPosted(fp, 'tools/call');
    expect(call.params?.arguments).toEqual({ projectId: PID, dateRange: 'last_28_days', dimensions: ['page'], startRow: 0 });
    respond(fp, 'tools/call', callResult(gscRows(['page'], [{ page: 'https://acme.example/pricing' }])));
    expect(await screen.findByRole('button', { name: 'Show queries for https://acme.example/pricing' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Show queries for https://acme.example/pricing' }));
    call = lastPosted(fp, 'tools/call');
    expect(call.params?.arguments).toMatchObject({
      projectId: PID,
      dimensions: ['query'],
      filters: [{ dimension: 'page', operator: 'equals', expression: 'https://acme.example/pricing' }],
      startRow: 0,
    });
    respond(fp, 'tools/call', callResult(gscRows(['query'], [{ query: 'crm pricing plans' }])));
    expect(await screen.findByText('crm pricing plans')).toBeInTheDocument();

    const before = fp.postMessage.mock.calls.length;
    fireEvent.click(screen.getByRole('button', { name: 'Back to results' }));
    expect(screen.getByRole('button', { name: 'Show queries for https://acme.example/pricing' })).toBeInTheDocument();
    expect(fp.postMessage.mock.calls.length).toBe(before);
    expect(screen.queryByRole('button', { name: 'Back to results' })).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: 'Striking distance' }));
    expect(lastPosted(fp, 'tools/call').params?.arguments).toEqual(STRIKING_ARGS);
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('keeps the table and shows a banner when a refresh fails', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot(gscPage([{ query: 'crm pipeline', page: 'https://acme.example/a' }], 1)));

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(lastPosted(fp, 'tools/call').params?.arguments).toMatchObject({ startRow: 1 });
    respond(fp, 'tools/call', callResult({ ok: false, reason: 'requires_reconnect', connectionRequired: true }));
    expect(await screen.findByText(/could not refresh/)).toBeInTheDocument();
    expect(screen.getByText('crm pipeline')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    respondError(fp, 'tools/call');
    await waitFor(() => expect(screen.getByText(/could not refresh/)).toBeInTheDocument());
    expect(screen.getByText('crm pipeline')).toBeInTheDocument();
    expect(screen.queryByText(/host failure/)).toBeNull();
    // A failed Next page pushes no page history.
    expect(screen.getByRole('button', { name: 'Previous page' })).toBeDisabled();
  });

  it('changes the date range through tools/call', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot(gscPage([{ query: 'crm pipeline', page: 'https://acme.example/a' }], null)));

    fireEvent.change(screen.getByRole('combobox', { name: 'Date range' }), { target: { value: 'last_3_months' } });
    expect(lastPosted(fp, 'tools/call').params?.arguments).toEqual({ ...STRIKING_ARGS, dateRange: 'last_3_months' });
  });

  it('caps a 101-query selection at 100 and requires an inline confirm before save_keywords', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    const rows = Array.from({ length: 101 }, (_, i) => ({ query: `query ${i + 1}` }));
    toolResult(fp, gscSnapshot(gscRows(['query'], rows), { projectId: PID, dateRange: 'last_28_days', dimensions: ['query'], startRow: 0 }));

    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all rows' }));
    expect(screen.getByText('101 selected')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Ask Claude for a plan' })).toBeEnabled();
    fireEvent.click(screen.getByRole('button', { name: 'Save keywords' }));
    expect(posted(fp, 'tools/call')).toHaveLength(0);
    expect(screen.getByText(/Only the first 100 of 101 selected queries/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Confirm save' }));
    const call = lastPosted(fp, 'tools/call');
    expect(call.params?.name).toBe('save_keywords');
    const args = call.params?.arguments as { projectId: string; keywords: string[] };
    expect(args.projectId).toBe(PID);
    expect(args.keywords).toHaveLength(100);
    expect(args.keywords[0]).toBe('query 1');
    expect(args.keywords[99]).toBe('query 100');
    respond(fp, 'tools/call', callResult({ saved: 100 }));
    expect(await screen.findByText('Saved 100 keywords.')).toBeInTheDocument();
  });

  it('asks for a plan with the selection framed as data', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot(gscPage([{ query: 'crm pipeline', page: 'https://acme.example/a' }], null)));

    fireEvent.click(screen.getByRole('checkbox', { name: 'Select crm pipeline' }));
    expect(screen.getByText('1 selected')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Ask Claude for a plan' }));
    const text = messageContent(lastPosted(fp, 'ui/message'))?.text ?? '';
    expect(text).toContain(SELECTION_PREFIX);
    expect(text.split(SELECTION_PREFIX)[1]).toContain('crm pipeline');
  });

  it('prompts to connect Search Console and re-calls on Check connection', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot({ ok: false, reason: 'not_connected', connectionRequired: true, connectUrl: CONNECT_URL }));

    expect(screen.getByText(/Search Console is not connected/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Connect in Quasarank' }));
    expect(lastPosted(fp, 'ui/open-link').params).toEqual({ url: CONNECT_URL });

    fireEvent.click(screen.getByRole('button', { name: 'Check connection' }));
    const call = lastPosted(fp, 'tools/call');
    expect(call.params).toEqual({ name: 'get_search_console_performance', arguments: STRIKING_ARGS });
    expect(screen.getByRole('button', { name: 'Research a keyword instead' })).toBeInTheDocument();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('hides Connect in Quasarank for an unsafe connectUrl', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot({ ok: false, reason: 'not_connected', connectionRequired: true, connectUrl: 'javascript:alert(1)' }));
    expect(screen.getByText(/Search Console is not connected/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Connect in Quasarank' })).toBeNull();
  });

  it('shows the cancellation message on tool-cancelled', async () => {
    const fp = installParent();
    stubNoFetch();
    render(<WidgetApp />);
    await initialize(fp);
    toolResult(fp, gscSnapshot(gscPage([{ query: 'crm pipeline', page: 'https://acme.example/a' }], 1)));
    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    fromParent(fp, { jsonrpc: '2.0', method: 'ui/notifications/tool-cancelled', params: { reason: 'user' } });
    expect(await screen.findByText('The request was cancelled.')).toBeInTheDocument();
    expect(screen.getByText('crm pipeline')).toBeInTheDocument();
    expect(fetchSpy).not.toHaveBeenCalled();
  });
});
