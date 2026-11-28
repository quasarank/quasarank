import * as Dialog from '@radix-ui/react-dialog';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  AlertCircle,
  CalendarClock,
  Check,
  Clock,
  Eye,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Trash2,
  X,
  XCircle,
} from 'lucide-react';
import { useMemo, useState, type FormEvent } from 'react';
import { useWorkspace } from '../components/AppShell';
import {
  JobProgressSchema,
  cancelJob,
  createSchedule,
  deleteSchedule,
  getJob,
  isJobActive,
  listJobs,
  listSchedules,
  retryJob,
  runCronTick,
  triggerSchedule,
  updateSchedule,
  type CronTickResponse,
  type JobStatus,
  type JobSummary,
  type MisfirePolicy,
  type Schedule,
  type ScheduleKind,
  type UpdateScheduleInput,
} from '../lib/api';

const ALL_JOB_STATUSES: readonly JobStatus[] = [
  'queued',
  'running',
  'sleeping',
  'finalizing',
  'completed',
  'partial',
  'failed',
  'cancelled',
];

function jobStatusBadgeClass(status: JobStatus): string {
  switch (status) {
    case 'queued':
      return 'bg-slate-100 text-slate-700 ring-slate-500/20';
    case 'running':
      return 'bg-indigo-50 text-indigo-700 ring-indigo-600/20';
    case 'sleeping':
      return 'bg-amber-50 text-amber-800 ring-amber-600/20';
    case 'finalizing':
      return 'bg-violet-50 text-violet-700 ring-violet-600/20';
    case 'completed':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
    case 'partial':
      return 'bg-amber-50 text-amber-700 ring-amber-600/20';
    case 'failed':
      return 'bg-red-50 text-red-700 ring-red-600/20';
    case 'cancelled':
      return 'bg-slate-200 text-slate-700 ring-slate-500/20';
  }
}

function stepStatusBadgeClass(status: 'running' | 'completed' | 'failed' | 'skipped'): string {
  switch (status) {
    case 'completed':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
    case 'running':
      return 'bg-indigo-50 text-indigo-700 ring-indigo-600/20';
    case 'failed':
      return 'bg-red-50 text-red-700 ring-red-600/20';
    case 'skipped':
      return 'bg-slate-100 text-slate-600 ring-slate-500/20';
  }
}

