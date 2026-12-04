import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Eye, EyeOff, Loader2, Lock, Pencil, Plus, Trash2, X } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { errorText } from '../first-party/api';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { deleteTemplate, saveTemplate, updateTemplate, type ReportTemplate } from './api';
import { MAX_PROJECT_TEMPLATES, templatesQueryKey, withTemplatePreviewCSP } from './reportsUtils';

const NAME_MAX = 80;
const DESCRIPTION_MAX = 200;
const INSTRUCTIONS_MAX = 10_000;
const HTML_TEMPLATE_MAX = 65_536;

const inputClass =
  'mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none';

type EditorState = { mode: 'create' } | { mode: 'edit'; template: ReportTemplate };

/**
 * A rendered template preview. The template is untrusted HTML, so it loads
 * through srcdoc under an empty sandbox: an opaque origin with no scripts,
 * no same-origin access, no forms and no popups. The SPA sends no CSP that a
 * srcdoc document could inherit, so the preview prepends the report CSP as a
 * meta tag: no remote images, styles, fonts or connections.
 */
function TemplatePreview({ template }: { template: ReportTemplate }) {
  return (
    <iframe
      title={`Preview: ${template.name}`}
      srcDoc={withTemplatePreviewCSP(template.html_template)}
      sandbox=""
      referrerPolicy="no-referrer"
      className="mt-3 h-80 w-full rounded-md border border-slate-200 bg-white"
    />
  );
}

interface TemplatesTabProps {
  projectId: string;
  templates: ReportTemplate[];
}

