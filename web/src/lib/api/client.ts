export class ApiError extends Error {
  readonly status: number
  readonly code: string

  constructor(status: number, code: string, message: string) {
    super(message)
    this.name = "ApiError"
    this.status = status
    this.code = code
  }
}

function csrfToken(): string {
  const m = document.cookie.match(/(?:^|;\s*)weirgate_csrf=([^;]*)/)
  return m ? decodeURIComponent(m[1]) : ""
}

function redirectToLogin() {
  const back = encodeURIComponent(window.location.pathname + window.location.search)
  window.location.assign(`/login?redirect=${back}`)
}

interface Envelope<T> {
  success: boolean
  data?: T
  error?: { code: string; message: string }
}

export async function apiFetch<T>(
  path: string,
  init: RequestInit = {},
): Promise<T> {
  const method = (init.method ?? "GET").toUpperCase()
  const headers = new Headers(init.headers)
  if (init.body !== undefined) headers.set("Content-Type", "application/json")
  if (method !== "GET" && method !== "HEAD") {
    headers.set("X-CSRF-Token", csrfToken())
  }

  const res = await fetch(path, {
    ...init,
    method,
    headers,
    credentials: "same-origin",
  })

  if (res.status === 401) {
    redirectToLogin()
    throw new ApiError(401, "unauthorized", "登录已失效，请重新登录")
  }

  let body: Envelope<T> | null = null
  try {
    body = (await res.json()) as Envelope<T>
  } catch {
    // non-JSON response falls through to the status check below
  }

  if (!res.ok || !body?.success) {
    throw new ApiError(
      res.status,
      body?.error?.code ?? "unknown",
      body?.error?.message ?? `请求失败（HTTP ${res.status}）`,
    )
  }
  return body.data as T
}

export function queryString(
  params: Record<string, string | number | boolean | undefined | null>,
): string {
  const sp = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== null && v !== "") sp.set(k, String(v))
  }
  const s = sp.toString()
  return s ? `?${s}` : ""
}
