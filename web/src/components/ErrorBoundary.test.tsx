// @vitest-environment jsdom
import { render, screen } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { Link, MemoryRouter, Route, Routes } from "react-router-dom"
import { describe, expect, it } from "vitest"

import { RouteErrorBoundary } from "@/components/ErrorBoundary"

function BrokenPage(): never {
  throw new Error("render exploded")
}

function HealthyPage() {
  return <div>healthy sibling page</div>
}

describe("RouteErrorBoundary", () => {
  it("clears a crashed page's error when navigating to a sibling route", async () => {
    render(
      <MemoryRouter initialEntries={["/broken"]}>
        <nav>
          <Link to="/healthy">go healthy</Link>
        </nav>
        <Routes>
          <Route
            path="/broken"
            element={
              <RouteErrorBoundary>
                <BrokenPage />
              </RouteErrorBoundary>
            }
          />
          <Route
            path="/healthy"
            element={
              <RouteErrorBoundary>
                <HealthyPage />
              </RouteErrorBoundary>
            }
          />
        </Routes>
      </MemoryRouter>,
    )

    expect(screen.getByText("render exploded")).toBeInTheDocument()

    await userEvent.setup().click(screen.getByRole("link", { name: "go healthy" }))

    expect(screen.getByText("healthy sibling page")).toBeInTheDocument()
    expect(screen.queryByText("render exploded")).not.toBeInTheDocument()
  })

  it("recovers in place via the retry button when the subtree can render again", async () => {
    let shouldThrow = true
    function FlakyPage() {
      if (shouldThrow) {
        throw new Error("transient failure")
      }
      return <div>recovered content</div>
    }

    render(
      <MemoryRouter initialEntries={["/flaky"]}>
        <Routes>
          <Route
            path="/flaky"
            element={
              <RouteErrorBoundary>
                <FlakyPage />
              </RouteErrorBoundary>
            }
          />
        </Routes>
      </MemoryRouter>,
    )

    expect(screen.getByText("transient failure")).toBeInTheDocument()
    shouldThrow = false
    await userEvent.setup().click(screen.getByRole("button", { name: "重试" }))

    expect(screen.getByText("recovered content")).toBeInTheDocument()
  })
})
