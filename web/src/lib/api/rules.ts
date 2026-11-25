import { apiFetch } from "./client"
import type { Rule, RuleType } from "./types"

export function listRules(channelID: number): Promise<{ items: Rule[] }> {
  return apiFetch<{ items: Rule[] }>(`/api/channels/${channelID}/rules`)
}

export function createRule(
  channelID: number,
  body: { rule_type: RuleType; config: unknown; enabled?: boolean },
): Promise<Rule> {
  return apiFetch<Rule>(`/api/channels/${channelID}/rules`, {
    method: "POST",
    body: JSON.stringify(body),
  })
}

export function updateRule(
  id: number,
  body: { config?: unknown; enabled?: boolean },
): Promise<Rule> {
  return apiFetch<Rule>(`/api/rules/${id}`, {
    method: "PUT",
    body: JSON.stringify(body),
  })
}

export function deleteRule(id: number): Promise<null> {
  return apiFetch<null>(`/api/rules/${id}`, { method: "DELETE" })
}
