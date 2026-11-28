import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Check, KeyRound, Loader2, Save, ShieldAlert, Trash2 } from 'lucide-react';
import { useEffect, useId, useRef, useState, type KeyboardEvent } from 'react';
import {
  CrawlerCredentialProblemError,
  UnauthorizedError,
  deleteCrawlerCredential,
  listCrawlerCredentials,
  putCrawlerCredential,
  type CrawlerCredentialProblem,
  type CrawlerCredentialSummary,
  type PutCrawlerCredentialInput,
} from '../../lib/api';

export interface CrawlerCredentialsPanelProps {
  projectId: string;
  defaultHost?: string;
}

// Rows saved before the cookie-only change keep their old provider value; they are shown under a
// neutral label (the raw provider is never rendered) and can only be deleted.
function providerBadge(provider: string): { label: string; className: string } {
  if (provider === 'cookie') {
    return { label: 'Custom Cookie', className: 'bg-sky-50 text-sky-700 ring-sky-600/20' };
  }
  return {
    label: 'Legacy (unsupported)',
    className: 'bg-slate-100 text-slate-600 ring-slate-500/20',
  };
}

const INPUT_CLASS =
  'mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none';

function isoDate(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return date.toISOString().slice(0, 10);
}

function expiryBadge(expiresAt: string | null): { label: string; className: string } {
  if (!expiresAt) {
    return { label: 'No expiry', className: 'bg-slate-100 text-slate-600 ring-slate-500/20' };
  }
  const expiresMs = Date.parse(expiresAt);
  if (!Number.isNaN(expiresMs) && expiresMs <= Date.now()) {
    return {
      label: `Expired ${isoDate(expiresAt)}`,
      className: 'bg-red-50 text-red-700 ring-red-600/20',
    };
  }
  return {
    label: `Expires ${isoDate(expiresAt)}`,
    className: 'bg-amber-50 text-amber-800 ring-amber-600/20',
  };
}

function describeProblem(problem: CrawlerCredentialProblem): { title: string; hint: string } {
  switch (problem.reason) {
    case 'expired':
      return {
        title: `The credential for ${problem.host} has already expired`,
        hint: 'Sign in to the site again, copy a fresh Cookie header, and save it with a future expiry or none.',
      };
  }
}

function hostFromDefault(defaultHost: string | undefined): string {
  return (defaultHost ?? '').trim();
}

