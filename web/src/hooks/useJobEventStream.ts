import { useQueryClient } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import {
  RankRunStateSchema,
  rankQueryKeys,
  RANK_TERMINAL_PHASES,
  subscribeEvents,
  type AIVisProgressEvent,
  type AIVisTrackerState,
  type AuditProgressEvent,
  type AuditSummary,
  type GetAIVisRunResponse,
  type JobDetailResponse,
  type JobEventName,
  type JobEventPayload,
  type JobsListResponse,
  type ListAuditsResponse,
  type RankLatestResults,
  type RankProgressEvent,
  type SseConnectionStatus,
} from '../lib/api';

interface JobEventStreamState {
  sseStatus: SseConnectionStatus;
  heartbeatCount: number;
}

export function useJobEventStream(enabled: boolean): JobEventStreamState {
  const queryClient = useQueryClient();
  const [sseStatus, setSseStatus] = useState<SseConnectionStatus>('idle');
  const [heartbeatCount, setHeartbeatCount] = useState(0);

  useEffect(() => {
    if (!enabled) {
      setSseStatus('idle');
      return undefined;
    }

    let wasConnected = false;

    const handleJobEvent = (eventName: JobEventName, payload: JobEventPayload) => {
      let matchedCachedJob = false;

      queryClient.setQueriesData<JobsListResponse>(
        { queryKey: ['jobs'] },
        (current) => {
          if (!current || !Array.isArray(current.jobs)) {
            return current;
          }
          let changed = false;
          const nextJobs = current.jobs.map((job) => {
            if (job.id !== payload.job_id) {
              return job;
            }
            matchedCachedJob = true;
            changed = true;
            return {
              ...job,
              status: payload.status,
              progress_json: payload.progress !== undefined ? payload.progress : job.progress_json,
              error_code: payload.error_code !== undefined ? payload.error_code : job.error_code,
              updated_at: payload.updated_at,
            };
          });
          return changed ? { ...current, jobs: nextJobs } : current;
        },
      );

      queryClient.setQueryData<JobDetailResponse>(['job', payload.job_id], (current) => {
        if (!current) {
          return current;
        }
        return {
          ...current,
          job: {
            ...current.job,
            status: payload.status,
            progress_json:
              payload.progress !== undefined ? payload.progress : current.job.progress_json,
            error_code:
              payload.error_code !== undefined ? payload.error_code : current.job.error_code,
            updated_at: payload.updated_at,
          },
        };
      });

      if (!matchedCachedJob || eventName === 'job.updated' || eventName === 'job.completed') {
        void queryClient.invalidateQueries({ queryKey: ['jobs'] });
      }
      if (eventName === 'job.updated' || eventName === 'job.completed') {
        void queryClient.invalidateQueries({ queryKey: ['job', payload.job_id] });
        void queryClient.invalidateQueries({ queryKey: ['schedules'] });
      }
    };

    const handleAuditProgress = (payload: AuditProgressEvent) => {
      const isTerminal = payload.status !== 'running';
      let matchedCachedAudit = false;

      queryClient.setQueriesData<ListAuditsResponse>(
        { queryKey: ['audits', payload.projectId] },
        (current) => {
          if (!current || !Array.isArray(current.audits)) {
            return current;
          }
          let changed = false;
          const nextAudits = current.audits.map((item) => {
            if (item.id !== payload.auditId) {
              return item;
            }
            matchedCachedAudit = true;
            if (payload.status === 'running' && item.status !== 'running') {
              return item;
            }
            changed = true;
            return {
              ...item,
              status: payload.status,
              currentPhase: payload.currentPhase,
              pagesCrawled: payload.pagesCrawled,
              pagesTotal: payload.pagesTotal,
              lighthouseCompleted: payload.lighthouseCompleted,
              lighthouseFailed: payload.lighthouseFailed,
              lighthouseTotal: payload.lighthouseTotal,
              errorCode: payload.errorCode,
              completedAt: isTerminal ? (item.completedAt ?? payload.timestamp) : item.completedAt,
            };
          });
          return changed ? { ...current, audits: nextAudits } : current;
        },
      );

      queryClient.setQueryData<AuditSummary>(
        ['audit', payload.projectId, payload.auditId],
        (current) => {
          if (!current) {
            return current;
          }
          if (payload.status === 'running' && current.audit.status !== 'running') {
            return current;
          }
          const parsedCooldown =
            !isTerminal && payload.cooldownUntil ? Date.parse(payload.cooldownUntil) : 0;
          const nextThrottleState = current.audit.throttleState
            ? {
                ...current.audit.throttleState,
                pausedUntil: Number.isNaN(parsedCooldown) ? 0 : parsedCooldown,
              }
            : current.audit.throttleState;

          return {
            ...current,
            pageCount: Math.max(current.pageCount, payload.pagesCrawled),
            audit: {
              ...current.audit,
              status: payload.status,
              currentPhase: payload.currentPhase,
              pagesCrawled: payload.pagesCrawled,
              pagesTotal: payload.pagesTotal,
              lighthouseCompleted: payload.lighthouseCompleted,
              lighthouseFailed: payload.lighthouseFailed,
              lighthouseTotal: payload.lighthouseTotal,
              errorCode: payload.errorCode,
              throttleState: nextThrottleState,
              completedAt: isTerminal
                ? (current.audit.completedAt ?? payload.timestamp)
                : current.audit.completedAt,
            },
          };
        },
      );

      if (!matchedCachedAudit || isTerminal) {
        void queryClient.invalidateQueries({ queryKey: ['audits', payload.projectId] });
      }
      if (isTerminal) {
        void queryClient.invalidateQueries({
          queryKey: ['audit', payload.projectId, payload.auditId],
        });
        void queryClient.invalidateQueries({
          queryKey: ['audit-pages', payload.projectId, payload.auditId],
        });
        void queryClient.invalidateQueries({
          queryKey: ['audit-issues', payload.projectId, payload.auditId],
        });
      }
    };

    const handleAIVisProgress = (payload: AIVisProgressEvent) => {
      const isFinalOrBackfill =
        payload.status === 'completed' ||
        payload.status === 'partial' ||
        payload.status === 'failed' ||
        payload.phase === 'finalize_initial' ||
        payload.phase === 'late_read' ||
        payload.phase === 'done';

      queryClient.setQueryData<AIVisProgressEvent>(
        ['aivis', payload.project_id, 'live-progress'],
        payload,
      );

      let matchedCachedRun = false;

      queryClient.setQueryData<AIVisTrackerState>(
        ['aivis', payload.project_id, 'tracker'],
        (current) => {
          if (!current) {
            return current;
          }
          let changed = false;
          const nextRuns = current.recent_runs.map((run) => {
            if (run.id !== payload.run_id) {
              return run;
            }
            matchedCachedRun = true;
            changed = true;
            return {
              ...run,
              status: payload.status,
              expected_count: payload.expected,
              answered_count: payload.answered,
              no_answer_count: payload.no_answer,
              failed_count: payload.failed,
              pending_count: payload.pending,
              engine_counts: payload.engine_counts,
              evaluator_degraded: payload.evaluator_degraded,
              late_read_deadline_at: payload.late_read_deadline_at,
              completed_at:
                payload.status === 'queued' || payload.status === 'running'
                  ? run.completed_at
                  : (run.completed_at ?? payload.updated_at),
            };
          });
          return changed ? { ...current, recent_runs: nextRuns } : current;
        },
      );

      queryClient.setQueryData<GetAIVisRunResponse>(
        ['aivis', payload.project_id, 'run', payload.run_id],
        (current) => {
          if (!current) {
            return current;
          }
          return {
            ...current,
            run: {
              ...current.run,
              status: payload.status,
              expected_count: payload.expected,
              answered_count: payload.answered,
              no_answer_count: payload.no_answer,
              failed_count: payload.failed,
              pending_count: payload.pending,
              engine_counts: payload.engine_counts,
              evaluator_degraded: payload.evaluator_degraded,
              late_read_deadline_at: payload.late_read_deadline_at,
              completed_at:
                payload.status === 'queued' || payload.status === 'running'
                  ? current.run.completed_at
                  : (current.run.completed_at ?? payload.updated_at),
            },
          };
        },
      );

      if (!matchedCachedRun || isFinalOrBackfill) {
        void queryClient.invalidateQueries({ queryKey: ['aivis', payload.project_id, 'tracker'] });
      }
      if (isFinalOrBackfill) {
        void queryClient.invalidateQueries({
          queryKey: ['aivis', payload.project_id, 'run', payload.run_id],
        });
        void queryClient.invalidateQueries({ queryKey: ['aivis', payload.project_id, 'results'] });
        void queryClient.invalidateQueries({ queryKey: ['aivis', payload.project_id, 'trend'] });
        void queryClient.invalidateQueries({ queryKey: ['aivis', payload.project_id, 'sources'] });
      }
    };

    const handleRankProgress = (payload: RankProgressEvent) => {
      const projectId = payload.project_id;
      const configId = payload.config_id;
      const isTerminal = RANK_TERMINAL_PHASES.includes(payload.phase);
      const terminalStatus = isTerminal ? RankRunStateSchema.safeParse(payload.phase) : null;

      queryClient.setQueryData<RankProgressEvent>(
        rankQueryKeys.liveProgress(projectId, configId),
        payload,
      );

      queryClient.setQueriesData<RankLatestResults>(
        { queryKey: rankQueryKeys.resultsAll(projectId, configId) },
        (current) => {
          if (!current || !current.run || current.run.id !== payload.run_id) {
            return current;
          }
          return {
            ...current,
            run: {
              ...current.run,
              status: terminalStatus?.success
                ? terminalStatus.data
                : current.run.status === 'pending'
                  ? 'running'
                  : current.run.status,
              keywords_checked: payload.keywords_checked,
              keywords_total: payload.keywords_total,
            },
          };
        },
      );

      void queryClient.invalidateQueries({ queryKey: rankQueryKeys.config(projectId, configId) });
      if (isTerminal) {
        void queryClient.invalidateQueries({ queryKey: rankQueryKeys.configs(projectId) });
      }
    };

    return subscribeEvents(
      (nextStatus) => {
        setSseStatus(nextStatus);
        if (nextStatus === 'connected' && !wasConnected) {
          wasConnected = true;
          setHeartbeatCount((count) => count + 1);
        } else if (nextStatus !== 'connected') {
          wasConnected = false;
        }
      },
      {
        onMessage: () => {
          setHeartbeatCount((count) => count + 1);
        },
        onJobEvent: handleJobEvent,
        onAuditProgress: handleAuditProgress,
        onAIVisProgress: handleAIVisProgress,
        onRankProgress: handleRankProgress,
      },
    );
  }, [enabled, queryClient]);

  return { sseStatus, heartbeatCount };
}
