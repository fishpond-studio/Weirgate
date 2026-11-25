import { apiFetch } from "./client"
import type { ModelStats } from "./types"

export function modelStats(): Promise<ModelStats> {
  return apiFetch<ModelStats>("/api/model-stats")
}
