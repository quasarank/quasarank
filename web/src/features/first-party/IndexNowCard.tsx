import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  ChevronDown,
  ChevronRight,
  Download,
  KeyRound,
  Loader2,
  RefreshCw,
  Send,
} from 'lucide-react';
import { useId, useState } from 'react';
import { useWorkspace } from '../../components/AppShell';
import {
  ensureIndexNowKey,
  errorText,
  getIndexNowKey,
  indexNowSubmitAllowed,
  verifyIndexNow,
  type IndexNowHostVerification,
  type IndexNowKey,
  type IndexNowVerificationState,
  type IndexNowVerify,
} from './api';

const STATE_BADGES: Record<IndexNowVerificationState, { label: string; className: string }> = {
  found: { label: 'Found', className: 'border-emerald-200 bg-emerald-50 text-emerald-700' },
  missing: { label: 'Missing', className: 'border-red-200 bg-red-50 text-red-700' },
  wrong_content: { label: 'Wrong content', className: 'border-red-200 bg-red-50 text-red-700' },
  moved: { label: 'Moved', className: 'border-amber-200 bg-amber-50 text-amber-800' },
  redirects: { label: 'Redirects', className: 'border-amber-200 bg-amber-50 text-amber-800' },
  unreachable: { label: 'Unreachable', className: 'border-red-200 bg-red-50 text-red-700' },
  unknown: { label: 'Unknown', className: 'border-slate-200 bg-slate-100 text-slate-700' },
};

const secondaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50';
const primaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white shadow-xs hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50';

function apexOrWwwSibling(host: string): string {
  const lower = host.toLowerCase();
  return lower.startsWith('www.') ? lower.slice(4) : `www.${lower}`;
}

/**
 * The hosts worth showing (Spec 6.2): VerifyProject probes only the apex and
 * www hosts, so a moved host whose apex/www sibling is found just redirects to
 * the verified host and is hidden. Every other host stays visible.
 */
function visibleIndexNowHosts(
  hosts: IndexNowHostVerification[],
): IndexNowHostVerification[] {
  const states = new Map(hosts.map((host) => [host.host.toLowerCase(), host.status]));
  return hosts.filter(
    (host) => host.status !== 'moved' || states.get(apexOrWwwSibling(host.host)) !== 'found',
  );
}

function downloadKeyFile(key: string): void {
  if (typeof URL.createObjectURL !== 'function') {
    return;
  }
  const blob = new Blob([key], { type: 'text/plain;charset=utf-8' });
  const objectUrl = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = objectUrl;
  anchor.download = `${key}.txt`;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  if (typeof URL.revokeObjectURL === 'function') {
    URL.revokeObjectURL(objectUrl);
  }
}

export function IndexNowStateBadge({ state }: { state: IndexNowVerificationState }) {
  const badge = STATE_BADGES[state];
  return (
    <span
      data-testid="indexnow-state-badge"
      data-state={state}
      className={`inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-semibold ${badge.className}`}
    >
      {badge.label}
    </span>
  );
}

function HostingInstructions({ domain, keyValue }: { domain: string; keyValue: string }) {
  const keyFile = `${keyValue}.txt`;
  return (
    <ol className="list-decimal space-y-1.5 pl-5 text-xs text-slate-700">
      <li>
        Download <span className="font-mono">{keyFile}</span>. It contains only the key, with no
        other text.
      </li>
      <li>
        Upload it to the root folder your web server serves for{' '}
        <span className="font-mono">{domain}</span>, so it is reachable at{' '}
        <span className="font-mono break-all">
          https://{domain}/{keyFile}
        </span>
        . If <span className="font-mono">www.{domain}</span> serves its own files, place the same
        file there too.
      </li>
      <li>
        Serve it directly with HTTP 200 and the key as the whole body. Do not redirect it to
        another host or path, and do not put it behind a login or challenge page.
      </li>
      <li>Check the key file below. Hosts marked Found or Unknown can be submitted.</li>
    </ol>
  );
}

/** The one query key for a project's IndexNow key (GET .../indexnow). */
export function indexNowKeyQueryKey(projectId: string) {
  return ['indexnow-key', projectId] as const;
}

interface IndexNowCardProps {
  projectId: string;
}

