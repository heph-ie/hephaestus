import "@testing-library/jest-dom/vitest"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, test, vi } from "vitest"
import { MemoryRouter } from "react-router"
import { Artifacts } from "./artifacts"
import { useGroupScope } from "@/lib/groups"
import type { MeResponse } from "@/lib/types"

vi.mock("@/lib/intervals", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/intervals")>()),
  convergencePollMs: 30,
}))

Element.prototype.scrollIntoView ??= () => {}

const me = { username: "riley", namespace: "riley", groups: [], role: "member" } as MeResponse
const adminMe: MeResponse = { ...me, role: "admin" }
const memberships = [{ id: "lab", display_name: "Lab", role: "member", default: true, status: "active" }]

const detailPath = "/api/v1/artifacts/mixed?group=lab"
const listPath = "/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"

const version = (n: number, status: string, imp?: { status: string; can_retry_archive?: boolean }) => ({
  id: `v${n}`, version: n, status, ...(imp ? { import: imp } : {}),
})
// The mixed artifact of the contract table, as the detail payload the sheet reads.
const mixedVersions = [
  version(1, "private"),
  version(2, "private", { status: "awaiting_upload" }),
  version(3, "private", { status: "importing" }),
  version(4, "private", { status: "imported" }),
  version(5, "private", { status: "recovery_paused" }),
  version(6, "private", { status: "failed", can_retry_archive: true }),
  version(7, "failed"),
  version(8, "rejected"),
  version(9, "pending_approval"),
  version(10, "approved"),
]
const detailPayload = (owned: boolean, creator: boolean, versions = mixedVersions) => ({
  id: "mixed", name: "mixed", owner: "riley", type: "dataset", owned, creator, versions,
})

function mockAPI(routes: Record<string, unknown>) {
  const fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    const route = routes[`${init?.method ?? "GET"} ${path}`] ?? routes[path]
    if (typeof route === "function") return (route as () => Response)()
    if (init?.method && init.method !== "GET") return new Response(null, { status: 204 })
    const body = path === "/api/v1/groups" ? memberships : route ?? {}
    return body instanceof Response ? body : Response.json(body)
  })
  vi.stubGlobal("fetch", fetch)
  return fetch
}

function View({ me }: { me: MeResponse }) {
  const scope = useGroupScope(false)
  return <Artifacts me={me} refresh={() => {}} group="lab" scope={scope} />
}

function renderArtifacts(me: MeResponse, path = "/artifacts?selected=mixed", client = new QueryClient({ defaultOptions: { queries: { retry: false } } })) {
  return render(
    <QueryClientProvider client={client}><MemoryRouter initialEntries={[path]}><View me={me} /></MemoryRouter></QueryClientProvider>)
}

// Version rows carry no accessible name in this table, so match on their leading version text.
// An open Radix menu hides the table, so hidden rows count here.
function versionRow(n: number) {
  const row = screen.getAllByRole("row", { hidden: true }).find((candidate) => candidate.textContent?.trimStart().startsWith(`v${n}`))
  if (!row) throw new Error(`no table row for v${n}`)
  return within(row)
}

async function openVersionMenu(n: number) {
  const trigger = await screen.findByRole("button", { name: `Version v${n} actions` })
  trigger.focus()
  fireEvent.keyDown(trigger, { key: "Enter" })
  return screen.findByRole("menu")
}

async function closeMenu() {
  // Radix handles Escape on the document, not on window.
  fireEvent.keyDown(document, { key: "Escape" })
}

