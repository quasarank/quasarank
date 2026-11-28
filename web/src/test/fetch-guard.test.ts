import { describe, expect, it, vi } from 'vitest';
import {
  NetworkGuardError,
  assertNoNetworkGuardViolations,
  describeFetchTarget,
  drainNetworkGuardViolations,
  recordNetworkGuardViolation,
} from './fetch-guard';

const vendorURL = 'https://openrouter.ai/api/v1/chat/completions';

describe('fail-closed network guard', () => {
  it('rejects an unstubbed relative API fetch before a 0 ms timer and names the URL and test', async () => {
    const outcome = await Promise.race([
      fetch('/api/projects').then(() => 'resolved', (e: unknown) => e),
      new Promise((resolve) => setTimeout(() => resolve('timer'), 0)),
    ]);
    expect(outcome).toBeInstanceOf(NetworkGuardError);
    expect((outcome as NetworkGuardError).message).toContain('GET /api/projects');
    expect((outcome as NetworkGuardError).message).toContain('rejects an unstubbed relative API fetch');
    expect(drainNetworkGuardViolations()).toHaveLength(1);
  });

  it('rejects vendor URLs given as string, URL, or Request', async () => {
    const inputs: (RequestInfo | URL)[] = [
      vendorURL,
      new URL(vendorURL),
      new Request(vendorURL, { method: 'POST' }),
    ];
    for (const input of inputs) {
      await expect(fetch(input)).rejects.toBeInstanceOf(NetworkGuardError);
    }
    expect(drainNetworkGuardViolations().map((violation) => violation.target)).toEqual([
      `GET ${vendorURL}`,
      `GET ${vendorURL}`,
      `POST ${vendorURL}`,
    ]);
  });

  it('formats the blocked-call message with the api, target, and test name', async () => {
    await expect(fetch('/api/v1/health', { method: 'delete' })).rejects.toThrow(
      'Blocked unstubbed fetch DELETE /api/v1/health in test "fail-closed network guard > formats the blocked-call message with the api, target, and test name". Stub it with mockApiRoutes() or vi.stubGlobal().',
    );
    const [violation] = drainNetworkGuardViolations();
    expect(violation?.api).toBe('fetch');
    expect(violation?.target).toBe('DELETE /api/v1/health');
  });

  it('describes fetch targets with init.method overriding and upper-casing', () => {
    expect(describeFetchTarget('/a')).toEqual({ method: 'GET', url: '/a' });
    expect(describeFetchTarget(new URL(vendorURL), { method: 'patch' })).toEqual({ method: 'PATCH', url: vendorURL });
    expect(describeFetchTarget(new Request(vendorURL, { method: 'POST' }), { method: 'put' })).toEqual({
      method: 'PUT',
      url: vendorURL,
    });
  });

  it('throws on EventSource, XMLHttpRequest, and WebSocket construction', () => {
    expect(() => new EventSource('/api/v1/events')).toThrow(NetworkGuardError);
    expect(() => new XMLHttpRequest()).toThrow(NetworkGuardError);
    expect(() => new WebSocket('wss://example.com/socket')).toThrow(NetworkGuardError);
    expect(drainNetworkGuardViolations().map((violation) => [violation.api, violation.target])).toEqual([
      ['EventSource', '/api/v1/events'],
      ['XMLHttpRequest', '<constructed>'],
      ['WebSocket', 'wss://example.com/socket'],
    ]);
  });

  it('guards window.fetch as well as globalThis.fetch', async () => {
    await expect(window.fetch('/api/v1/session')).rejects.toBeInstanceOf(NetworkGuardError);
    expect(drainNetworkGuardViolations()).toHaveLength(1);
  });

  it('is back in place after vi.stubGlobal and vi.unstubAllGlobals', async () => {
    const fetchMock = vi.fn(async () => new Response('{}', { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);
    const stubbed = await fetch('/api/projects');
    expect(stubbed.status).toBe(200);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(drainNetworkGuardViolations()).toHaveLength(0);

    vi.unstubAllGlobals();

    await expect(fetch('/api/projects')).rejects.toBeInstanceOf(NetworkGuardError);
    expect(drainNetworkGuardViolations()).toHaveLength(1);
  });

  it('assertNoNetworkGuardViolations lists every blocked target, then clears', () => {
    recordNetworkGuardViolation('fetch', 'GET /a');
    recordNetworkGuardViolation('fetch', 'GET /b');
    expect(() => assertNoNetworkGuardViolations()).toThrow(/GET \/a[\s\S]*GET \/b/);
    expect(drainNetworkGuardViolations()).toHaveLength(0);
  });
});
