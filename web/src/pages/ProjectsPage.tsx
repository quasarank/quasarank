import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  Archive,
  ArchiveRestore,
  ExternalLink,
  Pencil,
  Plus,
  Trash2,
} from 'lucide-react';
import { useMemo, useState, type FormEvent } from 'react';
import { Link, useNavigate } from 'react-router';
import { useWorkspace } from '../components/AppShell';
import {
  UnauthorizedError,
  archiveProject,
  createProject,
  deleteProject,
  listProjects,
  restoreProject,
  updateProject,
  type Project,
} from '../lib/api';
import {
  DEFAULT_LANGUAGE,
  DEFAULT_LOCATION_CODE,
  DEFAULT_MARKET_COUNTRY,
  MARKET_OPTIONS,
  getDefaultLanguageForLocation,
  getLanguageLabel,
  getMarketByCountry,
  normalizeClientDomain,
} from '../lib/markets';

function formatShortDate(iso: string | null): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return date.toISOString().slice(0, 10);
}

interface ProjectFormState {
  name: string;
  brandName: string;
  domain: string;
  country: string;
  locationCode: number;
  language: string;
}

const emptyFormState: ProjectFormState = {
  name: '',
  brandName: '',
  domain: '',
  country: DEFAULT_MARKET_COUNTRY,
  locationCode: DEFAULT_LOCATION_CODE,
  language: DEFAULT_LANGUAGE,
};

