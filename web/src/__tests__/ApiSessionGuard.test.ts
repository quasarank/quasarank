import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { z } from 'zod';
import { getGscOverview, inspectUrls } from '../features/first-party/api';
import {
  ApiError,
  UnauthorizedError,
  apiFetch,
  exportAIVisPromptsCSV,
  exportSavedKeywordsCsv,
  importSavedKeywords,
  isSessionUnauthorized,
  listProjects,
  onUnauthorized,
} from '../lib/api';

const PROJECT_ID = '22222222-2222-4222-8222-222222222222';

function jsonResponse(body: unknown, status: number): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function stubFetch(respond: () => Response) {
  const fetchMock = vi.fn<typeof fetch>(async () => respond());
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

async function rejectionOf(promise: Promise<unknown>): Promise<unknown> {
  try {
    await promise;
  } catch (err) {
    return err;
  }
  throw new Error('expected the request to reject');
}

let unauthorizedSpy: ReturnType<typeof vi.fn<() => void>>;
let unsubscribe: () => void = () => undefined;

beforeEach(() => {
  unauthorizedSpy = vi.fn<() => void>();
  unsubscribe = onUnauthorized(unauthorizedSpy);
});

afterEach(() => {
  unsubscribe();
  vi.unstubAllGlobals();
});

describe('strict session guard (lib/api.ts)', () => {
  it('emits unauthorized only for 401 UNAUTHORIZED', async () => {
    expect(isSessionUnauthorized(401, 'UNAUTHORIZED')).toBe(true);
    expect(isSessionUnauthorized(401, 'SESSION_OTHER')).toBe(false);
    expect(isSessionUnauthorized(424, 'UNAUTHORIZED')).toBe(false);
    expect(isSessionUnauthorized(403, 'FORBIDDEN')).toBe(false);

    const schema = z.object({ ok: z.boolean() });

    stubFetch(() => jsonResponse({ error: 'session expired', code: 'UNAUTHORIZED' }, 401));
    const withCode = await rejectionOf(apiFetch('/api/v1/session-probe', schema));
    expect(withCode).toBeInstanceOf(UnauthorizedError);
    expect((withCode as UnauthorizedError).message).toBe('session expired');
    expect(unauthorizedSpy).toHaveBeenCalledTimes(1);

    stubFetch(() => jsonResponse({ error: 'no code here' }, 401));
    const withoutCode = await rejectionOf(apiFetch('/api/v1/session-probe', schema));
    expect(withoutCode).toBeInstanceOf(UnauthorizedError);
    expect(unauthorizedSpy).toHaveBeenCalledTimes(2);

    stubFetch(() => jsonResponse({ error: 'some other 401', code: 'SESSION_OTHER' }, 401));
    const other = await rejectionOf(apiFetch('/api/v1/session-probe', schema));
    expect(other).toBeInstanceOf(ApiError);
    expect(other).not.toBeInstanceOf(UnauthorizedError);
    expect((other as ApiError).status).toBe(401);
    expect((other as ApiError).code).toBe('SESSION_OTHER');
    expect(unauthorizedSpy).toHaveBeenCalledTimes(2);

    stubFetch(() => jsonResponse({ error: 'session expired', code: 'UNAUTHORIZED' }, 401));
    const silenced = await rejectionOf(
      apiFetch('/api/v1/session-probe', schema, { notifyOn401: false }),
    );
    expect(silenced).toBeInstanceOf(UnauthorizedError);
    expect(unauthorizedSpy).toHaveBeenCalledTimes(2);
  });

  it('maps 424 REQUIRES_RECONNECT to ApiError without unlocking', async () => {
    stubFetch(() =>
      jsonResponse(
        { error: 'Google connection requires reconnect', code: 'REQUIRES_RECONNECT' },
        424,
      ),
    );
    const reconnect = await rejectionOf(getGscOverview(PROJECT_ID));
    expect(reconnect).toBeInstanceOf(ApiError);
    expect(reconnect).not.toBeInstanceOf(UnauthorizedError);
    expect((reconnect as ApiError).status).toBe(424);
    expect((reconnect as ApiError).code).toBe('REQUIRES_RECONNECT');
    expect(unauthorizedSpy).not.toHaveBeenCalled();

    stubFetch(
      () =>
        new Response('<html>failed dependency</html>', {
          status: 424,
          headers: { 'Content-Type': 'text/html' },
        }),
    );
    const nonJson = await rejectionOf(getGscOverview(PROJECT_ID));
    expect(nonJson).toBeInstanceOf(ApiError);
    expect((nonJson as ApiError).status).toBe(424);
    expect((nonJson as ApiError).code).toBe('REQUIRES_RECONNECT');
    expect(unauthorizedSpy).not.toHaveBeenCalled();

    stubFetch(() =>
      jsonResponse(
        {
          error: 'Search Console quota exhausted',
          code: 'QUOTA_EXHAUSTED',
          retryable: true,
          retry_after_seconds: 120,
        },
        429,
      ),
    );
    const quota = await rejectionOf(getGscOverview(PROJECT_ID));
    expect(quota).toBeInstanceOf(ApiError);
    expect((quota as ApiError).code).toBe('QUOTA_EXHAUSTED');
    expect((quota as ApiError).retryable).toBe(true);
    expect((quota as ApiError).retryAfterSeconds).toBe(120);
    expect(unauthorizedSpy).not.toHaveBeenCalled();

    // An inline per-URL requires_reconnect is row data inside a 200 batch, never a 424.
    stubFetch(() =>
      jsonResponse(
        {
          site_url: 'sc-domain:acme.example.com',
          results: [
            {
              url: 'https://acme.example.com/pricing',
              result: null,
              error: { code: 'requires_reconnect', message: 'reconnect', http_status: 401 },
            },
          ],
        },
        200,
      ),
    );
    const batch = await inspectUrls(PROJECT_ID, { urls: ['https://acme.example.com/pricing'] });
    expect(batch.results[0]?.error?.code).toBe('requires_reconnect');
    expect(unauthorizedSpy).not.toHaveBeenCalled();
  });

  it('routes all four fetch paths through one 401 guard and preserves retryable', async () => {
    const paths: Array<{ name: string; call: () => Promise<unknown> }> = [
      { name: 'apiFetch', call: () => listProjects() },
      { name: 'apiFetchText', call: () => exportAIVisPromptsCSV(PROJECT_ID) },
      {
        name: 'saved-keywords import',
        call: () =>
          importSavedKeywords(PROJECT_ID, {
            file: new File(['keyword\nsoc 2 automation\n'], 'keywords.csv', { type: 'text/csv' }),
          }),
      },
      { name: 'saved-keywords export', call: () => exportSavedKeywordsCsv(PROJECT_ID) },
    ];

    let expectedNotifications = 0;
    for (const path of paths) {
      stubFetch(() => jsonResponse({ error: 'session expired', code: 'UNAUTHORIZED' }, 401));
      const unauthorized = await rejectionOf(path.call());
      expect(unauthorized, path.name).toBeInstanceOf(UnauthorizedError);
      expectedNotifications += 1;
      expect(unauthorizedSpy, path.name).toHaveBeenCalledTimes(expectedNotifications);

      stubFetch(() => jsonResponse({ error: 'other 401', code: 'SESSION_OTHER' }, 401));
      const other = await rejectionOf(path.call());
      expect(other, path.name).toBeInstanceOf(ApiError);
      expect(other, path.name).not.toBeInstanceOf(UnauthorizedError);
      expect(unauthorizedSpy, path.name).toHaveBeenCalledTimes(expectedNotifications);

      stubFetch(() =>
        jsonResponse(
          {
            error: 'upstream busy',
            code: 'UPSTREAM_UNAVAILABLE',
            retryable: true,
            retry_after_seconds: 30,
          },
          503,
        ),
      );
      const retryable = await rejectionOf(path.call());
      expect(retryable, path.name).toBeInstanceOf(ApiError);
      expect((retryable as ApiError).status, path.name).toBe(503);
      expect((retryable as ApiError).code, path.name).toBe('UPSTREAM_UNAVAILABLE');
      expect((retryable as ApiError).retryable, path.name).toBe(true);
      expect((retryable as ApiError).retryAfterSeconds, path.name).toBe(30);
    }

    // Only the bootstrap token exchange keeps its own bare 401 check.
    const source = readFileSync(resolve(import.meta.dirname, '../lib/api.ts'), 'utf8');
    expect(source.match(/status === 401/g) ?? []).toHaveLength(1);
  });
});
