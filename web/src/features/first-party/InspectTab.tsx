import { useMutation } from '@tanstack/react-query';
import { AlertCircle, ExternalLink, Loader2, ScanSearch } from 'lucide-react';
import { useId, useState, type FormEvent, type ReactNode } from 'react';
import { Link } from 'react-router';
import { safeExternalHref } from '../../lib/url';
import {
  MAX_INSPECT_URLS,
  classifyGoogleError,
  errorText,
  inspectUrls,
  type GscInspectItem,
  type GscUrlInspection,
} from './api';
import {
  MISSING,
  cardClass,
  parseUrlLines,
  primaryButtonClass,
  tableCellClass,
  tableHeaderCellClass,
} from './format';
import type { GoogleBannerInputs } from './useGoogleConnection';

/** Lowercase per-URL code that means the grant needs renewing. */
const ROW_RECONNECT_CODE = 'requires_reconnect';

function integrationsPath(projectId: string): string {
  return `/projects/${projectId}/integrations`;
}

/** googleCanonical and userCanonical differ (Spec 7.4 item 3). */
function hasCanonicalMismatch(result: GscUrlInspection): boolean {
  return result.googleCanonical !== result.userCanonical;
}

function formatCrawlTime(value: string): string {
  if (!value) {
    return MISSING;
  }
  return value.replace('T', ' ').replace(/(:\d{2})(\.\d+)?Z$/, '$1 UTC');
}

function VerdictBadge({ verdict }: { verdict: string }) {
  const tone =
    verdict === 'PASS'
      ? 'border-emerald-200 bg-emerald-50 text-emerald-700'
      : verdict === 'FAIL'
        ? 'border-red-200 bg-red-50 text-red-700'
        : 'border-slate-200 bg-slate-100 text-slate-700';
  return (
    <span
      className={`inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-semibold ${tone}`}
    >
      {verdict || MISSING}
    </span>
  );
}

function CanonicalCell({ result }: { result: GscUrlInspection }) {
  if (!hasCanonicalMismatch(result)) {
    return <span className="font-mono text-[11px] text-slate-500">{result.googleCanonical || MISSING}</span>;
  }
  return (
    <div className="space-y-1">
      <span
        data-testid="canonical-mismatch"
        className="inline-flex items-center rounded-full border border-amber-300 bg-amber-50 px-2 py-0.5 text-[11px] font-semibold text-amber-800"
      >
        Canonical mismatch
      </span>
      <dl className="grid grid-cols-[auto_1fr] gap-x-2 font-mono text-[10px] text-slate-500">
        <dt>Google</dt>
        <dd className="break-all">{result.googleCanonical || MISSING}</dd>
        <dt>Declared</dt>
        <dd className="break-all">{result.userCanonical || MISSING}</dd>
      </dl>
    </div>
  );
}

function RowError({ projectId, item }: { projectId: string; item: GscInspectItem }) {
  const error = item.error;
  if (!error) {
    return null;
  }
  return (
    <div
      data-testid="inspect-row-error"
      className="flex items-start gap-2 rounded-md border border-red-200 bg-red-50 px-2.5 py-1.5 text-xs text-red-800"
    >
      <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-red-600" aria-hidden="true" />
      <div className="space-y-0.5 whitespace-normal">
        <p>
          <span className="font-mono font-semibold">{error.code}</span>
          {error.http_status > 0 && <span className="text-red-700"> (HTTP {error.http_status})</span>}
          {error.message && <span>: {error.message}</span>}
        </p>
        {error.code === ROW_RECONNECT_CODE && (
          <Link to={integrationsPath(projectId)} className="font-medium text-red-900 underline">
            Reconnect in Integrations
          </Link>
        )}
      </div>
    </div>
  );
}

interface InspectResultsTableProps {
  projectId: string;
  items: GscInspectItem[];
}

/**
 * One row per inspected URL. A per-URL failure stays on its row (including a
 * per-URL requires_reconnect, which links to Integrations); it never raises
 * the page-level connection banners.
 */
