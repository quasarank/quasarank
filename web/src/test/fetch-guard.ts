import { expect } from 'vitest';

// Fail-closed network guard for Vitest. Every network API a test can reach is
// replaced with a version that records the attempt and refuses it, so a test
// that forgets to stub a route fails loudly instead of leaving the loopback
// sandbox. fetch keeps fetch semantics by returning a rejected promise; the
// XMLHttpRequest, EventSource and WebSocket constructors throw.

export type GuardedApi = 'fetch' | 'XMLHttpRequest' | 'EventSource' | 'WebSocket';

const CONSTRUCTED = '<constructed>';

export class NetworkGuardError extends Error {
  readonly api: GuardedApi;
  readonly target: string;
  readonly testName: string;

  constructor(api: GuardedApi, target: string, testName: string) {
    super(
      `Blocked unstubbed ${api} ${target} in test "${testName}". Stub it with mockApiRoutes() or vi.stubGlobal().`,
    );
    this.name = 'NetworkGuardError';
    this.api = api;
    this.target = target;
    this.testName = testName;
  }
}

let violations: NetworkGuardError[] = [];

function currentTestName(): string {
  return expect.getState().currentTestName ?? '<outside a test>';
}

export function recordNetworkGuardViolation(api: GuardedApi, target: string): NetworkGuardError {
  const error = new NetworkGuardError(api, target, currentTestName());
  violations.push(error);
  return error;
}

export function drainNetworkGuardViolations(): NetworkGuardError[] {
  const drained = violations;
  violations = [];
  return drained;
}

export function assertNoNetworkGuardViolations(): void {
  const drained = drainNetworkGuardViolations();
  if (drained.length === 0) {
    return;
  }
  const lines = drained.map((violation) => `  - ${violation.message}`);
  throw new Error(
    `Network guard blocked ${drained.length} unstubbed call(s):\n${lines.join('\n')}`,
  );
}

export function describeFetchTarget(
  input: RequestInfo | URL,
  init?: RequestInit,
): { method: string; url: string } {
  let url: string;
  let method = 'GET';
  if (typeof input === 'string') {
    url = input;
  } else if ('method' in input && 'url' in input) {
    url = input.url;
    method = input.method;
  } else {
    url = input.href;
  }
  if (init?.method !== undefined) {
    method = init.method;
  }
  return { method: method.toUpperCase(), url };
}

function describeSocketTarget(url: unknown): string {
  if (url === undefined) {
    return CONSTRUCTED;
  }
  return String(url);
}

function guardedFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const { method, url } = describeFetchTarget(input, init);
  return Promise.reject(recordNetworkGuardViolation('fetch', `${method} ${url}`));
}

class GuardedXMLHttpRequest {
  constructor() {
    throw recordNetworkGuardViolation('XMLHttpRequest', CONSTRUCTED);
  }
}

class GuardedEventSource {
  constructor(url?: string | URL) {
    throw recordNetworkGuardViolation('EventSource', describeSocketTarget(url));
  }
}

class GuardedWebSocket {
  constructor(url?: string | URL) {
    throw recordNetworkGuardViolation('WebSocket', describeSocketTarget(url));
  }
}

const guardedGlobals: Record<GuardedApi, unknown> = {
  fetch: guardedFetch,
  XMLHttpRequest: GuardedXMLHttpRequest,
  EventSource: GuardedEventSource,
  WebSocket: GuardedWebSocket,
};

export function installFailClosedFetchGuard(): void {
  for (const [name, value] of Object.entries(guardedGlobals)) {
    Object.defineProperty(globalThis, name, {
      configurable: true,
      enumerable: false,
      writable: true,
      value,
    });
  }
}
