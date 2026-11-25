import { useQuery } from "@tanstack/react-query"
import { PageHeader } from "@/components/layout/PageHeader"
import { SettingRow } from "@/components/settings/SettingRow"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/Card"
import { Skeleton } from "@/components/ui/Skeleton"
import { listSettings } from "@/lib/api/settings"
import type { Setting } from "@/lib/api/types"
import { SETTING_GROUPS } from "@/lib/settingsCatalog"
import { errorMessage } from "@/lib/utils"

export function SettingsPage() {
  const settings = useQuery({
    queryKey: ["settings"],
    queryFn: listSettings,
  })

  const byKey = new Map<string, Setting>(
    (settings.data?.items ?? []).map((s) => [s.key, s]),
  )

  return (
    <div>
      <PageHeader title="系统配置" description="运行参数在线调整，保存即生效（管理员）" />

      {settings.isLoading ? (
        <div className="space-y-4">
          {Array.from({ length: 3 }, (_, i) => (
            <Skeleton key={i} className="h-48 w-full" />
          ))}
        </div>
      ) : settings.isError ? (
        <p className="py-6 text-center text-sm text-destructive">
          {errorMessage(settings.error)}
        </p>
      ) : (
        <div className="space-y-4">
          {SETTING_GROUPS.map((group) => (
            <Card key={group.title}>
              <CardHeader>
                <CardTitle className="text-base">{group.title}</CardTitle>
              </CardHeader>
              <CardContent>
                {group.items.map((def) => {
                  const stored = byKey.get(def.key)
                  return (
                    <SettingRow
                      key={`${def.key}-${stored?.updated_at ?? "default"}`}
                      def={def}
                      stored={stored}
                    />
                  )
                })}
              </CardContent>
            </Card>
          ))}
        </div>
      )}
    </div>
  )
}
