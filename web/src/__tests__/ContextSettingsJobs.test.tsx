import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import type { JobDetail, JobStep, Project, ProjectContext, Schedule } from '../lib/api';
import { JobsSchedulesPage } from '../pages/JobsSchedulesPage';
import { ProjectContextPage } from '../pages/ProjectContextPage';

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

function createInitialContext(): ProjectContext {
  return {
    brand_name: 'Acme Inc',
    sections: [
      {
        key: 'business_overview',
        content: 'Acme builds local-first SEO engineering tools.',
        updated_at: '2026-11-24T10:00:00Z',
        updated_by: 'user',
      },
      {
        key: 'positioning',
        content: 'Fast, single-binary SEO workbench without cloud lock-in.',
        updated_at: '2026-11-24T10:15:00Z',
        updated_by: 'cli',
      },
    ],
    missing_sections: ['current_goal', 'writing_preferences'],
    custom_sections: [
      {
        slug: 'brand-voice',
        title: 'Brand Voice',
        content: 'Direct, technical, evidence-backed tone.',
        updated_at: '2026-11-24T10:20:00Z',
        updated_by: 'user',
      },
    ],
    competitors: [
      {
        id: 'comp-1',
        domain: 'rival.io',
        name: 'Rival SEO',
        notes: 'Strong enterprise reporting',
        updated_at: '2026-11-24T10:25:00Z',
        updated_by: 'user',
      },
    ],
    key_pages: [
      {
        id: 'kp-1',
        url: 'https://acme.com/guides/technical-seo',
        role: 'hub',
        topic: 'Technical SEO',
        notes: 'Primary pillar guide',
        updated_at: '2026-11-24T10:30:00Z',
        updated_by: 'user',
      },
      {
        id: 'kp-2',
        url: 'https://acme.com/pricing',
        role: 'money',
        topic: 'Plans',
        notes: 'High-intent conversion page',
        updated_at: '2026-11-24T10:31:00Z',
        updated_by: 'sam',
      },
    ],
    research_log: [
      {
        id: 'log-1',
        entry_date: '2026-11-24',
        summary: 'Audited top 20 commercial keywords in US market.',
        created_by: 'user',
        created_at: '2026-11-24T10:40:00Z',
      },
    ],
  };
}

