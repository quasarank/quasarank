import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useState } from 'react';
import { RouterProvider, createBrowserRouter, createMemoryRouter } from 'react-router';
import { AppShell } from './components/AppShell';
import { AuditDetailPage } from './features/audit/AuditDetailPage';
import { AuditListPage, AuditRouteRedirect } from './features/audit/AuditListPage';
import { JobsSchedulesPage } from './pages/JobsSchedulesPage';
import { OnboardingWizardPage } from './pages/OnboardingWizardPage';
import { ProjectContextPage } from './pages/ProjectContextPage';
import { ProjectsPage } from './pages/ProjectsPage';
import { StatusShell } from './pages/StatusShell';
import { WorkspaceRedirect } from './pages/WorkspaceRedirect';

export interface AppProps {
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
      { path: 'projects/:projectId/audit', element: <AuditRouteRedirect /> },
      { path: 'projects/:projectId/audits', element: <AuditListPage /> },
      { path: 'projects/:projectId/audits/:auditId', element: <AuditDetailPage /> },
      { path: 'projects/:projectId/audits/:auditId/pages/:pageId', element: <AuditDetailPage /> },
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
