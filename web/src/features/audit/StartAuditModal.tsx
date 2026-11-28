import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Info, Loader2, Play, X } from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import { startAudit, type AuditCapabilities, type LighthouseStrategy } from '../../lib/api';
import { CrawlerCredentialsPanel } from './CrawlerCredentialsPanel';

const MIN_MAX_PAGES = 10;
const MAX_MAX_PAGES = 10000;
const MAX_EXCLUDE_PATHS = 20;
const MAX_EXCLUDE_PATH_LENGTH = 200;

export interface ExcludePathsValidation {
  patterns: string[];
  error: string | null;
}

function hasWhitespaceOrControl(pattern: string): boolean {
  for (const ch of pattern) {
    const cp = ch.codePointAt(0) ?? 0;
    if (cp <= 0x1f || cp === 0x7f || /\s/u.test(ch)) {
      return true;
    }
  }
  return false;
}

export function validateExcludePathsText(raw: string): ExcludePathsValidation {
  const lines = raw.split(/\r?\n/);
  const patterns: string[] = [];
  for (const line of lines) {
    const trimmed = line.trim();
    if (trimmed) {
      patterns.push(trimmed);
    }
  }

  if (patterns.length > MAX_EXCLUDE_PATHS) {
    return {
      patterns,
      error: `You can exclude at most ${MAX_EXCLUDE_PATHS} paths.`,
    };
  }

  for (const pattern of patterns) {
    if (Array.from(pattern).length > MAX_EXCLUDE_PATH_LENGTH) {
      return {
        patterns,
        error: `Each excluded path can be at most ${MAX_EXCLUDE_PATH_LENGTH} characters.`,
      };
    }
    if (!pattern.startsWith('/') && !pattern.startsWith('*')) {
      return {
        patterns,
        error: `Excluded path "${pattern}" must start with / or *.`,
      };
    }
    if (hasWhitespaceOrControl(pattern)) {
      return {
        patterns,
        error: `Excluded path "${pattern}" cannot contain whitespace.`,
      };
    }
  }

  return { patterns, error: null };
}

function hostFromUrl(rawUrl: string): string {
  const trimmed = rawUrl.trim();
  if (!trimmed) {
    return '';
  }
  try {
    return new URL(trimmed.includes('://') ? trimmed : `https://${trimmed}`).hostname;
  } catch {
    return '';
  }
}

export interface StartAuditModalProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  projectId: string;
  defaultStartUrl?: string;
  capabilities?: AuditCapabilities;
  onStarted: (auditId: string) => void;
}

