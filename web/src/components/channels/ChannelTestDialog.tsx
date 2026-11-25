import { useState } from "react"
import { useMutation } from "@tanstack/react-query"
import { CheckCircle2, XCircle } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/Button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
import { Label } from "@/components/ui/Label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Textarea } from "@/components/ui/Textarea"
import { testChannel } from "@/lib/api/channels"
import type { Channel, ChannelTestResult } from "@/lib/api/types"
import { errorMessage } from "@/lib/utils"

export function ChannelTestDialog({
  channel,
  open,
  onOpenChange,
}: {
  channel: Channel
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const [model, setModel] = useState(channel.models[0] ?? "")
  const [prompt, setPrompt] = useState("ping")
  const [result, setResult] = useState<ChannelTestResult | null>(null)

  const mutation = useMutation({
    mutationFn: () => testChannel(channel.id, { model, prompt }),
    onSuccess: setResult,
    onError: (err) => toast.error(errorMessage(err)),
  })

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => {
        if (!o) setResult(null)
        onOpenChange(o)
      }}
    >
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>连通性测试 · {channel.name}</DialogTitle>
          <DialogDescription>发送一条真实请求验证上游可用性。</DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-1.5">
            <Label>模型</Label>
            <Select value={model} onValueChange={setModel}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {channel.models.map((m) => (
                  <SelectItem key={m} value={m}>
                    {m}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label>测试提示词</Label>
            <Textarea rows={2} value={prompt} onChange={(e) => setPrompt(e.target.value)} />
          </div>
          <Button
            disabled={mutation.isPending || model === ""}
            onClick={() => mutation.mutate()}
          >
            {mutation.isPending ? "测试中…" : "发起测试"}
          </Button>
          {result && (
            <div className="rounded-md border p-3 text-sm">
              {result.ok ? (
                <p className="flex items-center gap-2 text-emerald-600">
                  <CheckCircle2 className="size-4" />
                  成功 · {result.latency_ms} ms · 上游模型 {result.upstream_model}
                </p>
              ) : (
                <div className="space-y-1">
                  <p className="flex items-center gap-2 text-destructive">
                    <XCircle className="size-4" /> 失败
                  </p>
                  <p className="break-all text-xs text-muted-foreground">{result.error}</p>
                </div>
              )}
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}
