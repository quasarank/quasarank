import { useQuery } from '@tanstack/react-query';
import {
  AlertCircle,
  AlertOctagon,
  AlertTriangle,
  ChevronDown,
  ChevronRight,
  Download,
  Info,
  Loader2,
  Search,
} from 'lucide-react';
import { useMemo, useState } from 'react';
import {
  UnauthorizedError,
  fetchAuditIssues,
  type AuditIssue,
  type IssueGroupCount,
  type IssueSeverity,
} from '../../lib/api';
import { formatIssueDetails, getAuditRuleSpec } from './auditCatalog';

const SEVERITY_ORDER: readonly IssueSeverity[] = ['critical', 'warning', 'info'];

const SEVERITY_META: Readonly<
  Record<
    IssueSeverity,
    { label: string; badgeClass: string; headerClass: string }
  >
> = {
  critical: {
    label: 'Critical',
    badgeClass: 'bg-red-50 text-red-700 ring-red-600/20',
    headerClass: 'text-red-800',
  },
  warning: {
    label: 'Warning',
    badgeClass: 'bg-amber-50 text-amber-800 ring-amber-600/20',
    headerClass: 'text-amber-900',
  },
  info: {
    label: 'Info',
    badgeClass: 'bg-sky-50 text-sky-700 ring-sky-600/20',
    headerClass: 'text-sky-900',
  },
};

