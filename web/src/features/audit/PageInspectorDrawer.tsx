import * as Dialog from '@radix-ui/react-dialog';
import { useQuery } from '@tanstack/react-query';
import { AlertCircle, Link2, Loader2, X } from 'lucide-react';
import { useOptionalWorkspace } from '../../components/AppShell';
import { UnauthorizedError, fetchAuditPageDetail, type LinksSource } from '../../lib/api';
import { formatIssueDetails, getAuditRuleSpec } from './auditCatalog';

function formatTextValue(val: string | null | undefined): string {
  if (val === null || val === undefined || val === '') {
    return '-';
  }
  return val;
}

function formatNumberValue(val: number | null | undefined, suffix = ''): string {
  if (val === null || val === undefined) {
    return '-';
  }
  return `${val.toLocaleString('en-US')}${suffix}`;
}

function formatBoolValue(val: boolean): string {
  return val ? 'Yes' : 'No';
}

function linksSourceLabel(source: LinksSource): string {
  switch (source) {
    case 'live':
      return 'Live';
    case 'cache':
      return 'Cached';
    case 'counts_only':
      return 'Counts only';
  }
}

interface MetadataRowProps {
  label: string;
  value: string;
  mono?: boolean;
}

function MetadataRow({ label, value, mono = false }: MetadataRowProps) {
  return (
    <div className="grid grid-cols-[160px_1fr] gap-2 border-b border-slate-100 py-1.5 text-xs last:border-b-0">
      <dt className="font-medium text-slate-500">{label}</dt>
      <dd
        className={[
          'min-w-0 break-all text-slate-900',
          mono ? 'font-mono text-[11px]' : '',
        ].join(' ')}
      >
        {value}
      </dd>
    </div>
  );
}

export interface PageInspectorDrawerProps {
  projectId: string;
  auditId: string;
  pageId: string | null;
  isAuthenticated?: boolean;
  onClose: () => void;
}

