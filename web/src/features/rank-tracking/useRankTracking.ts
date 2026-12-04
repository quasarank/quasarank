import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  ApiError,
  addRankKeywords,
  createRankConfig,
  deleteRankConfig,
  fetchRankConfigs,
  fetchRankKeywordHistory,
  fetchRankMatrix,
  fetchRankResults,
  fetchRankTrend,
  pinRankKeywords,
  rankQueryKeys,
  refreshRankMetrics,
  removeRankKeywords,
  triggerRankRun,
  updateRankConfig,
  type AddRankKeywordsInput,
  type CreateRankConfigInput,
  type RankComparePeriod,
  type RankDevice,
  type RankKeywordSubsetInput,
  type RankProgressEvent,
  type UpdateRankConfigInput,
} from '../../lib/api';

export function useRankConfigs(projectId: string, enabled: boolean) {
  return useQuery({
    queryKey: rankQueryKeys.configs(projectId),
    queryFn: () => fetchRankConfigs(projectId),
    enabled,
    retry: false,
  });
}

export function useRankResults(
  projectId: string,
  configId: string,
  compare: RankComparePeriod,
  enabled: boolean,
) {
  return useQuery({
    queryKey: rankQueryKeys.results(projectId, configId, compare),
    queryFn: () => fetchRankResults(projectId, configId, compare),
    enabled,
    retry: false,
  });
}

export function useRankTrend(
  projectId: string,
  configId: string,
  device: RankDevice,
  sinceDays: number,
  enabled: boolean,
) {
  return useQuery({
    queryKey: rankQueryKeys.trend(projectId, configId, device, sinceDays),
    queryFn: () => fetchRankTrend(projectId, configId, device, sinceDays),
    enabled,
    retry: false,
  });
}

export function useRankMatrix(
  projectId: string,
  configId: string,
  device: RankDevice,
  runLimit: number,
  enabled: boolean,
) {
  return useQuery({
    queryKey: rankQueryKeys.matrix(projectId, configId, device, runLimit),
    queryFn: () => fetchRankMatrix(projectId, configId, device, runLimit),
    enabled,
    retry: false,
  });
}

export function useRankKeywordHistory(
  projectId: string,
  configId: string,
  keywordId: string | null,
  sinceDays: number,
) {
  return useQuery({
    queryKey: rankQueryKeys.history(projectId, configId, keywordId ?? '', sinceDays),
    queryFn: () => fetchRankKeywordHistory(projectId, configId, keywordId ?? '', sinceDays),
    enabled: keywordId !== null,
    retry: false,
  });
}

/** The last rank.progress event for a tracker, written by useJobEventStream. */
export function useRankLiveProgress(projectId: string, configId: string): RankProgressEvent | null {
  const query = useQuery<RankProgressEvent | null>({
    queryKey: rankQueryKeys.liveProgress(projectId, configId),
    queryFn: () => null,
    enabled: false,
    initialData: null,
  });
  return query.data;
}

/**
 * Keyword mutations: add, remove, pin and refresh-metrics each invalidate the
 * tracker's config-scoped views (results, keywords, trend, matrix) and the
 * configs strip, whose keyword_count they change. None of them starts a check.
 */
export function useRankKeywordMutations(projectId: string, configId: string) {
  const queryClient = useQueryClient();
  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: rankQueryKeys.config(projectId, configId) });
    void queryClient.invalidateQueries({ queryKey: rankQueryKeys.configs(projectId) });
  };

  const add = useMutation({
    mutationFn: (input: AddRankKeywordsInput) => addRankKeywords(projectId, configId, input),
    onSuccess: invalidate,
  });
  const remove = useMutation({
    mutationFn: (keywordIds: string[]) => removeRankKeywords(projectId, configId, keywordIds),
    onSuccess: invalidate,
  });
  const pin = useMutation({
    mutationFn: (input: { keywordIds: string[]; pinned: boolean }) =>
      pinRankKeywords(projectId, configId, input.keywordIds, input.pinned),
    onSuccess: invalidate,
  });
  const refreshMetrics = useMutation({
    mutationFn: (input: RankKeywordSubsetInput) => refreshRankMetrics(projectId, configId, input),
    onSuccess: invalidate,
  });

  return { add, remove, pin, refreshMetrics };
}

/**
 * Check Now. Success clears the previous run's live progress; success and a 409
 * (a run is already active) both refetch the runs and results views.
 */
export function useRankTrigger(projectId: string, configId: string) {
  const queryClient = useQueryClient();
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: rankQueryKeys.runsAll(projectId, configId) });
    void queryClient.invalidateQueries({ queryKey: rankQueryKeys.resultsAll(projectId, configId) });
  };
  return useMutation({
    mutationFn: (input: RankKeywordSubsetInput) => triggerRankRun(projectId, configId, input),
    onSuccess: () => {
      queryClient.setQueryData<RankProgressEvent | null>(
        rankQueryKeys.liveProgress(projectId, configId),
        null,
      );
      refresh();
    },
    onError: (err) => {
      if (err instanceof ApiError && err.code === 'CONFLICT') {
        refresh();
      }
    },
  });
}

/** Tracker create, update and archive; each invalidates the configs strip. */
export function useRankConfigMutations(projectId: string) {
  const queryClient = useQueryClient();
  const invalidateConfigs = () => {
    void queryClient.invalidateQueries({ queryKey: rankQueryKeys.configs(projectId) });
  };

  const create = useMutation({
    mutationFn: (input: CreateRankConfigInput) => createRankConfig(projectId, input),
    onSuccess: invalidateConfigs,
  });
  const update = useMutation({
    mutationFn: (input: { configId: string; patch: UpdateRankConfigInput }) =>
      updateRankConfig(projectId, input.configId, input.patch),
    onSuccess: (_res, input) => {
      invalidateConfigs();
      void queryClient.invalidateQueries({
        queryKey: rankQueryKeys.config(projectId, input.configId),
      });
    },
  });
  const archive = useMutation({
    mutationFn: (configId: string) => deleteRankConfig(projectId, configId),
    onSuccess: invalidateConfigs,
  });

  return { create, update, archive };
}
