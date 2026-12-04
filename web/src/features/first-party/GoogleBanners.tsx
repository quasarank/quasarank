import { AlertCircle, AlertTriangle, CheckCircle2, Loader2, RefreshCw, Settings2, X } from 'lucide-react';
import { Link } from 'react-router';
import { errorText, type GoogleProvider } from './api';
import { describeGoogleLinkReturn, type GoogleLinkReturn } from './oauthReturn';
import type { GoogleBannerState } from './useGoogleConnection';

// Banners for the Google connection states. A 424 REQUIRES_RECONNECT shows
// ReconnectBanner; it never opens UnlockModal, which belongs to the local
// lab_session 401 alone.

const primaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3 py-1.5 text-xs font-medium text-white shadow-xs hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50';
const secondaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50';

function ConfigMissingBanner() {
  return (
    <div
      role="alert"
      data-testid="google-config-missing-banner"
      className="flex items-start gap-3 rounded-lg border border-slate-300 bg-slate-50 px-4 py-3 text-sm text-slate-800"
    >
      <Settings2 className="mt-0.5 h-4 w-4 shrink-0 text-slate-600" aria-hidden="true" />
      <div className="space-y-1.5">
        <p className="font-semibold">Google OAuth is not configured</p>
        <p className="text-xs text-slate-700">
          Set <code className="font-mono">QUASARANK_GOOGLE_OAUTH_CLIENT_ID</code> (and{' '}
          <code className="font-mono">QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET</code> when your client
          has one) in the Quasarank env file. Create the file with{' '}
          <code className="font-mono">quasarank config init</code>, check it with{' '}
          <code className="font-mono">quasarank config check</code>, then restart Quasarank.
        </p>
        <p className="text-xs">
          <Link to="/status" className="font-medium text-slate-900 underline">
            Open System Status
          </Link>{' '}
          to review the configuration.
        </p>
      </div>
    </div>
  );
}

interface ReconnectBannerProps {
  onReconnect: () => void;
  busy?: boolean;
  /** The grant that needs renewing; the copy names its data and selection. */
  provider?: GoogleProvider;
}

const RECONNECT_COPY: Record<GoogleProvider, { data: string; selection: string }> = {
  gsc: { data: 'Search Console data', selection: 'site selection' },
  ga4: { data: 'Google Analytics 4 data', selection: 'property selection' },
};

function ReconnectBanner({ onReconnect, busy = false, provider = 'gsc' }: ReconnectBannerProps) {
  const copy = RECONNECT_COPY[provider];
  return (
    <div
      role="alert"
      data-testid="google-reconnect-banner"
      className="flex flex-wrap items-start justify-between gap-3 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-900"
    >
      <div className="flex items-start gap-3">
        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
        <div className="space-y-1">
          <p className="font-semibold">Google access needs to be renewed</p>
          <p className="text-xs">
            Google revoked or expired the access Quasarank was granted. Reconnect to keep reading{' '}
            {copy.data}. Your {copy.selection} is kept.
          </p>
        </div>
      </div>
      <button type="button" onClick={onReconnect} disabled={busy} className={primaryButtonClass}>
        {busy ? (
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
        ) : (
          <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
        )}
        <span>Reconnect Google</span>
      </button>
    </div>
  );
}

interface ApiDisabledBannerProps {
  onRetry: () => void;
  apiName?: string;
  busy?: boolean;
}

function ApiDisabledBanner({
  onRetry,
  apiName = 'Google Search Console API',
  busy = false,
}: ApiDisabledBannerProps) {
  return (
    <div
      role="alert"
      data-testid="google-api-disabled-banner"
      className="flex flex-wrap items-start justify-between gap-3 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-800"
    >
      <div className="flex items-start gap-3">
        <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
        <div className="space-y-1">
          <p className="font-semibold">The {apiName} is disabled</p>
          <p className="text-xs">
            Enable the {apiName} in the Google Cloud console for the project that owns your OAuth
            client, wait a few minutes, then retry. Your Google connection is unchanged.
          </p>
        </div>
      </div>
      <button type="button" onClick={onRetry} disabled={busy} className={secondaryButtonClass}>
        {busy ? (
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
        ) : (
          <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
        )}
        <span>Retry</span>
      </button>
    </div>
  );
}

interface SiteInaccessibleBannerProps {
  siteUrl?: string | null;
  onChooseSite?: () => void;
}

