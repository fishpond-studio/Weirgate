import { useSearchParams } from "react-router-dom"
import { LogIn } from "lucide-react"
import { loginUrl } from "@/lib/api/auth"
import { Button } from "@/components/ui/Button"
import { ThemeToggle } from "@/components/layout/ThemeToggle"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/Card"

function safeRedirect(raw: string | null): string {
  if (!raw || !raw.startsWith("/") || raw.startsWith("//")) return "/"
  // Browsers normalise "\" to "/" in a path, so "/\evil.com" would become
  // "//evil.com" and redirect off-site. Reject any backslash too.
  if (raw.includes("\\")) return "/"
  return raw
}

export function LoginPage() {
  const [params] = useSearchParams()
  const redirect = safeRedirect(params.get("redirect"))

  return (
    <div className="relative flex min-h-screen items-center justify-center bg-muted/40 p-6">
      <div className="absolute right-4 top-4">
        <ThemeToggle />
      </div>
      <Card className="w-full max-w-sm">
        <CardHeader className="text-center">
          <CardTitle className="text-xl">Weirgate 管理面板</CardTitle>
          <CardDescription>AI 网关渠道、令牌与用量管理</CardDescription>
        </CardHeader>
        <CardContent>
          <Button
            className="w-full"
            onClick={() => window.location.assign(loginUrl(redirect))}
          >
            <LogIn />
            使用统一身份登录
          </Button>
        </CardContent>
      </Card>
    </div>
  )
}
