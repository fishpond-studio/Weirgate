import type { ReactNode } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
import { createRule, updateRule } from "@/lib/api/rules"
import type { Rule, RuleType } from "@/lib/api/types"
import { ruleTypeDescriptions, ruleTypeLabels } from "@/lib/ruleSchemas"
import { errorMessage } from "@/lib/utils"
import {
  TimeWindowForm,
  UsagePercentForm,
  ConcurrencyForm,
  ContextLimitForm,
  CooldownForm,
  RejectForm,
} from "./RuleForms"

export function RuleFormDialog({
  channelID,
  ruleType,
  rule,
  open,
  onOpenChange,
}: {
  channelID: number
  ruleType: RuleType
  rule?: Rule
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const queryClient = useQueryClient()
  const mutation = useMutation({
    mutationFn: (config: unknown) =>
      rule ? updateRule(rule.id, { config }) : createRule(channelID, { rule_type: ruleType, config }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["rules", channelID] })
      toast.success(rule ? "规则已更新" : "规则已创建")
      onOpenChange(false)
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  const props = { initial: rule?.config, pending: mutation.isPending, onSave: mutation.mutate }
  const forms: Record<RuleType, ReactNode> = {
    time_window: <TimeWindowForm {...props} />,
    usage_percent: <UsagePercentForm {...props} />,
    concurrency: <ConcurrencyForm {...props} />,
    context_limit: <ContextLimitForm {...props} />,
    cooldown: <CooldownForm {...props} />,
    reject: <RejectForm {...props} />,
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>
            {rule ? "编辑规则" : "新建规则"} · {ruleTypeLabels[ruleType]}
          </DialogTitle>
          <DialogDescription>{ruleTypeDescriptions[ruleType]}</DialogDescription>
        </DialogHeader>
        {forms[ruleType]}
      </DialogContent>
    </Dialog>
  )
}
