import { vi, type Mock } from 'vitest';
import { z } from 'zod';
import { ApiErrorEnvelopeSchema } from '../lib/api';
import { describeFetchTarget, recordNetworkGuardViolation } from './fetch-guard';

// Schema-checked API route fixtures for Vitest. Every success body is parsed
// with its response schema when the route is registered, so a fixture that has
// drifted from the API contract fails at the line that declares it. Requests
// that match no route are reported to the fail-closed network guard.

export type HttpMethod = 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';

export interface ApiRoute {
  method: HttpMethod;
  path: string;
  search?: string;
  once?: boolean;
  status: number;
  body: unknown;
  label: string;
}

export interface MockApi {
  readonly fetch: Mock<typeof fetch>;
  calls(method: HttpMethod, path: string, search?: string): number;
  requests(): ReadonlyArray<{ method: string; url: string; body: unknown }>;
  assertPositiveCallBudget(max?: number): void;
}

const DEFAULT_POSITIVE_CALL_BUDGET = 3;
const BASE_URL = 'http://localhost';

function routeLabel(method: HttpMethod, path: string, search: string | undefined): string {
  return `${method} ${path}${search ?? ''}`;
}

export function okRoute<S extends z.ZodType>(r: {
  method: HttpMethod;
  path: string;
  search?: string;
  once?: boolean;
  status?: 200 | 201 | 202 | 204;
  schema: S;
  body: z.input<S>;
}): ApiRoute {
  const label = routeLabel(r.method, r.path, r.search);
  const parsed = r.schema.safeParse(r.body);
  if (!parsed.success) {
    throw new Error(`okRoute ${label}: body does not match its schema: ${z.prettifyError(parsed.error)}`);
  }
  return { method: r.method, path: r.path, search: r.search, once: r.once, status: r.status ?? 200, body: r.body, label };
}

export function errorRoute(r: {
  method: HttpMethod;
  path: string;
  search?: string;
  once?: boolean;
  status: number;
  error: { error: string; code: string; retryable?: boolean; retry_after_seconds?: number };
}): ApiRoute {
  const label = routeLabel(r.method, r.path, r.search);
  if (r.status < 400) {
    throw new Error(`errorRoute ${label}: status ${r.status} is not an error status`);
  }
  const parsed = ApiErrorEnvelopeSchema.safeParse(r.error);
  if (!parsed.success) {
    throw new Error(
      `errorRoute ${label}: error does not match ApiErrorEnvelopeSchema: ${z.prettifyError(parsed.error)}`,
    );
  }
  return { method: r.method, path: r.path, search: r.search, once: r.once, status: r.status, body: r.error, label };
}

interface ServedRequest {
  method: string;
  url: string;
  pathname: string;
  search: string;
  body: unknown;
  status: number;
  label: string;
}

function decodeBody(raw: string): unknown {
  try {
    return JSON.parse(raw) as unknown;
  } catch {
    return raw;
  }
}

async function readRequestBody(input: RequestInfo | URL, init?: RequestInit): Promise<unknown> {
  const initBody = init?.body;
  if (initBody !== undefined && initBody !== null) {
    return typeof initBody === 'string' ? decodeBody(initBody) : initBody;
  }
  if (input instanceof Request && input.body !== null) {
    return decodeBody(await input.clone().text());
  }
  return undefined;
}

// Routes are matched by path only, so a request to any other host would be
// served by a same-path route and hide an external-host regression. Only the
// loopback names and the page's own host (jsdom: localhost) may be served.
function isLocalHostname(hostname: string): boolean {
  return hostname === 'localhost' || hostname === '127.0.0.1' || hostname === globalThis.location?.hostname;
}

function isPositive(status: number): boolean {
  return status >= 200 && status <= 299;
}

export function mockApiRoutes(routes: ApiRoute[]): MockApi {
  const consumed = new Set<number>();
  const served: ServedRequest[] = [];

  const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
    const { method, url } = describeFetchTarget(input, init);
    const { hostname, pathname, search } = new URL(url, BASE_URL);
    if (!isLocalHostname(hostname)) {
      throw recordNetworkGuardViolation('fetch', `${method} ${url}`);
    }
    const index = routes.findIndex(
      (route, i) =>
        !consumed.has(i) &&
        route.method === method &&
        route.path === pathname &&
        (route.search === undefined || route.search === search),
    );
    const route = routes[index];
    if (route === undefined) {
      throw recordNetworkGuardViolation('fetch', `${method} ${url}`);
    }
    if (route.once === true) {
      consumed.add(index);
    }
    const body = await readRequestBody(input, init);
    served.push({ method, url, pathname, search, body, status: route.status, label: route.label });
    const payload = route.status === 204 ? null : JSON.stringify(route.body);
    return new Response(payload, {
      status: route.status,
      headers: { 'Content-Type': 'application/json' },
    });
  });

  vi.stubGlobal('fetch', fetchMock);

  return {
    fetch: fetchMock,
    calls(method, path, search) {
      return served.filter(
        (request) =>
          request.method === method &&
          request.pathname === path &&
          (search === undefined || request.search === search),
      ).length;
    },
    requests() {
      return served.map(({ method, url, body }) => ({ method, url, body }));
    },
    assertPositiveCallBudget(max = DEFAULT_POSITIVE_CALL_BUDGET) {
      const counts = new Map<string, number>();
      for (const request of served) {
        if (isPositive(request.status)) {
          counts.set(request.label, (counts.get(request.label) ?? 0) + 1);
        }
      }
      for (const [label, n] of counts) {
        if (n > max) {
          throw new Error(`mockApiRoutes: ${label} served ${n} positive (2xx) responses, budget ${max}`);
        }
      }
    },
  };
}
