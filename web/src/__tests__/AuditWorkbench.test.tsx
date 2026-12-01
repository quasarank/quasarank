import '@testing-library/jest-dom/vitest';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useNavigate } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { AppShell } from '../components/AppShell';
import { AuditDetailPage } from '../features/audit/AuditDetailPage';
import { AUDIT_RULE_CATALOG, AUDIT_RULE_MAP } from '../features/audit/auditCatalog';
import { LighthouseView } from '../features/audit/LighthouseView';
import { StartAuditModal } from '../features/audit/StartAuditModal';
import type {
  AuditCapabilities,
  AuditIssue,
  AuditListItem,
  AuditPageDetail,
  AuditPageRow,
  AuditSummary,
  Project,
} from '../lib/api';

class MockEventSource {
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

  emitError(readyState = 0): void {
    this.readyState = readyState;
    this.onerror?.(new Event('error'));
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

const acmeProject: Project = {
  id: '22222222-2222-4222-8222-222222222222',
  name: 'Acme',
  brand_name: 'Acme Inc',
  domain: 'acme.com',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:05:00Z',
  updated_at: '2026-11-24T10:05:00Z',
};

const betaProject: Project = {
  id: '33333333-3333-4333-8333-333333333333',
  name: 'Beta',
  brand_name: 'Beta LLC',
  domain: 'beta.io',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:10:00Z',
  updated_at: '2026-11-24T10:10:00Z',
};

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
    'data.js_renderer': 'stub',
  },
};

const defaultCapabilities: AuditCapabilities = {
  canRenderJavaScript: false,
  canStoreCrawlerAccess: false,
  canRunLighthouse: false,
  lighthouseProvider: 'none',
  extAnalyzerMode: 'stub',
};

const AUDIT_ID_RUNNING = 'aaaa1111-1111-4111-8111-111111111111';
const AUDIT_ID_COMPLETED = 'bbbb2222-2222-4222-8222-222222222222';
const PAGE_ID_ABOUT = 'page-hash-about-00000000000000000001';
const PAGE_ID_MISSING = 'page-hash-missing-000000000000000002';

const runningAuditSummary: AuditSummary = {
  audit: {
    id: AUDIT_ID_RUNNING,
    projectId: acmeProject.id,
    jobId: 'cccc3333-3333-4333-8333-333333333333',
    startUrl: 'https://acme.com',
    status: 'running',
    config: {
      maxPages: 120,
      lighthouseStrategy: 'none',
      renderJavaScript: false,
      excludePaths: ['/private/*'],
    },
    pagesCrawled: 12,
    pagesTotal: 120,
    lighthouseTotal: 0,
    lighthouseCompleted: 0,
    lighthouseFailed: 0,
    currentPhase: 'discovery',
    errorCode: null,
    errorDetail: null,
    failedPhase: null,
    startedAt: '2026-11-25T10:00:00Z',
    completedAt: null,
  },
  pageCount: 12,
  issueCount: 0,
  issueGroups: [],
  fetchClassCounts: { ok: 12, blocked: 0, rate_limited: 0, error: 0 },
  averageResponseMs: 180,
  canonicalHost: 'acme.com',
  lighthouse: [],
};

const completedAuditSummary: AuditSummary = {
  audit: {
    id: AUDIT_ID_COMPLETED,
    projectId: acmeProject.id,
    jobId: 'dddd4444-4444-4444-8444-444444444444',
    startUrl: 'https://acme.com',
    status: 'completed',
    config: {
      maxPages: 50,
      lighthouseStrategy: 'auto',
      renderJavaScript: false,
      excludePaths: [],
    },
    pagesCrawled: 50,
    pagesTotal: 50,
    lighthouseTotal: 0,
    lighthouseCompleted: 0,
    lighthouseFailed: 0,
    currentPhase: 'completed',
    errorCode: null,
    errorDetail: null,
    failedPhase: null,
    startedAt: '2026-11-25T09:00:00Z',
    completedAt: '2026-11-25T09:03:00Z',
  },
  pageCount: 50,
  issueCount: 7,
  issueGroups: [
    { issueType: 'blocked-page', severity: 'critical', count: 2 },
    { issueType: 'missing-title', severity: 'critical', count: 1 },
    { issueType: 'javascript-rendering-suspected', severity: 'warning', count: 2 },
    { issueType: 'crawl-page-limit', severity: 'warning', count: 1 },
    { issueType: 'slow-response', severity: 'info', count: 1 },
  ],
  fetchClassCounts: { ok: 48, blocked: 2, rate_limited: 0, error: 0 },
  averageResponseMs: 342,
  canonicalHost: 'acme.com',
  lighthouse: [],
};

const sampleAuditListItem: AuditListItem = {
  id: AUDIT_ID_COMPLETED,
  projectId: acmeProject.id,
  jobId: 'dddd4444-4444-4444-8444-444444444444',
  startUrl: 'https://acme.com',
  status: 'completed',
  currentPhase: 'completed',
  pagesCrawled: 50,
  pagesTotal: 50,
  lighthouseTotal: 0,
  lighthouseCompleted: 0,
  lighthouseFailed: 0,
  issueCount: 7,
  criticalCount: 3,
  warningCount: 3,
  infoCount: 1,
  errorCode: null,
  startedAt: '2026-11-25T09:00:00Z',
  completedAt: '2026-11-25T09:03:00Z',
};

const samplePageRows: AuditPageRow[] = [
  {
    id: PAGE_ID_ABOUT,
    url: 'https://acme.com/about',
    statusCode: 200,
    redirectUrl: null,
    title: 'About Acme',
    metaDescription: 'Detailed about page for Acme technical SEO.',
    h1Count: 1,
    wordCount: 420,
    imagesTotal: 3,
    imagesMissingAlt: 0,
    fetchClass: 'ok',
    responseTimeMs: 215,
    isIndexable: true,
    crawlDepth: 1,
    inSitemap: true,
    internalLinkCount: 8,
    missingTitle: false,
  },
  {
    id: PAGE_ID_MISSING,
    url: 'https://acme.com/no-title',
    statusCode: 200,
    redirectUrl: null,
    title: null,
    metaDescription: null,
    h1Count: 0,
    wordCount: 85,
    imagesTotal: 2,
    imagesMissingAlt: 1,
    fetchClass: 'ok',
    responseTimeMs: 1650,
    isIndexable: true,
    crawlDepth: 2,
    inSitemap: false,
    internalLinkCount: 2,
    missingTitle: true,
  },
];

const samplePageDetail: AuditPageDetail = {
  page: {
    id: PAGE_ID_ABOUT,
    auditId: AUDIT_ID_COMPLETED,
    url: 'https://acme.com/about',
    statusCode: 200,
    redirectUrl: null,
    title: 'About Acme',
    metaDescription: 'Detailed about page for Acme technical SEO.',
    canonicalUrl: 'https://acme.com/about',
    robotsMeta: 'index, follow',
    ogTitle: 'About Acme OG',
    ogDescription: 'OG description for About Acme',
    ogImage: 'https://acme.com/images/og-about.png',
    h1Count: 1,
    h2Count: 3,
    h3Count: 2,
    h4Count: 1,
    h5Count: 0,
    h6Count: 0,
    wordCount: 420,
    imagesTotal: 3,
    imagesMissingAlt: 0,
    internalLinkCount: 8,
    externalLinkCount: 4,
    hasStructuredData: true,
    isIndexable: true,
    xRobotsTag: 'all',
    headerCanonicalUrl: 'https://acme.com/about',
    crawlDepth: 1,
    inSitemap: true,
    contentHash: 'abc123def456',
    fetchClass: 'ok',
    responseTimeMs: 215,
  },
  issues: [
    {
      id: 'iss-about-1',
      auditId: AUDIT_ID_COMPLETED,
      pageId: PAGE_ID_ABOUT,
      pageUrl: 'https://acme.com/about',
      issueType: 'slow-response',
      severity: 'info',
      detailsJson: { responseTimeMs: 1650 },
    },
  ],
  lighthouse: [],
  inlinks: ['https://acme.com/', 'https://acme.com/pricing'],
  outlinks: ['https://acme.com/docs', 'https://acme.com/contact'],
  linksSource: 'cache',
};

const sampleBlockedIssues: AuditIssue[] = [
  {
    id: 'iss-blk-1',
    auditId: AUDIT_ID_COMPLETED,
    pageId: 'page-blk-1',
    pageUrl: 'https://acme.com/admin',
    issueType: 'blocked-page',
    severity: 'critical',
    detailsJson: { statusCode: 403 },
  },
  {
    id: 'iss-blk-2',
    auditId: AUDIT_ID_COMPLETED,
    pageId: 'page-blk-2',
    pageUrl: 'https://acme.com/checkout',
    issueType: 'blocked-page',
    severity: 'critical',
    detailsJson: { statusCode: 403 },
  },
];