export function CrawlerCredentialsPanel({ projectId, defaultHost }: CrawlerCredentialsPanelProps) {
  const queryClient = useQueryClient();
  const idPrefix = useId();
  const queryKey = ['crawler-credentials', projectId] as const;

  const [host, setHost] = useState(() => hostFromDefault(defaultHost));
  const [secretPayload, setSecretPayload] = useState('');
  const [expiresAtLocal, setExpiresAtLocal] = useState('');
  const [problem, setProblem] = useState<CrawlerCredentialProblem | null>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [successMessage, setSuccessMessage] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);

  const hostTouchedRef = useRef(false);

  useEffect(() => {
    if (!hostTouchedRef.current) {
      setHost(hostFromDefault(defaultHost));
    }
  }, [defaultHost]);

  const credentialsQuery = useQuery({
    queryKey,
    queryFn: () => listCrawlerCredentials(projectId),
    enabled: projectId.length > 0,
    retry: false,
  });

  function clearSecretDrafts() {
    setSecretPayload('');
    setExpiresAtLocal('');
  }

  const saveMutation = useMutation({
    mutationFn: (input: PutCrawlerCredentialInput) => putCrawlerCredential(projectId, input),
    onSuccess: (saved: CrawlerCredentialSummary) => {
      clearSecretDrafts();
      setProblem(null);
      setFormError(null);
      setSuccessMessage(`Saved crawler credential for ${saved.host}.`);
      void queryClient.invalidateQueries({ queryKey });
    },
    onError: (error) => {
      setSuccessMessage(null);
      if (error instanceof CrawlerCredentialProblemError) {
        setFormError(null);
        setProblem(error.problem);
        return;
      }
      setProblem(null);
      if (error instanceof UnauthorizedError) {
        setFormError('Session expired. Unlock the workspace and try again.');
        return;
      }
      setFormError(error instanceof Error ? error.message : 'Unable to save crawler credential.');
    },
  });

  const deleteMutation = useMutation({
    mutationFn: (credentialId: string) => deleteCrawlerCredential(projectId, credentialId),
    onSuccess: () => {
      setDeleteError(null);
      void queryClient.invalidateQueries({ queryKey });
    },
    onError: (error) => {
      setDeleteError(
        error instanceof Error ? error.message : 'Unable to delete crawler credential.',
      );
    },
  });

  function buildInput(): PutCrawlerCredentialInput | string {
    const trimmedHost = host.trim();
    if (!trimmedHost) {
      return 'Host is required.';
    }
    if (secretPayload.length === 0) {
      return 'Cookie header value is required.';
    }
    const input: PutCrawlerCredentialInput = {
      host: trimmedHost,
      provider: 'cookie',
      secretPayload,
    };
    if (expiresAtLocal) {
      const parsed = new Date(expiresAtLocal);
      if (Number.isNaN(parsed.getTime())) {
        return 'Expiry must be a valid date and time.';
      }
      input.expiresAt = parsed.toISOString();
    }
    return input;
  }

  function handleSave() {
    if (saveMutation.isPending) {
      return;
    }
    setSuccessMessage(null);
    const input = buildInput();
    if (typeof input === 'string') {
      setProblem(null);
      setFormError(input);
      return;
    }
    setFormError(null);
    setProblem(null);
    saveMutation.mutate(input);
  }

  // The panel is embedded inside StartAuditModal's <form>; Enter inside a credential field must
  // save the credential instead of implicitly submitting (and starting) the site audit.
  function handleFieldKeyDown(event: KeyboardEvent<HTMLElement>) {
    if (event.key === 'Enter' && event.target instanceof HTMLInputElement) {
      event.preventDefault();
      handleSave();
    }
  }

  const credentials = credentialsQuery.data?.credentials ?? [];
  const loadError =
    credentialsQuery.isError && !(credentialsQuery.error instanceof UnauthorizedError)
      ? credentialsQuery.error instanceof Error
        ? credentialsQuery.error.message
        : 'Unable to load crawler credentials.'
      : null;
  const problemCopy = problem ? describeProblem(problem) : null;

  const hostId = `${idPrefix}-host`;
  const secretId = `${idPrefix}-secret`;
  const expiresId = `${idPrefix}-expires`;

  return (
    <section
      data-testid="crawler-credentials-panel"
      aria-labelledby={`${idPrefix}-title`}
      className="space-y-3 rounded-lg border border-slate-200 bg-white p-3.5"
    >
      <div className="flex items-start gap-2">
        <KeyRound className="mt-0.5 h-4 w-4 shrink-0 text-slate-500" aria-hidden="true" />
        <div>
          <h3 id={`${idPrefix}-title`} className="text-sm font-semibold text-slate-900">
            Crawler Access Credentials
          </h3>
          <p className="mt-0.5 text-xs text-slate-500">
            Per-host cookie access for staging environments, gated B2B documentation, or
            bot-protected sites. Secrets are encrypted at rest, replayed only over HTTPS to the
            exact host, and never shown again.
          </p>
        </div>
      </div>

      {credentialsQuery.isLoading ? (
        <div className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          <span>Loading saved credentials...</span>
        </div>
      ) : loadError ? (
        <p role="alert" className="text-xs font-medium text-red-600">
          {loadError}
        </p>
      ) : credentials.length === 0 ? (
        <p className="text-xs text-slate-500">No crawler credentials saved for this project.</p>
      ) : (
        <ul aria-label="Saved crawler credentials" className="divide-y divide-slate-100">
          {credentials.map((credential) => {
            const expiry = expiryBadge(credential.expiresAt);
            const badge = providerBadge(credential.provider);
            return (
              <li
                key={credential.id}
                data-testid={`crawler-credential-${credential.id}`}
                className="flex flex-wrap items-center justify-between gap-2 py-2"
              >
                <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                  <span className="truncate font-mono text-xs text-slate-900">
                    {credential.host}
                  </span>
                  <span
                    className={`inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium ring-1 ring-inset ${badge.className}`}
                  >
                    {badge.label}
                  </span>
                  <span
                    className={`inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium ring-1 ring-inset ${expiry.className}`}
                  >
                    {expiry.label}
                  </span>
                </div>
                <button
                  type="button"
                  aria-label={`Delete crawler credential for ${credential.host}`}
                  disabled={deleteMutation.isPending}
                  onClick={() => deleteMutation.mutate(credential.id)}
                  className="inline-flex shrink-0 items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2 py-1 text-xs font-medium text-red-700 hover:bg-red-100 disabled:opacity-50"
                >
                  <Trash2 className="h-3 w-3" aria-hidden="true" />
                  <span>Delete</span>
                </button>
              </li>
            );
          })}
        </ul>
      )}

      {deleteError && (
        <p role="alert" className="text-xs font-medium text-red-600">
          {deleteError}
        </p>
      )}

      <div
        role="group"
        aria-label="Add or replace crawler credential"
        onKeyDown={handleFieldKeyDown}
        className="space-y-2.5 border-t border-slate-200 pt-3"
      >
        <div>
          <label htmlFor={hostId} className="block text-xs font-medium text-slate-700">
            Host
          </label>
          <input
            id={hostId}
            type="text"
            autoComplete="off"
            spellCheck={false}
            value={host}
            onChange={(event) => {
              hostTouchedRef.current = true;
              setHost(event.target.value);
            }}
            placeholder="staging.example.com"
            className={`${INPUT_CLASS} font-mono`}
          />
        </div>

        <div className="grid gap-2.5 sm:grid-cols-2">
          <div>
            <label htmlFor={secretId} className="block text-xs font-medium text-slate-700">
              Cookie Header
            </label>
            <input
              id={secretId}
              type="password"
              autoComplete="new-password"
              spellCheck={false}
              value={secretPayload}
              onChange={(event) => setSecretPayload(event.target.value)}
              placeholder="name=value; other=value"
              className={`${INPUT_CLASS} font-mono text-xs`}
            />
          </div>
          <div>
            <label htmlFor={expiresId} className="block text-xs font-medium text-slate-700">
              Expires At (optional)
            </label>
            <input
              id={expiresId}
              type="datetime-local"
              value={expiresAtLocal}
              onChange={(event) => setExpiresAtLocal(event.target.value)}
              className={INPUT_CLASS}
            />
          </div>
        </div>

        {problemCopy && (
          <div
            role="alert"
            data-testid="crawler-credential-problem"
            data-reason={problem?.reason}
            className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <div>
              <p className="font-medium">{problemCopy.title}</p>
              <p className="mt-0.5 text-red-600">{problemCopy.hint}</p>
            </div>
          </div>
        )}

        {formError && (
          <div
            role="alert"
            data-testid="crawler-credential-error"
            className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
          >
            <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <span>{formError}</span>
          </div>
        )}

        {successMessage && (
          <div
            role="status"
            className="flex items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-3 py-2 text-xs text-emerald-800"
          >
            <Check className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <span>{successMessage}</span>
          </div>
        )}

        <div className="flex justify-end">
          <button
            type="button"
            disabled={saveMutation.isPending}
            onClick={handleSave}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-800 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50"
          >
            {saveMutation.isPending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <Save className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>{saveMutation.isPending ? 'Saving...' : 'Save Credential'}</span>
          </button>
        </div>
      </div>
    </section>
  );
}
