const WEIGHTED_STRATEGIES = ["weighted_round_robin", "weighted_random"]

export interface KeyWeightDraft {
  id?: number
  weight: number
  weightTouched?: boolean
}

export function defaultKeyWeight(strategy: string): number {
  return WEIGHTED_STRATEGIES.includes(strategy) ? 1 : 0
}

export function applyDefaultKeyWeights<T extends KeyWeightDraft>(
  rows: T[],
  strategy: string,
): T[] {
  if (!WEIGHTED_STRATEGIES.includes(strategy)) return rows
  return rows.map((row) =>
    row.id === undefined && !row.weightTouched && row.weight === 0
      ? { ...row, weight: 1 }
      : row,
  )
}
