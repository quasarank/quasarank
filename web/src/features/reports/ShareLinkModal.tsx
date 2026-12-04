import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Copy, Loader2, RefreshCw, Share2, Unlink, X } from 'lucide-react';
import { errorText } from '../first-party/api';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { shareReport, unshareReport, type ReportDetailResponse, type ReportMetadata } from './api';
import { absoluteLocalUrl, reportQueryKey, reportsQueryKey } from './reportsUtils';

interface ShareLinkModalProps {
  open: boolean;
  projectId: string;
  report: ReportMetadata;
  onOpenChange: (open: boolean) => void;
}

/**
 * The local loopback share link controls. The link is shown only from a
 * share response (never from the report detail), and it is dropped from
 * memory when the modal closes.
 */
export function ShareLinkModal({ open, projectId, report, onOpenChange }: ShareLinkModalProps) {
  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-lg -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {open && <ShareLinkBody projectId={projectId} report={report} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function ShareLinkBody({ projectId, report }: { projectId: string; report: ReportMetadata }) {
  const queryClient = useQueryClient();

  function storeReport(next: ReportMetadata) {
    queryClient.setQueryData<ReportDetailResponse>(reportQueryKey(projectId, report.id), (prev) =>
      prev ? { ...prev, report: next } : prev,
    );
    void queryClient.invalidateQueries({ queryKey: reportsQueryKey(projectId) });
  }

  const share = useMutation({
    mutationFn: (rotate: boolean) => shareReport(projectId, report.id, rotate),
    gcTime: 0,
    onSuccess: (res) => storeReport(res.report),
  });
  const revoke = useMutation({
    mutationFn: () => unshareReport(projectId, report.id),
    gcTime: 0,
    onSuccess: (res) => {
      share.reset();
      storeReport(res.report);
    },
  });

  const shareUrl = share.data ? absoluteLocalUrl(share.data.share_url) : null;
  const busy = share.isPending || revoke.isPending;
  const error = share.error ?? revoke.error;

  function copy() {
    if (shareUrl && typeof navigator !== 'undefined' && navigator.clipboard) {
      void navigator.clipboard.writeText(shareUrl).catch(() => undefined);
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">Local Share Link</Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            This is a local loopback revocable link on 127.0.0.1. It opens without a session cookie,
            but only in browsers on this machine. Rotate it to break the old link, or revoke it at any
            time.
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

      {shareUrl ? (
        <div className="space-y-2 rounded-lg border border-slate-200 bg-slate-50 p-3">
          <div className="flex items-center gap-2">
            <code data-testid="share-url" className="min-w-0 flex-1 truncate text-xs text-slate-900">
              {shareUrl}
            </code>
            <button type="button" onClick={copy} className={secondaryButtonClass}>
              <Copy className="h-3.5 w-3.5" aria-hidden="true" />
              Copy
            </button>
          </div>
          <div className="flex flex-wrap gap-2">
            <button type="button" onClick={() => share.mutate(true)} disabled={busy} className={secondaryButtonClass}>
              <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
              Rotate link
            </button>
            <button type="button" onClick={() => revoke.mutate()} disabled={busy} className={secondaryButtonClass}>
              <Unlink className="h-3.5 w-3.5" aria-hidden="true" />
              Revoke link
            </button>
          </div>
        </div>
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          <button type="button" onClick={() => share.mutate(false)} disabled={busy} className={primaryButtonClass}>
            {share.isPending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <Share2 className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            {report.shared ? 'Show active link' : 'Create local share link'}
          </button>
          {report.shared && (
            <button type="button" onClick={() => revoke.mutate()} disabled={busy} className={secondaryButtonClass}>
              <Unlink className="h-3.5 w-3.5" aria-hidden="true" />
              Revoke link
            </button>
          )}
        </div>
      )}

      {error && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          {errorText(error)}
        </p>
      )}

      <p className="text-xs text-slate-500">
        To share a report outside this machine, export a standalone HTML file with{' '}
        <code className="rounded bg-slate-100 px-1 py-0.5 text-slate-800">quasarank report export-html</code>.
      </p>
    </div>
  );
}
