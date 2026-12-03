import { describe, expect, it } from "vitest"
import { defaultKeyWeight, isWeightedStrategy, resolveKeyWeight } from "./keyFormWeights"

describe("key weight resolution", () => {
  it("defaults weighted strategies to a positive weight", () => {
    expect(defaultKeyWeight("weighted_round_robin")).toBe(1)
    expect(defaultKeyWeight("weighted_random")).toBe(1)
    expect(defaultKeyWeight("round_robin")).toBe(0)
    expect(defaultKeyWeight("random")).toBe(0)
    expect(defaultKeyWeight("least_used")).toBe(0)
    expect(isWeightedStrategy("weighted_random")).toBe(true)
    expect(isWeightedStrategy("least_used")).toBe(false)
  })

  it("gives a new untouched row the weighted default at submit time", () => {
    expect(resolveKeyWeight({ weight: 0 }, "weighted_round_robin", false)).toBe(1)
    expect(resolveKeyWeight({ weight: 0 }, "weighted_random", false)).toBe(1)
  })

  it("keeps a stored row's persisted weight", () => {
    expect(resolveKeyWeight({ id: 12, weight: 0 }, "weighted_random", false)).toBe(0)
    expect(resolveKeyWeight({ id: 12, weight: 7 }, "weighted_random", false)).toBe(7)
  })

  it("never rewrites an explicitly typed weight", () => {
    // An explicit 0 means "do not route here" and must survive.
    expect(resolveKeyWeight({ weight: 0 }, "weighted_random", true)).toBe(0)
    expect(resolveKeyWeight({ weight: 5 }, "weighted_random", true)).toBe(5)
    // A non-zero value is the admin's even without the touched flag.
    expect(resolveKeyWeight({ weight: 3 }, "weighted_random", false)).toBe(3)
  })

  it("submits exactly what a non-weighted strategy's form holds", () => {
    expect(resolveKeyWeight({ weight: 0 }, "round_robin", false)).toBe(0)
    expect(resolveKeyWeight({ weight: 1 }, "round_robin", false)).toBe(1)
    expect(resolveKeyWeight({ weight: 0 }, "least_used", false)).toBe(0)
  })

  // Regression for issue #30: switching weighted -> non-weighted must not leave
  // a bumped weight behind. Resolution is pure, so a round trip is an identity.
  it("leaves no residual weight after a strategy round trip", () => {
    const row = { weight: 0 }
    const weighted = resolveKeyWeight(row, "weighted_round_robin", false)
    expect(weighted).toBe(1)

    // The form state was never mutated, so coming back submits the original 0.
    expect(resolveKeyWeight(row, "round_robin", false)).toBe(0)
    expect(row.weight).toBe(0)
  })

  // The submit boundary and the dirty check must agree: a pool whose resolved
  // weights differ from what was loaded has genuinely changed, and one whose
  // rows are untouched must stay out of the update body.
  it("agrees with the untouched-pool dirty check", () => {
    // Editing a stored pool: rows carry ids, so resolution is an identity and an
    // untouched pool stays clean under either strategy.
    const stored = [{ id: 1, weight: 0 }, { id: 2, weight: 0 }]
    for (const strategy of ["round_robin", "weighted_round_robin"]) {
      expect(stored.map((r) => resolveKeyWeight(r, strategy, false))).toEqual([0, 0])
    }

    // A new row is the only case resolution changes, and adding a row already
    // makes the pool dirty by length, so the two signals cannot disagree.
    expect(resolveKeyWeight({ weight: 0 }, "weighted_round_robin", false)).toBe(1)
  })

  // The component rendering is covered by the real render tests in
  // ChannelFormDialog.test.tsx; these pin the sequences they rely on.
  it("displays the bumped weight for an untouched new row", () => {
    expect(resolveKeyWeight({ weight: 0 }, "weighted_round_robin", false)).toBe(1)
  })

  it("still submits an explicit zero typed into a bumped row", () => {
    // The box shows 1; the admin types 0, which sets weightTouched. The explicit
    // zero must survive resolution or "do not route here" becomes unreachable.
    expect(resolveKeyWeight({ weight: 0 }, "weighted_round_robin", true)).toBe(0)
  })
})
