import { afterEach, beforeEach, vi } from 'vitest';
import { assertNoNetworkGuardViolations, installFailClosedFetchGuard } from './fetch-guard';

// Root-level hooks: beforeEach runs before each test file's own beforeEach, and
// afterEach runs after the file's own afterEach (and its vi.unstubAllGlobals()).
installFailClosedFetchGuard();

beforeEach(() => {
  installFailClosedFetchGuard();
});

afterEach(() => {
  vi.restoreAllMocks();
  installFailClosedFetchGuard();
  assertNoNetworkGuardViolations();
});
