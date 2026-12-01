import * as Dialog from '@radix-ui/react-dialog';
import {
  AlertCircle,
  Archive,
  ChevronDown,
  ChevronRight,
  Download,
  Edit3,
  Eye,
  Info,
  Loader2,
  Pause,
  Play,
  Plus,
  Search,
  Sparkles,
  Upload,
  X,
} from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type ChangeEvent, type FormEvent } from 'react';
import {
  ApiError,
  exportAIVisPromptsCSV,
  generateAIVisPrompts,
  importAIVisPrompts,
  saveAIVisTracker,
  type AIVisBrandedFilter,
  type AIVisCSVRowError,
  type AIVisObservationRow,
  type AIVisPromptView,
  type AIVisTrackerState,
  type ImportAIVisPromptsResponse,
} from '../../lib/api';

function triggerFileDownload(content: string, fileName: string, mimeType: string): void {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return;
  }
  if (typeof URL.createObjectURL !== 'function') {
    return;
  }
  const blob = new Blob([content], { type: mimeType });
  const objectUrl = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = objectUrl;
  anchor.download = fileName;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  if (typeof URL.revokeObjectURL === 'function') {
    URL.revokeObjectURL(objectUrl);
  }
}

export interface PromptEditorModalProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  projectId: string;
  editingPrompt: AIVisPromptView | null;
  existingTopics: string[];
  onSaved: () => void;
}

