import * as Dialog from '@radix-ui/react-dialog';
import { AlertTriangle, Copy, X } from 'lucide-react';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { absoluteLocalUrl } from '../reports/reportsUtils';
import type { CreateEmbedResponse } from './api';

/** The copyable embed snippet for a direct /e/<token> URL. */
function embedSnippet(url: string): string {
  return `<iframe src="${url}" width="100%" height="640" style="border:0" loading="lazy" referrerpolicy="no-referrer"></iframe>`;
}

interface EmbedSecretPanelProps {
  /** The create response; the only place the raw token ever appears. */
  result: CreateEmbedResponse | null;
  onClose: () => void;
}

function copyText(text: string) {
  if (typeof navigator !== 'undefined' && navigator.clipboard) {
    void navigator.clipboard.writeText(text).catch(() => undefined);
  }
}

/**
 * The one-time secret panel shown after an embed is created. It renders the
 * token only from the create response it is handed; closing it calls
 * onClose, which must drop that response.
 */
export function EmbedSecretPanel({ result, onClose }: EmbedSecretPanelProps) {
  return (
    <Dialog.Root open={result !== null} onOpenChange={(open) => !open && onClose()}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-3xl -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {result && <SecretBody result={result} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

/** The /e/<token> path, built from the raw token rather than echoed from the response. */
function embedPath(token: string): string {
  return `/e/${encodeURIComponent(token)}`;
}

function SecretBody({ result }: { result: CreateEmbedResponse }) {
  const path = embedPath(result.token);
  const url = absoluteLocalUrl(path);
  const snippet = embedSnippet(url);
  return (
    <div className="space-y-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">Embed created</Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            {result.embed.title} is a read-only widget. It sends no cookies and cannot change project data.
          </Dialog.Description>
        </div>
        <Dialog.Close asChild>
          <button
            type="button"
            aria-label="Close"
            className="rounded-md p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
          >
            <X className="h-4 w-4" aria-hidden="true" />
          </button>
        </Dialog.Close>
      </div>

      <p className="flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
        <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
        <span>
          The token in this link is shown once. Copy the URL or snippet now: it cannot be shown again.
          Revoking the embed turns the link into a 404 at once.
        </span>
      </p>

      <div>
        <p className="text-xs font-medium text-slate-700">Direct URL</p>
        <div className="mt-1 flex items-center gap-2">
          <code data-testid="embed-url" className="min-w-0 flex-1 truncate rounded-lg bg-slate-50 px-2.5 py-1.5 text-xs text-slate-900">
            {url}
          </code>
          <button type="button" onClick={() => copyText(url)} className={secondaryButtonClass}>
            <Copy className="h-3.5 w-3.5" aria-hidden="true" />
            Copy URL
          </button>
        </div>
      </div>

      <div>
        <p className="text-xs font-medium text-slate-700">Embed snippet</p>
        <div className="mt-1 flex items-start gap-2">
          <pre
            data-testid="embed-snippet"
            className="min-w-0 flex-1 overflow-x-auto rounded-lg bg-slate-900 px-3 py-2 text-[11px] whitespace-pre-wrap text-slate-100"
          >{snippet}</pre>
          <button type="button" onClick={() => copyText(snippet)} className={secondaryButtonClass}>
            <Copy className="h-3.5 w-3.5" aria-hidden="true" />
            Copy snippet
          </button>
        </div>
      </div>

      <div>
        <p className="text-xs font-medium text-slate-700">Live preview</p>
        <iframe
          title="Embed preview"
          src={path}
          referrerPolicy="no-referrer"
          className="mt-1 h-96 w-full rounded-lg border border-slate-200 bg-white"
        />
      </div>

      <div className="flex justify-end">
        <Dialog.Close asChild>
          <button type="button" className={primaryButtonClass}>
            Done
          </button>
        </Dialog.Close>
      </div>
    </div>
  );
}
