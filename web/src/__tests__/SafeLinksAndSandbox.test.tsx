import '@testing-library/jest-dom/vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { ReportSandboxFrame } from '../components/ReportSandboxFrame';
import { SafeExternalLink } from '../components/SafeExternalLink';
import { isSafeHttpUrl } from '../features/ai-visibility/AnswerEvidenceDrawer';
import {
  GoogleStatusSchema,
  GscChangesSchema,
  GscOverviewSchema,
  GscSeedsSchema,
  GscTableSchema,
} from '../features/first-party/api';
import { RankTrackingTable } from '../features/rank-tracking/RankTrackingTable';
import {
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  SessionResponseSchema,
  type Project,
  type RankResultRow,
} from '../lib/api';
import { safeExternalHref, safeHttpUrl } from '../lib/url';
import { mockApiRoutes, okRoute } from '../test/api-fixtures';

// Spec 7.2 and 8.2: one URL sanitizer, an inert span for every rejected URL,
// and an opaque-origin report frame that can never run scripts.

const REJECTED: ReadonlyArray<string> = [
  'javascript:alert(1)',
  'JAVASCRIPT:alert(1)',
  'data:text/html,<script>alert(1)</script>',
  'vbscript:msgbox(1)',
  'file:' + '///etc/passwd',
  'https://user:pass@evil.example',
  'https://user@evil.example',
  'https://:pass@evil.example',
  '\u0001https://acme.io',
  '\u0000https://acme.io',
  'https://acme.io/\u007fx',
  'https://acme.io/\nx',
  '\thttps://acme.io',
  '',
  '   ',
  '//acme.io',
  '/relative',
  'blob:https://acme.io/x',
  'ftp://acme.io',
];

afterEach(() => {
  cleanup();
});

describe('safeExternalHref / safeHttpUrl', () => {
  it('is one implementation exported under every name', () => {
    expect(safeHttpUrl).toBe(safeExternalHref);
  });

  it('accepts http and https URLs and returns the normalized string', () => {
    expect(safeHttpUrl('https://acme.io/pricing')).toBe('https://acme.io/pricing');
    expect(safeHttpUrl('http://acme.io')).toBe('http://acme.io/');
    expect(safeHttpUrl('  https://acme.io/docs  ')).toBe('https://acme.io/docs');
  });

  it.each(REJECTED)('rejects %j', (value) => {
    expect(safeHttpUrl(value)).toBeNull();
  });

  it('rejects null and undefined', () => {
    expect(safeHttpUrl(null)).toBeNull();
    expect(safeHttpUrl(undefined)).toBeNull();
  });

  it('routes the AI visibility boolean check through the same sanitizer', () => {
    expect(isSafeHttpUrl('https://acme.io/guide')).toBe(true);
    expect(isSafeHttpUrl('https://user:pass@evil.example')).toBe(false);
    expect(isSafeHttpUrl('\u0001https://acme.io')).toBe(false);
  });
});

describe('SafeExternalLink', () => {
  it('renders a new-tab anchor for a valid URL', () => {
    render(<SafeExternalLink url="https://acme.io/pricing" label="Pricing" className="link-x" />);
    const link = screen.getByRole('link', { name: /Pricing/ });
    expect(link.tagName).toBe('A');
    expect(link).toHaveAttribute('href', 'https://acme.io/pricing');
    expect(link).toHaveAttribute('target', '_blank');
    expect(link).toHaveAttribute('rel', 'noopener noreferrer');
    expect(link).toHaveClass('link-x');
  });

  it.each(['javascript:alert(1)', 'https://user:pass@evil.example', '\u0001https://acme.io', ''])(
    'renders an inert span with no href for %j',
    (url) => {
      const { container } = render(<SafeExternalLink url={url} label="Unsafe" className="link-x" />);
      expect(container.querySelector('a')).toBeNull();
      expect(container.querySelector('[href]')).toBeNull();
      const span = screen.getByText('Unsafe');
      expect(span.tagName).toBe('SPAN');
      expect(span).toHaveClass('link-x');
    },
  );

  it('renders an inert span for a null URL', () => {
    const { container } = render(<SafeExternalLink url={null} label="Missing" />);
    expect(container.querySelector('a')).toBeNull();
    expect(screen.getByText('Missing').tagName).toBe('SPAN');
  });
});

