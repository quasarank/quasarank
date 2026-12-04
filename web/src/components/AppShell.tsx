import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Activity,
  BookOpen,
  Briefcase,
  ChartLine,
  Clock,
  CodeXml,
  Compass,
  FileSearch,
  FileText,
  FolderKanban,
  Globe,
  KeyRound,
  LayoutDashboard,
  Link2,
  Plug,
  Plus,
  Sparkles,
  TrendingUp,
} from 'lucide-react';
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ChangeEvent,
} from 'react';
import { Link, NavLink, Outlet, useLocation, useNavigate, useParams } from 'react-router';
import { useJobEventStream } from '../hooks/useJobEventStream';
import {
  UnauthorizedError,
  checkSession,
  exchangeToken,
  isJobActive,
  listJobs,
  listProjects,
  onUnauthorized,
  type Project,
  type SseConnectionStatus,
} from '../lib/api';
import { UnlockModal } from './UnlockModal';

export const ACTIVE_PROJECT_STORAGE_KEY = 'lab.activeProjectId';

interface WorkspaceContextValue {
  projects: Project[];
  projectsLoading: boolean;
  projectsError: Error | null;
  refetchProjects: () => void;
  activeProject: Project | null;
  activeProjectId: string | null;
  setActiveProjectId: (projectId: string) => void;
  sseStatus: SseConnectionStatus;
  heartbeatCount: number;
  activeJobCount: number;
  isAuthenticated: boolean;
  isLocked: boolean;
  isExchangingToken: boolean;
}

const WorkspaceContext = createContext<WorkspaceContextValue | null>(null);

export function useWorkspace(): WorkspaceContextValue {
  const ctx = useContext(WorkspaceContext);
  if (!ctx) {
    throw new Error('useWorkspace must be used inside AppShell');
  }
  return ctx;
}

export function useOptionalWorkspace(): WorkspaceContextValue | null {
  return useContext(WorkspaceContext);
}

function readBootstrapTokenFromSearch(search: string): string | null {
  const params = new URLSearchParams(search);
  const token = params.get('token')?.trim() ?? '';
  return token.length > 0 ? token : null;
}

function stripBootstrapTokenFromURL(): void {
  const url = new URL(window.location.href);
  if (!url.searchParams.has('token')) {
    return;
  }
  url.searchParams.delete('token');
  const nextSearch = url.searchParams.toString();
  const nextUrl = `${url.pathname}${nextSearch ? `?${nextSearch}` : ''}${url.hash}`;
  window.history.replaceState(window.history.state, '', nextUrl);
}

function readStoredActiveProjectId(): string | null {
  try {
    const raw = window.localStorage.getItem(ACTIVE_PROJECT_STORAGE_KEY);
    return raw && raw.trim().length > 0 ? raw.trim() : null;
  } catch {
    return null;
  }
}

function writeStoredActiveProjectId(projectId: string): void {
  try {
    window.localStorage.setItem(ACTIVE_PROJECT_STORAGE_KEY, projectId);
  } catch {
    // Ignore storage write errors in restricted browsing contexts.
  }
}

