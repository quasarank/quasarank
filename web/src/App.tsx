import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useState } from 'react';
import { RouterProvider, createBrowserRouter, createMemoryRouter } from 'react-router';
import { AppShell } from './components/AppShell';
import { AiVisibilityPage } from './features/ai-visibility/AiVisibilityPage';
import { AuditDetailPage } from './features/audit/AuditDetailPage';
import { AuditListPage, AuditRouteRedirect } from './features/audit/AuditListPage';
import { BacklinksPage } from './features/backlinks/BacklinksPage';
import { DomainPage } from './features/domain/DomainPage';
import { IntegrationsPage } from './features/first-party/IntegrationsPage';
import { SearchPerformancePage } from './features/first-party/SearchPerformancePage';
import { KeywordsPage } from './features/keywords/KeywordsPage';
import { RankTrackingPage } from './features/rank-tracking/RankTrackingPage';
import { JobsSchedulesPage } from './pages/JobsSchedulesPage';
import { OnboardingWizardPage } from './pages/OnboardingWizardPage';
import { ProjectContextPage } from './pages/ProjectContextPage';
import { ProjectsPage } from './pages/ProjectsPage';
import { StatusShell } from './pages/StatusShell';
import { WorkspaceRedirect } from './pages/WorkspaceRedirect';
import { DashboardPage } from './pages/DashboardPage';
import { EmbedsPage } from './pages/EmbedsPage';
import { ReportsPage } from './pages/ReportsPage';

interface AppProps {
  initialEntries?: string[];
}

const routes = [
  {
    path: '/',
    element: <AppShell />,
    children: [
      { index: true, element: <WorkspaceRedirect /> },
      { path: 'onboarding', element: <OnboardingWizardPage /> },
      { path: 'projects', element: <ProjectsPage /> },
      { path: 'projects/:projectId/context', element: <ProjectContextPage /> },
      { path: 'projects/:projectId/keywords', element: <KeywordsPage /> },
      { path: 'projects/:projectId/domain', element: <DomainPage /> },
      { path: 'projects/:projectId/audit', element: <AuditRouteRedirect /> },
      { path: 'projects/:projectId/audits', element: <AuditListPage /> },
      { path: 'projects/:projectId/audits/:auditId', element: <AuditDetailPage /> },
      { path: 'projects/:projectId/audits/:auditId/pages/:pageId', element: <AuditDetailPage /> },
      { path: 'projects/:projectId/backlinks', element: <BacklinksPage /> },
      { path: 'projects/:projectId/ai-visibility', element: <AiVisibilityPage /> },
      {
        path: 'projects/:projectId/ai-visibility/prompts/:promptId',
        element: <AiVisibilityPage />,
      },
      { path: 'projects/:projectId/search-performance', element: <SearchPerformancePage /> },
      { path: 'projects/:projectId/integrations', element: <IntegrationsPage /> },
      { path: 'projects/:projectId/rank-tracking', element: <RankTrackingPage /> },
      { path: 'projects/:projectId/dashboard', element: <DashboardPage /> },
      { path: 'projects/:projectId/reports', element: <ReportsPage /> },
      { path: 'projects/:projectId/reports/:reportId', element: <ReportsPage /> },
      { path: 'projects/:projectId/embeds', element: <EmbedsPage /> },
      { path: 'jobs', element: <JobsSchedulesPage /> },
      { path: 'status', element: <StatusShell /> },
      { path: '*', element: <WorkspaceRedirect /> },
    ],
  },
];

export function App({ initialEntries }: AppProps) {
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: {
            retry: false,
          },
        },
      }),
  );

  const [router] = useState(() =>
    initialEntries ? createMemoryRouter(routes, { initialEntries }) : createBrowserRouter(routes),
  );

  return (
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
}
