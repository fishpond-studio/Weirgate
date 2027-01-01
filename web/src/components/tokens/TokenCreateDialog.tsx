import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Copy } from "lucide-react"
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
import { createToken } from "@/lib/api/tokens"
import type { TokenCreated } from "@/lib/api/types"
import { errorMessage } from "@/lib/utils"

interface TokenCreateDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  isAdmin: boolean
}

export function TokenCreateDialog({ open, onOpenChange, isAdmin }: TokenCreateDialogProps) {
  const queryClient = useQueryClient()
  const [name, setName] = useState("")
  const [expiresLocal, setExpiresLocal] = useState("")
  const [dailyLimit, setDailyLimit] = useState("")
  const [userID, setUserID] = useState("")
  const [errors, setErrors] = useState<string[]>([])
  const [created, setCreated] = useState<TokenCreated | null>(null)

  const create = useMutation({
    mutationFn: (body: {
      name: string
      expires_at?: string
      user_id?: number
      daily_token_limit?: number
    }) => createToken(body),
    onSuccess: (data) => {
      void queryClient.invalidateQueries({ queryKey: ["tokens"] })
      setCreated(data)
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  const reset = () => {
    setName("")
    setExpiresLocal("")
    setDailyLimit("")
    setUserID("")
    setErrors([])
    setCreated(null)
  }

  const submit = () => {
    const problems: string[] = []
    const trimmed = name.trim()
    if (trimmed.length < 1 || trimmed.length > 128) {
      problems.push("名称长度须为 1-128 个字符")
    }
    let expiresAt: string | undefined
    if (expiresLocal) {
      const d = new Date(expiresLocal)
      if (Number.isNaN(d.getTime())) {
        problems.push("过期时间格式不正确")
      } else if (d.getTime() <= Date.now()) {
        problems.push("过期时间必须晚于当前时间")
      } else {
        expiresAt = d.toISOString()
      }
    }
    let dailyTokenLimit: number | undefined
    const trimmedDailyLimit = dailyLimit.trim()
    if (trimmedDailyLimit !== "") {
      if (!/^\d+$/.test(trimmedDailyLimit)) {
        problems.push("每日 Token 上限须为非负整数")
      } else {
        const n = Number(trimmedDailyLimit)
        if (!Number.isSafeInteger(n)) {
          problems.push("每日 Token 上限超出允许范围")
        } else {
          dailyTokenLimit = n
        }
      }
    }
    let uid: number | undefined
    if (isAdmin && userID.trim() !== "") {
      const n = Number(userID.trim())
      if (!Number.isInteger(n) || n <= 0) {
        problems.push("用户 ID 须为正整数")
      } else {
        uid = n
      }
    }
    setErrors(problems)
    if (problems.length > 0) return
    create.mutate({
      name: trimmed,
      expires_at: expiresAt,
      user_id: uid,
      daily_token_limit: dailyTokenLimit,
    })
  }

  const copyKey = async () => {
    if (!created) return
    try {
      await navigator.clipboard.writeText(created.key)
      toast.success("密钥已复制")
    } catch {
      toast.error("复制失败，请手动选择复制")
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => {
        if (!o) reset()
        onOpenChange(o)
      }}
    >
      <DialogContent>
        {created ? (
          <>
            <DialogHeader>
              <DialogTitle>令牌已创建</DialogTitle>
              <DialogDescription>
                密钥仅显示这一次，关闭后无法再次查看，请立即复制保存。
              </DialogDescription>
            </DialogHeader>
            <div className="space-y-3">
              <div className="rounded-md border bg-muted p-3">
                <code className="block text-xs break-all">{created.key}</code>
              </div>
              <Button variant="outline" className="w-full" onClick={copyKey}>
                <Copy /> 复制密钥
              </Button>
            </div>
            <DialogFooter>
              <Button onClick={() => onOpenChange(false)}>我已保存，关闭</Button>
            </DialogFooter>
          </>
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>新建令牌</DialogTitle>
              <DialogDescription>创建用于调用转发接口的 API 令牌</DialogDescription>
            </DialogHeader>
            <div className="space-y-4">
              <div className="space-y-1">
                <Label>名称</Label>
                <Input
                  placeholder="例如：生产环境"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  maxLength={128}
                />
              </div>
              <div className="space-y-1">
                <Label>过期时间（可选）</Label>
                <Input
                  type="datetime-local"
                  value={expiresLocal}
                  onChange={(e) => setExpiresLocal(e.target.value)}
                />
                <p className="text-xs text-muted-foreground">留空表示永不过期</p>
              </div>
              <div className="space-y-1">
                <Label>每日 Token 上限（可选）</Label>
                <Input
                  placeholder="留空或 0 表示不限（按 UTC 日计）"
                  value={dailyLimit}
                  onChange={(e) => setDailyLimit(e.target.value)}
                  inputMode="numeric"
                />
              </div>
              {isAdmin && (
                <div className="space-y-1">
                  <Label>所属用户 ID（可选）</Label>
                  <Input
                    placeholder="留空则创建给自己"
                    value={userID}
                    onChange={(e) => setUserID(e.target.value)}
                    inputMode="numeric"
                  />
                </div>
              )}
              {errors.length > 0 && (
                <ul className="space-y-1 text-sm text-destructive">
                  {errors.map((e) => (
                    <li key={e}>{e}</li>
                  ))}
                </ul>
              )}
            </div>
            <DialogFooter>
              <Button variant="outline" onClick={() => onOpenChange(false)}>
                取消
              </Button>
              <Button disabled={create.isPending} onClick={submit}>
                {create.isPending ? "创建中…" : "创建"}
              </Button>
            </DialogFooter>
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}
