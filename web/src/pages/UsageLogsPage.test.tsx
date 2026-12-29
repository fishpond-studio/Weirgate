// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { render, screen, waitFor } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { UsageLogsPage } from "@/pages/UsageLogsPage"
import type { UsageLog } from "@/lib/api/types"

const usageLogsMock = vi.fn()
const downloadCSVMock = vi.fn()
const usageLogsToCSVMock = vi.fn((rows: UsageLog[]) => `rows:${rows.length}`)
const toastSuccessMock = vi.fn()
const toastErrorMock = vi.fn()

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ isAdmin: false, isLoading: false, me: undefined, error: null }),
}))

vi.mock("@/lib/api/usage", () => ({
  usageLogs: (...args: unknown[]) => usageLogsMock(...args),
}))

vi.mock("@/lib/csv", () => ({
  downloadCSV: (...args: unknown[]) => downloadCSVMock(...args),
  usageLogsToCSV: (rows: UsageLog[]) => usageLogsToCSVMock(rows),
}))

vi.mock("sonner", () => ({
  toast: {
    success: (...args: unknown[]) => toastSuccessMock(...args),
    error: (...args: unknown[]) => toastErrorMock(...args),
  },
}))

function makeLog(id: number): UsageLog {
  return {
    id,
    request_id: `req-${id}`,
    user_id: 1,
    token_id: 1,
    channel_id: 1,
    entry_protocol: "openai",
    kind: "chat",
    model: "gpt-4o",
    upstream_model: "gpt-4o",
    is_stream: false,
    prompt_tokens: 10,
    completion_tokens: 5,
    cache_read_tokens: 0,
    cache_write_tokens: 0,
    status_code: 200,
    error_code: null,
    end_reason: "done",
    latency_ms: 100,
    first_token_ms: null,
    retry_count: 0,
    upstream_error: null,
    created_at: "2026-12-30T00:00:00Z",
  }
}

function makeRange(startID: number, count: number): UsageLog[] {
  return Array.from({ length: count }, (_, i) => makeLog(startID + i))
}

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <UsageLogsPage />
    </QueryClientProvider>,
  )
}

describe("UsageLogsPage", () => {
  beforeEach(() => {
    usageLogsMock.mockReset()
    downloadCSVMock.mockReset()
    usageLogsToCSVMock.mockClear()
    toastSuccessMock.mockReset()
    toastErrorMock.mockReset()
  })

  it("passes AbortSignal to usageLogs from the list query", async () => {
    usageLogsMock.mockResolvedValue({ items: [], total: 0 })
    renderPage()

    await waitFor(() => {
      expect(usageLogsMock).toHaveBeenCalled()
    })
    const [, signal] = usageLogsMock.mock.calls[0]
    expect(signal).toBeInstanceOf(AbortSignal)
  })

  it("deduplicates overlapping pages without fetching an extra empty page or misreporting the 100k cap", async () => {
    const exportCalls: Array<{ page: number; page_size: number }> = []
    usageLogsMock.mockImplementation(async (params: { page: number; page_size: number }) => {
      if (params.page_size !== 1000) {
        return { items: [], total: 0 }
      }
      exportCalls.push(params)
      if (params.page === 1) {
        return { items: makeRange(1, 1000), total: 1500 }
      }
      // Simulate 1 overlapping row (id=1000) plus 500 new rows while total bumped to 1501.
      return { items: makeRange(1000, 501), total: 1501 }
    })

    renderPage()
    const user = userEvent.setup()
    await user.click(screen.getByRole("button", { name: "导出 CSV" }))

    await waitFor(() => {
      expect(downloadCSVMock).toHaveBeenCalledTimes(1)
    })
    expect(exportCalls.map((c) => c.page)).toEqual([1, 2])
    expect(usageLogsToCSVMock).toHaveBeenCalledTimes(1)
    expect(usageLogsToCSVMock.mock.calls[0][0]).toHaveLength(1500)
    expect(toastErrorMock).not.toHaveBeenCalled()
    expect(toastSuccessMock).toHaveBeenCalledWith("已导出 1500 条记录")
  })

  it("warns when export hits the 100-page (100k) cap", async () => {
    usageLogsMock.mockImplementation(async (params: { page: number; page_size: number }) => {
      if (params.page_size !== 1000) {
        return { items: [], total: 0 }
      }
      const start = (params.page - 1) * 1000 + 1
      return { items: makeRange(start, 1000), total: 100500 }
    })

    renderPage()
    const user = userEvent.setup()
    await user.click(screen.getByRole("button", { name: "导出 CSV" }))

    await waitFor(() => {
      expect(downloadCSVMock).toHaveBeenCalledTimes(1)
    })
    expect(toastErrorMock).toHaveBeenCalledWith(
      "数据量超过 10 万条，仅导出前 100000 条，请缩小时间范围",
    )
    expect(usageLogsToCSVMock.mock.calls[0][0]).toHaveLength(100000)
    expect(toastSuccessMock).toHaveBeenCalledWith("已导出 100000 条记录")
  })

  it("aborts in-flight export on unmount without downloading or toasting", async () => {
    let exportSignal: AbortSignal | undefined
    usageLogsMock.mockImplementation(
      (params: { page: number; page_size: number }, signal?: AbortSignal) => {
        if (params.page_size !== 1000) {
          return Promise.resolve({ items: [], total: 0 })
        }
        exportSignal = signal
        return new Promise(() => {
          // Stay pending until unmount aborts the controller.
        })
      },
    )

    const { unmount } = renderPage()
    const user = userEvent.setup()
    await user.click(screen.getByRole("button", { name: "导出 CSV" }))

    await waitFor(() => {
      expect(exportSignal).toBeInstanceOf(AbortSignal)
    })
    expect(exportSignal?.aborted).toBe(false)

    unmount()
    expect(exportSignal?.aborted).toBe(true)
    expect(downloadCSVMock).not.toHaveBeenCalled()
    expect(toastErrorMock).not.toHaveBeenCalled()
    expect(toastSuccessMock).not.toHaveBeenCalled()
  })
})
