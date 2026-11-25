import { apiFetch } from "./client"
import type { Me } from "./types"

export function loginUrl(redirect?: string): string {
  const back = redirect ?? "/"
  return `/api/auth/login?redirect=${encodeURIComponent(back)}`
}

export function fetchMe(): Promise<Me> {
  return apiFetch<Me>("/api/auth/me")
}

export function logout(): Promise<null> {
  return apiFetch<null>("/api/auth/logout", { method: "POST" })
}