describe('ProjectContextPage and JobsSchedulesPage', () => {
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

  it('exports both page components', () => {
    expect(typeof ProjectContextPage).toBe('function');
    expect(typeof JobsSchedulesPage).toBe('function');
  });

  describe('ProjectContextPage', () => {
    it('renders 4 canonical cards in order, live rune counters, key page role badges, research log append, batch rejection preserving drafts, and Markdown digest dialog', async () => {
      let currentContext = createInitialContext();
      let patchCallCount = 0;
      let lastResearchPatch: unknown = null;
      let markdownRequested = false;

      const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === 'string' ? input : input.toString();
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
        if (
          url === `/api/v1/projects/${acmeProject.id}/context?include_markdown=true` &&
          (!init?.method || init.method === 'GET')
        ) {
          markdownRequested = true;
          return jsonResponse({
            context: currentContext,
            markdown: '# Project context\n\n## Brand name\nAcme Inc\n\n## Business overview\nAcme builds local-first SEO engineering tools.',
          });
        }
        if (
          url === `/api/v1/projects/${acmeProject.id}/context` &&
          (!init?.method || init.method === 'GET')
        ) {
          return jsonResponse({ context: currentContext });
        }
        if (
          url === `/api/v1/projects/${acmeProject.id}/context` &&
          init?.method === 'PATCH'
        ) {
          patchCallCount += 1;
          const body = JSON.parse(String(init.body ?? '{}')) as {
            updates: Array<{ op: string; summary?: string; content?: string; section?: string }>;
          };
          const firstOp = body.updates[0];
          if (firstOp?.op === 'append_research_log' && firstOp.summary) {
            lastResearchPatch = body;
            currentContext = {
              ...currentContext,
              research_log: [
                {
                  id: 'log-2',
                  entry_date: '2026-11-24',
                  summary: firstOp.summary,
                  created_by: 'user',
                  created_at: '2026-11-24T11:00:00Z',
                },
                ...currentContext.research_log,
              ],
            };
            return jsonResponse({ context: currentContext });
          }
          if (firstOp?.op === 'set_section') {
            return jsonResponse(
              {
                error:
                  'updates[0] was rejected (nothing in this batch was applied): Sections are capped at 4000 characters.',
                code: 'VALIDATION_ERROR',
              },
              400,
            );
          }
          return jsonResponse({ context: currentContext });
        }
        return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
      });
      vi.stubGlobal('fetch', fetchMock);

      const user = userEvent.setup();
      render(<App initialEntries={[`/projects/${acmeProject.id}/context`]} />);

      // Verify 4 canonical cards render in exact canonical order
      const canonicalCards = await screen.findAllByTestId(/^canonical-section-/);
      expect(canonicalCards.map((el) => el.getAttribute('data-testid'))).toEqual([
        'canonical-section-business_overview',
        'canonical-section-current_goal',
        'canonical-section-positioning',
        'canonical-section-writing_preferences',
      ]);

      expect(within(canonicalCards[0]!).getByText('Business overview')).toBeInTheDocument();
      expect(within(canonicalCards[1]!).getByText('Current goal')).toBeInTheDocument();
      expect(within(canonicalCards[1]!).getByText('Missing')).toBeInTheDocument();
      expect(within(canonicalCards[2]!).getByText('Positioning')).toBeInTheDocument();
      expect(within(canonicalCards[3]!).getByText('Writing preferences')).toBeInTheDocument();
      expect(within(canonicalCards[3]!).getByText('Missing')).toBeInTheDocument();

      // Verify Key Pages role badges (hub and money) and Competitors cap
      expect(screen.getByTestId('competitors-cap')).toHaveTextContent('1 / 100');
      expect(screen.getByTestId('key-pages-cap')).toHaveTextContent('2 / 100');
      expect(screen.getByText('rival.io')).toBeInTheDocument();
      expect(screen.getByTestId('key-page-role-hub')).toHaveTextContent('hub');
      expect(screen.getByTestId('key-page-role-money')).toHaveTextContent('money');

      // Append a research log entry via PATCH /api/v1/projects/:id/context
      const logInput = screen.getByLabelText(/log research finding/i);
      await user.type(logInput, 'Checked competitor backlink gaps for Q4.');
      await user.click(screen.getByRole('button', { name: /log research finding/i }));

      expect(
        await screen.findByText('Checked competitor backlink gaps for Q4.'),
      ).toBeInTheDocument();
      expect(lastResearchPatch).toEqual({
        updates: [
          {
            op: 'append_research_log',
            summary: 'Checked competitor backlink gaps for Q4.',
          },
        ],
      });

      // Live Unicode rune counter (surrogate pair counts as 1 rune, turns red above 4,000)
      const overviewTextarea = screen.getByLabelText(/business overview/i);
      const longSurrogateText = `${'\u{10400}'.repeat(5)}${'a'.repeat(3996)}`; // 4,001 runes, 4,006 UTF-16 units
      fireEvent.change(overviewTextarea, { target: { value: longSurrogateText } });

      const counter = screen.getByTestId('rune-counter-business_overview');
      expect(counter).toHaveTextContent('4,001 / 4,000');
      expect(counter.className).toMatch(/text-red-/);

      // Submit batch -> server rejects with 400 -> exact error in role="alert" AND draft preserved!
      await user.click(screen.getByRole('button', { name: /save changes/i }));

      const errorAlert = await screen.findByRole('alert');
      expect(errorAlert).toHaveTextContent(
        'updates[0] was rejected (nothing in this batch was applied): Sections are capped at 4000 characters.',
      );
      expect(overviewTextarea).toHaveValue(longSurrogateText);
      expect(patchCallCount).toBe(2);

      // Preview Markdown Digest Radix Dialog fetches ?include_markdown=true and renders # Project context
      await user.click(screen.getByRole('button', { name: /preview markdown digest/i }));
      const digestDialog = await screen.findByRole('dialog', {
        name: /project context markdown digest/i,
      });
      expect(await within(digestDialog).findByText(/# Project context/)).toBeInTheDocument();
      expect(markdownRequested).toBe(true);
      await user.click(within(digestDialog).getByRole('button', { name: /close/i }));

      // Custom section slug validation blocks invalid slugs and submits valid custom sections
      await user.click(screen.getByRole('button', { name: /add custom section/i }));
      const customDialog = await screen.findByRole('dialog', { name: /add custom section/i });
      await user.type(within(customDialog).getByLabelText(/^slug$/i), 'Bad_Slug!');
      await user.type(within(customDialog).getByLabelText(/^title$/i), 'Compliance');
      await user.type(within(customDialog).getByLabelText(/^content$/i), 'No unverified claims.');
      await user.click(within(customDialog).getByRole('button', { name: /create section/i }));
      expect(await within(customDialog).findByRole('alert')).toHaveTextContent(/lowercase letters/i);
    });

    it('isolates in-flight context mutations across project switches without corrupting Project B cache or drafts', async () => {
      const betaProject: Project = {
        id: '33333333-3333-4333-8333-333333333333',
        name: 'Beta',
        brand_name: 'Beta Corp',
        domain: 'beta.io',
        default_country: 'GB',
        location_code: 2826,
        default_language: 'en',
        archived_at: null,
        created_at: '2026-11-24T10:10:00Z',
        updated_at: '2026-11-24T10:10:00Z',
      };

      const acmeInitial: ProjectContext = {
        brand_name: 'Acme Inc',
        sections: [
          {
            key: 'business_overview',
            content: 'Acme initial overview.',
            updated_at: '2026-11-24T10:00:00Z',
            updated_by: 'user',
          },
        ],
        missing_sections: ['current_goal', 'positioning', 'writing_preferences'],
        custom_sections: [],
        competitors: [],
        key_pages: [],
        research_log: [],
      };

      const acmeSaved: ProjectContext = {
        ...acmeInitial,
        sections: [
          {
            key: 'business_overview',
            content: 'Acme updated overview.',
            updated_at: '2026-11-24T11:00:00Z',
            updated_by: 'user',
          },
        ],
      };

      const betaInitial: ProjectContext = {
        brand_name: 'Beta Corp',
        sections: [
          {
            key: 'business_overview',
            content: 'Beta initial overview.',
            updated_at: '2026-11-24T10:05:00Z',
            updated_by: 'user',
          },
        ],
        missing_sections: ['current_goal', 'positioning', 'writing_preferences'],
        custom_sections: [],
        competitors: [],
        key_pages: [],
        research_log: [],
      };

      let resolveAcmePatch: ((res: Response) => void) | null = null;
      const acmePatchPromise = new Promise<Response>((resolve) => {
        resolveAcmePatch = resolve;
      });
      let acmeGetCount = 0;

      const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === 'string' ? input : input.toString();
        if (url === '/api/v1/session') {
          return jsonResponse({ authenticated: true });
        }
        if (url === '/api/v1/health') {
          return jsonResponse(sampleHealth);
        }
        if (url.startsWith('/api/v1/projects') && !url.includes('/context')) {
          return jsonResponse({ projects: [acmeProject, betaProject] });
        }
        if (url.startsWith('/api/v1/jobs')) {
          return jsonResponse({ jobs: [], total: 0 });
        }
        if (
          url === `/api/v1/projects/${acmeProject.id}/context` &&
          (!init?.method || init.method === 'GET')
        ) {
          acmeGetCount += 1;
          if (acmeGetCount === 1) {
            return jsonResponse({ context: acmeInitial });
          }
          // Keep any background refetch pending so Project A must render from its updated cache.
          return new Promise<Response>(() => {});
        }
        if (
          url === `/api/v1/projects/${betaProject.id}/context` &&
          (!init?.method || init.method === 'GET')
        ) {
          return jsonResponse({ context: betaInitial });
        }
        if (
          url === `/api/v1/projects/${acmeProject.id}/context` &&
          init?.method === 'PATCH'
        ) {
          return acmePatchPromise;
        }
        return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
      });
      vi.stubGlobal('fetch', fetchMock);

      const user = userEvent.setup();
      render(<App initialEntries={[`/projects/${acmeProject.id}/context`]} />);

      // 1. Load Project A (Acme), edit overview, and start an in-flight PATCH save
      const overviewA = await screen.findByLabelText(/business overview/i);
      await waitFor(() => {
        expect(overviewA).toHaveValue('Acme initial overview.');
      });
      fireEvent.change(overviewA, { target: { value: 'Acme updated overview.' } });
      await user.click(screen.getByRole('button', { name: /save changes/i }));

      // 2. While Project A's PATCH is still in flight, switch to Project B (Beta)
      const switcher = screen.getByTestId('project-switcher');
      await user.selectOptions(switcher, betaProject.id);

      const overviewB = await screen.findByLabelText(/business overview/i);
      await waitFor(() => {
        expect(overviewB).toHaveValue('Beta initial overview.');
      });

      // Type an unsaved draft in Project B
      fireEvent.change(overviewB, { target: { value: 'Beta unsaved draft.' } });
      expect(overviewB).toHaveValue('Beta unsaved draft.');

      // 3. Now resolve Project A's in-flight PATCH; Project B's cache and draft must stay intact
      act(() => {
        resolveAcmePatch?.(jsonResponse({ context: acmeSaved }));
      });
      await new Promise((resolve) => setTimeout(resolve, 30));

      expect(screen.getByLabelText(/business overview/i)).toHaveValue('Beta unsaved draft.');
      expect(screen.queryByText('Project context saved.')).not.toBeInTheDocument();

      // Discarding Project B's draft reveals Project B's untouched cache (not Project A's response)
      await user.click(screen.getByRole('button', { name: /^discard$/i }));
      expect(screen.getByLabelText(/business overview/i)).toHaveValue('Beta initial overview.');

      // 4. Switch back to Project A; its updated value is immediately present in Project A's cache
      await user.selectOptions(switcher, acmeProject.id);
      await waitFor(() => {
        expect(screen.getByLabelText(/business overview/i)).toHaveValue('Acme updated overview.');
      });
    });
  });

  describe('JobsSchedulesPage', () => {
    it('updates live progress & completion via SSE, cancels job, inspects job_steps drawer, disables Delete on system_daily_maintenance, and runs cron tick', async () => {
      const runningJobId = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
      const failedJobId = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';

      let jobsList: JobDetail[] = [
        {
          id: runningJobId,
          project_id: acmeProject.id,
          schedule_id: null,
          job_type: 'site_audit',
          status: 'running',
          priority: 0,
          payload_json: { max_pages: 50 },
          checkpoint_json: { cursor: 'page-10' },
          progress_json: { phase: 'init', completed: 5, total: 50 },
          result_summary_json: null,
          error_code: null,
          error_message: null,
          lease_owner: 'worker-1',
          lease_expires_at: '2026-11-24T12:05:00Z',
          next_poll_at: null,
          attempt_count: 1,
          max_attempts: 3,
          cancel_requested_at: null,
          started_at: '2026-11-24T12:00:00Z',
          finished_at: null,
          created_at: '2026-11-24T12:00:00Z',
          updated_at: '2026-11-24T12:00:00Z',
        },
        {
          id: failedJobId,
          project_id: acmeProject.id,
          schedule_id: null,
          job_type: 'maintenance_prune',
          status: 'failed',
          priority: 0,
          payload_json: {},
          checkpoint_json: {},
          progress_json: {},
          result_summary_json: null,
          error_code: 'LEASE_EXPIRED',
          error_message: 'worker lease expired after max attempts',
          lease_owner: null,
          lease_expires_at: null,
          next_poll_at: null,
          attempt_count: 3,
          max_attempts: 3,
          cancel_requested_at: null,
          started_at: '2026-11-24T11:00:00Z',
          finished_at: '2026-11-24T11:02:00Z',
          created_at: '2026-11-24T11:00:00Z',
          updated_at: '2026-11-24T11:02:00Z',
        },
      ];

      const jobSteps: JobStep[] = [
        {
          id: 'step-1',
          job_id: runningJobId,
          step_key: 'fetch-sitemap',
          step_kind: 'general',
          status: 'completed',
          attempts: 1,
          max_retries: 2,
          output_json: { urls: 50 },
          error_message: null,
          started_at: '2026-11-24T12:00:01Z',
          finished_at: '2026-11-24T12:00:03Z',
        },
        {
          id: 'step-2',
          job_id: runningJobId,
          step_key: 'submit-paid-serp',
          step_kind: 'paid_submission',
          status: 'completed',
          attempts: 1,
          max_retries: 0,
          output_json: { task_id: 'dfs-99' },
          error_message: null,
          started_at: '2026-11-24T12:00:04Z',
          finished_at: '2026-11-24T12:00:05Z',
        },
      ];

      const schedules: Schedule[] = [
        {
          id: 'sched-sys',
          project_id: null,
          name: 'system_daily_maintenance',
          job_type: 'maintenance_prune',
          payload_json: {},
          schedule_kind: 'cron',
          cron_expr: '0 3 * * *',
          interval_seconds: null,
          timezone: 'UTC',
          enabled: true,
          misfire_policy: 'coalesce_one',
          next_run_at: '2026-11-25T03:00:00Z',
          last_run_at: '2026-11-24T03:00:00Z',
          last_job_id: null,
          last_skip_reason: null,
          created_at: '2026-11-20T00:00:00Z',
          updated_at: '2026-11-24T03:00:00Z',
        },
        {
          id: 'sched-custom',
          project_id: acmeProject.id,
          name: 'Weekly Audit',
          job_type: 'site_audit',
          payload_json: {},
          schedule_kind: 'interval',
          cron_expr: null,
          interval_seconds: 3600,
          timezone: 'UTC',
          enabled: true,
          misfire_policy: 'skip',
          next_run_at: '2026-11-24T13:00:00Z',
          last_run_at: null,
          last_job_id: null,
          last_skip_reason: 'active_job_in_flight',
          created_at: '2026-11-24T09:00:00Z',
          updated_at: '2026-11-24T09:00:00Z',
        },
      ];

      let cancelCalled = false;
      let retryCalled = false;
      let tickCalled = false;
      let triggerCalled = false;
      let toggledEnabled: boolean | null = null;
      let createdScheduleBody: unknown = null;

      const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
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
        if (url === `/api/v1/jobs/${runningJobId}` && (!init?.method || init.method === 'GET')) {
          return jsonResponse({
            job: jobsList[0],
            steps: jobSteps,
          });
        }
        if (url === `/api/v1/jobs/${runningJobId}/cancel` && init?.method === 'POST') {
          cancelCalled = true;
          jobsList = jobsList.map((j) =>
            j.id === runningJobId
              ? { ...j, cancel_requested_at: '2026-11-24T12:01:00Z' }
              : j,
          );
          return jsonResponse({ job: jobsList[0] });
        }
        if (url === `/api/v1/jobs/${failedJobId}/retry` && init?.method === 'POST') {
          retryCalled = true;
          const retried: JobDetail = {
            ...jobsList[1]!,
            id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc',
            status: 'queued',
            attempt_count: 0,
            error_code: null,
            error_message: null,
          };
          jobsList = [retried, ...jobsList];
          return jsonResponse({ job: retried }, 201);
        }
        if (url.startsWith('/api/v1/jobs') && (!init?.method || init.method === 'GET')) {
          return jsonResponse({ jobs: jobsList, total: jobsList.length });
        }
        if (url === '/api/v1/schedules' && init?.method === 'POST') {
          createdScheduleBody = JSON.parse(String(init.body ?? '{}'));
          const created: Schedule = {
            id: 'sched-new',
            project_id: acmeProject.id,
            name: 'Monday Crawl',
            job_type: 'site_audit',
            payload_json: {},
            schedule_kind: 'cron',
            cron_expr: '0 6 * * 1',
            interval_seconds: null,
            timezone: 'UTC',
            enabled: true,
            misfire_policy: 'coalesce_one',
            next_run_at: '2026-11-30T06:00:00Z',
            last_run_at: null,
            last_job_id: null,
            last_skip_reason: null,
            created_at: '2026-11-24T12:05:00Z',
            updated_at: '2026-11-24T12:05:00Z',
          };
          schedules.push(created);
          return jsonResponse({ schedule: created }, 201);
        }
        if (url === '/api/v1/schedules/sched-custom' && init?.method === 'PATCH') {
          const patch = JSON.parse(String(init.body ?? '{}')) as { enabled?: boolean };
          toggledEnabled = patch.enabled ?? null;
          schedules[1] = { ...schedules[1]!, enabled: Boolean(patch.enabled) };
          return jsonResponse({ schedule: schedules[1] });
        }
        if (url === '/api/v1/schedules/sched-custom/trigger' && init?.method === 'POST') {
          triggerCalled = true;
          return jsonResponse({ job: jobsList[0] }, 201);
        }
        if (url.startsWith('/api/v1/schedules') && (!init?.method || init.method === 'GET')) {
          return jsonResponse({ schedules });
        }
        if (url === '/api/v1/cron/tick' && init?.method === 'POST') {
          tickCalled = true;
          return jsonResponse({
            watchdog: {
              lock_acquired: true,
              reclaimed: 0,
              requeued: 0,
              failed: 0,
              cancelled: 0,
            },
            scheduler: {
              lock_acquired: true,
              schedules_due: 1,
              enqueued: 1,
              skipped: 0,
            },
          });
        }
        return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
      });
      vi.stubGlobal('fetch', fetchMock);

      const user = userEvent.setup();
      render(<App initialEntries={['/jobs']} />);

      // Initial running job row rendered
      const runningRow = await screen.findByTestId(`job-row-${runningJobId}`);
      expect(within(runningRow).getByText('site_audit')).toBeInTheDocument();
      expect(within(runningRow).getByTestId(`job-status-${runningJobId}`)).toHaveTextContent(
        'running',
      );
      expect(within(runningRow).getByText('init')).toBeInTheDocument();

      // Wait for SSE stream to connect, then emit job.progress
      await waitFor(() => {
        expect(MockEventSource.instances).toHaveLength(1);
      });

      act(() => {
        MockEventSource.instances[0]?.emitOpen();
        MockEventSource.instances[0]?.emitNamedEvent('job.progress', {
          job_id: runningJobId,
          project_id: acmeProject.id,
          job_type: 'site_audit',
          status: 'running',
          progress: { phase: 'crawl', completed: 25, total: 50 },
          error_code: null,
          updated_at: '2026-11-24T12:00:30Z',
        });
      });

      // Live progress bar and phase label updated in place
      expect(await within(runningRow).findByText('crawl')).toBeInTheDocument();
      const progressBar = within(runningRow).getByRole('progressbar');
      expect(progressBar).toHaveAttribute('aria-valuenow', '25');
      expect(progressBar).toHaveAttribute('aria-valuemax', '50');
      expect(within(runningRow).getByText('25 / 50')).toBeInTheDocument();

      // Clicking Cancel calls POST /api/v1/jobs/:id/cancel
      await user.click(within(runningRow).getByRole('button', { name: /^cancel$/i }));
      await waitFor(() => {
        expect(cancelCalled).toBe(true);
      });

      // Clicking Inspect opens drawer showing checkpoint_json and job_steps
      await user.click(within(runningRow).getByRole('button', { name: /^inspect$/i }));
      const drawer = await screen.findByRole('dialog', { name: /job details/i });
      expect(await within(drawer).findByText('fetch-sitemap')).toBeInTheDocument();
      expect(within(drawer).getByText('submit-paid-serp')).toBeInTheDocument();
      expect(within(drawer).getByText('paid_submission')).toBeInTheDocument();
      expect(within(drawer).getByText(/page-10/)).toBeInTheDocument();

      // Close drawer
      await user.click(within(drawer).getByRole('button', { name: /close/i }));

      // Emit job.completed and verify status badge transitions to completed
      jobsList = jobsList.map((j) =>
        j.id === runningJobId
          ? {
              ...j,
              status: 'completed',
              progress_json: { phase: 'done', completed: 50, total: 50 },
              result_summary_json: { pages_crawled: 50 },
              updated_at: '2026-11-24T12:02:00Z',
            }
          : j,
      );
      act(() => {
        MockEventSource.instances[0]?.emitNamedEvent('job.completed', {
          job_id: runningJobId,
          project_id: acmeProject.id,
          job_type: 'site_audit',
          status: 'completed',
          progress: { phase: 'done', completed: 50, total: 50 },
          error_code: null,
          updated_at: '2026-11-24T12:02:00Z',
        });
      });

      await waitFor(() => {
        expect(within(runningRow).getByTestId(`job-status-${runningJobId}`)).toHaveTextContent(
          'completed',
        );
      });

      // Clicking Retry on failed job calls POST /api/v1/jobs/:id/retry
      const failedRow = screen.getByTestId(`job-row-${failedJobId}`);
      await user.click(within(failedRow).getByRole('button', { name: /^retry$/i }));
      await waitFor(() => {
        expect(retryCalled).toBe(true);
      });

      // Switch to Schedules tab
      await user.click(screen.getByRole('tab', { name: /schedules/i }));

      const sysRow = await screen.findByTestId('schedule-row-sched-sys');
      expect(within(sysRow).getByText('system_daily_maintenance')).toBeInTheDocument();
      expect(within(sysRow).getByRole('button', { name: /delete/i })).toBeDisabled();

      const customRow = screen.getByTestId('schedule-row-sched-custom');
      expect(within(customRow).getByText('Weekly Audit')).toBeInTheDocument();
      expect(within(customRow).getByText('every 3600s')).toBeInTheDocument();
      expect(within(customRow).getByRole('button', { name: /delete/i })).toBeEnabled();

      // Toggle Enabled and Trigger Now on custom schedule
      await user.click(within(customRow).getByRole('switch', { name: /toggle weekly audit/i }));
      await waitFor(() => {
        expect(toggledEnabled).toBe(false);
      });

      await user.click(within(customRow).getByRole('button', { name: /trigger now/i }));
      await waitFor(() => {
        expect(triggerCalled).toBe(true);
      });

      // Create new schedule via + New Schedule modal
      await user.click(screen.getByRole('button', { name: /\+ new schedule/i }));
      const schedDialog = await screen.findByRole('dialog', { name: /new schedule/i });
      await user.type(within(schedDialog).getByLabelText(/^name$/i), 'Monday Crawl');
      const jtInput = within(schedDialog).getByLabelText(/job type/i);
      await user.clear(jtInput);
      await user.type(jtInput, 'site_audit');
      await user.click(within(schedDialog).getByRole('button', { name: /create schedule/i }));
      await waitFor(() => {
        expect(createdScheduleBody).toMatchObject({
          name: 'Monday Crawl',
          job_type: 'site_audit',
          schedule_kind: 'cron',
          cron_expr: '0 6 * * 1',
        });
      });

      // Run Tick Now calls POST /api/v1/cron/tick
      await user.click(screen.getByRole('button', { name: /run tick now/i }));
      await waitFor(() => {
        expect(tickCalled).toBe(true);
      });
      expect(await screen.findByTestId('cron-tick-result')).toHaveTextContent(/enqueued 1/i);
    });

    it('omits unchanged cadence fields when editing a schedule name and sends changed cadence fields when modified', async () => {
      const patchPayloads: Array<Record<string, unknown>> = [];
      let customSchedule: Schedule = {
        id: 'sched-edit-1',
        project_id: acmeProject.id,
        name: 'Hourly Audit',
        job_type: 'site_audit',
        payload_json: { depth: 2 },
        schedule_kind: 'interval',
        cron_expr: null,
        interval_seconds: 3600,
        timezone: 'UTC',
        enabled: true,
        misfire_policy: 'coalesce_one',
        next_run_at: '2026-11-24T13:00:00Z',
        last_run_at: null,
        last_job_id: null,
        last_skip_reason: null,
        created_at: '2026-11-24T09:00:00Z',
        updated_at: '2026-11-24T09:00:00Z',
      };

      const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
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
        if (url.startsWith('/api/v1/schedules') && (!init?.method || init.method === 'GET')) {
          return jsonResponse({ schedules: [customSchedule] });
        }
        if (url === `/api/v1/schedules/${customSchedule.id}` && init?.method === 'PATCH') {
          const patch = JSON.parse(String(init.body ?? '{}')) as Record<string, unknown>;
          patchPayloads.push(patch);
          const nextKind =
            (patch.schedule_kind as Schedule['schedule_kind'] | undefined) ??
            customSchedule.schedule_kind;
          customSchedule = {
            ...customSchedule,
            name: (patch.name as string | undefined) ?? customSchedule.name,
            schedule_kind: nextKind,
            cron_expr:
              nextKind === 'cron'
                ? ((patch.cron_expr as string | undefined) ?? customSchedule.cron_expr)
                : null,
            interval_seconds:
              nextKind === 'interval'
                ? ((patch.interval_seconds as number | undefined) ??
                  customSchedule.interval_seconds)
                : null,
            timezone: (patch.timezone as string | undefined) ?? customSchedule.timezone,
            updated_at: '2026-11-24T12:15:00Z',
          };
          return jsonResponse({ schedule: customSchedule });
        }
        return jsonResponse({ error: 'not found', code: 'NOT_FOUND' }, 404);
      });
      vi.stubGlobal('fetch', fetchMock);

      const user = userEvent.setup();
      render(<App initialEntries={['/jobs']} />);

      await user.click(await screen.findByRole('tab', { name: /schedules/i }));

      // 1. Edit ONLY the name -> cadence fields must be omitted so next_run_at is not reset
      const row = await screen.findByTestId(`schedule-row-${customSchedule.id}`);
      await user.click(within(row).getByRole('button', { name: /^edit$/i }));

      const editDialog = await screen.findByRole('dialog', { name: /edit schedule/i });
      const nameInput = within(editDialog).getByLabelText(/^name$/i);
      await user.clear(nameInput);
      await user.type(nameInput, 'Hourly Audit Renamed');
      await user.click(within(editDialog).getByRole('button', { name: /save schedule/i }));

      await waitFor(() => {
        expect(patchPayloads).toHaveLength(1);
      });
      expect(patchPayloads[0]).toEqual({
        name: 'Hourly Audit Renamed',
        payload_json: { depth: 2 },
        misfire_policy: 'coalesce_one',
        enabled: true,
      });
      expect(patchPayloads[0]).not.toHaveProperty('schedule_kind');
      expect(patchPayloads[0]).not.toHaveProperty('cron_expr');
      expect(patchPayloads[0]).not.toHaveProperty('interval_seconds');
      expect(patchPayloads[0]).not.toHaveProperty('timezone');

      // 2. Edit interval_seconds -> sends interval_seconds only (without schedule_kind/cron_expr/timezone)
      const updatedRow = await screen.findByTestId(`schedule-row-${customSchedule.id}`);
      await user.click(within(updatedRow).getByRole('button', { name: /^edit$/i }));

      const cadenceDialog = await screen.findByRole('dialog', { name: /edit schedule/i });
      const intervalInput = within(cadenceDialog).getByLabelText(/interval \(seconds/i);
      await user.clear(intervalInput);
      await user.type(intervalInput, '7200');
      await user.click(within(cadenceDialog).getByRole('button', { name: /save schedule/i }));

      await waitFor(() => {
        expect(patchPayloads).toHaveLength(2);
      });
      expect(patchPayloads[1]).toEqual({
        name: 'Hourly Audit Renamed',
        payload_json: { depth: 2 },
        misfire_policy: 'coalesce_one',
        enabled: true,
        interval_seconds: 7200,
      });
      expect(patchPayloads[1]).not.toHaveProperty('schedule_kind');
      expect(patchPayloads[1]).not.toHaveProperty('cron_expr');
      expect(patchPayloads[1]).not.toHaveProperty('timezone');

      // 3. Switch schedule_kind to cron with new cron_expr and timezone -> sends schedule_kind, cron_expr, timezone
      const rowBeforeSwitch = await screen.findByTestId(`schedule-row-${customSchedule.id}`);
      await user.click(within(rowBeforeSwitch).getByRole('button', { name: /^edit$/i }));

      const switchDialog = await screen.findByRole('dialog', { name: /edit schedule/i });
      await user.selectOptions(within(switchDialog).getByLabelText(/schedule kind/i), 'cron');
      const cronInput = within(switchDialog).getByLabelText(/cron expression/i);
      await user.clear(cronInput);
      await user.type(cronInput, '15 4 * * *');
      const tzInput = within(switchDialog).getByLabelText(/timezone/i);
      await user.clear(tzInput);
      await user.type(tzInput, 'America/New_York');
      await user.click(within(switchDialog).getByRole('button', { name: /save schedule/i }));

      await waitFor(() => {
        expect(patchPayloads).toHaveLength(3);
      });
      expect(patchPayloads[2]).toEqual({
        name: 'Hourly Audit Renamed',
        payload_json: { depth: 2 },
        misfire_policy: 'coalesce_one',
        enabled: true,
        schedule_kind: 'cron',
        cron_expr: '15 4 * * *',
        timezone: 'America/New_York',
      });
      expect(patchPayloads[2]).not.toHaveProperty('interval_seconds');
    });
  });
});