describe('Site Audit React 19 Workbench (Gate G7)', () => {
  beforeEach(() => {
    MockEventSource.instances = [];
    localStorage.clear();
    vi.stubGlobal('EventSource', MockEventSource);
  });

  afterEach(() => {
    cleanup();
    localStorage.clear();
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('keeps the audit rule catalog free of e-commerce platform copy and matches the Go rule texts', () => {
    for (const rule of AUDIT_RULE_CATALOG) {
      expect(`${rule.title} ${rule.explanation} ${rule.howToFix}`).not.toMatch(/shopify|storefront/i);
    }
    expect(AUDIT_RULE_MAP.get('blocked-page')?.howToFix).toBe(
      'If you own this site, allowlist the "Quasarank-Audit" user agent in your WAF or bot-protection settings, then re-run the audit.',
    );
    expect(AUDIT_RULE_MAP.get('rate-limited-page')?.howToFix).toBe(
      'Raise the rate limit for crawlers or allowlist the "Quasarank-Audit" user agent in your rate-limiting rules, then re-run the audit. Re-running with fewer pages also helps when limits are strict.',
    );
    expect(AUDIT_RULE_MAP.get('crawl-rate-limited')?.howToFix).toBe(
      'Re-run the audit after the site\'s rate limit resets, or allowlist the "Quasarank-Audit" crawler in your origin or WAF rate-limiting policy.',
    );
  });

  it('provides Sidebar Site Audit link, redirects /projects/:id/audit -> /projects/:id/audits, and switches project cleanly on audit routes', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject, betaProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url.endsWith('/audits/capabilities')) {
        return jsonResponse(defaultCapabilities);
      }
      if (url.includes(`/projects/${acmeProject.id}/audits`)) {
        return jsonResponse({ audits: [sampleAuditListItem], totalCount: 1 });
      }
      if (url.includes(`/projects/${betaProject.id}/audits`)) {
        return jsonResponse({ audits: [], totalCount: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/audit`]} />);

    // Convenience redirect lands on Site Audit list page with active sidebar link
    expect(await screen.findByRole('heading', { name: /site audit/i })).toBeInTheDocument();
    const sidebarLink = screen.getByRole('link', { name: /site audit/i });
    expect(sidebarLink).toHaveAttribute('href', `/projects/${acmeProject.id}/audits`);
    expect(await screen.findByText('https://acme.com')).toBeInTheDocument();

    // Switching active project via AppShell navigates to Beta's audits list
    const switcher = screen.getByTestId('project-switcher');
    await user.selectOptions(switcher, betaProject.id);
    expect(await screen.findByText(/no site audits yet/i)).toBeInTheDocument();
  });

  it('validates StartAuditModal excludePaths inline, disables unsupported capability switches, reserves crawler slot, and navigates on POST 202', async () => {
    let startPayload: unknown = null;
    let capabilities: AuditCapabilities = { ...defaultCapabilities };

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/capabilities`) {
        return jsonResponse(capabilities);
      }
      if (
        url.startsWith(`/api/v1/projects/${acmeProject.id}/audits`) &&
        (!init?.method || init.method === 'GET') &&
        !url.includes(AUDIT_ID_RUNNING)
      ) {
        return jsonResponse({ audits: [], totalCount: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits` && init?.method === 'POST') {
        startPayload = JSON.parse(String(init.body ?? '{}'));
        return jsonResponse(
          {
            auditId: AUDIT_ID_RUNNING,
            jobId: runningAuditSummary.audit.jobId,
            status: 'running',
            currentPhase: 'start_probe',
          },
          202,
        );
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`) {
        return jsonResponse(runningAuditSummary);
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/audits`]} />);

    await screen.findByRole('heading', { name: /site audit/i });
    await user.click(screen.getAllByRole('button', { name: /start audit/i })[0]!);

    const dialog = await screen.findByRole('dialog', { name: /start site audit/i });

    // Capability switches disabled with informational hints when capabilities report false
    const renderJsToggle = within(dialog).getByLabelText(/render javascript/i);
    const lighthouseToggle = within(dialog).getByLabelText(/include lighthouse/i);
    expect(renderJsToggle).toBeDisabled();
    expect(lighthouseToggle).toBeDisabled();
    expect(within(dialog).getByText(/data\.js_renderer/i)).toBeInTheDocument();
    expect(within(dialog).queryByText(/\bin Settings\b/i)).toBeNull();
    expect(within(dialog).getByText(/lighthouse unavailable/i)).toBeInTheDocument();
    expect(within(dialog).queryByTestId('crawler-credentials-slot')).not.toBeInTheDocument();

    // 1. Reject line not starting with / or *
    const excludeInput = within(dialog).getByLabelText(/exclude paths/i);
    fireEvent.change(excludeInput, { target: { value: 'admin/*' } });
    expect(await within(dialog).findByTestId('exclude-paths-error')).toHaveTextContent(
      /start with \/ or \*/i,
    );

    // 2. Reject whitespace inside pattern
    fireEvent.change(excludeInput, { target: { value: '/bad path/*' } });
    expect(within(dialog).getByTestId('exclude-paths-error')).toHaveTextContent(/whitespace/i);

    // 3. Reject > 20 patterns
    const twentyOne = Array.from({ length: 21 }, (_, idx) => `/path-${idx}`).join('\n');
    fireEvent.change(excludeInput, { target: { value: twentyOne } });
    expect(within(dialog).getByTestId('exclude-paths-error')).toHaveTextContent(/20/);

    // 4. Reject pattern > 200 characters
    fireEvent.change(excludeInput, { target: { value: `/${'a'.repeat(201)}` } });
    expect(within(dialog).getByTestId('exclude-paths-error')).toHaveTextContent(/200/);

    // Enter valid excludePaths and submit -> POST 202 navigates to detail route
    fireEvent.change(excludeInput, { target: { value: '/private/*\n*.pdf$' } });
    expect(within(dialog).queryByTestId('exclude-paths-error')).not.toBeInTheDocument();

    const maxPagesInput = within(dialog).getByLabelText(/max pages/i);
    fireEvent.change(maxPagesInput, { target: { value: '120' } });

    await user.click(within(dialog).getByRole('button', { name: /run audit/i }));

    await waitFor(() => {
      expect(startPayload).toEqual({
        startUrl: 'https://acme.com',
        maxPages: 120,
        lighthouseStrategy: 'none',
        renderJavaScript: false,
        excludePaths: ['/private/*', '*.pdf$'],
      });
    });

    // Navigated to /projects/:projectId/audits/:auditId showing running ProgressCard
    expect(await screen.findByTestId('audit-progress-card')).toBeInTheDocument();

    // Also verify reserved crawler-credentials-slot renders when canStoreCrawlerAccess is true
    cleanup();
    capabilities = { ...defaultCapabilities, canStoreCrawlerAccess: true };
    render(<App initialEntries={[`/projects/${acmeProject.id}/audits`]} />);
    await screen.findByRole('heading', { name: /site audit/i });
    await user.click(screen.getAllByRole('button', { name: /start audit/i })[0]!);
    const secondDialog = await screen.findByRole('dialog', { name: /start site audit/i });
    expect(await within(secondDialog).findByTestId('crawler-credentials-slot')).toBeInTheDocument();
  });

  it('streams live audit.progress SSE updates over the single shared EventSource, shows 429 cooldown & recentPages, and cancels running audit', async () => {
    let cancelCalled = false;
    let currentSummary: AuditSummary = structuredClone(runningAuditSummary);

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`) {
        return jsonResponse(currentSummary);
      }
      if (
        url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}/cancel` &&
        init?.method === 'POST'
      ) {
        cancelCalled = true;
        currentSummary = {
          ...currentSummary,
          audit: {
            ...currentSummary.audit,
            status: 'cancelled',
            currentPhase: 'cancelled',
            completedAt: '2026-11-25T10:16:00Z',
          },
        };
        return jsonResponse({ auditId: AUDIT_ID_RUNNING, status: 'cancelled' });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`]} />);

    expect(await screen.findByTestId('audit-progress-card')).toBeInTheDocument();

    // Must reuse the single shared EventSource('/api/v1/events') in AppShell
    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });
    expect(MockEventSource.instances[0]?.url).toBe('/api/v1/events');
    // Before SSE opens, fallback polling notice is shown
    expect(screen.getByText(/polling every 3s/i)).toBeInTheDocument();

    const futureCooldown = new Date(Date.now() + 45_000).toISOString();
    act(() => {
      MockEventSource.instances[0]?.emitOpen();
      MockEventSource.instances[0]?.emitNamedEvent('audit.progress', {
        auditId: AUDIT_ID_RUNNING,
        projectId: acmeProject.id,
        jobId: runningAuditSummary.audit.jobId,
        status: 'running',
        currentPhase: 'crawling',
        pagesCrawled: 45,
        pagesTotal: 120,
        lighthouseCompleted: 0,
        lighthouseFailed: 0,
        lighthouseTotal: 0,
        recentPages: [
          {
            url: 'https://acme.com/pricing',
            statusCode: 200,
            title: 'Acme Pricing',
            fetchClass: 'ok',
            crawledAt: '2026-11-25T10:15:00Z',
          },
        ],
        cooldownUntil: futureCooldown,
        errorCode: null,
        timestamp: '2026-11-25T10:15:00Z',
      });
    });

    await waitFor(() => {
      expect(screen.getByTestId('audit-phase-badge')).toHaveTextContent(/crawling/i);
    });
    expect(screen.getByText(/streaming live updates over sse/i)).toBeInTheDocument();
    expect(screen.getByText(/45 \/ 120/)).toBeInTheDocument();
    expect(screen.getByTestId('audit-cooldown-banner')).toHaveTextContent(/429|rate limit|cooldown/i);
    expect(screen.getByTestId('recent-pages-list')).toHaveTextContent('https://acme.com/pricing');
    expect(screen.getByTestId('recent-pages-list')).toHaveTextContent('Acme Pricing');

    await user.click(screen.getByRole('button', { name: /cancel audit/i }));
    await waitFor(() => {
      expect(cancelCalled).toBe(true);
    });
    expect(await screen.findByText('Audit cancelled')).toBeInTheDocument();
  });

  it('renders completed AuditDetailPage KPIs, diagnostic banners, IssuesView accordion + CSV export, PagesTable sort/filter + PageInspectorDrawer (29 fields + cached links), and Performance zero-state', async () => {
    const requestedPagesUrls: string[] = [];
    const requestedIssuesUrls: string[] = [];
    let csvBlobContent = '';

    const createObjectURLSpy = vi.fn((blob: Blob) => {
      void blob.text().then((txt) => {
        csvBlobContent = txt;
      });
      return 'blob:audit-csv-mock';
    });
    const revokeObjectURLSpy = vi.fn();
    vi.stubGlobal('URL', Object.assign(URL, {
      createObjectURL: createObjectURLSpy,
      revokeObjectURL: revokeObjectURLSpy,
    }));
    const anchorClickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`) {
        // A server from before the platform heuristic removal may still send sitePlatform; the
        // workbench must ignore it. rate_limited > 0 also renders the 429 banner.
        return jsonResponse({
          ...completedAuditSummary,
          audit: {
            ...completedAuditSummary.audit,
            config: { ...completedAuditSummary.audit.config, sitePlatform: 'shopify' },
          },
          fetchClassCounts: { ...completedAuditSummary.fetchClassCounts, rate_limited: 1 },
        });
      }
      if (url.startsWith(`/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/issues`)) {
        requestedIssuesUrls.push(url);
        if (url.includes('issueType=blocked-page')) {
          return jsonResponse({ rows: sampleBlockedIssues, totalCount: sampleBlockedIssues.length });
        }
        return jsonResponse({ rows: sampleBlockedIssues, totalCount: sampleBlockedIssues.length });
      }
      if (
        url ===
        `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/pages/${PAGE_ID_ABOUT}`
      ) {
        return jsonResponse(samplePageDetail);
      }
      if (url.startsWith(`/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/pages`)) {
        requestedPagesUrls.push(url);
        const parsed = new URL(url, 'http://localhost');
        let rows = [...samplePageRows];
        if (parsed.searchParams.get('missingAlt') === 'yes') {
          rows = rows.filter((r) => r.imagesMissingAlt > 0);
        }
        if (parsed.searchParams.get('sort') === 'wordCount') {
          const dir = parsed.searchParams.get('order') === 'desc' ? -1 : 1;
          rows.sort((a, b) => (a.wordCount - b.wordCount) * dir);
        }
        return jsonResponse({ rows, totalCount: rows.length });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(
      <App initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`]} />,
    );

    // KPI summary bar
    const kpiBar = await screen.findByTestId('audit-kpi-bar');
    expect(kpiBar).toHaveTextContent('50');
    expect(kpiBar).toHaveTextContent('342 ms');
    expect(kpiBar).toHaveTextContent('acme.com');

    // Diagnostic banners for blocked-page, javascript-rendering-suspected, crawl-page-limit
    expect(screen.getByTestId('diagnostic-banner-blocked')).toBeInTheDocument();
    expect(screen.getByTestId('diagnostic-banner-js-rendering')).toBeInTheDocument();
    expect(screen.getByTestId('diagnostic-banner-partial-crawl')).toBeInTheDocument();
    expect(screen.getByTestId('diagnostic-banner-blocked')).toHaveTextContent(
      'Allowlist the Quasarank-Audit user agent in your WAF or bot-protection rules, then re-run the audit.',
    );
    expect(screen.getByTestId('diagnostic-banner-rate-limit')).toHaveTextContent(
      'Allowlist Quasarank-Audit in your origin rate-limiting policy.',
    );
    for (const bannerId of [
      'diagnostic-banner-blocked',
      'diagnostic-banner-js-rendering',
      'diagnostic-banner-rate-limit',
      'diagnostic-banner-partial-crawl',
    ]) {
      expect(screen.getByTestId(bannerId).textContent ?? '').not.toMatch(/shopify|storefront/i);
    }
    expect(document.body.textContent ?? '').not.toMatch(/shopify|storefront/i);

    // ?tab=issues: severity-grouped accordion + lazy affected URLs + Quasarank-Audit copy + CSV export
    const blockedGroup = screen.getByTestId('issue-group-blocked-page');
    expect(blockedGroup).toHaveTextContent('Crawler was blocked');
    expect(requestedIssuesUrls).toHaveLength(0); // Lazy-loaded only on expand

    await user.click(within(blockedGroup).getByRole('button', { name: /crawler was blocked/i }));

    expect(await within(blockedGroup).findByText('https://acme.com/admin')).toBeInTheDocument();
    expect(within(blockedGroup).getByText(/Quasarank-Audit/)).toBeInTheDocument();
    expect(within(blockedGroup).getAllByText('HTTP 403')).toHaveLength(2);

    await user.click(screen.getByRole('button', { name: /export csv/i }));
    await waitFor(() => {
      expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
      expect(anchorClickSpy).toHaveBeenCalledTimes(1);
    });
    await waitFor(() => {
      expect(csvBlobContent).toContain('blocked-page');
      expect(csvBlobContent).toContain('https://acme.com/admin');
    });
    anchorClickSpy.mockRestore();

    // ?tab=pages: @tanstack/react-table filter, sort, and row click opening PageInspectorDrawer
    await user.click(screen.getByRole('tab', { name: /pages/i }));
    expect(await screen.findByText('https://acme.com/about')).toBeInTheDocument();
    expect(screen.getByText('https://acme.com/no-title')).toBeInTheDocument();

    // Server sort by Words
    await user.click(screen.getByRole('button', { name: /words/i }));
    await waitFor(() => {
      expect(requestedPagesUrls.some((u) => u.includes('sort=wordCount'))).toBe(true);
    });

    // Filter by Missing Alt = yes
    const missingAltSelect = screen.getByLabelText(/missing alt/i);
    await user.selectOptions(missingAltSelect, 'yes');
    await waitFor(() => {
      expect(requestedPagesUrls.some((u) => u.includes('missingAlt=yes'))).toBe(true);
    });
    await waitFor(() => {
      expect(screen.queryByText('https://acme.com/about')).not.toBeInTheDocument();
    });

    // Reset filter and click /about row -> opens PageInspectorDrawer with all 29 fields + cached links
    await user.selectOptions(missingAltSelect, 'all');
    const aboutRowText = await screen.findByText('https://acme.com/about');
    await user.click(aboutRowText);

    const drawer = await screen.findByRole('dialog', { name: /page inspector/i });
    expect(await within(drawer).findByText('About Acme OG')).toBeInTheDocument();
    expect(within(drawer).getByText('OG description for About Acme')).toBeInTheDocument();
    expect(within(drawer).getByText('https://acme.com/images/og-about.png')).toBeInTheDocument();
    expect(within(drawer).getByText('index, follow')).toBeInTheDocument();
    expect(within(drawer).getByText('abc123def456')).toBeInTheDocument();
    expect(within(drawer).getByText('https://acme.com/pricing')).toBeInTheDocument();
    expect(within(drawer).getByText('https://acme.com/docs')).toBeInTheDocument();
    expect(within(drawer).getByText('Source: Cached')).toBeInTheDocument();
    expect(within(drawer).getByText(/slow server response/i)).toBeInTheDocument();

    await user.click(within(drawer).getByRole('button', { name: /close/i }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /page inspector/i })).not.toBeInTheDocument();
    });

    // ?tab=performance: zero-state guidance
    await user.click(screen.getByRole('tab', { name: /performance/i }));
    expect(
      await screen.findByText('No Lighthouse sample recorded for this audit'),
    ).toBeInTheDocument();
  });

  it('deletes an audit from AuditListPage via confirmation dialog', async () => {
    let audits: AuditListItem[] = [sampleAuditListItem];
    let deletedCalled = false;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/capabilities`) {
        return jsonResponse(defaultCapabilities);
      }
      if (
        url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}` &&
        init?.method === 'DELETE'
      ) {
        deletedCalled = true;
        audits = [];
        return jsonResponse({ deleted: true });
      }
      if (url.startsWith(`/api/v1/projects/${acmeProject.id}/audits`)) {
        return jsonResponse({ audits, totalCount: audits.length });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/audits`]} />);

    expect(await screen.findByText('https://acme.com')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /delete/i }));
    const confirmDialog = await screen.findByRole('dialog', { name: /delete site audit/i });
    await user.click(within(confirmDialog).getByRole('button', { name: /delete audit/i }));

    await waitFor(() => {
      expect(deletedCalled).toBe(true);
    });
    expect(await screen.findByText(/no site audits yet/i)).toBeInTheDocument();
  });

  it('opens PageInspectorDrawer directly via /projects/:id/audits/:auditId/pages/:pageId with all 29 metadata fields', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`) {
        return jsonResponse(completedAuditSummary);
      }
      if (
        url ===
        `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/pages/${PAGE_ID_ABOUT}`
      ) {
        return jsonResponse(samplePageDetail);
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(
      <App
        initialEntries={[
          `/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/pages/${PAGE_ID_ABOUT}?tab=pages`,
        ]}
      />,
    );

    const drawer = await screen.findByRole('dialog', { name: /page inspector/i });
    const expectedFieldLabels = [
      'Status Code',
      'Fetch Class',
      'Response Time',
      'Redirect URL',
      'Crawl Depth',
      'In Sitemap',
      'Content Hash',
      'Title',
      'Meta Description',
      'Canonical URL',
      'Header Canonical URL',
      'Robots Meta',
      'X-Robots-Tag',
      'Indexable',
      'Structured Data',
      'OG Title',
      'OG Description',
      'OG Image',
      'H1 Count',
      'H2 Count',
      'H3 Count',
      'H4 Count',
      'H5 Count',
      'H6 Count',
      'Word Count',
      'Images Total',
      'Images Missing Alt',
      'Internal Link Count',
      'External Link Count',
    ];
    expect(expectedFieldLabels).toHaveLength(29);
    for (const label of expectedFieldLabels) {
      expect(await within(drawer).findByText(label)).toBeInTheDocument();
    }
  });

  it('exports all issue rows across multiple pages when totalCount exceeds 2,000', async () => {
    const requestedIssuePages: string[] = [];
    let csvBlobContent = '';

    const createObjectURLSpy = vi.fn((blob: Blob) => {
      void blob.text().then((txt) => {
        csvBlobContent = txt;
      });
      return 'blob:audit-csv-paginated';
    });
    const revokeObjectURLSpy = vi.fn();
    vi.stubGlobal(
      'URL',
      Object.assign(URL, {
        createObjectURL: createObjectURLSpy,
        revokeObjectURL: revokeObjectURLSpy,
      }),
    );
    const anchorClickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});

    const page1Rows: AuditIssue[] = Array.from({ length: 2000 }, (_, idx) => ({
      id: `iss-p1-${idx + 1}`,
      auditId: AUDIT_ID_COMPLETED,
      pageId: `page-p1-${idx + 1}`,
      pageUrl: `https://acme.com/p1-url-${idx + 1}`,
      issueType: 'slow-response',
      severity: 'info',
      detailsJson: { responseTimeMs: 1600 },
    }));
    const page2Rows: AuditIssue[] = [
      {
        id: 'iss-p2-2001',
        auditId: AUDIT_ID_COMPLETED,
        pageId: 'page-p2-2001',
        pageUrl: 'https://acme.com/p2-url-2001',
        issueType: 'slow-response',
        severity: 'info',
        detailsJson: { responseTimeMs: 1700 },
      },
      {
        id: 'iss-p2-2002',
        auditId: AUDIT_ID_COMPLETED,
        pageId: 'page-p2-2002',
        pageUrl: 'https://acme.com/p2-url-2002',
        issueType: 'slow-response',
        severity: 'info',
        detailsJson: { responseTimeMs: 1800 },
      },
    ];

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`) {
        return jsonResponse(completedAuditSummary);
      }
      if (url.startsWith(`/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/issues`)) {
        requestedIssuePages.push(url);
        const parsed = new URL(url, 'http://localhost');
        const page = Number(parsed.searchParams.get('page') ?? '1');
        if (page === 1) {
          return jsonResponse({ rows: page1Rows, totalCount: 2002 });
        }
        if (page === 2) {
          return jsonResponse({ rows: page2Rows, totalCount: 2002 });
        }
        return jsonResponse({ rows: [], totalCount: 2002 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(
      <App initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`]} />,
    );

    await screen.findByTestId('audit-kpi-bar');
    await user.click(screen.getByRole('button', { name: /export csv/i }));

    await waitFor(() => {
      expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
      expect(anchorClickSpy).toHaveBeenCalledTimes(1);
    });
    expect(requestedIssuePages.some((u) => u.includes('page=1'))).toBe(true);
    expect(requestedIssuePages.some((u) => u.includes('page=2'))).toBe(true);
    await waitFor(() => {
      expect(csvBlobContent).toContain('https://acme.com/p1-url-1');
      expect(csvBlobContent).toContain('https://acme.com/p2-url-2001');
      expect(csvBlobContent).toContain('https://acme.com/p2-url-2002');
    });
    anchorClickSpy.mockRestore();
  });

  it('gates PageInspectorDrawer query on authentication when deep-linking while session is 401 locked, and loads after unlock', async () => {
    let authenticated = false;
    let pageDetailCalls = 0;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        if (!authenticated) {
          return jsonResponse({ error: 'Session authentication required', code: 'UNAUTHORIZED' }, 401);
        }
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/auth/exchange' && init?.method === 'POST') {
        authenticated = true;
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        if (!authenticated) {
          return jsonResponse({ error: 'Session authentication required', code: 'UNAUTHORIZED' }, 401);
        }
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        if (!authenticated) {
          return jsonResponse({ error: 'Session authentication required', code: 'UNAUTHORIZED' }, 401);
        }
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`) {
        if (!authenticated) {
          return jsonResponse({ error: 'Session authentication required', code: 'UNAUTHORIZED' }, 401);
        }
        return jsonResponse(completedAuditSummary);
      }
      if (
        url ===
        `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/pages/${PAGE_ID_ABOUT}`
      ) {
        pageDetailCalls += 1;
        if (!authenticated) {
          return jsonResponse({ error: 'Session authentication required', code: 'UNAUTHORIZED' }, 401);
        }
        return jsonResponse(samplePageDetail);
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(
      <App
        initialEntries={[
          `/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}/pages/${PAGE_ID_ABOUT}?tab=pages`,
        ]}
      />,
    );

    const unlockDialog = await screen.findByRole('dialog', { name: /unlock local session/i });
    expect(unlockDialog).toBeInTheDocument();
    await new Promise((resolve) => setTimeout(resolve, 30));

    // Must NOT fire unauthenticated GET .../pages/:pageId or show raw 401 alert
    expect(pageDetailCalls).toBe(0);
    expect(screen.queryByText(/session authentication required/i)).not.toBeInTheDocument();

    // Unlock session -> PageInspectorDrawer now fetches and renders metadata
    await user.type(within(unlockDialog).getByLabelText(/bootstrap token/i), 'valid-token');
    await user.click(within(unlockDialog).getByRole('button', { name: /^unlock$/i }));

    const drawer = await screen.findByRole('dialog', { name: /page inspector/i });
    expect(await within(drawer).findByText('About Acme OG')).toBeInTheDocument();
    expect(pageDetailCalls).toBe(1);
  });

  it('clears 429 cooldown banner immediately when SSE audit.progress emits cooldownUntil: null over future REST throttleState.pausedUntil, and hides banner when countdown expires', async () => {
    const futurePausedUntilMs = Date.now() + 60_000;
    const throttledSummary: AuditSummary = {
      ...runningAuditSummary,
      audit: {
        ...runningAuditSummary.audit,
        currentPhase: 'crawling',
        throttleState: {
          intervalMs: 2000,
          nextRequestAt: futurePausedUntilMs,
          pausedUntil: futurePausedUntilMs,
          givenUpRun: 1,
          served: 12,
          cooldownMs: 60000,
        },
      },
    };

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`) {
        return jsonResponse(throttledSummary);
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`]} />);

    // Initial REST throttleState.pausedUntil shows the 429 cooldown banner
    expect(await screen.findByTestId('audit-cooldown-banner')).toBeInTheDocument();

    // Emitting SSE audit.progress with cooldownUntil: null must clear the banner immediately
    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });
    act(() => {
      MockEventSource.instances[0]?.emitOpen();
      MockEventSource.instances[0]?.emitNamedEvent('audit.progress', {
        auditId: AUDIT_ID_RUNNING,
        projectId: acmeProject.id,
        jobId: runningAuditSummary.audit.jobId,
        status: 'running',
        currentPhase: 'crawling',
        pagesCrawled: 20,
        pagesTotal: 120,
        lighthouseCompleted: 0,
        lighthouseFailed: 0,
        lighthouseTotal: 0,
        recentPages: [],
        cooldownUntil: null,
        errorCode: null,
        timestamp: new Date().toISOString(),
      });
    });

    await waitFor(() => {
      expect(screen.queryByTestId('audit-cooldown-banner')).not.toBeInTheDocument();
    });

    // Emitting a short future SSE cooldownUntil shows the banner and automatically hides it once expired
    const shortCooldownIso = new Date(Date.now() + 1200).toISOString();
    act(() => {
      MockEventSource.instances[0]?.emitNamedEvent('audit.progress', {
        auditId: AUDIT_ID_RUNNING,
        projectId: acmeProject.id,
        jobId: runningAuditSummary.audit.jobId,
        status: 'running',
        currentPhase: 'crawling',
        pagesCrawled: 21,
        pagesTotal: 120,
        lighthouseCompleted: 0,
        lighthouseFailed: 0,
        lighthouseTotal: 0,
        recentPages: [],
        cooldownUntil: shortCooldownIso,
        errorCode: null,
        timestamp: new Date().toISOString(),
      });
    });

    expect(await screen.findByTestId('audit-cooldown-banner')).toBeInTheDocument();
    await waitFor(
      () => {
        expect(screen.queryByTestId('audit-cooldown-banner')).not.toBeInTheDocument();
      },
      { timeout: 3500 },
    );
  });

  it('ignores late running SSE audit.progress frames once an audit is cancelled in detail and list caches', async () => {
    const cancelledSummary: AuditSummary = {
      ...runningAuditSummary,
      audit: {
        ...runningAuditSummary.audit,
        status: 'cancelled',
        currentPhase: 'cancelled',
        completedAt: '2026-11-25T10:16:00Z',
      },
    };
    const cancelledListItem: AuditListItem = {
      ...sampleAuditListItem,
      id: AUDIT_ID_RUNNING,
      status: 'cancelled',
      currentPhase: 'cancelled',
      pagesCrawled: 12,
      pagesTotal: 120,
      completedAt: '2026-11-25T10:16:00Z',
    };

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url.endsWith('/audits/capabilities')) {
        return jsonResponse(defaultCapabilities);
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`) {
        return jsonResponse(cancelledSummary);
      }
      if (url.startsWith(`/api/v1/projects/${acmeProject.id}/audits`)) {
        return jsonResponse({ audits: [cancelledListItem], totalCount: 1 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/audits`]} />);

    // First load list so ['audits', projectId] is cached with the cancelled item
    expect(await screen.findByText('cancelled')).toBeInTheDocument();
    // Navigate into the cancelled audit detail page so ['audit', projectId, auditId] is also cached
    await user.click(screen.getByRole('link', { name: /^view$/i }));
    expect(await screen.findByText('Audit cancelled')).toBeInTheDocument();

    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });

    // Emit a late/out-of-order 0/0 running SSE frame (as could arrive from an in-flight batch)
    act(() => {
      MockEventSource.instances[0]?.emitOpen();
      MockEventSource.instances[0]?.emitNamedEvent('audit.progress', {
        auditId: AUDIT_ID_RUNNING,
        projectId: acmeProject.id,
        jobId: runningAuditSummary.audit.jobId,
        status: 'running',
        currentPhase: 'crawling',
        pagesCrawled: 0,
        pagesTotal: 0,
        lighthouseCompleted: 0,
        lighthouseFailed: 0,
        lighthouseTotal: 0,
        recentPages: [],
        cooldownUntil: null,
        errorCode: null,
        timestamp: '2026-11-25T10:16:01Z',
      });
    });

    // Detail view must remain cancelled and never revert to running progress card
    expect(screen.getByText('Audit cancelled')).toBeInTheDocument();
    expect(screen.queryByTestId('audit-progress-card')).not.toBeInTheDocument();

    // Returning to list must still show cancelled (not reverted to running in list cache)
    await user.click(screen.getByRole('link', { name: /back to site audits/i }));
    expect(await screen.findByText('cancelled')).toBeInTheDocument();
    expect(screen.queryByText('running')).not.toBeInTheDocument();
  });

  it('preserves user-edited StartAuditModal fields when defaultStartUrl or capabilities update while open', async () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const onOpenChange = vi.fn();
    const onStarted = vi.fn();

    const { rerender } = render(
      <QueryClientProvider client={queryClient}>
        <StartAuditModal
          open={true}
          onOpenChange={onOpenChange}
          projectId={acmeProject.id}
          defaultStartUrl=""
          capabilities={defaultCapabilities}
          onStarted={onStarted}
        />
      </QueryClientProvider>,
    );

    const dialog = await screen.findByRole('dialog', { name: /start site audit/i });
    const urlInput = within(dialog).getByLabelText(/start url/i);
    const maxPagesInput = within(dialog).getByLabelText(/max pages/i);
    const excludeInput = within(dialog).getByLabelText(/exclude paths/i);

    // Edit Exclude Paths while defaultStartUrl has not yet arrived; when defaultStartUrl arrives,
    // empty/untouched startUrl populates without wiping Exclude Paths.
    fireEvent.change(excludeInput, { target: { value: '/drafts/*' } });
    rerender(
      <QueryClientProvider client={queryClient}>
        <StartAuditModal
          open={true}
          onOpenChange={onOpenChange}
          projectId={acmeProject.id}
          defaultStartUrl="https://acme.com"
          capabilities={defaultCapabilities}
          onStarted={onStarted}
        />
      </QueryClientProvider>,
    );
    expect(urlInput).toHaveValue('https://acme.com');
    expect(excludeInput).toHaveValue('/drafts/*');

    // Now user customizes Start URL, Max Pages, and Exclude Paths.
    fireEvent.change(urlInput, { target: { value: 'https://custom.acme.com/shop' } });
    fireEvent.change(maxPagesInput, { target: { value: '250' } });
    fireEvent.change(excludeInput, { target: { value: '/admin/*\n*.pdf$' } });

    // Background refetch updates both defaultStartUrl and canRunLighthouse while modal stays open.
    rerender(
      <QueryClientProvider client={queryClient}>
        <StartAuditModal
          open={true}
          onOpenChange={onOpenChange}
          projectId={acmeProject.id}
          defaultStartUrl="https://refreshed.acme.com"
          capabilities={{ ...defaultCapabilities, canRunLighthouse: true, lighthouseProvider: 'psi' }}
          onStarted={onStarted}
        />
      </QueryClientProvider>,
    );

    expect(urlInput).toHaveValue('https://custom.acme.com/shop');
    expect(maxPagesInput).toHaveValue(250);
    expect(excludeInput).toHaveValue('/admin/*\n*.pdf$');
  });

  it('restores REST-polled 429 cooldown banner after SSE connects with cooldownUntil: null and later disconnects mid-crawl', async () => {
    let returnThrottledFromRest = false;

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`) {
        if (returnThrottledFromRest) {
          const pausedUntil = Date.now() + 60_000;
          return jsonResponse({
            ...runningAuditSummary,
            audit: {
              ...runningAuditSummary.audit,
              currentPhase: 'crawling',
              pagesCrawled: 30,
              throttleState: {
                intervalMs: 2000,
                nextRequestAt: pausedUntil,
                pausedUntil,
                refusals: null,
                givenUpRun: 1,
                served: 30,
                cooldownMs: 60000,
              },
            },
          });
        }
        return jsonResponse(runningAuditSummary);
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_RUNNING}`]} />);

    expect(await screen.findByTestId('audit-progress-card')).toBeInTheDocument();
    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });

    // SSE connects and emits cooldownUntil: null (establishing authoritative SSE null state).
    act(() => {
      MockEventSource.instances[0]?.emitOpen();
      MockEventSource.instances[0]?.emitNamedEvent('audit.progress', {
        auditId: AUDIT_ID_RUNNING,
        projectId: acmeProject.id,
        jobId: runningAuditSummary.audit.jobId,
        status: 'running',
        currentPhase: 'crawling',
        pagesCrawled: 20,
        pagesTotal: 120,
        lighthouseCompleted: 0,
        lighthouseFailed: 0,
        lighthouseTotal: 0,
        recentPages: [],
        cooldownUntil: null,
        errorCode: null,
        timestamp: new Date().toISOString(),
      });
    });

    expect(screen.queryByTestId('audit-cooldown-banner')).not.toBeInTheDocument();

    // Mid-crawl SSE disconnects and backend enters 429 cooldown observable only via REST polling.
    returnThrottledFromRest = true;
    act(() => {
      MockEventSource.instances[0]?.emitError(0);
    });

    expect(
      await screen.findByTestId('audit-cooldown-banner', {}, { timeout: 6000 }),
    ).toBeInTheDocument();
  }, 10_000);

  it('resets PagesTable and IssuesView across direct audit-to-audit navigation and avoids mount debounce bounce or split reset fetches', async () => {
    const AUDIT_ID_B = 'eeee5555-5555-4555-8555-555555555555';
    const requestedPagesUrls: string[] = [];

    const summaryB: AuditSummary = {
      ...completedAuditSummary,
      audit: {
        ...completedAuditSummary.audit,
        id: AUDIT_ID_B,
        startUrl: 'https://acme.com/v2',
      },
    };

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}`) {
        return jsonResponse(completedAuditSummary);
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_B}`) {
        return jsonResponse(summaryB);
      }
      if (url.includes('/pages')) {
        requestedPagesUrls.push(url);
        return jsonResponse({ rows: samplePageRows, totalCount: 250 });
      }
      if (url.includes('/issues')) {
        return jsonResponse({ rows: sampleBlockedIssues, totalCount: sampleBlockedIssues.length });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    function AuditNavSwitchHarness() {
      const navigate = useNavigate();
      return (
        <div>
          <button
            type="button"
            onClick={() =>
              void navigate(`/projects/${acmeProject.id}/audits/${AUDIT_ID_B}?tab=pages`)
            }
          >
            Jump To Audit B
          </button>
          <button
            type="button"
            onClick={() =>
              void navigate(`/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}?tab=issues`)
            }
          >
            Jump To Audit A Issues
          </button>
          <AuditDetailPage />
        </div>
      );
    }

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const user = userEvent.setup();

    render(
      <QueryClientProvider client={queryClient}>
        <MemoryRouter
          initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_COMPLETED}?tab=pages`]}
        >
          <Routes>
            <Route path="/" element={<AppShell />}>
              <Route
                path="projects/:projectId/audits/:auditId"
                element={<AuditNavSwitchHarness />}
              />
            </Route>
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('https://acme.com/about')).toBeInTheDocument();

    // Immediately paginate to page 2 (must NOT be bounced back to page 1 by a mount debounce timer).
    await user.click(screen.getByRole('button', { name: /^next$/i }));
    expect(screen.getByText('2 / 3')).toBeInTheDocument();
    await new Promise((resolve) => setTimeout(resolve, 260));
    expect(screen.getByText('2 / 3')).toBeInTheDocument();

    // Set search query and status filter, wait for debounce, then test Reset has no split fetch.
    const searchInput = screen.getByLabelText(/search pages/i);
    const statusSelect = screen.getByLabelText(/http status/i);
    fireEvent.change(searchInput, { target: { value: 'about' } });
    await user.selectOptions(statusSelect, 'error');
    await waitFor(() => {
      expect(
        requestedPagesUrls.some((u) => u.includes('query=about') && u.includes('status=error')),
      ).toBe(true);
    });

    // Clear recorded URLs and click Reset -> must NOT emit an intermediate status=all&query=about request.
    requestedPagesUrls.length = 0;
    await user.click(screen.getByRole('button', { name: /reset/i }));
    await new Promise((resolve) => setTimeout(resolve, 260));
    expect(
      requestedPagesUrls.some((u) => u.includes('status=all') && u.includes('query=about')),
    ).toBe(false);

    // Apply filter + go to page 2 on Audit A, then navigate directly to Audit B while AuditDetailPage stays mounted.
    await user.selectOptions(statusSelect, 'redirect');
    await user.click(screen.getByRole('button', { name: /^next$/i }));
    expect(screen.getByText('2 / 3')).toBeInTheDocument();
    expect(statusSelect).toHaveValue('redirect');

    await user.click(screen.getByRole('button', { name: /jump to audit b/i }));
    expect(await screen.findByText('https://acme.com/v2')).toBeInTheDocument();

    // Audit B must start cleanly on page 1 with default empty filters.
    await waitFor(() => {
      expect(screen.getByText('1 / 3')).toBeInTheDocument();
    });
    expect(screen.getByLabelText(/http status/i)).toHaveValue('all');
    expect(screen.getByLabelText(/search pages/i)).toHaveValue('');

    // Verify IssuesView state (search filter + expanded group) also resets across direct audit-to-audit navigation.
    await user.click(screen.getByRole('tab', { name: /issues/i }));
    const blockedGroupB = await screen.findByTestId('issue-group-blocked-page');
    const blockedToggleB = within(blockedGroupB).getByRole('button', { name: /crawler was blocked/i });
    await user.click(blockedToggleB);
    expect(blockedToggleB).toHaveAttribute('aria-expanded', 'true');
    const ruleFilterB = screen.getByLabelText(/search audit rules/i);
    fireEvent.change(ruleFilterB, { target: { value: 'blocked' } });
    expect(ruleFilterB).toHaveValue('blocked');

    // Jump back to Audit A on issues tab -> IssuesView must remount with empty filter and collapsed accordion.
    await user.click(screen.getByRole('button', { name: /jump to audit a issues/i }));
    expect(await screen.findByText('https://acme.com')).toBeInTheDocument();
    const blockedGroupA = await screen.findByTestId('issue-group-blocked-page');
    expect(
      within(blockedGroupA).getByRole('button', { name: /crawler was blocked/i }),
    ).toHaveAttribute('aria-expanded', 'false');
    expect(screen.getByLabelText(/search audit rules/i)).toHaveValue('');
  });

  it('mounts the cookie-only CrawlerCredentialsPanel in the Crawler Access dialog and StartAuditModal, lists/deletes credentials (including a delete-only legacy row), saves cookie credentials, and renders the expired diagnostic', async () => {
    const LEGACY_CRED_ID = 'eeee5555-5555-4555-8555-555555555555';
    const COOKIE_CRED_ID = 'ffff6666-6666-4666-8666-666666666666';
    // A database from before the cookie-only change can still hold a non-cookie row.
    let credentials: Array<Record<string, unknown>> = [
      {
        id: LEGACY_CRED_ID,
        projectId: acmeProject.id,
        host: 'legacy.acme.com',
        provider: 'shopify',
        createdAt: '2026-11-20T10:00:00Z',
        expiresAt: '2099-01-01T00:00:00Z',
      },
      {
        id: COOKIE_CRED_ID,
        projectId: acmeProject.id,
        host: 'docs.acme.com',
        provider: 'cookie',
        createdAt: '2026-11-21T10:00:00Z',
        expiresAt: null,
      },
    ];
    const putBodies: Array<Record<string, unknown>> = [];
    const deletedIds: string[] = [];
    let savedCount = 0;
    const credentialsBase = `/api/v1/projects/${acmeProject.id}/crawler-credentials`;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      const method = init?.method ?? 'GET';
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url === credentialsBase && method === 'GET') {
        return jsonResponse({ credentials });
      }
      if (url === credentialsBase && method === 'PUT') {
        const body = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
        putBodies.push(body);
        const host = String(body.host);
        if (typeof body.expiresAt === 'string' && Date.parse(body.expiresAt) <= Date.now()) {
          return jsonResponse(
            {
              error: `the credential for ${host} has already expired`,
              code: 'CRAWLER_CREDENTIAL_INVALID',
              problem: { reason: 'expired', host },
            },
            422,
          );
        }
        savedCount += 1;
        const summary = {
          id: `9999000${savedCount}-0000-4000-8000-000000000000`,
          projectId: acmeProject.id,
          host,
          provider: String(body.provider),
          createdAt: '2026-11-25T12:00:00Z',
          expiresAt: typeof body.expiresAt === 'string' ? body.expiresAt : null,
        };
        credentials = [...credentials.filter((c) => c.host !== host), summary];
        return jsonResponse({ credential: summary });
      }
      if (url.startsWith(`${credentialsBase}/`) && method === 'DELETE') {
        const id = url.slice(credentialsBase.length + 1);
        deletedIds.push(id);
        credentials = credentials.filter((c) => c.id !== id);
        return jsonResponse({ deleted: true });
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/capabilities`) {
        return jsonResponse({ ...defaultCapabilities, canStoreCrawlerAccess: true });
      }
      if (url.startsWith(`/api/v1/projects/${acmeProject.id}/audits`)) {
        return jsonResponse({ audits: [sampleAuditListItem], totalCount: 1 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={[`/projects/${acmeProject.id}/audits`]} />);

    // Additive "Crawler Access" header button appears when canStoreCrawlerAccess is true
    await screen.findByRole('heading', { name: /site audit/i });
    await user.click(await screen.findByRole('button', { name: /crawler access/i }));
    const accessDialog = await screen.findByRole('dialog', { name: /crawler access/i });
    const panelRoot = within(accessDialog).getByTestId('crawler-credentials-panel');
    const panel = within(panelRoot);

    // Cookie-only form: Host, Cookie Header (masked), Expires At (optional), Save Credential
    expect(panel.getByLabelText(/^host$/i)).toHaveAttribute('type', 'text');
    const cookieField = panel.getByLabelText(/^cookie header$/i);
    expect(cookieField).toHaveAttribute('type', 'password');
    expect(cookieField).toHaveAttribute('autocomplete', 'new-password');
    const expiresField = panel.getByLabelText(/^expires at \(optional\)$/i);
    expect(expiresField).toHaveAttribute('type', 'datetime-local');
    expect(panel.getByRole('button', { name: /save credential/i })).toBeInTheDocument();
    expect(panelRoot).toHaveTextContent(
      'Per-host cookie access for staging environments, gated B2B documentation, or bot-protected sites. Secrets are encrypted at rest, replayed only over HTTPS to the exact host, and never shown again.',
    );
    expect(panel.queryByLabelText(/credential type/i)).not.toBeInTheDocument();
    expect(panel.queryByLabelText(/signature/i)).not.toBeInTheDocument();
    expect(panel.queryByLabelText(/password/i)).not.toBeInTheDocument();

    // Saved credentials list: the cookie row keeps its badge; the legacy row is delete-only
    const cookieRow = await panel.findByTestId(`crawler-credential-${COOKIE_CRED_ID}`);
    expect(cookieRow).toHaveTextContent('docs.acme.com');
    expect(cookieRow).toHaveTextContent('Custom Cookie');
    expect(cookieRow).toHaveTextContent('No expiry');
    const legacyRow = panel.getByTestId(`crawler-credential-${LEGACY_CRED_ID}`);
    expect(legacyRow).toHaveTextContent('legacy.acme.com');
    expect(legacyRow).toHaveTextContent('Legacy (unsupported)');
    for (const banned of [
      'Shopify Web Bot Auth',
      'Shopify Storefront Password',
      'Signature-Input',
      'Storefront Password',
    ]) {
      expect(panelRoot).not.toHaveTextContent(banned);
    }
    expect(panelRoot.textContent ?? '').not.toMatch(/shopify|storefront/i);

    await user.click(
      panel.getByRole('button', { name: 'Delete crawler credential for legacy.acme.com' }),
    );
    await waitFor(() => {
      expect(deletedIds).toEqual([LEGACY_CRED_ID]);
    });
    await waitFor(() => {
      expect(panel.queryByTestId(`crawler-credential-${LEGACY_CRED_ID}`)).not.toBeInTheDocument();
    });

    // Expired cookie: 422 CRAWLER_CREDENTIAL_INVALID renders the expired alert
    const hostInput = panel.getByLabelText(/^host$/i);
    await user.clear(hostInput);
    await user.type(hostInput, 'staging.acme.com');
    fireEvent.change(cookieField, { target: { value: 'session=expired-marker' } });
    fireEvent.change(expiresField, { target: { value: '2020-01-01T00:00' } });
    await user.click(panel.getByRole('button', { name: /save credential/i }));
    const expired = await panel.findByTestId('crawler-credential-problem');
    expect(putBodies[0]).toEqual({
      host: 'staging.acme.com',
      provider: 'cookie',
      secretPayload: 'session=expired-marker',
      expiresAt: new Date('2020-01-01T00:00').toISOString(),
    });
    expect(expired).toHaveAttribute('role', 'alert');
    expect(expired).toHaveAttribute('data-reason', 'expired');
    expect(expired).toHaveTextContent('The credential for staging.acme.com has already expired');
    expect(expired.textContent ?? '').not.toMatch(/shopify|storefront|signature/i);

    // Successful cookie save (no expiry) clears secret inputs and the problem, then refreshes the list
    fireEvent.change(expiresField, { target: { value: '' } });
    fireEvent.change(cookieField, { target: { value: 'session=cookie-marker' } });
    await user.click(panel.getByRole('button', { name: /save credential/i }));
    await waitFor(() => {
      expect(putBodies[1]).toEqual({
        host: 'staging.acme.com',
        provider: 'cookie',
        secretPayload: 'session=cookie-marker',
      });
    });
    expect(
      await panel.findByText(/saved crawler credential for staging\.acme\.com/i),
    ).toBeInTheDocument();
    expect(panel.queryByTestId('crawler-credential-problem')).not.toBeInTheDocument();
    expect(panel.getByLabelText(/^cookie header$/i)).toHaveValue('');
    expect(panel.getByLabelText(/^expires at \(optional\)$/i)).toHaveValue('');
    expect(await panel.findByText('staging.acme.com')).toBeInTheDocument();

    await user.click(
      within(accessDialog).getByRole('button', { name: /close crawler access dialog/i }),
    );
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: /crawler access/i })).not.toBeInTheDocument();
    });

    // Same panel mounted inside StartAuditModal crawler-credentials-slot, host defaults to project domain
    await user.click(screen.getAllByRole('button', { name: /start audit/i })[0]!);
    const startDialog = await screen.findByRole('dialog', { name: /start site audit/i });
    const slot = within(await within(startDialog).findByTestId('crawler-credentials-slot'));
    expect(await slot.findByText('docs.acme.com')).toBeInTheDocument();
    expect(slot.getByLabelText(/^host$/i)).toHaveValue('acme.com');
    expect(slot.queryByLabelText(/credential type/i)).not.toBeInTheDocument();

    // Enter inside the cookie field saves the credential without starting the audit
    const slotCookieField = slot.getByLabelText(/^cookie header$/i);
    expect(slotCookieField).toHaveAttribute('type', 'password');
    fireEvent.change(slotCookieField, { target: { value: 'session=slot-marker' } });
    await user.click(slotCookieField);
    await user.keyboard('{Enter}');
    await waitFor(() => {
      expect(putBodies[2]).toEqual({
        host: 'acme.com',
        provider: 'cookie',
        secretPayload: 'session=slot-marker',
      });
    });
    await waitFor(() => {
      expect(slot.getByLabelText(/^cookie header$/i)).toHaveValue('');
    });
    expect(screen.getByRole('dialog', { name: /start site audit/i })).toBeInTheDocument();
    expect(
      fetchMock.mock.calls.some(([, init]) => (init as RequestInit | undefined)?.method === 'POST'),
    ).toBe(false);
    expect(document.body.innerHTML).not.toContain('expired-marker');
    expect(document.body.innerHTML).not.toContain('cookie-marker');
    expect(document.body.innerHTML).not.toContain('slot-marker');
    expect(putBodies).toHaveLength(3);
  });

  it('renders LighthouseView on ?tab=performance with side-by-side Mobile/Desktop scores, CWV, per-row error badges, JSON exports, and inline CACHE_EXPIRED alert', async () => {
    const AUDIT_ID_LH = 'abab7777-7777-4777-8777-777777777777';
    const PAGE_HOME = 'page-hash-home-000000000000000000003';
    const PAGE_PRODUCT = 'page-hash-product-0000000000000000004';
    const RES_HOME_MOBILE = 'lh-home-mobile';
    const RES_HOME_DESKTOP = 'lh-home-desktop';
    const RES_PRODUCT_MOBILE = 'lh-product-mobile';
    const RES_PRODUCT_DESKTOP = 'lh-product-desktop';

    const baseRow = {
      auditId: AUDIT_ID_LH,
      errorMessage: null,
      payloadSizeBytes: 2048,
    };
    const lighthouseSummary: AuditSummary = {
      ...completedAuditSummary,
      audit: {
        ...completedAuditSummary.audit,
        id: AUDIT_ID_LH,
        lighthouseTotal: 4,
        lighthouseCompleted: 3,
        lighthouseFailed: 1,
      },
      issueGroups: [],
      lighthouse: [
        {
          ...baseRow,
          id: RES_HOME_MOBILE,
          pageId: PAGE_HOME,
          pageUrl: 'https://acme.com/',
          strategy: 'mobile',
          performanceScore: 95,
          accessibilityScore: 88,
          bestPracticesScore: 45,
          seoScore: 100,
          lcpMs: 2345.6,
          cls: 0.12345,
          inpMs: 180.4,
          ttfbMs: 612.49,
          cacheKey: 'site-audit/p/a/home-mobile.json',
        },
        {
          ...baseRow,
          id: RES_HOME_DESKTOP,
          pageId: PAGE_HOME,
          pageUrl: 'https://acme.com/',
          strategy: 'desktop',
          performanceScore: 72,
          accessibilityScore: 90,
          bestPracticesScore: 50,
          seoScore: 49,
          lcpMs: 1200.2,
          cls: 0,
          inpMs: null,
          ttfbMs: 98.7,
          cacheKey: 'site-audit/p/a/home-desktop.json',
        },
        {
          ...baseRow,
          id: RES_PRODUCT_DESKTOP,
          pageId: PAGE_PRODUCT,
          pageUrl: 'https://acme.com/products/widget',
          strategy: 'desktop',
          performanceScore: null,
          accessibilityScore: null,
          bestPracticesScore: null,
          seoScore: null,
          lcpMs: null,
          cls: null,
          inpMs: null,
          ttfbMs: null,
          errorMessage: 'Lighthouse timed out after 75s',
          cacheKey: null,
          payloadSizeBytes: null,
        },
        {
          ...baseRow,
          id: RES_PRODUCT_MOBILE,
          pageId: PAGE_PRODUCT,
          pageUrl: 'https://acme.com/products/widget',
          strategy: 'mobile',
          performanceScore: 61,
          accessibilityScore: 77,
          bestPracticesScore: 92,
          seoScore: 83,
          lcpMs: 3100,
          cls: 0.05,
          inpMs: 250,
          ttfbMs: 400,
          cacheKey: 'site-audit/p/a/product-mobile.json',
        },
      ],
    };

    const exportUrls: string[] = [];
    const blobContents: string[] = [];
    const downloadNames: string[] = [];
    const createObjectURLSpy = vi.fn((blob: Blob) => {
      void blob.text().then((txt) => {
        blobContents.push(txt);
      });
      return 'blob:lighthouse-json-mock';
    });
    const revokeObjectURLSpy = vi.fn();
    vi.stubGlobal(
      'URL',
      Object.assign(URL, {
        createObjectURL: createObjectURLSpy,
        revokeObjectURL: revokeObjectURLSpy,
      }),
    );
    const anchorClickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(function (this: HTMLAnchorElement) {
        downloadNames.push(this.download);
      });

    const lighthouseBase = `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_LH}/lighthouse/`;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith(lighthouseBase)) {
        exportUrls.push(url);
        const parsed = new URL(url, 'http://localhost');
        const resultId = parsed.pathname.slice(parsed.pathname.lastIndexOf('/') + 1);
        const row = lighthouseSummary.lighthouse.find((r) => r.id === resultId)!;
        if (resultId === RES_PRODUCT_MOBILE) {
          return jsonResponse(
            {
              error: 'lighthouse report is no longer cached; re-run the audit to regenerate it',
              code: 'CACHE_EXPIRED',
              result: row,
            },
            404,
          );
        }
        const mode = parsed.searchParams.get('export') ?? 'full';
        if (mode === 'issues') {
          return jsonResponse({
            result: row,
            export: 'issues',
            issues: [
              {
                category: 'performance',
                auditKey: 'render-blocking-resources',
                title: 'Eliminate render-blocking resources',
                description: 'Resources are blocking the first paint.',
                score: 40,
                scoreDisplayMode: 'metricSavings',
                displayValue: 'Potential savings of 320 ms',
                impactMs: 320,
                impactBytes: null,
                severity: 'warning',
                items: ['https://acme.com/app.css'],
              },
            ],
          });
        }
        if (mode === 'category') {
          return jsonResponse({
            result: row,
            export: 'category',
            category: parsed.searchParams.get('category'),
            categoryScore: 88,
            audits: { 'image-alt': { id: 'image-alt', score: 0 } },
          });
        }
        return jsonResponse({
          result: row,
          export: 'full',
          report: { lighthouseVersion: '12.0.0', categories: {} },
        });
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/audits')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/audits/${AUDIT_ID_LH}`) {
        return jsonResponse(lighthouseSummary);
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(
      <App
        initialEntries={[`/projects/${acmeProject.id}/audits/${AUDIT_ID_LH}?tab=performance`]}
      />,
    );

    const view = await screen.findByTestId('lighthouse-view');
    expect(view).toHaveTextContent('3 completed');
    expect(view).toHaveTextContent('1 failed');
    expect(
      screen.queryByText('No Lighthouse sample recorded for this audit'),
    ).not.toBeInTheDocument();

    // Rows grouped by pageId with side-by-side Mobile and Desktop columns (mobile first)
    const homeGroup = within(screen.getByTestId(`lighthouse-page-${PAGE_HOME}`));
    expect(homeGroup.getByText('https://acme.com/')).toBeInTheDocument();
    const homeHeaders = homeGroup.getAllByRole('columnheader').map((th) => th.textContent);
    expect(homeHeaders).toEqual(['Metric', 'Mobile', 'Desktop']);

    // Score badges with color bands: >=90 emerald, 50..89 amber, <50 red
    const scoreCell = (resultId: string, metric: string) =>
      screen.getByTestId(`lighthouse-score-${resultId}-${metric}`);
    expect(scoreCell(RES_HOME_MOBILE, 'performance')).toHaveTextContent('95');
    expect(scoreCell(RES_HOME_MOBILE, 'performance')).toHaveClass('bg-emerald-50');
    expect(scoreCell(RES_HOME_MOBILE, 'accessibility')).toHaveTextContent('88');
    expect(scoreCell(RES_HOME_MOBILE, 'accessibility')).toHaveClass('bg-amber-50');
    expect(scoreCell(RES_HOME_MOBILE, 'best-practices')).toHaveTextContent('45');
    expect(scoreCell(RES_HOME_MOBILE, 'best-practices')).toHaveClass('bg-red-50');
    expect(scoreCell(RES_HOME_MOBILE, 'seo')).toHaveClass('bg-emerald-50');
    expect(scoreCell(RES_HOME_DESKTOP, 'accessibility')).toHaveClass('bg-emerald-50');
    expect(scoreCell(RES_HOME_DESKTOP, 'best-practices')).toHaveClass('bg-amber-50');
    expect(scoreCell(RES_HOME_DESKTOP, 'seo')).toHaveClass('bg-red-50');

    // Core Web Vitals formatting: ms rounded, CLS to 3 decimals, missing values as '-'
    const cwvCell = (resultId: string, metric: string) =>
      screen.getByTestId(`lighthouse-cwv-${resultId}-${metric}`);
    expect(cwvCell(RES_HOME_MOBILE, 'lcp')).toHaveTextContent('2346 ms');
    expect(cwvCell(RES_HOME_MOBILE, 'cls')).toHaveTextContent('0.123');
    expect(cwvCell(RES_HOME_MOBILE, 'inp')).toHaveTextContent('180 ms');
    expect(cwvCell(RES_HOME_MOBILE, 'ttfb')).toHaveTextContent('612 ms');
    expect(cwvCell(RES_HOME_DESKTOP, 'cls')).toHaveTextContent('0.000');
    expect(cwvCell(RES_HOME_DESKTOP, 'inp')).toHaveTextContent('-');
    for (const label of ['LCP', 'CLS', 'INP', 'TTFB']) {
      expect(homeGroup.getByText(label)).toBeInTheDocument();
    }

    // Per-row isolated error badge for the failed desktop run; exports disabled without a cached report
    const productDesktop = within(screen.getByTestId(`lighthouse-result-${RES_PRODUCT_DESKTOP}`));
    expect(productDesktop.getByTestId('lighthouse-error-badge')).toHaveTextContent(
      'Lighthouse timed out after 75s',
    );
    expect(productDesktop.getByRole('button', { name: /full json/i })).toBeDisabled();
    expect(scoreCell(RES_PRODUCT_DESKTOP, 'performance')).toHaveTextContent('-');
    expect(scoreCell(RES_PRODUCT_MOBILE, 'performance')).toHaveTextContent('61');

    // Export actions: Full JSON, Failing Audits, By Category
    const homeMobile = within(screen.getByTestId(`lighthouse-result-${RES_HOME_MOBILE}`));
    await user.click(homeMobile.getByRole('button', { name: /full json/i }));
    await waitFor(() => {
      expect(exportUrls).toEqual([`${lighthouseBase}${RES_HOME_MOBILE}?export=full`]);
      expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
      expect(anchorClickSpy).toHaveBeenCalledTimes(1);
    });
    await waitFor(() => {
      expect(blobContents[0]).toContain('"lighthouseVersion": "12.0.0"');
    });
    expect(downloadNames[0]).toBe(`lighthouse-${AUDIT_ID_LH}-${RES_HOME_MOBILE}-full.json`);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:lighthouse-json-mock');

    await user.click(homeMobile.getByRole('button', { name: /failing audits/i }));
    await waitFor(() => {
      expect(exportUrls[1]).toBe(`${lighthouseBase}${RES_HOME_MOBILE}?export=issues`);
      expect(anchorClickSpy).toHaveBeenCalledTimes(2);
    });
    await waitFor(() => {
      expect(blobContents[1]).toContain('render-blocking-resources');
    });

    const categorySelect = screen.getByLabelText(/export category/i);
    expect(
      within(categorySelect)
        .getAllByRole('option')
        .map((o) => o.textContent),
    ).toEqual(['Performance', 'Accessibility', 'Best Practices', 'SEO']);
    await user.selectOptions(categorySelect, 'accessibility');
    const homeDesktop = within(screen.getByTestId(`lighthouse-result-${RES_HOME_DESKTOP}`));
    await user.click(homeDesktop.getByRole('button', { name: /by category/i }));
    await waitFor(() => {
      expect(exportUrls[2]).toBe(
        `${lighthouseBase}${RES_HOME_DESKTOP}?export=category&category=accessibility`,
      );
      expect(anchorClickSpy).toHaveBeenCalledTimes(3);
    });
    expect(downloadNames[2]).toBe(
      `lighthouse-${AUDIT_ID_LH}-${RES_HOME_DESKTOP}-category-accessibility.json`,
    );

    // CACHE_EXPIRED is shown as an inline alert without downloading
    const productMobile = within(screen.getByTestId(`lighthouse-result-${RES_PRODUCT_MOBILE}`));
    await user.click(productMobile.getByRole('button', { name: /full json/i }));
    const expiredAlert = await productMobile.findByRole('alert');
    expect(expiredAlert).toHaveTextContent(/no longer cached/i);
    expect(expiredAlert).toHaveTextContent(/re-run the audit/i);
    expect(anchorClickSpy).toHaveBeenCalledTimes(3);
    anchorClickSpy.mockRestore();
  });

  it('keeps the LighthouseView zero-state copy when lighthouseTotal is 0', () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={queryClient}>
        <LighthouseView
          projectId={acmeProject.id}
          audit={completedAuditSummary.audit}
          lighthouse={[]}
        />
      </QueryClientProvider>,
    );
    expect(screen.getByText('No Lighthouse sample recorded for this audit')).toBeInTheDocument();
    expect(screen.queryByTestId('lighthouse-view')).not.toBeInTheDocument();
  });

  it('stops the LighthouseView spinner and shows Not run cells when the audit ended mid-Phase-3', () => {
    const renderView = (
      status: 'running' | 'completed' | 'failed' | 'cancelled',
      lighthouse: Parameters<typeof LighthouseView>[0]['lighthouse'],
    ) => {
      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      return render(
        <QueryClientProvider client={queryClient}>
          <LighthouseView
            projectId={acmeProject.id}
            audit={{
              ...completedAuditSummary.audit,
              status,
              lighthouseTotal: 4,
              lighthouseCompleted: lighthouse.length,
              lighthouseFailed: 0,
            }}
            lighthouse={lighthouse}
          />
        </QueryClientProvider>,
      );
    };
    const mobileOnly = [
      {
        id: 'lh-ended-mobile',
        auditId: completedAuditSummary.audit.id,
        pageId: 'page-hash-ended-000000000000000000001',
        pageUrl: 'https://acme.com/',
        strategy: 'mobile' as const,
        performanceScore: 91,
        accessibilityScore: 92,
        bestPracticesScore: 93,
        seoScore: 94,
        lcpMs: 1000,
        cls: 0.01,
        inpMs: 120,
        ttfbMs: 200,
        errorMessage: null,
        cacheKey: 'site-audit/p/a/ended-mobile.json',
        payloadSizeBytes: 1024,
      },
    ];

    for (const status of ['completed', 'failed', 'cancelled'] as const) {
      const empty = renderView(status, []);
      const view = screen.getByTestId('lighthouse-view');
      expect(within(view).getByText('Audit ended before Lighthouse finished')).toBeInTheDocument();
      expect(within(view).queryByText(/sampling in progress/i)).not.toBeInTheDocument();
      expect(view.querySelector('.animate-spin')).toBeNull();
      empty.unmount();

      const partial = renderView(status, mobileOnly);
      const partialView = screen.getByTestId('lighthouse-view');
      expect(within(partialView).getByText('Not run')).toBeInTheDocument();
      expect(within(partialView).queryByText('Pending')).not.toBeInTheDocument();
      partial.unmount();
    }

    const running = renderView('running', []);
    expect(screen.getByText(/sampling in progress/i)).toBeInTheDocument();
    expect(screen.getByTestId('lighthouse-view').querySelector('.animate-spin')).not.toBeNull();
    running.unmount();

    renderView('running', mobileOnly);
    expect(screen.getByText('Pending')).toBeInTheDocument();
    expect(screen.queryByText('Not run')).not.toBeInTheDocument();
  });
});
