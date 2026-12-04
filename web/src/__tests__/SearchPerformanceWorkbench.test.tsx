import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { z } from 'zod';
import { App } from '../App';
import {
  GoogleStatusSchema,
  GscChangesSchema,
  GscDetailSchema,
  GscInspectSchema,
  GscOverviewSchema,
  GscSeedsSchema,
  GscTableSchema,
  IndexNowKeySchema,
  IndexNowSubmitSchema,
  SearchOpportunitiesSchema,
} from '../features/first-party/api';
import {
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  SessionResponseSchema,
  type Project,
} from '../lib/api';
import { errorRoute, mockApiRoutes, okRoute, type ApiRoute, type MockApi } from '../test/api-fixtures';

class MockEventSource {
  url: string;
  readyState = 0;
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

const acmeProject: Project = {
  id: '22222222-2222-4222-8222-222222222222',
  name: 'Acme SaaS',
  brand_name: 'Acme Cloud',
  domain: 'acme.example.com',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:05:00Z',
  updated_at: '2026-11-24T10:05:00Z',
};

const SITE_URL = 'sc-domain:acme.example.com';
const PRICING_PAGE = 'https://acme.example.com/pricing';
const BASE = `/api/v1/projects/${acmeProject.id}`;

type GoogleStatus = z.input<typeof GoogleStatusSchema>;
type Overview = z.input<typeof GscOverviewSchema>;
type Table = z.input<typeof GscTableSchema>;
type TableRow = Table['rows'] extends (infer R)[] | null ? R : never;
type Detail = z.input<typeof GscDetailSchema>;
type Inspect = z.input<typeof GscInspectSchema>;
type Inspection = NonNullable<NonNullable<Inspect['results']>[number]['result']>;
type Opportunities = z.input<typeof SearchOpportunitiesSchema>;

const connectedActive: GoogleStatus = {
  oauth_configured: true,
  gsc: {
    connected: true,
    auth_status: 'active',
    site_url: SITE_URL,
    account_email: 'owner@acme.example.com',
    last_error_code: null,
  },
  ga4: {
    connected: false,
    auth_status: null,
    property_id: null,
    property_display_name: null,
    property_time_zone: null,
    property_currency_code: null,
    account_email: null,
    last_error_code: null,
  },
};

function shellRoutes(extra: ApiRoute[]): ApiRoute[] {
  return [
    okRoute({
      method: 'GET',
      path: '/api/v1/session',
      schema: SessionResponseSchema,
      body: { authenticated: true },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/projects',
      schema: ProjectsListResponseSchema,
      body: { projects: [acmeProject] },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/jobs',
      schema: JobsListResponseSchema,
      body: { jobs: [], total: 0 },
    }),
    okRoute({
      method: 'GET',
      path: `${BASE}/google/status`,
      schema: GoogleStatusSchema,
      body: connectedActive,
    }),
    ...extra,
  ];
}

function trendPoint(date: string, clicks: number, position: number | null) {
  return { date, clicks, impressions: clicks * 30, ctr: 1 / 30, position };
}

function overview(overrides: Partial<Overview> = {}): Overview {
  return {
    connected: true,
    range: {
      preset: 'last_28_days',
      start_date: '2026-11-01',
      end_date: '2026-11-28',
      prev_start_date: '2026-10-04',
      prev_end_date: '2026-10-31',
    },
    brand_classified: true,
    totals: { clicks: 120, impressions: 4000, ctr: 0.03, position: 8.4 },
    prev_totals: { clicks: 100, impressions: 3500, ctr: 0.0286, position: 9.1 },
    trend: [
      trendPoint('2026-11-24', 4, 8.1),
      trendPoint('2026-11-25', 5, 8.3),
      trendPoint('2026-11-26', 6, 8.0),
      trendPoint('2026-11-27', 3, 8.6),
      trendPoint('2026-11-28', 7, 8.2),
    ],
    prev_trend: [],
    striking_distance: [
      {
        query: 'acme sso pricing',
        page: PRICING_PAGE,
        clicks: 3,
        impressions: 400,
        ctr: 0.0075,
        position: 11.2,
      },
    ],
    countries: [],
    ...overrides,
  };
}

function tableRow(key: string, clicks: number, overrides: Partial<TableRow> = {}): TableRow {
  return {
    key,
    clicks,
    impressions: clicks * 40,
    ctr: 0.025,
    position: 6.5,
    prev_clicks: clicks - 1,
    ...overrides,
  };
}

function table(dimension: 'query' | 'page', rows: TableRow[]): Table {
  return {
    connected: true,
    dimension,
    page: 1,
    page_size: 25,
    has_next_page: false,
    total_count: rows.length,
    rows,
  };
}

const QUERY_ROWS: TableRow[] = [
  tableRow('acme sso', 30),
  tableRow('acme audit log', 12, { prev_clicks: null }),
];

const PAGE_ROWS: TableRow[] = [tableRow(PRICING_PAGE, 44), tableRow('https://acme.example.com/docs', 21)];

interface GscRouteOptions {
  overviews?: Overview[];
  queryRows?: TableRow[];
  pageRows?: TableRow[];
  extra?: ApiRoute[];
}

// The overview route list is served in order (all but the last once); the
// table answers the query dimension first, then the page dimension.
function gscRoutes(options: GscRouteOptions = {}): ApiRoute[] {
  const overviews = options.overviews ?? [overview()];
  const overviewRoutes = overviews.map((body, index) =>
    okRoute({
      method: 'GET',
      path: `${BASE}/gsc/overview`,
      once: index < overviews.length - 1,
      schema: GscOverviewSchema,
      body,
    }),
  );
  return [
    ...overviewRoutes,
    okRoute({
      method: 'GET',
      path: `${BASE}/gsc/table`,
      once: true,
      schema: GscTableSchema,
      body: table('query', options.queryRows ?? QUERY_ROWS),
    }),
    okRoute({
      method: 'GET',
      path: `${BASE}/gsc/table`,
      schema: GscTableSchema,
      body: table('page', options.pageRows ?? PAGE_ROWS),
    }),
    okRoute({
      method: 'GET',
      path: `${BASE}/gsc/changes`,
      schema: GscChangesSchema,
      body: {
        connected: true,
        gained: [{ key: 'acme sso', current_clicks: 30, previous_clicks: 18, delta: 12 }],
        lost: [{ key: 'acme legacy api', current_clicks: 2, previous_clicks: 9, delta: -7 }],
      },
    }),
    okRoute({
      method: 'GET',
      path: `${BASE}/gsc/seeds`,
      schema: GscSeedsSchema,
      body: {
        site_url: SITE_URL,
        date_range: {
          preset: 'last_28_days',
          start_date: '2026-11-01',
          end_date: '2026-11-28',
          prev_start_date: null,
          prev_end_date: null,
        },
        seeds: [
          {
            keyword: 'acme audit log export',
            reason: 'striking_distance',
            page: 'https://acme.example.com/docs/audit',
            position: 12.3,
            impressions: 210,
            clicks: 2,
          },
        ],
      },
    }),
    ...(options.extra ?? []),
  ];
}

function inspection(overrides: Partial<Inspection> = {}): Inspection {
  return {
    verdict: 'PASS',
    indexingState: 'INDEXING_ALLOWED',
    coverageState: 'Submitted and indexed',
    googleCanonical: PRICING_PAGE,
    userCanonical: PRICING_PAGE,
    lastCrawlTime: '2026-11-27T08:00:00Z',
    robotsTxtState: 'ALLOWED',
    pageFetchState: 'SUCCESSFUL',
    crawledAs: 'MOBILE',
    sitemap: [],
    referringUrls: [],
    mobileUsabilityVerdict: 'VERDICT_UNSPECIFIED',
    richResultsVerdict: 'VERDICT_UNSPECIFIED',
    inspectionResultLink: 'https://search.example.com/inspect?id=1',
    ...overrides,
  };
}

function searchPerformancePath(search = ''): string {
  return `/projects/${acmeProject.id}/search-performance${search}`;
}

function requestParams(api: MockApi, pathSuffix: string): URLSearchParams[] {
  return api
    .requests()
    .filter((request) => new URL(request.url, 'http://localhost').pathname.endsWith(pathSuffix))
    .map((request) => new URL(request.url, 'http://localhost').searchParams);
}

function lastParams(api: MockApi, pathSuffix: string): URLSearchParams | undefined {
  return requestParams(api, pathSuffix).at(-1);
}

// Minimal RFC 4180 parser: returns unquoted cell values per record.
function parseCsv(text: string): string[][] {
  const records: string[][] = [];
  let record: string[] = [];
  let cell = '';
  let quoted = false;
  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i];
    if (quoted) {
      if (ch === '"' && text[i + 1] === '"') {
        cell += '"';
        i += 1;
      } else if (ch === '"') {
        quoted = false;
      } else {
        cell += ch;
      }
    } else if (ch === '"') {
      quoted = true;
    } else if (ch === ',') {
      record.push(cell);
      cell = '';
    } else if (ch === '\r' && text[i + 1] === '\n') {
      record.push(cell);
      records.push(record);
      record = [];
      cell = '';
      i += 1;
    } else if (ch === '\n') {
      record.push(cell);
      records.push(record);
      record = [];
      cell = '';
    } else {
      cell += ch;
    }
  }
  if (cell !== '' || record.length > 0) {
    record.push(cell);
    records.push(record);
  }
  return records;
}

