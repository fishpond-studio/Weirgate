import "@testing-library/jest-dom/vitest"
import { cleanup } from "@testing-library/react"
import { afterEach } from "vitest"

// Testing Library only registers its automatic cleanup when the test globals are
// enabled. This suite imports describe/it explicitly instead, so unmount the
// tree after each test by hand; otherwise the previous render stays in the DOM
// and the next test's queries match duplicated elements.
afterEach(cleanup)

// jsdom implements neither ResizeObserver nor the pointer-capture APIs Radix
// primitives call on mount/interaction. They are stubbed here, once, so a
// component test can render a real Radix Select/Dialog without each test file
// re-declaring the same shims.
if (typeof globalThis.ResizeObserver === "undefined") {
  class ResizeObserverStub {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  globalThis.ResizeObserver = ResizeObserverStub as unknown as typeof ResizeObserver
}

if (typeof Element !== "undefined") {
  Element.prototype.scrollIntoView ??= function scrollIntoView() {}
  Element.prototype.hasPointerCapture ??= function hasPointerCapture() {
    return false
  }
  Element.prototype.releasePointerCapture ??= function releasePointerCapture() {}
  Element.prototype.setPointerCapture ??= function setPointerCapture() {}
}
