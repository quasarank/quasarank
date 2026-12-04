import type { SearchConsoleNotConnected } from './contracts';
import { projectIdOf, type WidgetHost, type WidgetSnapshot } from './host';
import { safeHttpUrl } from './safeUrl';
import { buttonClass, primaryButtonClass } from './widgetParts';

// The Search Console not-connected state (spec 5.3 E.2). The MCP prompt
// carries a local connectUrl ("Connect in Quasarank"); the public embed shape
// carries none, so the embed shows a plain notice with no link.

const REASON_TEXT: Record<string, string> = {
  not_connected: 'Google Search Console is not connected for this project.',
  property_not_selected: 'Google is connected, but no Search Console site is selected for this project.',
  requires_reconnect: 'The Google connection for this project needs to be renewed.',
  api_disabled: 'The Search Console API is disabled for the connected Google project.',
  site_inaccessible: 'The connected Google account cannot access the selected Search Console site.',
  auth_config_missing: 'Google sign-in is not configured for this Quasarank instance.',
  not_configured: 'Search Console data is not available for this view.',
};

export function SearchConsoleConnection({
  host,
  snapshot,
  data,
}: {
  host: WidgetHost;
  snapshot: WidgetSnapshot;
  data: SearchConsoleNotConnected;
}) {
  const connectUrl = host.readOnly ? null : safeHttpUrl(data.connectUrl);
  const conversation = host.readOnly ? undefined : host.conversation;
  const message =
    (data.reason !== undefined ? REASON_TEXT[data.reason] : undefined) ?? 'Search Console data is not available right now.';

  function researchInstead() {
    if (!conversation) {
      return;
    }
    void conversation
      .ask('Search Console is not connected. Research keyword ideas for this project instead.', {
        projectId: projectIdOf(snapshot),
        reason: data.reason ?? null,
      })
      .catch(() => {
        // The host may decline the message.
      });
  }

  return (
    <section className="space-y-3" aria-label="Search Console connection">
      <p role="status" className="rounded-md border border-slate-200 bg-slate-50 px-3 py-2 text-xs text-slate-700">
        {message}
      </p>
      <div className="flex flex-wrap gap-2">
        {connectUrl !== null ? (
          <button type="button" className={primaryButtonClass} onClick={() => host.openLink(connectUrl)}>
            Connect in Quasarank
          </button>
        ) : null}
        <button
          type="button"
          className={buttonClass}
          disabled={host.busy}
          onClick={() => void host.call(snapshot.context)}
        >
          Check connection
        </button>
        {conversation ? (
          <button type="button" className={buttonClass} onClick={researchInstead}>
            Research a keyword instead
          </button>
        ) : null}
      </div>
    </section>
  );
}
