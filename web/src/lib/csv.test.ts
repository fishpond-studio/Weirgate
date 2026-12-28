import { describe, expect, it } from "vitest"

import { csvCell, usageLogsToCSV } from "./csv"
import type { UsageLog } from "./api/types"

function log(overrides: Partial<UsageLog> = {}): UsageLog {
  return {
    id: 1,
    request_id: "req-1",
    user_id: 1,
    token_id: 2,
    channel_id: 3,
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
    created_at: "2026-12-05T00:00:00Z",
    ...overrides,
  }
}

describe("csvCell", () => {
  it("leaves plain values unchanged", () => {
    expect(csvCell("gpt-4o")).toBe("gpt-4o")
    expect(csvCell(42)).toBe("42")
  })

  it("quotes values with commas, quotes or newlines", () => {
    expect(csvCell("a,b")).toBe('"a,b"')
    expect(csvCell('say "hi"')).toBe('"say ""hi"""')
    expect(csvCell("line1\nline2")).toBe('"line1\nline2"')
  })

  it("renders null and undefined as empty", () => {
    expect(csvCell(null)).toBe("")
    expect(csvCell(undefined)).toBe("")
  })

  it("neutralises spreadsheet formula injection", () => {
    expect(csvCell("=1+1")).toBe("'=1+1")
    expect(csvCell("@SUM(A1)")).toBe("'@SUM(A1)")
    expect(csvCell("-1")).toBe("'-1")
    expect(csvCell("\n=1+1")).toBe('"\'\n=1+1"')
    expect(csvCell(" =1+1")).toBe("' =1+1")
    expect(csvCell("\uFEFF=SUM(A1)")).toBe("'\uFEFF=SUM(A1)")
    expect(csvCell("\t+1")).toBe("'\t+1")
    expect(csvCell("\r@cmd")).toBe('"\'\r@cmd"')
  })
})

describe("usageLogsToCSV", () => {
  it("emits a header and one row per log", () => {
    const csv = usageLogsToCSV([log(), log({ id: 2, model: "claude" })])
    const lines = csv.trimEnd().split("\r\n")
    expect(lines).toHaveLength(3)
    expect(lines[0].startsWith("id,request_id,created_at")).toBe(true)
    expect(lines[1]).toContain("req-1")
    expect(lines[2]).toContain("claude")
  })

  it("quotes an upstream error containing a comma", () => {
    const csv = usageLogsToCSV([log({ upstream_error: "bad request, retry" })])
    expect(csv).toContain('"bad request, retry"')
  })
})
