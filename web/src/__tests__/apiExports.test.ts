import { describe, expect, it } from 'vitest';
import * as api from '../lib/api';

// Cleanup C3: fetchers with no caller and the unused AI visibility progress
// listener pair are deleted from lib/api. The onAIVisProgress handler path
// stays. Names are read off the module namespace as strings so this test
// does not count as an importer in the dead-export scan.
const DEAD_API_EXPORTS = [
  'isJobTerminal',
  'getProject',
  'scrapeMapLinks',
  'scrapeReadPages',
  'listAIVisRuns',
  'fetchAIVisRun',
  'fetchKeywordMetrics',
  'fetchDomainSuggestedKeywords',
  'fetchRankConfig',
  'fetchRankKeywords',
  'fetchRankRuns',
  'subscribeAIVisProgress',
  'emitAIVisProgress',
] as const;

describe('lib/api exports', () => {
  it('exposes no dead fetchers', () => {
    const exported = api as Record<string, unknown>;
    const present = DEAD_API_EXPORTS.filter((name) => exported[name] !== undefined);
    expect(present).toEqual([]);
  });
});
