import { Component, type ErrorInfo, type ReactNode } from "react"
import { useLocation } from "react-router-dom"

import { Button } from "@/components/ui/Button"

interface Props {
  children: ReactNode
  // title names what failed so a nested boundary reads better than a generic
  // blank page.
  title?: string
}

interface State {
  error: Error | null
}

// ErrorBoundary catches render errors in its subtree so one broken page does
// not blank the whole panel. It is deliberately class-based: React only
// supports error boundaries through componentDidCatch, not hooks.
export class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null }

  static getDerivedStateFromError(error: Error): State {
    return { error }
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    // The console is the only sink available in a static SPA; a session id in
    // the message lets an operator correlate a support report with a release.
    console.error("panel render error", error, info.componentStack)
  }

  private reset = () => this.setState({ error: null })

  render() {
    const { error } = this.state
    if (!error) return this.props.children

    return (
      <div className="m-6 rounded-lg border border-destructive/40 bg-destructive/5 p-6">
        <h2 className="text-base font-semibold">
          {this.props.title ?? "页面渲染出错"}
        </h2>
        <p className="mt-2 text-sm text-muted-foreground">
          这个页面遇到了未预期的错误。可以重试，或刷新页面；若持续出现请把控制台信息反馈给管理员。
        </p>
        <pre className="mt-3 max-h-40 overflow-auto rounded bg-muted p-3 text-xs">
          {error.message}
        </pre>
        <div className="mt-4 flex gap-2">
          <Button size="sm" onClick={this.reset}>
            重试
          </Button>
          <Button size="sm" variant="outline" onClick={() => window.location.reload()}>
            刷新页面
          </Button>
        </div>
      </div>
    )
  }
}

// RouteErrorBoundary keys the boundary by pathname so sibling routes rendered
// at the same tree position remount a fresh boundary instead of inheriting the
// previous page's error state. Without the key, navigating away from a crashed
// page kept showing its fallback because React reconciles same-type elements.
export function RouteErrorBoundary({ children, title }: Props) {
  const { pathname } = useLocation()
  return (
    <ErrorBoundary key={pathname} title={title}>
      {children}
    </ErrorBoundary>
  )
}
