import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { renderHook } from "@testing-library/react"
import { cleanup, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, test, vi } from "vitest"
import { useDashboardEvents } from "./dashboard-events"

// The tail=1 resume can deliver an event twice; the second delivery must be as harmless as
// the first — the same cache keys invalidate, and nothing throws.
class SyntheticEventSource extends EventTarget {
  close = vi.fn()
  constructor(public url: string) {
    super()
    streams.push(this)
  }
}

let streams: SyntheticEventSource[]

beforeEach(() => {
  streams = []
  vi.stubGlobal("EventSource", SyntheticEventSource)
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

test("a repeated workload event invalidates its cache keys twice and nothing else", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const invalidate = vi.spyOn(client, "invalidateQueries")
  renderHook(() => useDashboardEvents("session"), {
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  })
  const stream = streams[0]
  expect(stream).toBeDefined()
  const deliver = () => stream.dispatchEvent(new MessageEvent("job.failed", { data: JSON.stringify({ resource_name: "demo" }) }))
  deliver()
  deliver()
  await waitFor(() => expect(invalidate).toHaveBeenCalledTimes(2))
  const matches = invalidate.mock.calls.map(([options]) =>
    (options as unknown as { predicate: (query: unknown) => boolean }).predicate({ queryKey: ["api", "/api/v1/jobs/demo"] } as never))
  expect(matches).toEqual([true, true])
  const elsewhere = invalidate.mock.calls.every(([options]) =>
    !(options as unknown as { predicate: (query: unknown) => boolean }).predicate({ queryKey: ["api", "/api/v1/billing/summary"] } as never))
  expect(elsewhere).toBe(true)
})
