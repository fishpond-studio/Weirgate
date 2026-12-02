import assert from "node:assert/strict"
import test from "node:test"
import { applyDefaultKeyWeights, defaultKeyWeight } from "./keyFormWeights.ts"

test("weighted strategies give new key rows a positive default weight", () => {
  assert.equal(defaultKeyWeight("weighted_round_robin"), 1)
  assert.equal(defaultKeyWeight("weighted_random"), 1)
  assert.equal(defaultKeyWeight("round_robin"), 0)
  assert.deepEqual(
    applyDefaultKeyWeights([{ weight: 0 }], "weighted_round_robin"),
    [{ weight: 1 }],
  )
})

test("strategy changes preserve explicit zero and stored key weights", () => {
  const rows = [
    { weight: 0, weightTouched: true },
    { id: 12, weight: 0 },
    { weight: 0, weightTouched: false },
  ]

  assert.deepEqual(applyDefaultKeyWeights(rows, "weighted_random"), [
    { weight: 0, weightTouched: true },
    { id: 12, weight: 0 },
    { weight: 1, weightTouched: false },
  ])
})

test("non-weighted strategies leave draft weights unchanged", () => {
  const rows = [{ weight: 0, weightTouched: false }]
  assert.equal(applyDefaultKeyWeights(rows, "round_robin"), rows)
})
