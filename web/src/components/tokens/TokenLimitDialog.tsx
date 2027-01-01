import { useEffect, useRef, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/Button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
import { Input } from "@/components/ui/Input"
import { Label } from "@/components/ui/Label"
import { updateTokenDailyLimit } from "@/lib/api/tokens"
import type { Token } from "@/lib/api/types"
import { errorMessage } from "@/lib/utils"

interface TokenLimitDialogProps {
  token: Token | null
  onOpenChange: (open: boolean) => void
}

export function TokenLimitDialog({ token, onOpenChange }: TokenLimitDialogProps) {
  const queryClient = useQueryClient()
  const [limitText, setLimitText] = useState("")
  const [error, setError] = useState("")
  const activeTokenIDRef = useRef<number | null>(null)

  useEffect(() => {
    activeTokenIDRef.current = token?.id ?? null
    if (token) {
      setLimitText(token.daily_token_limit > 0 ? String(token.daily_token_limit) : "")
      setError("")
    }
  }, [token])

  const update = useMutation({
    mutationFn: ({ id, limit }: { id: number; limit: number }) =>
      updateTokenDailyLimit(id, limit),
    onSuccess: (_data, variables) => {
      void queryClient.invalidateQueries({ queryKey: ["tokens"] })
      toast.success("每日上限已更新")
      if (activeTokenIDRef.current === variables.id) {
        onOpenChange(false)
      }
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  const submit = () => {
    if (!token) return
    const trimmed = limitText.trim()
    let limit = 0
    if (trimmed !== "") {
      if (!/^\d+$/.test(trimmed)) {
        setError("每日 Token 上限须为非负整数")
        return
      }
      const n = Number(trimmed)
      if (!Number.isSafeInteger(n)) {
        setError("每日 Token 上限超出允许范围")
        return
      }
      limit = n
    }
    setError("")
    update.mutate({ id: token.id, limit })
  }

  return (
    <Dialog open={token !== null} onOpenChange={onOpenChange}>
      <DialogContent>
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <DialogHeader>
            <DialogTitle>修改每日上限</DialogTitle>
            <DialogDescription>
              设置令牌「{token?.name || `#${token?.id}`}」按 UTC 日计算的 Token 上限，留空或填 0 表示不限。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="daily-token-limit-input">每日 Token 上限</Label>
            <Input
              id="daily-token-limit-input"
              placeholder="留空或 0 表示不限（按 UTC 日计）"
              value={limitText}
              onChange={(e) => setLimitText(e.target.value)}
              inputMode="numeric"
            />
            {error && <p className="text-sm text-destructive">{error}</p>}
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={update.isPending}>
              {update.isPending ? "保存中…" : "保存"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