export function TemplatesTab({ projectId, templates }: TemplatesTabProps) {
  const queryClient = useQueryClient();
  const [previewId, setPreviewId] = useState<string | null>(null);
  const [editor, setEditor] = useState<EditorState | null>(null);
  const [pendingDelete, setPendingDelete] = useState<ReportTemplate | null>(null);

  const builtins = templates.filter((t) => t.is_builtin);
  const projectTemplates = templates.filter((t) => !t.is_builtin);
  const atCap = projectTemplates.length >= MAX_PROJECT_TEMPLATES;

  const remove = useMutation({
    mutationFn: (templateId: string) => deleteTemplate(projectId, templateId),
    onSuccess: () => {
      setPendingDelete(null);
      void queryClient.invalidateQueries({ queryKey: templatesQueryKey(projectId) });
    },
  });

  function renderRow(template: ReportTemplate) {
    const previewing = previewId === template.id;
    return (
      <li key={template.id} data-testid="template-row" className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h3 className="text-sm font-semibold text-slate-900">{template.name}</h3>
              {template.is_builtin && (
                <span className="inline-flex items-center gap-1 rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-700">
                  <Lock className="h-3 w-3" aria-hidden="true" />
                  Built-in
                </span>
              )}
            </div>
            <p className="mt-1 text-xs text-slate-600">{template.description}</p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => setPreviewId(previewing ? null : template.id)}
              aria-expanded={previewing}
              aria-label={`${previewing ? 'Hide preview' : 'Preview'} ${template.name}`}
              className={secondaryButtonClass}
            >
              {previewing ? <EyeOff className="h-3.5 w-3.5" aria-hidden="true" /> : <Eye className="h-3.5 w-3.5" aria-hidden="true" />}
              {previewing ? 'Hide preview' : 'Preview'}
            </button>
            {!template.is_builtin && (
              <>
                <button
                  type="button"
                  onClick={() => setEditor({ mode: 'edit', template })}
                  aria-label={`Edit ${template.name}`}
                  className={secondaryButtonClass}
                >
                  <Pencil className="h-3.5 w-3.5" aria-hidden="true" />
                  Edit
                </button>
                <button
                  type="button"
                  onClick={() => setPendingDelete(template)}
                  aria-label={`Delete ${template.name}`}
                  className={`${secondaryButtonClass} text-red-700`}
                >
                  <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                  Delete
                </button>
              </>
            )}
          </div>
        </div>
        {previewing && <TemplatePreview template={template} />}
      </li>
    );
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-sm text-slate-600">
          Templates give agents and MCP clients an SEO and GEO report structure to fill.
        </p>
        <div className="flex items-center gap-2">
          <span
            data-testid="template-cap-pill"
            className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${atCap ? 'bg-amber-100 text-amber-800' : 'bg-slate-100 text-slate-700'}`}
          >
            {projectTemplates.length} / {MAX_PROJECT_TEMPLATES}
          </span>
          <button
            type="button"
            onClick={() => setEditor({ mode: 'create' })}
            disabled={atCap}
            className={primaryButtonClass}
          >
            <Plus className="h-3.5 w-3.5" aria-hidden="true" />
            New Template
          </button>
        </div>
      </div>

      <section aria-label="Built-in templates" className="space-y-2">
        <h2 className="text-xs font-medium tracking-wide text-slate-500 uppercase">Built-in</h2>
        <ul className="space-y-2">{builtins.map(renderRow)}</ul>
      </section>

      <section aria-label="Project templates" className="space-y-2">
        <h2 className="text-xs font-medium tracking-wide text-slate-500 uppercase">Project templates</h2>
        {projectTemplates.length === 0 ? (
          <p className="rounded-lg border border-dashed border-slate-300 bg-white p-4 text-sm text-slate-500">
            No project templates yet.
          </p>
        ) : (
          <ul className="space-y-2">{projectTemplates.map(renderRow)}</ul>
        )}
      </section>

      <TemplateEditorModal projectId={projectId} state={editor} onClose={() => setEditor(null)} />
      <ConfirmDialog
        open={pendingDelete !== null}
        title="Delete template"
        description={`Delete "${pendingDelete?.name ?? ''}"? Reports made from it keep their HTML.`}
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

function TemplateEditorModal({
  projectId,
  state,
  onClose,
}: {
  projectId: string;
  state: EditorState | null;
  onClose: () => void;
}) {
  return (
    <Dialog.Root open={state !== null} onOpenChange={(open) => !open && onClose()}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-2xl -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {state && <TemplateEditorForm projectId={projectId} state={state} onDone={onClose} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function TemplateEditorForm({ projectId, state, onDone }: { projectId: string; state: EditorState; onDone: () => void }) {
  const queryClient = useQueryClient();
  const initial = state.mode === 'edit' ? state.template : null;
  const [name, setName] = useState(initial?.name ?? '');
  const [description, setDescription] = useState(initial?.description ?? '');
  const [instructions, setInstructions] = useState(initial?.instructions ?? '');
  const [htmlTemplate, setHtmlTemplate] = useState(initial?.html_template ?? '');

  const save = useMutation({
    mutationFn: () => {
      const input = {
        name: name.trim(),
        description: description.trim(),
        instructions,
        html_template: htmlTemplate,
      };
      return initial ? updateTemplate(projectId, initial.id, input) : saveTemplate(projectId, input);
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: templatesQueryKey(projectId) });
      onDone();
    },
  });

  const canSave = name.trim() !== '' && htmlTemplate.trim() !== '' && !save.isPending;

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (canSave) {
      save.mutate();
    }
  }

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">
            {initial ? 'Edit template' : 'New template'}
          </Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            Use {'{{title}}'} and {'{{summary}}'} as placeholders in the HTML template.
          </Dialog.Description>
        </div>
        <Dialog.Close asChild>
          <button
            type="button"
            aria-label="Close"
            className="rounded-md p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
          >
            <X className="h-4 w-4" aria-hidden="true" />
          </button>
        </Dialog.Close>
      </div>
      <div>
        <label htmlFor="template-name" className="block text-xs font-medium text-slate-700">
          Name
        </label>
        <input id="template-name" value={name} maxLength={NAME_MAX} onChange={(e) => setName(e.target.value)} className={inputClass} />
      </div>
      <div>
        <label htmlFor="template-description" className="block text-xs font-medium text-slate-700">
          Description
        </label>
        <input
          id="template-description"
          value={description}
          maxLength={DESCRIPTION_MAX}
          onChange={(e) => setDescription(e.target.value)}
          className={inputClass}
        />
      </div>
      <div>
        <label htmlFor="template-instructions" className="block text-xs font-medium text-slate-700">
          Instructions
        </label>
        <textarea
          id="template-instructions"
          value={instructions}
          maxLength={INSTRUCTIONS_MAX}
          rows={4}
          onChange={(e) => setInstructions(e.target.value)}
          className={inputClass}
        />
      </div>
      <div>
        <label htmlFor="template-html" className="block text-xs font-medium text-slate-700">
          HTML template
        </label>
        <textarea
          id="template-html"
          value={htmlTemplate}
          maxLength={HTML_TEMPLATE_MAX}
          rows={10}
          spellCheck={false}
          onChange={(e) => setHtmlTemplate(e.target.value)}
          className={`${inputClass} font-mono text-xs`}
        />
      </div>
      {save.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          {errorText(save.error)}
        </p>
      )}
      <div className="flex justify-end gap-2">
        <Dialog.Close asChild>
          <button type="button" className={secondaryButtonClass}>
            Cancel
          </button>
        </Dialog.Close>
        <button type="submit" disabled={!canSave} className={primaryButtonClass}>
          {save.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
          Save template
        </button>
      </div>
    </form>
  );
}
