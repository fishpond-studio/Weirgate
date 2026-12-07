import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/Button"
import { Input } from "@/components/ui/Input"
import { Textarea } from "@/components/ui/Textarea"
import { updateSetting } from "@/lib/api/settings"
import type { Setting } from "@/lib/api/types"
import {
  formatSettingValue,
  parseSettingInput,
  type SettingDef,
} from "@/lib/settingsCatalog"
import { errorMessage, formatDateTime } from "@/lib/utils"

interface SettingRowProps {
  def: SettingDef
  stored?: Setting
}

export function SettingRow({ def, stored }: SettingRowProps) {
  const queryClient = useQueryClient()
  const current = stored ? formatSettingValue(def.kind, stored.value) : def.default
  const [draft, setDraft] = useState(current)
  const [error, setError] = useState("")

  const save = useMutation({
    mutationFn: (value: unknown) => updateSetting(def.key, value),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["settings"] })
      toast.success(`「${def.label}」已保存，即时生效`)
      setError("")
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  const submit = () => {
    const result = parseSettingInput(def, draft)
    if (result.error) {
      setError(result.error)
      return
    }
    setError("")
    save.mutate(result.value)
  }

  const dirty = draft !== current

  return (
    <div className="flex flex-wrap items-start gap-3 border-b py-3 last:border-b-0">
      <div className="w-64 shrink-0">
        <p className="text-sm font-medium">{def.label}</p>
        <p className="font-mono text-xs text-muted-foreground">{def.key}</p>
        <p className="mt-1 text-xs text-muted-foreground">
          {def.hint}
          {!stored && " · 当前为默认值"}
        </p>
      </div>
      <div className="min-w-52 flex-1 space-y-1">
        {def.kind === "map" || def.kind === "list" ? (
          <Textarea
            rows={4}
            className="font-mono text-xs"
            placeholder={def.kind === "map" ? "gpt-4o=60" : "gpt-4o\nclaude-sonnet-4-6"}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
          />
        ) : (
          <Input
            className="max-w-64 font-mono text-sm"
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            inputMode={def.kind === "int" ? "numeric" : undefined}
          />
        )}
        {error && <p className="text-xs text-destructive">{error}</p>}
      </div>
      <div className="flex w-44 shrink-0 flex-col items-end gap-1">
        <Button size="sm" disabled={!dirty || save.isPending} onClick={submit}>
          {save.isPending ? "保存中…" : "保存"}
        </Button>
        {stored && (
          <p className="text-xs text-muted-foreground">
            更新于 {formatDateTime(stored.updated_at)}
          </p>
        )}
      </div>
    </div>
  )
}
