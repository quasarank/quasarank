import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  ExternalLink,
  FileSearch,
  KeyRound,
  Loader2,
  Plus,
  Trash2,
  X,
} from 'lucide-react';
import { useState } from 'react';
import { Link, Navigate, useNavigate, useParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import {
  UnauthorizedError,
  deleteAudit,
  fetchAuditCapabilities,
  listAudits,
  type AuditListItem,
  type AuditStatus,
} from '../../lib/api';
import { AUDIT_PHASE_LABELS } from './auditCatalog';
import { CrawlerCredentialsPanel } from './CrawlerCredentialsPanel';
import { StartAuditModal } from './StartAuditModal';

export function AuditRouteRedirect() {
  const { projectId } = useParams<{ projectId?: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <Navigate to={`/projects/${encodeURIComponent(projectId)}/audits`} replace />;
}

function formatTimestamp(iso: string | null): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return date.toISOString().replace('T', ' ').slice(0, 19) + ' UTC';
}

function statusBadgeClass(status: AuditStatus): string {
  switch (status) {
    case 'running':
      return 'bg-blue-50 text-blue-700 ring-blue-600/20';
    case 'completed':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
    case 'failed':
      return 'bg-red-50 text-red-700 ring-red-600/20';
    case 'cancelled':
      return 'bg-slate-100 text-slate-600 ring-slate-500/20';
  }
}

export function AuditListPage() {
  const { projectId } = useParams<{ projectId: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { activeProject, isAuthenticated } = useWorkspace();

  const [startModalOpen, setStartModalOpen] = useState(false);
  const [crawlerAccessOpen, setCrawlerAccessOpen] = useState(false);
  const [deletingAudit, setDeletingAudit] = useState<AuditListItem | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);

  const resolvedProjectId = projectId ?? '';

  const auditsQuery = useQuery({
    queryKey: ['audits', resolvedProjectId],
    queryFn: () => listAudits(resolvedProjectId, { limit: 50, offset: 0 }),
    enabled: isAuthenticated && resolvedProjectId.length > 0,
    retry: false,
  });

  const capabilitiesQuery = useQuery({
    queryKey: ['audit-capabilities', resolvedProjectId],
    queryFn: () => fetchAuditCapabilities(resolvedProjectId),
    enabled: isAuthenticated && resolvedProjectId.length > 0,
    retry: false,
  });

  const deleteMutation = useMutation({
    mutationFn: (auditId: string) => deleteAudit(resolvedProjectId, auditId),
    onSuccess: () => {
      setDeletingAudit(null);
      setDeleteError(null);
      void queryClient.invalidateQueries({ queryKey: ['audits', resolvedProjectId] });
    },
    onError: (error) => {
      setDeleteError(error instanceof Error ? error.message : 'Unable to delete site audit.');
    },
  });

  const loadError =
    auditsQuery.isError && !(auditsQuery.error instanceof UnauthorizedError)
      ? auditsQuery.error instanceof Error
        ? auditsQuery.error.message
        : 'Unable to load site audits.'
      : null;

  const audits = auditsQuery.data?.audits ?? [];
  const activeDomain =
    activeProject?.id === resolvedProjectId ? activeProject.domain : null;
  const defaultStartUrl = activeDomain ? `https://${activeDomain}` : '';
  const canStoreCrawlerAccess = capabilitiesQuery.data?.canStoreCrawlerAccess === true;

  if (!resolvedProjectId) {
    return <Navigate to="/projects" replace />;
  }

  return (
    <div className="mx-auto max-w-6xl space-y-6 px-6 py-8">
      <header className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-xl font-semibold text-slate-900">Site Audit</h1>
          <p className="mt-1 text-sm text-slate-600">
            Run full technical SEO crawls, inspect all 33 rules, and review page-level metadata
            {activeDomain ? ` for ${activeDomain}` : ''}.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {canStoreCrawlerAccess && (
            <button
              type="button"
              onClick={() => setCrawlerAccessOpen(true)}
              className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
            >
              <KeyRound className="h-4 w-4" aria-hidden="true" />
              <span>Crawler Access</span>
            </button>
          )}
          <button
            type="button"
            onClick={() => setStartModalOpen(true)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-2 text-sm font-medium text-white hover:bg-slate-800"
          >
            <Plus className="h-4 w-4" aria-hidden="true" />
            <span>Start Audit</span>
          </button>
        </div>
      </header>

      {loadError && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          <div className="flex items-start gap-2">
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>Failed to load audits: {loadError}</span>
          </div>
          <button
            type="button"
            onClick={() => void auditsQuery.refetch()}
            className="rounded-md border border-red-300 bg-white px-3 py-1 text-xs font-medium text-red-700 hover:bg-red-50"
          >
            Retry
          </button>
        </div>
      )}

      {auditsQuery.isLoading ? (
        <div className="flex items-center justify-center gap-3 rounded-xl border border-slate-200 bg-white px-6 py-12 text-sm text-slate-600 shadow-xs">
          <Loader2 className="h-5 w-5 animate-spin text-slate-700" aria-hidden="true" />
          <span>Loading site audits...</span>
        </div>
      ) : audits.length === 0 ? (
        <section className="rounded-xl border border-slate-200 bg-white px-6 py-12 text-center shadow-xs">
          <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-xl bg-slate-100 text-slate-600">
            <FileSearch className="h-6 w-6" aria-hidden="true" />
          </div>
          <h2 className="mt-4 text-base font-semibold text-slate-900">No site audits yet</h2>
          <p className="mx-auto mt-1.5 max-w-md text-sm text-slate-600">
            Launch your first crawl to inspect HTTP status codes, head tags, duplicates, redirect
            chains, broken internal links, and crawlability.
          </p>
          <button
            type="button"
            onClick={() => setStartModalOpen(true)}
            className="mt-5 inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800"
          >
            <Plus className="h-4 w-4" aria-hidden="true" />
            <span>Start Audit</span>
          </button>
        </section>
      ) : (
        <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
          <div className="border-b border-slate-200 px-6 py-4">
            <h2 className="text-sm font-semibold text-slate-900">
              Audit History ({auditsQuery.data?.totalCount ?? audits.length})
            </h2>
          </div>

          <div className="overflow-x-auto">
            <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
              <thead className="bg-slate-50">
                <tr>
                  <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                    Status
                  </th>
                  <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                    Start URL
                  </th>
                  <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                    Pages Crawled
                  </th>
                  <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                    Issues
                  </th>
                  <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                    Started
                  </th>
                  <th className="px-6 py-3 text-right text-xs font-medium tracking-wider text-slate-500 uppercase">
                    Actions
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-200 bg-white">
                {audits.map((audit) => {
                  const detailHref = `/projects/${encodeURIComponent(resolvedProjectId)}/audits/${encodeURIComponent(audit.id)}`;
                  return (
                    <tr key={audit.id} className="hover:bg-slate-50/70">
                      <td className="px-6 py-3 whitespace-nowrap">
                        <div className="flex items-center gap-2">
                          <span
                            className={`inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium capitalize ring-1 ring-inset ${statusBadgeClass(audit.status)}`}
                          >
                            {audit.status}
                          </span>
                          {audit.status === 'running' && (
                            <span className="text-xs text-slate-500">
                              {AUDIT_PHASE_LABELS[audit.currentPhase]}
                            </span>
                          )}
                        </div>
                      </td>
                      <td className="max-w-xs px-6 py-3 font-mono text-xs text-slate-900">
                        <Link
                          to={detailHref}
                          className="block truncate text-slate-900 underline-offset-2 hover:underline"
                          title={audit.startUrl}
                        >
                          {audit.startUrl}
                        </Link>
                      </td>
                      <td className="px-6 py-3 font-mono text-xs text-slate-700 whitespace-nowrap">
                        {audit.pagesTotal > 0
                          ? `${audit.pagesCrawled} / ${audit.pagesTotal}`
                          : String(audit.pagesCrawled)}
                      </td>
                      <td className="px-6 py-3 whitespace-nowrap">
                        <div className="flex items-center gap-1.5 text-xs">
                          <span className="rounded bg-red-50 px-1.5 py-0.5 font-medium text-red-700">
                            {audit.criticalCount} C
                          </span>
                          <span className="rounded bg-amber-50 px-1.5 py-0.5 font-medium text-amber-800">
                            {audit.warningCount} W
                          </span>
                          <span className="rounded bg-sky-50 px-1.5 py-0.5 font-medium text-sky-700">
                            {audit.infoCount} I
                          </span>
                        </div>
                      </td>
                      <td className="px-6 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                        {formatTimestamp(audit.startedAt)}
                      </td>
                      <td className="px-6 py-3 text-right whitespace-nowrap">
                        <div className="inline-flex items-center gap-1.5">
                          <Link
                            to={detailHref}
                            className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                          >
                            <ExternalLink className="h-3 w-3" aria-hidden="true" />
                            <span>View</span>
                          </Link>
                          <button
                            type="button"
                            onClick={() => {
                              setDeleteError(null);
                              setDeletingAudit(audit);
                            }}
                            className="inline-flex items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2.5 py-1 text-xs font-medium text-red-700 hover:bg-red-100"
                          >
                            <Trash2 className="h-3 w-3" aria-hidden="true" />
                            <span>Delete</span>
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </section>
      )}

      <StartAuditModal
        open={startModalOpen}
        onOpenChange={setStartModalOpen}
        projectId={resolvedProjectId}
        defaultStartUrl={defaultStartUrl}
        capabilities={capabilitiesQuery.data}
        onStarted={(auditId) => {
          void navigate(
            `/projects/${encodeURIComponent(resolvedProjectId)}/audits/${encodeURIComponent(auditId)}`,
          );
        }}
      />

      <Dialog.Root
        open={canStoreCrawlerAccess && crawlerAccessOpen}
        onOpenChange={setCrawlerAccessOpen}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-lg -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <div className="flex items-start justify-between gap-4">
              <div>
                <Dialog.Title className="text-base font-semibold text-slate-900">
                  Crawler Access
                </Dialog.Title>
                <Dialog.Description className="mt-1 text-sm text-slate-600">
                  Manage per-host crawler credentials used by every site audit in this project.
                </Dialog.Description>
              </div>
              <Dialog.Close asChild>
                <button
                  type="button"
                  aria-label="Close crawler access dialog"
                  className="rounded-lg p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
                >
                  <X className="h-4 w-4" aria-hidden="true" />
                </button>
              </Dialog.Close>
            </div>
            <div className="mt-4">
              <CrawlerCredentialsPanel
                projectId={resolvedProjectId}
                defaultHost={activeDomain ?? undefined}
              />
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      <Dialog.Root
        open={deletingAudit !== null}
        onOpenChange={(open) => {
          if (!open) {
            setDeletingAudit(null);
            setDeleteError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Delete Site Audit
            </Dialog.Title>
            <Dialog.Description className="mt-1.5 text-sm text-slate-600">
              Permanently delete the audit for{' '}
              <span className="font-mono font-medium text-slate-900">
                {deletingAudit?.startUrl}
              </span>
              ? All crawled pages, issues, and cached link snapshots for this run will be removed.
            </Dialog.Description>

            {deleteError && (
              <div
                role="alert"
                className="mt-3 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
              >
                {deleteError}
              </div>
            )}

            <div className="mt-5 flex justify-end gap-2">
              <Dialog.Close asChild>
                <button
                  type="button"
                  className="rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
                >
                  Cancel
                </button>
              </Dialog.Close>
              <button
                type="button"
                disabled={deleteMutation.isPending || deletingAudit === null}
                onClick={() => {
                  if (deletingAudit) {
                    deleteMutation.mutate(deletingAudit.id);
                  }
                }}
                className="inline-flex items-center gap-1.5 rounded-lg bg-red-600 px-4 py-2 text-sm font-medium text-white hover:bg-red-700 disabled:opacity-50"
              >
                {deleteMutation.isPending ? 'Deleting...' : 'Delete Audit'}
              </button>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
}
