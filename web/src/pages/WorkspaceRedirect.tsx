import { AlertCircle, Loader2 } from 'lucide-react';
import { useEffect } from 'react';
import { useNavigate } from 'react-router';
import { ACTIVE_PROJECT_STORAGE_KEY, useWorkspace } from '../components/AppShell';

function readPersistedProjectId(): string | null {
  try {
    const raw = window.localStorage.getItem(ACTIVE_PROJECT_STORAGE_KEY);
    return raw && raw.trim().length > 0 ? raw.trim() : null;
  } catch {
    return null;
  }
}

export function WorkspaceRedirect() {
  const navigate = useNavigate();
  const {
    projects,
    projectsLoading,
    projectsError,
    refetchProjects,
    isAuthenticated,
    setActiveProjectId,
  } = useWorkspace();

  useEffect(() => {
    if (!isAuthenticated || projectsLoading || projectsError) {
      return;
    }

    const activeProjects = projects.filter((project) => project.archived_at === null);
    const onlyUnconfiguredDefault =
      activeProjects.length === 0 ||
      (activeProjects.length === 1 &&
        activeProjects[0]?.name === 'Default' &&
        activeProjects[0]?.domain === null);

    if (onlyUnconfiguredDefault) {
      void navigate('/onboarding', { replace: true });
      return;
    }

    const storedId = readPersistedProjectId();
    const matchedStored = storedId
      ? activeProjects.find((project) => project.id === storedId)
      : undefined;
    const configured = activeProjects.find((project) => project.domain !== null);
    const target = matchedStored ?? configured ?? activeProjects[0];

    if (target) {
      setActiveProjectId(target.id);
      void navigate(`/projects/${target.id}/context`, { replace: true });
    } else {
      void navigate('/onboarding', { replace: true });
    }
  }, [isAuthenticated, projectsLoading, projectsError, projects, setActiveProjectId, navigate]);

  if (projectsError) {
    return (
      <div className="flex min-h-[60vh] items-center justify-center p-8">
        <div
          role="alert"
          data-testid="workspace-projects-error"
          className="w-full max-w-md rounded-xl border border-red-200 bg-white p-6 shadow-xs"
        >
          <div className="flex items-start gap-3">
            <AlertCircle className="mt-0.5 h-5 w-5 shrink-0 text-red-600" aria-hidden="true" />
            <div className="min-w-0 flex-1">
              <h1 className="text-sm font-semibold text-slate-900">
                Unable to load workspace projects
              </h1>
              <p className="mt-1 text-xs text-slate-600">{projectsError.message}</p>
              <button
                type="button"
                onClick={refetchProjects}
                className="mt-4 inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-2 text-xs font-medium text-white hover:bg-slate-800"
              >
                <span>Retry</span>
              </button>
            </div>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div className="flex min-h-[60vh] items-center justify-center p-8 text-slate-600">
      <div className="flex items-center gap-2.5 text-sm">
        <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
        <span>Loading workspace...</span>
      </div>
    </div>
  );
}
