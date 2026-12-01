import {
  ApiError,
  type DomainRankedKeywordsFilter,
  type DomainRelevantPagesFilter,
  type DomainScope,
} from '../../lib/api';

export const MAX_DOMAIN_FILTER_CONDITIONS = 8;
export const MAX_COMPETITOR_KEYWORDS = 100;
export const MAX_COMPETITOR_KEYWORD_CHARS = 120;
export const MAX_EXCLUDE_DOMAINS = 50;

export const SUBFOLDER_PATH_REQUIRED_ERROR =
  'Add a path to use Subfolder (e.g. example.com/blog)';

const MAX_TARGET_RUNES = 2048;

const REJECTED_PRIVATE_SUFFIXES = [
  '.localhost',
  '.local',
  '.internal',
  '.localdomain',
  '.home.arpa',
] as const;

const HOST_LABEL_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const IPV4_PATTERN = /^\d{1,3}(?:\.\d{1,3}){3}$/;
const TLD_PATTERN = /^(?:[a-z]{2,}|xn--[a-z0-9-]{2,})$/;
const STRICT_INT_PATTERN = /^-?\d+$/;
const STRICT_FLOAT_PATTERN = /^-?(?:\d+\.?\d*|\.\d+)$/;

export interface TargetValidationResult {
  valid: boolean;
  error: string | null;
}

function hasControlChar(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) {
      return true;
    }
  }
  return false;
}

function validateHostSyntax(host: string): string | null {
  if (host.length === 0 || host.length > 253) {
    return 'Enter a valid domain hostname (1 to 253 characters)';
  }
  if (IPV4_PATTERN.test(host)) {
    return 'IP addresses are not valid domain targets';
  }
  if (host === 'localhost') {
    return 'localhost is not a valid domain target';
  }
  for (const suffix of REJECTED_PRIVATE_SUFFIXES) {
    if (host.endsWith(suffix)) {
      return `Private suffix "${suffix}" is not a valid domain target`;
    }
  }
  const labels = host.split('.');
  if (labels.length < 2) {
    return 'Target host must include a valid public suffix (for example, example.com)';
  }
  for (const label of labels) {
    if (!HOST_LABEL_PATTERN.test(label)) {
      return 'Target host contains invalid characters or label format';
    }
  }
  const tld = labels[labels.length - 1] ?? '';
  if (!TLD_PATTERN.test(tld)) {
    return 'Target host must end with a valid top-level domain';
  }
  return null;
}

