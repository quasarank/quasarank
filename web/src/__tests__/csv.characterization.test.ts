import { describe, expect, it } from 'vitest';
import { buildIssuesCsv } from '../features/audit/IssuesView';
import { serializeBacklinksCSV } from '../features/backlinks/backlinksValidation';
import { buildResearchCsv, buildSavedKeywordsCsv } from '../features/keywords/keywordsUtils';
import type {
  AuditIssue,
  BacklinkRow,
  KeywordResearchRow,
  SavedKeywordRow,
  SavedKeywordTag,
} from '../lib/api';

// Cleanup C2: every web export escapes cells through lib/csv escapeCsvCell
// (D5). Ordinary exports stay byte-identical to the pre-consolidation
// builders; hostile exports assert the D5 bytes. Each builder keeps its own
// line framing: keywords LF with a trailing newline, backlinks and audit CRLF
// with no trailing newline.

const HOSTILE: ReadonlyArray<string> = [
  '=HYPERLINK("http://example.com","x")',
  '  +1',
  '@cmd',
  '\tx',
  'a"b,c',
  'nul\u0000byte',
  '\nnext',
];

function researchRow(overrides: Partial<KeywordResearchRow>): KeywordResearchRow {
  return {
    keyword: 'acme sso',
    search_volume: null,
    cpc: null,
    competition: null,
    keyword_difficulty: null,
    intent: 'informational',
    trend: [],
    ...overrides,
  };
}

function savedRow(overrides: Partial<SavedKeywordRow>): SavedKeywordRow {
  return {
    id: 'kw-1',
    project_id: 'project-1',
    keyword: 'acme sso',
    location_code: 2840,
    language_code: 'en',
    created_at: '2026-11-01T00:00:00Z',
    search_volume: null,
    cpc: null,
    competition: null,
    keyword_difficulty: null,
    intent: null,
    monthly_searches: [],
    fetched_at: null,
    tags: [],
    ...overrides,
  };
}

function tag(id: string, name: string): SavedKeywordTag {
  return {
    id,
    project_id: 'project-1',
    name,
    normalized_name: name,
    color: null,
    created_at: '2026-11-01T00:00:00Z',
  };
}

function backlinkRow(overrides: Partial<BacklinkRow>): BacklinkRow {
  return {
    domain_from: 'h.example.org',
    url_from: 'https://h.example.org/',
    url_to: 'https://acme.example.com/',
    domain_from_rank: 1,
    page_from_rank: null,
    rank: 2,
    spam_score: 0,
    dofollow: false,
    anchor: 'anchor',
    first_seen: null,
    last_seen: null,
    lost_date: null,
    is_new: false,
    is_lost: false,
    is_broken: false,
    rel_attributes: [],
    ...overrides,
  };
}

function auditIssue(overrides: Partial<AuditIssue>): AuditIssue {
  return {
    id: 'issue-1',
    auditId: 'audit-1',
    pageId: null,
    pageUrl: 'https://acme.example.com/',
    issueType: 'missing-title',
    severity: 'info',
    detailsJson: null,
    ...overrides,
  };
}

describe('keywords buildResearchCsv', () => {
  it('keeps the ordinary export byte-identical', () => {
    const rows = [
      researchRow({
        keyword: 'acme sso',
        search_volume: 1200,
        cpc: 4.5,
        competition: 0.42,
        keyword_difficulty: 37,
        intent: 'commercial',
      }),
      researchRow({ keyword: 'audit log export', intent: '' }),
    ];
    expect(buildResearchCsv(rows)).toBe(
      'Keyword,Volume,CPC,Competition,Score,Intent\n' +
        'acme sso,1200,4.50,0.42,37,commercial\n' +
        'audit log export,,,,,unknown\n',
    );
    expect(buildResearchCsv(rows, 'Berlin, Germany')).toBe(
      'Keyword,"Volume (Berlin, Germany)","CPC (Berlin, Germany)","Competition (Berlin, Germany)",Score,Intent\n' +
        'acme sso,1200,4.50,0.42,37,commercial\n' +
        'audit log export,,,,,unknown\n',
    );
  });

  it('escapes the hostile export per D5', () => {
    const rows = HOSTILE.map((keyword) => researchRow({ keyword }));
    expect(buildResearchCsv(rows)).toBe(
      'Keyword,Volume,CPC,Competition,Score,Intent\n' +
        '"\'=HYPERLINK(""http://example.com"",""x"")",,,,,informational\n' +
        "'  +1,,,,,informational\n" +
        "'@cmd,,,,,informational\n" +
        "'\tx,,,,,informational\n" +
        '"a""b,c",,,,,informational\n' +
        'nulbyte,,,,,informational\n' +
        '"\'\nnext",,,,,informational\n',
    );
  });
});

