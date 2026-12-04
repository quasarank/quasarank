import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { BarChart3, CheckCircle2, Clock, Coins, Loader2, Plug, RefreshCw, Unplug } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { useWorkspace } from '../../../components/AppShell';
import { classifyGoogleError, disconnectGoogle, errorText } from '../api';
import { googleAuthLabel, primaryButtonClass, secondaryButtonClass } from '../format';
import { GoogleConnectionBanners } from '../GoogleBanners';
import { opportunitiesQueryKey } from '../OpportunitiesTab';
import { ga4ReportQueryPrefix, useGoogleConnection } from '../useGoogleConnection';
import {
  GA4_ADMIN_API,
  bindGA4Property,
  listGA4Properties,
  type GA4BoundProperty,
  type GA4PropertiesResponse,
} from './api';

// The GA4 card on the Integrations page: connect, reconnect and disconnect the
// ga4 grant independently of Search Console, pick the bound property from a
// searchable list, and show the bound property's time zone and currency.

function ga4PropertiesQueryKey(projectId: string) {
  return ['ga4-properties', projectId] as const;
}

function matchesProperty(query: string, values: string[]): boolean {
  const needle = query.trim().toLowerCase();
  return needle === '' || values.some((value) => value.toLowerCase().includes(needle));
}

interface PropertyPickerProps {
  properties: GA4PropertiesResponse | undefined;
  loading: boolean;
  refreshing: boolean;
  error: unknown;
  binding: boolean;
  bindError: unknown;
  initialChoice: string | null;
  onRefresh: () => void;
  onBind: (propertyId: string) => void;
  onClose: () => void;
}

