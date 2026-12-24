import { describe, expect, it } from "vitest"

import { formatSettingValue, parseSettingInput } from "./settingsCatalog"

const listDef = {
  key: "relay.model_allowlist",
  label: "模型白名单",
  kind: "list" as const,
  hint: "",
  default: "",
}

describe("list setting kind", () => {
  it("formats a stored array one item per line", () => {
    expect(formatSettingValue("list", ["gpt-4o", "claude-sonnet-4-6"])).toBe(
      "gpt-4o\nclaude-sonnet-4-6",
    )
    expect(formatSettingValue("list", [])).toBe("")
    expect(formatSettingValue("list", null)).toBe("")
  })

  it("parses lines into a trimmed array", () => {
    const result = parseSettingInput(listDef, " gpt-4o \n\nclaude-sonnet-4-6\n")
    expect(result.error).toBeUndefined()
    expect(result.value).toEqual(["gpt-4o", "claude-sonnet-4-6"])
  })

  it("treats an empty textarea as an empty list (allow everything)", () => {
    expect(parseSettingInput(listDef, "").value).toEqual([])
    expect(parseSettingInput(listDef, "  \n ").value).toEqual([])
  })

  it("rejects duplicate entries", () => {
    const result = parseSettingInput(listDef, "gpt-4o\ngpt-4o")
    expect(result.error).toContain("重复")
  })
})
