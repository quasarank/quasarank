import { configure } from '@testing-library/react';
import { afterEach, beforeEach, vi } from 'vitest';
import { assertNoNetworkGuardViolations, installFailClosedFetchGuard } from './fetch-guard';

// Give waitFor / findBy* headroom under parallel Vitest load while staying well
// inside vitest.config.ts (maxWorkers: 6, testTimeout: 15_000).
configure({ asyncUtilTimeout: 5000 });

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