export function IndexNowCard({ projectId }: IndexNowCardProps) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const headingId = useId();
  const instructionsId = useId();
  const [verification, setVerification] = useState<IndexNowVerify | null>(null);
  const [instructionsOpen, setInstructionsOpen] = useState(true);

  const keyQueryKey = indexNowKeyQueryKey(projectId);
  const keyQuery = useQuery({
    queryKey: keyQueryKey,
    queryFn: () => getIndexNowKey(projectId),
    enabled: isAuthenticated && projectId.length > 0,
    retry: false,
  });

  const createMutation = useMutation({
    mutationFn: () => ensureIndexNowKey(projectId),
    onSuccess: (data) => {
      queryClient.setQueryData<IndexNowKey>(keyQueryKey, { domain: data.domain, key: data.key });
      setVerification(null);
      setInstructionsOpen(true);
    },
  });

  const verifyMutation = useMutation({
    mutationFn: () => verifyIndexNow(projectId),
    onSuccess: (data) => {
      setVerification(data);
      const shown = visibleIndexNowHosts(data.hosts);
      const allFound = shown.length > 0 && shown.every((host) => host.status === 'found');
      setInstructionsOpen(!allFound);
    },
  });

  const keyInfo = keyQuery.data;
  const keyValue = keyInfo?.key ?? null;
  const verifying = verifyMutation.isPending;

  return (
    <section
      aria-labelledby={headingId}
      className="space-y-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
    >
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <Send className="h-4 w-4 text-slate-700" aria-hidden="true" />
            <h2 id={headingId} className="text-sm font-semibold text-slate-900">
              IndexNow
            </h2>
          </div>
          <p className="mt-1 text-xs text-slate-600">
            Tell participating search engines when pages change. IndexNow needs a key file at the
            root of each host you submit.
          </p>
        </div>
      </header>

      {keyQuery.isPending && isAuthenticated && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading IndexNow key...
        </p>
      )}

      {keyQuery.isError && (
        <div
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(keyQuery.error)}</span>
        </div>
      )}

      {keyInfo && keyValue === null && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed border-slate-300 px-4 py-3">
          <p className="text-xs text-slate-600">
            No IndexNow key yet for <span className="font-mono">{keyInfo.domain}</span>.
          </p>
          <button
            type="button"
            onClick={() => createMutation.mutate()}
            disabled={createMutation.isPending}
            className={primaryButtonClass}
          >
            {createMutation.isPending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <KeyRound className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Create key</span>
          </button>
        </div>
      )}

      {createMutation.isError && (
        <p role="alert" className="text-xs text-red-700">
          {errorText(createMutation.error)}
        </p>
      )}

      {keyInfo && keyValue !== null && (
        <div className="space-y-4">
          <dl className="grid gap-3 text-xs sm:grid-cols-[auto_1fr]">
            <dt className="font-medium text-slate-500">Domain</dt>
            <dd className="font-mono text-slate-900">{keyInfo.domain}</dd>
            <dt className="font-medium text-slate-500">Key</dt>
            <dd className="font-mono break-all text-slate-900">{keyValue}</dd>
          </dl>

          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => downloadKeyFile(keyValue)}
              className={secondaryButtonClass}
            >
              <Download className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Download {keyValue}.txt</span>
            </button>
            <button
              type="button"
              onClick={() => verifyMutation.mutate()}
              disabled={verifying}
              className={primaryButtonClass}
            >
              {verifying ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
              ) : (
                <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Check key file</span>
            </button>
          </div>

          <div className="rounded-lg border border-slate-200">
            <button
              type="button"
              aria-expanded={instructionsOpen}
              aria-controls={instructionsId}
              onClick={() => setInstructionsOpen((open) => !open)}
              className="flex w-full items-center gap-1.5 px-3 py-2 text-left text-xs font-semibold text-slate-700 hover:bg-slate-50"
            >
              {instructionsOpen ? (
                <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
              ) : (
                <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              <span>Hosting instructions</span>
            </button>
            {instructionsOpen && (
              <div id={instructionsId} className="border-t border-slate-200 px-3 py-3">
                <HostingInstructions domain={keyInfo.domain} keyValue={keyValue} />
              </div>
            )}
          </div>

          {verifyMutation.isError && (
            <p role="alert" className="text-xs text-red-700">
              {errorText(verifyMutation.error)}
            </p>
          )}

          {verification && (
            <ul
              aria-label="Key file checks"
              className="divide-y divide-slate-100 rounded-lg border border-slate-200"
            >
              {visibleIndexNowHosts(verification.hosts).map((host) => (
                <li
                  key={host.host}
                  className="flex flex-wrap items-start justify-between gap-3 px-3 py-2.5"
                >
                  <div className="min-w-0 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-mono text-xs font-semibold text-slate-900">
                        {host.host}
                      </span>
                      <IndexNowStateBadge state={host.status} />
                      <span className="text-[11px] text-slate-500">
                        {indexNowSubmitAllowed(host.status)
                          ? 'Submission allowed'
                          : 'Submission blocked'}
                      </span>
                    </div>
                    <p className="font-mono text-[11px] break-all text-slate-500">{host.url}</p>
                    {host.remediation && (
                      <p className="text-xs text-slate-700">{host.remediation}</p>
                    )}
                  </div>
                  <button
                    type="button"
                    onClick={() => verifyMutation.mutate()}
                    disabled={verifying}
                    className={secondaryButtonClass}
                  >
                    Check Again
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
    </section>
  );
}
