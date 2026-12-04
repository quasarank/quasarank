import { RankTrackerWidget } from './RankTrackerWidget';
import { SearchConsoleWidget } from './SearchConsoleWidget';
import { SerpWidget } from './SerpWidget';
import { WidgetTool, type WidgetHost } from './host';
import { Notice } from './widgetParts';

// The one widget layer both hosts render (spec 5.1): host state banners, then
// the view for the snapshot's source tool.

export function WidgetBody({ host, title }: { host: WidgetHost; title?: string }) {
  const snapshot = host.snapshot;
  return (
    <main className="min-h-screen p-3 text-slate-900">
      <div className="mx-auto max-w-5xl space-y-3 rounded-lg border border-slate-200 bg-white p-4 shadow-xs">
        {title ? <h1 className="text-base font-semibold text-slate-900">{title}</h1> : null}
        {host.error !== null ? <Notice tone="warn">{host.error}</Notice> : null}
        {host.busy ? (
          <p aria-live="polite" className="text-xs text-slate-500">
            Loading...
          </p>
        ) : null}
        {snapshot === null ? (
          !host.busy && host.error === null ? (
            <p className="text-xs text-slate-500">Waiting for Quasarank results...</p>
          ) : null
        ) : snapshot.context.tool === WidgetTool.Serp ? (
          <SerpWidget host={host} snapshot={snapshot} />
        ) : snapshot.context.tool === WidgetTool.SearchConsole ? (
          <SearchConsoleWidget host={host} snapshot={snapshot} />
        ) : snapshot.context.tool === WidgetTool.RankTracker ? (
          <RankTrackerWidget host={host} snapshot={snapshot} />
        ) : (
          <Notice tone="warn">This result could not be displayed.</Notice>
        )}
      </div>
    </main>
  );
}
