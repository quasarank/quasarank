import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useWorkspace } from '../../components/AppShell';
import { classifyGoogleError, getGoogleStatus, listGscSites, type GoogleProvider } from './api';
import { GA4_ADMIN_API, listGA4Properties } from './ga4/api';
import { startGoogleConsent } from './oauthReturn';

// Shared Google connection state for every first-party page: one status query
// key, the consent (connect or reconnect) and api-disabled retry mutations, and
// the banner decision with its fixed order (config, then reconnect, then
// api_disabled). Each instance is bound to one provider (gsc or ga4): its
// banners follow that provider's auth_status, its consent asks for that
// provider's scope, and its retry makes one live call to that provider's API.
// Instances for both providers share the one status query.

function googleStatusQueryKey(projectId: string) {
  return ['google-status', projectId] as const;
}

/**
 * Query-key prefix of every GA4 report (the full key adds the bound property,
 * kind and body). A successful ga4 retry, bind or disconnect re-runs them.
 */
export function ga4ReportQueryPrefix(projectId: string) {
  return ['ga4-report', projectId] as const;
}

interface GoogleConnectionOptions {
  /** Same-origin path the consent flow returns to. */
  returnPath: string;
  /** Re-open the site picker after consent when no site is bound yet (gsc only). */
  openSitePickerWhenUnbound?: boolean;
}

export interface GoogleBannerInputs {
  /** Page errors that drive banners and are listed as alerts when unclassified. */
  errors?: unknown[];
  /** Page errors that only drive banners; the page shows unclassified ones inline. */
  bannerOnlyErrors?: unknown[];
  /**
   * The API the page's calls reach, named by the API_DISABLED banner (ga4: the
   * Admin or the Data API). A failed ga4 retry names the Admin API it called.
   */
  apiName?: string;
}

export interface GoogleBannerState {
  provider: GoogleProvider;
  showConfigMissing: boolean;
  showReconnect: boolean;
  showApiDisabled: boolean;
  showSiteInaccessible: boolean;
  showPropertyInaccessible: boolean;
  /** The API the API_DISABLED banner names; undefined keeps the banner default. */
  apiDisabledName?: string;
  /** Unclassified failures (500s, network errors, invalid consent URLs, ...). */
  otherErrors: unknown[];
}

export function useGoogleConnection(
  projectId: string,
  provider: GoogleProvider,
  options: GoogleConnectionOptions,
) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();

  const statusQuery = useQuery({
    queryKey: googleStatusQueryKey(projectId),
    queryFn: () => getGoogleStatus(projectId),
    enabled: isAuthenticated,
    retry: false,
  });
  const status = statusQuery.data;
  const gsc = status?.gsc;
  const ga4 = status?.ga4;
  const authStatus = status?.[provider].auth_status;

  const refreshStatus = () =>
    queryClient.invalidateQueries({ queryKey: googleStatusQueryKey(projectId) });

  const connect = useMutation({
    mutationFn: () =>
      startGoogleConsent(projectId, {
        provider,
        returnPath: options.returnPath,
        openSitePickerOnReturn:
          provider === 'gsc' && options.openSitePickerWhenUnbound === true && !gsc?.site_url,
      }),
  });

  // Retry for a disabled API makes one live call to the provider's API: a
  // success resets the stored api_disabled status on the server, then status
  // reloads. A ga4 success also re-runs the GA4 reports.
  const retry = useMutation({
    mutationFn: async (): Promise<void> => {
      if (provider === 'ga4') {
        await listGA4Properties(projectId, true);
        return;
      }
      await listGscSites(projectId, { refresh: true });
    },
    onSuccess: () => {
      if (provider === 'ga4') {
        void queryClient.invalidateQueries({ queryKey: ga4ReportQueryPrefix(projectId) });
      }
    },
    onSettled: () => {
      void refreshStatus();
    },
  });

  function bannerState(inputs: GoogleBannerInputs = {}): GoogleBannerState {
    const reported = [statusQuery.error, connect.error, retry.error, ...(inputs.errors ?? [])];
    const kinds = new Set(
      [...reported, ...(inputs.bannerOnlyErrors ?? [])].map((err) => classifyGoogleError(err)),
    );
    const showConfigMissing =
      (status !== undefined && !status.oauth_configured) || kinds.has('config_missing');
    const showReconnect =
      !showConfigMissing && (authStatus === 'requires_reconnect' || kinds.has('reconnect'));
    const showApiDisabled =
      !showReconnect && (authStatus === 'api_disabled' || kinds.has('api_disabled'));
    let apiDisabledName: string | undefined;
    if (provider === 'ga4') {
      apiDisabledName =
        classifyGoogleError(retry.error) === 'api_disabled' ? GA4_ADMIN_API : (inputs.apiName ?? GA4_ADMIN_API);
    }
    return {
      provider,
      showConfigMissing,
      showReconnect,
      showApiDisabled,
      showSiteInaccessible: kinds.has('site_inaccessible'),
      showPropertyInaccessible: kinds.has('property_inaccessible'),
      apiDisabledName,
      otherErrors: reported.filter((err) => classifyGoogleError(err) === 'other'),
    };
  }

  return { statusQuery, status, gsc, ga4, refreshStatus, connect, retry, bannerState };
}
