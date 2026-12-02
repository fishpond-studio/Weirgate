import { apiFetch, queryString } from "./client"
import type {
  Channel,
  ChannelCreate,
  ChannelTestResult,
  ChannelType,
  ChannelUpdate,
  Page,
  QuotaConfig,
  QuotaSnapshot,
} from "./types"

export interface ChannelListParams {
  type?: string
  model?: string
  status?: number
  mine?: boolean
  page?: number
  page_size?: number
}

export function listChannels(params: ChannelListParams = {}): Promise<Page<Channel>> {
  return apiFetch<Page<Channel>>(
    `/api/channels${queryString({
      type: params.type,
      model: params.model,
      status: params.status,
      mine: params.mine ? "true" : undefined,
      page: params.page,
      page_size: params.page_size,
    })}`,
  )
}

export function createChannel(body: ChannelCreate): Promise<Channel> {
  return apiFetch<Channel>("/api/channels", {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function updateChannel(id: number, body: ChannelUpdate): Promise<Channel> {
  return apiFetch<Channel>(`/api/channels/${id}`, {
    method: "PUT",
    body: JSON.stringify(body),
  })
}

export function deleteChannel(id: number): Promise<null> {
  return apiFetch<null>(`/api/channels/${id}`, { method: "DELETE" })
}

// Key status is changed through these dedicated endpoints instead of the
// channel update, so saving the form never puts an auto-disabled key back into
// rotation. Both return the fresh channel view.
export function enableChannelKey(id: number, keyId: number): Promise<Channel> {
  return apiFetch<Channel>(`/api/channels/${id}/keys/${keyId}/enable`, { method: "POST" })
}

export function disableChannelKey(id: number, keyId: number): Promise<Channel> {
  return apiFetch<Channel>(`/api/channels/${id}/keys/${keyId}/disable`, { method: "POST" })
}

export function testChannel(
  id: number,
  body: { model?: string; prompt?: string } = {},
): Promise<ChannelTestResult> {
  return apiFetch<ChannelTestResult>(`/api/channels/${id}/test`, {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function getChannelQuota(id: number): Promise<QuotaSnapshot> {
  return apiFetch<QuotaSnapshot>(`/api/channels/${id}/quota`)
}

export function refreshChannelQuota(id: number): Promise<QuotaSnapshot> {
  return apiFetch<QuotaSnapshot>(`/api/channels/${id}/quota`, { method: "POST" })
}

export function refreshChannelQuotas(
  ids: number[],
): Promise<{ items: Record<string, QuotaSnapshot> }> {
  return apiFetch<{ items: Record<string, QuotaSnapshot> }>("/api/channels/quota/refresh", {
    method: "POST",
    body: JSON.stringify({ ids }),
  })
}

export interface ChannelQuotaTest {
  channel_id?: number
  base_url?: string
  api_key?: string
  proxy_url?: string
  quota_key?: string
  quota_config: QuotaConfig
}

export function testChannelQuota(body: ChannelQuotaTest): Promise<QuotaSnapshot> {
  return apiFetch<QuotaSnapshot>("/api/channels/quota/test", {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function listModels(): Promise<{ items: string[] }> {
  return apiFetch<{ items: string[] }>("/api/models")
}

export interface UpstreamProbe {
  type: ChannelType
  base_url: string
  api_key: string
  proxy_url?: string
  channel_id?: number
}

export function fetchUpstreamModels(body: UpstreamProbe): Promise<{ items: string[] }> {
  return apiFetch<{ items: string[] }>("/api/channels/fetch-models", {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function testTransientChannel(
  body: UpstreamProbe & { model: string; prompt?: string },
): Promise<ChannelTestResult> {
  return apiFetch<ChannelTestResult>("/api/channels/test", {
    method: "POST",
    body: JSON.stringify(body),
  })
}
