import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Loader2, Send } from 'lucide-react';
import { useId, useState, type FormEvent } from 'react';
import {
  INDEXNOW_VERIFICATION_STATES,
  MAX_INDEXNOW_SUBMIT_URLS,
  errorText,
  submitIndexNow,
  type IndexNowSubmit,
  type IndexNowVerificationState,
} from './api';
import { IndexNowCard, IndexNowStateBadge, indexNowKeyQueryKey } from './IndexNowCard';
import { cardClass, parseUrlLines, plural, primaryButtonClass } from './format';

function isVerificationState(value: string): value is IndexNowVerificationState {
  return (INDEXNOW_VERIFICATION_STATES as readonly string[]).includes(value);
}

/** One-line outcome: submitted URLs, failed hosts and skipped URLs. */
function summarizeIndexNowSubmit(result: IndexNowSubmit): string {
  const submittedHosts = result.hosts.filter((host) => host.status === 'submitted');
  const submittedUrls = submittedHosts.reduce((sum, host) => sum + host.url_count, 0);
  const failedHosts = result.hosts.length - submittedHosts.length;
  const parts = [
    `${plural(submittedUrls, 'URL')} submitted across ${plural(submittedHosts.length, 'host')}`,
  ];
  if (failedHosts > 0) {
    parts.push(`${plural(failedHosts, 'host')} failed`);
  }
  if (result.skipped.length > 0) {
    parts.push(`${plural(result.skipped.length, 'URL')} skipped`);
  }
  return `${parts.join('. ')}.`;
}

function SubmitResult({ result }: { result: IndexNowSubmit }) {
  const failed = result.hosts.some((host) => host.status !== 'submitted');
  return (
    <div className="space-y-3">
      <p
        role="status"
        data-testid="indexnow-submit-summary"
        className={[
          'rounded-lg border px-3 py-2 text-xs',
          failed || result.skipped.length > 0
            ? 'border-amber-300 bg-amber-50 text-amber-900'
            : 'border-emerald-200 bg-emerald-50 text-emerald-900',
        ].join(' ')}
      >
        {summarizeIndexNowSubmit(result)}
        {result.key_created && ' A new IndexNow key was created: host its key file before resubmitting.'}
      </p>
      {result.hosts.length > 0 && (
        <ul aria-label="Per-host results" className="divide-y divide-slate-100 rounded-lg border border-slate-200">
          {result.hosts.map((host) => (
            <li key={host.host} className="space-y-1 px-3 py-2.5">
              <div className="flex flex-wrap items-center gap-2 text-xs">
                <span className="font-mono font-semibold text-slate-900">{host.host}</span>
                <span
                  className={[
                    'inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-semibold',
                    host.status === 'submitted'
                      ? 'border-emerald-200 bg-emerald-50 text-emerald-700'
                      : 'border-red-200 bg-red-50 text-red-700',
                  ].join(' ')}
                >
                  {host.status}
                </span>
                {isVerificationState(host.key_file_status) ? (
                  <IndexNowStateBadge state={host.key_file_status} />
                ) : (
                  <span className="font-mono text-[11px] text-slate-500">{host.key_file_status}</span>
                )}
                <span className="text-[11px] text-slate-500">{plural(host.url_count, 'URL')}</span>
                {host.engine && (
                  <span className="text-[11px] text-slate-500">
                    engine <span className="font-mono">{host.engine}</span>
                  </span>
                )}
                {host.http_status !== undefined && (
                  <span className="text-[11px] text-slate-500">HTTP {host.http_status}</span>
                )}
              </div>
              {host.message && <p className="text-xs text-slate-700">{host.message}</p>}
            </li>
          ))}
        </ul>
      )}
      {result.skipped.length > 0 && (
        <div className="space-y-1">
          <h3 className="text-[11px] font-medium tracking-wider text-slate-500 uppercase">Skipped</h3>
          <ul aria-label="Skipped URLs" className="divide-y divide-slate-100 rounded-lg border border-slate-200">
            {result.skipped.map((item, index) => (
              <li key={`${item.url}-${index}`} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
                <span className="font-mono text-[11px] break-all text-slate-700">{item.url}</span>
                <span className="font-mono text-[11px] text-slate-500">{item.reason}</span>
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

function IndexNowSubmitPanel({ projectId }: { projectId: string }) {
  const textareaId = useId();
  const queryClient = useQueryClient();
  const [text, setText] = useState('');
  const urls = parseUrlLines(text);
  const overLimit = urls.length > MAX_INDEXNOW_SUBMIT_URLS;

  const submit = useMutation({
    mutationFn: (list: string[]) => submitIndexNow(projectId, list),
    onSuccess: (data) => {
      if (data.key_created) {
        void queryClient.invalidateQueries({ queryKey: indexNowKeyQueryKey(projectId) });
      }
    },
  });

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (urls.length === 0 || overLimit) {
      return;
    }
    submit.mutate(urls);
  }

  return (
    <section aria-labelledby={`${textareaId}-heading`} className={`${cardClass} space-y-4`}>
      <header>
        <div className="flex items-center gap-2">
          <Send className="h-4 w-4 text-slate-700" aria-hidden="true" />
          <h2 id={`${textareaId}-heading`} className="text-sm font-semibold text-slate-900">
            Submit URLs
          </h2>
        </div>
        <p className="mt-1 text-xs text-slate-600">
          URLs are grouped by host. Only hosts whose key file checks as Found or Unknown are sent;
          URLs outside the project domain are skipped.
        </p>
      </header>
      <form onSubmit={handleSubmit} className="space-y-3">
        <div className="space-y-1">
          <label htmlFor={textareaId} className="text-xs font-medium text-slate-700">
            URLs to submit (one per line)
          </label>
          <textarea
            id={textareaId}
            value={text}
            onChange={(event) => setText(event.target.value)}
            rows={6}
            spellCheck={false}
            placeholder="https://www.example.com/changelog"
            className="w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-xs text-slate-900 focus:border-slate-500 focus:outline-none"
          />
          <p className={`text-[11px] ${overLimit ? 'font-semibold text-red-700' : 'text-slate-500'}`}>
            {urls.length.toLocaleString('en-US')} / {MAX_INDEXNOW_SUBMIT_URLS.toLocaleString('en-US')} URLs
          </p>
        </div>
        <button
          type="submit"
          disabled={urls.length === 0 || overLimit || submit.isPending}
          className={primaryButtonClass}
        >
          {submit.isPending ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          ) : (
            <Send className="h-3.5 w-3.5" aria-hidden="true" />
          )}
          <span>Submit to IndexNow</span>
        </button>
      </form>
      {submit.isError && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(submit.error)}</span>
        </div>
      )}
      {submit.data && <SubmitResult result={submit.data} />}
    </section>
  );
}

interface IndexNowTabProps {
  projectId: string;
}

/** Key setup and verification (IndexNowCard) followed by URL submission. */
export function IndexNowTab({ projectId }: IndexNowTabProps) {
  return (
    <div className="space-y-4">
      <IndexNowCard projectId={projectId} />
      <IndexNowSubmitPanel projectId={projectId} />
    </div>
  );
}
