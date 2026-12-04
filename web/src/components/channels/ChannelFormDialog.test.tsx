// @vitest-environment jsdom
import { describe, expect, it } from "vitest"
import { render, screen, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { ChannelFormDialog } from "./ChannelFormDialog"
import type { Channel } from "@/lib/api/types"

function renderDialog(channel?: Channel) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={queryClient}>
      <ChannelFormDialog channel={channel} open onOpenChange={() => {}} />
    </QueryClientProvider>,
  )
}

// The weight field is the only number input bounded at 1000. Its Label is not
// wired with htmlFor, so it cannot be found by label text; anchor on the
// structural attribute the source guard used, which is stable across relabels.
function weightInput(): HTMLInputElement {
  const inputs = screen
    .getAllByRole("spinbutton")
    .filter((input) => input.getAttribute("max") === "1000")
  expect(inputs).toHaveLength(1)
  return inputs[0] as HTMLInputElement
}

// The dialog holds several Selects, so anchor on the "密钥调度" section rather
// than the first combobox in the tree.
function strategyTrigger(): HTMLElement {
  const section = screen.getByText("密钥调度").parentElement
  if (!section) throw new Error("密钥调度 section not found")
  return within(section).getByRole("combobox")
}

async function chooseStrategy(user: ReturnType<typeof userEvent.setup>, label: string) {
  await user.click(strategyTrigger())
  await user.click(await screen.findByRole("option", { name: label }))
}

const STRATEGY_LABELS = {
  round_robin: "轮询",
  weighted_round_robin: "加权轮询",
}

describe("ChannelFormDialog key weights", () => {
  it("shows the bumped default as soon as a weighted strategy is picked", async () => {
    const user = userEvent.setup()
    renderDialog()

    // round_robin is the default: an untouched new row is 0.
    expect(weightInput()).toHaveValue(0)

    await chooseStrategy(user, STRATEGY_LABELS.weighted_round_robin)

    // The box must display the value that will be submitted, not the stale 0
    // held in form state. This is the regression the source-regex guard covered.
    expect(weightInput()).toHaveValue(1)
  })

  it("keeps an explicitly typed zero after switching to a weighted strategy", async () => {
    const user = userEvent.setup()
    renderDialog()

    const input = weightInput()
    await user.clear(input)
    await user.type(input, "0")

    await chooseStrategy(user, STRATEGY_LABELS.weighted_round_robin)

    // "Do not route here" stays reachable: the typed zero is the admin's.
    expect(weightInput()).toHaveValue(0)
  })

  it("does not bump a stored key's persisted zero", async () => {
    const user = userEvent.setup()
    renderDialog(channelWithStoredKey(0))

    await chooseStrategy(user, STRATEGY_LABELS.weighted_round_robin)

    expect(weightInput()).toHaveValue(0)
  })

  it("drops back to the raw weight when the strategy is no longer weighted", async () => {
    const user = userEvent.setup()
    renderDialog()

    await chooseStrategy(user, STRATEGY_LABELS.weighted_round_robin)
    expect(weightInput()).toHaveValue(1)

    await chooseStrategy(user, STRATEGY_LABELS.round_robin)
    expect(weightInput()).toHaveValue(0)
  })
})

function channelWithStoredKey(weight: number): Channel {
  return {
    id: 7,
    owner_id: 1,
    owner_name: "admin",
    name: "upstream",
    type: "openai",
    models: ["gpt-4o"],
    priority: 0,
    weight: 0,
    status: 1,
    health: "ok",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    can_edit: true,
    base_url: "https://example.com/v1",
    model_mapping: {},
    keys: [
      {
        id: 12,
        label: "",
        hint: "abcd",
        weight,
        status: 1,
        disabled_at: null,
        disabled_until: null,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
    ],
    keys_enabled: 1,
    auto_disable: { enabled: false, threshold: 5, latency_seconds: 0, status_codes: [], keywords: [] },
    key_policy: {
      strategy: "round_robin",
      auto_disable: { enabled: false, threshold: 3, status_codes: [401, 403], keywords: [] },
      cooldown_minutes: 0,
    },
    proxy_configured: false,
    quota_config: {
      enabled: false,
      mode: "",
      url: "",
      method: "",
      auth_source: "",
      auth_header: "",
      auth_prefix: "",
      script: "",
      timeout_seconds: 10,
      refresh_interval_minutes: 0,
    },
    quota_key_configured: false,
    quota: { state: "unknown", stale: false, items: [] },
  }
}
