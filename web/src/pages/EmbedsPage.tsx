import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, CodeXml, Loader2, Plus } from 'lucide-react';
import { useState } from 'react';
import { Navigate, useParams } from 'react-router';
import { useWorkspace } from '../components/AppShell';
import { ConfirmDialog } from '../components/ConfirmDialog';
import {
  createEmbed,
  listEmbeds,
  revokeEmbed,
  type CreateEmbedInput,
  type EmbedView,
  type EmbedsListResponse,
} from '../features/embeds/api';
import { CreateEmbedModal } from '../features/embeds/CreateEmbedModal';
import { EmbedSecretPanel } from '../features/embeds/EmbedSecretPanel';
import { EmbedsTable } from '../features/embeds/EmbedsTable';
import { errorText } from '../features/first-party/api';
import { primaryButtonClass } from '../features/first-party/format';

function embedsQueryKey(projectId: string) {
  return ['embeds', projectId] as const;
}

function EmbedsSettings({ projectId }: { projectId: string }) {
  const { isAuthenticated } = useWorkspace();
  const queryClient = useQueryClient();
  const [createOpen, setCreateOpen] = useState(false);
  const [pendingRevoke, setPendingRevoke] = useState<EmbedView | null>(null);

  const embedsQuery = useQuery({
    queryKey: embedsQueryKey(projectId),
    queryFn: () => listEmbeds(projectId, true),
    enabled: isAuthenticated,
    retry: false,
  });

  function storeEmbed(next: EmbedView) {
    queryClient.setQueryData<EmbedsListResponse>(embedsQueryKey(projectId), (prev) => {
      if (!prev) {
        return { embeds: [next] };
      }
      const exists = prev.embeds.some((e) => e.id === next.id);
      return {
        embeds: exists ? prev.embeds.map((e) => (e.id === next.id ? next : e)) : [next, ...prev.embeds],
      };
    });
  }

  // The raw token lives only in this mutation's result: gcTime 0 drops it from
  // the mutation cache, and reset() on panel close drops it from the observer.
  const create = useMutation({
    mutationFn: (input: CreateEmbedInput) => createEmbed(projectId, input),
    gcTime: 0,
    onSuccess: (res) => {
      setCreateOpen(false);
      storeEmbed(res.embed);
    },
  });

  const revoke = useMutation({
    mutationFn: (embedId: string) => revokeEmbed(projectId, embedId),
    onSuccess: (res) => {
      setPendingRevoke(null);
      storeEmbed(res.embed);
    },
  });

  const embeds = embedsQuery.data?.embeds ?? [];

  return (
    <div data-testid="embeds-page" data-project-id={projectId} className="mx-auto max-w-5xl space-y-6 px-6 py-8">
      <header className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex items-center gap-2">
            <CodeXml className="h-5 w-5 text-slate-700" aria-hidden="true" />
            <h1 className="text-xl font-semibold text-slate-900">Embeds</h1>
          </div>
          <p className="mt-1 text-sm text-slate-600">
            Read-only SEO widgets for internal pages and client portals. Each embed has its own
            revocable link and never exposes your session.
          </p>
        </div>
        <button
          type="button"
          onClick={() => {
            create.reset();
            setCreateOpen(true);
          }}
          className={primaryButtonClass}
        >
          <Plus className="h-3.5 w-3.5" aria-hidden="true" />
          New Embed
        </button>
      </header>

      {embedsQuery.isPending && isAuthenticated && (
        <p className="flex items-center gap-2 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
          Loading embeds...
        </p>
      )}
      {embedsQuery.isError && (
        <p
          role="alert"
          className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
          {errorText(embedsQuery.error)}
        </p>
      )}
      {embedsQuery.data && embeds.length === 0 && (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
          <p className="text-sm font-medium text-slate-900">No embeds yet</p>
          <p className="mt-1 text-sm text-slate-500">
            Create a Rank Overview, Search Console Performance or SERP Results widget to share read-only.
          </p>
        </div>
      )}
      {embeds.length > 0 && <EmbedsTable embeds={embeds} onRevoke={setPendingRevoke} />}

      <CreateEmbedModal
        open={createOpen}
        pending={create.isPending}
        error={create.isError ? create.error : null}
        onOpenChange={setCreateOpen}
        onCreate={(input) => create.mutate(input)}
      />
      <EmbedSecretPanel result={create.data ?? null} onClose={() => create.reset()} />
      <ConfirmDialog
        open={pendingRevoke !== null}
        title="Revoke embed"
        description={`Revoke "${pendingRevoke?.title ?? ''}"? Its link returns 404 at once, and this cannot be undone.`}
        confirmLabel="Revoke"
        pending={revoke.isPending}
        error={revoke.isError ? errorText(revoke.error) : null}
        onConfirm={() => {
          if (pendingRevoke) {
            revoke.mutate(pendingRevoke.id);
          }
        }}
        onOpenChange={(open) => {
          if (!open) {
            setPendingRevoke(null);
            revoke.reset();
          }
        }}
      />
    </div>
  );
}

export function EmbedsPage() {
  const { projectId } = useParams<{ projectId: string }>();
  if (!projectId) {
    return <Navigate to="/projects" replace />;
  }
  return <EmbedsSettings key={projectId} projectId={projectId} />;
}
