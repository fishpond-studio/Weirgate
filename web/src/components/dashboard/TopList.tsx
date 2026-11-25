import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/Card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/Table"
import type { UsageTotals } from "@/lib/api/types"
import { formatNumber } from "@/lib/utils"

interface TopListProps {
  title: string
  items: ({ key: string } & UsageTotals)[]
}

export function TopList({ title, items }: TopListProps) {
  const top = [...items].sort((a, b) => b.requests - a.requests).slice(0, 8)
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">{title}</CardTitle>
      </CardHeader>
      <CardContent>
        {top.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">暂无数据</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>名称</TableHead>
                <TableHead className="text-right">请求数</TableHead>
                <TableHead className="text-right">Tokens</TableHead>
                <TableHead className="text-right">错误</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {top.map((it) => (
                <TableRow key={it.key}>
                  <TableCell className="max-w-40">
                    <span className="block truncate font-medium">{it.key}</span>
                  </TableCell>
                  <TableCell className="text-right">{formatNumber(it.requests)}</TableCell>
                  <TableCell className="text-right">
                    {formatNumber(it.prompt_tokens + it.completion_tokens)}
                  </TableCell>
                  <TableCell className="text-right">
                    {it.errors > 0 ? (
                      <span className="text-destructive">{formatNumber(it.errors)}</span>
                    ) : (
                      0
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
    </Card>
  )
}
