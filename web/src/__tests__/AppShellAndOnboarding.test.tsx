import '@testing-library/jest-dom/vitest';
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { ApiError, type Project } from '../lib/api';
import { MARKET_OPTIONS, getDefaultLanguageForLocation } from '../lib/markets';
import { truncateRunesAtWordBoundary } from '../lib/wordBoundary';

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

const defaultUnconfiguredProject: Project = {
  id: '11111111-1111-4111-8111-111111111111',
  name: 'Default',
  brand_name: null,
  domain: null,
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:00:00Z',
  updated_at: '2026-11-24T10:00:00Z',
};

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
  brand_name: null,
  domain: 'beta.io',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:10:00Z',
  updated_at: '2026-11-24T10:10:00Z',
};

const archivedProject: Project = {
  id: '44444444-4444-4444-8444-444444444444',
  name: 'Legacy Site',
  brand_name: null,
  domain: 'legacy.example',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: '2026-11-23T09:00:00Z',
  created_at: '2026-11-20T08:00:00Z',
  updated_at: '2026-11-23T09:00:00Z',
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
    'data.js_renderer': 'remote_api',
  },
};

describe('AppShell, WorkspaceRedirect, OnboardingWizardPage, and ProjectsPage', () => {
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

  it('pins the browser title in index.html to Quasarank Lite — SEO & GEO for B2B SaaS', () => {
    const html = readFileSync(resolve(import.meta.dirname, '../../index.html'), 'utf8');
    const match = /<title>([^<]*)<\/title>/.exec(html);
    expect(match?.[1]).toBe('Quasarank Lite — SEO &amp; GEO for B2B SaaS');
    const parsed = new DOMParser().parseFromString(html, 'text/html');
    expect(parsed.title).toBe('Quasarank Lite — SEO & GEO for B2B SaaS');
  });

  it('exports markets metadata with US default and language resolution', () => {
    expect(MARKET_OPTIONS.length).toBeGreaterThan(10);
    expect(getDefaultLanguageForLocation(2840)).toBe('en');
    expect(getDefaultLanguageForLocation(2826)).toBe('en');
    expect(getDefaultLanguageForLocation(2276)).toBe('de');
    expect(new ApiError(400, 'VALIDATION_ERROR', 'bad input').code).toBe('VALIDATION_ERROR');
  });

  it('redirects / to /onboarding when GET /api/v1/projects returns only unconfigured Default', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [defaultUnconfiguredProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/']} />);

    expect(await screen.findByRole('heading', { name: /set up your project/i })).toBeInTheDocument();
    expect(screen.getByLabelText(/project name/i)).toBeInTheDocument();
  });

  it('redirects / to /projects/<id>/context when a configured project exists and persists localStorage', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/']} />);

    expect(await screen.findByTestId('project-context-route')).toHaveTextContent(acmeProject.id);
    expect(localStorage.getItem('lab.activeProjectId')).toBe(acmeProject.id);
  });

  it('renders the 5 live Workspace navigation links without Settings and redirects /settings to the active workspace', async () => {
    let settingsRequested = false;

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url.startsWith('/api/v1/settings')) {
        settingsRequested = true;
        return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
      }
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && !url.includes('/context')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/settings']} />);

    expect(await screen.findByTestId('project-context-route')).toHaveTextContent(acmeProject.id);
    expect(screen.queryByTestId('settings-route')).toBeNull();
    expect(settingsRequested).toBe(false);

    const nav = screen.getByRole('navigation', { name: /workspace navigation/i });
    const navLinks = within(nav).getAllByRole('link');
    expect(navLinks.map((link) => link.textContent?.trim())).toEqual([
      'Project Context',
      'Site Audit',
      'Jobs & Schedules',
      'Projects',
      'System Status',
    ]);
    expect(within(nav).queryByRole('link', { name: /settings/i })).toBeNull();
    expect(navLinks.map((link) => link.getAttribute('href'))).not.toContain('/settings');
  });

  it('switches projects via AppShell Project Switcher, updates SSE active job badge, and opens UnlockModal on any 401', async () => {
    let forceUnauthorizedOnArchive = false;
    let jobStatus: 'running' | 'completed' = 'running';

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ projects: [acmeProject, betaProject] });
      }
      if (url === `/api/v1/projects/${acmeProject.id}/archive` && init?.method === 'POST') {
        if (forceUnauthorizedOnArchive) {
          return jsonResponse({ error: 'unauthorized', code: 'UNAUTHORIZED' }, 401);
        }
        return jsonResponse({ project: { ...acmeProject, archived_at: '2026-11-24T12:00:00Z' } });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({
          jobs: [
            {
              id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa',
              project_id: acmeProject.id,
              schedule_id: null,
              job_type: 'maintenance_prune',
              status: jobStatus,
              priority: 0,
              payload_json: {},
              checkpoint_json: {},
              progress_json: { phase: 'prune', completed: 1, total: 4 },
              result_summary_json: null,
              error_code: null,
              error_message: null,
              lease_owner: jobStatus === 'running' ? 'worker-1' : null,
              lease_expires_at: jobStatus === 'running' ? '2026-11-24T12:01:00Z' : null,
              next_poll_at: null,
              attempt_count: 1,
              max_attempts: 3,
              cancel_requested_at: null,
              started_at: '2026-11-24T12:00:00Z',
              finished_at: jobStatus === 'completed' ? '2026-11-24T12:00:05Z' : null,
              created_at: '2026-11-24T12:00:00Z',
              updated_at: '2026-11-24T12:00:00Z',
            },
          ],
          total: 1,
        });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/projects']} />);

    const switcher = await screen.findByTestId('project-switcher');
    expect(screen.getByText('Quasarank Lite')).toBeInTheDocument();
    expect(screen.getByText('SEO & GEO for B2B SaaS')).toBeInTheDocument();
    expect(screen.queryByText(/^Quasarank$/)).toBeNull();
    expect(screen.queryByText(/OpenSEO|OpenQuasar/i)).toBeNull();
    expect(document.body.textContent ?? '').not.toMatch(/shopify|storefront|google maps/i);
    await waitFor(() => {
      expect(switcher).toHaveValue(acmeProject.id);
    });

    // Single EventSource connection for the authenticated session
    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
    });
    expect(MockEventSource.instances[0]?.url).toBe('/api/v1/events');

    // Active job badge reflects running job and clears on job.completed SSE event
    expect(await screen.findByTestId('active-jobs-badge')).toHaveTextContent('1');
    jobStatus = 'completed';
    act(() => {
      MockEventSource.instances[0]?.emitOpen();
      MockEventSource.instances[0]?.emitNamedEvent('job.completed', {
        job_id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa',
        project_id: acmeProject.id,
        job_type: 'maintenance_prune',
        status: 'completed',
        progress: { phase: 'done', completed: 4, total: 4 },
        error_code: null,
        updated_at: '2026-11-24T12:00:05Z',
      });
    });
    await waitFor(() => {
      expect(screen.queryByTestId('active-jobs-badge')).not.toBeInTheDocument();
    });

    // Switch active project and verify localStorage persistence
    await user.selectOptions(switcher, betaProject.id);
    expect(localStorage.getItem('lab.activeProjectId')).toBe(betaProject.id);
    expect(switcher).toHaveValue(betaProject.id);

    // Triggering a 401 from an API mutation opens UnlockModal
    forceUnauthorizedOnArchive = true;
    const activeSection = screen.getByTestId('active-projects-section');
    const archiveButtons = within(activeSection).getAllByRole('button', { name: /^archive$/i });
    await user.click(archiveButtons[0]!);
    const confirmArchiveBtn = await screen.findByRole('button', { name: /confirm archive/i });
    await user.click(confirmArchiveBtn);

    expect(await screen.findByRole('dialog', { name: /unlock local session/i })).toBeInTheDocument();
  });

  it('completes 3-step onboarding wizard: scrape preview, self-competitor rejection, atomic save, and navigation', async () => {
    const savedProject: Project = {
      ...defaultUnconfiguredProject,
      name: 'Acme',
      brand_name: 'Acme Co',
      domain: 'acme.com',
      default_country: 'US',
      location_code: 2840,
      default_language: 'en',
    };

    let scrapePayload: unknown = null;
    let savePayload: unknown = null;
    let savedOnce = false;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ projects: [savedOnce ? savedProject : defaultUnconfiguredProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === '/api/v1/scrape/onboarding' && init?.method === 'POST') {
        scrapePayload = JSON.parse(String(init.body ?? '{}'));
        return jsonResponse({
          root_url: 'https://acme.com',
          blocked: false,
          discovered_urls: [
            'https://acme.com',
            'https://acme.com/pricing',
            'https://acme.com/docs',
            'https://acme.com/about',
            'https://acme.com/blog',
          ],
          pages: [
            {
              url: 'https://acme.com',
              title: 'Acme Home',
              text: 'Acme builds developer workflows for modern teams.',
              rendered_via_js: false,
            },
            {
              url: 'https://acme.com/pricing',
              title: 'Acme Pricing',
              text: 'Transparent SaaS pricing tiers for startups and enterprises.',
              rendered_via_js: true,
            },
            {
              url: 'https://acme.com/docs',
              title: 'Acme Docs',
              text: 'API reference and quickstart guides.',
              rendered_via_js: false,
            },
            {
              url: 'https://acme.com/about',
              title: 'About Acme',
              text: 'Founded to simplify local SEO engineering.',
              rendered_via_js: false,
            },
            {
              url: 'https://acme.com/blog',
              title: 'Acme Blog',
              text: 'Engineering articles and product updates.',
              rendered_via_js: false,
            },
            {
              url: 'https://acme.com/extra-sixth',
              title: 'Extra Sixth Page',
              text: 'Should be capped at 5 rendered cards.',
              rendered_via_js: false,
            },
          ],
        });
      }
      if (
        url === `/api/v1/projects/${defaultUnconfiguredProject.id}/onboarding/save` &&
        init?.method === 'POST'
      ) {
        savePayload = JSON.parse(String(init.body ?? '{}'));
        savedOnce = true;
        return jsonResponse({
          project: savedProject,
          context: {
            brand_name: 'Acme Co',
            sections: [
              {
                key: 'business_overview',
                content: 'Acme helps teams automate workflows.',
                updated_at: '2026-11-24T11:00:00Z',
                updated_by: 'user',
              },
            ],
            missing_sections: ['current_goal', 'positioning', 'writing_preferences'],
            custom_sections: [],
            competitors: [
              {
                id: '55555555-5555-4555-8555-555555555555',
                domain: 'rival.io',
                name: 'Rival',
                notes: null,
                updated_at: '2026-11-24T11:00:00Z',
                updated_by: 'user',
              },
            ],
            key_pages: [],
            research_log: [],
          },
        });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/onboarding']} />);

    // Step 1: Enter Name, Domain, Brand, Country United States (US)
    const nameInput = await screen.findByLabelText(/project name/i);
    expect(
      screen.getByText(
        'Configure your B2B SaaS site identity and target market, preview up to 5 pages locally, and initialize your B2B SaaS SEO & GEO Project Context.',
      ),
    ).toBeInTheDocument();
    await user.clear(nameInput);
    await user.type(nameInput, 'Acme');

    const domainInput = screen.getByLabelText(/website domain/i);
    await user.type(domainInput, 'acme.com');

    const brandInput = screen.getByLabelText(/brand name/i);
    await user.type(brandInput, 'Acme Co');

    const countrySelect = screen.getByLabelText(/country/i);
    await user.selectOptions(countrySelect, 'US');
    expect(within(countrySelect).getByRole('option', { name: 'United States (US)' })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /scan website/i }));

    // Step 2: Scrape preview renders up to 5 cards with char counts and JS Rendered badge
    expect(await screen.findByText('Acme Home')).toBeInTheDocument();
    expect(scrapePayload).toEqual({
      target: 'acme.com',
      max_pages: 5,
      allow_js_fallback: false,
    });
    const pageCards = screen.getAllByTestId('scraped-page-card');
    expect(pageCards).toHaveLength(5);
    expect(screen.getByText('JS Rendered')).toBeInTheDocument();
    expect(screen.getByText(/49 \/ 4,000 chars/i)).toBeInTheDocument();
    expect(screen.queryByText('Extra Sixth Page')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /continue to context review/i }));

    // Step 3: Edit Business overview, reject self-competitor acme.com, add valid competitor, save
    const overviewInput = await screen.findByLabelText(/business overview/i);
    expect(overviewInput).toHaveAttribute(
      'placeholder',
      'Summarize your B2B product, target buyers, positioning, and SEO/GEO priorities...',
    );
    await user.clear(overviewInput);
    await user.type(overviewInput, 'Acme helps teams automate workflows.');

    const compDomainInput = screen.getByLabelText(/competitor domain/i);
    await user.type(compDomainInput, 'acme.com');
    await user.click(screen.getByRole('button', { name: /add competitor/i }));

    expect(await screen.findByText(/project domain cannot be listed as a competitor/i)).toBeInTheDocument();

    await user.clear(compDomainInput);
    await user.type(compDomainInput, 'rival.io');
    const compNameInput = screen.getByLabelText(/competitor name/i);
    await user.type(compNameInput, 'Rival');
    await user.click(screen.getByRole('button', { name: /add competitor/i }));

    expect(await screen.findByText('rival.io')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /save & finish/i }));

    // Navigates to /projects/<id>/context after onboarding save
    expect(await screen.findByTestId('project-context-route')).toHaveTextContent(
      defaultUnconfiguredProject.id,
    );
    expect(savePayload).toMatchObject({
      name: 'Acme',
      brand_name: 'Acme Co',
      domain: 'acme.com',
      default_country: 'US',
      location_code: 2840,
      default_language: 'en',
      business_overview: 'Acme helps teams automate workflows.',
      competitors: [{ domain: 'rival.io', name: 'Rival' }],
    });
  });

  it('handles blocked scrape response ({ blocked: true, pages: [] }) with non-blocking amber alert and manual Step 3 entry', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [defaultUnconfiguredProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === '/api/v1/scrape/onboarding' && init?.method === 'POST') {
        return jsonResponse({
          root_url: 'https://walled.example',
          blocked: true,
          discovered_urls: [],
          pages: [],
        });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/onboarding']} />);

    await user.type(await screen.findByLabelText(/project name/i), 'Walled');
    await user.type(screen.getByLabelText(/website domain/i), 'walled.example');
    await user.click(screen.getByRole('button', { name: /scan website/i }));

    const blockedAlert = await screen.findByTestId('scrape-blocked-alert');
    expect(blockedAlert).toBeInTheDocument();
    expect(blockedAlert).toHaveTextContent(/could not be read/i);

    await user.click(screen.getByRole('button', { name: /continue to context review/i }));
    expect(await screen.findByLabelText(/business overview/i)).toBeInTheDocument();
  });

  it('handles 422 TARGET_BLOCKED scrape error with non-blocking amber alert and manual Step 3 entry', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [defaultUnconfiguredProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === '/api/v1/scrape/onboarding' && init?.method === 'POST') {
        return jsonResponse(
          { error: 'target host resolved to a blocked address', code: 'TARGET_BLOCKED' },
          422,
        );
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/onboarding']} />);

    await user.type(await screen.findByLabelText(/project name/i), 'Internal Site');
    await user.type(screen.getByLabelText(/website domain/i), 'blocked.example');
    await user.click(screen.getByRole('button', { name: /scan website/i }));

    const blockedAlert = await screen.findByTestId('scrape-blocked-alert');
    expect(blockedAlert).toBeInTheDocument();
    expect(blockedAlert).toHaveTextContent(/target host resolved to a blocked address/i);

    await user.click(screen.getByRole('button', { name: /continue to context review/i }));
    expect(await screen.findByLabelText(/business overview/i)).toBeInTheDocument();
  });

  it('renders Active and Archived project tables and disables archiving the sole active project', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url === '/api/v1/projects?include_archived=true') {
        return jsonResponse({ projects: [acmeProject, archivedProject] });
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/projects']} />);

    const activeSection = await screen.findByTestId('active-projects-section');
    const archivedSection = await screen.findByTestId('archived-projects-section');

    expect(await within(activeSection).findByText('Acme')).toBeInTheDocument();
    expect(within(activeSection).getByText('acme.com')).toBeInTheDocument();
    expect(await within(archivedSection).findByText('Legacy Site')).toBeInTheDocument();
    expect(within(archivedSection).getByText('legacy.example')).toBeInTheDocument();

    const archiveButton = within(activeSection).getByRole('button', { name: /^archive$/i });
    expect(archiveButton).toBeDisabled();
    expect(within(archivedSection).getByRole('button', { name: /restore/i })).toBeEnabled();
  });

  it('invalidates ["jobs"] on job.updated for existing jobs while skipping invalidation on job.progress', async () => {
    let jobsFetchCount = 0;
    let currentStatus: 'queued' | 'running' = 'queued';

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        jobsFetchCount += 1;
        return jsonResponse({
          jobs: [
            {
              id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb',
              project_id: acmeProject.id,
              schedule_id: null,
              job_type: 'maintenance_prune',
              status: currentStatus,
              priority: 0,
              payload_json: {},
              checkpoint_json: {},
              progress_json: { phase: 'init', completed: 0, total: 5 },
              result_summary_json: null,
              error_code: null,
              error_message: null,
              lease_owner: currentStatus === 'running' ? 'worker-1' : null,
              lease_expires_at: currentStatus === 'running' ? '2026-11-24T12:05:00Z' : null,
              next_poll_at: null,
              attempt_count: currentStatus === 'running' ? 1 : 0,
              max_attempts: 3,
              cancel_requested_at: null,
              started_at: currentStatus === 'running' ? '2026-11-24T12:00:01Z' : null,
              finished_at: null,
              created_at: '2026-11-24T12:00:00Z',
              updated_at: '2026-11-24T12:00:00Z',
            },
          ],
          total: 1,
        });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App initialEntries={['/projects']} />);

    expect(await screen.findByTestId('active-jobs-badge')).toHaveTextContent('1');
    await waitFor(() => {
      expect(MockEventSource.instances).toHaveLength(1);
      expect(jobsFetchCount).toBe(1);
    });

    // High-frequency job.progress for an existing job patches cache without refetching /api/v1/jobs
    act(() => {
      MockEventSource.instances[0]?.emitOpen();
      MockEventSource.instances[0]?.emitNamedEvent('job.progress', {
        job_id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb',
        project_id: acmeProject.id,
        job_type: 'maintenance_prune',
        status: 'running',
        progress: { phase: 'scan', completed: 2, total: 5 },
        error_code: null,
        updated_at: '2026-11-24T12:00:02Z',
      });
    });
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(jobsFetchCount).toBe(1);

    // State transition via job.updated MUST invalidate ['jobs'] even for an existing cached job
    currentStatus = 'running';
    act(() => {
      MockEventSource.instances[0]?.emitNamedEvent('job.updated', {
        job_id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb',
        project_id: acmeProject.id,
        job_type: 'maintenance_prune',
        status: 'running',
        progress: { phase: 'scan', completed: 2, total: 5 },
        error_code: null,
        updated_at: '2026-11-24T12:00:03Z',
      });
    });
    await waitFor(() => {
      expect(jobsFetchCount).toBe(2);
    });
  });

  it('displays Permanent Delete errors inside the open Radix Dialog and clears on reopen', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url === '/api/v1/projects?include_archived=true') {
        return jsonResponse({ projects: [acmeProject, archivedProject] });
      }
      if (url.startsWith('/api/v1/projects') && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith(`/api/v1/projects/${archivedProject.id}`) && init?.method === 'DELETE') {
        return jsonResponse(
          { error: 'cannot delete project while active job holds lock', code: 'CONFLICT' },
          409,
        );
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/projects']} />);

    const archivedSection = await screen.findByTestId('archived-projects-section');
    await within(archivedSection).findByText('Legacy Site');
    await user.click(within(archivedSection).getByRole('button', { name: /^delete$/i }));

    const dialog = await screen.findByRole('dialog', { name: /delete project permanently/i });
    await user.click(within(dialog).getByRole('button', { name: /delete permanently/i }));

    const dialogAlert = await within(dialog).findByTestId('delete-project-error');
    expect(dialogAlert).toHaveTextContent(/cannot delete project while active job holds lock/i);

    await user.click(within(dialog).getByRole('button', { name: /^cancel$/i }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });

    // Reopening the dialog starts clean without stale error text
    await user.click(within(archivedSection).getByRole('button', { name: /^delete$/i }));
    const reopenedDialog = await screen.findByRole('dialog', {
      name: /delete project permanently/i,
    });
    expect(within(reopenedDialog).queryByTestId('delete-project-error')).not.toBeInTheDocument();
  });

  it('guards OnboardingWizardPage against stale domain drafts, out-of-order scrape responses, and orphaned projects on self-competitor save', async () => {
    let resolveFirstScrape: ((res: Response) => void) | null = null;
    const firstScrapePromise = new Promise<Response>((resolve) => {
      resolveFirstScrape = resolve;
    });
    let createProjectCalls = 0;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url === '/api/v1/projects' && init?.method === 'POST') {
        createProjectCalls += 1;
        return jsonResponse({ project: betaProject }, 201);
      }
      if (url.startsWith('/api/v1/projects') && (!init?.method || init.method === 'GET')) {
        // Workspace already has a configured project so onboarding would POST /api/v1/projects
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === '/api/v1/scrape/onboarding' && init?.method === 'POST') {
        const body = JSON.parse(String(init.body ?? '{}')) as { target?: string };
        if (body.target === 'first.example') {
          return firstScrapePromise;
        }
        if (body.target === 'second.example') {
          return jsonResponse({
            root_url: 'https://second.example',
            blocked: false,
            discovered_urls: ['https://second.example/features'],
            pages: [
              {
                url: 'https://second.example',
                title: 'Second Site Home',
                text: 'Second site builds fast analytics.',
                rendered_via_js: false,
              },
            ],
          });
        }
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/onboarding']} />);

    // Start slow scrape for first.example
    await user.type(await screen.findByLabelText(/project name/i), 'First Project');
    await user.type(screen.getByLabelText(/website domain/i), 'first.example');
    await user.click(screen.getByRole('button', { name: /scan website/i }));

    // Go Back while first.example scrape is still pending, change domain to second.example, and scan
    await user.click(await screen.findByRole('button', { name: /^back$/i }));
    const domainField = await screen.findByLabelText(/website domain/i);
    await user.clear(domainField);
    await user.type(domainField, 'second.example');
    await user.click(screen.getByRole('button', { name: /scan website/i }));

    expect(await screen.findByText('Second Site Home')).toBeInTheDocument();

    // Now resolve the older slow first.example scrape; it must NOT overwrite second.example preview/drafts
    act(() => {
      resolveFirstScrape?.(
        jsonResponse({
          root_url: 'https://first.example',
          blocked: false,
          discovered_urls: ['https://first.example/old-page'],
          pages: [
            {
              url: 'https://first.example',
              title: 'Stale First Home',
              text: 'Stale first site text that should be ignored.',
              rendered_via_js: false,
            },
          ],
        }),
      );
    });
    await new Promise((resolve) => setTimeout(resolve, 25));

    expect(screen.getByText('Second Site Home')).toBeInTheDocument();
    expect(screen.queryByText('Stale First Home')).not.toBeInTheDocument();

    // Step 3 contains second.example seeded overview and key pages, not first.example
    await user.click(screen.getByRole('button', { name: /continue to context review/i }));
    const overview = await screen.findByLabelText(/business overview/i);
    expect(overview).toHaveValue('Second Site Home: Second site builds fast analytics.');
    expect(screen.getByText('https://second.example/features')).toBeInTheDocument();
    expect(screen.queryByText('https://first.example/old-page')).not.toBeInTheDocument();

    // Add third.example as a competitor, then go Back -> Back -> change domain to third.example
    await user.type(screen.getByLabelText(/competitor domain/i), 'third.example');
    await user.click(screen.getByRole('button', { name: /add competitor/i }));
    expect(await screen.findByText('third.example')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /^back$/i }));
    await user.click(await screen.findByRole('button', { name: /^back$/i }));

    const domainFieldAgain = await screen.findByLabelText(/website domain/i);
    await user.clear(domainFieldAgain);
    await user.type(domainFieldAgain, 'third.example');
    await user.click(screen.getByRole('button', { name: /scan website/i }));

    // third.example returns 404 -> non-blocking amber alert; old second.example overview & key pages cleared!
    expect(await screen.findByTestId('scrape-blocked-alert')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /continue to context review/i }));

    expect(await screen.findByLabelText(/business overview/i)).toHaveValue('');
    expect(screen.queryByText('https://second.example/features')).not.toBeInTheDocument();

    // Saving must reject the stale self-competitor BEFORE calling POST /api/v1/projects
    await user.click(screen.getByRole('button', { name: /save & finish/i }));
    expect(
      await screen.findByText(/project domain \(third\.example\) cannot be listed as a competitor/i),
    ).toBeInTheDocument();
    expect(createProjectCalls).toBe(0);
  });

  it('preserves unlisted country and language in Edit Project modal (e.g., RO / 2642 / ro)', async () => {
    const romaniaProject: Project = {
      id: '66666666-6666-4666-8666-666666666666',
      name: 'Romania Portal',
      brand_name: null,
      domain: 'portal.ro',
      default_country: 'RO',
      location_code: 2642,
      default_language: 'ro',
      archived_at: null,
      created_at: '2026-11-24T09:00:00Z',
      updated_at: '2026-11-24T09:00:00Z',
    };

    let patchPayload: unknown = null;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects') && (!init?.method || init.method === 'GET')) {
        return jsonResponse({ projects: [romaniaProject] });
      }
      if (url === `/api/v1/projects/${romaniaProject.id}` && init?.method === 'PATCH') {
        patchPayload = JSON.parse(String(init.body ?? '{}'));
        return jsonResponse({ project: { ...romaniaProject, name: 'Romania Portal Updated' } });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/projects']} />);

    const activeSection = await screen.findByTestId('active-projects-section');
    await within(activeSection).findByText('Romania Portal');
    await user.click(within(activeSection).getByRole('button', { name: /^edit$/i }));

    const dialog = await screen.findByRole('dialog', { name: /edit project/i });
    const countrySelect = within(dialog).getByLabelText(/country/i);
    const languageSelect = within(dialog).getByLabelText(/language/i);

    expect(countrySelect).toHaveValue('RO');
    expect(languageSelect).toHaveValue('ro');

    // Language select must NOT leak US fallback languages (en / es) for unlisted RO
    const langOptions = within(languageSelect)
      .getAllByRole('option')
      .map((opt) => (opt as HTMLOptionElement).value);
    expect(langOptions).toEqual(['ro']);

    const nameInput = within(dialog).getByLabelText(/^name$/i);
    await user.clear(nameInput);
    await user.type(nameInput, 'Romania Portal Updated');
    await user.click(within(dialog).getByRole('button', { name: /save changes/i }));

    await waitFor(() => {
      expect(patchPayload).toEqual({
        name: 'Romania Portal Updated',
        brand_name: null,
        domain: 'portal.ro',
        default_country: 'RO',
        location_code: 2642,
        default_language: 'ro',
      });
    });
  });

  it('shows a role="alert" error card with Retry on WorkspaceRedirect instead of redirecting to /onboarding on non-401 projects failure', async () => {
    let failProjects = true;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        if (failProjects) {
          return jsonResponse({ error: 'database temporarily unavailable', code: 'INTERNAL_ERROR' }, 500);
        }
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/']} />);

    const alertCard = await screen.findByTestId('workspace-projects-error');
    expect(alertCard).toHaveAttribute('role', 'alert');
    expect(alertCard).toHaveTextContent(/database temporarily unavailable/i);
    expect(screen.queryByRole('heading', { name: /set up your project/i })).not.toBeInTheDocument();

    // Retrying after the server recovers redirects to the active project context route
    failProjects = false;
    await user.click(within(alertCard).getByRole('button', { name: /^retry$/i }));

    expect(await screen.findByTestId('project-context-route')).toHaveTextContent(acmeProject.id);
  });

  it('shows a role="alert" error banner with Retry on ProjectsPage instead of "No active projects." on non-401 error', async () => {
    let failProjects = true;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        if (failProjects) {
          return jsonResponse({ error: 'backend timeout', code: 'INTERNAL_ERROR' }, 503);
        }
        return jsonResponse({ projects: [acmeProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/projects']} />);

    const errorBanner = await screen.findByTestId('projects-load-error');
    expect(errorBanner).toHaveAttribute('role', 'alert');
    expect(errorBanner).toHaveTextContent(/backend timeout/i);
    expect(screen.queryByText('No active projects.')).not.toBeInTheDocument();

    failProjects = false;
    await user.click(within(errorBanner).getByRole('button', { name: /^retry$/i }));

    const activeSection = await screen.findByTestId('active-projects-section');
    expect(await within(activeSection).findByText('Acme')).toBeInTheDocument();
  });

  it('truncates OnboardingWizardPage Step 2 (500-rune excerpt) and Step 3 (4,000-rune overview) on clean Unicode word boundaries without splitting astral code points', async () => {
    // Direct unit checks on truncateRunesAtWordBoundary
    const loneSurrogatePattern =
      /(?:^|[^\uD800-\uDBFF])[\uDC00-\uDFFF]|[\uD800-\uDBFF](?![\uDC00-\uDFFF])/;
    const astral = '\u{10400}'; // Deseret astral code point (2 UTF-16 code units, 1 rune)
    const boundaryInput = `${astral.repeat(3)} alpha beta gamma delta`;
    // 3 astral runes + ' alpha beta' = 14 runes; maxRunes=16 lands mid-'gamma' -> backs up to 'beta'
    const truncated = truncateRunesAtWordBoundary(boundaryInput, 16);
    expect(truncated).toBe(`${astral.repeat(3)} alpha beta`);
    expect(Array.from(truncated).length).toBeLessThanOrEqual(16);
    expect(truncated).not.toMatch(loneSurrogatePattern);

    // Unbroken astral run exceeding maxRunes slices on exact code-point boundary (never half surrogate)
    const unbrokenAstral = astral.repeat(12);
    const slicedAstral = truncateRunesAtWordBoundary(unbrokenAstral, 5);
    expect(Array.from(slicedAstral)).toHaveLength(5);
    expect(slicedAstral).toBe(astral.repeat(5));
    expect(slicedAstral).not.toMatch(loneSurrogatePattern);

    // 4,000-rune boundary check cuts cleanly before a word spanning rune 4,000
    const longPrefix = `${'strategy '.repeat(443)}endword`; // 3987 + 7 = 3994 runes
    const over4000 = `${longPrefix} midboundarytoken trailing`;
    const cut4000 = truncateRunesAtWordBoundary(over4000, 4000);
    expect(Array.from(cut4000).length).toBeLessThanOrEqual(4000);
    expect(cut4000.endsWith('endword')).toBe(true);
    expect(cut4000).not.toContain('midboundary');

    // Craft a long Step 2 page body where index 500 lands inside the word "unbrokenwordmarker"
    const prefix492 = `${astral.repeat(4)} ${'seo '.repeat(121)}${'x'.repeat(3)}`; // 4 + 1 + 484 + 3 = 492 runes
    const page1Text = `${prefix492} unbrokenwordmarker trailing copy after boundary.`;
    expect(Array.from(page1Text.slice(0, 500)).length).toBeLessThanOrEqual(500);

    // Craft 5 pages each ~1,000 runes so combined draft exceeds 4,000 runes if untruncated,
    // plus verify per-page 500-rune excerpt and overall 4,000-rune overview cut cleanly.
    const longFillerWord = 'architecture ';
    const filler1200 = `${astral.repeat(2)} ${longFillerWord.repeat(95)}finalboundaryword end.`;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      if (url === '/api/v1/session') {
        return jsonResponse({ authenticated: true });
      }
      if (url === '/api/v1/health') {
        return jsonResponse(sampleHealth);
      }
      if (url.startsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [defaultUnconfiguredProject] });
      }
      if (url.startsWith('/api/v1/jobs')) {
        return jsonResponse({ jobs: [], total: 0 });
      }
      if (url === '/api/v1/scrape/onboarding' && init?.method === 'POST') {
        return jsonResponse({
          root_url: 'https://unicode.example',
          blocked: false,
          discovered_urls: ['https://unicode.example'],
          pages: [
            {
              url: 'https://unicode.example',
              title: 'Unicode Home',
              text: page1Text,
              rendered_via_js: false,
            },
            {
              url: 'https://unicode.example/p2',
              title: 'Page Two',
              text: filler1200,
              rendered_via_js: false,
            },
            {
              url: 'https://unicode.example/p3',
              title: 'Page Three',
              text: filler1200,
              rendered_via_js: false,
            },
            {
              url: 'https://unicode.example/p4',
              title: 'Page Four',
              text: filler1200,
              rendered_via_js: false,
            },
            {
              url: 'https://unicode.example/p5',
              title: 'Page Five',
              text: filler1200,
              rendered_via_js: false,
            },
          ],
        });
      }
      return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    const user = userEvent.setup();
    render(<App initialEntries={['/onboarding']} />);

    await user.type(await screen.findByLabelText(/project name/i), 'Unicode Site');
    await user.type(screen.getByLabelText(/website domain/i), 'unicode.example');
    await user.click(screen.getByRole('button', { name: /scan website/i }));

    const cards = await screen.findAllByTestId('scraped-page-card');
    expect(cards).toHaveLength(5);

    // Step 2 excerpt cuts cleanly at 500 runes without slicing "unbrokenwordmarker" mid-word
    const firstExcerpt = within(cards[0]!).getByTestId('scraped-page-excerpt');
    const excerptText = firstExcerpt.textContent ?? '';
    expect(Array.from(excerptText).length).toBeLessThanOrEqual(500);
    expect(excerptText).not.toContain('unbrokenword');
    expect(excerptText.endsWith('xxx')).toBe(true);

    // Step 3 business overview uses word-boundary 500-rune excerpts and caps cleanly at <= 4,000 runes
    await user.click(screen.getByRole('button', { name: /continue to context review/i }));
    const overviewInput = await screen.findByLabelText(/business overview/i);
    const overviewVal = (overviewInput as HTMLTextAreaElement).value;
    expect(Array.from(overviewVal).length).toBeLessThanOrEqual(4000);
    expect(overviewVal).toContain('Unicode Home:');
    expect(overviewVal).not.toContain('unbrokenword');
  });
});
