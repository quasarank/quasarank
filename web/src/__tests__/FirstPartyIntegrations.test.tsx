import '@testing-library/jest-dom/vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import {
  GoogleOAuthStartSchema,
  GoogleStatusSchema,
  GscBoundSiteSchema,
  GscSitesSchema,
  INDEXNOW_VERIFICATION_STATES,
  IndexNowEnsureKeySchema,
  IndexNowKeySchema,
  IndexNowVerifySchema,
} from '../features/first-party/api';
import { SITE_PICKER_INTENT_KEY, googleConsentNavigator } from '../features/first-party/oauthReturn';
import { searchForTab } from '../features/first-party/SearchPerformancePage';
import {
  JobsListResponseSchema,
  ProjectsListResponseSchema,
  SessionResponseSchema,
  type Project,
} from '../lib/api';
import { errorRoute, mockApiRoutes, okRoute, type ApiRoute } from '../test/api-fixtures';
import type { z } from 'zod';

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

const betaProject: Project = {
  id: '33333333-3333-4333-8333-333333333333',
  name: 'Beta Analytics',
  brand_name: 'Beta SaaS',
  domain: 'beta.example.org',
  default_country: 'GB',
  location_code: 2826,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:10:00Z',
  updated_at: '2026-11-24T10:10:00Z',
};

const INDEXNOW_KEY = '0123456789abcdef0123456789abcdef';
const SITE_URL = 'sc-domain:acme.example.com';
const EXCLUDED_HOSTING_VENDORS = ['Cloud' + 'flare', 'Shop' + 'ify', 'Square' + 'space', 'Wi' + 'x'];

type GoogleStatus = z.input<typeof GoogleStatusSchema>;

function googleStatus(gsc: Partial<GoogleStatus['gsc']> = {}, oauthConfigured = true): GoogleStatus {
  return {
    oauth_configured: oauthConfigured,
    gsc: {
      connected: false,
      auth_status: null,
      site_url: null,
      account_email: null,
      last_error_code: null,
      ...gsc,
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
}

const connectedActive = googleStatus({
  connected: true,
  auth_status: 'active',
  site_url: SITE_URL,
  account_email: 'owner@acme.example.com',
});

function base(projectId: string): string {
  return `/api/v1/projects/${projectId}`;
}

function shellRoutes(extra: ApiRoute[], projects: Project[] = [acmeProject, betaProject]): ApiRoute[] {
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
      body: { projects },
    }),
    okRoute({
      method: 'GET',
      path: '/api/v1/jobs',
      schema: JobsListResponseSchema,
      body: { jobs: [], total: 0 },
    }),
    ...extra,
  ];
}

