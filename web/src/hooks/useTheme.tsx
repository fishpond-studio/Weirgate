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
  const [systemThemeState, setSystemThemeState] = useState<ResolvedTheme>(systemTheme)
  const resolvedTheme = useMemo<ResolvedTheme>(
    () => (mode === "system" ? systemThemeState : mode),
    [mode, systemThemeState],
  )

  useEffect(() => {
    applyTheme(resolvedTheme)
  }, [resolvedTheme])

  useEffect(() => {
    if (mode !== "system") return

    const media = window.matchMedia?.(DARK_QUERY)
    if (!media) return

    const update = () => {
      setSystemThemeState(media.matches ? "dark" : "light")
    }

    update()
    if (typeof media.addEventListener === "function") {
      media.addEventListener("change", update)
      return () => media.removeEventListener("change", update)
    }

    media.addListener(update)
    return () => media.removeListener(update)
  }, [mode])

  useEffect(() => {
    const onStorage = (event: StorageEvent) => {
      if (event.storageArea && event.storageArea !== window.localStorage) return
      if (event.key !== STORAGE_KEY && event.key !== null) return

      const next = event.key === null
        ? "system"
        : event.newValue === "light" || event.newValue === "dark" || event.newValue === "system"
          ? event.newValue
          : "system"
      setModeState(next)
      const resolved = next === "system" ? systemTheme() : next
      setSystemThemeState(resolved)
      applyTheme(resolved)
    }

    window.addEventListener("storage", onStorage)
    return () => window.removeEventListener("storage", onStorage)
  }, [])

  const setMode = useCallback((next: ThemeMode) => {
    setModeState(next)
    const resolved = next === "system" ? systemTheme() : next
    setSystemThemeState(resolved)
    applyTheme(resolved)
    try {
      window.localStorage.setItem(STORAGE_KEY, next)
    } catch {
      // Theme still works for the current page when storage is unavailable.
    }
  }, [])
  const value = useMemo(() => ({ mode, resolvedTheme, setMode }), [mode, resolvedTheme, setMode])

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>
}

export function useTheme() {
  const context = useContext(ThemeContext)
  if (!context) throw new Error("useTheme must be used within ThemeProvider")
  return context
}