export function PageInspectorDrawer({
  projectId,
  auditId,
  pageId,
  isAuthenticated,
  onClose,
}: PageInspectorDrawerProps) {
  const workspace = useOptionalWorkspace();
  const authed = isAuthenticated ?? workspace?.isAuthenticated ?? true;

  const detailQuery = useQuery({
    queryKey: ['audit-page-detail', projectId, auditId, pageId],
    queryFn: () => fetchAuditPageDetail(projectId, auditId, pageId!),
    enabled: authed && pageId !== null && pageId.length > 0,
    retry: false,
  });

  const detailLoadError =
    detailQuery.isError && !(detailQuery.error instanceof UnauthorizedError)
      ? detailQuery.error instanceof Error
        ? detailQuery.error.message
        : 'Unable to load page details.'
      : null;

  const detail = detailQuery.data;
  const page = detail?.page;

  return (
    <Dialog.Root
      open={authed && pageId !== null}
      onOpenChange={(open) => {
        if (!open) {
          onClose();
        }
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
        <Dialog.Content className="fixed inset-y-0 right-0 z-50 flex w-full max-w-2xl flex-col border-l border-slate-200 bg-white shadow-2xl focus:outline-none">
          <div className="flex items-start justify-between gap-4 border-b border-slate-200 px-6 py-4">
            <div className="min-w-0">
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Page Inspector
              </Dialog.Title>
              <Dialog.Description className="mt-0.5 truncate font-mono text-xs text-slate-500">
                {page?.url ?? 'Loading page metadata...'}
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                className="inline-flex items-center gap-1 rounded-lg border border-slate-200 px-2.5 py-1 text-xs font-medium text-slate-600 hover:bg-slate-100 hover:text-slate-900"
              >
                <X className="h-3.5 w-3.5" aria-hidden="true" />
                <span>Close</span>
              </button>
            </Dialog.Close>
          </div>

          <div className="flex-1 space-y-6 overflow-y-auto px-6 py-5">
            {detailQuery.isLoading && (
              <div className="flex items-center justify-center gap-2 py-12 text-sm text-slate-500">
                <Loader2 className="h-5 w-5 animate-spin" aria-hidden="true" />
                <span>Loading page details...</span>
              </div>
            )}

            {detailLoadError && (
              <div
                role="alert"
                className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{detailLoadError}</span>
              </div>
            )}

            {detail && page && (
              <>
                <section className="rounded-xl border border-slate-200 bg-slate-50/70 p-4">
                  <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                    HTTP &amp; Crawl Metadata
                  </h3>
                  <dl className="mt-2">
                    <MetadataRow label="Status Code" value={formatNumberValue(page.statusCode)} mono />
                    <MetadataRow label="Fetch Class" value={page.fetchClass} mono />
                    <MetadataRow
                      label="Response Time"
                      value={formatNumberValue(page.responseTimeMs, ' ms')}
                      mono
                    />
                    <MetadataRow label="Redirect URL" value={formatTextValue(page.redirectUrl)} mono />
                    <MetadataRow label="Crawl Depth" value={formatNumberValue(page.crawlDepth)} mono />
                    <MetadataRow label="In Sitemap" value={formatBoolValue(page.inSitemap)} />
                    <MetadataRow label="Content Hash" value={formatTextValue(page.contentHash)} mono />
                  </dl>
                </section>

                <section className="rounded-xl border border-slate-200 bg-slate-50/70 p-4">
                  <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                    Head &amp; Indexability
                  </h3>
                  <dl className="mt-2">
                    <MetadataRow label="Title" value={formatTextValue(page.title)} />
                    <MetadataRow
                      label="Meta Description"
                      value={formatTextValue(page.metaDescription)}
                    />
                    <MetadataRow
                      label="Canonical URL"
                      value={formatTextValue(page.canonicalUrl)}
                      mono
                    />
                    <MetadataRow
                      label="Header Canonical URL"
                      value={formatTextValue(page.headerCanonicalUrl)}
                      mono
                    />
                    <MetadataRow label="Robots Meta" value={formatTextValue(page.robotsMeta)} mono />
                    <MetadataRow label="X-Robots-Tag" value={formatTextValue(page.xRobotsTag)} mono />
                    <MetadataRow label="Indexable" value={formatBoolValue(page.isIndexable)} />
                    <MetadataRow
                      label="Structured Data"
                      value={formatBoolValue(page.hasStructuredData)}
                    />
                  </dl>
                </section>

                <section className="rounded-xl border border-slate-200 bg-slate-50/70 p-4">
                  <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                    Open Graph
                  </h3>
                  <dl className="mt-2">
                    <MetadataRow label="OG Title" value={formatTextValue(page.ogTitle)} />
                    <MetadataRow
                      label="OG Description"
                      value={formatTextValue(page.ogDescription)}
                    />
                    <MetadataRow label="OG Image" value={formatTextValue(page.ogImage)} mono />
                  </dl>
                </section>

                <section className="rounded-xl border border-slate-200 bg-slate-50/70 p-4">
                  <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                    Headings, Content &amp; Links
                  </h3>
                  <dl className="mt-2">
                    <MetadataRow label="H1 Count" value={formatNumberValue(page.h1Count)} mono />
                    <MetadataRow label="H2 Count" value={formatNumberValue(page.h2Count)} mono />
                    <MetadataRow label="H3 Count" value={formatNumberValue(page.h3Count)} mono />
                    <MetadataRow label="H4 Count" value={formatNumberValue(page.h4Count)} mono />
                    <MetadataRow label="H5 Count" value={formatNumberValue(page.h5Count)} mono />
                    <MetadataRow label="H6 Count" value={formatNumberValue(page.h6Count)} mono />
                    <MetadataRow label="Word Count" value={formatNumberValue(page.wordCount)} mono />
                    <MetadataRow
                      label="Images Total"
                      value={formatNumberValue(page.imagesTotal)}
                      mono
                    />
                    <MetadataRow
                      label="Images Missing Alt"
                      value={formatNumberValue(page.imagesMissingAlt)}
                      mono
                    />
                    <MetadataRow
                      label="Internal Link Count"
                      value={formatNumberValue(page.internalLinkCount)}
                      mono
                    />
                    <MetadataRow
                      label="External Link Count"
                      value={formatNumberValue(page.externalLinkCount)}
                      mono
                    />
                  </dl>
                </section>

                <section className="space-y-2.5">
                  <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                    Page Issues ({detail.issues.length})
                  </h3>
                  {detail.issues.length === 0 ? (
                    <p className="rounded-lg border border-slate-200 bg-slate-50 px-3 py-2.5 text-xs text-slate-500">
                      No issues recorded for this page.
                    </p>
                  ) : (
                    <ul className="space-y-2">
                      {detail.issues.map((issue) => {
                        const spec = getAuditRuleSpec(issue.issueType, issue.severity);
                        const details = formatIssueDetails(issue.detailsJson);
                        const sevBadge =
                          issue.severity === 'critical'
                            ? 'bg-red-50 text-red-700 ring-red-600/20'
                            : issue.severity === 'warning'
                              ? 'bg-amber-50 text-amber-800 ring-amber-600/20'
                              : 'bg-sky-50 text-sky-700 ring-sky-600/20';
                        return (
                          <li
                            key={issue.id}
                            className="rounded-lg border border-slate-200 bg-white p-3 text-xs"
                          >
                            <div className="flex flex-wrap items-center gap-2">
                              <span
                                className={`rounded-full px-2 py-0.5 text-[11px] font-semibold capitalize ring-1 ring-inset ${sevBadge}`}
                              >
                                {issue.severity}
                              </span>
                              <span className="font-semibold text-slate-900">{spec.title}</span>
                              <span className="font-mono text-[11px] text-slate-500">
                                {issue.issueType}
                              </span>
                            </div>
                            {details && (
                              <p className="mt-1 font-mono text-[11px] text-slate-600">{details}</p>
                            )}
                            <p className="mt-1 text-slate-600">{spec.howToFix}</p>
                          </li>
                        );
                      })}
                    </ul>
                  )}
                </section>

                {detail.lighthouse.length > 0 && (
                  <section className="space-y-2.5">
                    <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                      Lighthouse Metrics
                    </h3>
                    <div className="grid gap-3 sm:grid-cols-2">
                      {detail.lighthouse.map((lh) => (
                        <div
                          key={lh.id}
                          className="rounded-lg border border-slate-200 bg-slate-50 p-3 text-xs"
                        >
                          <div className="font-semibold text-slate-900 capitalize">
                            {lh.strategy}
                          </div>
                          <div className="mt-2 grid grid-cols-2 gap-1.5 font-mono text-[11px] text-slate-700">
                            <span>Perf: {lh.performanceScore ?? '-'}</span>
                            <span>A11y: {lh.accessibilityScore ?? '-'}</span>
                            <span>BP: {lh.bestPracticesScore ?? '-'}</span>
                            <span>SEO: {lh.seoScore ?? '-'}</span>
                            <span>LCP: {lh.lcpMs !== null ? `${Math.round(lh.lcpMs)} ms` : '-'}</span>
                            <span>CLS: {lh.cls !== null ? lh.cls.toFixed(3) : '-'}</span>
                          </div>
                        </div>
                      ))}
                    </div>
                  </section>
                )}

                <section className="space-y-3">
                  <div className="flex items-center justify-between">
                    <h3 className="flex items-center gap-1.5 text-xs font-semibold tracking-wide text-slate-500 uppercase">
                      <Link2 className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>Internal Link Graph</span>
                    </h3>
                    <span className="rounded-full bg-slate-100 px-2.5 py-0.5 text-[11px] font-medium text-slate-600">
                      Source: {linksSourceLabel(detail.linksSource)}
                    </span>
                  </div>

                  <div className="grid gap-4 md:grid-cols-2">
                    <div className="rounded-lg border border-slate-200 bg-slate-50 p-3">
                      <h4 className="text-xs font-semibold text-slate-800">
                        Inlinks ({detail.inlinks.length})
                      </h4>
                      {detail.inlinks.length === 0 ? (
                        <p className="mt-2 text-xs text-slate-500">No inlinks recorded.</p>
                      ) : (
                        <ul className="mt-2 max-h-48 space-y-1 overflow-y-auto font-mono text-[11px] text-slate-700">
                          {detail.inlinks.map((url) => (
                            <li key={url} className="truncate" title={url}>
                              {url}
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>

                    <div className="rounded-lg border border-slate-200 bg-slate-50 p-3">
                      <h4 className="text-xs font-semibold text-slate-800">
                        Outlinks ({detail.outlinks.length})
                      </h4>
                      {detail.outlinks.length === 0 ? (
                        <p className="mt-2 text-xs text-slate-500">No outlinks recorded.</p>
                      ) : (
                        <ul className="mt-2 max-h-48 space-y-1 overflow-y-auto font-mono text-[11px] text-slate-700">
                          {detail.outlinks.map((url) => (
                            <li key={url} className="truncate" title={url}>
                              {url}
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>
                  </div>
                </section>
              </>
            )}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
