import { mergeConfig } from "vite"
import { defineConfig } from "vitest/config"
import viteConfig from "./vite.config"

// Reuse the app's resolve aliases and plugins so a test imports components by
// the same specifier the app does (`@/...`), and JSX is transformed by the same
// React plugin instead of vitest's default.
//
// The default environment is `node`; a render test opts into jsdom with a
// `// @vitest-environment jsdom` docblock at the top of the file. Keeping the
// default avoids paying jsdom's startup cost for the pure-function tests.
export default mergeConfig(
  viteConfig,
  defineConfig({
    test: {
      setupFiles: ["./src/test/setup.ts"],
      // An empty suite is a failure, not a pass: this is the same guard the
      // node --test runner carried, where a renamed/moved test file left CI
      // green while asserting nothing.
      passWithNoTests: false,
    },
  }),
)
