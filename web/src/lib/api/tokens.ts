import { apiFetch, queryString } from "./client"
import type { Token, TokenCreated } from "./types"

export function listTokens(userID?: number): Promise<{ items: Token[]; total: number }> {
  return apiFetch<{ items: Token[]; total: number }>(
    `/api/tokens${queryString({ user_id: userID })}`,
  )
}

export function createToken(body: {
  name: string
  expires_at?: string
  user_id?: number
}): Promise<TokenCreated> {
  return apiFetch<TokenCreated>("/api/tokens", {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function deleteToken(id: number): Promise<null> {
  return apiFetch<null>(`/api/tokens/${id}`, { method: "DELETE" })
}
