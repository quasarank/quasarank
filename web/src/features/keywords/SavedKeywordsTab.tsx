import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  Check,
  Download,
  Layers,
  Loader2,
  RefreshCw,
  Tag,
  Trash2,
  Upload,
  X,
} from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type ChangeEvent, type FormEvent } from 'react';
import {
  ApiError,
  TAG_COLOR_PALETTE,
  deleteSavedKeywordTag,
  exportSavedKeywordsCsv,
  importSavedKeywords,
  isEstimateOnlyResponse,
  listSavedKeywords,
  manageSavedKeywordTags,
  refreshSavedKeywordMetrics,
  removeSavedKeywords,
  updateSavedKeywordTag,
  type CostEstimateReport,
  type SavedKeywordRow,
  type SavedKeywordsFilter,
  type SavedKeywordsSortColumn,
  type TagColor,
} from '../../lib/api';
import {
  EM_DASH,
  TAG_COLOR_BADGE_CLASSES,
  TAG_COLOR_SWATCH_CLASSES,
  TrendSparkline,
  buildSavedKeywordsCsv,
  formatCompetition,
  formatCpc,
  formatUsd,
  formatVolume,
  intentBadgeClass,
  kdBadgeClass,
  parseCsvTermList,
  parseOptionalFloat,
  parseOptionalInt,
  resolveTagColor,
  triggerCsvDownload,
} from './keywordsUtils';
import type { SerpDrawerTarget } from './SerpDrawer';

const PAGE_SIZES: readonly (50 | 100 | 250)[] = [50, 100, 250];
const SORT_OPTIONS: ReadonlyArray<{ value: SavedKeywordsSortColumn; label: string }> = [
  { value: 'created_at', label: 'Created' },
  { value: 'keyword', label: 'Keyword' },
  { value: 'search_volume', label: 'Volume' },
  { value: 'cpc', label: 'CPC' },
  { value: 'competition', label: 'Competition' },
  { value: 'keyword_difficulty', label: 'KD' },
  { value: 'fetched_at', label: 'Fetched At' },
];

export interface SavedKeywordsTabProps {
  projectId: string;
  isAuthenticated: boolean;
  onInspectSerp: (target: SerpDrawerTarget) => void;
}

