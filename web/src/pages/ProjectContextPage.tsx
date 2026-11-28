import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  useReactTable,
} from '@tanstack/react-table';
import {
  AlertCircle,
  BookOpen,
  Check,
  Copy,
  Eye,
  FileText,
  Globe,
  History,
  Pencil,
  Plus,
  Save,
  Trash2,
  X,
} from 'lucide-react';
import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import { useParams } from 'react-router';
import { useWorkspace } from '../components/AppShell';
import {
  getProjectContext,
  patchProjectContext,
  type CanonicalSectionKey,
  type Competitor,
  type CustomSection,
  type KeyPage,
  type KeyPageRole,
  type PatchOp,
  type ProjectContext,
} from '../lib/api';
import { countRunes } from '../lib/markets';

const PROSE_MAX_RUNES = 4000;
const RESEARCH_LOG_MAX_RUNES = 1000;
const MAX_CUSTOM_SECTIONS = 20;
const MAX_COMPETITORS = 100;
const MAX_KEY_PAGES = 100;
const CUSTOM_SLUG_PATTERN = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;

interface CanonicalSectionMeta {
  key: CanonicalSectionKey;
  label: string;
  placeholder: string;
}

const CANONICAL_SECTIONS: readonly CanonicalSectionMeta[] = [
  {
    key: 'business_overview',
    label: 'Business overview',
    placeholder: 'Describe products, services, target audience, and business model...',
  },
  {
    key: 'current_goal',
    label: 'Current goal',
    placeholder: 'Define immediate organic growth targets, launch priorities, or focus markets...',
  },
  {
    key: 'positioning',
    label: 'Positioning',
    placeholder: 'Explain key differentiators, pricing tier, and competitive advantages...',
  },
  {
    key: 'writing_preferences',
    label: 'Writing preferences',
    placeholder: 'Capture tone of voice, formatting rules, terminology, and phrases to avoid...',
  },
];

const KEY_PAGE_ROLES: readonly KeyPageRole[] = ['hub', 'spoke', 'money', 'other'];

function keyPageRoleBadgeClass(role: KeyPageRole): string {
  switch (role) {
    case 'hub':
      return 'bg-indigo-50 text-indigo-700 ring-indigo-600/20';
    case 'spoke':
      return 'bg-sky-50 text-sky-700 ring-sky-600/20';
    case 'money':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
    case 'other':
      return 'bg-slate-100 text-slate-700 ring-slate-500/20';
  }
}

function formatRelativeTime(iso: string | null | undefined): string {
  if (!iso) {
    return 'unknown';
  }
  const parsed = new Date(iso);
  if (Number.isNaN(parsed.getTime())) {
    return iso;
  }
  const diffMs = Date.now() - parsed.getTime();
  const absSeconds = Math.floor(Math.abs(diffMs) / 1000);
  if (absSeconds < 60) {
    return 'just now';
  }
  const absMinutes = Math.floor(absSeconds / 60);
  if (absMinutes < 60) {
    return `${absMinutes}m ago`;
  }
  const absHours = Math.floor(absMinutes / 60);
  if (absHours < 24) {
    return `${absHours}h ago`;
  }
  const absDays = Math.floor(absHours / 24);
  if (absDays < 30) {
    return `${absDays}d ago`;
  }
  return parsed.toISOString().slice(0, 10);
}

interface CoreDraftOverrides {
  brandName?: string;
  sections: Partial<Record<CanonicalSectionKey, string>>;
}

interface ContextMutationVars {
  projectId: string;
  ops: PatchOp[];
}

const competitorColumnHelper = createColumnHelper<Competitor>();
const keyPageColumnHelper = createColumnHelper<KeyPage>();