export function validateDomainTarget(raw: string, scope: DomainScope): TargetValidationResult {
  if (hasControlChar(raw)) {
    return { valid: false, error: 'Target contains invalid control characters' };
  }

  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return { valid: false, error: 'Enter a target domain or URL to analyze' };
  }
  if (Array.from(raw).length > MAX_TARGET_RUNES) {
    return {
      valid: false,
      error: `Target exceeds maximum length of ${MAX_TARGET_RUNES} characters`,
    };
  }
  if (trimmed.startsWith('//')) {
    return {
      valid: false,
      error: 'Enter a domain or full http/https URL (protocol-relative "//" targets are not supported)',
    };
  }

  let candidate = trimmed;
  let afterScheme = trimmed;
  const schemeIdx = trimmed.indexOf('://');
  if (schemeIdx >= 0) {
    const prefix = trimmed.slice(0, schemeIdx);
    if (!/[/?#]/.test(prefix)) {
      const lowerScheme = prefix.toLowerCase();
      if (lowerScheme !== 'http' && lowerScheme !== 'https') {
        return {
          valid: false,
          error: `Unsupported URL scheme "${prefix}" (use http or https)`,
        };
      }
      afterScheme = trimmed.slice(schemeIdx + 3);
    } else {
      candidate = `https://${trimmed}`;
    }
  } else {
    candidate = `https://${trimmed}`;
  }

  const authorityEnd = afterScheme.search(/[/?#]/);
  const rawAuthority = authorityEnd >= 0 ? afterScheme.slice(0, authorityEnd) : afterScheme;
  if (rawAuthority.includes('@')) {
    return { valid: false, error: 'Target must not contain userinfo credentials' };
  }
  if (/[\s]/.test(rawAuthority)) {
    return { valid: false, error: 'Target host must not contain whitespace' };
  }
  if (rawAuthority.includes(':') || rawAuthority.includes('[') || rawAuthority.includes(']')) {
    return { valid: false, error: 'Target must not specify a port or IPv6 literal' };
  }

  let parsed: URL;
  try {
    parsed = new URL(candidate);
  } catch {
    return { valid: false, error: 'Enter a valid domain or URL' };
  }

  if (parsed.username !== '' || parsed.password !== '') {
    return { valid: false, error: 'Target must not contain userinfo credentials' };
  }
  if (parsed.port !== '') {
    return { valid: false, error: 'Target must not specify a port' };
  }

  const urlHost = parsed.hostname.toLowerCase().trim().replace(/\.$/, '');
  const urlHostError = validateHostSyntax(urlHost);
  if (urlHostError !== null) {
    return { valid: false, error: urlHostError };
  }

  const bareHost = urlHost.startsWith('www.') ? urlHost.slice(4) : urlHost;
  const bareHostError = validateHostSyntax(bareHost);
  if (bareHostError !== null) {
    return { valid: false, error: bareHostError };
  }

  const normPath = parsed.pathname.replace(/\/+$/, '');
  if (scope === 'subfolder' && normPath === '') {
    return { valid: false, error: SUBFOLDER_PATH_REQUIRED_ERROR };
  }

  return { valid: true, error: null };
}

function countFilterTerms(raw?: string): number {
  if (!raw) {
    return 0;
  }
  const cleaned = raw.replaceAll('\0', '');
  if (cleaned.trim().length === 0) {
    return 0;
  }
  return cleaned
    .split(/[,+]/)
    .map((part) => part.trim())
    .filter((part) => part.length > 0).length;
}

function hasNumber(value: number | undefined): boolean {
  return value !== undefined && Number.isFinite(value);
}

export function rankedKeywordsScopeSlots(scope: DomainScope): number {
  switch (scope) {
    case 'subdomains':
      return 0;
    case 'domain':
      return 1;
    case 'subfolder':
    case 'exact_url':
      return 4;
  }
}

export function relevantPagesScopeSlots(scope: DomainScope): number {
  switch (scope) {
    case 'subdomains':
      return 0;
    case 'domain':
      return 2;
    case 'subfolder':
    case 'exact_url':
      return 4;
  }
}

export function countRankedKeywordsConditions(
  scope: DomainScope,
  filters?: DomainRankedKeywordsFilter,
  search?: string,
): number {
  let count = rankedKeywordsScopeSlots(scope);

  if (filters) {
    count += countFilterTerms(filters.include);
    count += countFilterTerms(filters.exclude);

    if (filters.exclude_brand_terms) {
      for (const rawBrand of filters.exclude_brand_terms) {
        if (rawBrand.replaceAll('\0', '').trim().length > 0) {
          count += 1;
        }
      }
    }

    if (hasNumber(filters.min_vol)) count += 1;
    if (hasNumber(filters.max_vol)) count += 1;
    if (hasNumber(filters.min_traffic)) count += 1;
    if (hasNumber(filters.max_traffic)) count += 1;
    if (hasNumber(filters.min_cpc)) count += 1;
    if (hasNumber(filters.max_cpc)) count += 1;
    if (hasNumber(filters.min_kd)) count += 1;
    if (hasNumber(filters.max_kd)) count += 1;
    if (hasNumber(filters.min_rank)) count += 1;
    if (hasNumber(filters.max_rank)) count += 1;
  }

  if (search && search.replaceAll('\0', '').trim().length > 0) {
    count += 2;
  }

  return count;
}

export function countRelevantPagesConditions(
  scope: DomainScope,
  filters?: DomainRelevantPagesFilter,
  search?: string,
): number {
  let count = relevantPagesScopeSlots(scope);

  if (filters) {
    count += countFilterTerms(filters.include);
    count += countFilterTerms(filters.exclude);

    if (hasNumber(filters.min_traffic)) count += 1;
    if (hasNumber(filters.max_traffic)) count += 1;
    if (hasNumber(filters.min_vol)) count += 1;
    if (hasNumber(filters.max_vol)) count += 1;
  }

  if (search && search.replaceAll('\0', '').trim().length > 0) {
    count += 1;
  }

  return count;
}

export interface ParsedNumericFieldResult {
  value: number | undefined;
  error: string | null;
}

function validateOptionalIntDraft(
  raw: string,
  label: string,
  min: number,
  max?: number,
): ParsedNumericFieldResult {
  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return { value: undefined, error: null };
  }
  if (!STRICT_INT_PATTERN.test(trimmed)) {
    return { value: undefined, error: `${label} must be a whole integer.` };
  }
  const n = Number(trimmed);
  if (!Number.isSafeInteger(n)) {
    return { value: undefined, error: `${label} is out of supported integer range.` };
  }
  if (max !== undefined) {
    if (n < min || n > max) {
      return { value: undefined, error: `${label} must be between ${min} and ${max}.` };
    }
  } else if (n < min) {
    return { value: undefined, error: `${label} must be at least ${min}.` };
  }
  return { value: n, error: null };
}

function validateOptionalFloatDraft(
  raw: string,
  label: string,
  min: number,
): ParsedNumericFieldResult {
  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return { value: undefined, error: null };
  }
  if (!STRICT_FLOAT_PATTERN.test(trimmed)) {
    return { value: undefined, error: `${label} must be a valid number.` };
  }
  const n = Number(trimmed);
  if (!Number.isFinite(n)) {
    return { value: undefined, error: `${label} must be a finite number.` };
  }
  if (n < min) {
    return { value: undefined, error: `${label} must be at least ${min}.` };
  }
  return { value: n, error: null };
}