describe('ReportSandboxFrame', () => {
  it('loads src in an opaque-origin sandbox without scripts or same-origin', () => {
    const { container } = render(<ReportSandboxFrame src="/r/11111111-1111-4111-8111-111111111111" title="Q3 report" />);
    const frame = container.querySelector('iframe');
    expect(frame).not.toBeNull();
    expect(frame).toHaveAttribute('src', '/r/11111111-1111-4111-8111-111111111111');
    expect(frame).toHaveAttribute('title', 'Q3 report');
    expect(frame!.getAttribute('sandbox')).toBe('allow-popups allow-popups-to-escape-sandbox');
    expect(frame!.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(frame!.hasAttribute('srcdoc')).toBe(false);

    const markup = container.innerHTML;
    expect(markup).not.toContain('allow-same-origin');
    expect(markup).not.toContain('allow-scripts');
  });

  it('keeps the skeleton until the frame fires load', () => {
    const { container } = render(<ReportSandboxFrame src="/r/report-1" title="Report" />);
    expect(screen.getByTestId('report-sandbox-skeleton')).toBeInTheDocument();
    fireEvent.load(container.querySelector('iframe')!);
    expect(screen.queryByTestId('report-sandbox-skeleton')).toBeNull();
  });

  it('shows the skeleton again when src changes', () => {
    const { container, rerender } = render(<ReportSandboxFrame src="/r/report-1" title="Report" />);
    fireEvent.load(container.querySelector('iframe')!);
    expect(screen.queryByTestId('report-sandbox-skeleton')).toBeNull();
    rerender(<ReportSandboxFrame src="/r/report-2" title="Report" />);
    expect(screen.getByTestId('report-sandbox-skeleton')).toBeInTheDocument();
  });
});

// Cleanup C2 characterization: the first-party and rank views build their
// vendor anchors by hand, but every href goes through safeExternalHref, so a
// rejected URL renders no anchor at all.

const HOSTILE_URL = 'javascript:alert(1)';
const SAFE_PAGE = 'https://acme.example.com/pricing';
const SAFE_SERP = 'https://www.google.com/search?q=acme+sso';

const linkProject: Project = {
  id: '33333333-3333-4333-8333-333333333333',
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

class InertEventSource {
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

function gscPageRoutes() {
  const base = `/api/v1/projects/${linkProject.id}`;
  const range = {
    preset: 'last_28_days',
    start_date: '2026-11-01',
    end_date: '2026-11-28',
    prev_start_date: null,
    prev_end_date: null,
  };
  const pageRow = (key: string, clicks: number) => ({
    key,
    clicks,
    impressions: clicks * 40,
    ctr: 0.025,
    position: 6.5,
    prev_clicks: null,
  });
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
      body: { projects: [linkProject] },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/jobs',
      schema: JobsListResponseSchema,
      body: { jobs: [], total: 0 },
    }),
    okRoute({
      method: 'GET',
      path: `${base}/google/status`,
      schema: GoogleStatusSchema,
      body: {
        oauth_configured: true,
        gsc: {
          connected: true,
          auth_status: 'active',
          site_url: 'sc-domain:acme.example.com',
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
      },
    }),
    okRoute({
      method: 'GET',
      path: `${base}/gsc/overview`,
      schema: GscOverviewSchema,
      body: {
        connected: true,
        range,
        brand_classified: false,
        totals: { clicks: 13, impressions: 520, ctr: 0.025, position: 6.5 },
        prev_totals: null,
        trend: [],
        prev_trend: [],
        striking_distance: [],
        countries: [],
      },
    }),
    okRoute({
      method: 'GET',
      path: `${base}/gsc/table`,
      schema: GscTableSchema,
      body: {
        connected: true,
        dimension: 'page',
        page: 1,
        page_size: 25,
        has_next_page: false,
        total_count: 2,
        rows: [pageRow(HOSTILE_URL, 9), pageRow(SAFE_PAGE, 4)],
      },
    }),
    okRoute({
      method: 'GET',
      path: `${base}/gsc/changes`,
      schema: GscChangesSchema,
      body: { connected: true, gained: [], lost: [] },
    }),
    okRoute({
      method: 'GET',
      path: `${base}/gsc/seeds`,
      schema: GscSeedsSchema,
      body: { site_url: 'sc-domain:acme.example.com', date_range: range, seeds: [] },
    }),
  ];
}

function rankRow(overrides: Partial<RankResultRow>): RankResultRow {
  return {
    keyword_id: 'kw-1',
    keyword: 'acme sso',
    match_case: false,
    device: 'desktop',
    position: 4,
    previous_position: 5,
    delta: 1,
    url: SAFE_PAGE,
    serp_features: [],
    checked_at: '2026-11-28T06:00:00Z',
    pinned_at: null,
    search_volume: null,
    keyword_difficulty: null,
    cpc: null,
    google_serp_url: SAFE_SERP,
    ...overrides,
  };
}

describe('vendor URL anchors', () => {
  afterEach(() => {
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
  });

  it('renders every vendor URL in first-party and rank views through safe validation', async () => {
    vi.stubGlobal('EventSource', InertEventSource);
    mockApiRoutes(gscPageRoutes());
    const gsc = render(
      <App initialEntries={[`/projects/${linkProject.id}/search-performance?sub=pages`]} />,
    );
    const pages = await screen.findByRole('table', { name: 'Pages' });
    await waitFor(() => expect(within(pages).getByText(HOSTILE_URL)).toBeInTheDocument());
    expect(
      within(pages).getByRole('link', { name: `Open ${SAFE_PAGE} in a new tab` }),
    ).toHaveAttribute('href', SAFE_PAGE);
    expect(
      within(pages).queryByRole('link', { name: `Open ${HOSTILE_URL} in a new tab` }),
    ).toBeNull();
    expect(gsc.container.querySelector('a[href^="javascript"]')).toBeNull();
    gsc.unmount();

    const noop = () => Promise.resolve(undefined);
    const rank = render(
      <RankTrackingTable
        rows={[
          rankRow({
            keyword_id: 'kw-hostile',
            keyword: 'hostile row',
            url: HOSTILE_URL,
            google_serp_url: HOSTILE_URL,
          }),
          rankRow({ keyword_id: 'kw-safe', keyword: 'safe row' }),
        ]}
        domain="acme.example.com"
        device="desktop"
        busy={false}
        addPending={false}
        addError={null}
        actionError={null}
        onAdd={() => Promise.resolve({ added: 0, added_ids: [] })}
        onPin={noop}
        onRemove={noop}
        onOpenHistory={() => undefined}
      />,
    );
    expect(screen.getByRole('link', { name: 'Verify safe row on Google' })).toHaveAttribute(
      'href',
      SAFE_SERP,
    );
    expect(screen.queryByRole('link', { name: 'Verify hostile row on Google' })).toBeNull();
    expect(screen.getByText(HOSTILE_URL).closest('a')).toBeNull();
    expect(rank.container.querySelector('a[href^="javascript"]')).toBeNull();
  });
});
