import { Loader2, Plus, TrendingUp } from 'lucide-react';
import { useMemo, useState } from 'react';
import { Navigate, useParams, useSearchParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import type { RankConfig, RankConfigSummary } from '../../lib/api';
import { plural, primaryButtonClass } from '../first-party/format';
import { RankTrackerPanel } from './RankTrackerPanel';
import { RankTrackingConfigModal, type RankConfigModalState } from './RankTrackingConfigModal';
import { cadenceLabel, devicesLabel, rankErrorCopy } from './rankFormat';
import { useRankConfigs } from './useRankTracking';

/** Keeps the server order (oldest first) but always puts the project's own domain first. */
function sortOwnDomainFirst(
  configs: readonly RankConfigSummary[],
  ownDomain: string | null,
): RankConfigSummary[] {
  if (!ownDomain) {
    return [...configs];
  }
  const own = configs.filter((c) => c.domain === ownDomain);
  const rest = configs.filter((c) => c.domain !== ownDomain);
  return [...own, ...rest];
}

function ConfigStrip({
  configs,
  selectedId,
  onSelect,
}: {
  configs: readonly RankConfigSummary[];
  selectedId: string | null;
  onSelect: (id: string) => void;
}) {
  return (
    <ul aria-label="Rank trackers" className="flex flex-wrap gap-2">
      {configs.map((config) => {
        const active = config.id === selectedId;
        return (
          <li key={config.id}>
            <button
              type="button"
              aria-pressed={active}
              onClick={() => onSelect(config.id)}
              className={[
                'flex flex-col items-start gap-1 rounded-lg border px-3 py-2 text-left text-xs transition-colors',
                active
                  ? 'border-slate-900 bg-slate-900 text-white'
                  : 'border-slate-200 bg-white text-slate-700 hover:border-slate-400',
              ].join(' ')}
            >
              <span className="text-sm font-semibold">{config.domain}</span>
              <span className="flex flex-wrap items-center gap-1">
                <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-700">
                  {config.country_code}
                  {config.location_name ? ` · ${config.location_name}` : ''} · {config.language_code}
                </span>
                <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-700">
                  {devicesLabel(config.devices)}
                </span>
                <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-700">
                  Top {config.serp_depth}
                </span>
                <span className="rounded-full bg-blue-50 px-1.5 py-0.5 text-[10px] font-medium text-blue-700">
                  {cadenceLabel(config.schedule_interval)}
                </span>
              </span>
              <span className={active ? 'text-slate-300' : 'text-slate-500'}>
                {plural(config.keyword_count, 'keyword')}
              </span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}

function RankTrackingWorkbench({ projectId }: { projectId: string }) {
  const { isAuthenticated, activeProject } = useWorkspace();
  const project = activeProject?.id === projectId ? activeProject : null;
  const configsQuery = useRankConfigs(projectId, isAuthenticated);
  const configs = useMemo(
    () => sortOwnDomainFirst(configsQuery.data?.configs ?? [], project?.domain ?? null),
    [configsQuery.data, project?.domain],
  );
  // The selected tracker lives in `?config=<id>` beside the drawer's `?keyword=<id>`, so a
  // keyword history link names its tracker. Switching trackers drops the keyword param.
  const [searchParams, setSearchParams] = useSearchParams();
  const selectedId = searchParams.get('config');
  const [modal, setModal] = useState<RankConfigModalState | null>(null);
  const selected = configs.find((c) => c.id === selectedId) ?? configs[0] ?? null;

  function setSelectedId(configId: string | null) {
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      if (configId === null) {
        next.delete('config');
      } else {
        next.set('config', configId);
      }
      next.delete('keyword');
      return next;
    });
  }

  function handleSaved(config: RankConfig) {
    setModal(null);
    setSelectedId(config.id);
  }

  function handleArchived(configId: string) {
    setModal(null);
    if (selected?.id === configId) {
      setSelectedId(null);
    }
  }

  return (
    <div className="space-y-5 p-6" data-testid="rank-tracking-route">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h1 className="flex items-center gap-2 text-xl font-semibold text-slate-900">
            <TrendingUp className="h-5 w-5" aria-hidden="true" />
            Rank Tracking
          </h1>
          <p className="mt-1 text-sm text-slate-500">
            Organic Google positions per domain, market and device. Checks run on your schedule or
            when you choose Check Now.
          </p>
        </div>
        <button type="button" className={primaryButtonClass} onClick={() => setModal({ mode: 'create' })}>
          <Plus className="h-3.5 w-3.5" aria-hidden="true" />
          Add Tracker
        </button>
      </div>

      {configsQuery.isLoading && (
        <p className="flex items-center gap-2 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          Loading trackers...
        </p>
      )}
      {configsQuery.isError && (
        <p role="alert" className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700">
          {rankErrorCopy(configsQuery.error, 'load')}
        </p>
      )}

      {configsQuery.isSuccess && configs.length === 0 && (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
          <p className="text-sm font-medium text-slate-900">No rank trackers yet</p>
          <p className="mt-1 text-sm text-slate-500">
            Add a tracker for your domain and market, add keywords, then run your first check.
          </p>
        </div>
      )}

      {configs.length > 0 && (
        <ConfigStrip configs={configs} selectedId={selected?.id ?? null} onSelect={setSelectedId} />
      )}

      {selected && (
        <RankTrackerPanel
          key={selected.id}
          projectId={projectId}
          config={selected}
          enabled={isAuthenticated}
          onEdit={() => setModal({ mode: 'edit', config: selected })}
        />
      )}

      <RankTrackingConfigModal
        projectId={projectId}
        state={modal}
        defaults={{
          domain: project?.domain ?? null,
          locationCode: project?.location_code ?? null,
          languageCode: project?.default_language ?? null,
        }}
        onClose={() => setModal(null)}
        onSaved={handleSaved}
        onArchived={handleArchived}
      />
    </div>
  );
}

export function RankTrackingPage() {
  const { projectId } = useParams<{ projectId: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <RankTrackingWorkbench key={projectId} projectId={projectId} />;
}