beforeEach(() => {
  // The group scope persists its selection in localStorage, which jsdom leaves unusable.
  const storage = new Map<string, string>()
  vi.stubGlobal("localStorage", {
    getItem: (key: string) => storage.get(key) ?? null,
    setItem: (key: string, value: string) => storage.set(key, value),
  })
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

test("the creator's menu follows each version's state", async () => {
  history.replaceState({}, "", "/artifacts?selected=mixed")
  mockAPI({ [listPath]: { artifacts: [], total: 0 }, [detailPath]: detailPayload(true, true) })
  renderArtifacts(me)

  // v1: clean private version — everything is on offer.
  let menu = await openVersionMenu(1)
  expect(within(menu).getByRole("menuitem", { name: "Create Job" })).toHaveAttribute("href", expect.stringContaining("/workloads/jobs?binding=me%2Fmixed%40v1"))
  expect(within(menu).getByRole("menuitem", { name: "Create DevPod" })).toHaveAttribute("href", expect.stringContaining("/workloads/devpods?binding=me%2Fmixed%40v1"))
  within(menu).getByRole("menuitem", { name: "Upload archive" })
  within(menu).getByRole("menuitem", { name: "Import" })
  expect(within(menu).getByRole("menuitem", { name: "Publish" })).not.toHaveAttribute("aria-disabled")
  within(menu).getByRole("menuitem", { name: "Delete version" })
  // The open menu may leave the table aria-hidden while it closes; browse among hidden nodes.
  await closeMenu()
  expect(await versionRow(1).findByRole("button", { name: "Browse", hidden: true })).toBeVisible()

  // v2: awaiting upload — retry the archive, publish stays disabled, no delete.
  menu = await openVersionMenu(2)
  within(menu).getByRole("menuitem", { name: "Retry archive import" })
  expect(within(menu).getByRole("menuitem", { name: "Publish" })).toHaveAttribute("aria-disabled", "true")
  expect(within(menu).queryByRole("menuitem", { name: "Delete version" })).toBeNull()
  expect(versionRow(2).queryByRole("button", { name: "Browse" })).toBeNull()
  await closeMenu()

  // v3: importing — only a disabled publish; the artifact delete is blocked.
  menu = await openVersionMenu(3)
  expect(within(menu).getByRole("menuitem", { name: "Publish" })).toHaveAttribute("aria-disabled", "true")
  expect(within(menu).queryByRole("menuitem", { name: "Delete version" })).toBeNull()
  await closeMenu()
  expect(screen.getByRole("button", { name: "Delete" })).toBeDisabled()

  // v4: imported — bindable again, deletable, publishable.
  menu = await openVersionMenu(4)
  within(menu).getByRole("menuitem", { name: "Create Job" })
  within(menu).getByRole("menuitem", { name: "Publish" })
  within(menu).getByRole("menuitem", { name: "Delete version" })
  await closeMenu()

  // v5: paused recovery — the creator retries it, nothing else.
  menu = await openVersionMenu(5)
  within(menu).getByRole("menuitem", { name: "Retry recovery" })
  expect(within(menu).queryByRole("menuitem", { name: "Delete version" })).toBeNull()
  await closeMenu()

  // v6: failed archive import — retry and delete both, no publish, no bind.
  menu = await openVersionMenu(6)
  within(menu).getByRole("menuitem", { name: "Retry archive import" })
  within(menu).getByRole("menuitem", { name: "Delete version" })
  expect(within(menu).getByRole("menuitem", { name: "Publish" })).toHaveAttribute("aria-disabled", "true")
  expect(within(menu).queryByRole("menuitem", { name: "Create Job" })).toBeNull()
  await closeMenu()

  // v7: failed publication copy — republish and delete.
  menu = await openVersionMenu(7)
  expect(within(menu).getByRole("menuitem", { name: "Publish" })).not.toHaveAttribute("aria-disabled")
  within(menu).getByRole("menuitem", { name: "Delete version" })
  await closeMenu()

  // v8: rejected — publish, withdraw, delete.
  menu = await openVersionMenu(8)
  within(menu).getByRole("menuitem", { name: "Withdraw" })
  within(menu).getByRole("menuitem", { name: "Publish" })
  within(menu).getByRole("menuitem", { name: "Delete version" })
  await closeMenu()

  // v9: pending approval — withdraw only; the private binding the server allows stays unoffered.
  menu = await openVersionMenu(9)
  within(menu).getByRole("menuitem", { name: "Withdraw" })
  expect(within(menu).queryByRole("menuitem", { name: "Create Job" })).toBeNull()
  await closeMenu()

  // v10: approved — bind through the owner's name, no manage actions.
  menu = await openVersionMenu(10)
  expect(within(menu).getByRole("menuitem", { name: "Create Job" })).toHaveAttribute("href", expect.stringContaining("/workloads/jobs?binding=riley%2Fmixed%40v10"))
  expect(within(menu).queryByRole("menuitem", { name: "Delete version" })).toBeNull()
  await closeMenu()
})

test("a member who neither owns nor created the artifact sees no manage actions", async () => {
  history.replaceState({}, "", "/artifacts?selected=mixed")
  mockAPI({ [listPath]: { artifacts: [], total: 0 }, [detailPath]: detailPayload(false, false) })
  renderArtifacts(me)

  // Ready versions keep their Browse, private versions offer nothing, and the approved one
  // still offers workload creation to everyone — but no delete anywhere.
  expect((await screen.findAllByRole("button", { name: "Browse" })).length).toBeGreaterThan(0)
  expect(screen.queryByRole("button", { name: "Version v1 actions" })).toBeNull()
  expect(screen.getByRole("button", { name: "Version v10 actions" })).toBeVisible()
  expect(screen.queryByRole("button", { name: "Delete" })).toBeNull()
})

test("the platform admin sees the delete but no version actions on private versions", async () => {
  history.replaceState({}, "", "/artifacts?selected=mixed")
  mockAPI({ [listPath]: { artifacts: [], total: 0 }, [detailPath]: detailPayload(false, false) })
  renderArtifacts(adminMe)

  expect(await screen.findByRole("button", { name: "Delete" })).toBeDisabled()
  expect(screen.queryByRole("button", { name: "Version v1 actions" })).toBeNull()
  expect(screen.getByRole("button", { name: "Version v10 actions" })).toBeVisible()
})

test("a refused whole delete refreshes the detail, keeps the dialog's error, and never retries", async () => {
  history.replaceState({}, "", "/artifacts?selected=mixed")
  // The version is clean when the sheet opens; a transfer starts before the confirm click
  // lands, so the server refuses a delete the UI could not know was blocked.
  let transfer = false
  const fetch = mockAPI({
    [listPath]: { artifacts: [], total: 0 },
    [detailPath]: () => Response.json(detailPayload(true, true, [version(1, "private", transfer ? { status: "importing" } : undefined)])),
    [`DELETE /api/v1/artifacts/mixed`]: () => {
      transfer = true
      return Response.json({ message: "artifact is unavailable or has a transfer in progress" }, { status: 409 })
    },
  })
  renderArtifacts(me)

  // The sheet and the confirm are both dialogs; the confirm is the one named by its title.
  const confirm = () => screen.getByRole("dialog", { name: "Delete mixed?" })
  fireEvent.click(await screen.findByRole("button", { name: "Delete" }))
  fireEvent.click(await within(confirm()).findByRole("button", { name: "Delete" }))
  expect(await within(confirm()).findByText("artifact is unavailable or has a transfer in progress")).toBeVisible()
  const deletes = () => fetch.mock.calls.filter(([path, init]) => String(path).startsWith("/api/v1/artifacts/mixed") && init?.method === "DELETE").length
  expect(deletes()).toBe(1)
  expect(fetch.mock.calls.filter(([path]) => path === detailPath).length).toBeGreaterThanOrEqual(2)
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(deletes()).toBe(1)
  // The dialog stays open for a deliberate second click; the sheet behind shows the phase.
  expect(within(confirm()).getByRole("button", { name: "Delete" })).toBeVisible()
  expect(await screen.findByText(/^importing$/i)).toBeVisible()
})

test("the detail polls while a phase advances and stops when it ends or the sheet unmounts", async () => {
  history.replaceState({}, "", "/artifacts?selected=mixed")
  let versions = [version(1, "copying")]
  const fetch = mockAPI({
    [listPath]: { artifacts: [], total: 0 },
    [detailPath]: () => Response.json(detailPayload(true, true, versions)),
  })
  vi.useFakeTimers()
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const view = renderArtifacts(me, "/artifacts?selected=mixed", client)
  const reads = () => fetch.mock.calls.filter(([path]) => path === detailPath).length
  await vi.advanceTimersByTimeAsync(0)
  expect(reads()).toBe(1)
  await vi.advanceTimersByTimeAsync(100)
  expect(reads()).toBeGreaterThan(1)

  // The copy finishes: the next poll observes it and the polling stops.
  versions = [version(1, "approved")]
  await vi.advanceTimersByTimeAsync(100)
  const settled = reads()
  await vi.advanceTimersByTimeAsync(200)
  expect(reads()).toBe(settled)

  // The state moves on again while the sheet is open: the next poll re-arms the interval.
  versions = [version(1, "copying")]
  await act(async () => { await client.refetchQueries() })
  await vi.advanceTimersByTimeAsync(100)
  expect(reads()).toBeGreaterThan(settled)

  // An advancing sheet polls until it unmounts, and not past that.
  view.unmount()
  const atUnmount = reads()
  await vi.advanceTimersByTimeAsync(200)
  expect(reads()).toBe(atUnmount)
})
