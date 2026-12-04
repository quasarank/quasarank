import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, FileText, Loader2, Plus } from 'lucide-react';
import { useState } from 'react';
import { Navigate, useParams } from 'react-router';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useWorkspace } from '../components/AppShell';
import { errorText } from '../features/first-party/api';
import { primaryButtonClass } from '../features/first-party/format';
import { deleteReport, listReports, listTemplates, type ReportMetadata } from '../features/reports/api';
import { ReportsTable } from '../features/reports/ReportsTable';
import { ReportViewer } from '../features/reports/ReportViewer';
import { reportQueryKey, reportsQueryKey, templatesQueryKey } from '../features/reports/reportsUtils';
import { SaveReportModal } from '../features/reports/SaveReportModal';
import { TemplatesTab } from '../features/reports/TemplatesTab';

type ReportsTab = 'reports' | 'templates';

const TABS: ReadonlyArray<{ id: ReportsTab; label: string }> = [
  { id: 'reports', label: 'Reports' },
  { id: 'templates', label: 'Templates' },
];

function ErrorLine({ error }: { error: unknown }) {
  return (
    <p
      role="alert"
      className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
    >
      <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
      {errorText(error)}
    </p>
  );
}

function ReportsList({ projectId, enabled }: { projectId: string; enabled: boolean }) {
  const queryClient = useQueryClient();
  const [tab, setTab] = useState<ReportsTab>('reports');
  const [saveOpen, setSaveOpen] = useState(false);
  const [pendingDelete, setPendingDelete] = useState<ReportMetadata | null>(null);

  const reportsQuery = useQuery({
    queryKey: reportsQueryKey(projectId),
    queryFn: () => listReports(projectId),
    enabled,
    retry: false,
  });
  const templatesQuery = useQuery({
    queryKey: templatesQueryKey(projectId),
    queryFn: () => listTemplates(projectId),
    enabled,
    retry: false,
  });
  const templates = templatesQuery.data?.templates ?? [];

  const remove = useMutation({
    mutationFn: (reportId: string) => deleteReport(projectId, reportId),
    onSuccess: (_res, reportId) => {
      setPendingDelete(null);
      queryClient.removeQueries({ queryKey: reportQueryKey(projectId, reportId) });
      void queryClient.invalidateQueries({ queryKey: reportsQueryKey(projectId) });
    },
  });

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200">
        <div role="tablist" aria-label="Reports workbench" className="flex gap-1">
          {TABS.map((t) => (
            <button
              key={t.id}
              type="button"
              role="tab"
              aria-selected={tab === t.id}
              onClick={() => setTab(t.id)}
              className={[
                '-mb-px border-b-2 px-3 py-2 text-sm font-medium',
                tab === t.id
                  ? 'border-slate-900 text-slate-900'
                  : 'border-transparent text-slate-500 hover:text-slate-800',
              ].join(' ')}
            >
              {t.label}
            </button>
          ))}
        </div>
        {tab === 'reports' && (
          <button type="button" onClick={() => setSaveOpen(true)} className={`${primaryButtonClass} mb-2`}>
            <Plus className="h-3.5 w-3.5" aria-hidden="true" />
            Save Report
          </button>
        )}
      </div>

      {tab === 'reports' ? (
        <>
          {reportsQuery.isPending && enabled && (
            <p className="flex items-center gap-2 text-sm text-slate-500">
              <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
              Loading reports...
            </p>
          )}
          {reportsQuery.isError && <ErrorLine error={reportsQuery.error} />}
          {reportsQuery.data && reportsQuery.data.reports.length === 0 && (
            <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
              <p className="text-sm font-medium text-slate-900">No reports yet</p>
              <p className="mt-1 text-sm text-slate-500">
                Save an HTML report here, or ask an agent to save one through MCP.
              </p>
            </div>
          )}
          {reportsQuery.data && reportsQuery.data.reports.length > 0 && (
            <>
              <ReportsTable
                projectId={projectId}
                reports={reportsQuery.data.reports}
                templates={templates}
                onDelete={setPendingDelete}
              />
              {reportsQuery.data.total_count > reportsQuery.data.reports.length && (
                <p className="text-xs text-slate-500">
                  Showing the {reportsQuery.data.reports.length} most recent of {reportsQuery.data.total_count} reports.
                </p>
              )}
            </>
          )}
        </>
      ) : (
        <>
          {templatesQuery.isPending && enabled && (
            <p className="flex items-center gap-2 text-sm text-slate-500">
              <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
              Loading templates...
            </p>
          )}
          {templatesQuery.isError && <ErrorLine error={templatesQuery.error} />}
          {templatesQuery.data && <TemplatesTab projectId={projectId} templates={templates} />}
        </>
      )}

      <SaveReportModal open={saveOpen} projectId={projectId} templates={templates} onOpenChange={setSaveOpen} />
      <ConfirmDialog
        open={pendingDelete !== null}
        title="Delete report"
        description={`Delete "${pendingDelete?.title ?? ''}"? Its local share link stops working at once.`}
        confirmLabel="Delete"
        pending={remove.isPending}
        error={remove.isError ? errorText(remove.error) : null}
        onConfirm={() => {
          if (pendingDelete) {
            remove.mutate(pendingDelete.id);
          }
        }}
        onOpenChange={(open) => {
          if (!open) {
            setPendingDelete(null);
            remove.reset();
          }
        }}
      />
    </div>
  );
}

function ReportsWorkbench({ projectId, reportId }: { projectId: string; reportId: string | undefined }) {
  const { isAuthenticated } = useWorkspace();
  return (
    <div
      data-testid="reports-page"
      data-project-id={projectId}
      data-report-id={reportId}
      className="mx-auto max-w-6xl space-y-6 px-6 py-8"
    >
      <header>
        <div className="flex items-center gap-2">
          <FileText className="h-5 w-5 text-slate-700" aria-hidden="true" />
          <h1 className="text-xl font-semibold text-slate-900">Reports</h1>
        </div>
        <p className="mt-1 text-sm text-slate-600">
          HTML reports for this project, viewed in an opaque-origin sandbox with no scripts. Export a PDF
          from the print view, or share a local loopback link.
        </p>
      </header>
      {reportId ? (
        <ReportViewer key={reportId} projectId={projectId} reportId={reportId} enabled={isAuthenticated} />
      ) : (
        <ReportsList projectId={projectId} enabled={isAuthenticated} />
      )}
    </div>
  );
}

export function ReportsPage() {
  const { projectId, reportId } = useParams<{ projectId: string; reportId?: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <ReportsWorkbench key={projectId} projectId={projectId} reportId={reportId} />;
}