function formatUtcTimestamp(iso: string | null | undefined): string {
  if (!iso) {
    return '-';
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return `${date.toISOString().slice(0, 19).replace('T', ' ')} UTC`;
}

function formatJsonBlock(value: unknown): string {
  if (value === null || value === undefined) {
    return 'null';
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

function isSystemSchedule(schedule: Schedule): boolean {
  return schedule.name === 'system_daily_maintenance' || schedule.project_id === null;
}

interface ScheduleFormState {
  projectId: string;
  name: string;
  jobType: string;
  scheduleKind: ScheduleKind;
  cronExpr: string;
  intervalSeconds: string;
  timezone: string;
  misfirePolicy: MisfirePolicy;
  payloadJson: string;
  enabled: boolean;
}

function makeDefaultScheduleForm(defaultProjectId: string): ScheduleFormState {
  return {
    projectId: defaultProjectId,
    name: '',
    jobType: 'maintenance_prune',
    scheduleKind: 'cron',
    cronExpr: '0 6 * * 1',
    intervalSeconds: '3600',
    timezone: 'UTC',
    misfirePolicy: 'coalesce_one',
    payloadJson: '{}',
    enabled: true,
  };
}

export function JobsSchedulesPage() {
  const queryClient = useQueryClient();
  const { projects, activeProjectId, isAuthenticated, sseStatus } = useWorkspace();

  const [activeTab, setActiveTab] = useState<'jobs' | 'schedules'>('jobs');

  // Jobs tab filters
  const [projectFilter, setProjectFilter] = useState('');
  const [jobTypeFilter, setJobTypeFilter] = useState('');
  const [statusFilter, setStatusFilter] = useState<JobStatus | ''>('');

  // Inspect drawer state
  const [inspectedJobId, setInspectedJobId] = useState<string | null>(null);

  // Schedules tab modals & banners
  const [scheduleModalOpen, setScheduleModalOpen] = useState(false);
  const [editingSchedule, setEditingSchedule] = useState<Schedule | null>(null);
  const [deletingSchedule, setDeletingSchedule] = useState<Schedule | null>(null);
  const [scheduleForm, setScheduleForm] = useState<ScheduleFormState>(() =>
    makeDefaultScheduleForm(activeProjectId ?? ''),
  );
  const [scheduleFormError, setScheduleFormError] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [tickReport, setTickReport] = useState<CronTickResponse | null>(null);

  const projectNamesById = useMemo(() => {
    const map = new Map<string, string>();
    for (const project of projects) {
      map.set(project.id, project.name);
    }
    return map;
  }, [projects]);

  const trimmedJobTypeFilter = jobTypeFilter.trim();

  const jobsQuery = useQuery({
    queryKey: [
      'jobs',
      {
        projectId: projectFilter,
        jobType: trimmedJobTypeFilter,
        status: statusFilter,
      },
    ],
    queryFn: () =>
      listJobs({
        project_id: projectFilter || undefined,
        job_type: trimmedJobTypeFilter || undefined,
        status: statusFilter || undefined,
      }),
    enabled: isAuthenticated,
    retry: false,
  });

  const inspectQuery = useQuery({
    queryKey: ['job', inspectedJobId],
    queryFn: () => getJob(inspectedJobId!),
    enabled: isAuthenticated && inspectedJobId !== null,
    retry: false,
  });

  const schedulesQuery = useQuery({
    queryKey: ['schedules'],
    queryFn: () => listSchedules(),
    enabled: isAuthenticated,
    retry: false,
  });

  const knownJobTypes = useMemo(() => {
    const set = new Set<string>(['maintenance_prune']);
    for (const job of jobsQuery.data?.jobs ?? []) {
      set.add(job.job_type);
    }
    for (const sched of schedulesQuery.data ?? []) {
      set.add(sched.job_type);
    }
    return Array.from(set).sort();
  }, [jobsQuery.data?.jobs, schedulesQuery.data]);

  const cancelMutation = useMutation({
    mutationFn: (jobId: string) => cancelJob(jobId),
    onSuccess: (updated) => {
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['jobs'] });
      void queryClient.invalidateQueries({ queryKey: ['job', updated.id] });
    },
    onError: (error) => {
      setActionError(error instanceof Error ? error.message : 'Unable to cancel job.');
    },
  });

  const retryMutation = useMutation({
    mutationFn: (jobId: string) => retryJob(jobId),
    onSuccess: () => {
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['jobs'] });
    },
    onError: (error) => {
      setActionError(error instanceof Error ? error.message : 'Unable to retry job.');
    },
  });

  const tickMutation = useMutation({
    mutationFn: () => runCronTick(),
    onSuccess: (report) => {
      setActionError(null);
      setTickReport(report);
      void queryClient.invalidateQueries({ queryKey: ['jobs'] });
      void queryClient.invalidateQueries({ queryKey: ['schedules'] });
    },
    onError: (error) => {
      setActionError(error instanceof Error ? error.message : 'Unable to execute cron tick.');
    },
  });

  const toggleScheduleMutation = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      updateSchedule(id, { enabled }),
    onSuccess: () => {
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['schedules'] });
    },
    onError: (error) => {
      setActionError(error instanceof Error ? error.message : 'Unable to toggle schedule.');
    },
  });

  const triggerScheduleMutation = useMutation({
    mutationFn: (scheduleId: string) => triggerSchedule(scheduleId),
    onSuccess: () => {
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['jobs'] });
      void queryClient.invalidateQueries({ queryKey: ['schedules'] });
    },
    onError: (error) => {
      setActionError(error instanceof Error ? error.message : 'Unable to trigger schedule.');
    },
  });

  const createScheduleMutation = useMutation({
    mutationFn: (input: Parameters<typeof createSchedule>[0]) => createSchedule(input),
    onSuccess: () => {
      setScheduleModalOpen(false);
      setEditingSchedule(null);
      setScheduleFormError(null);
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['schedules'] });
    },
    onError: (error) => {
      setScheduleFormError(error instanceof Error ? error.message : 'Unable to create schedule.');
    },
  });

  const updateScheduleMutation = useMutation({
    mutationFn: ({
      scheduleId,
      patch,
    }: {
      scheduleId: string;
      patch: Parameters<typeof updateSchedule>[1];
    }) => updateSchedule(scheduleId, patch),
    onSuccess: () => {
      setScheduleModalOpen(false);
      setEditingSchedule(null);
      setScheduleFormError(null);
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['schedules'] });
    },
    onError: (error) => {
      setScheduleFormError(error instanceof Error ? error.message : 'Unable to update schedule.');
    },
  });

  const deleteScheduleMutation = useMutation({
    mutationFn: (scheduleId: string) => deleteSchedule(scheduleId),
    onSuccess: () => {
      setDeletingSchedule(null);
      setActionError(null);
      void queryClient.invalidateQueries({ queryKey: ['schedules'] });
    },
    onError: (error) => {
      setDeletingSchedule(null);
      setActionError(error instanceof Error ? error.message : 'Unable to delete schedule.');
    },
  });

  function openNewScheduleModal() {
    setEditingSchedule(null);
    setScheduleForm(makeDefaultScheduleForm(activeProjectId ?? projects[0]?.id ?? ''));
    setScheduleFormError(null);
    setScheduleModalOpen(true);
  }

  function openEditScheduleModal(schedule: Schedule) {
    setEditingSchedule(schedule);
    setScheduleForm({
      projectId: schedule.project_id ?? '',
      name: schedule.name,
      jobType: schedule.job_type,
      scheduleKind: schedule.schedule_kind,
      cronExpr: schedule.cron_expr ?? '0 6 * * 1',
      intervalSeconds: String(schedule.interval_seconds ?? 3600),
      timezone: schedule.timezone,
      misfirePolicy: schedule.misfire_policy,
      payloadJson: formatJsonBlock(schedule.payload_json ?? {}),
      enabled: schedule.enabled,
    });
    setScheduleFormError(null);
    setScheduleModalOpen(true);
  }

  function handleScheduleFormSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = scheduleForm.name.trim();
    if (!trimmedName) {
      setScheduleFormError('Schedule name is required.');
      return;
    }
    const trimmedJobType = scheduleForm.jobType.trim();
    if (!editingSchedule && !trimmedJobType) {
      setScheduleFormError('Job type is required.');
      return;
    }

    let parsedPayload: Record<string, unknown>;
    try {
      const raw: unknown = JSON.parse(scheduleForm.payloadJson.trim() || '{}');
      if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) {
        setScheduleFormError('Payload JSON must be a JSON object.');
        return;
      }
      parsedPayload = raw as Record<string, unknown>;
    } catch {
      setScheduleFormError('Payload JSON is not valid JSON.');
      return;
    }

    let cronExpr: string | undefined;
    let intervalSeconds: number | undefined;
    if (scheduleForm.scheduleKind === 'cron') {
      const trimmedCron = scheduleForm.cronExpr.trim();
      if (!trimmedCron) {
        setScheduleFormError('Cron expression is required for cron schedules.');
        return;
      }
      cronExpr = trimmedCron;
    } else {
      const sec = Number(scheduleForm.intervalSeconds);
      if (!Number.isInteger(sec) || sec < 60) {
        setScheduleFormError('Interval seconds must be an integer >= 60.');
        return;
      }
      intervalSeconds = sec;
    }

    const normalizedTz = scheduleForm.timezone.trim() || 'UTC';
    setScheduleFormError(null);
    if (editingSchedule) {
      const patch: UpdateScheduleInput = {
        name: trimmedName,
        payload_json: parsedPayload,
        misfire_policy: scheduleForm.misfirePolicy,
        enabled: scheduleForm.enabled,
      };
      const kindChanged = scheduleForm.scheduleKind !== editingSchedule.schedule_kind;
      if (kindChanged) {
        patch.schedule_kind = scheduleForm.scheduleKind;
        if (scheduleForm.scheduleKind === 'cron') {
          patch.cron_expr = cronExpr;
        } else {
          patch.interval_seconds = intervalSeconds;
        }
      } else if (scheduleForm.scheduleKind === 'cron') {
        if (cronExpr !== (editingSchedule.cron_expr ?? undefined)) {
          patch.cron_expr = cronExpr;
        }
      } else if (intervalSeconds !== (editingSchedule.interval_seconds ?? undefined)) {
        patch.interval_seconds = intervalSeconds;
      }
      if (normalizedTz !== editingSchedule.timezone) {
        patch.timezone = normalizedTz;
      }

      updateScheduleMutation.mutate({
        scheduleId: editingSchedule.id,
        patch,
      });
    } else {
      createScheduleMutation.mutate({
        project_id: scheduleForm.projectId || undefined,
        name: trimmedName,
        job_type: trimmedJobType,
        payload_json: parsedPayload,
        schedule_kind: scheduleForm.scheduleKind,
        cron_expr: cronExpr,
        interval_seconds: intervalSeconds,
        timezone: normalizedTz,
        misfire_policy: scheduleForm.misfirePolicy,
        enabled: scheduleForm.enabled,
      });
    }
  }

  const jobs = jobsQuery.data?.jobs ?? [];
  const totalJobs = jobsQuery.data?.total ?? jobs.length;
  const schedules = schedulesQuery.data ?? [];
  const customSchedulesCount = schedules.filter((s) => !isSystemSchedule(s)).length;
  const hasJobFilters = Boolean(projectFilter || trimmedJobTypeFilter || statusFilter);

  const inspectedJob = inspectQuery.data?.job ?? null;
  const inspectedSteps = inspectQuery.data?.steps ?? [];

  function resolveProjectLabel(projectId: string | null): string {
    if (!projectId) {
      return 'System';
    }
    return projectNamesById.get(projectId) ?? `${projectId.slice(0, 8)}...`;
  }

  function renderJobProgress(job: JobSummary) {
    const parsed = JobProgressSchema.safeParse(job.progress_json);
    if (!parsed.success) {
      return <span className="text-xs text-slate-400">-</span>;
    }
    const { phase, completed, total, message } = parsed.data;
    const hasNumericBar =
      typeof completed === 'number' && typeof total === 'number' && total > 0;
    const clampedCompleted = hasNumericBar ? Math.max(0, Math.min(completed, total)) : 0;
    const pct = hasNumericBar ? Math.round((clampedCompleted / total) * 100) : 0;

    if (!phase && !hasNumericBar && !message) {
      return <span className="text-xs text-slate-400">-</span>;
    }

    return (
      <div className="min-w-36 space-y-1">
        <div className="flex items-center justify-between gap-2 text-xs">
          <span className="truncate font-medium text-slate-700">{phase ?? message ?? 'active'}</span>
          {hasNumericBar && (
            <span className="shrink-0 font-mono text-[11px] text-slate-500">
              {completed} / {total}
            </span>
          )}
        </div>
        {hasNumericBar && (
          <div
            role="progressbar"
            aria-label={`Progress for ${job.job_type}`}
            aria-valuemin={0}
            aria-valuemax={total}
            aria-valuenow={completed}
            className="h-1.5 w-full overflow-hidden rounded-full bg-slate-200"
          >
            <div
              className="h-full rounded-full bg-indigo-600 transition-all"
              style={{ width: `${pct}%` }}
            />
          </div>
        )}
      </div>
    );
  }

  return (
    <div
      data-testid="jobs-schedules-route"
      className="mx-auto max-w-6xl space-y-6 px-6 py-8"
    >
      <header className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-xl font-semibold text-slate-900">Jobs &amp; Schedules</h1>
          <p className="mt-1 text-sm text-slate-600">
            Monitor background job execution in real time (SSE: {sseStatus}) and manage recurring
            local schedules.
          </p>
        </div>

        <div
          role="tablist"
          aria-label="Jobs and schedules sections"
          className="inline-flex rounded-lg border border-slate-200 bg-white p-1 shadow-xs"
        >
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'jobs'}
            onClick={() => setActiveTab('jobs')}
            className={[
              'inline-flex items-center gap-1.5 rounded-md px-3.5 py-1.5 text-xs font-medium transition-colors',
              activeTab === 'jobs'
                ? 'bg-slate-900 text-white'
                : 'text-slate-600 hover:text-slate-900',
            ].join(' ')}
          >
            <Clock className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Jobs ({totalJobs})</span>
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'schedules'}
            onClick={() => setActiveTab('schedules')}
            className={[
              'inline-flex items-center gap-1.5 rounded-md px-3.5 py-1.5 text-xs font-medium transition-colors',
              activeTab === 'schedules'
                ? 'bg-slate-900 text-white'
                : 'text-slate-600 hover:text-slate-900',
            ].join(' ')}
          >
            <CalendarClock className="h-3.5 w-3.5" aria-hidden="true" />
            <span>Schedules ({schedules.length})</span>
          </button>
        </div>
      </header>

      {actionError && (
        <div
          role="alert"
          className="flex items-start justify-between gap-3 rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          <div className="flex items-start gap-2">
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{actionError}</span>
          </div>
          <button
            type="button"
            aria-label="Dismiss error"
            onClick={() => setActionError(null)}
            className="text-red-500 hover:text-red-700"
          >
            <X className="h-4 w-4" aria-hidden="true" />
          </button>
        </div>
      )}

      {/* Jobs Tab */}
      {activeTab === 'jobs' && (
        <section className="space-y-4">
          <div className="grid gap-3 rounded-xl border border-slate-200 bg-white p-4 shadow-xs sm:grid-cols-3">
            <div>
              <label htmlFor="jobs-filter-project" className="block text-xs font-medium text-slate-600">
                Project
              </label>
              <select
                id="jobs-filter-project"
                value={projectFilter}
                onChange={(event) => setProjectFilter(event.target.value)}
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
              >
                <option value="">All projects</option>
                {projects.map((project) => (
                  <option key={project.id} value={project.id}>
                    {project.name}
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label htmlFor="jobs-filter-type" className="block text-xs font-medium text-slate-600">
                Job Type
              </label>
              <input
                id="jobs-filter-type"
                type="text"
                list="known-job-types"
                value={jobTypeFilter}
                onChange={(event) => setJobTypeFilter(event.target.value)}
                placeholder="All job types"
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
              />
              <datalist id="known-job-types">
                {knownJobTypes.map((jt) => (
                  <option key={jt} value={jt} />
                ))}
              </datalist>
            </div>

            <div>
              <label htmlFor="jobs-filter-status" className="block text-xs font-medium text-slate-600">
                Status
              </label>
              <select
                id="jobs-filter-status"
                value={statusFilter}
                onChange={(event) => setStatusFilter(event.target.value as JobStatus | '')}
                className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
              >
                <option value="">All statuses</option>
                {ALL_JOB_STATUSES.map((status) => (
                  <option key={status} value={status}>
                    {status}
                  </option>
                ))}
              </select>
            </div>
          </div>

          {!jobsQuery.data && !jobsQuery.isError ? (
            <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
              Loading jobs...
            </div>
          ) : jobsQuery.isError && !jobsQuery.data ? (
            <div
              role="alert"
              className="rounded-xl border border-red-200 bg-red-50 p-5 text-sm text-red-700"
            >
              {jobsQuery.error instanceof Error ? jobsQuery.error.message : 'Unable to load jobs.'}
            </div>
          ) : jobs.length === 0 ? (
            <div className="rounded-xl border border-dashed border-slate-300 bg-white p-10 text-center">
              <Clock className="mx-auto h-8 w-8 text-slate-400" aria-hidden="true" />
              <h2 className="mt-3 text-sm font-semibold text-slate-900">
                {hasJobFilters ? 'No matching jobs found' : 'No background jobs yet'}
              </h2>
              <p className="mt-1 text-xs text-slate-500">
                {hasJobFilters
                  ? 'Adjust or clear your filters to inspect other jobs.'
                  : 'Trigger a schedule or run a scheduler tick to enqueue work.'}
              </p>
              <div className="mt-4 flex justify-center gap-2">
                {hasJobFilters ? (
                  <button
                    type="button"
                    onClick={() => {
                      setProjectFilter('');
                      setJobTypeFilter('');
                      setStatusFilter('');
                    }}
                    className="rounded-lg border border-slate-300 bg-white px-3.5 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Clear Filters
                  </button>
                ) : (
                  <button
                    type="button"
                    onClick={() => setActiveTab('schedules')}
                    className="rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800"
                  >
                    Open Schedules
                  </button>
                )}
              </div>
            </div>
          ) : (
            <div className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
              <div className="overflow-x-auto">
                <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
                  <thead className="bg-slate-50">
                    <tr>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Job Type
                      </th>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Project
                      </th>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Status
                      </th>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Progress
                      </th>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Attempts
                      </th>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Next Poll
                      </th>
                      <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Created
                      </th>
                      <th className="px-4 py-3 text-right text-xs font-medium tracking-wider text-slate-500 uppercase">
                        Actions
                      </th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-200 bg-white">
                    {jobs.map((job) => {
                      const canCancel = isJobActive(job.status);
                      const canRetry = job.status === 'failed' || job.status === 'cancelled';

                      return (
                        <tr key={job.id} data-testid={`job-row-${job.id}`}>
                          <td className="px-4 py-3 whitespace-nowrap">
                            <div className="font-mono text-xs font-medium text-slate-900">
                              {job.job_type}
                            </div>
                            <div className="font-mono text-[11px] text-slate-400">
                              {job.id.slice(0, 8)}
                            </div>
                          </td>
                          <td className="px-4 py-3 text-xs text-slate-700 whitespace-nowrap">
                            {resolveProjectLabel(job.project_id)}
                          </td>
                          <td className="px-4 py-3 whitespace-nowrap">
                            <div className="flex flex-col items-start gap-1">
                              <span
                                data-testid={`job-status-${job.id}`}
                                className={`inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset ${jobStatusBadgeClass(job.status)}`}
                              >
                                {job.status}
                              </span>
                              {job.cancel_requested_at && isJobActive(job.status) && (
                                <span className="text-[10px] font-medium text-amber-700">
                                  Cancel requested
                                </span>
                              )}
                            </div>
                          </td>
                          <td className="px-4 py-3">{renderJobProgress(job)}</td>
                          <td className="px-4 py-3 font-mono text-xs text-slate-600 whitespace-nowrap">
                            {job.attempt_count} / {job.max_attempts}
                          </td>
                          <td className="px-4 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                            {formatUtcTimestamp(job.next_poll_at)}
                          </td>
                          <td className="px-4 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                            {formatUtcTimestamp(job.created_at)}
                          </td>
                          <td className="px-4 py-3 text-right whitespace-nowrap">
                            <div className="inline-flex items-center gap-1.5">
                              <button
                                type="button"
                                onClick={() => setInspectedJobId(job.id)}
                                className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                              >
                                <Eye className="h-3 w-3" aria-hidden="true" />
                                <span>Inspect</span>
                              </button>
                              <button
                                type="button"
                                disabled={!canCancel || cancelMutation.isPending}
                                onClick={() => cancelMutation.mutate(job.id)}
                                className="inline-flex items-center gap-1 rounded-md border border-amber-300 bg-amber-50 px-2.5 py-1 text-xs font-medium text-amber-800 hover:bg-amber-100 disabled:cursor-not-allowed disabled:border-slate-200 disabled:bg-slate-100 disabled:text-slate-400"
                              >
                                <XCircle className="h-3 w-3" aria-hidden="true" />
                                <span>Cancel</span>
                              </button>
                              <button
                                type="button"
                                disabled={!canRetry || retryMutation.isPending}
                                onClick={() => retryMutation.mutate(job.id)}
                                className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-40"
                              >
                                <RotateCcw className="h-3 w-3" aria-hidden="true" />
                                <span>Retry</span>
                              </button>
                            </div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            </div>
          )}
        </section>
      )}

      {/* Schedules Tab */}
      {activeTab === 'schedules' && (
        <section className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="text-xs text-slate-600">
              Recurring schedules coalesce missed slots after desktop sleep. Built-in system
              schedules cannot be deleted.
            </p>
            <div className="flex items-center gap-2">
              <button
                type="button"
                disabled={tickMutation.isPending}
                onClick={() => tickMutation.mutate()}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3.5 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
              >
                <RefreshCw
                  className={`h-3.5 w-3.5 ${tickMutation.isPending ? 'animate-spin' : ''}`}
                  aria-hidden="true"
                />
                <span>Run Tick Now</span>
              </button>
              <button
                type="button"
                onClick={openNewScheduleModal}
                className="inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-2 text-xs font-medium text-white hover:bg-slate-800"
              >
                <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                <span>+ New Schedule</span>
              </button>
            </div>
          </div>

          {tickReport && (
            <div
              role="status"
              data-testid="cron-tick-result"
              className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-4 py-2.5 text-xs text-emerald-800"
            >
              <span className="inline-flex items-center gap-1.5">
                <Check className="h-4 w-4 shrink-0" aria-hidden="true" />
                <span>
                  Tick complete: reclaimed {tickReport.watchdog.reclaimed}, schedules due{' '}
                  {tickReport.scheduler.schedules_due}, enqueued {tickReport.scheduler.enqueued},
                  skipped {tickReport.scheduler.skipped}.
                </span>
              </span>
              <button
                type="button"
                aria-label="Dismiss tick report"
                onClick={() => setTickReport(null)}
                className="text-emerald-700 hover:text-emerald-900"
              >
                <X className="h-3.5 w-3.5" aria-hidden="true" />
              </button>
            </div>
          )}

          {!schedulesQuery.data && !schedulesQuery.isError ? (
            <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
              Loading schedules...
            </div>
          ) : schedulesQuery.isError && !schedulesQuery.data ? (
            <div
              role="alert"
              className="rounded-xl border border-red-200 bg-red-50 p-5 text-sm text-red-700"
            >
              {schedulesQuery.error instanceof Error
                ? schedulesQuery.error.message
                : 'Unable to load schedules.'}
            </div>
          ) : (
            <>
              <div className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xs">
                <div className="overflow-x-auto">
                  <table className="min-w-full divide-y divide-slate-200 text-left text-sm">
                    <thead className="bg-slate-50">
                      <tr>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Name
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Job Type
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Cadence
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Misfire Policy
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Next Run (UTC)
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Last Run
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Last Skip Reason
                        </th>
                        <th className="px-4 py-3 text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Enabled
                        </th>
                        <th className="px-4 py-3 text-right text-xs font-medium tracking-wider text-slate-500 uppercase">
                          Actions
                        </th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-slate-200 bg-white">
                      {schedules.length === 0 ? (
                        <tr>
                          <td colSpan={9} className="px-6 py-8 text-center text-xs text-slate-500">
                            No schedules configured.
                          </td>
                        </tr>
                      ) : (
                        schedules.map((schedule) => {
                          const protectedSystem = isSystemSchedule(schedule);
                          const cadenceText =
                            schedule.schedule_kind === 'cron'
                              ? `${schedule.cron_expr ?? '-'} (${schedule.timezone})`
                              : `every ${schedule.interval_seconds ?? 0}s`;

                          return (
                            <tr key={schedule.id} data-testid={`schedule-row-${schedule.id}`}>
                              <td className="px-4 py-3 whitespace-nowrap">
                                <div className="flex items-center gap-2">
                                  <span className="font-medium text-slate-900">
                                    {schedule.name}
                                  </span>
                                  {protectedSystem && (
                                    <span className="rounded-full bg-slate-100 px-2 py-0.5 text-[10px] font-medium text-slate-600">
                                      System
                                    </span>
                                  )}
                                </div>
                                <div className="text-[11px] text-slate-500">
                                  {resolveProjectLabel(schedule.project_id)}
                                </div>
                              </td>
                              <td className="px-4 py-3 font-mono text-xs text-slate-700 whitespace-nowrap">
                                {schedule.job_type}
                              </td>
                              <td className="px-4 py-3 font-mono text-xs text-slate-700 whitespace-nowrap">
                                {cadenceText}
                              </td>
                              <td className="px-4 py-3 font-mono text-xs text-slate-600 whitespace-nowrap">
                                {schedule.misfire_policy}
                              </td>
                              <td className="px-4 py-3 font-mono text-xs text-slate-600 whitespace-nowrap">
                                {formatUtcTimestamp(schedule.next_run_at)}
                              </td>
                              <td className="px-4 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                                {schedule.last_run_at
                                  ? formatUtcTimestamp(schedule.last_run_at)
                                  : 'Never'}
                              </td>
                              <td className="px-4 py-3 font-mono text-xs text-slate-500 whitespace-nowrap">
                                {schedule.last_skip_reason ?? '-'}
                              </td>
                              <td className="px-4 py-3 whitespace-nowrap">
                                <button
                                  type="button"
                                  role="switch"
                                  aria-checked={schedule.enabled}
                                  aria-label={`Toggle ${schedule.name}`}
                                  disabled={toggleScheduleMutation.isPending}
                                  onClick={() =>
                                    toggleScheduleMutation.mutate({
                                      id: schedule.id,
                                      enabled: !schedule.enabled,
                                    })
                                  }
                                  className={[
                                    'relative inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors focus:outline-none disabled:opacity-50',
                                    schedule.enabled ? 'bg-emerald-600' : 'bg-slate-300',
                                  ].join(' ')}
                                >
                                  <span
                                    className={[
                                      'pointer-events-none inline-block h-4 w-4 rounded-full bg-white shadow-xs transition-transform',
                                      schedule.enabled ? 'translate-x-4' : 'translate-x-0',
                                    ].join(' ')}
                                  />
                                </button>
                              </td>
                              <td className="px-4 py-3 text-right whitespace-nowrap">
                                <div className="inline-flex items-center gap-1.5">
                                  <button
                                    type="button"
                                    disabled={triggerScheduleMutation.isPending}
                                    onClick={() => triggerScheduleMutation.mutate(schedule.id)}
                                    className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
                                  >
                                    <Play className="h-3 w-3" aria-hidden="true" />
                                    <span>Trigger Now</span>
                                  </button>
                                  <button
                                    type="button"
                                    onClick={() => openEditScheduleModal(schedule)}
                                    className="inline-flex items-center gap-1 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 hover:bg-slate-50"
                                  >
                                    <Pencil className="h-3 w-3" aria-hidden="true" />
                                    <span>Edit</span>
                                  </button>
                                  <button
                                    type="button"
                                    disabled={protectedSystem}
                                    title={
                                      protectedSystem
                                        ? 'Built-in system schedules cannot be deleted'
                                        : 'Delete schedule'
                                    }
                                    onClick={() => setDeletingSchedule(schedule)}
                                    className="inline-flex items-center gap-1 rounded-md border border-red-200 bg-red-50 px-2.5 py-1 text-xs font-medium text-red-700 hover:bg-red-100 disabled:cursor-not-allowed disabled:border-slate-200 disabled:bg-slate-100 disabled:text-slate-400"
                                  >
                                    <Trash2 className="h-3 w-3" aria-hidden="true" />
                                    <span>Delete</span>
                                  </button>
                                </div>
                              </td>
                            </tr>
                          );
                        })
                      )}
                    </tbody>
                  </table>
                </div>
              </div>

              {customSchedulesCount === 0 && (
                <div className="rounded-xl border border-dashed border-slate-300 bg-white p-6 text-center">
                  <p className="text-sm font-medium text-slate-800">No custom project schedules</p>
                  <p className="mt-1 text-xs text-slate-500">
                    Create a recurring cron or interval schedule to automate audits and rank checks.
                  </p>
                  <button
                    type="button"
                    onClick={openNewScheduleModal}
                    className="mt-3 inline-flex items-center gap-1.5 rounded-lg bg-slate-900 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-slate-800"
                  >
                    <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                    <span>Create Custom Schedule</span>
                  </button>
                </div>
              )}
            </>
          )}
        </section>
      )}

      {/* Inspect Job Slide-Over Drawer */}
      <Dialog.Root
        open={inspectedJobId !== null}
        onOpenChange={(open) => {
          if (!open) {
            setInspectedJobId(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/40 backdrop-blur-xs" />
          <Dialog.Content className="fixed inset-y-0 right-0 flex w-full max-w-2xl flex-col border-l border-slate-200 bg-white shadow-2xl focus:outline-none">
            <div className="flex items-start justify-between gap-4 border-b border-slate-200 px-6 py-4">
              <div>
                <Dialog.Title className="text-base font-semibold text-slate-900">
                  Job Details
                </Dialog.Title>
                <Dialog.Description className="mt-0.5 font-mono text-xs text-slate-500">
                  {inspectedJobId}
                </Dialog.Description>
              </div>
              <Dialog.Close asChild>
                <button
                  type="button"
                  className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
                >
                  <X className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>Close</span>
                </button>
              </Dialog.Close>
            </div>

            <div className="flex-1 space-y-5 overflow-y-auto px-6 py-5">
              {inspectQuery.isLoading && !inspectedJob ? (
                <p className="text-xs text-slate-500">Loading job details and step ledger...</p>
              ) : inspectQuery.isError && !inspectedJob ? (
                <div
                  role="alert"
                  className="rounded-lg border border-red-200 bg-red-50 p-3 text-xs text-red-700"
                >
                  {inspectQuery.error instanceof Error
                    ? inspectQuery.error.message
                    : 'Unable to load job details.'}
                </div>
              ) : inspectedJob ? (
                <>
                  <div className="grid gap-3 rounded-lg border border-slate-200 bg-slate-50 p-4 text-xs sm:grid-cols-2">
                    <div>
                      <span className="text-slate-500">Job Type</span>
                      <p className="mt-0.5 font-mono font-semibold text-slate-900">
                        {inspectedJob.job_type}
                      </p>
                    </div>
                    <div>
                      <span className="text-slate-500">Status</span>
                      <div className="mt-1">
                        <span
                          className={`inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset ${jobStatusBadgeClass(inspectedJob.status)}`}
                        >
                          {inspectedJob.status}
                        </span>
                      </div>
                    </div>
                    <div>
                      <span className="text-slate-500">Project</span>
                      <p className="mt-0.5 font-medium text-slate-800">
                        {resolveProjectLabel(inspectedJob.project_id)}
                      </p>
                    </div>
                    <div>
                      <span className="text-slate-500">Attempts</span>
                      <p className="mt-0.5 font-mono text-slate-800">
                        {inspectedJob.attempt_count} / {inspectedJob.max_attempts}
                      </p>
                    </div>
                    <div>
                      <span className="text-slate-500">Started</span>
                      <p className="mt-0.5 font-mono text-slate-700">
                        {formatUtcTimestamp(inspectedJob.started_at)}
                      </p>
                    </div>
                    <div>
                      <span className="text-slate-500">Finished</span>
                      <p className="mt-0.5 font-mono text-slate-700">
                        {formatUtcTimestamp(inspectedJob.finished_at)}
                      </p>
                    </div>
                  </div>

                  {(inspectedJob.error_code || inspectedJob.error_message) && (
                    <div className="rounded-lg border border-red-200 bg-red-50 p-4 text-xs text-red-800">
                      <p className="font-semibold">
                        Error{inspectedJob.error_code ? ` (${inspectedJob.error_code})` : ''}
                      </p>
                      <p className="mt-1">{inspectedJob.error_message ?? 'Unknown error'}</p>
                    </div>
                  )}

                  <div className="grid gap-4 sm:grid-cols-2">
                    <div>
                      <h3 className="text-xs font-semibold tracking-wide text-slate-600 uppercase">
                        Checkpoint JSON
                      </h3>
                      <pre className="mt-1.5 max-h-44 overflow-auto rounded-lg border border-slate-200 bg-slate-50 p-3 font-mono text-[11px] text-slate-800">
                        {formatJsonBlock(inspectedJob.checkpoint_json)}
                      </pre>
                    </div>
                    <div>
                      <h3 className="text-xs font-semibold tracking-wide text-slate-600 uppercase">
                        Result Summary JSON
                      </h3>
                      <pre className="mt-1.5 max-h-44 overflow-auto rounded-lg border border-slate-200 bg-slate-50 p-3 font-mono text-[11px] text-slate-800">
                        {formatJsonBlock(inspectedJob.result_summary_json)}
                      </pre>
                    </div>
                  </div>

                  <div>
                    <h3 className="text-xs font-semibold tracking-wide text-slate-600 uppercase">
                      Job Steps ({inspectedSteps.length})
                    </h3>
                    <div className="mt-2 overflow-x-auto rounded-lg border border-slate-200">
                      <table className="min-w-full divide-y divide-slate-200 text-left text-xs">
                        <thead className="bg-slate-50">
                          <tr>
                            <th className="px-3 py-2 font-medium text-slate-500 uppercase">
                              Step Key
                            </th>
                            <th className="px-3 py-2 font-medium text-slate-500 uppercase">Kind</th>
                            <th className="px-3 py-2 font-medium text-slate-500 uppercase">
                              Status
                            </th>
                            <th className="px-3 py-2 font-medium text-slate-500 uppercase">
                              Attempts / Max
                            </th>
                            <th className="px-3 py-2 font-medium text-slate-500 uppercase">
                              Timestamps
                            </th>
                          </tr>
                        </thead>
                        <tbody className="divide-y divide-slate-200 bg-white">
                          {inspectedSteps.length === 0 ? (
                            <tr>
                              <td colSpan={5} className="px-3 py-4 text-center text-slate-500">
                                No idempotent job steps recorded yet.
                              </td>
                            </tr>
                          ) : (
                            inspectedSteps.map((step) => (
                              <tr key={step.id}>
                                <td className="px-3 py-2 font-mono text-slate-900">
                                  <div>{step.step_key}</div>
                                  {step.error_message && (
                                    <div className="mt-0.5 font-sans text-[11px] text-red-600">
                                      {step.error_message}
                                    </div>
                                  )}
                                </td>
                                <td className="px-3 py-2 whitespace-nowrap">
                                  <span
                                    className={[
                                      'inline-flex rounded-full px-2 py-0.5 font-mono text-[11px] font-medium ring-1 ring-inset',
                                      step.step_kind === 'paid_submission'
                                        ? 'bg-amber-50 text-amber-800 ring-amber-600/20'
                                        : 'bg-slate-100 text-slate-700 ring-slate-500/20',
                                    ].join(' ')}
                                  >
                                    {step.step_kind}
                                  </span>
                                </td>
                                <td className="px-3 py-2 whitespace-nowrap">
                                  <span
                                    className={`inline-flex rounded-full px-2 py-0.5 text-[11px] font-medium ring-1 ring-inset ${stepStatusBadgeClass(step.status)}`}
                                  >
                                    {step.status}
                                  </span>
                                </td>
                                <td className="px-3 py-2 font-mono text-slate-700 whitespace-nowrap">
                                  {step.attempts} / {step.max_retries}
                                </td>
                                <td className="px-3 py-2 font-mono text-[11px] text-slate-500 whitespace-nowrap">
                                  <div>Start: {formatUtcTimestamp(step.started_at)}</div>
                                  <div>End: {formatUtcTimestamp(step.finished_at)}</div>
                                </td>
                              </tr>
                            ))
                          )}
                        </tbody>
                      </table>
                    </div>
                  </div>
                </>
              ) : null}
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* New / Edit Schedule Modal */}
      <Dialog.Root
        open={scheduleModalOpen}
        onOpenChange={(open) => {
          setScheduleModalOpen(open);
          if (!open) {
            setEditingSchedule(null);
            setScheduleFormError(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 max-h-[90vh] w-full max-w-lg -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              {editingSchedule ? 'Edit Schedule' : 'New Schedule'}
            </Dialog.Title>
            <Dialog.Description className="mt-1 text-xs text-slate-500">
              Configure a recurring cron or interval schedule with desktop-sleep misfire handling.
            </Dialog.Description>

            <form onSubmit={handleScheduleFormSubmit} className="mt-4 space-y-4">
              <div>
                <label
                  htmlFor="schedule-modal-name"
                  className="block text-sm font-medium text-slate-700"
                >
                  Name
                </label>
                <input
                  id="schedule-modal-name"
                  type="text"
                  required
                  maxLength={120}
                  value={scheduleForm.name}
                  onChange={(event) =>
                    setScheduleForm((prev) => ({ ...prev, name: event.target.value }))
                  }
                  placeholder="Weekly Technical Audit"
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <div className="grid gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="schedule-modal-project"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Project
                  </label>
                  <select
                    id="schedule-modal-project"
                    disabled={editingSchedule !== null}
                    value={scheduleForm.projectId}
                    onChange={(event) =>
                      setScheduleForm((prev) => ({ ...prev, projectId: event.target.value }))
                    }
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
                  >
                    <option value="">System (unscoped)</option>
                    {projects.map((project) => (
                      <option key={project.id} value={project.id}>
                        {project.name}
                      </option>
                    ))}
                  </select>
                </div>

                <div>
                  <label
                    htmlFor="schedule-modal-job-type"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Job Type
                  </label>
                  <input
                    id="schedule-modal-job-type"
                    type="text"
                    required
                    disabled={editingSchedule !== null}
                    value={scheduleForm.jobType}
                    onChange={(event) =>
                      setScheduleForm((prev) => ({ ...prev, jobType: event.target.value }))
                    }
                    placeholder="maintenance_prune"
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
                  />
                </div>
              </div>

              <div className="grid gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="schedule-modal-kind"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Schedule Kind
                  </label>
                  <select
                    id="schedule-modal-kind"
                    value={scheduleForm.scheduleKind}
                    onChange={(event) =>
                      setScheduleForm((prev) => ({
                        ...prev,
                        scheduleKind: event.target.value as ScheduleKind,
                      }))
                    }
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  >
                    <option value="cron">cron</option>
                    <option value="interval">interval</option>
                  </select>
                </div>

                <div>
                  <label
                    htmlFor="schedule-modal-misfire"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Misfire Policy
                  </label>
                  <select
                    id="schedule-modal-misfire"
                    value={scheduleForm.misfirePolicy}
                    onChange={(event) =>
                      setScheduleForm((prev) => ({
                        ...prev,
                        misfirePolicy: event.target.value as MisfirePolicy,
                      }))
                    }
                    className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  >
                    <option value="coalesce_one">coalesce_one</option>
                    <option value="skip">skip</option>
                  </select>
                </div>
              </div>

              {scheduleForm.scheduleKind === 'cron' ? (
                <div className="grid gap-3 sm:grid-cols-2">
                  <div>
                    <label
                      htmlFor="schedule-modal-cron"
                      className="block text-sm font-medium text-slate-700"
                    >
                      Cron Expression
                    </label>
                    <input
                      id="schedule-modal-cron"
                      type="text"
                      required
                      value={scheduleForm.cronExpr}
                      onChange={(event) =>
                        setScheduleForm((prev) => ({ ...prev, cronExpr: event.target.value }))
                      }
                      placeholder="0 6 * * 1"
                      className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                    />
                  </div>
                  <div>
                    <label
                      htmlFor="schedule-modal-tz"
                      className="block text-sm font-medium text-slate-700"
                    >
                      Timezone
                    </label>
                    <input
                      id="schedule-modal-tz"
                      type="text"
                      value={scheduleForm.timezone}
                      onChange={(event) =>
                        setScheduleForm((prev) => ({ ...prev, timezone: event.target.value }))
                      }
                      placeholder="UTC"
                      className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                    />
                  </div>
                </div>
              ) : (
                <div>
                  <label
                    htmlFor="schedule-modal-interval"
                    className="block text-sm font-medium text-slate-700"
                  >
                    Interval (seconds, &gt;= 60)
                  </label>
                  <input
                    id="schedule-modal-interval"
                    type="number"
                    min={60}
                    step={1}
                    required
                    value={scheduleForm.intervalSeconds}
                    onChange={(event) =>
                      setScheduleForm((prev) => ({
                        ...prev,
                        intervalSeconds: event.target.value,
                      }))
                    }
                    className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-sm text-slate-900 focus:border-slate-900 focus:outline-none"
                  />
                </div>
              )}

              <div>
                <label
                  htmlFor="schedule-modal-payload"
                  className="block text-sm font-medium text-slate-700"
                >
                  Payload JSON
                </label>
                <textarea
                  id="schedule-modal-payload"
                  rows={3}
                  value={scheduleForm.payloadJson}
                  onChange={(event) =>
                    setScheduleForm((prev) => ({ ...prev, payloadJson: event.target.value }))
                  }
                  className="mt-1 block w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-xs text-slate-900 focus:border-slate-900 focus:outline-none"
                />
              </div>

              <label className="flex items-center gap-2 text-sm text-slate-700">
                <input
                  type="checkbox"
                  checked={scheduleForm.enabled}
                  onChange={(event) =>
                    setScheduleForm((prev) => ({ ...prev, enabled: event.target.checked }))
                  }
                  className="h-4 w-4 rounded border-slate-300 text-slate-900"
                />
                <span>Enabled</span>
              </label>

              {scheduleFormError && (
                <div
                  role="alert"
                  className="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700"
                >
                  {scheduleFormError}
                </div>
              )}

              <div className="flex justify-end gap-2 pt-2">
                <Dialog.Close asChild>
                  <button
                    type="button"
                    className="rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
                  >
                    Cancel
                  </button>
                </Dialog.Close>
                <button
                  type="submit"
                  disabled={createScheduleMutation.isPending || updateScheduleMutation.isPending}
                  className="rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
                >
                  {editingSchedule ? 'Save Schedule' : 'Create Schedule'}
                </button>
              </div>
            </form>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>

      {/* Delete Schedule Confirmation Modal */}
      <Dialog.Root
        open={deletingSchedule !== null}
        onOpenChange={(open) => {
          if (!open) {
            setDeletingSchedule(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
          <Dialog.Content className="fixed top-1/2 left-1/2 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none">
            <Dialog.Title className="text-base font-semibold text-slate-900">
              Delete Schedule
            </Dialog.Title>
            <Dialog.Description className="mt-1.5 text-sm text-slate-600">
              Delete <span className="font-semibold">{deletingSchedule?.name}</span>? Existing job
              history is preserved, but no further scheduled runs will be enqueued.
            </Dialog.Description>
            <div className="mt-5 flex justify-end gap-2">
              <Dialog.Close asChild>
                <button
                  type="button"
                  className="rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50"
                >
                  Cancel
                </button>
              </Dialog.Close>
              <button
                type="button"
                disabled={deleteScheduleMutation.isPending}
                onClick={() => {
                  if (deletingSchedule) {
                    deleteScheduleMutation.mutate(deletingSchedule.id);
                  }
                }}
                className="rounded-lg bg-red-600 px-4 py-2 text-sm font-medium text-white hover:bg-red-700 disabled:opacity-50"
              >
                Confirm Delete
              </button>
            </div>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
}
