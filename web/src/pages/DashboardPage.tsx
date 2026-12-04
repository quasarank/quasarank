import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, LayoutDashboard, Loader2, RefreshCw } from 'lucide-react';
import { Navigate, useParams } from 'react-router';
import { useWorkspace } from '../components/AppShell';
import { AIVisCard } from '../features/dashboard/AIVisCard';
import { AuditCard } from '../features/dashboard/AuditCard';
import { getDashboard, refreshDashboard, type DashboardResponse } from '../features/dashboard/api';
import { RankCard } from '../features/dashboard/RankCard';
import { SearchCard } from '../features/dashboard/SearchCard';
import { errorText } from '../features/first-party/api';
import { secondaryButtonClass } from '../features/first-party/format';

function dashboardQueryKey(projectId: string) {
  return ['dashboard', projectId] as const;
}

/** A coarse relative time ("just now", "5m ago", "3h ago", "2d ago"). */
function relativeTime(iso: string, now: number = Date.now()): string {
  const then = new Date(iso).getTime();
  if (Number.isNaN(then)) {
    return '-';
  }
  const minutes = Math.round((now - then) / 60_000);
  if (minutes < 1) {
    return 'just now';
  }
  if (minutes < 60) {
    return `${minutes}m ago`;
  }
  const hours = Math.round(minutes / 60);
  if (hours < 24) {
    return `${hours}h ago`;
  }
  return `${Math.round(hours / 24)}d ago`;
}

function anyRefreshInProgress(data: DashboardResponse): boolean {
  const { audit, search, rank, ai_vis } = data.cards;
  return audit.refresh_in_progress || search.refresh_in_progress || rank.refresh_in_progress || ai_vis.refresh_in_progress;
}

function DashboardWorkbench({ projectId }: { projectId: string }) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: dashboardQueryKey(projectId),
    queryFn: () => getDashboard(projectId),
    enabled: isAuthenticated,
    retry: false,
  });
  const refresh = useMutation({
    mutationFn: () => refreshDashboard(projectId),
    onSuccess: (data) => {
      queryClient.setQueryData(dashboardQueryKey(projectId), data);
    },
  });

  const data = query.data;
  const project = data?.project;

  return (
    <div data-testid="dashboard-page" data-project-id={projectId} className="mx-auto max-w-6xl space-y-6 px-6 py-8">
      <header className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <LayoutDashboard className="h-5 w-5 text-slate-700" aria-hidden="true" />
            <h1 className="text-xl font-semibold text-slate-900">Dashboard</h1>
          </div>
          {project && (
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <h2 className="text-base font-semibold text-slate-900">{project.name}</h2>
              <span className="text-sm text-slate-500">{project.domain ?? 'No domain configured'}</span>
              <span
                data-testid="dashboard-market-pill"
                className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-700"
              >
                {project.default_country} · {project.default_language}
              </span>
            </div>
          )}
          <p className="mt-1 text-sm text-slate-600">
            SEO and GEO overview for this project.
            {data && <span className="ml-1 text-slate-500">Last updated {relativeTime(data.generated_at)}.</span>}
          </p>
        </div>
        <button
          type="button"
          onClick={() => refresh.mutate()}
          disabled={!data || refresh.isPending}
          className={secondaryButtonClass}
        >
          {refresh.isPending ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          ) : (
            <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
          )}
          <span>Refresh</span>
        </button>
      </header>

      {data && anyRefreshInProgress(data) && (
        <p role="status" className="rounded-lg border border-sky-200 bg-sky-50 px-3 py-2 text-xs text-sky-800">
          Refresh already running in another tab
        </p>
      )}
      {refresh.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          {errorText(refresh.error)}
        </p>
      )}

      {query.isPending && isAuthenticated && (
        <p className="flex items-center gap-2 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          Loading dashboard...
        </p>
      )}
      {query.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          {errorText(query.error)}
        </p>
      )}

      {data && (
        <div className="grid gap-4 lg:grid-cols-2">
          <AuditCard projectId={projectId} card={data.cards.audit} />
          <SearchCard projectId={projectId} card={data.cards.search} />
          <RankCard projectId={projectId} card={data.cards.rank} />
          <AIVisCard projectId={projectId} card={data.cards.ai_vis} />
        </div>
      )}
    </div>
  );
}

export function DashboardPage() {
  const { projectId } = useParams<{ projectId: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <DashboardWorkbench key={projectId} projectId={projectId} />;
}
