import { Trash2 } from 'lucide-react';
import { Link } from 'react-router';
import { tableCellClass, tableHeaderCellClass } from '../first-party/format';
import type { ReportMetadata, ReportTemplate } from './api';
import { authorLabel, formatDateTime, formatKiB } from './reportsUtils';

interface ReportsTableProps {
  projectId: string;
  reports: ReportMetadata[];
  templates: ReportTemplate[];
  onDelete: (report: ReportMetadata) => void;
}

/** The metadata-only reports list; report HTML is never fetched here. */
export function ReportsTable({ projectId, reports, templates, onDelete }: ReportsTableProps) {
  const templateNames = new Map(templates.map((t) => [t.id, t.name]));
  return (
    <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-xs">
      <table aria-label="Reports" className="min-w-full divide-y divide-slate-200">
        <thead className="bg-slate-50">
          <tr>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Title
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Template
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Author
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-right`}>
              Size (KiB)
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Shared
            </th>
            <th scope="col" className={`${tableHeaderCellClass} text-left`}>
              Updated
            </th>
            <th scope="col" className={tableHeaderCellClass}>
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100">
          {reports.map((report) => (
            <tr key={report.id}>
              <td className={`${tableCellClass} max-w-xs truncate`}>
                <Link
                  to={`/projects/${projectId}/reports/${report.id}`}
                  className="font-medium text-slate-900 hover:underline"
                >
                  {report.title}
                </Link>
              </td>
              <td className={tableCellClass}>
                {report.template_id ? (templateNames.get(report.template_id) ?? 'Template') : '-'}
              </td>
              <td className={tableCellClass}>{authorLabel(report.created_by)}</td>
              <td className={`${tableCellClass} text-right`}>{formatKiB(report.size_bytes)}</td>
              <td className={tableCellClass}>
                {report.shared ? (
                  <span className="rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                    Shared
                  </span>
                ) : (
                  <span className="text-slate-400">-</span>
                )}
              </td>
              <td className={tableCellClass}>{formatDateTime(report.updated_at)}</td>
              <td className={`${tableCellClass} text-right`}>
                <button
                  type="button"
                  onClick={() => onDelete(report)}
                  aria-label={`Delete ${report.title}`}
                  className="rounded-md p-1 text-slate-500 hover:bg-red-50 hover:text-red-700"
                >
                  <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                </button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
