import { clsx, type ClassValue } from "clsx"
import { twMerge } from "tailwind-merge"

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

export function formatDateTime(iso: string | null | undefined): string {
  if (!iso) return "—"
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString("zh-CN", { hour12: false })
}

export function formatNumber(n: number): string {
  return n.toLocaleString("zh-CN")
}

export function errorMessage(err: unknown): string {
  return err instanceof Error && err.message ? err.message : "操作失败，请稍后重试"
}