function PropertyPicker({
  properties,
  loading,
  refreshing,
  error,
  binding,
  bindError,
  initialChoice,
  onRefresh,
  onBind,
  onClose,
}: PropertyPickerProps) {
  const [choice, setChoice] = useState<string>(initialChoice ?? '');
  const [query, setQuery] = useState('');
  const all = properties?.properties ?? [];
  const visible = all.filter((p) =>
    matchesProperty(query, [p.property_id, p.display_name, p.account_display_name]),
  );

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (choice) {
      onBind(choice);
    }
  }

  return (
    <section
      aria-label="GA4 property picker"
      className="space-y-3 rounded-lg border border-slate-200 bg-slate-50 p-4"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-xs font-semibold text-slate-800">Select a GA4 property</h3>
        <button type="button" onClick={onRefresh} disabled={refreshing} className={secondaryButtonClass}>
          <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
          <span>Refresh list</span>
        </button>
      </div>

      {loading && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading GA4 properties...
        </p>
      )}

      {classifyGoogleError(error) === 'other' && (
        <p role="alert" className="text-xs text-red-700">
          {errorText(error)}
        </p>
      )}

      {properties && all.length === 0 && (
        <p className="text-xs text-slate-600">
          This Google account cannot read any GA4 property. Ask a property administrator for
          Viewer access, then refresh the list.
        </p>
      )}

      {all.length > 0 && (
        <form onSubmit={handleSubmit} className="space-y-3">
          <input
            type="search"
            aria-label="Search GA4 properties"
            placeholder="Search by name, property ID or account"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            className="block w-full rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
          />
          <fieldset className="max-h-72 space-y-1.5 overflow-y-auto">
            <legend className="sr-only">GA4 properties</legend>
            {visible.map((property) => (
              <label
                key={property.property_id}
                className={`flex items-center gap-2 rounded-md border bg-white px-3 py-2 text-xs text-slate-800 ${
                  property.is_selected ? 'border-emerald-300' : 'border-slate-300'
                }`}
              >
                <input
                  type="radio"
                  name="ga4-property"
                  value={property.property_id}
                  checked={choice === property.property_id}
                  onChange={() => setChoice(property.property_id)}
                />
                <span className="font-mono">{property.property_id}</span>
                <span className="truncate">
                  {property.display_name}
                  <span className="text-slate-500"> ({property.account_display_name})</span>
                </span>
                {property.is_selected && (
                  <span className="ml-auto rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                    Selected
                  </span>
                )}
              </label>
            ))}
            {visible.length === 0 && (
              <p className="text-xs text-slate-500">No property matches this search.</p>
            )}
          </fieldset>
          <div className="flex flex-wrap items-center gap-2">
            <button type="submit" disabled={!choice || binding} className={primaryButtonClass}>
              {binding && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
              <span>Use this property</span>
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

function Pill({ testId, icon, label, value }: { testId: string; icon: 'tz' | 'currency'; label: string; value: string }) {
  const Icon = icon === 'tz' ? Clock : Coins;
  return (
    <span
      data-testid={testId}
      title={label}
      className="inline-flex items-center gap-1 rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-[11px] text-slate-700"
    >
      <Icon className="h-3 w-3 text-slate-400" aria-hidden="true" />
      <span className="sr-only">{label}: </span>
      {value}
    </span>
  );
}

interface GA4PropertyCardProps {
  projectId: string;
}

export function GA4PropertyCard({ projectId }: GA4PropertyCardProps) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const [pickerRequested, setPickerRequested] = useState(false);
  const [bound, setBound] = useState<GA4BoundProperty | null>(null);

  const connection = useGoogleConnection(projectId, 'ga4', {
    returnPath: `/projects/${projectId}/integrations`,
  });
  const { statusQuery, status, ga4, refreshStatus, connect } = connection;
  const pickerOpen = pickerRequested && ga4?.connected === true;

  const propertiesQuery = useQuery({
    queryKey: ga4PropertiesQueryKey(projectId),
    queryFn: () => listGA4Properties(projectId),
    enabled: isAuthenticated && pickerOpen,
    retry: false,
  });

  // A bind or disconnect changes which property (if any) GA4 data comes from:
  // cached reports and the cross-source opportunities are stale either way.
  function invalidatePropertyData() {
    void queryClient.invalidateQueries({ queryKey: ga4ReportQueryPrefix(projectId) });
    void queryClient.invalidateQueries({ queryKey: opportunitiesQueryKey(projectId) });
  }

  function refreshPropertyList() {
    queryClient
      .fetchQuery({
        queryKey: ga4PropertiesQueryKey(projectId),
        queryFn: () => listGA4Properties(projectId, true),
        staleTime: 0,
      })
      .catch(() => undefined);
  }

  const bindMutation = useMutation({
    mutationFn: (propertyId: string) => bindGA4Property(projectId, propertyId),
    onSuccess: (result) => {
      setBound(result);
      setPickerRequested(false);
      void queryClient.invalidateQueries({
        queryKey: ga4PropertiesQueryKey(projectId),
        refetchType: 'none',
      });
      invalidatePropertyData();
      void refreshStatus();
    },
  });

  const disconnectMutation = useMutation({
    mutationFn: () => disconnectGoogle(projectId, 'ga4'),
    onSuccess: () => {
      setPickerRequested(false);
      setBound(null);
      bindMutation.reset();
      queryClient.removeQueries({ queryKey: ga4PropertiesQueryKey(projectId) });
      invalidatePropertyData();
      void refreshStatus();
    },
  });

  // Property listing and binding call the Admin API. The page-level banners
  // already cover missing OAuth configuration and status load failures.
  const state = connection.bannerState({
    errors: [disconnectMutation.error],
    bannerOnlyErrors: pickerOpen ? [propertiesQuery.error, bindMutation.error] : [],
    apiName: GA4_ADMIN_API,
  });
  const banners = {
    ...state,
    showConfigMissing: false,
    otherErrors: state.otherErrors.filter((err) => err !== statusQuery.error),
  };
  const oauthConfigured = status?.oauth_configured ?? true;
  const authBadge = ga4 ? googleAuthLabel(ga4) : null;

  const propertyId = bound?.property_id ?? ga4?.property_id ?? null;
  const propertyName = bound?.property_display_name ?? ga4?.property_display_name ?? null;
  const timeZone = bound?.property_time_zone ?? ga4?.property_time_zone ?? null;
  const currency = bound?.property_currency_code ?? ga4?.property_currency_code ?? null;

  function openPicker() {
    bindMutation.reset();
    setPickerRequested(true);
  }

  return (
    <section
      data-testid="google-ga4-card"
      aria-label="Google Analytics 4"
      className="space-y-4 rounded-xl border border-slate-200 bg-white p-5 shadow-xs"
    >
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <BarChart3 className="h-4 w-4 text-slate-700" aria-hidden="true" />
            <h2 className="text-sm font-semibold text-slate-900">Google Analytics 4</h2>
            {authBadge && (
              <span className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${authBadge.className}`}>
                {authBadge.label}
              </span>
            )}
          </div>
          <p className="mt-1 text-xs text-slate-600">
            Organic sessions, engagement and key events (demo requests, signups, lead forms) for
            the property you select. Read-only.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {(!ga4 || !ga4.connected) && (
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
              <span>Connect Google Analytics 4</span>
            </button>
          )}
          {ga4?.connected && (
            <>
              <button type="button" onClick={openPicker} className={secondaryButtonClass}>
                {propertyId ? 'Change property' : 'Choose property'}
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

      <GoogleConnectionBanners
        state={banners}
        onReconnect={() => connect.mutate()}
        reconnecting={connect.isPending}
        onRetry={() => connection.retry.mutate()}
        retrying={connection.retry.isPending}
        propertyId={propertyId}
        onChooseProperty={openPicker}
      />

      {statusQuery.isPending && isAuthenticated && (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading Google connection status...
        </p>
      )}

      {ga4?.connected && (
        <dl className="grid gap-x-4 gap-y-2 text-xs sm:grid-cols-[auto_1fr]">
          <dt className="font-medium text-slate-500">Google account</dt>
          <dd className="text-slate-900">{ga4.account_email ?? 'Unknown account'}</dd>
          <dt className="font-medium text-slate-500">Property</dt>
          <dd className="text-slate-900">
            {propertyId ? (
              <span className="flex flex-wrap items-center gap-2">
                <span>{propertyName ?? propertyId}</span>
                <span className="font-mono text-[11px] text-slate-500">{propertyId}</span>
                {timeZone && <Pill testId="ga4-time-zone-pill" icon="tz" label="Time zone" value={timeZone} />}
                {currency && <Pill testId="ga4-currency-pill" icon="currency" label="Currency" value={currency} />}
              </span>
            ) : (
              <span className="text-slate-500">No property selected</span>
            )}
          </dd>
        </dl>
      )}

      {bound && (
        <p role="status" className="flex items-center gap-1.5 text-xs text-emerald-700">
          <CheckCircle2 className="h-3.5 w-3.5" aria-hidden="true" />
          GA4 property saved.
        </p>
      )}

      {disconnectMutation.data && (
        <p role="status" className="text-xs text-slate-600">
          Google Analytics 4 disconnected.
          {disconnectMutation.data.token_revoked
            ? ' Google access was revoked.'
            : ' Revoke Quasarank in your Google account permissions if it is still listed.'}
        </p>
      )}

      {pickerOpen && (
        <PropertyPicker
          properties={propertiesQuery.data}
          loading={propertiesQuery.isPending && isAuthenticated}
          refreshing={propertiesQuery.isFetching}
          error={propertiesQuery.error}
          binding={bindMutation.isPending}
          bindError={bindMutation.error}
          initialChoice={propertyId}
          onRefresh={refreshPropertyList}
          onBind={(id) => bindMutation.mutate(id)}
          onClose={() => setPickerRequested(false)}
        />
      )}
    </section>
  );
}