export function AppShell() {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const location = useLocation();
  const params = useParams<{ projectId?: string }>();

  const [urlBootstrapToken] = useState<string | null>(() =>
    typeof window === 'undefined' ? null : readBootstrapTokenFromSearch(window.location.search),
  );
  const [exchangingToken, setExchangingToken] = useState<boolean>(() => urlBootstrapToken !== null);
  const [authLocked, setAuthLocked] = useState(false);
  const [storedProjectId, setStoredProjectId] = useState<string | null>(() =>
    typeof window === 'undefined' ? null : readStoredActiveProjectId(),
  );

  useEffect(() => {
    if (!urlBootstrapToken) {
      return undefined;
    }

    stripBootstrapTokenFromURL();

    let cancelled = false;
    void (async () => {
      try {
        await exchangeToken(urlBootstrapToken);
      } catch {
        // Fall through to session check so UnlockModal handles invalid or expired tokens.
      } finally {
        if (!cancelled) {
          setExchangingToken(false);
          void queryClient.invalidateQueries({ queryKey: ['session'] });
        }
      }
    })();

    return () => {
      cancelled = true;
    };
  }, [urlBootstrapToken, queryClient]);

  // The raw replaceState above only rewrites the address bar; the data router
  // still holds ?token= in its own location, and a later functional
  // setSearchParams would write it back. Strip it through the router as well,
  // as useGoogleLinkReturn does for its return parameters.
  useEffect(() => {
    const search = new URLSearchParams(location.search);
    if (!search.has('token')) {
      return;
    }
    search.delete('token');
    const nextSearch = search.toString();
    void navigate(
      {
        pathname: location.pathname,
        search: nextSearch ? `?${nextSearch}` : '',
        hash: location.hash,
      },
      { replace: true },
    );
  }, [location.pathname, location.search, location.hash, navigate]);

  useEffect(() => {
    return onUnauthorized(() => {
      if (!exchangingToken) {
        setAuthLocked(true);
      }
    });
  }, [exchangingToken]);

  const sessionQuery = useQuery({
    queryKey: ['session'],
    queryFn: checkSession,
    enabled: !exchangingToken,
    retry: false,
  });

  const isLocked = !exchangingToken && (authLocked || sessionQuery.error instanceof UnauthorizedError);
  const isAuthenticated =
    !exchangingToken && !authLocked && sessionQuery.data?.authenticated === true;

  const { sseStatus, heartbeatCount } = useJobEventStream(isAuthenticated);

  const projectsQuery = useQuery({
    queryKey: ['projects'],
    queryFn: () => listProjects(),
    enabled: isAuthenticated,
    retry: false,
  });

  const jobsQuery = useQuery({
    queryKey: ['jobs'],
    queryFn: () => listJobs(),
    enabled: isAuthenticated,
    retry: false,
  });

  const projects = useMemo<Project[]>(
    () => (projectsQuery.data ?? []).filter((project) => project.archived_at === null),
    [projectsQuery.data],
  );

  const setActiveProjectId = useCallback((projectId: string) => {
    setStoredProjectId(projectId);
    writeStoredActiveProjectId(projectId);
  }, []);

  const activeProject = useMemo<Project | null>(() => {
    if (projects.length === 0) {
      return null;
    }
    if (params.projectId) {
      const fromRoute = projects.find((project) => project.id === params.projectId);
      if (fromRoute) {
        return fromRoute;
      }
    }
    if (storedProjectId) {
      const fromStorage = projects.find((project) => project.id === storedProjectId);
      if (fromStorage) {
        return fromStorage;
      }
    }
    const configured = projects.find((project) => project.domain !== null);
    return configured ?? projects[0] ?? null;
  }, [projects, params.projectId, storedProjectId]);

  const activeJobCount = useMemo(() => {
    const jobs = jobsQuery.data?.jobs ?? [];
    return jobs.filter((job) => isJobActive(job.status)).length;
  }, [jobsQuery.data?.jobs]);

  const handleUnlocked = useCallback(() => {
    setAuthLocked(false);
    void queryClient.invalidateQueries();
  }, [queryClient]);

  function handleSwitcherChange(event: ChangeEvent<HTMLSelectElement>) {
    const nextId = event.target.value;
    if (!nextId) {
      return;
    }
    setActiveProjectId(nextId);
    if (location.pathname.startsWith('/projects/')) {
      if (location.pathname.includes('/context')) {
        void navigate(`/projects/${nextId}/context`);
      } else if (/^\/projects\/[^/]+\/keywords(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/keywords`);
      } else if (/^\/projects\/[^/]+\/domain(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/domain`);
      } else if (/^\/projects\/[^/]+\/audits?(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/audits`);
      } else if (/^\/projects\/[^/]+\/backlinks(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/backlinks`);
      } else if (/^\/projects\/[^/]+\/ai-visibility(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/ai-visibility`);
      } else if (/^\/projects\/[^/]+\/search-performance(?:\/|$)/.test(location.pathname)) {
        const tab = new URLSearchParams(location.search).get('tab');
        void navigate(
          `/projects/${nextId}/search-performance${tab ? `?tab=${encodeURIComponent(tab)}` : ''}`,
        );
      } else if (/^\/projects\/[^/]+\/integrations(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/integrations`);
      } else if (/^\/projects\/[^/]+\/rank-tracking(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/rank-tracking`);
      } else if (/^\/projects\/[^/]+\/dashboard(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/dashboard`);
      } else if (/^\/projects\/[^/]+\/reports(?:\/|$)/.test(location.pathname)) {
        // A report id belongs to the old project, so land on the new project's list.
        void navigate(`/projects/${nextId}/reports`);
      } else if (/^\/projects\/[^/]+\/embeds(?:\/|$)/.test(location.pathname)) {
        void navigate(`/projects/${nextId}/embeds`);
      }
    }
  }

  const { refetch: refetchProjectsQuery } = projectsQuery;
  const refetchProjects = useCallback(() => {
    void refetchProjectsQuery();
  }, [refetchProjectsQuery]);

  const projectsError = useMemo<Error | null>(() => {
    if (!projectsQuery.isError || projectsQuery.error instanceof UnauthorizedError) {
      return null;
    }
    return projectsQuery.error instanceof Error
      ? projectsQuery.error
      : new Error('Unable to load projects.');
  }, [projectsQuery.isError, projectsQuery.error]);

  const workspaceValue = useMemo<WorkspaceContextValue>(
    () => ({
      projects,
      projectsLoading: projectsQuery.isPending || projectsQuery.isLoading,
      projectsError,
      refetchProjects,
      activeProject,
      activeProjectId: activeProject?.id ?? null,
      setActiveProjectId,
      sseStatus,
      heartbeatCount,
      activeJobCount,
      isAuthenticated,
      isLocked,
      isExchangingToken: exchangingToken,
    }),
    [
      projects,
      projectsQuery.isPending,
      projectsQuery.isLoading,
      projectsError,
      refetchProjects,
      activeProject,
      setActiveProjectId,
      sseStatus,
      heartbeatCount,
      activeJobCount,
      isAuthenticated,
      isLocked,
      exchangingToken,
    ],
  );

  const contextRoute = activeProject ? `/projects/${activeProject.id}/context` : '/onboarding';
  const keywordsRoute = activeProject ? `/projects/${activeProject.id}/keywords` : '/onboarding';
  const domainRoute = activeProject ? `/projects/${activeProject.id}/domain` : '/onboarding';
  const auditsRoute = activeProject ? `/projects/${activeProject.id}/audits` : '/onboarding';
  const backlinksRoute = activeProject ? `/projects/${activeProject.id}/backlinks` : '/onboarding';
  const aiVisibilityRoute = activeProject
    ? `/projects/${activeProject.id}/ai-visibility`
    : '/onboarding';
  const searchPerformanceRoute = activeProject
    ? `/projects/${activeProject.id}/search-performance`
    : '/onboarding';
  const integrationsRoute = activeProject
    ? `/projects/${activeProject.id}/integrations`
    : '/onboarding';
  const rankTrackingRoute = activeProject
    ? `/projects/${activeProject.id}/rank-tracking`
    : '/onboarding';
  const dashboardRoute = activeProject ? `/projects/${activeProject.id}/dashboard` : '/onboarding';
  const reportsRoute = activeProject ? `/projects/${activeProject.id}/reports` : '/onboarding';
  const embedsRoute = activeProject ? `/projects/${activeProject.id}/embeds` : '/onboarding';

  const sseDotClass =
    sseStatus === 'connected'
      ? 'bg-emerald-500'
      : sseStatus === 'connecting' || sseStatus === 'reconnecting'
        ? 'bg-amber-500'
        : sseStatus === 'error'
          ? 'bg-red-500'
          : 'bg-slate-400';

  const navLinkClass = ({ isActive }: { isActive: boolean }) =>
    [
      'flex items-center justify-between rounded-lg px-3 py-2 text-sm font-medium transition-colors',
      isActive
        ? 'bg-slate-900 text-white'
        : 'text-slate-700 hover:bg-slate-100 hover:text-slate-900',
    ].join(' ');

  return (
    <WorkspaceContext.Provider value={workspaceValue}>
      <div className="flex min-h-screen bg-slate-50 text-slate-900">
        <aside className="flex w-64 shrink-0 flex-col border-r border-slate-200 bg-white">
          <div className="flex items-center justify-between border-b border-slate-200 px-4 py-4">
            <Link to="/" className="flex items-center gap-2.5 text-slate-900 no-underline">
              <div className="flex h-8 w-8 items-center justify-center rounded-lg bg-slate-900 text-white">
                <Compass className="h-4 w-4" aria-hidden="true" />
              </div>
              <div className="min-w-0 leading-tight">
                <span className="block text-sm font-semibold tracking-tight">Quasarank Lite</span>
                <span className="block text-[11px] font-medium text-slate-500">
                  SEO &amp; GEO Workbench
                </span>
              </div>
            </Link>
            <span
              data-testid="shell-sse-status"
              title={`SSE stream: ${sseStatus}`}
              className="inline-flex items-center gap-1.5 rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-600"
            >
              <span className={`h-2 w-2 rounded-full ${sseDotClass}`} aria-hidden="true" />
              <span>{sseStatus}</span>
            </span>
          </div>

          <div className="border-b border-slate-200 p-4">
            <label
              htmlFor="sidebar-project-switcher"
              className="flex items-center gap-1.5 text-xs font-medium tracking-wide text-slate-500 uppercase"
            >
              <Briefcase className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Active Project</span>
            </label>
            <select
              id="sidebar-project-switcher"
              data-testid="project-switcher"
              aria-label="Active project"
              value={activeProject?.id ?? ''}
              onChange={handleSwitcherChange}
              disabled={projects.length === 0}
              className="mt-2 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-2 text-sm font-medium text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none disabled:bg-slate-100 disabled:text-slate-500"
            >
              {projects.length === 0 ? (
                <option value="">No active projects</option>
              ) : (
                projects.map((project) => (
                  <option key={project.id} value={project.id}>
                    {project.name}
                  </option>
                ))
              )}
            </select>
            <p
              data-testid="active-project-domain"
              className="mt-1.5 truncate text-xs text-slate-500"
            >
              {activeProject?.domain ?? 'No domain configured'}
            </p>
            <Link
              to="/onboarding"
              className="mt-3 inline-flex w-full items-center justify-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <Plus className="h-3.5 w-3.5" aria-hidden="true" />
              <span>New Project</span>
            </Link>
          </div>

          <nav aria-label="Workspace navigation" className="flex-1 space-y-1 p-3">
            <NavLink to={dashboardRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <LayoutDashboard className="h-4 w-4" aria-hidden="true" />
                <span>Dashboard</span>
              </span>
            </NavLink>

            <NavLink to={contextRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <BookOpen className="h-4 w-4" aria-hidden="true" />
                <span>Project Context</span>
              </span>
            </NavLink>

            <NavLink to={keywordsRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <KeyRound className="h-4 w-4" aria-hidden="true" />
                <span>Keywords</span>
              </span>
            </NavLink>

            <NavLink to={domainRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <Globe className="h-4 w-4" aria-hidden="true" />
                <span>Domain Overview</span>
              </span>
            </NavLink>

            <NavLink to={auditsRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <FileSearch className="h-4 w-4" aria-hidden="true" />
                <span>Site Audit</span>
              </span>
            </NavLink>

            <NavLink to={backlinksRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <Link2 className="h-4 w-4" aria-hidden="true" />
                <span>Backlinks</span>
              </span>
            </NavLink>

            <NavLink to={aiVisibilityRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <Sparkles className="h-4 w-4" aria-hidden="true" />
                <span>AI Visibility</span>
              </span>
            </NavLink>

            <NavLink to={searchPerformanceRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <ChartLine className="h-4 w-4" aria-hidden="true" />
                <span>Search Performance</span>
              </span>
            </NavLink>

            <NavLink to={rankTrackingRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <TrendingUp className="h-4 w-4" aria-hidden="true" />
                <span>Rank Tracking</span>
              </span>
            </NavLink>

            <NavLink to={integrationsRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <Plug className="h-4 w-4" aria-hidden="true" />
                <span>Integrations</span>
              </span>
            </NavLink>

            <NavLink to={reportsRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <FileText className="h-4 w-4" aria-hidden="true" />
                <span>Reports</span>
              </span>
            </NavLink>

            <NavLink to={embedsRoute} className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <CodeXml className="h-4 w-4" aria-hidden="true" />
                <span>Embeds</span>
              </span>
            </NavLink>

            <NavLink to="/jobs" className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <Clock className="h-4 w-4" aria-hidden="true" />
                <span>Jobs &amp; Schedules</span>
              </span>
              {activeJobCount > 0 && (
                <span
                  data-testid="active-jobs-badge"
                  className="inline-flex min-w-5 items-center justify-center rounded-full bg-amber-500 px-1.5 py-0.5 text-[11px] font-semibold text-white"
                >
                  {activeJobCount}
                </span>
              )}
            </NavLink>

            <NavLink to="/projects" end className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <FolderKanban className="h-4 w-4" aria-hidden="true" />
                <span>Projects</span>
              </span>
            </NavLink>

            <NavLink to="/status" className={navLinkClass}>
              <span className="flex items-center gap-2.5">
                <Activity className="h-4 w-4" aria-hidden="true" />
                <span>System Status</span>
              </span>
            </NavLink>
          </nav>
        </aside>

        <main className="min-w-0 flex-1 overflow-y-auto">
          <Outlet />
        </main>
      </div>

      <UnlockModal open={isLocked} onUnlocked={handleUnlocked} />
    </WorkspaceContext.Provider>
  );
}
