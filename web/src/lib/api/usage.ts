import { apiFetch, queryString } from "./client"
import type {
  Page,
  PersonalTotals,
  UsageAnalysis,
  UsageRanking,
  UsageGroupBy,
  UsageHeatmap,
  UsageInterval,
  UsageLog,
  UsageSummary,
  UsageTimeseries,
} from "./types"

export interface UsageRangeParams {
  start: string
  end: string
  user_id?: number
}

export function usageSummary(
  params: UsageRangeParams & { group_by?: UsageGroupBy },
): Promise<UsageSummary> {
  return apiFetch<UsageSummary>(`/api/usage/summary${queryString({ ...params })}`)
}

export function usageTimeseries(
  params: UsageRangeParams & {
    interval: UsageInterval
    model?: string
    channel_id?: number
  },
): Promise<UsageTimeseries> {
  return apiFetch<UsageTimeseries>(`/api/usage/timeseries${queryString({ ...params })}`)
}

export interface UsageLogParams extends UsageRangeParams {
  request_id?: string
  model?: string
  channel_id?: number
  status?: "all" | "success" | "error"
  page?: number
  page_size?: number
}

export function usageLogs(
  params: UsageLogParams,
  signal?: AbortSignal,
): Promise<Page<UsageLog>> {
  return apiFetch<Page<UsageLog>>(`/api/usage/logs${queryString({ ...params })}`, { signal })
}

export function usageTotals(): Promise<PersonalTotals> {
  return apiFetch<PersonalTotals>("/api/usage/totals")
}

export function usageAnalysis(params: { start: string; end: string }): Promise<UsageAnalysis> {
  return apiFetch<UsageAnalysis>(`/api/usage/analysis${queryString({ ...params })}`)
}

export function usageRanking(
  params: { start: string; end: string; kind?: "model" | "user" },
): Promise<UsageRanking> {
  return apiFetch<UsageRanking>(`/api/usage/ranking${queryString({ ...params })}`)
}

export function usageHeatmap(params: {
  metric: "tokens" | "requests"
  user_id?: number
}): Promise<UsageHeatmap> {
  return apiFetch<UsageHeatmap>(`/api/usage/heatmap${queryString({ ...params })}`)
}