function escapeCsvCell(value: string): string {
  if (/[",\r\n]/.test(value)) {
    return `"${value.replace(/"/g, '""')}"`;
  }
  return value;
}

function buildIssuesCsv(rows: readonly AuditIssue[]): string {
  const header = ['Severity', 'Issue Type', 'Rule Title', 'Page URL', 'Details'];
  const lines = [header.join(',')];
  for (const row of rows) {
    const spec = getAuditRuleSpec(row.issueType, row.severity);
    const details = formatIssueDetails(row.detailsJson);
    lines.push(
      [
        escapeCsvCell(row.severity),
        escapeCsvCell(row.issueType),
        escapeCsvCell(spec.title),
        escapeCsvCell(row.pageUrl),
        escapeCsvCell(details),
      ].join(','),
    );
  }
  return lines.join('\r\n');
}

interface IssueGroupAffectedUrlsProps {
  projectId: string;
  auditId: string;
  issueType: string;
  onInspectPage?: (pageId: string) => void;
}

function IssueGroupAffectedUrls({
  projectId,
  auditId,
  issueType,
  onInspectPage,
}: IssueGroupAffectedUrlsProps) {
  const [page, setPage] = useState(1);
  const pageSize = 100;

  const issuesQuery = useQuery({
    queryKey: ['audit-issues', projectId, auditId, issueType, page],
    queryFn: () => fetchAuditIssues(projectId, auditId, { issueType, page, pageSize }),
    retry: false,
  });

  if (issuesQuery.isLoading) {
    return (
      <div className="flex items-center gap-2 py-3 text-xs text-slate-500">
        <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
        <span>Loading affected URLs...</span>
      </div>
    );
  }

  if (issuesQuery.isError) {
    return (
      <div role="alert" className="flex items-center gap-2 py-2 text-xs text-red-700">
        <AlertCircle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
        <span>
          {issuesQuery.error instanceof Error
            ? issuesQuery.error.message
            : 'Unable to load affected URLs.'}
        </span>
      </div>
    );
  }

  const rows = issuesQuery.data?.rows ?? [];
  const totalCount = issuesQuery.data?.totalCount ?? 0;
  const totalPages = Math.max(1, Math.ceil(totalCount / pageSize));

  if (rows.length === 0) {
    return <p className="py-2 text-xs text-slate-500">No affected URLs recorded.</p>;
  }

  return (
    <div className="space-y-2">
      <ul className="divide-y divide-slate-200 rounded-lg border border-slate-200 bg-white">
        {rows.map((issue) => {
          const details = formatIssueDetails(issue.detailsJson);
          return (
            <li
              key={issue.id}
              className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs"
            >
              <div className="min-w-0 flex-1">
                {issue.pageId && onInspectPage ? (
                  <button
                    type="button"
                    onClick={() => onInspectPage(issue.pageId!)}
                    className="block max-w-full truncate text-left font-mono text-slate-900 underline-offset-2 hover:underline"
                    title={issue.pageUrl}
                  >
                    {issue.pageUrl}
                  </button>
                ) : (
                  <span
                    className="block max-w-full truncate font-mono text-slate-800"
                    title={issue.pageUrl}
                  >
                    {issue.pageUrl}
                  </span>
                )}
              </div>
              {details && (
                <span className="max-w-md truncate rounded bg-slate-100 px-2 py-0.5 font-mono text-[11px] text-slate-700">
                  {details}
                </span>
              )}
            </li>
          );
        })}
      </ul>

      {totalPages > 1 && (
        <div className="flex items-center justify-between pt-1 text-xs text-slate-600">
          <span>
            Page {page} of {totalPages} ({totalCount.toLocaleString('en-US')} items)
          </span>
          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={page <= 1}
              onClick={() => setPage((p) => Math.max(1, p - 1))}
              className="rounded border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              Previous
            </button>
            <button
              type="button"
              disabled={page >= totalPages}
              onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
              className="rounded border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
            >
              Next
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

export interface IssuesViewProps {
  projectId: string;
  auditId: string;
  issueGroups: IssueGroupCount[];
  onInspectPage?: (pageId: string) => void;
}

export function IssuesView({
  projectId,
  auditId,
  issueGroups,
  onInspectPage,
}: IssuesViewProps) {
  const [severityFilter, setSeverityFilter] = useState<'all' | IssueSeverity>('all');
  const [searchQuery, setSearchQuery] = useState('');
  const [expandedTypes, setExpandedTypes] = useState<ReadonlySet<string>>(() => new Set());
  const [exportingCsv, setExportingCsv] = useState(false);
  const [exportError, setExportError] = useState<string | null>(null);

  const severityCounts = useMemo(() => {
    const counts: Record<IssueSeverity, number> = { critical: 0, warning: 0, info: 0 };
    for (const group of issueGroups) {
      counts[group.severity] += group.count;
    }
    return counts;
  }, [issueGroups]);

  const groupedBySeverity = useMemo(() => {
    const queryLower = searchQuery.trim().toLowerCase();
    const buckets: Record<IssueSeverity, IssueGroupCount[]> = {
      critical: [],
      warning: [],
      info: [],
    };

    for (const group of issueGroups) {
      if (severityFilter !== 'all' && group.severity !== severityFilter) {
        continue;
      }
      if (queryLower) {
        const spec = getAuditRuleSpec(group.issueType, group.severity);
        const haystack = `${group.issueType} ${spec.title} ${spec.category}`.toLowerCase();
        if (!haystack.includes(queryLower)) {
          continue;
        }
      }
      buckets[group.severity].push(group);
    }

    for (const sev of SEVERITY_ORDER) {
      buckets[sev].sort((a, b) => {
        if (b.count !== a.count) {
          return b.count - a.count;
        }
        return a.issueType.localeCompare(b.issueType);
      });
    }

    return buckets;
  }, [issueGroups, severityFilter, searchQuery]);

  const visibleGroupCount =
    groupedBySeverity.critical.length +
    groupedBySeverity.warning.length +
    groupedBySeverity.info.length;

  function toggleGroup(issueType: string) {
    setExpandedTypes((prev) => {
      const next = new Set(prev);
      if (next.has(issueType)) {
        next.delete(issueType);
      } else {
        next.add(issueType);
      }
      return next;
    });
  }

  async function handleExportCsv() {
    setExportingCsv(true);
    setExportError(null);
    try {
      const exportPageSize = 2000;
      const allRows: AuditIssue[] = [];
      let page = 1;
      let totalCount = Number.POSITIVE_INFINITY;

      while (allRows.length < totalCount) {
        const res = await fetchAuditIssues(projectId, auditId, {
          severity: severityFilter === 'all' ? undefined : severityFilter,
          page,
          pageSize: exportPageSize,
        });
        totalCount = res.totalCount;
        if (res.rows.length === 0) {
          break;
        }
        allRows.push(...res.rows);
        if (allRows.length >= totalCount) {
          break;
        }
        page += 1;
      }

      const queryLower = searchQuery.trim().toLowerCase();
      const filteredRows = queryLower
        ? allRows.filter((row) => {
            const spec = getAuditRuleSpec(row.issueType, row.severity);
            return `${row.issueType} ${spec.title} ${spec.category} ${row.pageUrl}`
              .toLowerCase()
              .includes(queryLower);
          })
        : allRows;

      const csv = buildIssuesCsv(filteredRows);
      const blob = new Blob([csv], { type: 'text/csv;charset=utf-8' });
      const blobUrl = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = blobUrl;
      anchor.download = `site-audit-${auditId}-issues.csv`;
      document.body.appendChild(anchor);
      anchor.click();
      anchor.remove();
      URL.revokeObjectURL(blobUrl);
    } catch (error) {
      if (!(error instanceof UnauthorizedError)) {
        setExportError(error instanceof Error ? error.message : 'Unable to export issues CSV.');
      }
    } finally {
      setExportingCsv(false);
    }
  }

  function renderSeverityIcon(severity: IssueSeverity) {
    if (severity === 'critical') {
      return <AlertOctagon className="h-4 w-4 text-red-600" aria-hidden="true" />;
    }
    if (severity === 'warning') {
      return <AlertTriangle className="h-4 w-4 text-amber-600" aria-hidden="true" />;
    }
    return <Info className="h-4 w-4 text-sky-600" aria-hidden="true" />;
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs">
        <div className="flex flex-wrap items-center gap-2">
          {(['all', 'critical', 'warning', 'info'] as const).map((level) => {
            const active = severityFilter === level;
            const count =
              level === 'all'
                ? severityCounts.critical + severityCounts.warning + severityCounts.info
                : severityCounts[level];
            return (
              <button
                key={level}
                type="button"
                onClick={() => setSeverityFilter(level)}
                className={[
                  'inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium capitalize transition-colors',
                  active
                    ? 'bg-slate-900 text-white'
                    : 'border border-slate-200 bg-slate-50 text-slate-700 hover:bg-slate-100',
                ].join(' ')}
              >
                <span>{level}</span>
                <span className={active ? 'text-slate-300' : 'text-slate-500'}>({count})</span>
              </button>
            );
          })}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="relative">
            <Search
              className="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
              aria-hidden="true"
            />
            <input
              type="text"
              aria-label="Search audit rules"
              value={searchQuery}
              onChange={(event) => setSearchQuery(event.target.value)}
              placeholder="Filter rules..."
              className="w-52 rounded-lg border border-slate-300 py-1.5 pr-3 pl-8 text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
            />
          </div>

          <button
            type="button"
            disabled={exportingCsv || issueGroups.length === 0}
            onClick={() => void handleExportCsv()}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
          >
            {exportingCsv ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <Download className="h-3.5 w-3.5" aria-hidden="true" />
            )}
            <span>Export CSV</span>
          </button>
        </div>
      </div>

      {exportError && (
        <div
          role="alert"
          className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
        >
          {exportError}
        </div>
      )}

      {visibleGroupCount === 0 ? (
        <div className="rounded-xl border border-slate-200 bg-white px-6 py-10 text-center text-sm text-slate-600 shadow-xs">
          {issueGroups.length === 0
            ? 'No technical SEO issues detected for this audit.'
            : 'No issue groups match the active filter.'}
        </div>
      ) : (
        <div className="space-y-6">
          {SEVERITY_ORDER.map((severity) => {
            const groups = groupedBySeverity[severity];
            if (groups.length === 0) {
              return null;
            }
            const meta = SEVERITY_META[severity];
            return (
              <section key={severity} className="space-y-2.5">
                <div className="flex items-center gap-2">
                  {renderSeverityIcon(severity)}
                  <h2 className={`text-sm font-semibold ${meta.headerClass}`}>
                    {meta.label} ({groups.reduce((acc, item) => acc + item.count, 0)})
                  </h2>
                </div>

                <div className="space-y-2">
                  {groups.map((group) => {
                    const spec = getAuditRuleSpec(group.issueType, group.severity);
                    const isExpanded = expandedTypes.has(group.issueType);
                    return (
                      <div
                        key={group.issueType}
                        data-testid={`issue-group-${group.issueType}`}
                        className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs"
                      >
                        <button
                          type="button"
                          aria-expanded={isExpanded}
                          onClick={() => toggleGroup(group.issueType)}
                          className="flex w-full items-center justify-between gap-4 px-4 py-3 text-left hover:bg-slate-50"
                        >
                          <div className="flex min-w-0 items-center gap-3">
                            {isExpanded ? (
                              <ChevronDown
                                className="h-4 w-4 shrink-0 text-slate-400"
                                aria-hidden="true"
                              />
                            ) : (
                              <ChevronRight
                                className="h-4 w-4 shrink-0 text-slate-400"
                                aria-hidden="true"
                              />
                            )}
                            <div className="min-w-0">
                              <div className="flex flex-wrap items-center gap-2">
                                <span className="text-sm font-medium text-slate-900">
                                  {spec.title}
                                </span>
                                <span className="rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[11px] text-slate-600">
                                  {group.issueType}
                                </span>
                                <span className="text-xs text-slate-500">{spec.category}</span>
                              </div>
                            </div>
                          </div>

                          <span
                            className={`shrink-0 rounded-full px-2.5 py-0.5 text-xs font-semibold ring-1 ring-inset ${meta.badgeClass}`}
                          >
                            {group.count.toLocaleString('en-US')}
                          </span>
                        </button>

                        {isExpanded && (
                          <div className="space-y-4 border-t border-slate-200 bg-slate-50/70 px-4 py-4">
                            <div className="grid gap-3 md:grid-cols-2">
                              <div className="rounded-lg border border-slate-200 bg-white p-3">
                                <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                                  Why it matters
                                </h3>
                                <p className="mt-1 text-xs leading-relaxed text-slate-700">
                                  {spec.explanation}
                                </p>
                              </div>
                              <div className="rounded-lg border border-slate-200 bg-white p-3">
                                <h3 className="text-xs font-semibold tracking-wide text-slate-500 uppercase">
                                  How to fix
                                </h3>
                                <p className="mt-1 text-xs leading-relaxed text-slate-700">
                                  {spec.howToFix}
                                </p>
                              </div>
                            </div>

                            <div>
                              <h3 className="mb-2 text-xs font-semibold tracking-wide text-slate-500 uppercase">
                                Affected URLs
                              </h3>
                              <IssueGroupAffectedUrls
                                projectId={projectId}
                                auditId={auditId}
                                issueType={group.issueType}
                                onInspectPage={onInspectPage}
                              />
                            </div>
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              </section>
            );
          })}
        </div>
      )}
    </div>
  );
}