export function StartAuditModal({
  open,
  onOpenChange,
  projectId,
  defaultStartUrl = '',
  capabilities,
  onStarted,
}: StartAuditModalProps) {
  const queryClient = useQueryClient();

  const [startUrl, setStartUrl] = useState(defaultStartUrl);
  const [maxPagesText, setMaxPagesText] = useState('50');
  const [includeLighthouse, setIncludeLighthouse] = useState(false);
  const [renderJavaScript, setRenderJavaScript] = useState(false);
  const [excludePathsText, setExcludePathsText] = useState('');
  const [submitError, setSubmitError] = useState<string | null>(null);

  const canRunLighthouse = capabilities?.canRunLighthouse === true;
  const canRenderJavaScript = capabilities?.canRenderJavaScript === true;
  const canStoreCrawlerAccess = capabilities?.canStoreCrawlerAccess === true;

  const wasOpenRef = useRef(false);
  const startUrlTouchedRef = useRef(false);

  useEffect(() => {
    const wasOpen = wasOpenRef.current;
    wasOpenRef.current = open;
    if (open && !wasOpen) {
      startUrlTouchedRef.current = false;
      setStartUrl(defaultStartUrl);
      setMaxPagesText('50');
      setIncludeLighthouse(canRunLighthouse);
      setRenderJavaScript(false);
      setExcludePathsText('');
      setSubmitError(null);
      return;
    }
    if (!open) {
      startUrlTouchedRef.current = false;
      return;
    }
    if (!startUrlTouchedRef.current && defaultStartUrl) {
      setStartUrl((current) => (current.trim() === '' ? defaultStartUrl : current));
    }
  }, [open, defaultStartUrl, canRunLighthouse]);

  const excludeValidation = useMemo(
    () => validateExcludePathsText(excludePathsText),
    [excludePathsText],
  );

  const maxPagesError = useMemo(() => {
    const parsed = Number(maxPagesText.trim());
    if (!Number.isInteger(parsed) || parsed < MIN_MAX_PAGES || parsed > MAX_MAX_PAGES) {
      return `Max pages must be an integer between ${MIN_MAX_PAGES} and ${MAX_MAX_PAGES.toLocaleString('en-US')}.`;
    }
    return null;
  }, [maxPagesText]);

  const startMutation = useMutation({
    mutationFn: () => {
      const trimmedUrl = startUrl.trim();
      const parsedMaxPages = Number(maxPagesText.trim());
      const lighthouseStrategy: LighthouseStrategy =
        canRunLighthouse && includeLighthouse ? 'auto' : 'none';

      return startAudit(projectId, {
        startUrl: trimmedUrl,
        maxPages: parsedMaxPages,
        lighthouseStrategy,
        renderJavaScript: canRenderJavaScript && renderJavaScript,
        excludePaths: excludeValidation.patterns,
      });
    },
    onSuccess: (res) => {
      setSubmitError(null);
      void queryClient.invalidateQueries({ queryKey: ['audits', projectId] });
      void queryClient.invalidateQueries({ queryKey: ['jobs'] });
      onOpenChange(false);
      onStarted(res.auditId);
    },
    onError: (error) => {
      setSubmitError(error instanceof Error ? error.message : 'Unable to start site audit.');
    },
  });

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedUrl = startUrl.trim();
    if (!trimmedUrl) {
      setSubmitError('Start URL is required.');
      return;
    }
    if (maxPagesError) {
      setSubmitError(maxPagesError);
      return;
    }
    if (excludeValidation.error) {
      setSubmitError(excludeValidation.error);
      return;
    }
    setSubmitError(null);
    startMutation.mutate();
  }

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[90vh] w-full max-w-lg -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
          <div className="flex items-start justify-between gap-4">
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Start Site Audit
              </Dialog.Title>
              <Dialog.Description className="mt-1 text-sm text-slate-600">
                Crawl your site with Quasarank-Audit and check all 33 technical SEO rules.
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <button
                type="button"
                aria-label="Close start audit dialog"
                className="rounded-lg p-1 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </button>
            </Dialog.Close>
          </div>

          <form onSubmit={handleSubmit} className="mt-5 space-y-4">
            <div>
              <label
                htmlFor="start-audit-url"
                className="block text-sm font-medium text-slate-700"
              >
                Start URL
              </label>
              <input
                id="start-audit-url"
                type="text"
                required
                value={startUrl}
                onChange={(event) => {
                  startUrlTouchedRef.current = true;
                  setStartUrl(event.target.value);
                }}
                placeholder="https://example.com"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
            </div>

            <div>
              <label
                htmlFor="start-audit-max-pages"
                className="block text-sm font-medium text-slate-700"
              >
                Max Pages
              </label>
              <input
                id="start-audit-max-pages"
                type="number"
                min={MIN_MAX_PAGES}
                max={MAX_MAX_PAGES}
                step={1}
                value={maxPagesText}
                onChange={(event) => setMaxPagesText(event.target.value)}
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
              />
              <p className="mt-1 text-xs text-slate-500">
                Between {MIN_MAX_PAGES} and {MAX_MAX_PAGES.toLocaleString('en-US')} pages (default
                50).
              </p>
              {maxPagesError && (
                <p role="alert" className="mt-1 text-xs font-medium text-red-600">
                  {maxPagesError}
                </p>
              )}
            </div>

            <div className="space-y-3 rounded-lg border border-slate-200 bg-slate-50 p-3.5">
              <label
                htmlFor="start-audit-lighthouse"
                className="flex items-start gap-2.5 text-sm text-slate-700"
              >
                <input
                  id="start-audit-lighthouse"
                  type="checkbox"
                  role="switch"
                  aria-checked={canRunLighthouse && includeLighthouse}
                  checked={canRunLighthouse && includeLighthouse}
                  disabled={!canRunLighthouse}
                  onChange={(event) => setIncludeLighthouse(event.target.checked)}
                  className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 disabled:cursor-not-allowed disabled:opacity-50"
                />
                <span>
                  <span className="font-medium text-slate-900">Include Lighthouse</span>
                  <span className="mt-0.5 flex items-center gap-1 text-xs text-slate-500">
                    <Info className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                    <span>
                      {canRunLighthouse
                        ? `Enabled via ${capabilities?.lighthouseProvider ?? 'auto'} provider (template-sampled Mobile & Desktop).`
                        : `Lighthouse unavailable (provider: ${capabilities?.lighthouseProvider ?? 'none'}). Phase 3 will be skipped cleanly.`}
                    </span>
                  </span>
                </span>
              </label>

              <label
                htmlFor="start-audit-render-js"
                className="flex items-start gap-2.5 border-t border-slate-200 pt-3 text-sm text-slate-700"
              >
                <input
                  id="start-audit-render-js"
                  type="checkbox"
                  role="switch"
                  aria-checked={canRenderJavaScript && renderJavaScript}
                  checked={canRenderJavaScript && renderJavaScript}
                  disabled={!canRenderJavaScript}
                  onChange={(event) => setRenderJavaScript(event.target.checked)}
                  className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 disabled:cursor-not-allowed disabled:opacity-50"
                />
                <span>
                  <span className="font-medium text-slate-900">Render JavaScript</span>
                  <span className="mt-0.5 flex items-center gap-1 text-xs text-slate-500">
                    <Info className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                    <span>
                      {canRenderJavaScript
                        ? 'Renders pages via the configured data.js_renderer provider.'
                        : 'Unavailable while data.js_renderer slot is configured as stub. Configure a renderer in ~/.config/quasarank/.env to enable.'}
                    </span>
                  </span>
                </span>
              </label>
            </div>

            <div>
              <label
                htmlFor="start-audit-exclude-paths"
                className="block text-sm font-medium text-slate-700"
              >
                Exclude Paths <span className="font-normal text-slate-400">(optional)</span>
              </label>
              <textarea
                id="start-audit-exclude-paths"
                rows={4}
                value={excludePathsText}
                onChange={(event) => setExcludePathsText(event.target.value)}
                placeholder={'/admin/*\n*.pdf$'}
                className={[
                  'mt-1.5 block w-full rounded-lg border px-3 py-2 font-mono text-xs text-slate-900 shadow-xs focus:outline-none',
                  excludeValidation.error
                    ? 'border-red-400 focus:border-red-600'
                    : 'border-slate-300 focus:border-slate-900',
                ].join(' ')}
              />
              <p className="mt-1 text-xs text-slate-500">
                One pattern per line (up to 20 patterns, max 200 chars each). Start with{' '}
                <code className="font-mono">/</code> or <code className="font-mono">*</code>, no
                whitespace. Optional trailing <code className="font-mono">$</code> anchors the end.
              </p>
              {excludeValidation.error && (
                <p
                  role="alert"
                  data-testid="exclude-paths-error"
                  className="mt-1.5 flex items-start gap-1.5 text-xs font-medium text-red-600"
                >
                  <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                  <span>{excludeValidation.error}</span>
                </p>
              )}
            </div>

            {canStoreCrawlerAccess && (
              <div data-testid="crawler-credentials-slot">
                <CrawlerCredentialsPanel
                  projectId={projectId}
                  defaultHost={hostFromUrl(defaultStartUrl)}
                />
              </div>
            )}

            {submitError && (
              <div
                role="alert"
                className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{submitError}</span>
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
                disabled={
                  startMutation.isPending ||
                  Boolean(excludeValidation.error) ||
                  Boolean(maxPagesError)
                }
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
              >
                {startMutation.isPending ? (
                  <>
                    <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
                    <span>Starting...</span>
                  </>
                ) : (
                  <>
                    <Play className="h-4 w-4" aria-hidden="true" />
                    <span>Run Audit</span>
                  </>
                )}
              </button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