describe('search performance workbench (gsc, inspect, opportunities, indexnow)', () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    vi.stubGlobal('EventSource', MockEventSource);
  });

  afterEach(() => {
    cleanup();
    localStorage.clear();
    sessionStorage.clear();
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('switches search type and hides unsupported controls', async () => {
    const api = mockApiRoutes(shellRoutes(gscRoutes()));
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath()]} />);

    const typeGroup = await screen.findByRole('group', { name: 'Search type' });
    await waitFor(() => expect(lastParams(api, '/gsc/overview')?.get('type')).toBe('web'));
    expect(lastParams(api, '/gsc/overview')?.get('range')).toBe('last_28_days');
    expect(screen.getByRole('tab', { name: 'Queries' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Striking Distance' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Brand filter' })).toBeInTheDocument();
    expect(screen.getByRole('searchbox', { name: 'Query filter' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Device' })).toBeInTheDocument();
    expect(await screen.findByTestId('kpi-position')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Position' })).toBeInTheDocument();

    await user.click(within(typeGroup).getByRole('button', { name: 'Discover' }));
    await waitFor(() => expect(lastParams(api, '/gsc/overview')?.get('type')).toBe('discover'));
    expect(within(typeGroup).getByRole('button', { name: 'Discover' })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    expect(screen.queryByRole('tab', { name: 'Queries' })).toBeNull();
    expect(screen.queryByRole('tab', { name: 'Striking Distance' })).toBeNull();
    expect(screen.getByRole('tab', { name: 'Pages' })).toHaveAttribute('aria-selected', 'true');
    expect(screen.queryByRole('combobox', { name: 'Brand filter' })).toBeNull();
    expect(screen.queryByRole('searchbox', { name: 'Query filter' })).toBeNull();
    expect(screen.queryByRole('combobox', { name: 'Device' })).toBeNull();
    expect(screen.queryByTestId('kpi-position')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Position' })).toBeNull();
    await waitFor(() => expect(lastParams(api, '/gsc/table')?.get('type')).toBe('discover'));
    expect(lastParams(api, '/gsc/table')?.get('dimension')).toBe('page');

    await user.click(within(typeGroup).getByRole('button', { name: 'Google News' }));
    await waitFor(() => expect(lastParams(api, '/gsc/overview')?.get('type')).toBe('googleNews'));
    expect(screen.getByRole('combobox', { name: 'Device' })).toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: 'Queries' })).toBeNull();
    expect(screen.queryByRole('combobox', { name: 'Brand filter' })).toBeNull();
    expect(screen.queryByRole('searchbox', { name: 'Query filter' })).toBeNull();
    expect(screen.queryByTestId('kpi-position')).toBeNull();

    await user.click(within(typeGroup).getByRole('button', { name: 'Web' }));
    expect(await screen.findByRole('tab', { name: 'Queries' })).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('brand filter is mutually exclusive with query text and hidden when brand_classified is false', async () => {
    const api = mockApiRoutes(shellRoutes(gscRoutes()));
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath()]} />);

    const brand = await screen.findByRole('combobox', { name: 'Brand filter' });
    const query = screen.getByRole('searchbox', { name: 'Query filter' });
    expect(brand).toBeEnabled();
    expect(query).toBeEnabled();

    await user.selectOptions(brand, 'BRANDED');
    await waitFor(() =>
      expect(lastParams(api, '/gsc/overview')?.get('brand_filter')).toBe('BRANDED'),
    );
    expect(query).toBeDisabled();

    await user.selectOptions(brand, '');
    expect(query).toBeEnabled();
    await user.type(query, 'acme sso{Enter}');
    await waitFor(() =>
      expect(lastParams(api, '/gsc/overview')?.get('query_text')).toBe('acme sso'),
    );
    expect(lastParams(api, '/gsc/overview')?.has('brand_filter')).toBe(false);
    expect(brand).toBeDisabled();
    api.assertPositiveCallBudget();

    cleanup();
    mockApiRoutes(shellRoutes(gscRoutes({ overviews: [overview({ brand_classified: false })] })));
    render(<App initialEntries={[searchPerformancePath()]} />);
    await waitFor(() => expect(screen.getByTestId('kpi-clicks')).toHaveTextContent('120'));
    expect(screen.queryByRole('combobox', { name: 'Brand filter' })).toBeNull();
    expect(screen.getByRole('searchbox', { name: 'Query filter' })).toBeEnabled();
  });

  it('drops a URL brand filter once the property reports brand_classified false', async () => {
    const api = mockApiRoutes(
      shellRoutes(gscRoutes({ overviews: [overview({ brand_classified: false })] })),
    );

    render(<App initialEntries={[searchPerformancePath('?brand=BRANDED')]} />);

    await waitFor(() => expect(requestParams(api, '/gsc/overview').length).toBeGreaterThanOrEqual(2));
    const overviews = requestParams(api, '/gsc/overview');
    expect(overviews[0]?.get('brand_filter')).toBe('BRANDED');
    for (const params of overviews.slice(1)) {
      expect(params.has('brand_filter')).toBe(false);
    }
    await waitFor(() => expect(screen.getByRole('searchbox', { name: 'Query filter' })).toBeEnabled());
    expect(screen.queryByRole('combobox', { name: 'Brand filter' })).toBeNull();
    const tables = requestParams(api, '/gsc/table');
    expect(tables.at(-1)?.has('brand_filter')).toBe(false);
    api.assertPositiveCallBudget();
  });

  it('re-syncs the query filter input when the URL changes from outside', async () => {
    const api = mockApiRoutes(shellRoutes(gscRoutes()));
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath('?q=acme')]} />);

    const query = await screen.findByRole('searchbox', { name: 'Query filter' });
    expect(query).toHaveValue('acme');
    await waitFor(() => expect(lastParams(api, '/gsc/overview')?.get('query_text')).toBe('acme'));

    const nav = screen.getByRole('navigation', { name: /workspace navigation/i });
    await user.click(within(nav).getByRole('link', { name: 'Search Performance' }));
    await waitFor(() => expect(lastParams(api, '/gsc/overview')?.has('query_text')).toBe(false));
    expect(screen.getByRole('searchbox', { name: 'Query filter' })).toHaveValue('');
    api.assertPositiveCallBudget();
  });

  it('hides comparison deltas when prev_totals is null and leaves trend gaps for null position', async () => {
    const sixteenMonths = overview({
      range: {
        preset: 'last_16_months',
        start_date: '2025-08-02',
        end_date: '2026-11-28',
        prev_start_date: null,
        prev_end_date: null,
      },
      prev_totals: null,
      prev_trend: [],
      trend: [
        trendPoint('2026-11-24', 4, 8.1),
        trendPoint('2026-11-25', 5, 8.3),
        trendPoint('2026-11-26', 0, null),
        trendPoint('2026-11-27', 3, 8.6),
        trendPoint('2026-11-28', 7, 8.2),
      ],
    });
    const api = mockApiRoutes(shellRoutes(gscRoutes({ overviews: [overview(), sixteenMonths] })));
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath()]} />);

    await waitFor(() => expect(screen.getAllByTestId('kpi-delta').length).toBeGreaterThan(0));

    const ranges = screen.getByRole('group', { name: 'Date range' });
    await user.click(within(ranges).getByRole('button', { name: '16m' }));
    await waitFor(() =>
      expect(lastParams(api, '/gsc/overview')?.get('range')).toBe('last_16_months'),
    );
    await waitFor(() => expect(screen.getByText('2025-08-02 to 2026-11-28')).toBeInTheDocument());
    expect(screen.queryAllByTestId('kpi-delta')).toHaveLength(0);

    await user.click(screen.getByRole('button', { name: 'Position' }));
    const chart = await screen.findByTestId('trend-chart');
    expect(chart).toHaveAttribute('data-metric', 'position');
    expect(within(chart).getAllByTestId('trend-segment')).toHaveLength(2);

    await user.click(screen.getByRole('button', { name: 'Clicks' }));
    expect(within(screen.getByTestId('trend-chart')).getAllByTestId('trend-segment')).toHaveLength(1);
    api.assertPositiveCallBudget();
  });

  it('renders click changes, striking distance, queries, pages and free seeds sub-tabs', async () => {
    const api = mockApiRoutes(shellRoutes(gscRoutes()));
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath()]} />);

    const changes = await screen.findByRole('region', { name: 'Click changes' });
    await waitFor(() => expect(within(changes).getByText('acme legacy api')).toBeInTheDocument());
    expect(within(changes).getByText('+12')).toBeInTheDocument();
    expect(within(changes).getByText('-7')).toBeInTheDocument();

    expect(screen.getByRole('tab', { name: 'Queries' })).toHaveAttribute('aria-selected', 'true');
    const queries = await screen.findByRole('table', { name: 'Queries' });
    await waitFor(() => expect(within(queries).getAllByRole('row')).toHaveLength(3));
    const auditRow = within(queries).getByText('acme audit log').closest('tr');
    expect(auditRow).not.toBeNull();
    expect(within(auditRow as HTMLElement).getByTestId('prev-clicks')).toHaveTextContent(/^-$/);

    await user.click(screen.getByRole('tab', { name: 'Striking Distance' }));
    const striking = await screen.findByRole('table', { name: 'Striking Distance' });
    expect(within(striking).getByText('acme sso pricing')).toBeInTheDocument();

    await user.click(screen.getByRole('tab', { name: 'Pages' }));
    const pages = await screen.findByRole('table', { name: 'Pages' });
    await waitFor(() => expect(within(pages).getByText(PRICING_PAGE)).toBeInTheDocument());
    expect(lastParams(api, '/gsc/table')?.get('dimension')).toBe('page');

    await user.click(screen.getByRole('tab', { name: 'Free Seeds' }));
    const seeds = await screen.findByRole('table', { name: 'Free Seeds' });
    await waitFor(() => expect(within(seeds).getByText('acme audit log export')).toBeInTheDocument());
    expect(api.calls('GET', `${BASE}/gsc/seeds`)).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('exports formula-safe CSV and renders hostile query text inertly', async () => {
    const hostile = [
      '=HYPERLINK("x")',
      '  +SUM(A1)',
      '-1',
      '@cmd',
      '\tx',
      '<img src=x onerror=alert(1)>',
    ];
    const api = mockApiRoutes(
      shellRoutes(gscRoutes({ queryRows: hostile.map((key, index) => tableRow(key, 5 + index)) })),
    );
    const capturedBlobs: Blob[] = [];
    vi.spyOn(URL, 'createObjectURL').mockImplementation((blob: Blob | MediaSource) => {
      if (blob instanceof Blob) {
        capturedBlobs.push(blob);
      }
      return 'blob:csv-export';
    });
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath()]} />);

    const queries = await screen.findByRole('table', { name: 'Queries' });
    await waitFor(() =>
      expect(within(queries).getByText('<img src=x onerror=alert(1)>')).toBeInTheDocument(),
    );
    expect(document.querySelector('img')).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Export CSV' }));
    await waitFor(() => expect(capturedBlobs).toHaveLength(1));
    const records = parseCsv(await capturedBlobs[0]!.text());
    expect(records[0]?.[0]).toBe('Query');
    const firstCells = records.slice(1).map((record) => record[0] ?? '');
    expect(firstCells).toHaveLength(6);
    for (const cell of firstCells.slice(0, 5)) {
      expect(cell.startsWith("'")).toBe(true);
    }
    expect(firstCells[0]).toBe('\'=HYPERLINK("x")');
    expect(firstCells[1]).toBe("'  +SUM(A1)");
    expect(firstCells[5]).toBe('<img src=x onerror=alert(1)>');
    // Numeric cells are never prefixed.
    expect(records[1]?.[1]).toBe('5');
    api.assertPositiveCallBudget();
  });

  it('detail drawer shows trend, top 10 related rows and one-click Inspect URL', async () => {
    const related = Array.from({ length: 12 }, (_, index) => tableRow(`acme query ${index + 1}`, 20 - index));
    const detail: Detail = {
      connected: true,
      totals: { clicks: 44, impressions: 1760, ctr: 0.025, position: 4.2 },
      prev_totals: { clicks: 40, impressions: 1500, ctr: 0.0267, position: 4.8 },
      trend: overview().trend ?? [],
      prev_trend: [],
      related,
    };
    const api = mockApiRoutes(
      shellRoutes(
        gscRoutes({
          extra: [
            okRoute({ method: 'GET', path: `${BASE}/gsc/detail`, schema: GscDetailSchema, body: detail }),
            okRoute({
              method: 'POST',
              path: `${BASE}/gsc/inspect`,
              schema: GscInspectSchema,
              body: {
                site_url: SITE_URL,
                results: [{ url: PRICING_PAGE, result: inspection(), error: null }],
              },
            }),
          ],
        }),
      ),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath()]} />);

    await screen.findByRole('table', { name: 'Queries' });
    await user.click(screen.getByRole('tab', { name: 'Pages' }));
    const pages = await screen.findByRole('table', { name: 'Pages' });
    await user.click(await within(pages).findByRole('button', { name: PRICING_PAGE }));

    const drawer = await screen.findByRole('dialog', { name: /page details/i });
    await waitFor(() => expect(within(drawer).getByTestId('trend-chart')).toBeInTheDocument());
    expect(within(drawer).getAllByTestId('detail-related-row')).toHaveLength(10);
    const detailParams = lastParams(api, '/gsc/detail');
    expect(detailParams?.get('dimension')).toBe('page');
    expect(detailParams?.get('key')).toBe(PRICING_PAGE);
    expect(detailParams?.get('type')).toBe('web');

    await user.click(within(drawer).getByRole('button', { name: 'Inspect URL' }));
    await waitFor(() => expect(within(drawer).getByText('Submitted and indexed')).toBeInTheDocument());
    const inspect = api.requests().find((request) => request.url.endsWith('/gsc/inspect'));
    expect(inspect?.body).toEqual({ urls: [PRICING_PAGE] });
    expect(within(drawer).getByRole('link', { name: /open in search console/i })).toHaveAttribute(
      'href',
      'https://search.example.com/inspect?id=1',
    );
    api.assertPositiveCallBudget();
  });

  it('inspect tab caps at 10 URLs, flags canonical mismatch, and isolates per-URL errors', async () => {
    const urls = [
      'https://acme.example.com/a',
      'https://acme.example.com/b',
      'https://acme.example.com/c',
      'https://acme.example.com/d',
    ];
    const api = mockApiRoutes(
      shellRoutes([
        okRoute({
          method: 'POST',
          path: `${BASE}/gsc/inspect`,
          schema: GscInspectSchema,
          body: {
            site_url: SITE_URL,
            results: [
              {
                url: urls[0]!,
                result: inspection({
                  googleCanonical: 'https://acme.example.com/a',
                  userCanonical: 'https://acme.example.com/a-old',
                }),
                error: null,
              },
              {
                url: urls[1]!,
                result: null,
                error: {
                  code: 'site_inaccessible',
                  message: 'The URL is not part of this property.',
                  http_status: 403,
                },
              },
              {
                url: urls[2]!,
                result: null,
                error: { code: 'requires_reconnect', message: 'Reconnect Google.', http_status: 401 },
              },
              {
                url: urls[3]!,
                result: inspection({
                  coverageState: 'Crawled - currently not indexed',
                  inspectionResultLink: 'javascript:alert(1)',
                }),
                error: null,
              },
            ],
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath('?tab=inspect')]} />);

    const textarea = await screen.findByRole('textbox', { name: /urls to inspect/i });
    const submit = screen.getByRole('button', { name: 'Inspect URLs' });
    expect(submit).toBeDisabled();
    expect(screen.getByRole('textbox', { name: /language code/i })).toHaveAttribute(
      'placeholder',
      'en-US',
    );

    const eleven = Array.from({ length: 11 }, (_, index) => `https://acme.example.com/p${index}`);
    await user.click(textarea);
    await user.paste(eleven.join('\n'));
    expect(screen.getByTestId('inspect-url-count')).toHaveTextContent('11 / 10');
    expect(submit).toBeDisabled();

    await user.clear(textarea);
    await user.paste(urls.join('\n'));
    await user.type(screen.getByRole('textbox', { name: /language code/i }), 'en-US');
    expect(submit).toBeEnabled();
    await user.click(submit);

    const results = await screen.findByRole('table', { name: 'Inspection results' });
    const rows = within(results).getAllByTestId('inspect-row');
    expect(rows).toHaveLength(4);
    const request = api.requests().find((r) => r.url.endsWith('/gsc/inspect'));
    expect(request?.body).toEqual({ urls, language_code: 'en-US' });

    expect(within(rows[0]!).getByTestId('canonical-mismatch')).toBeInTheDocument();
    expect(within(rows[0]!).getByText('PASS')).toBeInTheDocument();
    expect(within(rows[0]!).getByRole('link', { name: /open in search console/i })).toHaveAttribute(
      'href',
      'https://search.example.com/inspect?id=1',
    );
    expect(within(rows[1]!).getByTestId('inspect-row-error')).toHaveTextContent('site_inaccessible');
    expect(within(rows[1]!).getByTestId('inspect-row-error')).toHaveTextContent('403');
    expect(within(rows[2]!).getByRole('link', { name: /reconnect in integrations/i })).toHaveAttribute(
      'href',
      `/projects/${acmeProject.id}/integrations`,
    );
    expect(within(rows[3]!).getByText('Crawled - currently not indexed')).toBeInTheDocument();
    expect(within(rows[3]!).queryByTestId('canonical-mismatch')).toBeNull();
    expect(within(rows[3]!).queryByRole('link')).toBeNull();
    expect(screen.queryByTestId('google-reconnect-banner')).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('opportunities tab shows window, time zone, fallback notice and Degraded badge', async () => {
    const body: Opportunities = {
      source: 'gsc',
      request: {
        start_date: '2026-11-02',
        end_date: '2026-11-29',
        gsc_time_zone: 'America/Los_Angeles',
        ga4_time_zone: null,
        site_url: SITE_URL,
        ga4_property_id: null,
        limit: 50,
        require_ga4: false,
      },
      row_count: 2,
      total_candidate_rows: 140,
      rows: [
        {
          url: PRICING_PAGE,
          normalized_page: '/pricing',
          join_status: 'gsc_only',
          score: 63.2,
          scored: true,
          score_components: { demand: 0.9, business_value: 0.5, reachability: 0.7 },
          impressions: 4200,
          clicks: 40,
          ctr: 0.0095,
          position: 9.4,
          sessions: null,
          engagement_rate: null,
          key_events: null,
          session_key_event_rate: null,
        },
        {
          url: 'https://acme.example.com/docs',
          normalized_page: '/docs',
          join_status: 'gsc_only',
          score: null,
          scored: false,
          score_components: null,
          impressions: 30,
          clicks: 0,
          ctr: 0,
          position: 41.2,
          sessions: null,
          engagement_rate: null,
          key_events: null,
          session_key_event_rate: null,
        },
      ],
      scoring: {
        formula: '50/30/20',
        business_value_metric: 'ctr_engagement_fallback',
        engagement_fallback: true,
        ga4_connected: false,
        score_data_limited: false,
        ceiling: 70,
      },
      coverage: {
        gsc_rows_considered: 140,
        ga4_rows_considered: 0,
        gsc_candidate_pages: 140,
        joined_pages: 0,
        gsc_only_pages: 140,
        unmatched_ga4_rows: 0,
        invalid_ga4_rows: 0,
      },
      truncated: { gsc: false, ga4: false, candidates: true },
      warnings: ['ga4_not_connected_fallback'],
      meta: { provider_version: 'local-baseline-1.0.0', latency_ms: 12, degraded: true },
      cached: false,
    };
    const api = mockApiRoutes(
      shellRoutes([
        okRoute({
          method: 'GET',
          path: `${BASE}/search-opportunities`,
          schema: SearchOpportunitiesSchema,
          body,
        }),
      ]),
    );

    render(<App initialEntries={[searchPerformancePath('?tab=opportunities')]} />);

    expect(await screen.findByText('2026-11-02 to 2026-11-29')).toBeInTheDocument();
    expect(screen.getByTestId('opportunities-gsc-time-zone')).toHaveTextContent('America/Los_Angeles');
    expect(screen.getByTestId('opportunities-ga4-time-zone')).toHaveTextContent('Not connected');
    expect(screen.getByTestId('opportunities-warning')).toHaveTextContent(
      'ga4_not_connected_fallback',
    );
    const degraded = screen.getByTestId('opportunities-degraded');
    expect(degraded).toHaveTextContent('Degraded (Local Fallback)');
    expect(degraded).toHaveTextContent('local-baseline-1.0.0');
    expect(screen.getByTestId('opportunities-truncated')).toBeInTheDocument();

    const leaderboard = screen.getByRole('table', { name: 'Opportunity leaderboard' });
    expect(within(leaderboard).getByRole('columnheader', { name: /score/i })).toHaveAttribute(
      'title',
      'Demand 50% / BusinessValue 30% / Reachability 20%',
    );
    const rows = within(leaderboard).getAllByTestId('opportunity-row');
    expect(rows).toHaveLength(2);
    expect(within(rows[0]!).getByTestId('opportunity-score')).toHaveTextContent('63.2');
    expect(within(rows[1]!).getByTestId('opportunity-score')).toHaveTextContent(/^—$/);
    expect(within(rows[0]!).getByText('gsc_only')).toBeInTheDocument();
    expect(within(rows[0]!).getByRole('button', { name: 'Inspect' })).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });

  it('opportunities tab shows a scorer unavailable state on SCORER_UNAVAILABLE', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        errorRoute({
          method: 'GET',
          path: `${BASE}/search-opportunities`,
          status: 503,
          error: {
            error: 'The opportunity scorer is unavailable.',
            code: 'SCORER_UNAVAILABLE',
          },
        }),
      ]),
    );

    render(<App initialEntries={[searchPerformancePath('?tab=opportunities')]} />);

    const state = await screen.findByTestId('opportunities-scorer-unavailable');
    expect(state).toHaveTextContent(/scorer unavailable/i);
    expect(screen.queryByTestId('google-reconnect-banner')).toBeNull();
    expect(screen.queryByRole('table', { name: 'Opportunity leaderboard' })).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('indexnow tab submits a textarea of URLs and summarizes per-host results and skipped URLs', async () => {
    const submitted = [
      'https://acme.example.com/a',
      'https://acme.example.com/b',
      'https://www.acme.example.com/c',
      'https://other.example.net/x',
    ];
    const api = mockApiRoutes(
      shellRoutes([
        okRoute({
          method: 'GET',
          path: `${BASE}/indexnow`,
          schema: IndexNowKeySchema,
          body: { domain: 'acme.example.com', key: '0123456789abcdef0123456789abcdef' },
        }),
        okRoute({
          method: 'POST',
          path: `${BASE}/indexnow/submit`,
          schema: IndexNowSubmitSchema,
          body: {
            key: '0123456789abcdef0123456789abcdef',
            key_created: false,
            hosts: [
              {
                host: 'acme.example.com',
                url_count: 2,
                key_file_status: 'found',
                status: 'submitted',
                engine: 'bing',
                http_status: 200,
                message: 'Accepted by bing.',
              },
              {
                host: 'www.acme.example.com',
                url_count: 1,
                key_file_status: 'missing',
                status: 'failed',
                message: 'Key file is missing on this host.',
              },
            ],
            skipped: [{ url: 'https://other.example.net/x', reason: 'off_domain' }],
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[searchPerformancePath('?tab=indexnow')]} />);

    const textarea = await screen.findByRole('textbox', { name: /urls to submit/i });
    const submit = screen.getByRole('button', { name: 'Submit to IndexNow' });
    expect(submit).toBeDisabled();
    await user.click(textarea);
    await user.paste(submitted.join('\n'));
    await user.click(submit);

    const summary = await screen.findByTestId('indexnow-submit-summary');
    expect(summary).toHaveTextContent('2 URLs submitted');
    expect(summary).toHaveTextContent('1 host failed');
    expect(summary).toHaveTextContent('1 URL skipped');
    const request = api.requests().find((r) => r.url.endsWith('/indexnow/submit'));
    expect(request?.body).toEqual({ urls: submitted });

    const hosts = screen.getByRole('list', { name: 'Per-host results' });
    const hostItems = within(hosts).getAllByRole('listitem');
    expect(hostItems).toHaveLength(2);
    expect(hostItems[0]).toHaveTextContent('acme.example.com');
    expect(hostItems[0]).toHaveTextContent('bing');
    expect(hostItems[0]).toHaveTextContent('200');
    expect(hostItems[1]).toHaveTextContent('Key file is missing on this host.');
    const skipped = screen.getByRole('list', { name: 'Skipped URLs' });
    expect(within(skipped).getByText('https://other.example.net/x')).toBeInTheDocument();
    expect(within(skipped).getByText('off_domain')).toBeInTheDocument();
    api.assertPositiveCallBudget();
  });
});
