import type { ReportCreatedBy } from './api';

/** reports.MaxReportHTMLBytes: 512,000 UTF-8 bytes (500 KiB). */
export const MAX_REPORT_BYTES = 512_000;

/** Project-scoped template cap; built-in templates do not count. */
export const MAX_PROJECT_TEMPLATES = 10;

/**
 * The UTF-8 byte length of a string, matching the server's len([]byte(html)).
 * A lone surrogate counts 3 bytes, because it is encoded as U+FFFD.
 */
export function utf8ByteLength(s: string): number {
  let bytes = 0;
  for (let i = 0; i < s.length; i += 1) {
    const code = s.charCodeAt(i);
    if (code < 0x80) {
      bytes += 1;
    } else if (code < 0x800) {
      bytes += 2;
    } else if (code >= 0xd800 && code <= 0xdbff) {
      const next = i + 1 < s.length ? s.charCodeAt(i + 1) : 0;
      if (next >= 0xdc00 && next <= 0xdfff) {
        bytes += 4;
        i += 1;
      } else {
        bytes += 3;
      }
    } else {
      bytes += 3;
    }
  }
  return bytes;
}

function escapeHtml(value: string): string {
  return value
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

/**
 * Client-side template prefill: every {{title}} and {{summary}} is replaced
 * with the HTML-escaped value, so typed text never becomes markup.
 */
export function applyTemplatePlaceholders(html: string, values: { title: string; summary: string }): string {
  return html
    .replaceAll('{{title}}', escapeHtml(values.title))
    .replaceAll('{{summary}}', escapeHtml(values.summary));
}

const AUTHOR_LABELS: Record<ReportCreatedBy, 'User' | 'Agent' | 'MCP'> = {
  user: 'User',
  agent: 'Agent',
  mcp: 'MCP',
};

/** The Author column label for reports.created_by. */
export function authorLabel(createdBy: ReportCreatedBy): 'User' | 'Agent' | 'MCP' {
  return AUTHOR_LABELS[createdBy];
}

/**
 * The template preview policy: the fetch directives of the server's report CSP
 * (reports.ReportCSP). frame-ancestors and sandbox are not honored in a meta
 * tag; the iframe's empty sandbox covers scripts, forms, popups and meta
 * refresh.
 */
export const TEMPLATE_PREVIEW_CSP =
  "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; object-src 'none'";

const TEMPLATE_PREVIEW_CSP_META = `<meta http-equiv="Content-Security-Policy" content="${TEMPLATE_PREVIEW_CSP}">`;

const LEADING_DOCTYPE = /^\s*<!doctype[^>]*>/i;

/**
 * Prepends the preview CSP meta tag to untrusted template HTML. It goes at
 * the very start (after a leading doctype only), never after a searched-for
 * <head>, so a comment or a decoy tag in the template cannot swallow it. The
 * parser then places it as the first element of the (possibly implied) head,
 * before anything that could load a resource.
 */
export function withTemplatePreviewCSP(html: string): string {
  const doctype = LEADING_DOCTYPE.exec(html);
  const at = doctype ? doctype[0].length : 0;
  return html.slice(0, at) + TEMPLATE_PREVIEW_CSP_META + html.slice(at);
}

/** True when trimmed HTML looks like a whole document (the server's shape check). */
export function hasDocumentShape(html: string): boolean {
  const lower = html.trim().toLowerCase();
  return lower.includes('<html') && lower.endsWith('</html>');
}

/** Size in KiB with one decimal, for the Size (KiB) column. */
export function formatKiB(bytes: number): string {
  return (bytes / 1024).toFixed(1);
}

/** Paths of the server-rendered report routes. */
export function reportViewPath(reportId: string): string {
  return `/r/${encodeURIComponent(reportId)}`;
}

export function reportPrintPath(reportId: string): string {
  return `${reportViewPath(reportId)}?print=1`;
}

/** An absolute URL for a server-relative path, on the origin serving the workbench. */
export function absoluteLocalUrl(path: string): string {
  return `${window.location.origin}${path}`;
}

/** A short date-time for table cells. */
export function formatDateTime(iso: string | null | undefined): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return '-';
  }
  return date.toLocaleString('en-US', {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  });
}

/** TanStack Query keys for the reports workbench. */
export function reportsQueryKey(projectId: string) {
  return ['reports', projectId] as const;
}

export function reportQueryKey(projectId: string, reportId: string) {
  return ['report', projectId, reportId] as const;
}

export function templatesQueryKey(projectId: string) {
  return ['report-templates', projectId] as const;
}
