import type { Health } from "./types"

// /health is a plain JSON endpoint without the admin envelope.
export async function fetchHealth(): Promise<Health> {
  const res = await fetch("/health", { credentials: "same-origin" })
  if (!res.ok && res.status !== 503) {
    throw new Error(`health check failed (HTTP ${res.status})`)
  }
  return (await res.json()) as Health
}
