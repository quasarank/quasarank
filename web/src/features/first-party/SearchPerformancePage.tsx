import { ChartLine, Loader2, Plug } from 'lucide-react';
import { Link, Navigate, useParams, useSearchParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import { GA4Tab } from './ga4/GA4Tab';
import { GoogleConnectionBanners, GoogleLinkToast } from './GoogleBanners';
import { GscPerformanceTab } from './GscPerformanceTab';
import { IndexNowTab } from './IndexNowTab';
import { InspectTab } from './InspectTab';
import { OpportunitiesTab } from './OpportunitiesTab';
import { hasGoogleLinkParams, stripGoogleLinkSearch, useGoogleLinkReturn } from './oauthReturn';
import { GA4_DATA_API } from './ga4/api';
import { useGoogleConnection, type GoogleBannerInputs } from './useGoogleConnection';

/** The Search Performance tabs, synced to ?tab= (default gsc). */
const SEARCH_PERFORMANCE_TABS = [
  { id: 'gsc', label: 'Search Console' },
  { id: 'opportunities', label: 'Opportunities' },
  { id: 'inspect', label: 'URL Inspection' },
  { id: 'indexnow', label: 'IndexNow' },
  { id: 'ga4', label: 'Google Analytics 4' },
] as const;

type SearchPerformanceTab = (typeof SEARCH_PERFORMANCE_TABS)[number]['id'];

const DEFAULT_SEARCH_PERFORMANCE_TAB: SearchPerformanceTab = 'gsc';

function normalizeSearchPerformanceTab(raw: string | null): SearchPerformanceTab {
  const match = SEARCH_PERFORMANCE_TABS.find((tab) => tab.id === raw);
  return match ? match.id : DEFAULT_SEARCH_PERFORMANCE_TAB;
}

/**
 * The search string after switching to tab. Google callback keys are dropped
 * only when a callback result is present, so unrelated status or error params
 * survive a tab change.
 */
export function searchForTab(search: string, tab: SearchPerformanceTab): string {
  const base = hasGoogleLinkParams(search) ? stripGoogleLinkSearch(search) : search;
  const next = new URLSearchParams(base);
  next.set('tab', tab);
  return `?${next.toString()}`;
}

const secondaryButtonClass =
  'inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 shadow-xs hover:bg-slate-50';

interface SearchPerformanceWorkbenchProps {
  projectId: string;
}

function SearchPerformanceWorkbench({ projectId }: SearchPerformanceWorkbenchProps) {
  const { isAuthenticated } = useWorkspace();
  const [searchParams, setSearchParams] = useSearchParams();
  const linkReturn = useGoogleLinkReturn(projectId);
  const activeTab = normalizeSearchPerformanceTab(searchParams.get('tab'));
  const integrationsRoute = `/projects/${projectId}/integrations`;

  const connection = useGoogleConnection(projectId, 'gsc', {
    returnPath: `/projects/${projectId}/search-performance?tab=${activeTab}`,
  });
  const { statusQuery, status, gsc } = connection;
  // The GA4 tab follows the ga4 grant alone; both instances share one status query.
  const ga4Connection = useGoogleConnection(projectId, 'ga4', {
    returnPath: `/projects/${projectId}/search-performance?tab=ga4`,
  });
  const ga4 = status?.ga4;

  function handleTabChange(nextTab: SearchPerformanceTab) {
    setSearchParams(new URLSearchParams(searchForTab(`?${searchParams.toString()}`, nextTab)));
  }

  const needsConnection = status !== undefined && (!gsc?.connected || !gsc.site_url);
  const siteReady = Boolean(gsc?.connected && gsc.site_url);
  // Data tabs mount only for an active grant: requires_reconnect and
  // api_disabled would make every Search Console request fail, and their
  // banners already say what to do. A mounted data tab renders the banner
  // stack itself, so its own request errors join the page-level state.
  const dataReady = siteReady && gsc?.auth_status === 'active';
  const dataTabActive = activeTab !== 'indexnow' && activeTab !== 'ga4' && dataReady;
  const ga4PropertyReady = Boolean(ga4?.connected && ga4.property_id);
  const ga4DataReady = ga4PropertyReady && ga4?.auth_status === 'active';
  const ga4TabActive = activeTab === 'ga4' && ga4DataReady;

  function renderBanners(inputs: GoogleBannerInputs = {}) {
    return (
      <GoogleConnectionBanners
        state={connection.bannerState(inputs)}
        onReconnect={() => connection.connect.mutate()}
        reconnecting={connection.connect.isPending}
        onRetry={() => connection.retry.mutate()}
        retrying={connection.retry.isPending}
        siteUrl={gsc?.site_url}
      />
    );
  }

  function renderGA4Banners(inputs: GoogleBannerInputs = {}) {
    return (
      <GoogleConnectionBanners
        state={ga4Connection.bannerState({ apiName: GA4_DATA_API, ...inputs })}
        onReconnect={() => ga4Connection.connect.mutate()}
        reconnecting={ga4Connection.connect.isPending}
        onRetry={() => ga4Connection.retry.mutate()}
        retrying={ga4Connection.retry.isPending}
        propertyId={ga4?.property_id}
      />
    );
  }

  function renderGA4Panel() {
    if (statusQuery.isPending && isAuthenticated) {
      return (
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Loading Google connection status...
        </p>
      );
    }
    if (status === undefined) {
      return null;
    }
    if (!ga4PropertyReady) {
      return (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-dashed border-slate-300 bg-white px-5 py-4">
          <p className="text-sm text-slate-600">
            {ga4?.connected
              ? 'Select a GA4 property for this project to see its organic analytics.'
              : 'Connect Google Analytics 4 for this project to see its organic analytics.'}
          </p>
          <Link to={integrationsRoute} className={secondaryButtonClass}>
            <Plug className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Open Integrations</span>
          </Link>
        </div>
      );
    }
    if (!ga4DataReady) {
      return (
        <p
          data-testid="search-performance-paused"
          className="rounded-xl border border-dashed border-slate-300 bg-white px-5 py-4 text-sm text-slate-600"
        >
          Google Analytics 4 data is paused until the Google connection issue above is resolved.
        </p>
      );
    }
    return (
      <GA4Tab
        projectId={projectId}
        propertyId={ga4?.property_id ?? null}
        propertyName={ga4?.property_display_name ?? null}
        propertyTimeZone={ga4?.property_time_zone ?? null}
        renderBanners={renderGA4Banners}
      />
    );
  }

  return (
    <div
      data-testid="search-performance-page"
      data-project-id={projectId}
      className="mx-auto max-w-6xl space-y-6 px-6 py-8"
    >
      <header className="space-y-4">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div>
            <div className="flex items-center gap-2">
              <ChartLine className="h-5 w-5 text-slate-700" aria-hidden="true" />
              <h1 className="text-xl font-semibold text-slate-900">Search Performance</h1>
            </div>
            <p className="mt-1 text-sm text-slate-600">
              First-party Search Console and Google Analytics 4 data, opportunity scoring, URL
              Inspection and IndexNow for this project.
            </p>
          </div>
          {gsc?.site_url && (
            <span className="rounded-md border border-slate-200 bg-white px-2.5 py-1 font-mono text-[11px] text-slate-500">
              {gsc.site_url}
            </span>
          )}
        </div>

        <div
          role="tablist"
          aria-label="Search Performance tabs"
          className="flex flex-wrap gap-1 border-b border-slate-200"
        >
          {SEARCH_PERFORMANCE_TABS.map((tab) => {
            const selected = activeTab === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={selected}
                onClick={() => handleTabChange(tab.id)}
                className={[
                  '-mb-px inline-flex items-center gap-1.5 border-b-2 px-4 py-2.5 text-sm font-medium transition-colors',
                  selected
                    ? 'border-slate-900 text-slate-900'
                    : 'border-transparent text-slate-500 hover:border-slate-300 hover:text-slate-700',
                ].join(' ')}
              >
                {tab.label}
              </button>
            );
          })}
        </div>
      </header>

      {activeTab === 'ga4' ? !ga4TabActive && renderGA4Banners() : !dataTabActive && renderBanners()}

      <div role="tabpanel" aria-label={SEARCH_PERFORMANCE_TABS.find((t) => t.id === activeTab)?.label}>
        {activeTab === 'indexnow' ? (
          <IndexNowTab projectId={projectId} />
        ) : activeTab === 'ga4' ? (
          renderGA4Panel()
        ) : statusQuery.isPending && isAuthenticated ? (
          <p className="flex items-center gap-2 text-xs text-slate-500">
            <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            Loading Google connection status...
          </p>
        ) : needsConnection ? (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-dashed border-slate-300 bg-white px-5 py-4">
            <p className="text-sm text-slate-600">
              {gsc?.connected
                ? 'Select a Search Console site for this project to see its data.'
                : 'Connect Google Search Console for this project to see its data.'}
            </p>
            <Link to={integrationsRoute} className={secondaryButtonClass}>
              <Plug className="h-3.5 w-3.5" aria-hidden="true" />
              <span>Open Integrations</span>
            </Link>
          </div>
        ) : !siteReady ? null : !dataReady ? (
          <p
            data-testid="search-performance-paused"
            className="rounded-xl border border-dashed border-slate-300 bg-white px-5 py-4 text-sm text-slate-600"
          >
            Search Console data is paused until the Google connection issue above is resolved.
          </p>
        ) : activeTab === 'gsc' ? (
          <GscPerformanceTab projectId={projectId} renderBanners={renderBanners} />
        ) : activeTab === 'opportunities' ? (
          <OpportunitiesTab projectId={projectId} renderBanners={renderBanners} />
        ) : (
          <InspectTab projectId={projectId} renderBanners={renderBanners} />
        )}
      </div>

      {linkReturn.notice && (
        <GoogleLinkToast link={linkReturn.notice} onDismiss={linkReturn.dismissNotice} />
      )}
    </div>
  );
}

export function SearchPerformancePage() {
  const { projectId } = useParams<{ projectId: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <SearchPerformanceWorkbench key={projectId} projectId={projectId} />;
}
