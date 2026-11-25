import { apiFetch, queryString } from "./client"
import type { AuditLog, Page } from "./types"

export interface AuditListParams {
  actor_user_id?: number
  object_type?: string
  object_id?: string
  start?: string
  end?: string
  page?: number
  page_size?: number
}

export function listAuditLogs(params: AuditListParams = {}): Promise<Page<AuditLog>> {
  return apiFetch<Page<AuditLog>>(`/api/audit-logs${queryString({ ...params })}`)
}
