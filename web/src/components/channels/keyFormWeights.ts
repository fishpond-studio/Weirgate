const WEIGHTED_STRATEGIES = ["weighted_round_robin", "weighted_random"]

export interface KeyWeightDraft {
  id?: number
  weight: number
}

export function isWeightedStrategy(strategy: string): boolean {
  return WEIGHTED_STRATEGIES.includes(strategy)
}

export function defaultKeyWeight(strategy: string): number {
  return isWeightedStrategy(strategy) ? 1 : 0
}

/**
 * Resolves the weight to submit for one row.
 *
 * A weight default is a function of the strategy, so it belongs at the submit
 * boundary rather than in form state. Rewriting rows when the strategy changes
 * used to leave a bumped weight behind after switching back to a non-weighted
 * strategy: the admin saw a 1 they never typed, and it was persisted.
 *
 * Only a new row still sitting at the untouched default gets the bump. Stored
 * rows keep their persisted weight, and any value the admin typed is theirs —
 * including an explicit 0, which means "do not route here".
 */
export function resolveKeyWeight(
  row: KeyWeightDraft,
  strategy: string,
  weightTouched: boolean,
): number {
  if (!isWeightedStrategy(strategy)) return row.weight
  if (row.id !== undefined || weightTouched || row.weight !== 0) return row.weight
  return defaultKeyWeight(strategy)
}