export function SavedKeywordsTab({
  projectId,
  isAuthenticated,
  onInspectSerp,
}: SavedKeywordsTabProps) {
  const queryClient = useQueryClient();

  // Filter & pagination state (all zero-cost local DB queries)
  const [searchInput, setSearchInput] = useState('');
  const [includeInput, setIncludeInput] = useState('');
  const [excludeInput, setExcludeInput] = useState('');
  const [minVolInput, setMinVolInput] = useState('');
  const [maxVolInput, setMaxVolInput] = useState('');
  const [minCpcInput, setMinCpcInput] = useState('');
  const [maxCpcInput, setMaxCpcInput] = useState('');
  const [minKdInput, setMinKdInput] = useState('');
  const [maxKdInput, setMaxKdInput] = useState('');
  const [selectedTagIds, setSelectedTagIds] = useState<Set<string>>(() => new Set());
  const [sort, setSort] = useState<SavedKeywordsSortColumn>('created_at');
  const [order, setOrder] = useState<'asc' | 'desc'>('desc');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState<50 | 100 | 250>(50);

  // Row selection & banners
  const [selectedRowIds, setSelectedRowIds] = useState<Set<string>>(() => new Set());
  const [bannerMessage, setBannerMessage] = useState<string | null>(null);
  const [bannerError, setBannerError] = useState<string | null>(null);

  // Tag Manager dialog state
  const [tagManagerOpen, setTagManagerOpen] = useState(false);
  const [tagRenameDrafts, setTagRenameDrafts] = useState<Record<string, string>>({});
  const [tagManagerError, setTagManagerError] = useState<string | null>(null);

  // Bulk Manage Tags dialog state
  const [bulkTagsOpen, setBulkTagsOpen] = useState(false);
  const [bulkAddTagsInput, setBulkAddTagsInput] = useState('');
  const [bulkRemoveTagIds, setBulkRemoveTagIds] = useState<Set<string>>(() => new Set());
  const [bulkTagsError, setBulkTagsError] = useState<string | null>(null);

  // Import CSV dialog state
  const [importOpen, setImportOpen] = useState(false);
  const [importFile, setImportFile] = useState<File | null>(null);
  const [importText, setImportText] = useState('');
  const [importDefaultTag, setImportDefaultTag] = useState('');
  const [importFetchMetrics, setImportFetchMetrics] = useState(false);
  const [importEstimate, setImportEstimate] = useState<CostEstimateReport | null>(null);
  const [importError, setImportError] = useState<string | null>(null);
  const importFileInputRef = useRef<HTMLInputElement | null>(null);

  // Refresh All Metrics cost confirmation dialog state
  const [refreshOpen, setRefreshOpen] = useState(false);
  const [refreshEstimateLoading, setRefreshEstimateLoading] = useState(false);
  const [refreshEstimate, setRefreshEstimate] = useState<CostEstimateReport | null>(null);
  const [refreshError, setRefreshError] = useState<string | null>(null);
  const refreshEstimateSeqRef = useRef(0);

  useEffect(() => {
    refreshEstimateSeqRef.current += 1;
    setSelectedRowIds(new Set());
    setSelectedTagIds(new Set());
    setPage(1);
    setBannerMessage(null);
    setBannerError(null);
    setRefreshOpen(false);
    setRefreshEstimateLoading(false);
    setRefreshEstimate(null);
    setRefreshError(null);
  }, [projectId]);

  const filter = useMemo<SavedKeywordsFilter>(() => {
    const includeTerms = parseCsvTermList(includeInput);
    const excludeTerms = parseCsvTermList(excludeInput);
    const tagIds = Array.from(selectedTagIds);
    return {
      search: searchInput.trim() || undefined,
      include_terms: includeTerms.length > 0 ? includeTerms : undefined,
      exclude_terms: excludeTerms.length > 0 ? excludeTerms : undefined,
      min_volume: parseOptionalInt(minVolInput),
      max_volume: parseOptionalInt(maxVolInput),
      min_cpc: parseOptionalFloat(minCpcInput),
      max_cpc: parseOptionalFloat(maxCpcInput),
      min_difficulty: parseOptionalInt(minKdInput),
      max_difficulty: parseOptionalInt(maxKdInput),
      tag_ids: tagIds.length > 0 ? tagIds : undefined,
      page,
      page_size: pageSize,
      sort,
      order,
    };
  }, [
    searchInput,
    includeInput,
    excludeInput,
    minVolInput,
    maxVolInput,
    minCpcInput,
    maxCpcInput,
    minKdInput,
    maxKdInput,
    selectedTagIds,
    page,
    pageSize,
    sort,
    order,
  ]);

  useEffect(() => {
    setSelectedRowIds(new Set());
  }, [filter]);

  const savedQuery = useQuery({
    queryKey: ['saved-keywords', projectId, filter],
    queryFn: () => listSavedKeywords(projectId, filter),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const rows = useMemo(() => savedQuery.data?.rows ?? [], [savedQuery.data?.rows]);
  const projectTags = useMemo(() => savedQuery.data?.tags ?? [], [savedQuery.data?.tags]);
  const totalCount = savedQuery.data?.total_count ?? 0;
  const totalPages = Math.max(1, Math.ceil(totalCount / pageSize));

  useEffect(() => {
    if (savedQuery.isSuccess && page > totalPages) {
      setPage(totalPages);
    }
  }, [savedQuery.isSuccess, page, totalPages]);

  // Tag Manager mutations
  const updateTagMutation = useMutation({
    mutationFn: ({ tagId, patch }: { tagId: string; patch: { name?: string; color?: TagColor | null } }) =>
      updateSavedKeywordTag(projectId, tagId, patch),
    onSuccess: () => {
      setTagManagerError(null);
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setTagManagerError(err instanceof Error ? err.message : 'Unable to update tag.');
    },
  });

  const deleteTagMutation = useMutation({
    mutationFn: (tagId: string) => deleteSavedKeywordTag(projectId, tagId),
    onSuccess: (_data, deletedTagId) => {
      setTagManagerError(null);
      setSelectedTagIds((prev) => {
        if (!prev.has(deletedTagId)) {
          return prev;
        }
        const next = new Set(prev);
        next.delete(deletedTagId);
        return next;
      });
      setBulkRemoveTagIds((prev) => {
        if (!prev.has(deletedTagId)) {
          return prev;
        }
        const next = new Set(prev);
        next.delete(deletedTagId);
        return next;
      });
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      if (err instanceof ApiError && (err.code === 'TAG_IN_USE' || err.status === 409)) {
        setTagManagerError(
          `Cannot delete tag in use (${err.code}): ${err.message}. Remove this tag from assigned keywords first.`,
        );
      } else if (err instanceof Error) {
        setTagManagerError(err.message);
      } else {
        setTagManagerError('Unable to delete tag.');
      }
    },
  });

  // Bulk mutations
  const deleteRowsMutation = useMutation({
    mutationFn: (ids: string[]) => removeSavedKeywords(projectId, ids),
    onSuccess: (res) => {
      setSelectedRowIds(new Set());
      setBannerError(null);
      setBannerMessage(`Removed ${res.deleted_count} saved keyword(s).`);
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setBannerError(err instanceof Error ? err.message : 'Unable to remove selected keywords.');
    },
  });

  const bulkManageTagsMutation = useMutation({
    mutationFn: () =>
      manageSavedKeywordTags(projectId, {
        saved_keyword_ids: Array.from(selectedRowIds),
        add_tags: parseCsvTermList(bulkAddTagsInput),
        remove_tag_ids: Array.from(bulkRemoveTagIds),
      }),
    onSuccess: (res) => {
      setBulkTagsError(null);
      setBulkTagsOpen(false);
      setBulkAddTagsInput('');
      setBulkRemoveTagIds(new Set());
      setBannerMessage(`Updated tags on ${res.tagged_count} keyword(s).`);
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setBulkTagsError(err instanceof Error ? err.message : 'Unable to update tags.');
    },
  });

  // Import CSV mutation
  const importEstimateMutation = useMutation({
    mutationFn: async () => {
      if (importFile) {
        return importSavedKeywords(projectId, {
          file: importFile,
          default_tag: importDefaultTag.trim() || undefined,
          fetch_metrics: true,
          estimate_only: true,
        });
      }
      return importSavedKeywords(projectId, {
        csv_text: importText,
        default_tag: importDefaultTag.trim() || undefined,
        fetch_metrics: true,
        estimate_only: true,
      });
    },
    onSuccess: (res) => {
      setImportError(null);
      if (isEstimateOnlyResponse(res)) {
        setImportEstimate(res.estimate);
      }
    },
    onError: (err) => {
      setImportEstimate(null);
      setImportError(err instanceof Error ? err.message : 'Unable to estimate import cost.');
    },
  });

  const importMutation = useMutation({
    mutationFn: async () => {
      if (importFile) {
        return importSavedKeywords(projectId, {
          file: importFile,
          default_tag: importDefaultTag.trim() || undefined,
          fetch_metrics: importFetchMetrics,
        });
      }
      if (!importText.trim()) {
        throw new Error('Select a CSV file or paste keywords to import.');
      }
      return importSavedKeywords(projectId, {
        csv_text: importText,
        default_tag: importDefaultTag.trim() || undefined,
        fetch_metrics: importFetchMetrics,
      });
    },
    onSuccess: (res) => {
      if (isEstimateOnlyResponse(res)) {
        setImportEstimate(res.estimate);
        return;
      }
      setImportError(null);
      setImportOpen(false);
      setImportFile(null);
      if (importFileInputRef.current) {
        importFileInputRef.current.value = '';
      }
      setImportText('');
      setImportDefaultTag('');
      setImportFetchMetrics(false);
      setImportEstimate(null);
      setBannerError(null);
      setBannerMessage(
        `Imported ${res.imported_count} keyword(s) (${res.metrics_refreshed} metrics refreshed).`,
      );
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setImportError(err instanceof Error ? err.message : 'Import failed.');
    },
  });

  // Refresh All Metrics paid confirmation mutation
  const refreshConfirmMutation = useMutation({
    mutationFn: async () => {
      const targetIds = selectedRowIds.size > 0 ? Array.from(selectedRowIds) : undefined;
      return refreshSavedKeywordMetrics(projectId, {
        ...(targetIds ? { saved_keyword_ids: targetIds } : {}),
        estimate_only: false,
      });
    },
    onSuccess: (res) => {
      if (isEstimateOnlyResponse(res)) {
        setRefreshEstimate(res.estimate);
        return;
      }
      setRefreshOpen(false);
      setRefreshEstimate(null);
      setRefreshError(null);
      setBannerError(null);
      setBannerMessage(`Refreshed national metrics for ${res.updated} saved keyword(s).`);
      void queryClient.invalidateQueries({ queryKey: ['saved-keywords', projectId] });
    },
    onError: (err) => {
      setRefreshError(err instanceof Error ? err.message : 'Unable to refresh metrics.');
    },
  });

  // Export filtered CSV via server endpoint
  const exportFilteredMutation = useMutation({
    mutationFn: () => exportSavedKeywordsCsv(projectId, filter),
    onSuccess: (csvText) => {
      setBannerError(null);
      triggerCsvDownload(csvText, 'saved-keywords.csv');
    },
    onError: (err) => {
      setBannerError(err instanceof Error ? err.message : 'Unable to export CSV.');
    },
  });

  async function handleOpenRefreshModal() {
    const seq = refreshEstimateSeqRef.current + 1;
    refreshEstimateSeqRef.current = seq;
    setRefreshOpen(true);
    setRefreshEstimate(null);
    setRefreshError(null);
    setRefreshEstimateLoading(true);
    try {
      const targetIds = selectedRowIds.size > 0 ? Array.from(selectedRowIds) : undefined;
      const res = await refreshSavedKeywordMetrics(projectId, {
        ...(targetIds ? { saved_keyword_ids: targetIds } : {}),
        estimate_only: true,
      });
      if (seq !== refreshEstimateSeqRef.current) {
        return;
      }
      if (isEstimateOnlyResponse(res)) {
        setRefreshEstimate(res.estimate);
      } else {
        setRefreshEstimate(null);
        setRefreshOpen(false);
        setBannerMessage(`Refreshed ${res.updated} saved keyword(s) at $0.00.`);
      }
    } catch (err) {
      if (seq !== refreshEstimateSeqRef.current) {
        return;
      }
      setRefreshError(err instanceof Error ? err.message : 'Unable to estimate refresh cost.');
    } finally {
      if (seq === refreshEstimateSeqRef.current) {
        setRefreshEstimateLoading(false);
      }
    }
  }

  function handleToggleTagFilter(tagId: string) {
    setPage(1);
    setSelectedTagIds((prev) => {
      const next = new Set(prev);
      if (next.has(tagId)) {
        next.delete(tagId);
      } else {
        next.add(tagId);
      }
      return next;
    });
  }

  function handleToggleSelectAllRows() {
    if (rows.length > 0 && rows.every((r) => selectedRowIds.has(r.id))) {
      setSelectedRowIds(new Set());
      return;
    }
    setSelectedRowIds(new Set(rows.map((r) => r.id)));
  }

  function handleToggleSelectRow(id: string) {
    setSelectedRowIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) {
        next.delete(id);
      } else {
        next.add(id);
      }
      return next;
    });
  }

  function handleExportSelectedCsv() {
    const selectedRows: SavedKeywordRow[] = rows.filter((r) => selectedRowIds.has(r.id));
    if (selectedRows.length === 0) {
      return;
    }
    triggerCsvDownload(buildSavedKeywordsCsv(selectedRows), 'saved-keywords-selected.csv');
  }

  function handleFileChange(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0] ?? null;
    setImportFile(file);
    setImportEstimate(null);
    setImportError(null);
  }

  function handleClearImportFile() {
    setImportFile(null);
    setImportEstimate(null);
    setImportError(null);
    if (importFileInputRef.current) {
      importFileInputRef.current.value = '';
    }
  }

  function handleImportSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    importMutation.mutate();
  }

  const allSelectedOnPage = rows.length > 0 && rows.every((r) => selectedRowIds.has(r.id));

  return (
    <div className="space-y-4">
      {/* Header Actions */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
        <div className="text-xs text-slate-600">
          <span className="font-semibold text-slate-900">
            {totalCount.toLocaleString('en-US')}
          </span>{' '}
          saved keyword(s) · Zero-cost local database view
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => {
              setTagManagerError(null);
              setTagRenameDrafts(
                Object.fromEntries(projectTags.map((t) => [t.id, t.name])),
              );
              setTagManagerOpen(true);
            }}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
          >
            <Tag className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Tag Manager</span>
          </button>

          <button
            type="button"
            onClick={() => {
              setImportError(null);
              setImportEstimate(null);
              setImportOpen(true);
            }}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
          >
            <Upload className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Import CSV</span>
          </button>

          <button
            type="button"
            disabled={totalCount === 0}
            onClick={() => void handleOpenRefreshModal()}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
          >
            <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
            <span>
              {selectedRowIds.size > 0
                ? `Refresh Selected Metrics (${selectedRowIds.size})`
                : 'Refresh All Metrics'}
            </span>
          </button>

          <button
            type="button"
            disabled={totalCount === 0 || exportFilteredMutation.isPending}
            onClick={() => exportFilteredMutation.mutate()}
            className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
          >
            <Download className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Export Filtered CSV</span>
          </button>
        </div>
      </div>

      {bannerMessage && (
        <div
          role="status"
          className="flex items-center justify-between gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-3 py-2 text-xs text-emerald-800"
        >
          <span className="flex items-center gap-2">
            <Check className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{bannerMessage}</span>
          </span>
          <button
            type="button"
            aria-label="Dismiss notice"
            onClick={() => setBannerMessage(null)}
            className="rounded p-0.5 hover:bg-emerald-100"
          >
            <X className="h-3.5 w-3.5" aria-hidden="true" />
          </button>
        </div>
      )}

      {bannerError && (
        <div
          role="alert"
          className="flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
          <span>{bannerError}</span>
        </div>
      )}

      {/* Zero-cost Filter Bar */}
      <section
        aria-label="Saved keywords filters"
        className="space-y-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
      >
        <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-5">
          <input
            aria-label="Search saved keywords"
            type="text"
            value={searchInput}
            onChange={(event) => {
              setSearchInput(event.target.value);
              setPage(1);
            }}
            placeholder="Search saved keywords..."
            className="rounded-md border border-slate-300 px-2.5 py-1.5 text-xs text-slate-800"
          />
          <input
            aria-label="Saved include terms"
            type="text"
            value={includeInput}
            onChange={(event) => {
              setIncludeInput(event.target.value);
              setPage(1);
            }}
            placeholder="Include terms (comma-separated)"
            className="rounded-md border border-slate-300 px-2.5 py-1.5 text-xs text-slate-800"
          />
          <input
            aria-label="Saved exclude terms"
            type="text"
            value={excludeInput}
            onChange={(event) => {
              setExcludeInput(event.target.value);
              setPage(1);
            }}
            placeholder="Exclude terms (comma-separated)"
            className="rounded-md border border-slate-300 px-2.5 py-1.5 text-xs text-slate-800"
          />
          <div className="grid grid-cols-2 gap-1.5">
            <input
              aria-label="Saved min volume"
              type="number"
              min={0}
              value={minVolInput}
              onChange={(event) => {
                setMinVolInput(event.target.value);
                setPage(1);
              }}
              placeholder="Min Vol"
              className="rounded-md border border-slate-300 px-2 py-1.5 text-xs text-slate-800"
            />
            <input
              aria-label="Saved max volume"
              type="number"
              min={0}
              value={maxVolInput}
              onChange={(event) => {
                setMaxVolInput(event.target.value);
                setPage(1);
              }}
              placeholder="Max Vol"
              className="rounded-md border border-slate-300 px-2 py-1.5 text-xs text-slate-800"
            />
          </div>
          <div className="grid grid-cols-2 gap-1.5">
            <input
              aria-label="Saved min CPC"
              type="number"
              min={0}
              step="0.01"
              value={minCpcInput}
              onChange={(event) => {
                setMinCpcInput(event.target.value);
                setPage(1);
              }}
              placeholder="Min CPC"
              className="rounded-md border border-slate-300 px-2 py-1.5 text-xs text-slate-800"
            />
            <input
              aria-label="Saved max CPC"
              type="number"
              min={0}
              step="0.01"
              value={maxCpcInput}
              onChange={(event) => {
                setMaxCpcInput(event.target.value);
                setPage(1);
              }}
              placeholder="Max CPC"
              className="rounded-md border border-slate-300 px-2 py-1.5 text-xs text-slate-800"
            />
          </div>
        </div>

        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="text-[11px] font-medium text-slate-500">Tags:</span>
            {projectTags.length === 0 ? (
              <span className="text-[11px] text-slate-400">No tags yet</span>
            ) : (
              projectTags.map((tag) => {
                const active = selectedTagIds.has(tag.id);
                const resolvedColor = resolveTagColor(tag.id, tag.color);
                return (
                  <button
                    key={tag.id}
                    type="button"
                    aria-pressed={active}
                    onClick={() => handleToggleTagFilter(tag.id)}
                    className={[
                      'inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-medium ring-1 ring-inset',
                      active
                        ? 'bg-slate-900 text-white ring-slate-900'
                        : TAG_COLOR_BADGE_CLASSES[resolvedColor],
                    ].join(' ')}
                  >
                    <span>{tag.name}</span>
                    <span className="opacity-70">({tag.keyword_count})</span>
                  </button>
                );
              })
            )}
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <input
              aria-label="Saved min KD"
              type="number"
              min={0}
              max={100}
              value={minKdInput}
              onChange={(event) => {
                setMinKdInput(event.target.value);
                setPage(1);
              }}
              placeholder="Min KD"
              className="w-20 rounded-md border border-slate-300 px-2 py-1 text-xs text-slate-800"
            />
            <input
              aria-label="Saved max KD"
              type="number"
              min={0}
              max={100}
              value={maxKdInput}
              onChange={(event) => {
                setMaxKdInput(event.target.value);
                setPage(1);
              }}
              placeholder="Max KD"
              className="w-20 rounded-md border border-slate-300 px-2 py-1 text-xs text-slate-800"
            />
            <select
              aria-label="Sort saved keywords"
              value={sort}
              onChange={(event) => {
                setSort(event.target.value as SavedKeywordsSortColumn);
                setPage(1);
              }}
              className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs text-slate-800"
            >
              {SORT_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  Sort: {opt.label}
                </option>
              ))}
            </select>
            <select
              aria-label="Sort direction"
              value={order}
              onChange={(event) => {
                setOrder(event.target.value as 'asc' | 'desc');
                setPage(1);
              }}
              className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs text-slate-800"
            >
              <option value="desc">Desc</option>
              <option value="asc">Asc</option>
            </select>
            <select
              aria-label="Page size"
              value={String(pageSize)}
              onChange={(event) => {
                setPageSize(Number(event.target.value) as 50 | 100 | 250);
                setPage(1);
              }}
              className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs text-slate-800"
            >
              {PAGE_SIZES.map((sz) => (
                <option key={sz} value={String(sz)}>
                  {sz} / page
                </option>
              ))}
            </select>
          </div>
        </div>
      </section>

      {/* Bulk Action Bar */}
      {selectedRowIds.size > 0 && (
        <div
          data-testid="saved-bulk-actions"
          className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-slate-900 bg-slate-900 px-4 py-2.5 text-xs text-white"
        >
          <span className="font-medium">{selectedRowIds.size} selected</span>
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => {
                setBulkTagsError(null);
                setBulkTagsOpen(true);
              }}
              className="inline-flex items-center gap-1.5 rounded-md bg-white/15 px-2.5 py-1 font-medium text-white hover:bg-white/25"
            >
              <Tag className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Manage Tags</span>
            </button>
            <button
              type="button"
              onClick={handleExportSelectedCsv}
              className="inline-flex items-center gap-1.5 rounded-md bg-white/15 px-2.5 py-1 font-medium text-white hover:bg-white/25"
            >
              <Download className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Export Selected CSV</span>
            </button>
            <button
              type="button"
              disabled={deleteRowsMutation.isPending}
              onClick={() => deleteRowsMutation.mutate(Array.from(selectedRowIds))}
              className="inline-flex items-center gap-1.5 rounded-md bg-red-600 px-2.5 py-1 font-medium text-white hover:bg-red-500 disabled:opacity-50"
            >
              <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Delete Selected</span>
            </button>
          </div>
        </div>
      )}

      {/* Saved Keywords Table */}
      <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
        {savedQuery.isLoading ? (
          <div className="flex items-center justify-center gap-2 py-12 text-sm text-slate-500">
            <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
            <span>Loading saved keywords...</span>
          </div>
        ) : savedQuery.isError ? (
          <div role="alert" className="p-6 text-sm text-red-700">
            {savedQuery.error instanceof Error
              ? savedQuery.error.message
              : 'Unable to load saved keywords.'}
          </div>
        ) : rows.length === 0 ? (
          <div className="p-8 text-center text-sm text-slate-500">
            No saved keywords match your current filters.
          </div>
        ) : (
          <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
            <thead className="bg-slate-50">
              <tr>
                <th scope="col" className="px-3 py-2.5">
                  <input
                    type="checkbox"
                    aria-label="Select all saved keywords"
                    checked={allSelectedOnPage}
                    onChange={handleToggleSelectAllRows}
                    className="h-4 w-4 rounded border-slate-300 text-slate-900"
                  />
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  Keyword
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  Volume
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  12m Trend
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  CPC
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  Comp.
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  KD
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  Intent
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  Tags
                </th>
                <th scope="col" className="px-3 py-2.5 font-semibold text-slate-600">
                  SERP
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-slate-200">
              {rows.map((row) => (
                <tr key={row.id} className="hover:bg-slate-50/80">
                  <td className="px-3 py-2.5">
                    <input
                      type="checkbox"
                      aria-label={`Select saved keyword ${row.keyword}`}
                      checked={selectedRowIds.has(row.id)}
                      onChange={() => handleToggleSelectRow(row.id)}
                      className="h-4 w-4 rounded border-slate-300 text-slate-900"
                    />
                  </td>
                  <td className="px-3 py-2.5">
                    <div className="font-medium text-slate-900">{row.keyword}</div>
                    <div className="font-mono text-[10px] text-slate-400">
                      {row.location_code} · {row.language_code}
                    </div>
                  </td>
                  <td className="px-3 py-2.5 font-mono text-slate-800">
                    {formatVolume(row.search_volume)}
                  </td>
                  <td className="px-3 py-2.5">
                    <TrendSparkline points={row.monthly_searches} keyword={row.keyword} />
                  </td>
                  <td className="px-3 py-2.5 font-mono text-slate-700">{formatCpc(row.cpc)}</td>
                  <td className="px-3 py-2.5 font-mono text-slate-700">
                    {formatCompetition(row.competition)}
                  </td>
                  <td className="px-3 py-2.5">
                    {row.keyword_difficulty === null ? (
                      <span className="text-slate-400">{EM_DASH}</span>
                    ) : (
                      <span
                        className={[
                          'inline-flex items-center rounded-full px-2 py-0.5 font-mono font-semibold ring-1 ring-inset',
                          kdBadgeClass(row.keyword_difficulty),
                        ].join(' ')}
                      >
                        {row.keyword_difficulty}
                      </span>
                    )}
                  </td>
                  <td className="px-3 py-2.5">
                    {row.intent ? (
                      <span
                        className={[
                          'inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium capitalize ring-1 ring-inset',
                          intentBadgeClass(row.intent),
                        ].join(' ')}
                      >
                        {row.intent}
                      </span>
                    ) : (
                      <span className="text-slate-400">{EM_DASH}</span>
                    )}
                  </td>
                  <td className="px-3 py-2.5">
                    <div className="flex flex-wrap gap-1">
                      {row.tags.map((tag) => {
                        const resolved = resolveTagColor(tag.id, tag.color);
                        return (
                          <span
                            key={tag.id}
                            className={[
                              'inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium ring-1 ring-inset',
                              TAG_COLOR_BADGE_CLASSES[resolved],
                            ].join(' ')}
                          >
                            {tag.name}
                          </span>
                        );
                      })}
                    </div>
                  </td>
                  <td className="px-3 py-2.5">
                    <button
                      type="button"
                      aria-label={`Inspect SERP for ${row.keyword}`}
                      onClick={() =>
                        onInspectSerp({
                          keyword: row.keyword,
                          locationCode: row.location_code,
                          languageCode: row.language_code,
                        })
                      }
                      className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                    >
                      <Layers className="h-3.5 w-3.5" aria-hidden="true" />
                      <span>SERP</span>
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}

        {(totalPages > 1 || page > 1) && (
          <div className="flex items-center justify-between border-t border-slate-200 px-4 py-2.5 text-xs text-slate-600">
            <span>
              Page {page} of {totalPages}
            </span>
            <div className="flex items-center gap-2">
              <button
                type="button"
                disabled={page <= 1}
                onClick={() => setPage((p) => Math.max(1, p - 1))}
                className="rounded border border-slate-300 px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
              >
                Previous
              </button>
              <button
                type="button"
                disabled={page >= totalPages}
                onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
                className="rounded border border-slate-300 px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
              >
                Next
              </button>
            </div>
          </div>
        )}
      </div>

      {/* Tag Manager Dialog */}
      <Dialog.Root
        open={tagManagerOpen}
        onOpenChange={(open) => {
          setTagManagerOpen(open);
          if (!open) {
            setTagManagerError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-[1px]" />
          <Dialog.Content
            aria-describedby={undefined}
            className="fixed top-1/2 left-1/2 z-50 w-full max-w-lg -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none"
          >
            <div className="flex items-center justify-between">
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Tag Manager
              </Dialog.Title>
              <Dialog.Close asChild>
                <button
                  type="button"
                  aria-label="Dismiss tag manager"
                  className="rounded-lg p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
                >
                  <X className="h-4 w-4" aria-hidden="true" />
                </button>
              </Dialog.Close>
            </div>

            {tagManagerError && (
              <div
                role="alert"
                className="mt-3 flex items-start gap-2 rounded-lg border border-amber-300 bg-amber-50 px-3 py-2 text-xs text-amber-900"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
                <span>{tagManagerError}</span>
              </div>
            )}

            <div className="mt-4 max-h-80 space-y-3 overflow-y-auto">
              {projectTags.length === 0 ? (
                <p className="text-xs text-slate-500">
                  No tags exist yet. Add tags when saving or importing keywords.
                </p>
              ) : (
                projectTags.map((tag) => {
                  const draftName = tagRenameDrafts[tag.id] ?? tag.name;
                  const resolvedColor = resolveTagColor(tag.id, tag.color);
                  return (
                    <div
                      key={tag.id}
                      className="space-y-2 rounded-lg border border-slate-200 bg-slate-50 p-3"
                    >
                      <div className="flex items-center gap-2">
                        <input
                          aria-label={`Rename tag ${tag.name}`}
                          type="text"
                          value={draftName}
                          onChange={(event) =>
                            setTagRenameDrafts((prev) => ({
                              ...prev,
                              [tag.id]: event.target.value,
                            }))
                          }
                          className="flex-1 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-900"
                        />
                        <span className="text-[11px] text-slate-500">
                          {tag.keyword_count} kw
                        </span>
                        <button
                          type="button"
                          disabled={
                            updateTagMutation.isPending ||
                            !draftName.trim() ||
                            draftName.trim() === tag.name
                          }
                          onClick={() =>
                            updateTagMutation.mutate({
                              tagId: tag.id,
                              patch: { name: draftName.trim() },
                            })
                          }
                          className="rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-700 hover:bg-slate-100 disabled:opacity-50"
                        >
                          Rename
                        </button>
                        <button
                          type="button"
                          aria-label={`Delete tag ${tag.name}`}
                          disabled={deleteTagMutation.isPending}
                          onClick={() => deleteTagMutation.mutate(tag.id)}
                          className="rounded p-1 text-slate-400 hover:bg-slate-200 hover:text-red-600"
                        >
                          <Trash2 className="h-4 w-4" aria-hidden="true" />
                        </button>
                      </div>

                      <div className="flex flex-wrap items-center gap-1.5">
                        {TAG_COLOR_PALETTE.map((color) => {
                          const isCurrent = tag.color === color;
                          return (
                            <button
                              key={color}
                              type="button"
                              aria-label={`Set color ${color} for ${tag.name}`}
                              title={color}
                              onClick={() =>
                                updateTagMutation.mutate({
                                  tagId: tag.id,
                                  patch: { color },
                                })
                              }
                              className={[
                                'h-5 w-5 rounded-full transition-transform hover:scale-110',
                                TAG_COLOR_SWATCH_CLASSES[color],
                                isCurrent
                                  ? 'ring-2 ring-slate-900 ring-offset-1'
                                  : resolvedColor === color && tag.color === null
                                    ? 'ring-1 ring-slate-400 ring-offset-1'
                                    : '',
                              ].join(' ')}
                            />
                          );
                        })}
                        <button
                          type="button"
                          onClick={() =>
                            updateTagMutation.mutate({
                              tagId: tag.id,
                              patch: { color: null },
                            })
                          }
                          className="ml-1 rounded border border-slate-300 bg-white px-1.5 py-0.5 text-[10px] font-medium text-slate-600 hover:bg-slate-100"
                        >
                          Auto
                        </button>
                      </div>
                    </div>
                  );
                })
              )}
            </div>

            <div className="mt-4 flex justify-end">
              <Dialog.Close asChild>
                <button
                  type="button"
                  className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                >
                  Close
                </button>
              </Dialog.Close>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Bulk Manage Tags Dialog */}
      <Dialog.Root
        open={bulkTagsOpen}
        onOpenChange={(open) => {
          setBulkTagsOpen(open);
          if (!open) {
            setBulkTagsError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-[1px]" />
          <Dialog.Content
            aria-describedby={undefined}
            className="fixed top-1/2 left-1/2 z-50 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none"
          >
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Manage Tags ({selectedRowIds.size} selected)
            </Dialog.Title>
            <div className="mt-4 space-y-4">
              <div>
                <label
                  htmlFor="bulk-add-tags-input"
                  className="block text-xs font-medium text-slate-700"
                >
                  Add Tags (comma-separated)
                </label>
                <input
                  id="bulk-add-tags-input"
                  type="text"
                  value={bulkAddTagsInput}
                  onChange={(event) => setBulkAddTagsInput(event.target.value)}
                  placeholder="high-intent, q4-launch"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-xs text-slate-900"
                />
              </div>
              {projectTags.length > 0 && (
                <div>
                  <p className="text-xs font-medium text-slate-700">Remove Existing Tags</p>
                  <div className="mt-2 flex flex-wrap gap-1.5">
                    {projectTags.map((tag) => {
                      const marked = bulkRemoveTagIds.has(tag.id);
                      return (
                        <button
                          key={tag.id}
                          type="button"
                          aria-pressed={marked}
                          onClick={() =>
                            setBulkRemoveTagIds((prev) => {
                              const next = new Set(prev);
                              if (next.has(tag.id)) {
                                next.delete(tag.id);
                              } else {
                                next.add(tag.id);
                              }
                              return next;
                            })
                          }
                          className={[
                            'rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset',
                            marked
                              ? 'bg-red-600 text-white ring-red-600'
                              : 'bg-slate-100 text-slate-700 ring-slate-300',
                          ].join(' ')}
                        >
                          {tag.name}
                        </button>
                      );
                    })}
                  </div>
                </div>
              )}

              {bulkTagsError && (
                <p role="alert" className="text-xs text-red-600">
                  {bulkTagsError}
                </p>
              )}

              <div className="flex justify-end gap-2">
                <Dialog.Close asChild>
                  <button
                    type="button"
                    className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Cancel
                  </button>
                </Dialog.Close>
                <button
                  type="button"
                  disabled={
                    bulkManageTagsMutation.isPending ||
                    (parseCsvTermList(bulkAddTagsInput).length === 0 && bulkRemoveTagIds.size === 0)
                  }
                  onClick={() => bulkManageTagsMutation.mutate()}
                  className="rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  Apply Tags
                </button>
              </div>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Import CSV Dialog */}
      <Dialog.Root
        open={importOpen}
        onOpenChange={(open) => {
          setImportOpen(open);
          if (!open) {
            handleClearImportFile();
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-[1px]" />
          <Dialog.Content
            aria-describedby={undefined}
            className="fixed top-1/2 left-1/2 z-50 w-full max-w-lg -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none"
          >
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Import Keywords
            </Dialog.Title>
            <p className="mt-1 text-xs text-slate-500">
              Upload a CSV file or paste up to 2,000 keywords (one per line or Saved Keywords export
              CSV format).
            </p>

            <form onSubmit={handleImportSubmit} className="mt-4 space-y-4">
              <div>
                <div className="flex items-center justify-between gap-2">
                  <label
                    htmlFor="import-csv-file"
                    className="block text-xs font-medium text-slate-700"
                  >
                    CSV / Text File (optional)
                  </label>
                  {importFile !== null && (
                    <button
                      type="button"
                      onClick={handleClearImportFile}
                      className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium text-slate-600 hover:bg-slate-100 hover:text-slate-900"
                    >
                      <X className="h-3 w-3" aria-hidden="true" />
                      <span>Clear file</span>
                    </button>
                  )}
                </div>
                <input
                  ref={importFileInputRef}
                  id="import-csv-file"
                  type="file"
                  accept=".csv,.txt,text/csv,text/plain"
                  onChange={handleFileChange}
                  className="mt-1 block w-full text-xs text-slate-600"
                />
              </div>

              <div>
                <label
                  htmlFor="import-csv-text"
                  className="block text-xs font-medium text-slate-700"
                >
                  Paste keywords or CSV
                </label>
                <textarea
                  id="import-csv-text"
                  rows={5}
                  disabled={importFile !== null}
                  value={importText}
                  onChange={(event) => {
                    setImportText(event.target.value);
                    setImportEstimate(null);
                  }}
                  placeholder={'b2b crm software\nworkflow automation'}
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-xs text-slate-900 disabled:bg-slate-100"
                />
              </div>

              <div>
                <label
                  htmlFor="import-default-tag"
                  className="block text-xs font-medium text-slate-700"
                >
                  Default Tag (optional)
                </label>
                <input
                  id="import-default-tag"
                  type="text"
                  value={importDefaultTag}
                  onChange={(event) => setImportDefaultTag(event.target.value)}
                  placeholder="imported-q4"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-xs text-slate-900"
                />
              </div>

              <div className="space-y-2 rounded-lg border border-slate-200 bg-slate-50 p-3">
                <label className="flex items-center gap-2 text-xs font-medium text-slate-700">
                  <input
                    type="checkbox"
                    checked={importFetchMetrics}
                    onChange={(event) => {
                      setImportFetchMetrics(event.target.checked);
                      setImportEstimate(null);
                    }}
                    className="h-4 w-4 rounded border-slate-300 text-slate-900"
                  />
                  <span>Fetch Metrics after import (paid API call)</span>
                </label>

                {importFetchMetrics && (
                  <div className="flex flex-wrap items-center gap-2 pt-1">
                    <button
                      type="button"
                      disabled={importEstimateMutation.isPending}
                      onClick={() => importEstimateMutation.mutate()}
                      className="rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-100"
                    >
                      Estimate Metric Cost
                    </button>
                    {importEstimate && (
                      <span className="font-mono text-xs text-slate-700">
                        Est. {formatUsd(importEstimate.estimated_usd)} (remaining{' '}
                        {formatUsd(importEstimate.remaining_daily_usd)})
                      </span>
                    )}
                  </div>
                )}
              </div>

              {importError && (
                <div
                  role="alert"
                  className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
                >
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                  <span>{importError}</span>
                </div>
              )}

              <div className="flex justify-end gap-2">
                <Dialog.Close asChild>
                  <button
                    type="button"
                    className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Cancel
                  </button>
                </Dialog.Close>
                <button
                  type="submit"
                  disabled={importMutation.isPending}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  {importMutation.isPending && (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                  )}
                  <span>Import</span>
                </button>
              </div>
            </form>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Refresh All Metrics Pre-Flight Cost Confirmation Dialog */}
      <Dialog.Root
        open={refreshOpen}
        onOpenChange={(open) => {
          setRefreshOpen(open);
          if (!open) {
            refreshEstimateSeqRef.current += 1;
            setRefreshEstimateLoading(false);
            setRefreshEstimate(null);
            setRefreshError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-[1px]" />
          <Dialog.Content
            aria-describedby={undefined}
            className="fixed top-1/2 left-1/2 z-50 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none"
          >
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Refresh Keyword Metrics
            </Dialog.Title>
            <p className="mt-1 text-xs text-slate-500">
              Review the pre-flight USD upper-bound cost estimate before refreshing national metrics
              for {selectedRowIds.size > 0 ? `${selectedRowIds.size} selected` : 'all saved'}{' '}
              keywords.
            </p>

            <div className="mt-4 space-y-3">
              {refreshEstimateLoading && (
                <div className="flex items-center gap-2 rounded-lg border border-slate-200 bg-slate-50 p-4 text-xs text-slate-600">
                  <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
                  <span>Calculating pre-flight cost estimate...</span>
                </div>
              )}

              {refreshEstimate && (
                <dl className="space-y-1.5 rounded-lg border border-slate-200 bg-slate-50 p-3 text-xs">
                  <div className="flex justify-between">
                    <dt className="text-slate-600">Estimated upper-bound cost</dt>
                    <dd className="font-mono font-semibold text-slate-900">
                      {formatUsd(refreshEstimate.estimated_usd)}
                    </dd>
                  </div>
                  <div className="flex justify-between">
                    <dt className="text-slate-600">Today spend</dt>
                    <dd className="font-mono text-slate-800">
                      {formatUsd(refreshEstimate.today_spend_usd)} /{' '}
                      {formatUsd(refreshEstimate.daily_limit_usd)}
                    </dd>
                  </div>
                  <div className="flex justify-between">
                    <dt className="text-slate-600">Remaining daily budget</dt>
                    <dd className="font-mono text-slate-800">
                      {formatUsd(refreshEstimate.remaining_daily_usd)}
                    </dd>
                  </div>
                  {(refreshEstimate.would_exceed_single_call ||
                    refreshEstimate.would_exceed_daily) && (
                    <p role="alert" className="pt-1 font-semibold text-red-700">
                      Estimated cost exceeds your configured local USD budget cap.
                    </p>
                  )}
                </dl>
              )}

              {refreshError && (
                <div
                  role="alert"
                  className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
                >
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                  <span>{refreshError}</span>
                </div>
              )}

              <div className="flex justify-end gap-2 pt-2">
                <Dialog.Close asChild>
                  <button
                    type="button"
                    className="rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Cancel
                  </button>
                </Dialog.Close>
                <button
                  type="button"
                  disabled={
                    refreshEstimateLoading ||
                    refreshConfirmMutation.isPending ||
                    !refreshEstimate ||
                    refreshEstimate.would_exceed_single_call ||
                    refreshEstimate.would_exceed_daily
                  }
                  onClick={() => refreshConfirmMutation.mutate()}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  {refreshConfirmMutation.isPending && (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                  )}
                  <span>Confirm Refresh</span>
                </button>
              </div>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
}