export function ProjectsPage() {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const { activeProjectId, setActiveProjectId, isAuthenticated } = useWorkspace();

  const [createOpen, setCreateOpen] = useState(false);
  const [editingProject, setEditingProject] = useState<Project | null>(null);
  const [archivingProject, setArchivingProject] = useState<Project | null>(null);
  const [deletingProject, setDeletingProject] = useState<Project | null>(null);
  const [forceDelete, setForceDelete] = useState(false);

  const [formState, setFormState] = useState<ProjectFormState>(emptyFormState);
  const [formError, setFormError] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);

  const projectsQuery = useQuery({
    queryKey: ['projects', 'all'],
    queryFn: () => listProjects({ includeArchived: true }),
    enabled: isAuthenticated,
    retry: false,
  });

  const projectsLoadError =
    projectsQuery.isError && !(projectsQuery.error instanceof UnauthorizedError)
      ? projectsQuery.error instanceof Error
        ? projectsQuery.error.message
        : 'Unable to load projects.'
      : null;

  const allProjects = projectsQuery.data ?? [];
  const activeProjects = useMemo(
    () => allProjects.filter((project) => project.archived_at === null),
    [allProjects],
  );
  const archivedProjects = useMemo(
    () => allProjects.filter((project) => project.archived_at !== null),
    [allProjects],
  );

  const soleActiveProject = activeProjects.length <= 1;

  const selectedFormMarket = useMemo(
    () => getMarketByCountry(formState.country) ?? null,
    [formState.country],
  );

  const customCountryOption = useMemo(() => {
    if (selectedFormMarket === null && formState.country) {
      return {
        country: formState.country,
        locationCode: formState.locationCode,
      };
    }
    if (editingProject && !getMarketByCountry(editingProject.default_country)) {
      return {
        country: editingProject.default_country,
        locationCode: editingProject.location_code,
      };
    }
    return null;
  }, [selectedFormMarket, formState.country, formState.locationCode, editingProject]);

  const formLanguages = useMemo(() => {
    if (!selectedFormMarket) {
      return formState.language ? [formState.language] : [DEFAULT_LANGUAGE];
    }
    const langs = selectedFormMarket.languages;
    if (langs.includes(formState.language)) {
      return langs;
    }
    return [...langs, formState.language];
  }, [selectedFormMarket, formState.language]);

  const createMutation = useMutation({
    mutationFn: () => {
      const trimmedDomain = formState.domain.trim();
      let normalizedDomain: string | undefined;
      if (trimmedDomain) {
        const norm = normalizeClientDomain(trimmedDomain);
        if (!norm) {
          throw new Error('Enter a valid public domain (for example, acme.com).');
        }
        normalizedDomain = norm;
      }
      return createProject({
        name: formState.name.trim(),
        brand_name: formState.brandName.trim() || undefined,
        domain: normalizedDomain,
        default_country: formState.country,
        location_code: formState.locationCode,
        default_language: formState.language,
      });
    },
    onSuccess: (created) => {
      setCreateOpen(false);
      setFormError(null);
      setActionError(null);
      setActiveProjectId(created.id);
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
    },
    onError: (error) => {
      setFormError(error instanceof Error ? error.message : 'Unable to create project.');
    },
  });

  const editMutation = useMutation({
    mutationFn: () => {
      if (!editingProject) {
        throw new Error('No project selected for editing.');
      }
      const trimmedDomain = formState.domain.trim();
      let domainPatch: string | null = null;
      if (trimmedDomain) {
        const norm = normalizeClientDomain(trimmedDomain);
        if (!norm) {
          throw new Error('Enter a valid public domain (for example, acme.com).');
        }
        domainPatch = norm;
      }
      const trimmedBrand = formState.brandName.trim();
      return updateProject(editingProject.id, {
        name: formState.name.trim(),
        brand_name: trimmedBrand ? trimmedBrand : null,
        domain: domainPatch,
        default_country: formState.country,
        location_code: formState.locationCode,
        default_language: formState.language,
      });
    },
    onSuccess: () => {
      setEditingProject(null);
      setFormError(null);
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
    },
    onError: (error) => {
      setFormError(error instanceof Error ? error.message : 'Unable to update project.');
    },
  });

  const archiveMutation = useMutation({
    mutationFn: (projectId: string) => archiveProject(projectId),
    onSuccess: (archived) => {
      setArchivingProject(null);
      setActionError(null);
      if (archived.id === activeProjectId) {
        const remaining = activeProjects.find((project) => project.id !== archived.id);
        if (remaining) {
          setActiveProjectId(remaining.id);
        }
      }
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
    },
    onError: (error) => {
      setArchivingProject(null);
      setActionError(error instanceof Error ? error.message : 'Unable to archive project.');
    },
  });

  const restoreMutation = useMutation({
    mutationFn: (projectId: string) => restoreProject(projectId),
    onSuccess: () => {
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
    },
    onError: (error) => {
      setActionError(error instanceof Error ? error.message : 'Unable to restore project.');
    },
  });

  const deleteMutation = useMutation({
    mutationFn: ({ projectId, force }: { projectId: string; force: boolean }) =>
      deleteProject(projectId, { force }),
    onSuccess: (deleted) => {
      setDeletingProject(null);
      setForceDelete(false);
      setDeleteError(null);
      setActionError(null);
      if (deleted.id === activeProjectId) {
        const remaining = activeProjects.find((project) => project.id !== deleted.id);
        if (remaining) {
          setActiveProjectId(remaining.id);
        }
      }
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
    },
    onError: (error) => {
      setDeleteError(error instanceof Error ? error.message : 'Unable to delete project.');
    },
  });

  function openCreateDialog() {
    setFormState(emptyFormState);
    setFormError(null);
    setCreateOpen(true);
  }

  function openEditDialog(project: Project) {
    setFormState({
      name: project.name,
      brandName: project.brand_name ?? '',
      domain: project.domain ?? '',
      country: project.default_country,
      locationCode: project.location_code,
      language: project.default_language,
    });
    setFormError(null);
    setEditingProject(project);
  }

  function handleFormCountryChange(nextCountry: string) {
    const market = getMarketByCountry(nextCountry);
    if (market) {
      setFormState((prev) => ({
        ...prev,
        country: nextCountry,
        locationCode: market.locationCode,
        language: getDefaultLanguageForLocation(market.locationCode),
      }));
      return;
    }
    if (editingProject && nextCountry === editingProject.default_country) {
      setFormState((prev) => ({
        ...prev,
        country: editingProject.default_country,
        locationCode: editingProject.location_code,
        language: editingProject.default_language,
      }));
      return;
    }
    setFormState((prev) => ({
      ...prev,
      country: nextCountry,
    }));
  }

  function handleCreateSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!formState.name.trim()) {
      setFormError('Project name is required.');
      return;
    }
    createMutation.mutate();
  }

  function handleEditSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!formState.name.trim()) {
      setFormError('Project name is required.');
      return;
    }
    editMutation.mutate();
  }

  function handleSelectProject(project: Project) {
    setActiveProjectId(project.id);
    void navigate(`/projects/${project.id}/context`);
  }

  const deletingLastActive =
    deletingProject !== null && deletingProject.archived_at === null && soleActiveProject;

  return (
    <div className="mx-auto max-w-5xl space-y-6 px-6 py-8">
      <header className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-xl font-semibold text-slate-900">Projects</h1>
          <p className="mt-1 text-sm text-slate-600">
            Manage active workspace projects, default market routing, and archived sites.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Link
            to="/onboarding"
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
          >
            <span>Guided Setup</span>
          </Link>
          <button
            type="button"
            onClick={openCreateDialog}
            className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-2 text-sm font-medium text-white hover:bg-slate-800"
          >
            <Plus className="h-4 w-4" aria-hidden="true" />
            <span>New Project</span>
          </button>
        </div>
      </header>

      {projectsLoadError && (
        <div
          role="alert"
          data-testid="projects-load-error"
          className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          <div className="flex items-start gap-2">
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>Failed to load projects: {projectsLoadError}</span>
          </div>
          <button
            type="button"
            onClick={() => void projectsQuery.refetch()}
            className="rounded-md border border-red-300 bg-white px-3 py-1 text-xs font-medium text-red-700 hover:bg-red-50"
          >
            Retry
          </button>
        </div>
      )}

      {actionError && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          <span>{actionError}</span>
        </div>
      )}

      <section
        data-testid="active-projects-section"
        className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
      >
        <div className="flex items-center justify-between border-b border-slate-200 px-6 py-4">
          <div>
            <h2 className="text-sm font-semibold text-slate-900">
              Active Projects ({activeProjects.length})
            </h2>
            {soleActiveProject && activeProjects.length === 1 && (
              <p className="mt-0.5 text-xs text-slate-500">
                Archiving is disabled while only one active project remains.
              </p>
            )}
          </div>
        </div>

        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
            <thead className="bg-slate-50">
              <tr>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Project
                </th>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Domain
                </th>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Market
                </th>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Created
                </th>
                <th className="px-6 py-3 text-right text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Actions
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {activeProjects.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-6 py-6 text-center text-xs text-slate-500">
                    {projectsQuery.isLoading
                      ? 'Loading projects...'
                      : projectsLoadError
                        ? 'Unable to display active projects while the server request is failing.'
                        : 'No active projects.'}
                  </td>
                </tr>
              ) : (
                activeProjects.map((project) => {
                  const isCurrent = project.id === activeProjectId;
                  return (
                    <tr key={project.id}>
                      <td className="px-6 py-3 whitespace-nowrap">
                        <div className="flex items-center gap-2">
                          <span className="font-medium text-slate-900">{project.name}</span>
                          {isCurrent && (
                            <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700 ring-1 ring-emerald-600/20 ring-inset">
                              Active
                            </span>
                          )}
                        </div>
                        {project.brand_name && (
                          <div className="text-xs text-slate-500">{project.brand_name}</div>
                        )}
                      </td>
                      <td className="px-6 py-3 font-mono text-xs text-slate-700 whitespace-nowrap">
                        {project.domain ?? (
                          <span className="font-sans text-slate-400">No domain configured</span>
                        )}
                      </td>
                      <td className="px-6 py-3 text-xs text-slate-600 whitespace-nowrap">
                        {project.default_country} / {project.default_language} (
                        {project.location_code})
                      </td>
                      <td className="px-6 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                        {formatShortDate(project.created_at)}
                      </td>
                      <td className="px-6 py-3 text-right whitespace-nowrap">
                        <div className="inline-flex items-center gap-1.5">
                          <button
                            type="button"
                            onClick={() => handleSelectProject(project)}
                            className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                          >
                            <ExternalLink className="h-3 w-3" aria-hidden="true" />
                            <span>Open</span>
                          </button>
                          <button
                            type="button"
                            onClick={() => openEditDialog(project)}
                            className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                          >
                            <Pencil className="h-3 w-3" aria-hidden="true" />
                            <span>Edit</span>
                          </button>
                          <button
                            type="button"
                            disabled={soleActiveProject}
                            title={
                              soleActiveProject
                                ? 'Cannot archive the only active project'
                                : 'Archive project'
                            }
                            onClick={() => setArchivingProject(project)}
                            className="inline-flex items-center gap-1 rounded-md border border-amber-300 bg-amber-50 px-2.5 py-1 text-xs font-medium text-amber-800 hover:bg-amber-100 disabled:cursor-not-allowed disabled:border-slate-200 disabled:bg-slate-100 disabled:text-slate-400"
                          >
                            <Archive className="h-3 w-3" aria-hidden="true" />
                            <span>Archive</span>
                          </button>
                          <button
                            type="button"
                            onClick={() => {
                              setForceDelete(false);
                              setDeleteError(null);
                              setDeletingProject(project);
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
                })
              )}
            </tbody>
          </table>
        </div>
      </section>

      <section
        data-testid="archived-projects-section"
        className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
      >
        <div className="border-b border-slate-200 px-6 py-4">
          <h2 className="text-sm font-semibold text-slate-900">
            Archived Projects ({archivedProjects.length})
          </h2>
        </div>

        <div className="overflow-x-auto">
          <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
            <thead className="bg-slate-50">
              <tr>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Project
                </th>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Domain
                </th>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Market
                </th>
                <th className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Archived
                </th>
                <th className="px-6 py-3 text-right text-xs font-medium tracking-wider text-slate-500 uppercase">
                  Actions
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200 bg-white">
              {archivedProjects.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-6 py-6 text-center text-xs text-slate-500">
                    {projectsQuery.isLoading
                      ? 'Loading projects...'
                      : projectsLoadError
                        ? 'Unable to display archived projects while the server request is failing.'
                        : 'No archived projects.'}
                  </td>
                </tr>
              ) : (
                archivedProjects.map((project) => (
                  <tr key={project.id}>
                    <td className="px-6 py-3 font-medium text-slate-700 whitespace-nowrap">
                      {project.name}
                    </td>
                    <td className="px-6 py-3 font-mono text-xs text-slate-600 whitespace-nowrap">
                      {project.domain ?? 'No domain configured'}
                    </td>
                    <td className="px-6 py-3 text-xs text-slate-500 whitespace-nowrap">
                      {project.default_country} / {project.default_language}
                    </td>
                    <td className="px-6 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                      {formatShortDate(project.archived_at)}
                    </td>
                    <td className="px-6 py-3 text-right whitespace-nowrap">
                      <div className="inline-flex items-center gap-1.5">
                        <button
                          type="button"
                          disabled={restoreMutation.isPending}
                          onClick={() => restoreMutation.mutate(project.id)}
                          className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
                        >
                          <ArchiveRestore className="h-3 w-3" aria-hidden="true" />
                          <span>Restore</span>
                        </button>
                        <button
                          type="button"
                          onClick={() => {
                            setForceDelete(false);
                            setDeleteError(null);
                            setDeletingProject(project);
                          }}
                          className="inline-flex items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2.5 py-1 text-xs font-medium text-red-700 hover:bg-red-100"
                        >
                          <Trash2 className="h-3 w-3" aria-hidden="true" />
                          <span>Delete</span>
                        </button>
                      </div>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </section>

      {/* Create / Edit Project Modal */}
      <Dialog.Root
        open={createOpen || editingProject !== null}
        onOpenChange={(open) => {
          if (!open) {
            setCreateOpen(false);
            setEditingProject(null);
            setFormError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 w-full max-w-lg -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              {editingProject ? 'Edit Project' : 'Create Project'}
            </Dialog.Title>
            <Dialog.Description className="mt-1 text-sm text-slate-600">
              {editingProject
                ? 'Update project identity, normalized domain, or default search market.'
                : 'Add a new project to your local workspace.'}
            </Dialog.Description>

            <form
              onSubmit={editingProject ? handleEditSubmit : handleCreateSubmit}
              className="mt-5 space-y-4"
            >
              <div>
                <label
                  htmlFor="project-modal-name"
                  className="block text-sm font-medium text-slate-700"
                >
                  Name
                </label>
                <input
                  id="project-modal-name"
                  type="text"
                  required
                  maxLength={120}
                  value={formState.name}
                  onChange={(event) =>
                    setFormState((prev) => ({ ...prev, name: event.target.value }))
                  }
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div className="grid gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="project-modal-domain"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Domain
                  </label>
                  <input
                    id="project-modal-domain"
                    type="text"
                    value={formState.domain}
                    onChange={(event) =>
                      setFormState((prev) => ({ ...prev, domain: event.target.value }))
                    }
                    placeholder="acme.com"
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="project-modal-brand"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Brand Name
                  </label>
                  <input
                    id="project-modal-brand"
                    type="text"
                    maxLength={120}
                    value={formState.brandName}
                    onChange={(event) =>
                      setFormState((prev) => ({ ...prev, brandName: event.target.value }))
                    }
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              </div>

              <div className="grid gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="project-modal-country"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Country
                  </label>
                  <select
                    id="project-modal-country"
                    value={formState.country}
                    onChange={(event) => handleFormCountryChange(event.target.value)}
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  >
                    {customCountryOption && (
                      <option value={customCountryOption.country}>
                        {customCountryOption.country} (Location {customCountryOption.locationCode})
                      </option>
                    )}
                    {MARKET_OPTIONS.map((option) => (
                      <option key={option.country} value={option.country}>
                        {option.label} ({option.country})
                      </option>
                    ))}
                  </select>
                </div>
                <div>
                  <label
                    htmlFor="project-modal-language"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Language
                  </label>
                  <select
                    id="project-modal-language"
                    value={formState.language}
                    onChange={(event) =>
                      setFormState((prev) => ({ ...prev, language: event.target.value }))
                    }
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  >
                    {formLanguages.map((code) => (
                      <option key={code} value={code}>
                        {getLanguageLabel(code)} ({code})
                      </option>
                    ))}
                  </select>
                </div>
              </div>

              {formError && (
                <div
                  role="alert"
                  className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
                >
                  {formError}
                </div>
              )}

              <div className="flex justify-end gap-2 pt-2">
                <Dialog.Close asChild>
                  <button
                    type="button"
                    className="rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Cancel
                  </button>
                </Dialog.Close>
                <button
                  type="submit"
                  disabled={createMutation.isPending || editMutation.isPending}
                  className="rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  {editingProject ? 'Save Changes' : 'Create Project'}
                </button>
              </div>
            </form>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Archive Confirmation Modal */}
      <Dialog.Root
        open={archivingProject !== null}
        onOpenChange={(open) => {
          if (!open) {
            setArchivingProject(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Archive Project
            </Dialog.Title>
            <Dialog.Description className="mt-1.5 text-sm text-slate-600">
              Archive <span className="font-semibold">{archivingProject?.name}</span>? Archived
              projects retain all saved context and can be restored later.
            </Dialog.Description>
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
                disabled={archiveMutation.isPending}
                onClick={() => {
                  if (archivingProject) {
                    archiveMutation.mutate(archivingProject.id);
                  }
                }}
                className="rounded-lg bg-amber-600 px-4 py-2 text-sm font-medium text-white hover:bg-amber-700 disabled:opacity-50"
              >
                Confirm Archive
              </button>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Permanent Delete Confirmation Modal */}
      <Dialog.Root
        open={deletingProject !== null}
        onOpenChange={(open) => {
          if (!open) {
            setDeletingProject(null);
            setForceDelete(false);
            setDeleteError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Delete Project Permanently
            </Dialog.Title>
            <Dialog.Description className="mt-1.5 text-sm text-slate-600">
              Permanently delete <span className="font-semibold">{deletingProject?.name}</span> and
              all linked context, competitors, key pages, jobs, and schedules? This cannot be
              undone.
            </Dialog.Description>
            {deletingLastActive && (
              <label className="mt-4 flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900">
                <input
                  type="checkbox"
                  checked={forceDelete}
                  onChange={(event) => setForceDelete(event.target.checked)}
                  className="mt-0.5 h-4 w-4 rounded border-amber-400"
                />
                <span>
                  This is the only active project. Confirm force delete (a fresh Default project
                  will be created on next load).
                </span>
              </label>
            )}
            {deleteError && (
              <div
                role="alert"
                data-testid="delete-project-error"
                className="mt-4 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{deleteError}</span>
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
                disabled={deleteMutation.isPending || (deletingLastActive && !forceDelete)}
                onClick={() => {
                  if (deletingProject) {
                    setDeleteError(null);
                    deleteMutation.mutate({
                      projectId: deletingProject.id,
                      force: deletingLastActive ? forceDelete : false,
                    });
                  }
                }}
                className="rounded-lg bg-red-600 px-4 py-2 text-sm font-medium text-white hover:bg-red-700 disabled:opacity-50"
              >
                Delete Permanently
              </button>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
}
