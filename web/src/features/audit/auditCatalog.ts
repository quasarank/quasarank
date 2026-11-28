import type { AuditErrorCode, AuditPhase, IssueSeverity } from '../../lib/api';

export interface AuditRuleSpec {
  code: string;
  severity: IssueSeverity;
  category: string;
  phase: string;
  title: string;
  explanation: string;
  howToFix: string;
}

export const AUDIT_RULE_CATALOG: readonly AuditRuleSpec[] = [
  // Critical (4)
  {
    code: 'blocked-page',
    severity: 'critical',
    category: 'Access & Crawl',
    phase: 'P2',
    title: 'Crawler was blocked',
    explanation:
      'The site returned a bot challenge or access denial (for example, a WAF challenge or HTTP 403) instead of the page. This page could not be audited, and other crawlers such as search engines may face similar friction.',
    howToFix:
      'If you own this site, allowlist the "Quasarank-Audit" user agent in your WAF or bot-protection settings, then re-run the audit.',
  },
  {
    code: 'server-error',
    severity: 'critical',
    category: 'HTTP Status',
    phase: 'P2',
    title: 'Server error (5xx)',
    explanation:
      'The page returned a 5xx server error. Search engines that repeatedly see server errors crawl the site less frequently and may drop the page from the index.',
    howToFix:
      'Check the server logs for this URL and fix the underlying error. If the page is gone, return a 404 or 410 or redirect it to a relevant live page instead of returning a 5xx error.',
  },
  {
    code: 'broken-internal-link',
    severity: 'critical',
    category: 'Links',
    phase: 'P4',
    title: 'Broken internal link',
    explanation:
      'This page links to an internal URL that returns an error status (4xx or 5xx). Broken links waste crawl budget, leak link equity, and frustrate users.',
    howToFix:
      'Update the link to point at the correct live URL, or remove it. If the target was moved, prefer linking directly to the new URL rather than relying on a redirect.',
  },
  {
    code: 'missing-title',
    severity: 'critical',
    category: 'Head Tags',
    phase: 'P2',
    title: 'Missing title tag',
    explanation:
      'The page has no <title>. The title is a primary on-page relevance signal and the headline shown in search results; without it search engines generate one automatically.',
    howToFix:
      'Add a unique, descriptive <title> of roughly 50-60 characters that includes the page\'s primary topic.',
  },

  // Warning (20)
  {
    code: 'javascript-rendering-suspected',
    severity: 'warning',
    category: 'Rendering',
    phase: 'P2',
    title: 'Content may require JavaScript',
    explanation:
      'The page\'s HTML contains a JavaScript app container with very little readable content and no headings, links, or images. The page may load its content in the browser, so HTML content checks were skipped.',
    howToFix:
      'If this audit did not render JavaScript, start a new audit with "Render JavaScript" enabled to inspect loaded content. For reliable crawling, serve important content and navigation in the initial HTML via server-side rendering or prerendering.',
  },
  {
    code: 'rate-limited-page',
    severity: 'warning',
    category: 'Access & Crawl',
    phase: 'P2',
    title: 'Rate limited (429)',
    explanation:
      'The server answered 429 Too Many Requests, so this page could not be audited. The crawler paused for the server\'s Retry-After interval and tried the page once more before moving on.',
    howToFix:
      'Raise the rate limit for crawlers or allowlist the "Quasarank-Audit" user agent in your rate-limiting rules, then re-run the audit. Re-running with fewer pages also helps when limits are strict.',
  },
  {
    code: 'crawl-rate-limited',
    severity: 'warning',
    category: 'Crawl Stop',
    phase: 'P4',
    title: 'Crawl stopped early: rate limit',
    explanation:
      'The site refused several pages in a row with 429 Too Many Requests, or kept the crawler waiting for too long, so the audit stopped requesting pages. This report is incomplete; unvisited URLs are not recorded as broken or rate limited.',
    howToFix:
      'Re-run the audit after the site\'s rate limit resets, or allowlist the "Quasarank-Audit" crawler in your origin or WAF rate-limiting policy.',
  },
  {
    code: 'crawl-time-limit',
    severity: 'warning',
    category: 'Crawl Stop',
    phase: 'P4',
    title: 'Crawl stopped early: time limit',
    explanation:
      'Audits that render JavaScript stop crawling after 22 hours, and this one reached that limit. This report is incomplete; URLs not fetched are not recorded as broken.',
    howToFix:
      'Re-run the audit with a lower page limit, or without Render JavaScript if the site\'s content and links are already present in its initial HTML.',
  },
  {
    code: 'crawl-credits-exhausted',
    severity: 'warning',
    category: 'Crawl Stop',
    phase: 'P4',
    title: 'Crawl stopped early: cost limit reached',
    explanation:
      'Many pages on this site used the JavaScript renderer, so the audit reached its configured render credit or quota limit and stopped.',
    howToFix:
      'If the site does not require JavaScript to render its core content, re-run with Render JavaScript disabled or increase the configured render budget.',
  },
  {
    code: 'crawl-page-limit',
    severity: 'warning',
    category: 'Crawl Stop',
    phase: 'P4',
    title: 'Crawl stopped early: page limit',
    explanation:
      'The audit reached its page limit before visiting every discovered URL, so this report covers only part of the site. Orphan pages are not checked on a partial crawl.',
    howToFix:
      'Re-run the audit with a higher page limit. If it is already at the maximum, add exclude paths or a robots.txt group for the "Quasarank-Audit" user agent disallowing low-value sections such as tag archives or filtered listings.',
  },
  {
    code: 'broken-page',
    severity: 'warning',
    category: 'HTTP Status',
    phase: 'P2',
    title: 'Page returns an error (4xx)',
    explanation:
      'This crawled URL returned a client error (such as 404). If it is referenced from your sitemap or internal links, crawlers keep wasting requests on it.',
    howToFix:
      'If the page should exist, restore it. If it is intentionally gone, remove it from the sitemap and internal links, and consider a 301 redirect to the closest live page.',
  },
  {
    code: 'duplicate-title',
    severity: 'warning',
    category: 'Duplicates',
    phase: 'P4',
    title: 'Duplicate title',
    explanation:
      'Multiple pages share the same title tag. Search engines use titles to differentiate pages; duplicates make pages compete with each other and depress click-through rates.',
    howToFix:
      'Write a unique title for each page describing its specific content. For templated pages, include the distinguishing attribute (name, category, or location) in the template.',
  },
  {
    code: 'duplicate-meta-description',
    severity: 'warning',
    category: 'Duplicates',
    phase: 'P4',
    title: 'Duplicate meta description',
    explanation:
      'Multiple pages share the same meta description, so search results show identical snippets and users cannot tell the pages apart.',
    howToFix:
      'Write a unique meta description per page, or remove the duplicated description so search engines generate a snippet from the page\'s actual content.',
  },
  {
    code: 'duplicate-content',
    severity: 'warning',
    category: 'Duplicates',
    phase: 'P4',
    title: 'Duplicate page content',
    explanation:
      'Two or more URLs serve identical normalized visible text. Search engines pick one version to index and ignore the rest, splitting ranking signals across duplicates.',
    howToFix:
      'Consolidate duplicates by picking a canonical URL, adding rel=canonical from variants, and applying 301 redirects where appropriate (trailing-slash, query parameter, http/https, or www variants).',
  },
  {
    code: 'missing-meta-description',
    severity: 'warning',
    category: 'Head Tags',
    phase: 'P2',
    title: 'Missing meta description',
    explanation:
      'The page has no meta description. Search engines assemble a snippet from body text, which is often less compelling and can reduce click-through rate.',
    howToFix:
      'Add a meta description of roughly 70-160 characters that summarizes the page and gives searchers a clear reason to click.',
  },
  {
    code: 'missing-h1',
    severity: 'warning',
    category: 'Headings',
    phase: 'P2',
    title: 'Missing H1 heading',
    explanation:
      'The page has no non-empty H1 heading. The H1 signals the page\'s primary topic to users and search engines.',
    howToFix:
      'Add a single non-empty H1 that states the page\'s main topic, aligned with the title tag.',
  },
  {
    code: 'multiple-h1',
    severity: 'warning',
    category: 'Headings',
    phase: 'P2',
    title: 'Multiple H1 headings',
    explanation:
      'The page has more than one H1, which dilutes the primary heading hierarchy and often reflects a templating mistake (such as marking both a logo and a headline as H1).',
    howToFix:
      'Keep one H1 for the page\'s main heading and demote secondary headings to H2/H3 (or non-heading elements for logos).',
  },
  {
    code: 'redirect-chain',
    severity: 'warning',
    category: 'Redirects',
    phase: 'P4',
    title: 'Redirect chain',
    explanation:
      'Reaching the final page requires two or more consecutive redirects. Each hop adds latency, leaks link equity, and burns crawl budget.',
    howToFix:
      'Point the initial URL and any internal links directly at the final destination so there is at most one redirect hop.',
  },
  {
    code: 'redirect-loop',
    severity: 'warning',
    category: 'Redirects',
    phase: 'P4',
    title: 'Redirect loop',
    explanation:
      'This redirect eventually points back to an earlier URL in the chain, so the page never resolves and browsers and crawlers abort with an error.',
    howToFix:
      'Trace the redirect rules for this URL and break the cycle so the chain terminates cleanly at a live 200 page.',
  },
  {
    code: 'canonical-conflict',
    severity: 'warning',
    category: 'Indexability',
    phase: 'P2',
    title: 'Conflicting canonical signals',
    explanation:
      'The page declares different canonical URLs in its HTML <link rel=canonical> and its HTTP Link header. When canonical signals conflict, search engines may ignore both.',
    howToFix:
      'Pick one canonical URL and declare it consistently in a single place (typically the HTML head), removing or aligning the conflicting header or tag.',
  },
  {
    code: 'thin-content',
    severity: 'warning',
    category: 'Content',
    phase: 'P2',
    title: 'Thin content',
    explanation:
      'The page has very little visible text (under 150 words). Thin pages rarely rank well and may also indicate client-side content invisible to plain-HTML crawlers.',
    howToFix:
      'Expand the page with genuinely useful content, mark it noindex, or consolidate it into a stronger page. If content is rendered by JavaScript, ensure it is server-rendered or pre-rendered.',
  },
  {
    code: 'images-missing-alt',
    severity: 'warning',
    category: 'Content',
    phase: 'P2',
    title: 'Images missing alt text',
    explanation:
      'One or more images on the page lack alt attributes. Alt text is required for accessibility and helps search engines understand image content.',
    howToFix:
      'Add descriptive alt text to meaningful images; use an empty alt attribute (alt="") only for purely decorative images.',
  },
  {
    code: 'orphan-page',
    severity: 'warning',
    category: 'Structure',
    phase: 'P4',
    title: 'Orphan page',
    explanation:
      'No crawled page links or redirects to this URL; it was only discoverable via the sitemap. Orphan pages receive weak crawl attention and no internal link equity.',
    howToFix:
      'Link to this page from relevant navigation, category, or hub pages, or remove it from the sitemap if it should not be indexed.',
  },
  {
    code: 'no-outgoing-links',
    severity: 'warning',
    category: 'Structure',
    phase: 'P2',
    title: 'Page has no outgoing links',
    explanation:
      'The page contains no links at all, creating a dead end where link equity stops and crawlers have no paths to follow.',
    howToFix:
      'Add links to related pages, the parent category, or the homepage. If navigation is rendered by JavaScript, ensure links also exist in the server-rendered HTML.',
  },

  // Info (9)
  {
    code: 'title-too-long',
    severity: 'info',
    category: 'Head Tags',
    phase: 'P2',
    title: 'Title too long',
    explanation:
      'The title exceeds 60 characters, so search results may truncate the ending mid-phrase.',
    howToFix:
      'Shorten the title to roughly 50-60 characters, front-loading the most important words.',
  },
  {
    code: 'title-too-short',
    severity: 'info',
    category: 'Head Tags',
    phase: 'P2',
    title: 'Title too short',
    explanation:
      'The title is under 10 characters, which is usually too generic to describe the page or attract clicks.',
    howToFix:
      'Expand the title into a descriptive phrase of roughly 30-60 characters that states what the page offers.',
  },
  {
    code: 'meta-description-too-long',
    severity: 'info',
    category: 'Head Tags',
    phase: 'P2',
    title: 'Meta description too long',
    explanation:
      'The meta description exceeds 160 characters, so search engines are likely to truncate the snippet.',
    howToFix:
      'Trim the description to roughly 70-160 characters while preserving the core message and call to action.',
  },
  {
    code: 'meta-description-too-short',
    severity: 'info',
    category: 'Head Tags',
    phase: 'P2',
    title: 'Meta description too short',
    explanation:
      'The meta description is under 70 characters. Short descriptions underuse snippet space and are often replaced by search engines with body text.',
    howToFix:
      'Expand the description to roughly 70-160 characters summarizing the page and why a user should click.',
  },
  {
    code: 'heading-order-skip',
    severity: 'info',
    category: 'Headings',
    phase: 'P2',
    title: 'Heading levels skip',
    explanation:
      'The heading hierarchy skips levels (for example, an H4 directly following an H2). This weakens document outline clarity for accessibility tools and parsers.',
    howToFix:
      'Adjust heading levels so they descend one step at a time (H1 -> H2 -> H3) without skipping levels.',
  },
  {
    code: 'slow-response',
    severity: 'info',
    category: 'Performance',
    phase: 'P2',
    title: 'Slow server response',
    explanation:
      'The response took over 1.5 seconds. Slow time-to-first-byte degrades downstream performance metrics and slows crawling on large sites.',
    howToFix:
      'Investigate server and database latency and caching for this route; serving cached or statically generated HTML typically resolves slow responses.',
  },
  {
    code: 'noindex-page',
    severity: 'info',
    category: 'Indexability',
    phase: 'P2',
    title: 'Page is noindex',
    explanation:
      'The page instructs search engines not to index it via a robots meta tag or X-Robots-Tag header. This is informational when intentional.',
    howToFix:
      'If this page should rank, remove the noindex directive. If it is intentionally excluded (admin, thank-you, or filter views), no action is needed.',
  },
  {
    code: 'canonicalized-page',
    severity: 'info',
    category: 'Indexability',
    phase: 'P2',
    title: 'Canonicalized to another URL',
    explanation:
      'The page declares a different URL as its canonical, asking search engines to index that target URL instead.',
    howToFix:
      'If this page should rank on its own, set its canonical URL to itself. Otherwise, no action is needed.',
  },
  {
    code: 'deep-page',
    severity: 'info',
    category: 'Structure',
    phase: 'P2',
    title: 'Page is deep in the site structure',
    explanation:
      'The page is 5 or more clicks from the start URL. Deep pages are crawled less often and receive less internal link equity.',
    howToFix:
      'Add internal links from higher-level pages (hubs, category pages, or navigation) to flatten the path to this page.',
  },
];

