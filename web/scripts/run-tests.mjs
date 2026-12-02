// Runs the panel's tests, and fails when there are none to run.
//
// `node --test "<glob>"` exits 0 when the glob matches nothing, so a test file
// that is renamed, moved out of src/, or deleted leaves CI green while
// asserting nothing. That is the same silent no-op this test step exists to
// end — the panel's first test ran nowhere for months while the build stayed
// green — so the runner guards against it rather than trusting the glob.
//
// Discovery happens here and the resolved file list is handed to node, so the
// guard and the run cannot drift apart the way a separate count check would.

import { spawnSync } from "node:child_process"
import { readdirSync } from "node:fs"
import { join, relative } from "node:path"

const webRoot = join(import.meta.dirname, "..")
const srcRoot = join(webRoot, "src")
const suffix = ".test.ts"

// recursive readdir returns paths relative to srcRoot; the suffix filter drops
// directories and the .tsx sources (JSX needs a real transformer, not node's
// type stripping).
const tests = readdirSync(srcRoot, { recursive: true })
  .filter((entry) => entry.endsWith(suffix))
  .map((entry) => relative(webRoot, join(srcRoot, entry)))
  .sort()

if (tests.length === 0) {
  console.error(`no test files found: expected at least one src/**/*${suffix}`)
  console.error("the panel's tests would not run, so this is a failure rather than a pass")
  process.exit(1)
}

console.log(`running ${tests.length} test file(s):`)
for (const file of tests) console.log(`  ${file}`)

const run = spawnSync(process.execPath, ["--experimental-strip-types", "--test", ...tests], {
  cwd: webRoot,
  stdio: "inherit",
})
if (run.error) {
  console.error(`failed to start the test runner: ${run.error.message}`)
  process.exit(1)
}
// A runner killed by a signal has no exit status; report failure rather than 0.
process.exit(run.status ?? 1)
