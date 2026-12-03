import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import test from "node:test"
import { fileURLToPath } from "node:url"
import { defaultKeyWeight, isWeightedStrategy, resolveKeyWeight } from "./keyFormWeights.ts"

test("weighted strategies default to a positive weight", () => {
  assert.equal(defaultKeyWeight("weighted_round_robin"), 1)
  assert.equal(defaultKeyWeight("weighted_random"), 1)
  assert.equal(defaultKeyWeight("round_robin"), 0)
  assert.equal(defaultKeyWeight("random"), 0)
  assert.equal(defaultKeyWeight("least_used"), 0)
  assert.equal(isWeightedStrategy("weighted_random"), true)
  assert.equal(isWeightedStrategy("least_used"), false)
})

test("a new untouched row gets the weighted default at submit time", () => {
  assert.equal(resolveKeyWeight({ weight: 0 }, "weighted_round_robin", false), 1)
  assert.equal(resolveKeyWeight({ weight: 0 }, "weighted_random", false), 1)
})

test("stored rows keep their persisted weight", () => {
  assert.equal(resolveKeyWeight({ id: 12, weight: 0 }, "weighted_random", false), 0)
  assert.equal(resolveKeyWeight({ id: 12, weight: 7 }, "weighted_random", false), 7)
})

test("an explicitly typed weight is never rewritten", () => {
  // An explicit 0 means "do not route here" and must survive.
  assert.equal(resolveKeyWeight({ weight: 0 }, "weighted_random", true), 0)
  assert.equal(resolveKeyWeight({ weight: 5 }, "weighted_random", true), 5)
  // A non-zero value is the admin's even without the touched flag.
  assert.equal(resolveKeyWeight({ weight: 3 }, "weighted_random", false), 3)
})

test("non-weighted strategies submit exactly what the form holds", () => {
  assert.equal(resolveKeyWeight({ weight: 0 }, "round_robin", false), 0)
  assert.equal(resolveKeyWeight({ weight: 1 }, "round_robin", false), 1)
  assert.equal(resolveKeyWeight({ weight: 0 }, "least_used", false), 0)
})

// Regression for issue #30: switching weighted -> non-weighted must not leave a
// bumped weight behind. Resolution is pure, so a round trip is an identity.
test("strategy round trip leaves no residual weight", () => {
  const row = { weight: 0 }
  const weighted = resolveKeyWeight(row, "weighted_round_robin", false)
  assert.equal(weighted, 1, "weighted submit bumps the untouched default")

  // The form state was never mutated, so coming back submits the original 0.
  assert.equal(resolveKeyWeight(row, "round_robin", false), 0)
  assert.equal(row.weight, 0, "resolution must not mutate the row")
})

// The submit boundary and the dirty check must agree: a pool whose resolved
// weights differ from what was loaded has genuinely changed, and one whose
// rows are untouched must stay out of the update body.
test("resolution agrees with the untouched-pool dirty check", () => {
  // Editing a stored pool: rows carry ids, so resolution is an identity and an
  // untouched pool stays clean under either strategy.
  const stored = [{ id: 1, weight: 0 }, { id: 2, weight: 0 }]
  for (const strategy of ["round_robin", "weighted_round_robin"]) {
    const resolved = stored.map((r) => resolveKeyWeight(r, strategy, false))
    assert.deepEqual(resolved, [0, 0], `${strategy}: stored weights are never bumped`)
  }

  // A new row is the only case resolution changes, and adding a row already
  // makes the pool dirty by length, so the two signals cannot disagree.
  assert.equal(resolveKeyWeight({ weight: 0 }, "weighted_round_robin", false), 1)
})

// Regression for the review finding on #36: the input renders the resolved
// weight, so display / warning / submit share one source. These cases pin the
// sequences that must keep working once the box shows a resolved value.
test("an untouched new row displays the bumped weight, not a stale zero", () => {
  const row = { weight: 0 }
  assert.equal(resolveKeyWeight(row, "weighted_round_robin", false), 1)
})

test("typing an explicit zero into a bumped row still submits zero", () => {
  // The box shows 1; the admin types 0, which sets weightTouched. The explicit
  // zero must survive resolution or "do not route here" becomes unreachable.
  const typed = { weight: 0 }
  assert.equal(resolveKeyWeight(typed, "weighted_round_robin", true), 0)
})

// The bug this guards was not in resolveKeyWeight — that was always correct —
// but in the component rendering the raw row.weight while the submit boundary
// resolved it. A pure-function test cannot catch that, so assert on the actual
// source. A full render test needs jsdom/testing-library, which the web
// workspace deliberately does not add (see #37), so this is the dependency-free
// equivalent — and it is intentionally written to survive unrelated edits:
//
//   - anchored on max="1000", the structural attribute unique to this field, so
//     relabelling it (or i18n) does not trip it;
//   - a negative assertion ("must not render row.weight directly"), not a
//     positive match on resolveKeyWeight(...), so extracting the resolved value
//     into a local variable still passes. Only falling back to the raw row value
//     — the regression — fails.
test("the weight input does not render the raw row value", () => {
  const source = readFileSync(
    fileURLToPath(new URL("./ChannelFormDialog.tsx", import.meta.url)),
    "utf8",
  )
  const field = /max="1000"[\s\S]*?value=\{([^}]*)\}/.exec(source)
  assert.ok(field, "the key weight field (max=\"1000\") must exist")
  assert.doesNotMatch(
    field[1],
    /row\.weight(?!Touched)/,
    "the weight input must not render the raw row.weight; go through resolveKeyWeight",
  )
})