export const AUDIT_RULE_MAP: ReadonlyMap<string, AuditRuleSpec> = new Map(
  AUDIT_RULE_CATALOG.map((rule) => [rule.code, rule]),
);

export function getAuditRuleSpec(
  issueType: string,
  fallbackSeverity: IssueSeverity = 'info',
): AuditRuleSpec {
  const existing = AUDIT_RULE_MAP.get(issueType);
  if (existing) {
    return existing;
  }
  return {
    code: issueType,
    severity: fallbackSeverity,
    category: 'Extended Analyzer',
    phase: 'P4',
    title: issueType
      .split('-')
      .map((part) => (part ? part.charAt(0).toUpperCase() + part.slice(1) : part))
      .join(' '),
    explanation: 'Reported by an extended audit analyzer rule.',
    howToFix: 'Review the issue details and affected URL to resolve the finding.',
  };
}

export const AUDIT_PHASE_LABELS: Readonly<Record<AuditPhase, string>> = {
  start_probe: 'Start Probe',
  discovery: 'Discovery',
  crawling: 'Crawling',
  lighthouse: 'Lighthouse',
  finalizing: 'Finalizing',
  completed: 'Completed',
  failed: 'Failed',
  cancelled: 'Cancelled',
};

export const AUDIT_ERROR_CODE_LABELS: Readonly<Record<AuditErrorCode, string>> = {
  step_timeout: 'Step timed out',
  oom: 'Memory limit exceeded',
  cpu_limit: 'CPU limit exceeded',
  db_error: 'Database error',
  step_output_too_large: 'Step output too large',
  workflow_internal: 'Internal workflow error',
  instance_lost: 'Worker instance lost',
  cancelled: 'Audit cancelled',
  unknown: 'Unknown error',
};

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function formatIssueDetails(detailsJson: unknown): string {
  if (detailsJson === null || detailsJson === undefined) {
    return '';
  }
  if (!isRecord(detailsJson)) {
    return String(detailsJson);
  }

  const parts: string[] = [];

  if (typeof detailsJson.statusCode === 'number') {
    parts.push(`HTTP ${detailsJson.statusCode}`);
  }
  if (typeof detailsJson.targetUrl === 'string') {
    const statusSuffix =
      typeof detailsJson.targetStatus === 'number' ? ` (HTTP ${detailsJson.targetStatus})` : '';
    parts.push(`Target: ${detailsJson.targetUrl}${statusSuffix}`);
  }
  if (Array.isArray(detailsJson.hops)) {
    const hops = detailsJson.hops.filter((h): h is string => typeof h === 'string');
    if (hops.length > 0) {
      parts.push(`Hops: ${hops.join(' -> ')}`);
    }
  }
  if (typeof detailsJson.finalUrl === 'string') {
    parts.push(`Final: ${detailsJson.finalUrl}`);
  }
  if (typeof detailsJson.groupSize === 'number') {
    const others = Array.isArray(detailsJson.otherUrls)
      ? detailsJson.otherUrls.filter((u): u is string => typeof u === 'string')
      : [];
    parts.push(
      others.length > 0
        ? `${detailsJson.groupSize} pages (also: ${others.join(', ')})`
        : `${detailsJson.groupSize} pages`,
    );
  }
  if (typeof detailsJson.wordCount === 'number') {
    parts.push(`${detailsJson.wordCount} words`);
  }
  if (typeof detailsJson.h1Count === 'number') {
    parts.push(`${detailsJson.h1Count} H1 tags`);
  }
  if (typeof detailsJson.imagesMissingAlt === 'number') {
    const total = typeof detailsJson.imagesTotal === 'number' ? ` / ${detailsJson.imagesTotal}` : '';
    parts.push(`Missing alt: ${detailsJson.imagesMissingAlt}${total} images`);
  }
  if (typeof detailsJson.responseTimeMs === 'number') {
    parts.push(`${detailsJson.responseTimeMs.toLocaleString('en-US')} ms`);
  }
  if (typeof detailsJson.crawlDepth === 'number') {
    parts.push(`Depth ${detailsJson.crawlDepth}`);
  }
  if (typeof detailsJson.canonicalUrl === 'string') {
    parts.push(`Canonical: ${detailsJson.canonicalUrl}`);
  }
  if (
    typeof detailsJson.htmlCanonical === 'string' &&
    typeof detailsJson.headerCanonical === 'string'
  ) {
    parts.push(`HTML: ${detailsJson.htmlCanonical} vs Header: ${detailsJson.headerCanonical}`);
  }
  if (typeof detailsJson.length === 'number') {
    if (typeof detailsJson.max === 'number') {
      parts.push(`Length ${detailsJson.length} (max ${detailsJson.max})`);
    } else if (typeof detailsJson.min === 'number') {
      parts.push(`Length ${detailsJson.length} (min ${detailsJson.min})`);
    }
  }
  if (typeof detailsJson.title === 'string' && detailsJson.title.length > 0) {
    parts.push(`Title: "${detailsJson.title}"`);
  }
  if (typeof detailsJson.description === 'string' && detailsJson.description.length > 0) {
    parts.push(`Description: "${detailsJson.description}"`);
  }
  if (typeof detailsJson.pagesCrawled === 'number') {
    const left =
      typeof detailsJson.urlsNotCrawled === 'number'
        ? `, ${detailsJson.urlsNotCrawled} uncrawled`
        : '';
    parts.push(`Crawled ${detailsJson.pagesCrawled}${left}`);
  }
  if (typeof detailsJson.robotsMeta === 'string' && detailsJson.robotsMeta.length > 0) {
    parts.push(`meta robots: ${detailsJson.robotsMeta}`);
  }
  if (typeof detailsJson.xRobotsTag === 'string' && detailsJson.xRobotsTag.length > 0) {
    parts.push(`X-Robots-Tag: ${detailsJson.xRobotsTag}`);
  }
  if (typeof detailsJson.message === 'string' && detailsJson.message.length > 0) {
    parts.push(detailsJson.message);
  }

  if (parts.length > 0) {
    return parts.join(' | ');
  }

  try {
    return JSON.stringify(detailsJson);
  } catch {
    return '';
  }
}
