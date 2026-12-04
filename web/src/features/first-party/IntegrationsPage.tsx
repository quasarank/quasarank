import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { CheckCircle2, Loader2, Plug, RefreshCw, Search, Unplug } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { Link, Navigate, useParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import {
  GSC_UNVERIFIED_PERMISSION,
  bindGscSite,
  classifyGoogleError,
  disconnectGoogle,
  errorText,
  listGscSites,
  type GscSites,
} from './api';
import { googleAuthLabel } from './format';
import { GA4PropertyCard } from './ga4/GA4PropertyCard';
import { GoogleConnectionBanners, GoogleLinkToast } from './GoogleBanners';
import { IndexNowCard } from './IndexNowCard';
import { useGoogleLinkReturn } from './oauthReturn';
import { useGoogleConnection } from './useGoogleConnection';

const primaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white shadow-xs hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50';
const secondaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50';

function sitesQueryKey(projectId: string) {
  return ['gsc-sites', projectId] as const;
}

interface SitePickerProps {
  sites: GscSites | undefined;
  loading: boolean;
  refreshing: boolean;
  error: unknown;
  binding: boolean;
  bindError: unknown;
  initialChoice: string | null;
  onRefresh: () => void;
  onBind: (siteUrl: string) => void;
  onClose: () => void;
}

function SitePicker({
  sites,
  loading,
  refreshing,
  error,
  binding,
  bindError,
  initialChoice,
  onRefresh,
  onBind,
  onClose,
}: SitePickerProps) {
  const [choice, setChoice] = useState<string>(initialChoice ?? '');

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (choice) {
      onBind(choice);
    }
  }

  return (
    <section
      aria-label="Search Console site picker"
      className="space-y-3 rounded-lg border border-slate-200 bg-slate-50 p-4"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-xs font-semibold text-slate-800">Select a Search Console property</h3>
        <button type="button" onClick={onRefresh} disabled={refreshing} className={secondaryButtonClass}>
          <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
          <span>Refresh list</span>
        </button>
      </div>

      {loading && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading Search Console properties...
        </p>
      )}

      {classifyGoogleError(error) === 'other' && (
        <p role="alert" className="text-xs text-red-700">
          {errorText(error)}
        </p>
      )}

      {sites && sites.sites.length === 0 && (
        <p className="text-xs text-slate-600">
          This Google account has no Search Console properties. Verify your site in Search Console,
          then refresh the list.
        </p>
      )}

      {sites && sites.sites.length > 0 && (
        <form onSubmit={handleSubmit} className="space-y-3">
          <fieldset className="space-y-1.5">
            <legend className="sr-only">Search Console properties</legend>
            {sites.sites.map((site) => {
              const unverified = site.permission_level === GSC_UNVERIFIED_PERMISSION;
              return (
                <label
                  key={site.site_url}
                  className={`flex items-center gap-2 rounded-md border bg-white px-3 py-2 text-xs ${
                    unverified ? 'border-slate-200 text-slate-400' : 'border-slate-300 text-slate-800'
                  }`}
                >
                  <input
                    type="radio"
                    name="gsc-site"
                    value={site.site_url}
                    checked={choice === site.site_url}
                    disabled={unverified}
                    onChange={() => setChoice(site.site_url)}
                  />
                  <span className="font-mono break-all">{site.site_url}</span>
                  <span className="ml-auto text-[11px] text-slate-500">
                    {unverified ? 'Unverified' : site.permission_level}
                  </span>
                </label>
              );
            })}
          </fieldset>
          <div className="flex flex-wrap items-center gap-2">
            <button type="submit" disabled={!choice || binding} className={primaryButtonClass}>
              {binding && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
              <span>Use this site</span>
            </button>
            <button type="button" onClick={onClose} className={secondaryButtonClass}>
              Cancel
            </button>
          </div>
          {classifyGoogleError(bindError) === 'other' && (
            <p role="alert" className="text-xs text-red-700">
              {errorText(bindError)}
            </p>
          )}
        </form>
      )}
    </section>
  );
}

