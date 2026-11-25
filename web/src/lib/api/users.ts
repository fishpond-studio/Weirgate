import { apiFetch, queryString } from "./client"
import type { Page, User } from "./types"

export interface UserListParams {
  role?: "admin" | "user"
  status?: number
  page?: number
  page_size?: number
}

export function listUsers(params: UserListParams = {}): Promise<Page<User>> {
  return apiFetch<Page<User>>(`/api/users${queryString({ ...params })}`)
}

export function setUserRole(id: number, role: "admin" | "user"): Promise<User> {
  return apiFetch<User>(`/api/users/${id}/role`, {
    method: "PUT",
    body: JSON.stringify({ role }),
  })
}

export function setUserStatus(id: number, status: 1 | 2): Promise<User> {
  return apiFetch<User>(`/api/users/${id}/status`, {
    method: "PUT",
    body: JSON.stringify({ status }),
  })
}
