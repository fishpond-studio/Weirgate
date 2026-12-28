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
  daily_token_limit?: number
}): Promise<TokenCreated> {
  return apiFetch<TokenCreated>("/api/tokens", {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function updateTokenDailyLimit(id: number, daily_token_limit: number): Promise<Token> {
  return apiFetch<Token>(`/api/tokens/${id}`, {
    method: "PATCH",
    body: JSON.stringify({ daily_token_limit }),
  })
}

export function deleteToken(id: number): Promise<null> {
  return apiFetch<null>(`/api/tokens/${id}`, { method: "DELETE" })
}
