import type { UsageLog } from "./api/types"

// csvCell escapes one field for RFC 4180: quote when it contains a comma,
// quote, CR or LF, and double any embedded quote. Leading =, +, -, @, tab,
// CR, LF, or whitespace/BOM followed by =, +, -, @ are prefixed with a single
// quote so a spreadsheet treats user-controlled text as text rather than a
// formula (CSV injection).
export function csvCell(value: unknown): string {
  if (value === null || value === undefined) return ""
  let s = String(value)
  if (/^([=+\-@\t\r\n]|[\s\uFEFF]+[=+\-@])/.test(s)) {
    s = "'" + s
  }
  if (/[",\r\n]/.test(s)) {
    return `"${s.replace(/"/g, '""')}"`
  }
  return s
}

// usageLogColumns is the exported column order. Header labels are human-facing
// while the keys match the API field names.
const usageLogColumns: { key: keyof UsageLog; label: string }[] = [
  { key: "id", label: "id" },
  { key: "request_id", label: "request_id" },
  { key: "created_at", label: "created_at" },
  { key: "user_id", label: "user_id" },
  { key: "token_id", label: "token_id" },
  { key: "channel_id", label: "channel_id" },
  { key: "entry_protocol", label: "entry_protocol" },
  { key: "kind", label: "kind" },
  { key: "model", label: "model" },
  { key: "upstream_model", label: "upstream_model" },
  { key: "is_stream", label: "is_stream" },
  { key: "prompt_tokens", label: "prompt_tokens" },
  { key: "completion_tokens", label: "completion_tokens" },
  { key: "cache_read_tokens", label: "cache_read_tokens" },
  { key: "cache_write_tokens", label: "cache_write_tokens" },
  { key: "status_code", label: "status_code" },
  { key: "error_code", label: "error_code" },
  { key: "end_reason", label: "end_reason" },
  { key: "latency_ms", label: "latency_ms" },
  { key: "first_token_ms", label: "first_token_ms" },
  { key: "retry_count", label: "retry_count" },
  { key: "upstream_error", label: "upstream_error" },
]

// usageLogsToCSV renders header plus one row per log.
export function usageLogsToCSV(rows: UsageLog[]): string {
  const header = usageLogColumns.map((c) => csvCell(c.label)).join(",")
  const body = rows.map((row) =>
    usageLogColumns.map((c) => csvCell(row[c.key])).join(","),
  )
  return [header, ...body].join("\r\n") + "\r\n"
}

// downloadCSV triggers a browser download of text under filename. A BOM is
// prepended so Excel opens UTF-8 correctly instead of mojibake.
export function downloadCSV(filename: string, text: string): void {
  const blob = new Blob(["﻿" + text], { type: "text/csv;charset=utf-8;" })
  const url = URL.createObjectURL(blob)
  const a = document.createElement("a")
  a.href = url
  a.download = filename
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  URL.revokeObjectURL(url)
}
