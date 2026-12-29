// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { TokenLimitDialog } from "@/components/tokens/TokenLimitDialog"
import type { Token } from "@/lib/api/types"

const updateTokenDailyLimit = vi.fn()

vi.mock("@/lib/api/tokens", () => ({
  updateTokenDailyLimit: (...args: unknown[]) => updateTokenDailyLimit(...args),
}))

function sampleToken(overrides: Partial<Token> = {}): Token {
  return {
    id: 42,
    user_id: 1,
    name: "prod",
    status: 1,
    expires_at: null,
    created_at: "2026-12-01T00:00:00Z",
    daily_token_limit: 10000,
    ...overrides,
  }
}

function renderDialog(token: Token | null, onOpenChange = vi.fn()) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <TokenLimitDialog token={token} onOpenChange={onOpenChange} />
    </QueryClientProvider>,
  )
}

describe("TokenLimitDialog", () => {
  beforeEach(() => {
    updateTokenDailyLimit.mockReset()
  })

  it("populates the current limit and saves an updated value", async () => {
    const token = sampleToken({ daily_token_limit: 10000 })
    const onOpenChange = vi.fn()
    updateTokenDailyLimit.mockResolvedValue({ ...token, daily_token_limit: 50000 })

    renderDialog(token, onOpenChange)

    const input = screen.getByLabelText("每日 Token 上限")
    expect(input).toHaveValue("10000")

    const user = userEvent.setup()
    await user.clear(input)
    await user.type(input, "50000")
    await user.click(screen.getByRole("button", { name: "保存" }))

    await waitFor(() => {
      expect(updateTokenDailyLimit).toHaveBeenCalledWith(42, 50000)
      expect(onOpenChange).toHaveBeenCalledWith(false)
    })
  })

  it("rejects negative and fractional values without calling the API", async () => {
    renderDialog(sampleToken())
    const input = screen.getByLabelText("每日 Token 上限")
    const user = userEvent.setup()

    await user.clear(input)
    await user.type(input, "-5")
    await user.click(screen.getByRole("button", { name: "保存" }))
    expect(screen.getByText("每日 Token 上限须为非负整数")).toBeInTheDocument()
    expect(updateTokenDailyLimit).not.toHaveBeenCalled()

    await user.clear(input)
    await user.type(input, "12.5")
    await user.click(screen.getByRole("button", { name: "保存" }))
    expect(screen.getByText("每日 Token 上限须为非负整数")).toBeInTheDocument()
    expect(updateTokenDailyLimit).not.toHaveBeenCalled()
  })

  it("treats an empty input as unlimited (0)", async () => {
    const token = sampleToken({ daily_token_limit: 20000 })
    const onOpenChange = vi.fn()
    updateTokenDailyLimit.mockResolvedValue({ ...token, daily_token_limit: 0 })

    renderDialog(token, onOpenChange)

    const input = screen.getByLabelText("每日 Token 上限")
    const user = userEvent.setup()
    await user.clear(input)
    await user.click(screen.getByRole("button", { name: "保存" }))

    await waitFor(() => {
      expect(updateTokenDailyLimit).toHaveBeenCalledWith(42, 0)
      expect(onOpenChange).toHaveBeenCalledWith(false)
    })
  })

  it("rejects integers beyond Number.MAX_SAFE_INTEGER without calling the API", async () => {
    renderDialog(sampleToken())
    const input = screen.getByLabelText("每日 Token 上限")
    const user = userEvent.setup()

    for (const raw of ["99999999999999999999", "9007199254740993"]) {
      await user.clear(input)
      await user.type(input, raw)
      await user.click(screen.getByRole("button", { name: "保存" }))
      expect(screen.getByText("每日 Token 上限超出允许范围")).toBeInTheDocument()
      expect(updateTokenDailyLimit).not.toHaveBeenCalled()
    }
  })

  it("rejects non-decimal integer formats without calling the API", async () => {
    renderDialog(sampleToken())
    const input = screen.getByLabelText("每日 Token 上限")
    const user = userEvent.setup()

    for (const raw of ["1e5", "0x10"]) {
      await user.clear(input)
      await user.type(input, raw)
      await user.click(screen.getByRole("button", { name: "保存" }))
      expect(screen.getByText("每日 Token 上限须为非负整数")).toBeInTheDocument()
      expect(updateTokenDailyLimit).not.toHaveBeenCalled()
    }
  })

  it("submits when pressing Enter inside the input", async () => {
    const token = sampleToken({ daily_token_limit: 1000 })
    const onOpenChange = vi.fn()
    updateTokenDailyLimit.mockResolvedValue({ ...token, daily_token_limit: 2500 })

    renderDialog(token, onOpenChange)

    const input = screen.getByLabelText("每日 Token 上限")
    const user = userEvent.setup()
    await user.clear(input)
    await user.type(input, "2500{Enter}")

    await waitFor(() => {
      expect(updateTokenDailyLimit).toHaveBeenCalledWith(42, 2500)
      expect(onOpenChange).toHaveBeenCalledWith(false)
    })
  })
})
