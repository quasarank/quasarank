import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import '../index.css';

export interface LabWidgetData {
  title?: string;
  summary?: string;
  metrics?: Record<string, string | number>;
}

declare global {
  interface Window {
    __LAB_WIDGET_DATA__?: LabWidgetData;
  }
}

function WidgetApp() {
  const payload = window.__LAB_WIDGET_DATA__;
  const title = payload?.title ?? 'Quasarank Offline Widget';
  const summary = payload?.summary ?? 'Waiting for embedded widget payload.';
  const metricEntries = Object.entries(payload?.metrics ?? {});

  return (
    <main className="min-h-screen bg-slate-50 p-4 text-slate-900">
      <section className="mx-auto max-w-xl rounded-xl border border-slate-200 bg-white p-5 shadow-xs">
        <h1 className="text-base font-semibold text-slate-900">{title}</h1>
        <p className="mt-1 text-sm text-slate-600">{summary}</p>
        {metricEntries.length > 0 && (
          <dl className="mt-4 grid grid-cols-2 gap-3 border-t border-slate-100 pt-4">
            {metricEntries.map(([label, value]) => (
              <div key={label} className="rounded-lg bg-slate-50 px-3 py-2">
                <dt className="text-xs text-slate-500">{label}</dt>
                <dd className="mt-0.5 font-mono text-sm font-semibold text-slate-900">
                  {String(value)}
                </dd>
              </div>
            ))}
          </dl>
        )}
      </section>
    </main>
  );
}

const mountNode = document.getElementById('widget-root');
if (mountNode) {
  createRoot(mountNode).render(
    <StrictMode>
      <WidgetApp />
    </StrictMode>,
  );
}