export function InspectResultsTable({ projectId, items }: InspectResultsTableProps) {
  return (
    <div className="overflow-x-auto rounded-lg border border-slate-200">
      <table aria-label="Inspection results" className="min-w-full divide-y divide-slate-200 text-left">
        <thead className="bg-slate-50">
          <tr>
            <th className={tableHeaderCellClass}>URL</th>
            <th className={tableHeaderCellClass}>Verdict</th>
            <th className={tableHeaderCellClass}>Indexing</th>
            <th className={tableHeaderCellClass}>Coverage</th>
            <th className={tableHeaderCellClass}>Robots.txt</th>
            <th className={tableHeaderCellClass}>Last crawl</th>
            <th className={tableHeaderCellClass}>Canonical</th>
            <th className={tableHeaderCellClass}>Report</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100 bg-white">
          {items.map((item, index) => {
            const result = item.result;
            const reportHref = result ? safeExternalHref(result.inspectionResultLink) : null;
            return (
              <tr key={`${item.url}-${index}`} data-testid="inspect-row" data-url={item.url} className="align-top">
                <td className={`${tableCellClass} max-w-xs font-mono text-[11px] break-all whitespace-normal`}>
                  {item.url}
                </td>
                {result ? (
                  <>
                    <td className={tableCellClass}>
                      <VerdictBadge verdict={result.verdict} />
                    </td>
                    <td className={tableCellClass}>{result.indexingState || MISSING}</td>
                    <td className={`${tableCellClass} whitespace-normal`}>{result.coverageState || MISSING}</td>
                    <td className={tableCellClass}>{result.robotsTxtState || MISSING}</td>
                    <td className={tableCellClass}>{formatCrawlTime(result.lastCrawlTime)}</td>
                    <td className={`${tableCellClass} max-w-xs whitespace-normal`}>
                      <CanonicalCell result={result} />
                    </td>
                    <td className={tableCellClass}>
                      {reportHref ? (
                        <a
                          href={reportHref}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center gap-1 font-medium text-slate-900 underline"
                        >
                          <span>Open in Search Console</span>
                          <ExternalLink className="h-3 w-3" aria-hidden="true" />
                        </a>
                      ) : (
                        MISSING
                      )}
                    </td>
                  </>
                ) : (
                  <td colSpan={7} className={`${tableCellClass} whitespace-normal`}>
                    <RowError projectId={projectId} item={item} />
                  </td>
                )}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

interface InspectTabProps {
  projectId: string;
  renderBanners: (inputs: GoogleBannerInputs) => ReactNode;
}

export function InspectTab({ projectId, renderBanners }: InspectTabProps) {
  const urlsId = useId();
  const languageId = useId();
  const [text, setText] = useState('');
  const [languageCode, setLanguageCode] = useState('');
  const urls = parseUrlLines(text);
  const overLimit = urls.length > MAX_INSPECT_URLS;

  const inspect = useMutation({
    mutationFn: (input: { urls: string[]; language_code?: string }) => inspectUrls(projectId, input),
  });
  const batchError = inspect.error;
  const unclassified = batchError !== null && classifyGoogleError(batchError) === 'other';

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (urls.length === 0 || overLimit) {
      return;
    }
    const language = languageCode.trim();
    inspect.mutate(language ? { urls, language_code: language } : { urls });
  }

  return (
    <div className="space-y-4">
      {renderBanners({ bannerOnlyErrors: batchError ? [batchError] : [] })}
      <section className={`${cardClass} space-y-4`} aria-labelledby={`${urlsId}-heading`}>
        <header>
          <div className="flex items-center gap-2">
            <ScanSearch className="h-4 w-4 text-slate-700" aria-hidden="true" />
            <h2 id={`${urlsId}-heading`} className="text-sm font-semibold text-slate-900">
              URL Inspection
            </h2>
          </div>
          <p className="mt-1 text-xs text-slate-600">
            Ask Google how it sees up to {MAX_INSPECT_URLS} URLs of the selected Search Console
            site. Results are cached for six hours.
          </p>
        </header>
        <form onSubmit={handleSubmit} className="space-y-3">
          <div className="space-y-1">
            <label htmlFor={urlsId} className="text-xs font-medium text-slate-700">
              URLs to inspect (one per line)
            </label>
            <textarea
              id={urlsId}
              value={text}
              onChange={(event) => setText(event.target.value)}
              rows={6}
              spellCheck={false}
              placeholder="https://www.example.com/pricing"
              className="w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-xs text-slate-900 focus:border-slate-500 focus:outline-none"
            />
            <p
              data-testid="inspect-url-count"
              className={`text-[11px] ${overLimit ? 'font-semibold text-red-700' : 'text-slate-500'}`}
            >
              {urls.length} / {MAX_INSPECT_URLS} URLs
              {overLimit && ` - remove ${urls.length - MAX_INSPECT_URLS} to inspect this batch.`}
            </p>
          </div>
          <div className="flex flex-wrap items-end gap-3">
            <div className="space-y-1">
              <label htmlFor={languageId} className="text-xs font-medium text-slate-700">
                Language code (BCP-47, optional)
              </label>
              <input
                id={languageId}
                type="text"
                value={languageCode}
                onChange={(event) => setLanguageCode(event.target.value)}
                placeholder="en-US"
                maxLength={35}
                className="block w-40 rounded-lg border border-slate-300 px-3 py-1.5 font-mono text-xs text-slate-900 focus:border-slate-500 focus:outline-none"
              />
              <p className="text-[11px] text-slate-500">
                A BCP-47 tag such as en-US or de-DE for translated issue messages.
              </p>
            </div>
            <button
              type="submit"
              disabled={urls.length === 0 || overLimit || inspect.isPending}
              className={primaryButtonClass}
            >
              {inspect.isPending ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              ) : (
                <ScanSearch className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Inspect URLs</span>
            </button>
          </div>
        </form>
        {unclassified && (
          <div
            role="alert"
            className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
            <span>{errorText(batchError)}</span>
          </div>
        )}
        {inspect.data && <InspectResultsTable projectId={projectId} items={inspect.data.results} />}
      </section>
    </div>
  );
}
