import { apiFetch } from "./client"
import type { Setting } from "./types"

export function listSettings(): Promise<{ items: Setting[]; total: number }> {
  return apiFetch<{ items: Setting[]; total: number }>("/api/settings")
}

export function updateSetting(key: string, value: unknown): Promise<null> {
  return apiFetch<null>("/api/settings", {
    method: "PUT",
    body: JSON.stringify({ key, value }),
  })
}