describe('keywords buildSavedKeywordsCsv', () => {
  it('keeps the ordinary export byte-identical', () => {
    const rows = [
      savedRow({
        keyword: 'acme sso',
        search_volume: 1200,
        cpc: 4.5,
        competition: 0.42,
        keyword_difficulty: 37,
        intent: 'commercial',
        fetched_at: '2026-11-20T08:00:00Z',
        tags: [tag('t2', 'pricing'), tag('t1', 'brand')],
      }),
      savedRow({ keyword: 'audit log export' }),
    ];
    expect(buildSavedKeywordsCsv(rows)).toBe(
      'Keyword,Volume,CPC,Competition,Score,Intent,Tags,Fetched At\n' +
        'acme sso,1200,4.50,0.42,37,commercial,"brand, pricing",2026-11-20T08:00:00Z\n' +
        'audit log export,,,,,,,\n',
    );
  });
});

describe('backlinks serializeBacklinksCSV', () => {
  it('keeps the ordinary export byte-identical', () => {
    const rows = [
      backlinkRow({
        domain_from: 'partner.example.org',
        url_from: 'https://partner.example.org/blog/sso',
        url_to: 'https://acme.example.com/pricing',
        anchor: 'Acme SSO pricing',
        domain_from_rank: 512,
        rank: 140,
        spam_score: 3,
        dofollow: true,
        rel_attributes: ['nofollow', 'ugc'],
        first_seen: '2026-10-01',
        last_seen: '2026-11-20',
      }),
      backlinkRow({
        domain_from: 'news.example.net',
        url_from: 'https://news.example.net/path?a=1,2',
        url_to: 'https://acme.example.com/docs',
        anchor: 'Docs',
        domain_from_rank: null,
        rank: null,
        spam_score: null,
        is_lost: true,
        is_broken: true,
      }),
    ];
    expect(serializeBacklinksCSV(rows)).toBe(
      'domain_from,url_from,url_to,anchor,domain_from_rank,rank,spam_score,dofollow,is_lost,is_broken,rel_attributes,first_seen,last_seen\r\n' +
        'partner.example.org,https://partner.example.org/blog/sso,https://acme.example.com/pricing,Acme SSO pricing,512,140,3,true,false,false,nofollow; ugc,2026-10-01,2026-11-20\r\n' +
        'news.example.net,"https://news.example.net/path?a=1,2",https://acme.example.com/docs,Docs,,,,false,true,true,,,',
    );
  });

  it('escapes the hostile export per D5', () => {
    const rows = [
      ...HOSTILE.map((anchor) => backlinkRow({ anchor })),
      backlinkRow({ anchor: 'negative score', spam_score: -1 }),
    ];
    const prefix = 'h.example.org,https://h.example.org/,https://acme.example.com/,';
    expect(serializeBacklinksCSV(rows)).toBe(
      'domain_from,url_from,url_to,anchor,domain_from_rank,rank,spam_score,dofollow,is_lost,is_broken,rel_attributes,first_seen,last_seen\r\n' +
        `${prefix}"'=HYPERLINK(""http://example.com"",""x"")",1,2,0,false,false,false,,,\r\n` +
        `${prefix}'  +1,1,2,0,false,false,false,,,\r\n` +
        `${prefix}'@cmd,1,2,0,false,false,false,,,\r\n` +
        `${prefix}'\tx,1,2,0,false,false,false,,,\r\n` +
        `${prefix}"a""b,c",1,2,0,false,false,false,,,\r\n` +
        `${prefix}nulbyte,1,2,0,false,false,false,,,\r\n` +
        `${prefix}"'\nnext",1,2,0,false,false,false,,,\r\n` +
        `${prefix}negative score,1,2,-1,false,false,false,,,`,
    );
  });
});

describe('audit buildIssuesCsv', () => {
  it('keeps the ordinary export byte-identical', () => {
    const rows = [
      auditIssue({
        severity: 'critical',
        issueType: 'broken-internal-link',
        pageUrl: 'https://acme.example.com/docs',
        detailsJson: { statusCode: 404, targetUrl: 'https://acme.example.com/old' },
      }),
      auditIssue({
        severity: 'critical',
        pageUrl: 'https://acme.example.com/pricing?plan=team,annual',
      }),
      auditIssue({ severity: 'warning', detailsJson: { title: 'Acme' } }),
    ];
    expect(buildIssuesCsv(rows)).toBe(
      'Severity,Issue Type,Rule Title,Page URL,Details\r\n' +
        'critical,broken-internal-link,Broken internal link,https://acme.example.com/docs,HTTP 404 | Target: https://acme.example.com/old\r\n' +
        'critical,missing-title,Missing title tag,"https://acme.example.com/pricing?plan=team,annual",\r\n' +
        'warning,missing-title,Missing title tag,https://acme.example.com/,"Title: ""Acme"""',
    );
  });

  it('escapes the hostile export per D5', () => {
    const rows = HOSTILE.map((detailsJson) => auditIssue({ detailsJson }));
    const prefix = 'info,missing-title,Missing title tag,https://acme.example.com/,';
    expect(buildIssuesCsv(rows)).toBe(
      'Severity,Issue Type,Rule Title,Page URL,Details\r\n' +
        `${prefix}"'=HYPERLINK(""http://example.com"",""x"")"\r\n` +
        `${prefix}'  +1\r\n` +
        `${prefix}'@cmd\r\n` +
        `${prefix}'\tx\r\n` +
        `${prefix}"a""b,c"\r\n` +
        `${prefix}nulbyte\r\n` +
        `${prefix}"'\nnext"`,
    );
  });
});
