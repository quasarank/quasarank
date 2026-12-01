import {
  ApiError,
  type BacklinkRow,
  type BacklinksListFilter,
  type BacklinksScope,
  type ReferringDomainsFilter,
  type TopPagesFilter,
} from '../../lib/api';

export const MAX_BACKLINKS_FILTER_CONDITIONS = 8;
export const DEFAULT_BACKLINKS_SPAM_THRESHOLD = 40;

export const EXACT_URL_QUERY_OR_FRAGMENT_ERROR =
  'Remove the query string or fragment (? or #) to look up an exact page';
export const SUBFOLDER_PATH_REQUIRED_ERROR =
  'Subfolder scope requires a non-root path (for example, acme.example.com/docs)';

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
    return 'IP addresses are not valid backlink targets';
  }
  if (host === 'localhost') {
    return 'localhost is not a valid backlink target';
  }
  for (const suffix of REJECTED_PRIVATE_SUFFIXES) {
    if (host.endsWith(suffix)) {
      return `Private suffix "${suffix}" is not a valid backlink target`;
    }
  }
  const labels = host.split('.');
  if (labels.length < 2) {
    return 'Target host must include a valid public suffix (for example, acme.example.com)';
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

export function validateBacklinksTarget(
  rawTarget: string,
  scope: BacklinksScope,
): TargetValidationResult {
  if (hasControlChar(rawTarget)) {
    return { valid: false, error: 'Target contains invalid control characters' };
  }

  const trimmed = rawTarget.trim();
  if (trimmed.length === 0) {
    return { valid: false, error: 'Enter a target domain or URL to analyze' };
  }
  if (Array.from(rawTarget).length > MAX_TARGET_RUNES) {
    return {
      valid: false,
      error: `Target exceeds maximum length of ${MAX_TARGET_RUNES} characters`,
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

  if (scope === 'exact_url' && (trimmed.includes('?') || trimmed.includes('#'))) {
    return { valid: false, error: EXACT_URL_QUERY_OR_FRAGMENT_ERROR };
  }

  return { valid: true, error: null };
}

function countCommaTerms(raw?: string): number {
  if (!raw) {
    return 0;
  }
  const cleaned = raw.replaceAll('\0', '');
  if (cleaned.trim().length === 0) {
    return 0;
  }
  return cleaned
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0).length;
}

function hasNumber(value: number | undefined): boolean {
  return value !== undefined && Number.isFinite(value);
}

export function countBacklinksFilterConditions(
  scope: BacklinksScope,
  hideSpam: boolean,
  filters?: BacklinksListFilter,
): number {
  let count = 0;
  if (scope === 'subfolder') {
    count += 4;
  }
  if (hideSpam) {
    count += 2;
  }
  if (!filters) {
    return count;
  }

  count += countCommaTerms(filters.include);
  count += countCommaTerms(filters.exclude);

  if (hasNumber(filters.min_domain_rank)) count += 1;
  if (hasNumber(filters.max_domain_rank)) count += 1;
  if (hasNumber(filters.min_link_authority)) count += 1;
  if (hasNumber(filters.max_link_authority)) count += 1;
  if (hasNumber(filters.min_spam_score)) count += 1;
  if (hasNumber(filters.max_spam_score)) count += 1;

  if (filters.link_type === 'dofollow' || filters.link_type === 'nofollow') {
    count += 1;
  }
  if (filters.hide_lost === true) {
    count += 1;
  }
  if (filters.hide_broken === true) {
    count += 1;
  }
  if (filters.domain_from && filters.domain_from.trim().length > 0) {
    count += 1;
  }

  return count;
}

export function countReferringDomainsFilterConditions(
  hideSpam: boolean,
  filters?: ReferringDomainsFilter,
): number {
  let count = hideSpam ? 1 : 0;
  if (!filters) {
    return count;
  }

  count += countCommaTerms(filters.include);
  count += countCommaTerms(filters.exclude);

  if (hasNumber(filters.min_backlinks)) count += 1;
  if (hasNumber(filters.max_backlinks)) count += 1;
  if (hasNumber(filters.min_rank)) count += 1;
  if (hasNumber(filters.max_rank)) count += 1;
  if (hasNumber(filters.min_spam_score)) count += 1;
  if (hasNumber(filters.max_spam_score)) count += 1;

  return count;
}

export function countTopPagesFilterConditions(
  scope: BacklinksScope,
  filters?: TopPagesFilter,
): number {
  let count = scope === 'subfolder' ? 4 : 0;
  if (!filters) {
    return count;
  }

  count += countCommaTerms(filters.include);
  count += countCommaTerms(filters.exclude);

  if (hasNumber(filters.min_backlinks)) count += 1;
  if (hasNumber(filters.max_backlinks)) count += 1;
  if (hasNumber(filters.min_referring_domains)) count += 1;
  if (hasNumber(filters.max_referring_domains)) count += 1;
  if (hasNumber(filters.min_rank)) count += 1;
  if (hasNumber(filters.max_rank)) count += 1;

  return count;
}

function hasLeadingFormulaPrefix(raw: string): boolean {
  for (let i = 0; i < raw.length; i += 1) {
    const code = raw.charCodeAt(i);
    const ch = raw[i] ?? '';
    if (code <= 0x20 || code === 0x7f || /\s/.test(ch)) {
      continue;
    }
    return ch === '=' || ch === '+' || ch === '-' || ch === '@';
  }
  return false;
}

function neutralizeCSVFormula(raw: string): string {
  if (raw.length === 0) {
    return raw;
  }
  if (hasLeadingFormulaPrefix(raw) || raw.startsWith('\t') || raw.startsWith('\r')) {
    return `'${raw}`;
  }
  return raw;
}

function escapeCSVCell(value: string | number | boolean | null | undefined): string {
  const raw = value === null || value === undefined ? '' : String(value);
  const safe = neutralizeCSVFormula(raw);
  if (/[",\r\n]/.test(safe)) {
    return `"${safe.replace(/"/g, '""')}"`;
  }
  return safe;
}

const BACKLINKS_CSV_HEADERS = [
  'domain_from',
  'url_from',
  'url_to',
  'anchor',
  'domain_from_rank',
  'rank',
  'spam_score',
  'dofollow',
  'is_lost',
  'is_broken',
  'rel_attributes',
  'first_seen',
  'last_seen',
] as const;

export function serializeBacklinksCSV(rows: readonly BacklinkRow[]): string {
  const lines: string[] = [BACKLINKS_CSV_HEADERS.join(',')];
  for (const row of rows) {
    const cells = [
      row.domain_from,
      row.url_from,
      row.url_to,
      row.anchor,
      row.domain_from_rank,
      row.rank,
      row.spam_score,
      row.dofollow,
      row.is_lost,
      row.is_broken,
      row.rel_attributes.join('; '),
      row.first_seen,
      row.last_seen,
    ];
    lines.push(cells.map((cell) => escapeCSVCell(cell)).join(','));
  }
  return lines.join('\r\n');
}

const STRICT_INT_PATTERN = /^-?\d+$/;

export interface ParsedIntFieldResult {
  value: number | undefined;
  error: string | null;
}

export function validateOptionalIntDraft(
  raw: string,
  label: string,
  min: number,
  max?: number,
): ParsedIntFieldResult {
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

export interface ParsedIntRangeResult {
  min: number | undefined;
  max: number | undefined;
  errors: string[];
}

export function validateIntRangeDraft(
  rawMin: string,
  rawMax: string,
  minLabel: string,
  maxLabel: string,
  minBound: number,
  maxBound?: number,
): ParsedIntRangeResult {
  const minRes = validateOptionalIntDraft(rawMin, minLabel, minBound, maxBound);
  const maxRes = validateOptionalIntDraft(rawMax, maxLabel, minBound, maxBound);
  const errors: string[] = [];
  if (minRes.error) {
    errors.push(minRes.error);
  }
  if (maxRes.error) {
    errors.push(maxRes.error);
  }
  if (minRes.value !== undefined && maxRes.value !== undefined && minRes.value > maxRes.value) {
    errors.push(`${minLabel} (${minRes.value}) must not exceed ${maxLabel} (${maxRes.value}).`);
  }
  return {
    min: minRes.value,
    max: maxRes.value,
    errors,
  };
}

export interface BacklinksFilterDraft {
  include: string;
  exclude: string;
  minDomainRank: string;
  maxDomainRank: string;
  minLinkAuthority: string;
  maxLinkAuthority: string;
  minSpamScore: string;
  maxSpamScore: string;
  linkType: '' | 'dofollow' | 'nofollow';
  hideLost: boolean;
  hideBroken: boolean;
  domainFrom: string;
}

export interface ReferringDomainsFilterDraft {
  include: string;
  exclude: string;
  minBacklinks: string;
  maxBacklinks: string;
  minRank: string;
  maxRank: string;
  minSpamScore: string;
  maxSpamScore: string;
}

export interface TopPagesFilterDraft {
  include: string;
  exclude: string;
  minBacklinks: string;
  maxBacklinks: string;
  minReferringDomains: string;
  maxReferringDomains: string;
  minRank: string;
  maxRank: string;
}

export interface ValidatedFilterDraft<T> {
  filters: T;
  errors: string[];
  valid: boolean;
}

export function validateBacklinksFilterDraft(
  draft: BacklinksFilterDraft,
): ValidatedFilterDraft<BacklinksListFilter> {
  const filters: BacklinksListFilter = {};
  const errors: string[] = [];

  if (draft.include.trim()) filters.include = draft.include.trim();
  if (draft.exclude.trim()) filters.exclude = draft.exclude.trim();

  const drRange = validateIntRangeDraft(
    draft.minDomainRank,
    draft.maxDomainRank,
    'Min DR',
    'Max DR',
    0,
    100,
  );
  errors.push(...drRange.errors);
  if (drRange.min !== undefined) filters.min_domain_rank = drRange.min;
  if (drRange.max !== undefined) filters.max_domain_rank = drRange.max;

  const laRange = validateIntRangeDraft(
    draft.minLinkAuthority,
    draft.maxLinkAuthority,
    'Min Rank',
    'Max Rank',
    0,
    100,
  );
  errors.push(...laRange.errors);
  if (laRange.min !== undefined) filters.min_link_authority = laRange.min;
  if (laRange.max !== undefined) filters.max_link_authority = laRange.max;

  const spamRange = validateIntRangeDraft(
    draft.minSpamScore,
    draft.maxSpamScore,
    'Min Spam',
    'Max Spam',
    0,
    100,
  );
  errors.push(...spamRange.errors);
  if (spamRange.min !== undefined) filters.min_spam_score = spamRange.min;
  if (spamRange.max !== undefined) filters.max_spam_score = spamRange.max;

  if (draft.linkType === 'dofollow' || draft.linkType === 'nofollow') {
    filters.link_type = draft.linkType;
  }
  if (draft.hideLost) filters.hide_lost = true;
  if (draft.hideBroken) filters.hide_broken = true;
  if (draft.domainFrom.trim()) filters.domain_from = draft.domainFrom.trim();

  return {
    filters,
    errors,
    valid: errors.length === 0,
  };
}

export function validateReferringDomainsFilterDraft(
  draft: ReferringDomainsFilterDraft,
): ValidatedFilterDraft<ReferringDomainsFilter> {
  const filters: ReferringDomainsFilter = {};
  const errors: string[] = [];

  if (draft.include.trim()) filters.include = draft.include.trim();
  if (draft.exclude.trim()) filters.exclude = draft.exclude.trim();

  const blRange = validateIntRangeDraft(
    draft.minBacklinks,
    draft.maxBacklinks,
    'Min Backlinks',
    'Max Backlinks',
    0,
  );
  errors.push(...blRange.errors);
  if (blRange.min !== undefined) filters.min_backlinks = blRange.min;
  if (blRange.max !== undefined) filters.max_backlinks = blRange.max;

  const rankRange = validateIntRangeDraft(
    draft.minRank,
    draft.maxRank,
    'Min Rank',
    'Max Rank',
    0,
    100,
  );
  errors.push(...rankRange.errors);
  if (rankRange.min !== undefined) filters.min_rank = rankRange.min;
  if (rankRange.max !== undefined) filters.max_rank = rankRange.max;

  const spamRange = validateIntRangeDraft(
    draft.minSpamScore,
    draft.maxSpamScore,
    'Min Spam',
    'Max Spam',
    0,
    100,
  );
  errors.push(...spamRange.errors);
  if (spamRange.min !== undefined) filters.min_spam_score = spamRange.min;
  if (spamRange.max !== undefined) filters.max_spam_score = spamRange.max;

  return {
    filters,
    errors,
    valid: errors.length === 0,
  };
}

export function validateTopPagesFilterDraft(
  draft: TopPagesFilterDraft,
): ValidatedFilterDraft<TopPagesFilter> {
  const filters: TopPagesFilter = {};
  const errors: string[] = [];

  if (draft.include.trim()) filters.include = draft.include.trim();
  if (draft.exclude.trim()) filters.exclude = draft.exclude.trim();

  const blRange = validateIntRangeDraft(
    draft.minBacklinks,
    draft.maxBacklinks,
    'Min Backlinks',
    'Max Backlinks',
    0,
  );
  errors.push(...blRange.errors);
  if (blRange.min !== undefined) filters.min_backlinks = blRange.min;
  if (blRange.max !== undefined) filters.max_backlinks = blRange.max;

  const rdRange = validateIntRangeDraft(
    draft.minReferringDomains,
    draft.maxReferringDomains,
    'Min Domains',
    'Max Domains',
    0,
  );
  errors.push(...rdRange.errors);
  if (rdRange.min !== undefined) filters.min_referring_domains = rdRange.min;
  if (rdRange.max !== undefined) filters.max_referring_domains = rdRange.max;

  const rankRange = validateIntRangeDraft(
    draft.minRank,
    draft.maxRank,
    'Min Rank',
    'Max Rank',
    0,
    100,
  );
  errors.push(...rankRange.errors);
  if (rankRange.min !== undefined) filters.min_rank = rankRange.min;
  if (rankRange.max !== undefined) filters.max_rank = rankRange.max;

  return {
    filters,
    errors,
    valid: errors.length === 0,
  };
}

export function parseOptionalInt(raw: string, min: number, max?: number): number | undefined {
  return validateOptionalIntDraft(raw, 'Value', min, max).value;
}

export function formatBacklinksNumber(value: number | null | undefined): string {
  if (value === null || value === undefined) {
    return 'N/A';
  }
  return value.toLocaleString('en-US');
}

export function formatBacklinksDate(iso: string | null | undefined): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return date.toISOString().slice(0, 10);
}

export function formatBacklinksTimestamp(iso: string | null | undefined): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return `${date.toISOString().replace('T', ' ').slice(0, 19)} UTC`;
}

export function formatBacklinksUSD(value: number, decimals = 4): string {
  return `$${value.toFixed(decimals)}`;
}

export function formatBacklinksApiError(error: unknown): { code: string; message: string } {
  if (error instanceof ApiError) {
    return {
      code: error.code,
      message: error.message,
    };
  }
  if (error instanceof Error) {
    return {
      code: 'REQUEST_ERROR',
      message: error.message,
    };
  }
  return {
    code: 'REQUEST_ERROR',
    message: 'An unexpected error occurred while fetching backlinks data.',
  };
}