export function PromptEditorModal({
  open,
  onOpenChange,
  projectId,
  editingPrompt,
  existingTopics,
  onSaved,
}: PromptEditorModalProps) {
  const [text, setText] = useState('');
  const [topic, setTopic] = useState('General');
  const [paused, setPaused] = useState(false);
  const [saving, setSaving] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const initKeyRef = useRef<string | null>(null);

  useEffect(() => {
    if (!open) {
      initKeyRef.current = null;
      return;
    }
    const nextKey = editingPrompt?.id ?? '__new__';
    if (initKeyRef.current === nextKey) {
      return;
    }
    initKeyRef.current = nextKey;
    setText(editingPrompt?.text ?? '');
    setTopic(editingPrompt?.topic ?? existingTopics[0] ?? 'General');
    setPaused(editingPrompt?.paused ?? false);
    setErrorMessage(null);
  }, [open, editingPrompt, existingTopics]);

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const trimmedText = text.trim();
    const trimmedTopic = topic.trim() || 'General';
    if (!trimmedText) {
      setErrorMessage('Prompt text is required.');
      return;
    }
    setSaving(true);
    setErrorMessage(null);
    try {
      await saveAIVisTracker(projectId, {
        prompts: [
          {
            ...(editingPrompt ? { id: editingPrompt.id } : {}),
            text: trimmedText,
            topic: trimmedTopic,
            paused,
          },
        ],
      });
      onSaved();
      onOpenChange(false);
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : 'Unable to save prompt.');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-lg -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none">
          <div className="flex items-start justify-between gap-3">
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                {editingPrompt ? 'Edit Tracked Prompt' : 'Add Tracked Prompt'}
              </Dialog.Title>
              <Dialog.Description className="mt-0.5 text-xs text-slate-500">
                Track a B2B SaaS buyer query across your configured AI engines.
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close"
                className="rounded-lg p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>

          {editingPrompt && (
            <div className="mt-3 flex items-start gap-2 rounded-lg border border-blue-200 bg-blue-50 px-3 py-2 text-xs text-blue-900">
              <Info className="mt-0.5 h-4 w-4 shrink-0 text-blue-600" aria-hidden="true" />
              <span>
                Editing prompt text archives the existing prompt and creates a replacement row so
                historical observations remain intact.
              </span>
            </div>
          )}

          {errorMessage && (
            <div
              role="alert"
              className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{errorMessage}</span>
            </div>
          )}

          <form onSubmit={handleSubmit} className="mt-4 space-y-4">
            <div>
              <label htmlFor="prompt-topic-input" className="block text-xs font-medium text-slate-700">
                Topic
              </label>
              <input
                id="prompt-topic-input"
                type="text"
                value={topic}
                onChange={(e) => setTopic(e.target.value)}
                placeholder="General"
                className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div>
              <label htmlFor="prompt-text-input" className="block text-xs font-medium text-slate-700">
                Prompt Text
              </label>
              <textarea
                id="prompt-text-input"
                rows={3}
                value={text}
                onChange={(e) => setText(e.target.value)}
                placeholder="What is the best B2B observability platform for Kubernetes?"
                className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>

            <label className="inline-flex cursor-pointer items-center gap-2 text-xs font-medium text-slate-700">
              <input
                type="checkbox"
                checked={paused}
                onChange={(e) => setPaused(e.target.checked)}
                className="h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
              />
              <span>Pause this prompt during scheduled checks</span>
            </label>

            <div className="flex justify-end gap-2 pt-2">
              <button
                type="button"
                onClick={() => onOpenChange(false)}
                className="rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
              >
                Cancel
              </button>
              <button
                type="submit"
                disabled={saving}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
              >
                {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
                <span>{editingPrompt ? 'Save Changes' : 'Add Prompt'}</span>
              </button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export interface GeneratePromptsModalProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  projectId: string;
  locationCode: number;
  languageCode: string;
  onSaved: () => void;
}

export function GeneratePromptsModal({
  open,
  onOpenChange,
  projectId,
  locationCode,
  languageCode,
  onSaved,
}: GeneratePromptsModalProps) {
  const [topicInput, setTopicInput] = useState('');
  const [generatedTopic, setGeneratedTopic] = useState('General');
  const [suggestions, setSuggestions] = useState<string[]>([]);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [generating, setGenerating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  useEffect(() => {
    if (!open) {
      return;
    }
    setTopicInput('');
    setSuggestions([]);
    setSelected(new Set());
    setErrorMessage(null);
  }, [open]);

  const handleGenerate = async () => {
    setGenerating(true);
    setErrorMessage(null);
    try {
      const res = await generateAIVisPrompts(projectId, {
        ...(topicInput.trim() ? { topic: topicInput.trim() } : {}),
        location_code: locationCode,
        language_code: languageCode,
      });
      setGeneratedTopic(res.topic || topicInput.trim() || 'General');
      setSuggestions(res.prompts);
      setSelected(new Set(res.prompts));
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : 'Unable to generate prompt suggestions.');
    } finally {
      setGenerating(false);
    }
  };

  const toggleSuggestion = (promptText: string) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(promptText)) {
        next.delete(promptText);
      } else {
        next.add(promptText);
      }
      return next;
    });
  };

  const handleSaveSelected = async () => {
    const items = Array.from(selected).map((text) => ({
      text,
      topic: generatedTopic,
    }));
    if (items.length === 0) {
      return;
    }
    setSaving(true);
    setErrorMessage(null);
    try {
      await saveAIVisTracker(projectId, { prompts: items });
      onSaved();
      onOpenChange(false);
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : 'Unable to save selected prompts.');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-xl -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none">
          <div className="flex items-start justify-between gap-3">
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Generate Prompts with AI
              </Dialog.Title>
              <Dialog.Description className="mt-0.5 text-xs text-slate-500">
                Draft neutral B2B buyer prompts from your project context (saves nothing until you
                confirm).
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close"
                className="rounded-lg p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>

          {errorMessage && (
            <div
              role="alert"
              className="mt-3 flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{errorMessage}</span>
            </div>
          )}

          <div className="mt-4 flex gap-2">
            <input
              type="text"
              aria-label="Prompt topic seed"
              value={topicInput}
              onChange={(e) => setTopicInput(e.target.value)}
              placeholder="Optional topic (e.g. Cloud Observability)"
              className="flex-1 rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
            />
            <button
              type="button"
              onClick={handleGenerate}
              disabled={generating}
              className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
            >
              {generating ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              ) : (
                <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Generate</span>
            </button>
          </div>

          {suggestions.length > 0 && (
            <div className="mt-4 space-y-2">
              <p className="text-xs font-medium text-slate-600">
                Suggested topic: <span className="font-semibold text-slate-900">{generatedTopic}</span>
              </p>
              <div className="max-h-60 space-y-1.5 overflow-y-auto">
                {suggestions.map((promptText) => (
                  <label
                    key={promptText}
                    className="flex cursor-pointer items-start gap-2 rounded-lg border border-slate-200 p-2.5 text-xs text-slate-800 hover:bg-slate-50"
                  >
                    <input
                      type="checkbox"
                      checked={selected.has(promptText)}
                      onChange={() => toggleSuggestion(promptText)}
                      className="mt-0.5 h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
                    />
                    <span>{promptText}</span>
                  </label>
                ))}
              </div>
            </div>
          )}

          <div className="mt-5 flex justify-end gap-2">
            <button
              type="button"
              onClick={() => onOpenChange(false)}
              className="rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              Close
            </button>
            {suggestions.length > 0 && (
              <button
                type="button"
                onClick={handleSaveSelected}
                disabled={saving || selected.size === 0}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
              >
                {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
                <span>Add Selected ({selected.size})</span>
              </button>
            )}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export interface ImportPromptsCsvModalProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  projectId: string;
  onImported: () => void;
}

export function ImportPromptsCsvModal({
  open,
  onOpenChange,
  projectId,
  onImported,
}: ImportPromptsCsvModalProps) {
  const [csvText, setCsvText] = useState('');
  const [importing, setImporting] = useState(false);
  const [result, setResult] = useState<ImportAIVisPromptsResponse | null>(null);
  const [rowErrors, setRowErrors] = useState<AIVisCSVRowError[]>([]);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  useEffect(() => {
    if (!open) {
      return;
    }
    setCsvText('');
    setResult(null);
    setRowErrors([]);
    setErrorMessage(null);
  }, [open]);

  const handleFileChange = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    if (!file) {
      return;
    }
    const text = await file.text();
    setCsvText(text);
  };

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!csvText.trim()) {
      setErrorMessage('Paste CSV content or upload a .csv file first.');
      return;
    }
    setImporting(true);
    setErrorMessage(null);
    setRowErrors([]);
    try {
      const res = await importAIVisPrompts(projectId, csvText);
      setResult(res);
      onImported();
    } catch (err) {
      if (err instanceof ApiError) {
        setErrorMessage(err.message);
        setRowErrors(err.fieldErrors ?? []);
      } else {
        setErrorMessage(err instanceof Error ? err.message : 'Unable to import CSV.');
      }
    } finally {
      setImporting(false);
    }
  };

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 w-full max-w-xl -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-2xl focus:outline-none">
          <div className="flex items-start justify-between gap-3">
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Import Prompts CSV
              </Dialog.Title>
              <Dialog.Description className="mt-0.5 text-xs text-slate-500">
                Upload or paste UTF-8 CSV with header columns: <code>prompt,topic,paused</code>.
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Dismiss"
                className="rounded-lg p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>

          {errorMessage && (
            <div
              role="alert"
              className="mt-3 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
            >
              <p className="font-medium">{errorMessage}</p>
              {rowErrors.length > 0 && (
                <ul className="mt-1 list-disc pl-4">
                  {rowErrors.map((e) => (
                    <li key={`${e.row}-${e.reason}`}>
                      Row {e.row}: {e.reason}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}

          {result && (
            <div
              data-testid="csv-import-summary"
              className="mt-3 rounded-lg border border-emerald-200 bg-emerald-50 px-3.5 py-2.5 text-xs text-emerald-900"
            >
              <span className="font-semibold">Import complete:</span> {result.created} created ·{' '}
              {result.restored} restored · {result.skipped} skipped
            </div>
          )}

          <form onSubmit={handleSubmit} className="mt-4 space-y-3">
            <div>
              <label
                htmlFor="csv-file-upload"
                className="block text-xs font-medium text-slate-700"
              >
                Upload CSV File
              </label>
              <input
                id="csv-file-upload"
                type="file"
                accept=".csv,text/csv"
                onChange={handleFileChange}
                className="mt-1 block w-full text-xs text-slate-600 file:mr-3 file:rounded-lg file:border file:border-slate-300 file:bg-white file:px-3 file:py-1.5 file:text-xs file:font-medium file:text-slate-700 hover:file:bg-slate-50"
              />
            </div>

            <div>
              <label
                htmlFor="csv-paste-input"
                className="block text-xs font-medium text-slate-700"
              >
                CSV Content
              </label>
              <textarea
                id="csv-paste-input"
                aria-label="CSV content"
                rows={6}
                value={csvText}
                onChange={(e) => setCsvText(e.target.value)}
                placeholder={'prompt,topic,paused\nbest B2B SaaS observability tool,Observability,false'}
                className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div className="flex justify-end gap-2 pt-2">
              <button
                type="button"
                onClick={() => onOpenChange(false)}
                className="rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50"
              >
                Close
              </button>
              <button
                type="submit"
                disabled={importing}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-60"
              >
                {importing ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Upload className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>Import Prompts</span>
              </button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

interface PromptStats {
  enginesCount: number;
  competitorsNamed: number;
  brandMentions: number;
  ownedCitations: number;
}

export interface PromptsInventoryTabProps {
  projectId: string;
  trackerState: AIVisTrackerState;
  observationRows: AIVisObservationRow[];
  brandedFilter: AIVisBrandedFilter;
  onBrandedFilterChange: (next: AIVisBrandedFilter) => void;
  onOpenPrompt: (promptId: string) => void;
  onOpenGenerate: () => void;
  onOpenImportCsv: () => void;
  onMutated: () => void;
}

const BRANDED_OPTIONS: readonly { value: AIVisBrandedFilter; label: string }[] = [
  { value: 'neutral', label: 'Non-branded' },
  { value: 'branded', label: 'Branded' },
  { value: 'all', label: 'All' },
];

export function PromptsInventoryTab({
  projectId,
  trackerState,
  observationRows,
  brandedFilter,
  onBrandedFilterChange,
  onOpenPrompt,
  onOpenGenerate,
  onOpenImportCsv,
  onMutated,
}: PromptsInventoryTabProps) {
  const [searchQuery, setSearchQuery] = useState('');
  const [collapsedTopics, setCollapsedTopics] = useState<Set<string>>(new Set());
  const [editorOpen, setEditorOpen] = useState(false);
  const [editingPrompt, setEditingPrompt] = useState<AIVisPromptView | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [exportingCsv, setExportingCsv] = useState(false);

  const statsByPrompt = useMemo(() => {
    const map = new Map<string, PromptStats>();
    const enginesMap = new Map<string, Set<string>>();
    for (const row of observationRows) {
      const existing = map.get(row.prompt_id) ?? {
        enginesCount: 0,
        competitorsNamed: 0,
        brandMentions: 0,
        ownedCitations: 0,
      };
      let engSet = enginesMap.get(row.prompt_id);
      if (!engSet) {
        engSet = new Set();
        enginesMap.set(row.prompt_id, engSet);
      }
      engSet.add(row.engine);
      existing.enginesCount = engSet.size;
      if (row.outcome_status === 'answered' || row.status === 'answered') {
        if (row.target_mentioned) {
          existing.brandMentions += 1;
        }
        if (row.target_cited) {
          existing.ownedCitations += 1;
        }
        existing.competitorsNamed += row.competitor_mentions;
      }
      map.set(row.prompt_id, existing);
    }
    return map;
  }, [observationRows]);

  const filteredPrompts = useMemo(() => {
    const needle = searchQuery.trim().toLowerCase();
    return trackerState.prompts.filter((p) => {
      if (p.archived_at) {
        return false;
      }
      if (brandedFilter === 'neutral' && p.branded) {
        return false;
      }
      if (brandedFilter === 'branded' && !p.branded) {
        return false;
      }
      if (
        needle.length > 0 &&
        !p.text.toLowerCase().includes(needle) &&
        !p.topic.toLowerCase().includes(needle)
      ) {
        return false;
      }
      return true;
    });
  }, [trackerState.prompts, brandedFilter, searchQuery]);

  const groupedByTopic = useMemo(() => {
    const groups = new Map<string, AIVisPromptView[]>();
    for (const p of filteredPrompts) {
      const list = groups.get(p.topic);
      if (list) {
        list.push(p);
      } else {
        groups.set(p.topic, [p]);
      }
    }
    return Array.from(groups.entries()).sort(([a], [b]) => a.localeCompare(b));
  }, [filteredPrompts]);

  const toggleTopic = (topicName: string) => {
    setCollapsedTopics((prev) => {
      const next = new Set(prev);
      if (next.has(topicName)) {
        next.delete(topicName);
      } else {
        next.add(topicName);
      }
      return next;
    });
  };

  const handleTogglePause = async (prompt: AIVisPromptView) => {
    setActionError(null);
    try {
      await saveAIVisTracker(projectId, {
        prompts: [
          {
            id: prompt.id,
            text: prompt.text,
            topic: prompt.topic,
            paused: !prompt.paused,
          },
        ],
      });
      onMutated();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Unable to update prompt status.');
    }
  };

  const handleArchive = async (promptId: string) => {
    setActionError(null);
    try {
      await saveAIVisTracker(projectId, {
        archive_prompt_ids: [promptId],
      });
      onMutated();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Unable to archive prompt.');
    }
  };

  const handleExportCSV = async () => {
    setActionError(null);
    setExportingCsv(true);
    try {
      const csv = await exportAIVisPromptsCSV(projectId);
      triggerFileDownload(csv, 'ai-prompts.csv', 'text/csv; charset=utf-8');
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Unable to export prompts CSV.');
    } finally {
      setExportingCsv(false);
    }
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative">
            <Search
              className="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
              aria-hidden="true"
            />
            <input
              type="search"
              aria-label="Search prompts"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              placeholder="Search prompts or topics..."
              className="w-60 rounded-lg border border-slate-300 bg-white py-1.5 pr-3 pl-8 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <div
            role="group"
            aria-label="Prompt branded filter"
            className="inline-flex rounded-lg border border-slate-200 bg-slate-50 p-0.5"
          >
            {BRANDED_OPTIONS.map((opt) => (
              <button
                key={opt.value}
                type="button"
                aria-pressed={brandedFilter === opt.value}
                onClick={() => onBrandedFilterChange(opt.value)}
                className={[
                  'rounded-md px-2.5 py-1 text-xs font-medium',
                  brandedFilter === opt.value
                    ? 'bg-slate-900 text-white'
                    : 'text-slate-600 hover:text-slate-900',
                ].join(' ')}
              >
                {opt.label}
              </button>
            ))}
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => {
              setEditingPrompt(null);
              setEditorOpen(true);
            }}
            className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800"
          >
            <Plus className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Add Prompt</span>
          </button>
          <button
            type="button"
            onClick={onOpenGenerate}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
          >
            <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Generate Prompts</span>
          </button>
          <button
            type="button"
            onClick={onOpenImportCsv}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
          >
            <Upload className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Import CSV</span>
          </button>
          <button
            type="button"
            onClick={handleExportCSV}
            disabled={exportingCsv}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-60"
          >
            {exportingCsv ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <Download className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Export CSV</span>
          </button>
        </div>
      </div>

      {actionError && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          <span>{actionError}</span>
        </div>
      )}

      {groupedByTopic.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-slate-50 p-8 text-center text-sm text-slate-500">
          No prompts match the current search and branded filter.
        </div>
      ) : (
        <div className="space-y-3">
          {groupedByTopic.map(([topicName, prompts]) => {
            const collapsed = collapsedTopics.has(topicName);
            return (
              <div
                key={topicName}
                className="overflow-hidden rounded-xl border border-slate-200 bg-white"
              >
                <button
                  type="button"
                  onClick={() => toggleTopic(topicName)}
                  className="flex w-full items-center justify-between bg-slate-50 px-4 py-2.5 text-left text-xs font-semibold text-slate-800 hover:bg-slate-100"
                >
                  <span className="flex items-center gap-1.5">
                    {collapsed ? (
                      <ChevronRight className="h-3.5 w-3.5 text-slate-500" aria-hidden="true" />
                    ) : (
                      <ChevronDown className="h-3.5 w-3.5 text-slate-500" aria-hidden="true" />
                    )}
                    <span>{topicName}</span>
                  </span>
                  <span className="rounded-full bg-slate-200/80 px-2 py-0.5 text-[11px] font-medium text-slate-700">
                    {prompts.length} prompt{prompts.length === 1 ? '' : 's'}
                  </span>
                </button>

                {!collapsed && (
                  <div className="overflow-x-auto">
                    <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
                      <thead className="bg-white text-slate-500">
                        <tr>
                          <th className="px-4 py-2 font-medium">Prompt</th>
                          <th className="px-3 py-2 font-medium">Engines</th>
                          <th className="px-3 py-2 font-medium">Competitors named</th>
                          <th className="px-3 py-2 font-medium">Brand mentions</th>
                          <th className="px-3 py-2 font-medium">Owned citations</th>
                          <th className="px-4 py-2 text-right font-medium">Actions</th>
                        </tr>
                      </thead>
                      <tbody className="divide-y divide-slate-100 text-slate-800">
                        {prompts.map((prompt) => {
                          const stats = statsByPrompt.get(prompt.id) ?? {
                            enginesCount: 0,
                            competitorsNamed: 0,
                            brandMentions: 0,
                            ownedCitations: 0,
                          };
                          return (
                            <tr key={prompt.id} className={prompt.paused ? 'bg-slate-50/70' : ''}>
                              <td className="max-w-md px-4 py-2.5">
                                <button
                                  type="button"
                                  onClick={() => onOpenPrompt(prompt.id)}
                                  className="text-left font-medium text-slate-900 hover:text-blue-700 hover:underline"
                                >
                                  {prompt.text}
                                </button>
                                <div className="mt-1 flex flex-wrap gap-1.5">
                                  {prompt.paused && (
                                    <span className="rounded bg-amber-100 px-1.5 py-0.5 text-[10px] font-medium text-amber-800">
                                      Paused
                                    </span>
                                  )}
                                  {prompt.branded && (
                                    <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-600">
                                      Branded
                                    </span>
                                  )}
                                </div>
                              </td>
                              <td className="px-3 py-2.5 font-mono">{stats.enginesCount}</td>
                              <td className="px-3 py-2.5 font-mono">{stats.competitorsNamed}</td>
                              <td className="px-3 py-2.5 font-mono">{stats.brandMentions}</td>
                              <td className="px-3 py-2.5 font-mono">{stats.ownedCitations}</td>
                              <td className="px-4 py-2.5 text-right">
                                <div className="inline-flex items-center gap-1">
                                  <button
                                    type="button"
                                    aria-label={`Inspect ${prompt.text}`}
                                    onClick={() => onOpenPrompt(prompt.id)}
                                    className="rounded p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
                                  >
                                    <Eye className="h-3.5 w-3.5" aria-hidden="true" />
                                  </button>
                                  <button
                                    type="button"
                                    aria-label={`Edit ${prompt.text}`}
                                    onClick={() => {
                                      setEditingPrompt(prompt);
                                      setEditorOpen(true);
                                    }}
                                    className="rounded p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
                                  >
                                    <Edit3 className="h-3.5 w-3.5" aria-hidden="true" />
                                  </button>
                                  <button
                                    type="button"
                                    aria-label={`${prompt.paused ? 'Resume' : 'Pause'} ${prompt.text}`}
                                    onClick={() => handleTogglePause(prompt)}
                                    className="rounded p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
                                  >
                                    {prompt.paused ? (
                                      <Play className="h-3.5 w-3.5" aria-hidden="true" />
                                    ) : (
                                      <Pause className="h-3.5 w-3.5" aria-hidden="true" />
                                    )}
                                  </button>
                                  <button
                                    type="button"
                                    aria-label={`Archive ${prompt.text}`}
                                    onClick={() => handleArchive(prompt.id)}
                                    className="rounded p-1 text-slate-500 hover:bg-red-50 hover:text-red-700"
                                  >
                                    <Archive className="h-3.5 w-3.5" aria-hidden="true" />
                                  </button>
                                </div>
                              </td>
                            </tr>
                          );
                        })}
                      </tbody>
                    </table>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      <PromptEditorModal
        open={editorOpen}
        onOpenChange={setEditorOpen}
        projectId={projectId}
        editingPrompt={editingPrompt}
        existingTopics={trackerState.topics}
        onSaved={onMutated}
      />
    </div>
  );
}
