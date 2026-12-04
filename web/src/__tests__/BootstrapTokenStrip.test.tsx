import '@testing-library/jest-dom/vitest';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { RouterProvider, createBrowserRouter, useSearchParams } from 'react-router';
import { AppShell } from '../components/AppShell';

class SilentEventSource {
  readyState = 0;
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  constructor(public url: string | URL) {}
  addEventListener(): void {}
  removeEventListener(): void {}
  close(): void {
    this.readyState = 2;
  }
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

// SearchParamsProbe updates the query the way the rank tracker, the GSC tab and
// the search performance tabs do: a functional setSearchParams updater.
function SearchParamsProbe() {
  const [searchParams, setSearchParams] = useSearchParams();
  return (
    <div>
      <span data-testid="probe-search">{searchParams.toString()}</span>
      <button
        type="button"
        onClick={() =>
          setSearchParams((prev) => {
            const next = new URLSearchParams(prev);
            next.set('config', 'b');
            return next;
          })
        }
      >
        Select tracker B
      </button>
    </div>
  );
}

describe('bootstrap token strip', () => {
  beforeEach(() => {
    vi.stubGlobal('EventSource', SilentEventSource);
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === 'string' ? input : input.toString();
        if (url === '/api/v1/auth/exchange' && init?.method === 'POST') {
          return jsonResponse({ authenticated: true }, 200);
        }
        if (url === '/api/v1/session') {
          return jsonResponse({ authenticated: true }, 200);
        }
        return jsonResponse({ error: 'not found' }, 404);
      }),
    );
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    window.history.replaceState(null, '', '/');
  });

  it('keeps ?token= out of the URL after a deep-link launch and a later setSearchParams', async () => {
    window.history.replaceState(null, '', '/projects/p1/rank-tracking?config=a&token=deep-link-token#panel');
    const router = createBrowserRouter([
      {
        path: '/',
        element: <AppShell />,
        children: [{ path: 'projects/:projectId/rank-tracking', element: <SearchParamsProbe /> }],
      },
    ]);
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(window.location.search).toBe('?config=a');
    });
    // The router's own location drops the token too, not only the address bar.
    await waitFor(() => {
      expect(screen.getByTestId('probe-search')).toHaveTextContent(/^config=a$/);
    });
    expect(router.state.location.search).toBe('?config=a');
    expect(window.location.hash).toBe('#panel');

    await userEvent.click(screen.getByRole('button', { name: 'Select tracker B' }));

    await waitFor(() => {
      expect(window.location.search).toBe('?config=b');
    });
    expect(window.location.search).not.toContain('token');
    expect(router.state.location.search).not.toContain('token');
  });
});
