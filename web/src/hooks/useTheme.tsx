import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react"

export type ThemeMode = "light" | "dark" | "system"

type ResolvedTheme = Exclude<ThemeMode, "system">

type ThemeContextValue = {
  mode: ThemeMode
  resolvedTheme: ResolvedTheme
  setMode: (mode: ThemeMode) => void
}

const STORAGE_KEY = "weirgate-theme"
const DARK_QUERY = "(prefers-color-scheme: dark)"

const ThemeContext = createContext<ThemeContextValue | null>(null)

function readMode(): ThemeMode {
  try {
    const value = window.localStorage.getItem(STORAGE_KEY)
    if (value === "light" || value === "dark" || value === "system") return value
  } catch {
    return "system"
  }
  return "system"
}

function systemTheme(): ResolvedTheme {
  return window.matchMedia?.(DARK_QUERY).matches ? "dark" : "light"
}

function applyTheme(theme: ResolvedTheme) {
  const root = document.documentElement
  root.classList.toggle("dark", theme === "dark")
  root.style.colorScheme = theme
}

export function ThemeProvider({ children }: { children: ReactNode }) {
  const [mode, setModeState] = useState<ThemeMode>(readMode)
  const [resolvedTheme, setResolvedTheme] = useState<ResolvedTheme>(() =>
    mode === "system" ? systemTheme() : mode,
  )

  useEffect(() => {
    const media = window.matchMedia?.(DARK_QUERY)
    const update = () => {
      const next = mode === "system" ? (media?.matches ? "dark" : "light") : mode
      applyTheme(next)
      setResolvedTheme(next)
    }

    update()
    try {
      window.localStorage.setItem(STORAGE_KEY, mode)
    } catch {
      // Theme still works for the current page when storage is unavailable.
    }

    if (mode !== "system" || !media) return
    media.addEventListener("change", update)
    return () => media.removeEventListener("change", update)
  }, [mode])

  const setMode = useCallback((next: ThemeMode) => setModeState(next), [])
  const value = useMemo(() => ({ mode, resolvedTheme, setMode }), [mode, resolvedTheme, setMode])

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>
}

export function useTheme() {
  const context = useContext(ThemeContext)
  if (!context) throw new Error("useTheme must be used within ThemeProvider")
  return context
}