function validateIntRange(
  rawMin: string,
  rawMax: string,
  minLabel: string,
  maxLabel: string,
  minBound: number,
  maxBound?: number,
): { min: number | undefined; max: number | undefined; errors: string[] } {
  const minRes = validateOptionalIntDraft(rawMin, minLabel, minBound, maxBound);
  const maxRes = validateOptionalIntDraft(rawMax, maxLabel, minBound, maxBound);
  const errors: string[] = [];
  if (minRes.error) errors.push(minRes.error);
  if (maxRes.error) errors.push(maxRes.error);
  if (minRes.value !== undefined && maxRes.value !== undefined && minRes.value > maxRes.value) {
    errors.push(`${minLabel} (${minRes.value}) must not exceed ${maxLabel} (${maxRes.value}).`);
  }
  return { min: minRes.value, max: maxRes.value, errors };
}

function validateFloatRange(
  rawMin: string,
  rawMax: string,
  minLabel: string,
  maxLabel: string,
  minBound: number,
): { min: number | undefined; max: number | undefined; errors: string[] } {
  const minRes = validateOptionalFloatDraft(rawMin, minLabel, minBound);
  const maxRes = validateOptionalFloatDraft(rawMax, maxLabel, minBound);
  const errors: string[] = [];
  if (minRes.error) errors.push(minRes.error);
  if (maxRes.error) errors.push(maxRes.error);
  if (minRes.value !== undefined && maxRes.value !== undefined && minRes.value > maxRes.value) {
    errors.push(`${minLabel} (${minRes.value}) must not exceed ${maxLabel} (${maxRes.value}).`);
  }
  return { min: minRes.value, max: maxRes.value, errors };
}

export interface RankedKeywordsFilterDraft {
  search: string;
  include: string;
  exclude: string;
  minVol: string;
  maxVol: string;
  minTraffic: string;
  maxTraffic: string;
  minCpc: string;
  maxCpc: string;
  minKd: string;
  maxKd: string;
  minRank: string;
  maxRank: string;
}

export interface RelevantPagesFilterDraft {
  search: string;
  include: string;
  exclude: string;
  minTraffic: string;
  maxTraffic: string;
  minVol: string;
  maxVol: string;
}

export interface ValidatedDomainFilterDraft<T> {
  filters: T;
  search: string;
  errors: string[];
  valid: boolean;
}

export function validateRankedKeywordsFilterDraft(
  draft: RankedKeywordsFilterDraft,
): ValidatedDomainFilterDraft<DomainRankedKeywordsFilter> {
  const filters: DomainRankedKeywordsFilter = {};
  const errors: string[] = [];

  if (draft.include.trim()) filters.include = draft.include.trim();
  if (draft.exclude.trim()) filters.exclude = draft.exclude.trim();

  const vol = validateIntRange(draft.minVol, draft.maxVol, 'Min Vol', 'Max Vol', 0);
  errors.push(...vol.errors);
  if (vol.min !== undefined) filters.min_vol = vol.min;
  if (vol.max !== undefined) filters.max_vol = vol.max;

  const traffic = validateFloatRange(
    draft.minTraffic,
    draft.maxTraffic,
    'Min Traffic',
    'Max Traffic',
    0,
  );
  errors.push(...traffic.errors);
  if (traffic.min !== undefined) filters.min_traffic = traffic.min;
  if (traffic.max !== undefined) filters.max_traffic = traffic.max;

  const cpc = validateFloatRange(draft.minCpc, draft.maxCpc, 'Min CPC', 'Max CPC', 0);
  errors.push(...cpc.errors);
  if (cpc.min !== undefined) filters.min_cpc = cpc.min;
  if (cpc.max !== undefined) filters.max_cpc = cpc.max;

  const kd = validateIntRange(draft.minKd, draft.maxKd, 'Min KD', 'Max KD', 0, 100);
  errors.push(...kd.errors);
  if (kd.min !== undefined) filters.min_kd = kd.min;
  if (kd.max !== undefined) filters.max_kd = kd.max;

  const rank = validateIntRange(draft.minRank, draft.maxRank, 'Min Rank', 'Max Rank', 1);
  errors.push(...rank.errors);
  if (rank.min !== undefined) filters.min_rank = rank.min;
  if (rank.max !== undefined) filters.max_rank = rank.max;

  return {
    filters,
    search: draft.search.trim(),
    errors,
    valid: errors.length === 0,
  };
}

