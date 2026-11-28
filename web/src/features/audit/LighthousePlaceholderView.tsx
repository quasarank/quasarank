import { Gauge } from 'lucide-react';
import type { Audit, AuditLighthouseResult } from '../../lib/api';

export interface LighthousePlaceholderViewProps {
  audit: Audit;
  lighthouse: AuditLighthouseResult[];
}

export function LighthousePlaceholderView({
  audit,
  lighthouse,
}: LighthousePlaceholderViewProps) {
  if (audit.lighthouseTotal === 0 && lighthouse.length === 0) {
    return (
      <section className="rounded-xl border border-slate-200 bg-white px-6 py-12 text-center shadow-xs">
        <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-xl bg-slate-100 text-slate-600">
          <Gauge className="h-6 w-6" aria-hidden="true" />
        </div>
        <h2 className="mt-4 text-base font-semibold text-slate-900">
          No Lighthouse sample recorded for this audit
        </h2>
        <p className="mx-auto mt-1.5 max-w-md text-sm text-slate-600">
          Phase 3 Lighthouse sampling was skipped because Lighthouse was disabled or no local Chrome
          / PageSpeed provider is configured. When enabled, template-sampled Mobile and Desktop Core
          Web Vitals (LCP, CLS, INP, TTFB) appear here.
        </p>
      </section>
    );
  }

  return (
    <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
      <div className="border-b border-slate-200 px-6 py-4">
        <h2 className="text-sm font-semibold text-slate-900">
          Lighthouse Performance Samples ({lighthouse.length})
        </h2>
      </div>
      <div className="overflow-x-auto">
        <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
          <thead className="bg-slate-50">
            <tr>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">Page</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">Strategy</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">Perf</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">A11y</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">BP</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">SEO</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">LCP</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">CLS</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">INP</th>
              <th className="px-4 py-3 font-medium text-slate-500 uppercase">TTFB</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-200 bg-white font-mono">
            {lighthouse.map((row) => (
              <tr key={row.id}>
                <td className="max-w-xs truncate px-4 py-2.5 text-slate-900">
                  {row.pageUrl ?? row.pageId}
                </td>
                <td className="px-4 py-2.5 font-sans capitalize text-slate-700">{row.strategy}</td>
                <td className="px-4 py-2.5">{row.performanceScore ?? '-'}</td>
                <td className="px-4 py-2.5">{row.accessibilityScore ?? '-'}</td>
                <td className="px-4 py-2.5">{row.bestPracticesScore ?? '-'}</td>
                <td className="px-4 py-2.5">{row.seoScore ?? '-'}</td>
                <td className="px-4 py-2.5">
                  {row.lcpMs !== null ? `${Math.round(row.lcpMs)} ms` : '-'}
                </td>
                <td className="px-4 py-2.5">{row.cls !== null ? row.cls.toFixed(3) : '-'}</td>
                <td className="px-4 py-2.5">
                  {row.inpMs !== null ? `${Math.round(row.inpMs)} ms` : '-'}
                </td>
                <td className="px-4 py-2.5">
                  {row.ttfbMs !== null ? `${Math.round(row.ttfbMs)} ms` : '-'}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}
