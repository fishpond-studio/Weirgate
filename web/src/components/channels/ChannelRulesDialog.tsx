import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Pencil, Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/AlertDialog"
import { Button } from "@/components/ui/Button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Skeleton } from "@/components/ui/Skeleton"
import { Switch } from "@/components/ui/Switch"
import { deleteRule, listRules, updateRule } from "@/lib/api/rules"
import type { Channel, Rule, RuleType } from "@/lib/api/types"
import { ruleTypeLabels } from "@/lib/ruleSchemas"
import { errorMessage } from "@/lib/utils"
import { RuleFormDialog } from "./RuleFormDialog"

const RULE_TYPES = Object.keys(ruleTypeLabels) as RuleType[]

export function ChannelRulesDialog({
  channel,
  open,
  onOpenChange,
}: {
  channel: Channel
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const queryClient = useQueryClient()
  const [newType, setNewType] = useState<RuleType>("time_window")
  const [formTarget, setFormTarget] = useState<{ type: RuleType; rule?: Rule } | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<Rule | null>(null)

  const rules = useQuery({
    queryKey: ["rules", channel.id],
    queryFn: () => listRules(channel.id),
    enabled: open,
  })

  const invalidate = () => queryClient.invalidateQueries({ queryKey: ["rules", channel.id] })

  const toggle = useMutation({
    mutationFn: ({ rule, enabled }: { rule: Rule; enabled: boolean }) =>
      updateRule(rule.id, { enabled }),
    onSuccess: () => void invalidate(),
    onError: (err) => toast.error(errorMessage(err)),
  })

  const remove = useMutation({
    mutationFn: (id: number) => deleteRule(id),
    onSuccess: () => {
      void invalidate()
      toast.success("规则已删除")
      setDeleteTarget(null)
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>调度规则 · {channel.name}</DialogTitle>
          <DialogDescription>规则按类型叠加生效；停用后不参与调度。</DialogDescription>
        </DialogHeader>

        <div className="flex items-center gap-2">
          <Select value={newType} onValueChange={(v) => setNewType(v as RuleType)}>
            <SelectTrigger className="w-48">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {RULE_TYPES.map((t) => (
                <SelectItem key={t} value={t}>
                  {ruleTypeLabels[t]}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button size="sm" onClick={() => setFormTarget({ type: newType })}>
            <Plus /> 添加规则
          </Button>
        </div>

        {rules.isLoading ? (
          <div className="space-y-2">
            <Skeleton className="h-14 w-full" />
            <Skeleton className="h-14 w-full" />
          </div>
        ) : rules.isError ? (
          <p className="text-sm text-destructive">{errorMessage(rules.error)}</p>
        ) : rules.data?.items.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">暂无规则</p>
        ) : (
          <ul className="space-y-2">
            {rules.data?.items.map((rule) => (
              <li key={rule.id} className="flex items-start gap-3 rounded-md border p-3">
                <Switch
                  className="mt-0.5"
                  checked={rule.enabled}
                  disabled={toggle.isPending}
                  onCheckedChange={(enabled) => toggle.mutate({ rule, enabled })}
                />
                <div className="min-w-0 flex-1">
                  <div className="text-sm font-medium">{ruleTypeLabels[rule.rule_type]}</div>
                  <code className="block truncate text-xs text-muted-foreground">
                    {JSON.stringify(rule.config)}
                  </code>
                </div>
                <Button
                  variant="ghost"
                  size="icon"
                  onClick={() => setFormTarget({ type: rule.rule_type, rule })}
                >
                  <Pencil />
                </Button>
                <Button
                  variant="ghost"
                  size="icon"
                  className="text-destructive"
                  onClick={() => setDeleteTarget(rule)}
                >
                  <Trash2 />
                </Button>
              </li>
            ))}
          </ul>
        )}
      </DialogContent>

      {formTarget && (
        <RuleFormDialog
          channelID={channel.id}
          ruleType={formTarget.type}
          rule={formTarget.rule}
          open
          onOpenChange={(o) => {
            if (!o) setFormTarget(null)
          }}
        />
      )}

      <AlertDialog
        open={deleteTarget !== null}
        onOpenChange={(o) => {
          if (!o) setDeleteTarget(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除规则</AlertDialogTitle>
            <AlertDialogDescription>
              确定删除「{deleteTarget ? ruleTypeLabels[deleteTarget.rule_type] : ""}」规则？此操作不可恢复。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={remove.isPending}
              onClick={() => deleteTarget && remove.mutate(deleteTarget.id)}
            >
              删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Dialog>
  )
}
