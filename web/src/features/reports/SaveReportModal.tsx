import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Loader2, Upload, X } from 'lucide-react';
import { useState, type ChangeEvent, type FormEvent } from 'react';
import { errorText } from '../first-party/api';
import { primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { saveReport, type ReportTemplate } from './api';
import {
  MAX_REPORT_BYTES,
  applyTemplatePlaceholders,
  hasDocumentShape,
  reportsQueryKey,
  utf8ByteLength,
} from './reportsUtils';

const MAX_TITLE_RUNES = 120;
const MAX_DESCRIPTION_RUNES = 2500;

const inputClass =
  'mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none';

interface SaveReportModalProps {
  open: boolean;
  projectId: string;
  templates: ReportTemplate[];
  onOpenChange: (open: boolean) => void;
}

export function SaveReportModal({ open, projectId, templates, onOpenChange }: SaveReportModalProps) {
  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-2xl -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          {open && <SaveReportForm projectId={projectId} templates={templates} onDone={() => onOpenChange(false)} />}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function SaveReportForm({
  projectId,
  templates,
  onDone,
}: {
  projectId: string;
  templates: ReportTemplate[];
  onDone: () => void;
}) {
  const queryClient = useQueryClient();
  const [title, setTitle] = useState('');
  const [summary, setSummary] = useState('');
  const [templateId, setTemplateId] = useState('');
  const [html, setHtml] = useState('');

  const bytes = utf8ByteLength(html);
  const overLimit = bytes > MAX_REPORT_BYTES;
  const shapeInvalid = html.trim() !== '' && !overLimit && !hasDocumentShape(html);
  const selectedTemplate = templates.find((t) => t.id === templateId) ?? null;

  const save = useMutation({
    mutationFn: () =>
      saveReport(projectId, {
        title: title.trim(),
        description: summary.trim(),
        html,
        template_id: templateId || undefined,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: reportsQueryKey(projectId) });
      onDone();
    },
  });

  const canSave = title.trim() !== '' && html.trim() !== '' && !overLimit && !shapeInvalid && !save.isPending;

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (canSave) {
      save.mutate();
    }
  }

  function prefill() {
    if (selectedTemplate) {
      setHtml(applyTemplatePlaceholders(selectedTemplate.html_template, { title, summary }));
    }
  }

  async function handleFile(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    if (file) {
      setHtml(await file.text());
    }
    event.target.value = '';
  }

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <Dialog.Title className="text-base font-semibold text-slate-900">Save Report</Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-slate-600">
            Paste or upload a complete HTML document. Reports open in a scriptless sandbox.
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
        <label htmlFor="report-title" className="block text-xs font-medium text-slate-700">
          Title
        </label>
        <input
          id="report-title"
          value={title}
          maxLength={MAX_TITLE_RUNES}
          onChange={(e) => setTitle(e.target.value)}
          className={inputClass}
        />
      </div>

      <div>
        <label htmlFor="report-summary" className="block text-xs font-medium text-slate-700">
          Summary
        </label>
        <textarea
          id="report-summary"
          value={summary}
          maxLength={MAX_DESCRIPTION_RUNES}
          rows={2}
          onChange={(e) => setSummary(e.target.value)}
          className={inputClass}
        />
      </div>

      <div className="flex items-end gap-2">
        <div className="flex-1">
          <label htmlFor="report-template" className="block text-xs font-medium text-slate-700">
            Template
          </label>
          <select
            id="report-template"
            value={templateId}
            onChange={(e) => setTemplateId(e.target.value)}
            className={inputClass}
          >
            <option value="">No template</option>
            {templates.map((t) => (
              <option key={t.id} value={t.id}>
                {t.is_builtin ? `${t.name} (Built-in)` : t.name}
              </option>
            ))}
          </select>
        </div>
        <button type="button" onClick={prefill} disabled={!selectedTemplate} className={secondaryButtonClass}>
          Prefill from template
        </button>
      </div>

      <div>
        <div className="flex items-center justify-between gap-2">
          <label htmlFor="report-html" className="block text-xs font-medium text-slate-700">
            HTML
          </label>
          <label className="inline-flex cursor-pointer items-center gap-1 text-xs font-medium text-slate-600 hover:text-slate-900">
            <Upload className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Upload .html file</span>
            <input type="file" accept=".html,.htm,text/html" className="sr-only" onChange={(e) => void handleFile(e)} />
          </label>
        </div>
        <textarea
          id="report-html"
          value={html}
          rows={10}
          spellCheck={false}
          onChange={(e) => setHtml(e.target.value)}
          className={`${inputClass} font-mono text-xs`}
        />
        <p
          data-testid="report-byte-counter"
          className={`mt-1 text-[11px] tabular-nums ${overLimit ? 'font-medium text-red-700' : 'text-slate-500'}`}
        >
          {bytes.toLocaleString('en-US')} / {MAX_REPORT_BYTES.toLocaleString('en-US')} B · 500 KiB max
        </p>
      </div>

      {overLimit && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          Report HTML is {Math.ceil(bytes / 1024).toLocaleString('en-US')} KiB, over the 500 KiB (512,000-byte) limit.
        </p>
      )}
      {shapeInvalid && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800"
        >
          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          The HTML must be a whole document that starts with an html element and ends with a closing html tag.
        </p>
      )}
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
          Save
        </button>
      </div>
    </form>
  );
}
