import { Bookmark, Search } from 'lucide-react';
import { useEffect, useState } from 'react';
import { useParams, useSearchParams } from 'react-router';
import { useWorkspace } from '../../components/AppShell';
import { KeywordResearchTab } from './KeywordResearchTab';
import { SavedKeywordsTab } from './SavedKeywordsTab';
import { SerpDrawer, type SerpDrawerTarget } from './SerpDrawer';

type KeywordsSubTab = 'research' | 'saved';

function parseTabParam(raw: string | null): KeywordsSubTab {
  return raw === 'saved' ? 'saved' : 'research';
}

export function KeywordsPage() {
  const { projectId } = useParams<{ projectId: string }>();
  const [searchParams, setSearchParams] = useSearchParams();
  const { activeProject, projects, isAuthenticated } = useWorkspace();

  const resolvedProjectId = projectId ?? activeProject?.id ?? '';
  const project =
    projects.find((p) => p.id === resolvedProjectId) ?? activeProject ?? null;

  const activeTab = parseTabParam(searchParams.get('tab'));
  const [serpDrawerState, setSerpDrawerState] = useState<{
    projectId: string;
    target: SerpDrawerTarget;
  } | null>(null);

  useEffect(() => {
    setSerpDrawerState(null);
  }, [resolvedProjectId]);

  const activeSerpTarget =
    serpDrawerState && serpDrawerState.projectId === resolvedProjectId
      ? serpDrawerState.target
      : null;

  function handleSelectTab(nextTab: KeywordsSubTab) {
    setSearchParams(nextTab === 'research' ? {} : { tab: nextTab }, { replace: true });
  }

  return (
    <div data-testid="keywords-route" className="mx-auto max-w-7xl px-6 py-8">
      <span className="sr-only">{resolvedProjectId}</span>

      <header className="mb-6 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-xl font-semibold text-slate-900">Keywords</h1>
          <p className="mt-1 text-sm text-slate-600">
            211-country keyword discovery, city/county local search volumes, 3-read SERP RRF
            consensus analysis, and saved keyword management
            {project?.domain ? (
              <>
                {' '}
                for <span className="font-mono text-slate-800">{project.domain}</span>
              </>
            ) : null}
            .
          </p>
        </div>

        <div
          role="tablist"
          aria-label="Keywords views"
          className="inline-flex rounded-lg border border-slate-200 bg-white p-1 shadow-xs"
        >
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'research'}
            onClick={() => handleSelectTab('research')}
            className={[
              'inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition-colors',
              activeTab === 'research'
                ? 'bg-slate-900 text-white'
                : 'text-slate-600 hover:text-slate-900',
            ].join(' ')}
          >
            <Search className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Research</span>
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'saved'}
            onClick={() => handleSelectTab('saved')}
            className={[
              'inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition-colors',
              activeTab === 'saved'
                ? 'bg-slate-900 text-white'
                : 'text-slate-600 hover:text-slate-900',
            ].join(' ')}
          >
            <Bookmark className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Saved Keywords</span>
          </button>
        </div>
      </header>

      {activeTab === 'research' ? (
        <KeywordResearchTab
          projectId={resolvedProjectId}
          defaultLocationCode={project?.location_code ?? 2840}
          defaultLanguageCode={project?.default_language ?? 'en'}
          isAuthenticated={isAuthenticated}
          onInspectSerp={(target) => setSerpDrawerState({ projectId: resolvedProjectId, target })}
        />
      ) : (
        <SavedKeywordsTab
          projectId={resolvedProjectId}
          isAuthenticated={isAuthenticated}
          onInspectSerp={(target) => setSerpDrawerState({ projectId: resolvedProjectId, target })}
        />
      )}

      <SerpDrawer
        projectId={resolvedProjectId}
        target={activeSerpTarget}
        onClose={() => setSerpDrawerState(null)}
      />
    </div>
  );
}
