import { useQuery, useQueryClient } from "@tanstack/react-query"
import { fetchMe, logout } from "@/lib/api/auth"
import type { Me } from "@/lib/api/types"

export function useAuth() {
  const query = useQuery<Me>({
    queryKey: ["me"],
    queryFn: fetchMe,
    retry: false,
    staleTime: 60_000,
  })
  return {
    me: query.data,
    isLoading: query.isPending,
    error: query.error,
    isAdmin: query.data?.role === "admin",
  }
}

export function useLogout() {
  const queryClient = useQueryClient()
  return async () => {
    try {
      await logout()
    } finally {
      queryClient.clear()
      window.location.assign("/login")
    }
  }
}