function SiteInaccessibleBanner({ siteUrl, onChooseSite }: SiteInaccessibleBannerProps) {
  return (
    <div
      role="alert"
      data-testid="google-site-inaccessible-banner"
      className="flex flex-wrap items-start justify-between gap-3 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-900"
    >
      <div className="flex items-start gap-3">
        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
        <div className="space-y-1">
          <p className="font-semibold">Search Console site is not accessible</p>
          <p className="text-xs">
            {siteUrl ? (
              <>
                The connected Google account can no longer read{' '}
                <span className="font-mono">{siteUrl}</span>.
              </>
            ) : (
              'The connected Google account can no longer read the selected site.'
            )}{' '}
            Your Google account stays connected. Select another verified property, or verify
            ownership of this site in Search Console.
          </p>
        </div>
      </div>
      {onChooseSite && (
        <button type="button" onClick={onChooseSite} className={secondaryButtonClass}>
          <span>Choose another site</span>
        </button>
      )}
    </div>
  );
}

interface PropertyInaccessibleBannerProps {
  propertyId?: string | null;
  onChooseProperty?: () => void;
}

function PropertyInaccessibleBanner({ propertyId, onChooseProperty }: PropertyInaccessibleBannerProps) {
  return (
    <div
      role="alert"
      data-testid="google-property-inaccessible-banner"
      className="flex flex-wrap items-start justify-between gap-3 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-900"
    >
      <div className="flex items-start gap-3">
        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" aria-hidden="true" />
        <div className="space-y-1">
          <p className="font-semibold">GA4 property is not accessible</p>
          <p className="text-xs">
            {propertyId ? (
              <>
                The connected Google account can no longer read{' '}
                <span className="font-mono">{propertyId}</span>.
              </>
            ) : (
              'The connected Google account can no longer read the selected GA4 property.'
            )}{' '}
            Your Google account stays connected. Select another property, or ask a property
            administrator for read access.
          </p>
        </div>
      </div>
      {onChooseProperty && (
        <button type="button" onClick={onChooseProperty} className={secondaryButtonClass}>
          <span>Choose another property</span>
        </button>
      )}
    </div>
  );
}

interface GoogleConnectionBannersProps {
  state: GoogleBannerState;
  onReconnect: () => void;
  reconnecting?: boolean;
  onRetry: () => void;
  retrying?: boolean;
  siteUrl?: string | null;
  onChooseSite?: () => void;
  propertyId?: string | null;
  onChooseProperty?: () => void;
}

/**
 * The banner stack in its fixed order (config, reconnect, api_disabled, site
 * or property), followed by one alert per unclassified failure.
 */
export function GoogleConnectionBanners({
  state,
  onReconnect,
  reconnecting = false,
  onRetry,
  retrying = false,
  siteUrl,
  onChooseSite,
  propertyId,
  onChooseProperty,
}: GoogleConnectionBannersProps) {
  return (
    <div className="space-y-3">
      {state.showConfigMissing && <ConfigMissingBanner />}
      {state.showReconnect && (
        <ReconnectBanner onReconnect={onReconnect} busy={reconnecting} provider={state.provider} />
      )}
      {state.showApiDisabled && (
        <ApiDisabledBanner onRetry={onRetry} busy={retrying} apiName={state.apiDisabledName} />
      )}
      {state.showSiteInaccessible && (
        <SiteInaccessibleBanner siteUrl={siteUrl} onChooseSite={onChooseSite} />
      )}
      {state.showPropertyInaccessible && (
        <PropertyInaccessibleBanner propertyId={propertyId} onChooseProperty={onChooseProperty} />
      )}
      {state.otherErrors.map((err, index) => (
        <div
          key={index}
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-xs text-red-800"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
          <span>{errorText(err)}</span>
        </div>
      ))}
    </div>
  );
}

interface GoogleLinkToastProps {
  link: GoogleLinkReturn;
  onDismiss: () => void;
}

/** One-shot notice for an OAuth callback result. */
export function GoogleLinkToast({ link, onDismiss }: GoogleLinkToastProps) {
  const { tone, message } = describeGoogleLinkReturn(link);
  return (
    <div
      role="status"
      data-testid="google-link-toast"
      className={[
        'fixed right-6 bottom-6 z-40 flex max-w-sm items-start gap-2 rounded-lg border px-4 py-3 text-sm shadow-lg',
        tone === 'success'
          ? 'border-emerald-200 bg-emerald-50 text-emerald-900'
          : 'border-red-200 bg-red-50 text-red-800',
      ].join(' ')}
    >
      {tone === 'success' ? (
        <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-600" aria-hidden="true" />
      ) : (
        <AlertCircle className="mt-0.5 h-4 w-4 shrink-0 text-red-600" aria-hidden="true" />
      )}
      <p className="flex-1">{message}</p>
      <button
        type="button"
        onClick={onDismiss}
        aria-label="Dismiss notification"
        className="rounded p-0.5 text-slate-500 hover:bg-white/60 hover:text-slate-700"
      >
        <X className="h-3.5 w-3.5" aria-hidden="true" />
      </button>
    </div>
  );
}