function statusRoute(project: Project, body: GoogleStatus, once = false): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${base(project.id)}/google/status`,
    once,
    schema: GoogleStatusSchema,
    body,
  });
}

function indexNowKeyRoute(project: Project, key: string | null): ApiRoute {
  return okRoute({
    method: 'GET',
    path: `${base(project.id)}/indexnow`,
    schema: IndexNowKeySchema,
    body: { domain: project.domain ?? '', key },
  });
}

function integrationsPath(project: Project, search = ''): string {
  return `/projects/${project.id}/integrations${search}`;
}

describe('first-party integrations (nav, banners, OAuth return, IndexNow)', () => {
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

  it('renders Search Performance and Integrations nav and preserves views on project switch', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, connectedActive),
        statusRoute(betaProject, googleStatus()),
        indexNowKeyRoute(acmeProject, null),
        indexNowKeyRoute(betaProject, null),
      ]),
    );
    const user = userEvent.setup();

    const first = render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    const nav = await screen.findByRole('navigation', { name: /workspace navigation/i });
    await waitFor(() => {
      expect(within(nav).getByRole('link', { name: 'Search Performance' })).toHaveAttribute(
        'href',
        `/projects/${acmeProject.id}/search-performance`,
      );
    });
    expect(within(nav).getByRole('link', { name: 'Integrations' })).toHaveAttribute(
      'href',
      `/projects/${acmeProject.id}/integrations`,
    );
    expect(within(nav).queryByRole('link', { name: /settings/i })).toBeNull();
    for (const link of within(nav).getAllByRole('link')) {
      expect(link.textContent ?? '').not.toMatch(/settings/i);
    }

    expect(await screen.findByTestId('integrations-page')).toHaveAttribute(
      'data-project-id',
      acmeProject.id,
    );
    expect(
      within(screen.getByTestId('integrations-page')).getByRole('link', { name: 'Manage embeds' }),
    ).toHaveAttribute('href', `/projects/${acmeProject.id}/embeds`);
    const switcher = screen.getByTestId('project-switcher');
    await waitFor(() => expect(switcher).not.toBeDisabled());
    await user.selectOptions(switcher, betaProject.id);
    await waitFor(() => {
      expect(screen.getByTestId('integrations-page')).toHaveAttribute(
        'data-project-id',
        betaProject.id,
      );
    });
    first.unmount();

    render(
      <App initialEntries={[`/projects/${acmeProject.id}/search-performance?tab=inspect`]} />,
    );
    expect(await screen.findByRole('tab', { name: 'URL Inspection' })).toHaveAttribute(
      'aria-selected',
      'true',
    );
    const secondSwitcher = screen.getByTestId('project-switcher');
    await waitFor(() => expect(secondSwitcher).not.toBeDisabled());
    await user.selectOptions(secondSwitcher, betaProject.id);
    await waitFor(() => {
      expect(screen.getByTestId('search-performance-page')).toHaveAttribute(
        'data-project-id',
        betaProject.id,
      );
    });
    expect(screen.getByRole('tab', { name: 'URL Inspection' })).toHaveAttribute(
      'aria-selected',
      'true',
    );
    api.assertPositiveCallBudget();
  });

  it('shows setup guidance linking to /status when oauth_configured is false', async () => {
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, googleStatus({}, false)),
        indexNowKeyRoute(acmeProject, null),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    const banner = await screen.findByTestId('google-config-missing-banner');
    expect(banner).toHaveTextContent('QUASARANK_GOOGLE_OAUTH_CLIENT_ID');
    expect(banner).toHaveTextContent('QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET');
    expect(within(banner).getByRole('link', { name: /system status/i })).toHaveAttribute(
      'href',
      '/status',
    );

    const connect = screen.getByRole('button', { name: /connect google search console/i });
    expect(connect).toBeDisabled();
    await user.click(connect);
    expect(api.calls('POST', `${base(acmeProject.id)}/google/oauth/start`)).toBe(0);
    api.assertPositiveCallBudget();
  });

  it('renders reconnect banner on 424 without opening UnlockModal', async () => {
    const authorizationUrl = 'https://accounts.example.com/o/oauth2/auth?state=fixture-state';
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, connectedActive),
        indexNowKeyRoute(acmeProject, null),
        errorRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/gsc/sites`,
          status: 424,
          error: { error: 'Google connection requires reconnect', code: 'REQUIRES_RECONNECT' },
        }),
        okRoute({
          method: 'POST',
          path: `${base(acmeProject.id)}/google/oauth/start`,
          schema: GoogleOAuthStartSchema,
          body: {
            authorization_url: authorizationUrl,
            redirect_uri: 'http://127.0.0.1:7810/api/v1/oauth/google/callback',
            state_expires_at: '2026-12-02T10:10:00Z',
          },
        }),
      ]),
    );
    const openConsent = vi.spyOn(googleConsentNavigator, 'open').mockImplementation(() => undefined);
    const user = userEvent.setup();

    render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    await user.click(await screen.findByRole('button', { name: 'Change site' }));
    const banner = await screen.findByTestId('google-reconnect-banner');
    expect(banner).toHaveTextContent(/reconnect/i);
    expect(screen.queryByRole('dialog', { name: /unlock local session/i })).toBeNull();

    await user.click(within(banner).getByRole('button', { name: 'Reconnect Google' }));
    await waitFor(() => expect(openConsent).toHaveBeenCalledWith(authorizationUrl));
    const start = api
      .requests()
      .find((request) => request.method === 'POST' && request.url.endsWith('/google/oauth/start'));
    expect(start?.body).toEqual({
      provider: 'gsc',
      return_path: `/projects/${acmeProject.id}/integrations`,
    });
    expect(screen.queryByRole('dialog', { name: /unlock local session/i })).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('renders api_disabled banner naming the API with Retry and no Reconnect', async () => {
    const apiDisabled = googleStatus({
      connected: true,
      auth_status: 'api_disabled',
      site_url: SITE_URL,
      account_email: 'owner@acme.example.com',
      last_error_code: 'SERVICE_DISABLED',
    });
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, apiDisabled, true),
        statusRoute(acmeProject, connectedActive),
        indexNowKeyRoute(acmeProject, null),
        okRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/gsc/sites`,
          search: '?refresh=true',
          schema: GscSitesSchema,
          body: {
            sites: [{ site_url: SITE_URL, permission_level: 'siteOwner', is_selected: true }],
            selected_site_url: SITE_URL,
            cached: false,
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    const banner = await screen.findByTestId('google-api-disabled-banner');
    expect(banner).toHaveTextContent('Google Search Console API');
    expect(within(banner).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /reconnect/i })).toBeNull();
    expect(screen.queryByTestId('google-reconnect-banner')).toBeNull();

    await user.click(within(banner).getByRole('button', { name: 'Retry' }));
    await waitFor(() => {
      expect(api.calls('GET', `${base(acmeProject.id)}/gsc/sites`, '?refresh=true')).toBe(1);
    });
    await waitFor(() => expect(screen.queryByTestId('google-api-disabled-banner')).toBeNull());
    expect(screen.queryByRole('button', { name: /reconnect/i })).toBeNull();
    api.assertPositiveCallBudget();
  });

  it('strips google_link params synchronously and auto-opens the site picker', async () => {
    const freshlyConnected = googleStatus({
      connected: true,
      auth_status: 'active',
      account_email: 'owner@acme.example.com',
    });
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, freshlyConnected, true),
        statusRoute(acmeProject, connectedActive),
        indexNowKeyRoute(acmeProject, null),
        okRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/gsc/sites`,
          schema: GscSitesSchema,
          body: {
            sites: [
              { site_url: SITE_URL, permission_level: 'siteOwner', is_selected: false },
              {
                site_url: 'https://docs.acme.example.com/',
                permission_level: 'siteUnverifiedUser',
                is_selected: false,
              },
            ],
            selected_site_url: null,
            cached: false,
          },
        }),
        okRoute({
          method: 'PUT',
          path: `${base(acmeProject.id)}/gsc/site`,
          schema: GscBoundSiteSchema,
          body: {
            site_url: SITE_URL,
            permission_level: 'siteOwner',
            account_email: 'owner@acme.example.com',
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    sessionStorage.setItem(SITE_PICKER_INTENT_KEY, acmeProject.id);
    const connectedPath = integrationsPath(
      acmeProject,
      '?google_link=gsc&status=connected&keep=1',
    );
    window.history.replaceState(null, '', connectedPath);
    const replaceState = vi.spyOn(window.history, 'replaceState');

    render(<App initialEntries={[connectedPath]} />);

    // Synchronous: no await between render() and these assertions.
    expect(replaceState).toHaveBeenCalled();
    const stripped = new URLSearchParams(window.location.search);
    for (const key of ['google_link', 'google_link_error', 'status', 'error']) {
      expect(stripped.has(key)).toBe(false);
    }
    expect(stripped.get('keep')).toBe('1');
    expect(sessionStorage.getItem(SITE_PICKER_INTENT_KEY)).toBeNull();

    const picker = await screen.findByRole('region', { name: /search console site picker/i });
    expect(
      await within(picker).findByRole('radio', { name: /docs\.acme\.example\.com/ }),
    ).toBeDisabled();
    await user.click(within(picker).getByRole('radio', { name: new RegExp(SITE_URL) }));
    await user.click(within(picker).getByRole('button', { name: 'Use this site' }));
    await waitFor(() => expect(api.calls('PUT', `${base(acmeProject.id)}/gsc/site`)).toBe(1));
    const bind = api.requests().find((request) => request.method === 'PUT');
    expect(bind?.body).toEqual({ site_url: SITE_URL });
    expect(screen.getAllByTestId('google-link-toast')).toHaveLength(1);
    cleanup();

    const errorPath = integrationsPath(acmeProject, '?google_link_error=gsc&error=access_denied');
    sessionStorage.setItem(SITE_PICKER_INTENT_KEY, acmeProject.id);
    window.history.replaceState(null, '', errorPath);
    render(<App initialEntries={[errorPath]} />);
    expect(window.location.search).toBe('');
    // A failed return still clears the intent, but never opens the picker.
    expect(sessionStorage.getItem(SITE_PICKER_INTENT_KEY)).toBeNull();

    const toasts = await screen.findAllByTestId('google-link-toast');
    expect(toasts).toHaveLength(1);
    expect(toasts[0]).toHaveTextContent(/cancel|denied/i);
    await screen.findByTestId('google-gsc-card');
    expect(screen.queryByRole('region', { name: /search console site picker/i })).toBeNull();
    expect(api.calls('GET', `${base(acmeProject.id)}/gsc/sites`)).toBe(1);
  });

  it('IndexNow card creates a key, verifies seven badges, and never mentions excluded hosting vendors', async () => {
    const hosts = INDEXNOW_VERIFICATION_STATES.map((state, index) => {
      const host = index === 0 ? 'acme.example.com' : `h${index}.acme.example.com`;
      return {
        host,
        status: state,
        url: `https://${host}/${INDEXNOW_KEY}.txt`,
        remediation: state === 'found' ? undefined : `Fix the key file on https://${host}.`,
      };
    });
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, googleStatus()),
        indexNowKeyRoute(acmeProject, null),
        okRoute({
          method: 'POST',
          path: `${base(acmeProject.id)}/indexnow/key`,
          schema: IndexNowEnsureKeySchema,
          body: { domain: 'acme.example.com', key: INDEXNOW_KEY, created: true },
        }),
        okRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/indexnow/verify`,
          once: true,
          schema: IndexNowVerifySchema,
          body: { domain: 'acme.example.com', key: INDEXNOW_KEY, hosts },
        }),
        okRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/indexnow/verify`,
          schema: IndexNowVerifySchema,
          body: {
            domain: 'acme.example.com',
            key: INDEXNOW_KEY,
            hosts: [
              {
                host: 'acme.example.com',
                status: 'found',
                url: `https://acme.example.com/${INDEXNOW_KEY}.txt`,
              },
              {
                host: 'www.acme.example.com',
                status: 'found',
                url: `https://www.acme.example.com/${INDEXNOW_KEY}.txt`,
              },
            ],
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    const card = await screen.findByRole('region', { name: 'IndexNow' });
    await user.click(await within(card).findByRole('button', { name: 'Create key' }));
    expect(await within(card).findByText(INDEXNOW_KEY)).toBeInTheDocument();
    expect(api.calls('POST', `${base(acmeProject.id)}/indexnow/key`)).toBe(1);

    const instructionsToggle = within(card).getByRole('button', { name: /hosting instructions/i });
    expect(instructionsToggle).toHaveAttribute('aria-expanded', 'true');

    await user.click(within(card).getByRole('button', { name: 'Check key file' }));
    const badges = await within(card).findAllByTestId('indexnow-state-badge');
    expect(badges).toHaveLength(7);
    expect(badges.map((badge) => badge.getAttribute('data-state'))).toEqual([
      'found',
      'missing',
      'wrong_content',
      'moved',
      'redirects',
      'unreachable',
      'unknown',
    ]);
    expect(within(card).getAllByRole('button', { name: 'Check Again' })).toHaveLength(7);

    const visibleText = (document.body.textContent ?? '').toLowerCase();
    for (const vendor of EXCLUDED_HOSTING_VENDORS) {
      expect(visibleText).not.toContain(vendor.toLowerCase());
    }

    const firstCheckAgain = within(card).getAllByRole('button', { name: 'Check Again' })[0];
    expect(firstCheckAgain).toBeDefined();
    await user.click(firstCheckAgain as HTMLElement);
    await waitFor(() => {
      expect(within(card).getAllByTestId('indexnow-state-badge')).toHaveLength(2);
    });
    expect(instructionsToggle).toHaveAttribute('aria-expanded', 'false');
    expect(api.calls('GET', `${base(acmeProject.id)}/indexnow/verify`)).toBe(2);
    api.assertPositiveCallBudget();
  });

  it('hides a moved apex or www host when its sibling is found and collapses the instructions', async () => {
    const keyFile = (host: string) => `https://${host}/${INDEXNOW_KEY}.txt`;
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, googleStatus()),
        indexNowKeyRoute(acmeProject, INDEXNOW_KEY),
        okRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/indexnow/verify`,
          once: true,
          schema: IndexNowVerifySchema,
          body: {
            domain: 'acme.example.com',
            key: INDEXNOW_KEY,
            hosts: [
              {
                host: 'acme.example.com',
                status: 'moved',
                url: keyFile('acme.example.com'),
                remediation: 'The key file on https://acme.example.com redirects.',
              },
              { host: 'www.acme.example.com', status: 'found', url: keyFile('www.acme.example.com') },
            ],
          },
        }),
        okRoute({
          method: 'GET',
          path: `${base(acmeProject.id)}/indexnow/verify`,
          schema: IndexNowVerifySchema,
          body: {
            domain: 'acme.example.com',
            key: INDEXNOW_KEY,
            hosts: [
              { host: 'acme.example.com', status: 'found', url: keyFile('acme.example.com') },
              {
                host: 'www.acme.example.com',
                status: 'moved',
                url: keyFile('www.acme.example.com'),
                remediation: 'The key file on https://www.acme.example.com redirects.',
              },
            ],
          },
        }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    const card = await screen.findByRole('region', { name: 'IndexNow' });
    await user.click(await within(card).findByRole('button', { name: 'Check key file' }));
    const results = await within(card).findByRole('list', { name: /key file checks/i });
    await waitFor(() => expect(within(results).getAllByTestId('indexnow-state-badge')).toHaveLength(1));
    expect(within(results).getByTestId('indexnow-state-badge')).toHaveAttribute('data-state', 'found');
    expect(within(results).getByText('www.acme.example.com')).toBeInTheDocument();
    expect(within(results).queryByText('acme.example.com')).toBeNull();
    expect(within(card).getByRole('button', { name: /hosting instructions/i })).toHaveAttribute(
      'aria-expanded',
      'false',
    );

    await user.click(within(results).getByRole('button', { name: 'Check Again' }));
    await waitFor(() => expect(api.calls('GET', `${base(acmeProject.id)}/indexnow/verify`)).toBe(2));
    await waitFor(() => expect(within(results).queryByText('www.acme.example.com')).toBeNull());
    expect(within(results).getAllByTestId('indexnow-state-badge')).toHaveLength(1);
    expect(within(results).getByText('acme.example.com')).toBeInTheDocument();
    expect(within(card).getByRole('button', { name: /hosting instructions/i })).toHaveAttribute(
      'aria-expanded',
      'false',
    );
    api.assertPositiveCallBudget();
  });

  it('refreshes the site list on every Refresh click without forcing refresh on later opens', async () => {
    const sitesBody = {
      sites: [{ site_url: SITE_URL, permission_level: 'siteOwner', is_selected: true }],
      selected_site_url: SITE_URL,
      cached: false,
    };
    const sitesPath = `${base(acmeProject.id)}/gsc/sites`;
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(acmeProject, connectedActive),
        indexNowKeyRoute(acmeProject, null),
        okRoute({
          method: 'GET',
          path: sitesPath,
          search: '?refresh=true',
          schema: GscSitesSchema,
          body: sitesBody,
        }),
        okRoute({ method: 'GET', path: sitesPath, search: '', schema: GscSitesSchema, body: sitesBody }),
      ]),
    );
    const user = userEvent.setup();

    render(<App initialEntries={[integrationsPath(acmeProject)]} />);

    await user.click(await screen.findByRole('button', { name: 'Change site' }));
    let picker = await screen.findByRole('region', { name: /search console site picker/i });
    await within(picker).findByRole('radio', { name: new RegExp(SITE_URL) });
    expect(api.calls('GET', sitesPath, '')).toBe(1);

    const refresh = within(picker).getByRole('button', { name: 'Refresh list' });
    await user.click(refresh);
    await waitFor(() => expect(api.calls('GET', sitesPath, '?refresh=true')).toBe(1));
    await waitFor(() => expect(refresh).not.toBeDisabled());
    await user.click(refresh);
    await waitFor(() => expect(api.calls('GET', sitesPath, '?refresh=true')).toBe(2));
    await waitFor(() => expect(refresh).not.toBeDisabled());

    await user.click(within(picker).getByRole('button', { name: 'Cancel' }));
    await user.click(screen.getByRole('button', { name: 'Change site' }));
    picker = await screen.findByRole('region', { name: /search console site picker/i });
    await within(picker).findByRole('radio', { name: new RegExp(SITE_URL) });
    await waitFor(() => {
      expect(within(picker).getByRole('button', { name: 'Refresh list' })).not.toBeDisabled();
    });
    expect(api.calls('GET', sitesPath, '?refresh=true')).toBe(2);
    api.assertPositiveCallBudget();
  });

  it('surfaces reconnect and retry failures on Search Performance', async () => {
    const requiresReconnect = googleStatus({
      connected: true,
      auth_status: 'requires_reconnect',
      site_url: SITE_URL,
      account_email: 'owner@acme.example.com',
    });
    const apiDisabled = googleStatus({
      connected: true,
      auth_status: 'api_disabled',
      site_url: SITE_URL,
      account_email: 'owner@acme.example.com',
    });
    const api = mockApiRoutes(
      shellRoutes([
        statusRoute(betaProject, apiDisabled),
        statusRoute(acmeProject, requiresReconnect),
        errorRoute({
          method: 'POST',
          path: `${base(acmeProject.id)}/google/oauth/start`,
          once: true,
          status: 500,
          error: { error: 'internal server error', code: 'INTERNAL_ERROR' },
        }),
        okRoute({
          method: 'POST',
          path: `${base(acmeProject.id)}/google/oauth/start`,
          schema: GoogleOAuthStartSchema,
          body: {
            authorization_url: 'javascript:alert(1)',
            redirect_uri: 'http://127.0.0.1:7810/api/v1/oauth/google/callback',
            state_expires_at: '2026-12-02T10:10:00Z',
          },
        }),
        errorRoute({
          method: 'GET',
          path: `${base(betaProject.id)}/gsc/sites`,
          search: '?refresh=true',
          status: 502,
          error: {
            error: 'Google could not be reached or returned a server error. Retry shortly.',
            code: 'TRANSIENT_ERROR',
            retryable: true,
          },
        }),
      ]),
    );
    const openConsent = vi.spyOn(googleConsentNavigator, 'open').mockImplementation(() => undefined);
    const user = userEvent.setup();

    const first = render(
      <App initialEntries={[`/projects/${acmeProject.id}/search-performance?tab=gsc`]} />,
    );
    const reconnect = await screen.findByTestId('google-reconnect-banner');
    await user.click(within(reconnect).getByRole('button', { name: 'Reconnect Google' }));
    expect(await screen.findByText(/INTERNAL_ERROR/)).toBeInTheDocument();
    await user.click(within(reconnect).getByRole('button', { name: 'Reconnect Google' }));
    expect(await screen.findByText(/invalid Google consent URL/i)).toBeInTheDocument();
    expect(openConsent).not.toHaveBeenCalled();
    expect(screen.queryByRole('dialog', { name: /unlock local session/i })).toBeNull();
    first.unmount();

    render(<App initialEntries={[`/projects/${betaProject.id}/search-performance?tab=gsc`]} />);
    const disabled = await screen.findByTestId('google-api-disabled-banner');
    await user.click(within(disabled).getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText(/TRANSIENT_ERROR/)).toBeInTheDocument();
    expect(api.calls('GET', `${base(betaProject.id)}/gsc/sites`, '?refresh=true')).toBe(1);
    api.assertPositiveCallBudget();
  });

  it('keeps unrelated status and error params on a tab change', () => {
    expect(searchForTab('?tab=gsc&status=open&error=none', 'inspect')).toBe(
      '?tab=inspect&status=open&error=none',
    );
    expect(searchForTab('?google_link=gsc&status=connected&keep=1', 'indexnow')).toBe(
      '?keep=1&tab=indexnow',
    );
    expect(searchForTab('', 'opportunities')).toBe('?tab=opportunities');
  });
});