export function ProjectContextPage() {
  const { projectId } = useParams<{ projectId: string }>();
  const queryClient = useQueryClient();
  const { projects, isAuthenticated } = useWorkspace();

  const currentProject = useMemo(
    () => projects.find((project) => project.id === projectId) ?? null,
    [projects, projectId],
  );

  // Core identity & 4 canonical prose draft overrides (preserved on server rejection).
  const [draftOverrides, setDraftOverrides] = useState<CoreDraftOverrides>({ sections: {} });
  const [batchError, setBatchError] = useState<string | null>(null);
  const [saveBanner, setSaveBanner] = useState<string | null>(null);

  // Custom sections state
  const [customModalOpen, setCustomModalOpen] = useState(false);
  const [editingCustomSlug, setEditingCustomSlug] = useState<string | null>(null);
  const [customSlugInput, setCustomSlugInput] = useState('');
  const [customTitleInput, setCustomTitleInput] = useState('');
  const [customContentInput, setCustomContentInput] = useState('');
  const [customFormError, setCustomFormError] = useState<string | null>(null);

  // Competitor form state
  const [compDomainInput, setCompDomainInput] = useState('');
  const [compNameInput, setCompNameInput] = useState('');
  const [compNotesInput, setCompNotesInput] = useState('');
  const [editingCompDomain, setEditingCompDomain] = useState<string | null>(null);
  const [compFormError, setCompFormError] = useState<string | null>(null);

  // Key Page form state
  const [pageUrlInput, setPageUrlInput] = useState('');
  const [pageRoleInput, setPageRoleInput] = useState<KeyPageRole>('other');
  const [pageTopicInput, setPageTopicInput] = useState('');
  const [pageNotesInput, setPageNotesInput] = useState('');
  const [editingPageUrl, setEditingPageUrl] = useState<string | null>(null);
  const [pageFormError, setPageFormError] = useState<string | null>(null);

  // Research log state
  const [researchSummaryInput, setResearchSummaryInput] = useState('');
  const [researchFormError, setResearchFormError] = useState<string | null>(null);

  // Markdown digest modal state
  const [digestOpen, setDigestOpen] = useState(false);
  const [copiedDigest, setCopiedDigest] = useState(false);

  const currentProjectIdRef = useRef<string | undefined>(projectId);
  currentProjectIdRef.current = projectId;
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) {
        clearTimeout(copyTimerRef.current);
        copyTimerRef.current = null;
      }
    };
  }, []);

  // Reset local drafts only when switching to another project route.
  useEffect(() => {
    if (copyTimerRef.current !== null) {
      clearTimeout(copyTimerRef.current);
      copyTimerRef.current = null;
    }
    setDraftOverrides({ sections: {} });
    setBatchError(null);
    setSaveBanner(null);
    setCustomModalOpen(false);
    setEditingCustomSlug(null);
    setCustomFormError(null);
    setCompDomainInput('');
    setCompNameInput('');
    setCompNotesInput('');
    setEditingCompDomain(null);
    setCompFormError(null);
    setPageUrlInput('');
    setPageRoleInput('other');
    setPageTopicInput('');
    setPageNotesInput('');
    setEditingPageUrl(null);
    setPageFormError(null);
    setResearchSummaryInput('');
    setResearchFormError(null);
    setDigestOpen(false);
    setCopiedDigest(false);
  }, [projectId]);

  const contextQuery = useQuery({
    queryKey: ['project-context', projectId],
    queryFn: () => getProjectContext(projectId!),
    enabled: isAuthenticated && Boolean(projectId),
    retry: false,
  });

  const digestQuery = useQuery({
    queryKey: ['project-context', projectId, 'markdown'],
    queryFn: () => getProjectContext(projectId!, { includeMarkdown: true }),
    enabled: isAuthenticated && Boolean(projectId) && digestOpen,
    retry: false,
  });

  const context: ProjectContext | null = contextQuery.data?.context ?? null;

  const serverSectionsByKey = useMemo(() => {
    const map = new Map<string, ProjectContext['sections'][number]>();
    if (context) {
      for (const sec of context.sections) {
        map.set(sec.key, sec);
      }
    }
    return map;
  }, [context]);

  const serverBrandName = context?.brand_name ?? '';
  const brandDraft = draftOverrides.brandName ?? serverBrandName;

  const getSectionDraft = (key: CanonicalSectionKey): string => {
    const override = draftOverrides.sections[key];
    if (override !== undefined) {
      return override;
    }
    return serverSectionsByKey.get(key)?.content ?? '';
  };

  const pendingCoreOps = useMemo<PatchOp[]>(() => {
    if (!context) {
      return [];
    }
    const ops: PatchOp[] = [];
    for (const meta of CANONICAL_SECTIONS) {
      const serverContent = serverSectionsByKey.get(meta.key)?.content ?? '';
      const draft = draftOverrides.sections[meta.key];
      if (draft !== undefined && draft !== serverContent) {
        ops.push({ op: 'set_section', section: meta.key, content: draft });
      }
    }
    if (draftOverrides.brandName !== undefined && draftOverrides.brandName !== serverBrandName) {
      ops.push({ op: 'set_brand_name', brand_name: draftOverrides.brandName });
    }
    return ops;
  }, [context, draftOverrides, serverBrandName, serverSectionsByKey]);

  const isCoreDirty = pendingCoreOps.length > 0;

  const applyUpdatedContext = useCallback(
    (targetProjectId: string, updated: ProjectContext) => {
      queryClient.setQueryData(['project-context', targetProjectId], { context: updated });
      void queryClient.invalidateQueries({
        queryKey: ['project-context', targetProjectId, 'markdown'],
      });
    },
    [queryClient],
  );

  const saveCoreMutation = useMutation({
    mutationFn: ({ projectId: targetProjectId, ops }: ContextMutationVars) =>
      patchProjectContext(targetProjectId, ops),
    onSuccess: (updated, variables) => {
      applyUpdatedContext(variables.projectId, updated);
      void queryClient.invalidateQueries({ queryKey: ['projects'] });
      if (variables.projectId === currentProjectIdRef.current) {
        setDraftOverrides({ sections: {} });
        setBatchError(null);
        setSaveBanner('Project context saved.');
      }
    },
    onError: (error, variables) => {
      if (variables.projectId === currentProjectIdRef.current) {
        setSaveBanner(null);
        setBatchError(error instanceof Error ? error.message : 'Unable to save context changes.');
      }
    },
  });

  const patchItemMutation = useMutation({
    mutationFn: ({ projectId: targetProjectId, ops }: ContextMutationVars) =>
      patchProjectContext(targetProjectId, ops),
    onSuccess: (updated, variables) => {
      applyUpdatedContext(variables.projectId, updated);
      if (variables.projectId === currentProjectIdRef.current) {
        setBatchError(null);
      }
    },
  });

  const deleteItemMutation = useMutation({
    mutationFn: ({ projectId: targetProjectId, ops }: ContextMutationVars) =>
      patchProjectContext(targetProjectId, ops),
    onSuccess: (updated, variables) => {
      applyUpdatedContext(variables.projectId, updated);
      if (variables.projectId === currentProjectIdRef.current) {
        setBatchError(null);
      }
    },
    onError: (error, variables) => {
      if (variables.projectId === currentProjectIdRef.current) {
        setBatchError(error instanceof Error ? error.message : 'Context update failed.');
      }
    },
  });

  function handleSaveCoreChanges() {
    if (!projectId || pendingCoreOps.length === 0) {
      return;
    }
    setBatchError(null);
    setSaveBanner(null);
    saveCoreMutation.mutate({ projectId, ops: pendingCoreOps });
  }

  function handleDiscardCoreChanges() {
    setDraftOverrides({ sections: {} });
    setBatchError(null);
    setSaveBanner(null);
  }

  function openAddCustomModal() {
    setEditingCustomSlug(null);
    setCustomSlugInput('');
    setCustomTitleInput('');
    setCustomContentInput('');
    setCustomFormError(null);
    setCustomModalOpen(true);
  }

  function openEditCustomModal(section: CustomSection) {
    setEditingCustomSlug(section.slug);
    setCustomSlugInput(section.slug);
    setCustomTitleInput(section.title ?? '');
    setCustomContentInput(section.content);
    setCustomFormError(null);
    setCustomModalOpen(true);
  }

  async function handleCustomSectionSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!projectId) {
      return;
    }
    const slug = customSlugInput.trim().toLowerCase();
    if (!slug || slug.length > 60 || !CUSTOM_SLUG_PATTERN.test(slug)) {
      setCustomFormError(
        'Slug must be 1-60 characters matching lowercase letters, digits, and single hyphens (for example, brand-voice).',
      );
      return;
    }
    const trimmedTitle = customTitleInput.trim();
    if (countRunes(trimmedTitle) > 120) {
      setCustomFormError('Title must be 120 characters or fewer.');
      return;
    }
    if (countRunes(customContentInput) > PROSE_MAX_RUNES) {
      setCustomFormError(`Content must not exceed ${PROSE_MAX_RUNES.toLocaleString('en-US')} characters.`);
      return;
    }
    if (!customContentInput.trim()) {
      setCustomFormError('Content is required. Use Delete to remove a custom section.');
      return;
    }

    const targetProjectId = projectId;
    setCustomFormError(null);
    try {
      await patchItemMutation.mutateAsync({
        projectId: targetProjectId,
        ops: [
          {
            op: 'set_custom_section',
            slug,
            title: trimmedTitle || undefined,
            content: customContentInput,
          },
        ],
      });
      if (targetProjectId === currentProjectIdRef.current) {
        setCustomModalOpen(false);
      }
    } catch (error) {
      if (targetProjectId === currentProjectIdRef.current) {
        setCustomFormError(
          error instanceof Error ? error.message : 'Unable to save custom section.',
        );
      }
    }
  }

  function handleDeleteCustomSection(slug: string) {
    if (!projectId) {
      return;
    }
    deleteItemMutation.mutate({ projectId, ops: [{ op: 'delete_custom_section', slug }] });
  }

  async function handleCompetitorSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!projectId) {
      return;
    }
    const domain = compDomainInput.trim();
    if (!domain) {
      setCompFormError('Competitor domain is required.');
      return;
    }
    const trimmedName = compNameInput.trim();
    const trimmedNotes = compNotesInput.trim();
    const targetProjectId = projectId;
    setCompFormError(null);
    try {
      await patchItemMutation.mutateAsync({
        projectId: targetProjectId,
        ops: [
          {
            op: 'add_competitors',
            competitors: [
              {
                domain,
                name: trimmedName || undefined,
                notes: trimmedNotes || undefined,
              },
            ],
          },
        ],
      });
      if (targetProjectId === currentProjectIdRef.current) {
        setCompDomainInput('');
        setCompNameInput('');
        setCompNotesInput('');
        setEditingCompDomain(null);
      }
    } catch (error) {
      if (targetProjectId === currentProjectIdRef.current) {
        setCompFormError(error instanceof Error ? error.message : 'Unable to save competitor.');
      }
    }
  }

  async function handleKeyPageSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!projectId) {
      return;
    }
    const rawUrl = pageUrlInput.trim();
    if (!rawUrl) {
      setPageFormError('Page URL is required.');
      return;
    }
    const trimmedTopic = pageTopicInput.trim();
    const trimmedNotes = pageNotesInput.trim();
    const targetProjectId = projectId;
    setPageFormError(null);
    try {
      await patchItemMutation.mutateAsync({
        projectId: targetProjectId,
        ops: [
          {
            op: 'add_key_pages',
            pages: [
              {
                url: rawUrl,
                role: pageRoleInput,
                topic: trimmedTopic || undefined,
                notes: trimmedNotes || undefined,
              },
            ],
          },
        ],
      });
      if (targetProjectId === currentProjectIdRef.current) {
        setPageUrlInput('');
        setPageRoleInput('other');
        setPageTopicInput('');
        setPageNotesInput('');
        setEditingPageUrl(null);
      }
    } catch (error) {
      if (targetProjectId === currentProjectIdRef.current) {
        setPageFormError(error instanceof Error ? error.message : 'Unable to save key page.');
      }
    }
  }

  async function handleResearchLogSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!projectId) {
      return;
    }
    const trimmed = researchSummaryInput.trim();
    if (!trimmed) {
      setResearchFormError('Enter a research finding summary.');
      return;
    }
    if (countRunes(trimmed) > RESEARCH_LOG_MAX_RUNES) {
      setResearchFormError(
        `Summary must not exceed ${RESEARCH_LOG_MAX_RUNES.toLocaleString('en-US')} characters.`,
      );
      return;
    }
    const targetProjectId = projectId;
    setResearchFormError(null);
    try {
      await patchItemMutation.mutateAsync({
        projectId: targetProjectId,
        ops: [{ op: 'append_research_log', summary: trimmed }],
      });
      if (targetProjectId === currentProjectIdRef.current) {
        setResearchSummaryInput('');
      }
    } catch (error) {
      if (targetProjectId === currentProjectIdRef.current) {
        setResearchFormError(
          error instanceof Error ? error.message : 'Unable to log research finding.',
        );
      }
    }
  }

  async function handleCopyDigest() {
    const text = digestQuery.data?.markdown;
    if (!text || typeof navigator === 'undefined' || !navigator.clipboard) {
      return;
    }
    try {
      await navigator.clipboard.writeText(text);
      setCopiedDigest(true);
      if (copyTimerRef.current !== null) {
        clearTimeout(copyTimerRef.current);
      }
      copyTimerRef.current = setTimeout(() => {
        copyTimerRef.current = null;
        setCopiedDigest(false);
      }, 1500);
    } catch {
      // Clipboard write may be unavailable in restricted contexts.
    }
  }

  const { isPending: isDeleteItemPending, mutate: mutateDeleteItem } = deleteItemMutation;

  const competitorColumns = useMemo(
    () => [
      competitorColumnHelper.accessor('domain', {
        header: 'Domain',
        cell: (info) => (
          <span className="font-mono text-xs font-medium text-slate-900">{info.getValue()}</span>
        ),
      }),
      competitorColumnHelper.accessor('name', {
        header: 'Name',
        cell: (info) => <span className="text-xs text-slate-700">{info.getValue() || '-'}</span>,
      }),
      competitorColumnHelper.accessor('notes', {
        header: 'Notes',
        cell: (info) => (
          <span className="block max-w-xs truncate text-xs text-slate-600">
            {info.getValue() || '-'}
          </span>
        ),
      }),
      competitorColumnHelper.accessor('updated_by', {
        header: 'Updated By',
        cell: (info) => (
          <span className="text-xs text-slate-500">
            {info.getValue()} · {formatRelativeTime(info.row.original.updated_at)}
          </span>
        ),
      }),
      competitorColumnHelper.display({
        id: 'actions',
        header: 'Actions',
        cell: (info) => {
          const item = info.row.original;
          return (
            <div className="inline-flex items-center justify-end gap-1.5">
              <button
                type="button"
                onClick={() => {
                  setEditingCompDomain(item.domain);
                  setCompDomainInput(item.domain);
                  setCompNameInput(item.name ?? '');
                  setCompNotesInput(item.notes ?? '');
                  setCompFormError(null);
                }}
                className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
              >
                <Pencil className="h-3 w-3" aria-hidden="true" />
                <span>Edit</span>
              </button>
              <button
                type="button"
                disabled={isDeleteItemPending || !projectId}
                aria-label={`Remove competitor ${item.domain}`}
                onClick={() => {
                  if (projectId) {
                    mutateDeleteItem({
                      projectId,
                      ops: [{ op: 'remove_competitors', domains: [item.domain] }],
                    });
                  }
                }}
                className="inline-flex items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2 py-1 text-xs font-medium text-red-700 hover:bg-red-100 disabled:opacity-50"
              >
                <Trash2 className="h-3 w-3" aria-hidden="true" />
                <span>Delete</span>
              </button>
            </div>
          );
        },
      }),
    ],
    [isDeleteItemPending, mutateDeleteItem, projectId],
  );

  const keyPageColumns = useMemo(
    () => [
      keyPageColumnHelper.accessor('url', {
        header: 'URL',
        cell: (info) => (
          <span className="block max-w-xs truncate font-mono text-xs text-slate-900">
            {info.getValue()}
          </span>
        ),
      }),
      keyPageColumnHelper.accessor('role', {
        header: 'Role',
        cell: (info) => {
          const role = info.getValue();
          return (
            <span
              data-testid={`key-page-role-${role}`}
              className={`inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset ${keyPageRoleBadgeClass(role)}`}
            >
              {role}
            </span>
          );
        },
      }),
      keyPageColumnHelper.accessor('topic', {
        header: 'Topic',
        cell: (info) => <span className="text-xs text-slate-700">{info.getValue() || '-'}</span>,
      }),
      keyPageColumnHelper.accessor('notes', {
        header: 'Notes',
        cell: (info) => (
          <span className="block max-w-xs truncate text-xs text-slate-600">
            {info.getValue() || '-'}
          </span>
        ),
      }),
      keyPageColumnHelper.display({
        id: 'actions',
        header: 'Actions',
        cell: (info) => {
          const item = info.row.original;
          return (
            <div className="inline-flex items-center justify-end gap-1.5">
              <button
                type="button"
                onClick={() => {
                  setEditingPageUrl(item.url);
                  setPageUrlInput(item.url);
                  setPageRoleInput(item.role);
                  setPageTopicInput(item.topic ?? '');
                  setPageNotesInput(item.notes ?? '');
                  setPageFormError(null);
                }}
                className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
              >
                <Pencil className="h-3 w-3" aria-hidden="true" />
                <span>Edit</span>
              </button>
              <button
                type="button"
                disabled={isDeleteItemPending || !projectId}
                aria-label={`Remove key page ${item.url}`}
                onClick={() => {
                  if (projectId) {
                    mutateDeleteItem({
                      projectId,
                      ops: [{ op: 'remove_key_pages', urls: [item.url] }],
                    });
                  }
                }}
                className="inline-flex items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2 py-1 text-xs font-medium text-red-700 hover:bg-red-100 disabled:opacity-50"
              >
                <Trash2 className="h-3 w-3" aria-hidden="true" />
                <span>Delete</span>
              </button>
            </div>
          );
        },
      }),
    ],
    [isDeleteItemPending, mutateDeleteItem, projectId],
  );

  const competitorsData = context?.competitors ?? [];
  const keyPagesData = context?.key_pages ?? [];
  const customSections = context?.custom_sections ?? [];
  const researchLog = context?.research_log ?? [];
  const missingSections = context?.missing_sections ?? [];

  const competitorsTable = useReactTable({
    data: competitorsData,
    columns: competitorColumns,
    getCoreRowModel: getCoreRowModel(),
  });

  const keyPagesTable = useReactTable({
    data: keyPagesData,
    columns: keyPageColumns,
    getCoreRowModel: getCoreRowModel(),
  });

  const customContentRunes = countRunes(customContentInput);
  const researchSummaryRunes = countRunes(researchSummaryInput);

  return (
    <div
      data-testid="project-context-route"
      className="mx-auto max-w-5xl space-y-6 px-6 py-8"
    >
      <header className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2.5">
            <h1 className="text-xl font-semibold text-slate-900">Project Context</h1>
            {context && (
              <span
                data-testid="missing-sections-badge"
                className={[
                  'inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset',
                  missingSections.length > 0
                    ? 'bg-amber-50 text-amber-800 ring-amber-600/20'
                    : 'bg-emerald-50 text-emerald-700 ring-emerald-600/20',
                ].join(' ')}
              >
                {missingSections.length > 0
                  ? `${missingSections.length} missing section${missingSections.length === 1 ? '' : 's'}`
                  : 'All canonical sections filled'}
              </span>
            )}
          </div>
          <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-slate-500">
            {currentProject ? (
              <>
                <span className="font-medium text-slate-700">{currentProject.name}</span>
                <span className="inline-flex items-center gap-1 font-mono">
                  <Globe className="h-3.5 w-3.5 text-slate-400" aria-hidden="true" />
                  {currentProject.domain ?? 'No domain configured'}
                </span>
                <span>
                  {currentProject.default_country} / {currentProject.default_language} (
                  {currentProject.location_code})
                </span>
              </>
            ) : (
              <span>Shared qualitative memory for local workflows and agents</span>
            )}
            {projectId && <span className="font-mono text-slate-400">{projectId}</span>}
          </div>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            disabled={!projectId}
            onClick={() => setDigestOpen(true)}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
          >
            <Eye className="h-4 w-4" aria-hidden="true" />
            <span>Preview Markdown Digest</span>
          </button>
        </div>
      </header>

      {isCoreDirty && (
        <div
          data-testid="context-save-bar"
          className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-900 bg-slate-900 px-5 py-3 text-sm text-white shadow-sm"
        >
          <span>
            You have {pendingCoreOps.length} unsaved change
            {pendingCoreOps.length === 1 ? '' : 's'} in Brand Name or canonical sections.
          </span>
          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={saveCoreMutation.isPending}
              onClick={handleDiscardCoreChanges}
              className="rounded-lg border border-slate-600 px-3 py-1.5 text-xs font-medium text-slate-200 hover:bg-slate-800 disabled:opacity-50"
            >
              Discard
            </button>
            <button
              type="button"
              disabled={saveCoreMutation.isPending}
              onClick={handleSaveCoreChanges}
              className="inline-flex items-center gap-1.5 rounded-lg bg-white px-3.5 py-1.5 text-xs font-semibold text-slate-900 hover:bg-slate-100 disabled:opacity-50"
            >
              <Save className="h-3.5 w-3.5" aria-hidden="true" />
              <span>{saveCoreMutation.isPending ? 'Saving...' : 'Save Changes'}</span>
            </button>
          </div>
        </div>
      )}

      {batchError && (
        <div
          role="alert"
          data-testid="context-error-banner"
          className="flex items-start gap-2.5 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          <div className="flex-1">{batchError}</div>
          <button
            type="button"
            aria-label="Dismiss error"
            onClick={() => setBatchError(null)}
            className="text-red-500 hover:text-red-700"
          >
            <X className="h-4 w-4" aria-hidden="true" />
          </button>
        </div>
      )}

      {saveBanner && !batchError && (
        <div
          role="status"
          className="flex items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-4 py-2.5 text-sm text-emerald-800"
        >
          <Check className="h-4 w-4 shrink-0" aria-hidden="true" />
          <span>{saveBanner}</span>
        </div>
      )}

      {contextQuery.isLoading && !context && (
        <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
          Loading project context...
        </div>
      )}

      {contextQuery.isError && !context && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-xl border border-red-200 bg-red-50 p-5 text-sm text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          <span>
            {contextQuery.error instanceof Error
              ? contextQuery.error.message
              : 'Unable to load project context.'}
          </span>
        </div>
      )}

      {context && (
        <>
          {/* Core Identity & 4 Canonical Prose Cards */}
          <section className="space-y-4">
            <div className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <label
                  htmlFor="context-brand-name"
                  className="text-sm font-semibold text-slate-900"
                >
                  Brand Name
                </label>
                <span className="font-mono text-xs text-slate-500">
                  {countRunes(brandDraft)} / 120
                </span>
              </div>
              <input
                id="context-brand-name"
                type="text"
                maxLength={120}
                value={brandDraft}
                onChange={(event) => {
                  const next = event.target.value;
                  setSaveBanner(null);
                  setDraftOverrides((prev) => ({ ...prev, brandName: next }));
                }}
                placeholder="Canonical brand name used across prompts and reports (empty falls back to project name)"
                className="mt-2 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div className="grid gap-4 md:grid-cols-2">
              {CANONICAL_SECTIONS.map((meta) => {
                const serverSec = serverSectionsByKey.get(meta.key);
                const draftValue = getSectionDraft(meta.key);
                const runeCount = countRunes(draftValue);
                const overLimit = runeCount > PROSE_MAX_RUNES;
                const isMissing = !serverSec;
                const willDeleteOnSave = Boolean(serverSec) && draftValue.trim() === '';

                return (
                  <article
                    key={meta.key}
                    data-testid={`canonical-section-${meta.key}`}
                    className="flex flex-col rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex items-center gap-2">
                        <label
                          htmlFor={`section-${meta.key}`}
                          className="text-sm font-semibold text-slate-900"
                        >
                          {meta.label}
                        </label>
                        {isMissing && (
                          <span className="inline-flex items-center rounded-full bg-amber-50 px-2 py-0.5 text-[11px] font-medium text-amber-800 ring-1 ring-amber-600/20 ring-inset">
                            Missing
                          </span>
                        )}
                      </div>
                      <span
                        data-testid={`rune-counter-${meta.key}`}
                        className={[
                          'font-mono text-xs',
                          overLimit ? 'font-semibold text-red-600' : 'text-slate-500',
                        ].join(' ')}
                      >
                        {runeCount.toLocaleString('en-US')} / 4,000
                      </span>
                    </div>

                    <textarea
                      id={`section-${meta.key}`}
                      rows={5}
                      value={draftValue}
                      onChange={(event) => {
                        const next = event.target.value;
                        setSaveBanner(null);
                        setDraftOverrides((prev) => ({
                          ...prev,
                          sections: { ...prev.sections, [meta.key]: next },
                        }));
                      }}
                      placeholder={meta.placeholder}
                      className={[
                        'mt-2.5 block w-full flex-1 rounded-lg border px-3 py-2 text-sm text-slate-900 shadow-xs focus:outline-none',
                        overLimit
                          ? 'border-red-400 focus:border-red-600'
                          : 'border-slate-300 focus:border-slate-900',
                      ].join(' ')}
                    />

                    <div className="mt-2.5 flex items-center justify-between gap-2 text-xs text-slate-500">
                      <span>
                        {willDeleteOnSave
                          ? 'Cleared - save changes to delete this section'
                          : serverSec
                            ? `Last updated by ${serverSec.updated_by} · ${formatRelativeTime(serverSec.updated_at)}`
                            : 'Not yet recorded'}
                      </span>
                      <button
                        type="button"
                        disabled={draftValue === ''}
                        onClick={() => {
                          setSaveBanner(null);
                          setDraftOverrides((prev) => ({
                            ...prev,
                            sections: { ...prev.sections, [meta.key]: '' },
                          }));
                        }}
                        className="rounded-md border border-slate-200 px-2 py-0.5 text-xs font-medium text-slate-600 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-40"
                      >
                        Clear
                      </button>
                    </div>
                  </article>
                );
              })}
            </div>
          </section>

          {/* Custom Sections Panel */}
          <section className="rounded-xl border border-slate-200 bg-white shadow-xs">
            <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-200 px-6 py-4">
              <div className="flex items-center gap-2.5">
                <FileText className="h-4 w-4 text-slate-500" aria-hidden="true" />
                <h2 className="text-sm font-semibold text-slate-900">Custom Sections</h2>
                <span
                  data-testid="custom-sections-cap"
                  className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-600"
                >
                  {customSections.length} / {MAX_CUSTOM_SECTIONS}
                </span>
              </div>
              <button
                type="button"
                disabled={customSections.length >= MAX_CUSTOM_SECTIONS}
                onClick={openAddCustomModal}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
              >
                <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                <span>Add Custom Section</span>
              </button>
            </div>

            {customSections.length === 0 ? (
              <div className="px-6 py-6 text-center text-xs text-slate-500">
                No custom sections yet. Add specialized context such as compliance rules, seasonal
                campaigns, or regional terminology.
              </div>
            ) : (
              <div className="divide-y divide-slate-200">
                {customSections.map((sec) => (
                  <div key={sec.slug} className="flex flex-wrap items-start justify-between gap-4 px-6 py-4">
                    <div className="min-w-0 flex-1 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-sm font-medium text-slate-900">
                          {sec.title || sec.slug}
                        </span>
                        <span className="rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[11px] text-slate-600">
                          {sec.slug}
                        </span>
                        <span className="font-mono text-[11px] text-slate-400">
                          {countRunes(sec.content).toLocaleString('en-US')} / 4,000
                        </span>
                      </div>
                      <p className="whitespace-pre-wrap text-xs text-slate-600">{sec.content}</p>
                      <p className="text-[11px] text-slate-400">
                        Last updated by {sec.updated_by} · {formatRelativeTime(sec.updated_at)}
                      </p>
                    </div>
                    <div className="flex shrink-0 items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => openEditCustomModal(sec)}
                        className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                      >
                        <Pencil className="h-3 w-3" aria-hidden="true" />
                        <span>Edit</span>
                      </button>
                      <button
                        type="button"
                        disabled={deleteItemMutation.isPending}
                        onClick={() => handleDeleteCustomSection(sec.slug)}
                        className="inline-flex items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2.5 py-1 text-xs font-medium text-red-700 hover:bg-red-100 disabled:opacity-50"
                      >
                        <Trash2 className="h-3 w-3" aria-hidden="true" />
                        <span>Delete</span>
                      </button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </section>

          {/* Competitors Table */}
          <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-6 py-4">
              <div className="flex items-center gap-2.5">
                <BookOpen className="h-4 w-4 text-slate-500" aria-hidden="true" />
                <h2 className="text-sm font-semibold text-slate-900">Competitors</h2>
                <span
                  data-testid="competitors-cap"
                  className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-600"
                >
                  {competitorsData.length} / {MAX_COMPETITORS}
                </span>
              </div>
            </div>

            <form
              onSubmit={(event) => void handleCompetitorSubmit(event)}
              className="border-b border-slate-200 bg-slate-50 px-6 py-3.5"
            >
              <div className="grid gap-2 sm:grid-cols-[1.2fr_1fr_1.4fr_auto]">
                <input
                  aria-label="Competitor domain"
                  type="text"
                  value={compDomainInput}
                  disabled={editingCompDomain !== null}
                  onChange={(event) => setCompDomainInput(event.target.value)}
                  placeholder="competitor.com"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
                />
                <input
                  aria-label="Competitor name"
                  type="text"
                  maxLength={120}
                  value={compNameInput}
                  onChange={(event) => setCompNameInput(event.target.value)}
                  placeholder="Display name (optional)"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                <input
                  aria-label="Competitor notes"
                  type="text"
                  maxLength={500}
                  value={compNotesInput}
                  onChange={(event) => setCompNotesInput(event.target.value)}
                  placeholder="Notes (optional)"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                <div className="flex items-center gap-1.5">
                  <button
                    type="submit"
                    disabled={
                      patchItemMutation.isPending ||
                      (editingCompDomain === null && competitorsData.length >= MAX_COMPETITORS)
                    }
                    className="inline-flex items-center gap-1 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                  >
                    <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                    <span>{editingCompDomain ? 'Update' : 'Add Competitor'}</span>
                  </button>
                  {editingCompDomain && (
                    <button
                      type="button"
                      onClick={() => {
                        setEditingCompDomain(null);
                        setCompDomainInput('');
                        setCompNameInput('');
                        setCompNotesInput('');
                        setCompFormError(null);
                      }}
                      className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-600 hover:bg-slate-50"
                    >
                      Cancel
                    </button>
                  )}
                </div>
              </div>
              {compFormError && (
                <p role="alert" className="mt-2 text-xs text-red-600">
                  {compFormError}
                </p>
              )}
            </form>

            <div className="overflow-x-auto">
              <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
                <thead className="bg-slate-50">
                  {competitorsTable.getHeaderGroups().map((headerGroup) => (
                    <tr key={headerGroup.id}>
                      {headerGroup.headers.map((header) => (
                        <th
                          key={header.id}
                          scope="col"
                          className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase last:text-right"
                        >
                          {header.isPlaceholder
                            ? null
                            : flexRender(header.column.columnDef.header, header.getContext())}
                        </th>
                      ))}
                    </tr>
                  ))}
                </thead>
                <tbody className="divide-y divide-slate-200 bg-white">
                  {competitorsTable.getRowModel().rows.length === 0 ? (
                    <tr>
                      <td colSpan={5} className="px-6 py-6 text-center text-xs text-slate-500">
                        No competitors recorded yet.
                      </td>
                    </tr>
                  ) : (
                    competitorsTable.getRowModel().rows.map((row) => (
                      <tr key={row.id}>
                        {row.getVisibleCells().map((cell) => (
                          <td
                            key={cell.id}
                            className="px-6 py-3 whitespace-nowrap last:text-right"
                          >
                            {flexRender(cell.column.columnDef.cell, cell.getContext())}
                          </td>
                        ))}
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </section>

          {/* Key Pages Table */}
          <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-6 py-4">
              <div className="flex items-center gap-2.5">
                <Globe className="h-4 w-4 text-slate-500" aria-hidden="true" />
                <h2 className="text-sm font-semibold text-slate-900">Key Pages</h2>
                <span
                  data-testid="key-pages-cap"
                  className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-600"
                >
                  {keyPagesData.length} / {MAX_KEY_PAGES}
                </span>
              </div>
            </div>

            <form
              onSubmit={(event) => void handleKeyPageSubmit(event)}
              className="border-b border-slate-200 bg-slate-50 px-6 py-3.5"
            >
              <div className="grid gap-2 sm:grid-cols-[1.5fr_0.7fr_1fr_1.2fr_auto]">
                <input
                  aria-label="Key page URL"
                  type="text"
                  value={pageUrlInput}
                  disabled={editingPageUrl !== null}
                  onChange={(event) => setPageUrlInput(event.target.value)}
                  placeholder="https://example.com/pricing"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
                />
                <select
                  aria-label="Key page role"
                  value={pageRoleInput}
                  onChange={(event) => setPageRoleInput(event.target.value as KeyPageRole)}
                  className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                >
                  {KEY_PAGE_ROLES.map((role) => (
                    <option key={role} value={role}>
                      {role}
                    </option>
                  ))}
                </select>
                <input
                  aria-label="Key page topic"
                  type="text"
                  maxLength={200}
                  value={pageTopicInput}
                  onChange={(event) => setPageTopicInput(event.target.value)}
                  placeholder="Topic (optional)"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                <input
                  aria-label="Key page notes"
                  type="text"
                  maxLength={500}
                  value={pageNotesInput}
                  onChange={(event) => setPageNotesInput(event.target.value)}
                  placeholder="Notes (optional)"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                <div className="flex items-center gap-1.5">
                  <button
                    type="submit"
                    disabled={
                      patchItemMutation.isPending ||
                      (editingPageUrl === null && keyPagesData.length >= MAX_KEY_PAGES)
                    }
                    className="inline-flex items-center gap-1 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                  >
                    <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                    <span>{editingPageUrl ? 'Update' : 'Add Page'}</span>
                  </button>
                  {editingPageUrl && (
                    <button
                      type="button"
                      onClick={() => {
                        setEditingPageUrl(null);
                        setPageUrlInput('');
                        setPageRoleInput('other');
                        setPageTopicInput('');
                        setPageNotesInput('');
                        setPageFormError(null);
                      }}
                      className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs text-slate-600 hover:bg-slate-50"
                    >
                      Cancel
                    </button>
                  )}
                </div>
              </div>
              {pageFormError && (
                <p role="alert" className="mt-2 text-xs text-red-600">
                  {pageFormError}
                </p>
              )}
            </form>

            <div className="overflow-x-auto">
              <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
                <thead className="bg-slate-50">
                  {keyPagesTable.getHeaderGroups().map((headerGroup) => (
                    <tr key={headerGroup.id}>
                      {headerGroup.headers.map((header) => (
                        <th
                          key={header.id}
                          scope="col"
                          className="px-6 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase last:text-right"
                        >
                          {header.isPlaceholder
                            ? null
                            : flexRender(header.column.columnDef.header, header.getContext())}
                        </th>
                      ))}
                    </tr>
                  ))}
                </thead>
                <tbody className="divide-y divide-slate-200 bg-white">
                  {keyPagesTable.getRowModel().rows.length === 0 ? (
                    <tr>
                      <td colSpan={5} className="px-6 py-6 text-center text-xs text-slate-500">
                        No key pages curated yet.
                      </td>
                    </tr>
                  ) : (
                    keyPagesTable.getRowModel().rows.map((row) => (
                      <tr key={row.id}>
                        {row.getVisibleCells().map((cell) => (
                          <td
                            key={cell.id}
                            className="px-6 py-3 whitespace-nowrap last:text-right"
                          >
                            {flexRender(cell.column.columnDef.cell, cell.getContext())}
                          </td>
                        ))}
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </section>

          {/* 90-Day Research Log Panel */}
          <section className="rounded-xl border border-slate-200 bg-white shadow-xs">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-6 py-4">
              <div className="flex items-center gap-2.5">
                <History className="h-4 w-4 text-slate-500" aria-hidden="true" />
                <h2 className="text-sm font-semibold text-slate-900">90-Day Research Log</h2>
              </div>
              <span className="text-xs text-slate-500">
                Showing up to 20 newest entries · entries older than 90 UTC days are pruned
                automatically
              </span>
            </div>

            <form
              onSubmit={(event) => void handleResearchLogSubmit(event)}
              className="border-b border-slate-200 bg-slate-50 px-6 py-4"
            >
              <div className="flex items-center justify-between">
                <label
                  htmlFor="research-log-summary"
                  className="text-xs font-medium text-slate-700"
                >
                  Log Research Finding
                </label>
                <span
                  className={`font-mono text-xs ${researchSummaryRunes > RESEARCH_LOG_MAX_RUNES ? 'font-semibold text-red-600' : 'text-slate-500'}`}
                >
                  {researchSummaryRunes.toLocaleString('en-US')} / 1,000
                </span>
              </div>
              <div className="mt-2 flex flex-col gap-2 sm:flex-row">
                <input
                  id="research-log-summary"
                  type="text"
                  value={researchSummaryInput}
                  onChange={(event) => setResearchSummaryInput(event.target.value)}
                  placeholder="Record completed keyword audits, SERP observations, or decisions..."
                  className="flex-1 rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                />
                <button
                  type="submit"
                  disabled={patchItemMutation.isPending}
                  className="inline-flex shrink-0 items-center justify-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Log Research Finding</span>
                </button>
              </div>
              {researchFormError && (
                <p role="alert" className="mt-2 text-xs text-red-600">
                  {researchFormError}
                </p>
              )}
            </form>

            {researchLog.length === 0 ? (
              <div className="px-6 py-6 text-center text-xs text-slate-500">
                No research findings logged in the last 90 days.
              </div>
            ) : (
              <ul className="divide-y divide-slate-200">
                {researchLog.map((entry) => (
                  <li
                    key={entry.id}
                    className="flex items-start justify-between gap-4 px-6 py-3.5"
                  >
                    <div className="min-w-0 space-y-0.5">
                      <div className="flex flex-wrap items-center gap-2 text-xs text-slate-500">
                        <span className="font-mono font-medium text-slate-700">
                          {entry.entry_date}
                        </span>
                        <span>by {entry.created_by}</span>
                      </div>
                      <p className="text-sm text-slate-800">{entry.summary}</p>
                    </div>
                    <button
                      type="button"
                      disabled={isDeleteItemPending || !projectId}
                      aria-label={`Delete research log ${entry.id}`}
                      onClick={() => {
                        if (projectId) {
                          mutateDeleteItem({
                            projectId,
                            ops: [{ op: 'remove_research_log', ids: [entry.id] }],
                          });
                        }
                      }}
                      className="inline-flex shrink-0 items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2 py-1 text-xs font-medium text-red-700 hover:bg-red-100 disabled:opacity-50"
                    >
                      <Trash2 className="h-3 w-3" aria-hidden="true" />
                      <span>Delete</span>
                    </button>
                  </li>
                ))}
              </ul>
            )}

            {researchLog.length >= 20 && (
              <div className="border-t border-slate-200 bg-slate-50 px-6 py-2.5 text-xs text-slate-500">
                Showing the latest 20 entries. Older entries within the 90-day window remain stored
                until automatically pruned.
              </div>
            )}
          </section>
        </>
      )}

      {/* Add / Edit Custom Section Radix Dialog */}
      <Dialog.Root
        open={customModalOpen}
        onOpenChange={(open) => {
          setCustomModalOpen(open);
          if (!open) {
            setCustomFormError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 w-full max-w-lg -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              {editingCustomSlug ? 'Edit Custom Section' : 'Add Custom Section'}
            </Dialog.Title>
            <Dialog.Description className="mt-1 text-xs text-slate-500">
              Custom sections are keyed by slug (lowercase letters, numbers, and hyphens, up to 60
              characters) and capped at 4,000 characters each.
            </Dialog.Description>

            <form
              onSubmit={(event) => void handleCustomSectionSubmit(event)}
              className="mt-4 space-y-4"
            >
              <div>
                <label
                  htmlFor="custom-section-slug"
                  className="block text-sm font-medium text-slate-700"
                >
                  Slug
                </label>
                <input
                  id="custom-section-slug"
                  type="text"
                  required
                  maxLength={60}
                  disabled={editingCustomSlug !== null}
                  value={customSlugInput}
                  onChange={(event) => setCustomSlugInput(event.target.value)}
                  placeholder="brand-voice"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
                />
              </div>

              <div>
                <label
                  htmlFor="custom-section-title"
                  className="block text-sm font-medium text-slate-700"
                >
                  Title
                </label>
                <input
                  id="custom-section-title"
                  type="text"
                  maxLength={120}
                  value={customTitleInput}
                  onChange={(event) => setCustomTitleInput(event.target.value)}
                  placeholder="Brand Voice Guidelines"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div>
                <div className="flex items-center justify-between">
                  <label
                    htmlFor="custom-section-content"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Content
                  </label>
                  <span
                    className={`font-mono text-xs ${customContentRunes > PROSE_MAX_RUNES ? 'font-semibold text-red-600' : 'text-slate-500'}`}
                  >
                    {customContentRunes.toLocaleString('en-US')} / 4,000
                  </span>
                </div>
                <textarea
                  id="custom-section-content"
                  rows={5}
                  value={customContentInput}
                  onChange={(event) => setCustomContentInput(event.target.value)}
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              {customFormError && (
                <div
                  role="alert"
                  className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
                >
                  {customFormError}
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
                  disabled={patchItemMutation.isPending}
                  className="rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  {editingCustomSlug ? 'Save Section' : 'Create Section'}
                </button>
              </div>
            </form>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Preview Markdown Digest Radix Dialog */}
      <Dialog.Root
        open={digestOpen}
        onOpenChange={(open) => {
          setDigestOpen(open);
          if (!open) {
            setCopiedDigest(false);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 flex max-h-[85vh] w-full max-w-3xl -translate-x-1/2 -translate-y-1/2 flex-col rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <div className="flex items-start justify-between gap-4">
              <div>
                <Dialog.Title className="text-base font-semibold text-slate-900">
                  Project Context Markdown Digest
                </Dialog.Title>
                <Dialog.Description className="mt-1 text-xs text-slate-500">
                  Canonical Markdown projection rendered by the backend for SAM, MCP, and CLI
                  consumers.
                </Dialog.Description>
              </div>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  disabled={!digestQuery.data?.markdown}
                  onClick={() => void handleCopyDigest()}
                  className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
                >
                  {copiedDigest ? (
                    <Check className="h-3.5 w-3.5 text-emerald-600" aria-hidden="true" />
                  ) : (
                    <Copy className="h-3.5 w-3.5" aria-hidden="true" />
                  )}
                  <span>{copiedDigest ? 'Copied' : 'Copy'}</span>
                </button>
                <Dialog.Close asChild>
                  <button
                    type="button"
                    aria-label="Close"
                    className="rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Close
                  </button>
                </Dialog.Close>
              </div>
            </div>

            <div className="mt-4 flex-1 overflow-y-auto rounded-lg border border-slate-200 bg-slate-50 p-4">
              {digestQuery.isLoading ? (
                <p className="text-xs text-slate-500">Loading Markdown digest...</p>
              ) : digestQuery.isError ? (
                <p role="alert" className="text-xs text-red-600">
                  {digestQuery.error instanceof Error
                    ? digestQuery.error.message
                    : 'Unable to load Markdown digest.'}
                </p>
              ) : (
                <pre
                  data-testid="markdown-digest-content"
                  className="whitespace-pre-wrap font-mono text-xs text-slate-800"
                >
                  {digestQuery.data?.markdown ?? ''}
                </pre>
              )}
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
}
