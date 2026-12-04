import { useState } from 'react';

/**
 * The only sandbox a stored report is ever loaded under (spec 4.2 and 7.4).
 * It omits allow-same-origin and allow-scripts, so the report runs in an
 * opaque origin with no script execution; popups may open links in a new,
 * unsandboxed tab.
 */
const REPORT_SANDBOX = 'allow-popups allow-popups-to-escape-sandbox';

interface ReportSandboxFrameProps {
  /** The server-rendered report route, for example /r/{reportId}. */
  src: string;
  title: string;
}

/**
 * Loads a report by URL into an opaque-origin sandboxed iframe. The document
 * is always fetched from src, never injected through srcdoc or innerHTML, so
 * the server's sandbox CSP applies. A skeleton covers the frame until it
 * fires load, and returns whenever src changes.
 */
export function ReportSandboxFrame({ src, title }: ReportSandboxFrameProps) {
  const [loadedSrc, setLoadedSrc] = useState<string | null>(null);
  const loading = loadedSrc !== src;

  return (
    <div className="relative h-full min-h-[480px] w-full overflow-hidden rounded-md border border-slate-200 bg-white">
      {loading && (
        <div
          data-testid="report-sandbox-skeleton"
          role="status"
          aria-label="Loading report"
          className="absolute inset-0 flex flex-col gap-3 bg-white p-6"
        >
          <div className="h-6 w-1/3 animate-pulse rounded bg-slate-200" />
          <div className="h-4 w-2/3 animate-pulse rounded bg-slate-100" />
          <div className="h-4 w-1/2 animate-pulse rounded bg-slate-100" />
          <div className="mt-2 flex-1 animate-pulse rounded bg-slate-100" />
        </div>
      )}
      <iframe
        src={src}
        title={title}
        sandbox={REPORT_SANDBOX}
        referrerPolicy="no-referrer"
        onLoad={() => setLoadedSrc(src)}
        className="h-full min-h-[480px] w-full border-0"
      />
    </div>
  );
}
