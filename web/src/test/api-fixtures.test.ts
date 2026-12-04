import { afterEach, describe, expect, it, vi } from 'vitest';
import { ProjectsListResponseSchema, SessionResponseSchema } from '../lib/api';
import { errorRoute, mockApiRoutes, okRoute } from './api-fixtures';
import { NetworkGuardError, drainNetworkGuardViolations } from './fetch-guard';

const emptyProjects = { projects: [] };
const sampleProject = {
  id: '11111111-1111-4111-8111-111111111111',
  name: 'Acme',
  brand_name: null,
  domain: 'acme.com',
  default_country: 'US',
  location_code: 2840,
  default_language: 'en',
  archived_at: null,
  created_at: '2026-11-24T10:00:00Z',
  updated_at: '2026-11-24T10:00:00Z',
};
const populatedProjects = { projects: [sampleProject] };

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('mockApiRoutes', () => {
  it('serves a schema-checked body and counts the call', async () => {
    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: '/api/v1/session', schema: SessionResponseSchema, body: { authenticated: true } }),
    ]);

    const response = await fetch('/api/v1/session');

    expect(response.status).toBe(200);
    expect(response.headers.get('Content-Type')).toBe('application/json');
    expect(await response.json()).toEqual({ authenticated: true });
    expect(api.calls('GET', '/api/v1/session')).toBe(1);
    expect(api.fetch).toHaveBeenCalledTimes(1);
    expect(() => api.assertPositiveCallBudget(1)).not.toThrow();
  });

  it('rejects a schema-invalid body at registration and names the route', () => {
    expect(() => okRoute({ method: 'GET', path: '/api/v1/session', schema: SessionResponseSchema,
      body: { authenticated: 'yes' } as unknown as { authenticated: boolean } }))
      .toThrow(/okRoute GET \/api\/v1\/session: body does not match its schema/);
  });

  it('rejects an error route below 400 or with an invalid envelope', () => {
    expect(() =>
      errorRoute({ method: 'GET', path: '/api/v1/projects', status: 302, error: { error: 'moved', code: 'MOVED' } }),
    ).toThrow(/errorRoute GET \/api\/v1\/projects: status 302 is not an error status/);
    expect(() =>
      errorRoute({
        method: 'POST',
        path: '/api/v1/jobs',
        search: '?kind=audit',
        status: 400,
        error: { error: 42, code: 'VALIDATION_ERROR' } as unknown as { error: string; code: string },
      }),
    ).toThrow(/errorRoute POST \/api\/v1\/jobs\?kind=audit: error does not match ApiErrorEnvelopeSchema/);
  });

  it('serves once routes in order: 429 then 200, and does not count the 429', async () => {
    const api = mockApiRoutes([
      errorRoute({
        method: 'GET',
        path: '/api/v1/projects',
        once: true,
        status: 429,
        error: { error: 'slow down', code: 'RATE_LIMITED', retryable: true, retry_after_seconds: 60 },
      }),
      okRoute({ method: 'GET', path: '/api/v1/projects', schema: ProjectsListResponseSchema, body: emptyProjects }),
    ]);

    const first = await fetch('/api/v1/projects');
    const second = await fetch('/api/v1/projects');

    expect(first.status).toBe(429);
    expect(await first.json()).toEqual({
      error: 'slow down',
      code: 'RATE_LIMITED',
      retryable: true,
      retry_after_seconds: 60,
    });
    expect(second.status).toBe(200);
    expect(await second.json()).toEqual(emptyProjects);
    expect(api.calls('GET', '/api/v1/projects')).toBe(2);
    expect(() => api.assertPositiveCallBudget(1)).not.toThrow();
  });

  it('matches method and URL from Request objects and pins search only when given', async () => {
    const api = mockApiRoutes([
      okRoute({ method: 'PATCH', path: '/api/v1/projects', schema: ProjectsListResponseSchema, body: emptyProjects }),
      okRoute({
        method: 'GET',
        path: '/api/v1/projects',
        search: '?include_archived=true',
        schema: ProjectsListResponseSchema,
        body: populatedProjects,
      }),
      okRoute({ method: 'DELETE', path: '/api/v1/projects', status: 204, schema: ProjectsListResponseSchema, body: emptyProjects }),
    ]);

    const patched = await fetch(
      new Request('http://localhost/api/v1/projects', { method: 'PATCH', body: JSON.stringify({ name: 'Acme' }) }),
    );
    expect(patched.status).toBe(200);
    expect(api.requests()[0]?.body).toEqual({ name: 'Acme' });

    const pinned = await fetch('/api/v1/projects?include_archived=true');
    expect(await pinned.json()).toEqual(populatedProjects);

    await expect(fetch('/api/v1/projects')).rejects.toBeInstanceOf(NetworkGuardError);
    await expect(fetch('/api/v1/projects?include_archived=false')).rejects.toBeInstanceOf(NetworkGuardError);
    expect(drainNetworkGuardViolations().map((violation) => violation.target)).toEqual([
      'GET /api/v1/projects',
      'GET /api/v1/projects?include_archived=false',
    ]);

    const deleted = await fetch('/api/v1/projects?force=1', { method: 'DELETE', body: 'not json' });
    expect(deleted.status).toBe(204);
    expect(deleted.body).toBeNull();

    expect(api.requests()).toEqual([
      { method: 'PATCH', url: 'http://localhost/api/v1/projects', body: { name: 'Acme' } },
      { method: 'GET', url: '/api/v1/projects?include_archived=true', body: undefined },
      { method: 'DELETE', url: '/api/v1/projects?force=1', body: 'not json' },
    ]);
    expect(api.calls('PATCH', '/api/v1/projects')).toBe(1);
    expect(api.calls('GET', '/api/v1/projects', '?include_archived=true')).toBe(1);
    expect(api.calls('GET', '/api/v1/projects', '?include_archived=false')).toBe(0);
    expect(api.calls('DELETE', '/api/v1/projects')).toBe(1);
  });

  it('rejects unmatched requests and records them for the afterEach guard', async () => {
    mockApiRoutes([]);
    await expect(fetch('/api/v1/unknown')).rejects.toBeInstanceOf(NetworkGuardError);
    expect(drainNetworkGuardViolations()).toHaveLength(1);
  });

  it('rejects a matching path on an external origin and records it for the afterEach guard', async () => {
    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: '/api/v1/session', schema: SessionResponseSchema, body: { authenticated: true } }),
    ]);

    await expect(fetch('https://openrouter.ai/api/v1/session')).rejects.toBeInstanceOf(NetworkGuardError);
    await expect(fetch(new Request('http://example.com/api/v1/session'))).rejects.toBeInstanceOf(NetworkGuardError);
    expect(drainNetworkGuardViolations().map((violation) => violation.target)).toEqual([
      'GET https://openrouter.ai/api/v1/session',
      'GET http://example.com/api/v1/session',
    ]);
    expect(api.calls('GET', '/api/v1/session')).toBe(0);

    const local = ['/api/v1/session', 'http://localhost/api/v1/session', 'http://127.0.0.1:7810/api/v1/session'];
    const pageOrigin = globalThis.location?.origin;
    if (pageOrigin !== undefined) {
      local.push(`${pageOrigin}/api/v1/session`);
    }
    for (const url of local) {
      expect((await fetch(url)).status).toBe(200);
    }
    expect(api.calls('GET', '/api/v1/session')).toBe(local.length);
  });

  it('assertPositiveCallBudget throws when one route exceeds the budget', async () => {
    const api = mockApiRoutes([
      okRoute({ method: 'GET', path: '/api/v1/session', schema: SessionResponseSchema, body: { authenticated: true } }),
    ]);
    for (let i = 0; i < 4; i += 1) {
      await fetch('/api/v1/session');
    }
    expect(() => api.assertPositiveCallBudget()).toThrow(
      'mockApiRoutes: GET /api/v1/session served 4 positive (2xx) responses, budget 3',
    );
    expect(() => api.assertPositiveCallBudget()).toThrow(/served 4 positive \(2xx\) responses, budget 3/);
    expect(() => api.assertPositiveCallBudget(4)).not.toThrow();
  });
});