export function validateRelevantPagesFilterDraft(
  draft: RelevantPagesFilterDraft,
): ValidatedDomainFilterDraft<DomainRelevantPagesFilter> {
  const filters: DomainRelevantPagesFilter = {};
  const errors: string[] = [];

  if (draft.include.trim()) filters.include = draft.include.trim();
  if (draft.exclude.trim()) filters.exclude = draft.exclude.trim();

  const traffic = validateFloatRange(
    draft.minTraffic,
    draft.maxTraffic,
    'Min Traffic',
    'Max Traffic',
    0,
  );
  errors.push(...traffic.errors);
  if (traffic.min !== undefined) filters.min_traffic = traffic.min;
  if (traffic.max !== undefined) filters.max_traffic = traffic.max;

  const vol = validateIntRange(draft.minVol, draft.maxVol, 'Min Vol', 'Max Vol', 0);
  errors.push(...vol.errors);
  if (vol.min !== undefined) filters.min_vol = vol.min;
  if (vol.max !== undefined) filters.max_vol = vol.max;

  return {
    filters,
    search: draft.search.trim(),
    errors,
    valid: errors.length === 0,
  };
}

export interface ParsedCompetitorKeywordsResult {
  keywords: string[];
  error: string | null;
  valid: boolean;
}

export function parseCompetitorKeywords(raw: string): ParsedCompetitorKeywordsResult {
  const cleaned = raw.replaceAll('\0', '');
  const parts = cleaned.split(/[\r\n,]+/);
  const seen = new Set<string>();
  const keywords: string[] = [];

  for (const part of parts) {
    const normalized = part.trim().toLowerCase();
    if (!normalized) {
      continue;
    }
    if (Array.from(normalized).length > MAX_COMPETITOR_KEYWORD_CHARS) {
      return {
        keywords: [],
        error: `Each keyword must be ${MAX_COMPETITOR_KEYWORD_CHARS} characters or fewer.`,
        valid: false,
      };
    }
    if (seen.has(normalized)) {
      continue;
    }
    seen.add(normalized);
    keywords.push(normalized);
  }

  if (keywords.length < 1) {
    return {
      keywords: [],
      error: 'Enter at least 1 keyword (separated by newlines or commas).',
      valid: false,
    };
  }
  if (keywords.length > MAX_COMPETITOR_KEYWORDS) {
    return {
      keywords,
      error: `Enter at most ${MAX_COMPETITOR_KEYWORDS} unique keywords (currently ${keywords.length}).`,
      valid: false,
    };
  }

  return {
    keywords,
    error: null,
    valid: true,
  };
}

export function parseExcludeDomains(raw: string): {
  domains: string[];
  error: string | null;
  valid: boolean;
} {
  const cleaned = raw.replaceAll('\0', '');
  const parts = cleaned.split(/[\r\n,]+/);
  const seen = new Set<string>();
  const domains: string[] = [];

  for (const part of parts) {
    const item = part.trim();
    if (!item) {
      continue;
    }
    const key = item.toLowerCase();
    if (seen.has(key)) {
      continue;
    }
    seen.add(key);
    domains.push(item);
  }

  if (domains.length > MAX_EXCLUDE_DOMAINS) {
    return {
      domains,
      error: `Exclude at most ${MAX_EXCLUDE_DOMAINS} domains (currently ${domains.length}).`,
      valid: false,
    };
  }

  return {
    domains,
    error: null,
    valid: true,
  };
}

export function formatDomainApiError(err: unknown): { code: string; message: string } {
  if (err instanceof ApiError) {
    return {
      code: err.code,
      message: err.message,
    };
  }
  if (err instanceof Error) {
    return {
      code: 'REQUEST_ERROR',
      message: err.message,
    };
  }
  return {
    code: 'REQUEST_ERROR',
    message: 'An unexpected error occurred while fetching domain intelligence.',
  };
}

export function formatDomainNumber(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return 'N/A';
  }
  return Math.round(value).toLocaleString('en-US');
}

export function formatDomainDecimal(value: number | null | undefined, digits = 1): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return '-';
  }
  return value.toFixed(digits);
}

export function formatDomainCurrency(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return '-';
  }
  return `$${value.toFixed(2)}`;
}

export function formatDomainUSD(value: number, decimals = 4): string {
  return `$${value.toFixed(decimals)}`;
}

export function formatDomainTimestamp(iso: string | null | undefined): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return `${date.toISOString().replace('T', ' ').slice(0, 19)} UTC`;
}
