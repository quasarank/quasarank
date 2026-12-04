import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, ArrowLeft, ExternalLink, Loader2, Printer, Share2, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { Link, useNavigate } from 'react-router';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { ReportSandboxFrame } from '../../components/ReportSandboxFrame';
import { errorText } from '../first-party/api';
import { secondaryButtonClass } from '../first-party/format';
import { deleteReport, getReport } from './api';
import { ShareLinkModal } from './ShareLinkModal';
import {
  authorLabel,
  formatDateTime,
  formatKiB,
  reportPrintPath,
  reportQueryKey,
  reportViewPath,
  reportsQueryKey,
} from './reportsUtils';

interface ReportViewerProps {
  projectId: string;
  reportId: string;
  enabled: boolean;
}

/**
 * The sandboxed report viewer: metadata toolbar plus the report loaded by
 * URL into ReportSandboxFrame (opaque origin, no scripts).
 */
export function ReportViewer({ projectId, reportId, enabled }: ReportViewerProps) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [shareOpen, setShareOpen] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);

  const detail = useQuery({
    queryKey: reportQueryKey(projectId, reportId),
    queryFn: () => getReport(projectId, reportId),
    enabled,
    retry: false,
  });

  const remove = useMutation({
    mutationFn: () => deleteReport(projectId, reportId),
    onSuccess: () => {
      queryClient.removeQueries({ queryKey: reportQueryKey(projectId, reportId) });
      void queryClient.invalidateQueries({ queryKey: reportsQueryKey(projectId) });
      void navigate(`/projects/${projectId}/reports`);
    },
  });

  const report = detail.data?.report;
  const listHref = `/projects/${projectId}/reports`;

  return (
    <div className="space-y-4">
      <Link to={listHref} className="inline-flex items-center gap-1 text-xs font-medium text-slate-600 hover:text-slate-900">
        <ArrowLeft className="h-3.5 w-3.5" aria-hidden="true" />
        All reports
      </Link>

      {detail.isPending && enabled && (
        <p className="flex items-center gap-2 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          Loading report...
        </p>
      )}
      {detail.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          {errorText(detail.error)}
        </p>
      )}

      {report && (
        <>
          <div className="flex flex-wrap items-start justify-between gap-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
            <div className="min-w-0">
              <h2 className="truncate text-base font-semibold text-slate-900">{report.title}</h2>
              <p className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-slate-500">
                <span>{formatKiB(report.size_bytes)} KiB</span>
                <span>Updated {formatDateTime(report.updated_at)}</span>
                <span>
                  Author <span data-testid="report-author" className="font-medium text-slate-700">{authorLabel(report.created_by)}</span>
                </span>
                {report.shared && (
                  <span className="rounded-full bg-emerald-50 px-2 py-0.5 font-medium text-emerald-700">Shared</span>
                )}
              </p>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                className={secondaryButtonClass}
                onClick={() => {
                  window.open(reportPrintPath(report.id), '_blank', 'noopener,noreferrer');
                }}
              >
                <Printer className="h-3.5 w-3.5" aria-hidden="true" />
                Export PDF
              </button>
              <a
                href={reportViewPath(report.id)}
                target="_blank"
                rel="noopener noreferrer"
                className={secondaryButtonClass}
              >
                <ExternalLink className="h-3.5 w-3.5" aria-hidden="true" />
                Open in New Tab
              </a>
              <button type="button" className={secondaryButtonClass} onClick={() => setShareOpen(true)}>
                <Share2 className="h-3.5 w-3.5" aria-hidden="true" />
                Local Share Link
              </button>
              <button
                type="button"
                className={`${secondaryButtonClass} text-red-700`}
                onClick={() => setConfirmDelete(true)}
              >
                <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                Delete
              </button>
            </div>
          </div>

          <div className="h-[70vh]">
            <ReportSandboxFrame src={reportViewPath(report.id)} title={report.title} />
          </div>

          <ShareLinkModal open={shareOpen} projectId={projectId} report={report} onOpenChange={setShareOpen} />
          <ConfirmDialog
            open={confirmDelete}
            title="Delete report"
            description={`Delete "${report.title}"? Its local share link stops working at once.`}
            confirmLabel="Delete"
            pending={remove.isPending}
            error={remove.isError ? errorText(remove.error) : null}
            onConfirm={() => remove.mutate()}
            onOpenChange={(next) => {
              setConfirmDelete(next);
              if (!next) {
                remove.reset();
              }
            }}
          />
        </>
      )}
    </div>
  );
}