interface IntegrationsWorkbenchProps {
  projectId: string;
}

function IntegrationsWorkbench({ projectId }: IntegrationsWorkbenchProps) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const linkReturn = useGoogleLinkReturn(projectId);
  const [pickerRequested, setPickerRequested] = useState(linkReturn.openSitePicker);
  const [boundSiteUrl, setBoundSiteUrl] = useState<string | null>(null);

  const connection = useGoogleConnection(projectId, 'gsc', {
    returnPath: `/projects/${projectId}/integrations`,
    openSitePickerWhenUnbound: true,
  });
  const { statusQuery, status, gsc, refreshStatus, connect } = connection;

  const pickerOpen = pickerRequested && gsc?.connected === true;

  const sitesQuery = useQuery({
    queryKey: sitesQueryKey(projectId),
    queryFn: () => listGscSites(projectId),
    enabled: isAuthenticated && pickerOpen,
    retry: false,
  });

  // Refresh list bypasses the server's site-list cache once per click. It
  // refetches the same cached query, so a later open is a plain read again.
  function refreshSiteList() {
    queryClient
      .fetchQuery({
        queryKey: sitesQueryKey(projectId),
        queryFn: () => listGscSites(projectId, { refresh: true }),
        staleTime: 0,
      })
      .catch(() => undefined);
  }

  const bindMutation = useMutation({
    mutationFn: (siteUrl: string) => bindGscSite(projectId, siteUrl),
    onSuccess: (bound) => {
      setBoundSiteUrl(bound.site_url);
      setPickerRequested(false);
      // The picker is closing: mark the list stale for its next open, no refetch now.
      void queryClient.invalidateQueries({
        queryKey: sitesQueryKey(projectId),
        refetchType: 'none',
      });
      void refreshStatus();
    },
  });

  const disconnectMutation = useMutation({
    mutationFn: () => disconnectGoogle(projectId, 'gsc'),
    onSuccess: () => {
      setPickerRequested(false);
      setBoundSiteUrl(null);
      bindMutation.reset();
      queryClient.removeQueries({ queryKey: sitesQueryKey(projectId) });
      void refreshStatus();
    },
  });

  // Picker errors only count while the picker is open: they drive the banners,
  // and the picker shows unclassified ones inline.
  const banners = connection.bannerState({
    errors: [disconnectMutation.error],
    bannerOnlyErrors: pickerOpen ? [sitesQuery.error, bindMutation.error] : [],
  });
  const oauthConfigured = status?.oauth_configured ?? true;

  const authBadge = gsc ? googleAuthLabel(gsc) : null;
  const currentSite = boundSiteUrl ?? gsc?.site_url ?? null;

  function openPicker() {
    bindMutation.reset();
    setPickerRequested(true);
  }

  return (
    <div
      data-testid="integrations-page"
      data-project-id={projectId}
      className="mx-auto max-w-5xl space-y-6 px-6 py-8"
    >
      <header className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <Plug className="h-5 w-5 text-slate-700" aria-hidden="true" />
            <h1 className="text-xl font-semibold text-slate-900">Integrations</h1>
          </div>
          <p className="mt-1 text-sm text-slate-600">
            Connect first-party Google data and set up IndexNow for this project. Google access is
            read-only and stays on this machine.
          </p>
          <p className="mt-1 text-sm text-slate-600">
            Share read-only widgets outside the workbench:{' '}
            <Link
              to={`/projects/${projectId}/embeds`}
              className="font-medium text-slate-900 underline hover:text-slate-700"
            >
              Manage embeds
            </Link>
          </p>
        </div>
        <span className="rounded-md border border-slate-200 bg-white px-2.5 py-1 font-mono text-[11px] text-slate-500">
          Project {projectId}
        </span>
      </header>

      <GoogleConnectionBanners
        state={banners}
        onReconnect={() => connect.mutate()}
        reconnecting={connect.isPending}
        onRetry={() => connection.retry.mutate()}
        retrying={connection.retry.isPending}
        siteUrl={currentSite}
        onChooseSite={openPicker}
      />

      <section
        data-testid="google-gsc-card"
        aria-label="Google Search Console"
        className="space-y-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
      >
        <header className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="flex items-center gap-2">
              <Search className="h-4 w-4 text-slate-700" aria-hidden="true" />
              <h2 className="text-sm font-semibold text-slate-900">Google Search Console</h2>
              {authBadge && (
                <span
                  className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${authBadge.className}`}
                >
                  {authBadge.label}
                </span>
              )}
            </div>
            <p className="mt-1 text-xs text-slate-600">
              Clicks, impressions, positions and URL Inspection for the site you select.
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            {(!gsc || !gsc.connected) && (
              <button
                type="button"
                onClick={() => connect.mutate()}
                disabled={!status || !oauthConfigured || connect.isPending}
                className={primaryButtonClass}
              >
                {connect.isPending ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Plug className="h-3.5 w-3.5" aria-hidden="true" />
                )}
                <span>Connect Google Search Console</span>
              </button>
            )}
            {gsc?.connected && (
              <>
                <button type="button" onClick={openPicker} className={secondaryButtonClass}>
                  {currentSite ? 'Change site' : 'Choose site'}
                </button>
                <button
                  type="button"
                  onClick={() => disconnectMutation.mutate()}
                  disabled={disconnectMutation.isPending}
                  className={secondaryButtonClass}
                >
                  <Unplug className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Disconnect</span>
                </button>
              </>
            )}
          </div>
        </header>

        {statusQuery.isPending && isAuthenticated && (
          <p className="flex items-center gap-2 text-xs text-slate-500">
            <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            Loading Google connection status...
          </p>
        )}

        {gsc?.connected && (
          <dl className="grid gap-x-4 gap-y-2 text-xs sm:grid-cols-[auto_1fr]">
            <dt className="font-medium text-slate-500">Google account</dt>
            <dd className="text-slate-900">{gsc.account_email ?? 'Unknown account'}</dd>
            <dt className="font-medium text-slate-500">Site</dt>
            <dd className="font-mono break-all text-slate-900">
              {currentSite ?? <span className="font-sans text-slate-500">No site selected</span>}
            </dd>
          </dl>
        )}

        {boundSiteUrl && (
          <p role="status" className="flex items-center gap-1.5 text-xs text-emerald-700">
            <CheckCircle2 className="h-3.5 w-3.5" aria-hidden="true" />
            Search Console site saved.
          </p>
        )}

        {disconnectMutation.data && (
          <p role="status" className="text-xs text-slate-600">
            Search Console disconnected.
            {disconnectMutation.data.token_revoked
              ? ' Google access was revoked.'
              : ' Revoke Quasarank in your Google account permissions if it is still listed.'}
          </p>
        )}

        {pickerOpen && (
          <SitePicker
            sites={sitesQuery.data}
            loading={sitesQuery.isPending && isAuthenticated}
            refreshing={sitesQuery.isFetching}
            error={sitesQuery.error}
            binding={bindMutation.isPending}
            bindError={bindMutation.error}
            initialChoice={currentSite}
            onRefresh={refreshSiteList}
            onBind={(siteUrl) => bindMutation.mutate(siteUrl)}
            onClose={() => setPickerRequested(false)}
          />
        )}
      </section>

      <GA4PropertyCard projectId={projectId} />

      <IndexNowCard projectId={projectId} />

      {linkReturn.notice && (
        <GoogleLinkToast link={linkReturn.notice} onDismiss={linkReturn.dismissNotice} />
      )}
    </div>
  );
}

export function IntegrationsPage() {
  const { projectId } = useParams<{ projectId: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <IntegrationsWorkbench key={projectId} projectId={projectId} />;
}
