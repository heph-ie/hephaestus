import "@testing-library/jest-dom/vitest"
import { readFileSync } from "node:fs"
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

// The contract table drives the rendered sheet the same way it drives the predicates and the
// store: every case renders its own artifact and asserts what the page actually shows,
// disabled states included. One source in internal/store/testdata.
type CaseFile = {
  artifacts: { key: string; owner: string; kind: string; name: string; pageOnly: boolean; versions: { version: number; status: string; import?: string | null; canRetryArchive?: boolean }[] }[]
  cases: {
    id: string
    artifact: string
    actor: { username: string; tenant: string; creator: boolean; owned: boolean; role: string }
    target: number
    expect: { web: Record<string, boolean>; server: Record<string, string> | null }
  }[]
}
const spec = JSON.parse(readFileSync("../internal/store/testdata/artifact-cases.json", "utf8")) as CaseFile

const caseArtifact = (key: string) => spec.artifacts.find((a) => a.key === key)!

const detailPayload = (key: string, actor: { creator: boolean; owned: boolean }, versions?: { id: string; version: number; status: string; import?: { status: string; can_retry_archive?: boolean } }[]) => {
  const artifact = caseArtifact(key)
  return {
    id: key, name: artifact.name, owner: artifact.owner, type: artifact.kind,
    owned: actor.owned, creator: actor.creator,
    versions: versions ?? artifact.versions.map((v) => ({
      id: `${key}-v${v.version}`, version: v.version, status: v.status,
      ...(v.import ? { import: { status: v.import, can_retry_archive: v.canRetryArchive } } : {}),
    })),
  }
}

const listRow = (key: string) => {
  const payload = detailPayload(key, { creator: true, owned: true })
  return { id: key, name: payload.name, owner: payload.owner, versions: payload.versions }
}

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

function renderArtifacts(me: MeResponse, path = "/artifacts", refresh: () => void | Promise<void> = () => {}, client = new QueryClient({ defaultOptions: { queries: { retry: false } } })) {
  function View() {
    const scope = useGroupScope(false)
    return <Artifacts me={me} refresh={refresh} group="lab" scope={scope} />
  }
  return render(
    <QueryClientProvider client={client}><MemoryRouter initialEntries={[path]}><View /></MemoryRouter></QueryClientProvider>)
}

// Version rows carry no accessible name, so match on their leading version text; an open menu
// hides the table, so hidden rows count.
function findVersionRow(n: number) {
  return waitFor(() => {
    const row = screen.getAllByRole("row", { hidden: true }).find((candidate) => candidate.textContent?.trimStart().startsWith(`v${n}`))
    if (!row) throw new Error(`no table row for v${n}`)
    return within(row)
  }, { timeout: 2000 })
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

// One rendered test per contract case: the target version's menu shows exactly what the
// expectations allow, disabled states included, and the whole-artifact delete follows the
// blocked flag.
test.each(spec.cases.map((c) => [c.id, c] as const))("case %s", async (_, c) => {
  const actor = c.actor
  history.replaceState({}, "", `/artifacts?selected=${c.artifact}`)
  mockAPI({
    ["/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"]: { artifacts: [], total: 0 },
    [`/api/v1/artifacts/${c.artifact}?group=lab`]: detailPayload(c.artifact, actor),
  })
  const viewer = actor.role === "admin" ? adminMe : me
  renderArtifacts(viewer, `/artifacts?selected=${c.artifact}`)

  const e = c.expect.web
  const target = await findVersionRow(c.target)
  if (e.browse) expect(await target.findByRole("button", { name: "Browse", hidden: true })).toBeVisible()
  else expect(target.queryByRole("button", { name: "Browse", hidden: true })).toBeNull()

  const offered = e.bindable || e.uploadable || e.recoverable || e.importable || e.publishable || e.withdrawable || e.versionDeletable
  if (!offered) {
    expect(screen.queryByRole("button", { name: `Version v${c.target} actions` })).toBeNull()
  } else {
    const menu = await openVersionMenu(c.target)
    const item = (name: string) => within(menu).queryByRole("menuitem", { name })
    if (e.bindable) within(menu).getByRole("menuitem", { name: "Create Job" })
    else expect(item("Create Job")).toBeNull()
    if (e.publishable) {
      // Group-owned artifacts publish to the group, personal ones publish outright.
      const publish = item(caseArtifact(c.artifact).owner.startsWith("group/") ? "Publish to group" : "Publish")
      if (e.publishEnabled) expect(publish).not.toHaveAttribute("aria-disabled")
      else expect(publish).toHaveAttribute("aria-disabled", "true")
    } else expect(item("Publish")).toBeNull()
    if (e.withdrawable) within(menu).getByRole("menuitem", { name: "Withdraw" })
    else expect(item("Withdraw")).toBeNull()
    if (e.versionDeletable) within(menu).getByRole("menuitem", { name: "Delete version" })
    else expect(item("Delete version")).toBeNull()
    if (e.recoverable) within(menu).getByRole("menuitem", { name: "Retry recovery" })
    else expect(item("Retry recovery")).toBeNull()
    if (e.importable) within(menu).getByRole("menuitem", { name: "Import" })
    else expect(item("Import")).toBeNull()
    if (e.uploadable) {
      const upload = item("Upload archive") ?? item("Retry archive import")
      expect(upload).not.toBeNull()
    } else {
      expect(item("Upload archive")).toBeNull()
      expect(item("Retry archive import")).toBeNull()
    }
    await closeMenu()
  }

  if (actor.owned || actor.role === "admin") {
    const del = screen.getByRole("button", { name: "Delete" })
    if (e.artifactDeleteBlocked) expect(del).toBeDisabled()
    else expect(del).toBeEnabled()
  } else {
    expect(screen.queryByRole("button", { name: "Delete" })).toBeNull()
  }
})

test("the sheet's create links bind the version through its source string", async () => {
  history.replaceState({}, "", "/artifacts?selected=mixed")
  mockAPI({
    ["/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"]: { artifacts: [], total: 0 },
    ["/api/v1/artifacts/mixed?group=lab"]: detailPayload("mixed", { creator: true, owned: true }),
  })
  renderArtifacts(me, "/artifacts?selected=mixed")
  const menu = await openVersionMenu(1)
  expect(within(menu).getByRole("menuitem", { name: "Create Job" })).toHaveAttribute("href", expect.stringContaining("/workloads/jobs?binding=me%2Fmixed%40v1"))
  expect(within(menu).getByRole("menuitem", { name: "Create DevPod" })).toHaveAttribute("href", expect.stringContaining("/workloads/devpods?binding=me%2Fmixed%40v1"))
  await closeMenu()
})

test("a refused whole delete refreshes the detail and the list, keeps the dialog's error, and never retries", async () => {
  // The version is clean when the sheet opens; a transfer starts before the confirm click
  // lands, so the server refuses a delete the UI could not know was blocked.
  let transfer = false
  const refresh = vi.fn()
  const fetch = mockAPI({
    ["/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"]: { artifacts: [], total: 0 },
    ["/api/v1/artifacts/plain?group=lab"]: () => Response.json(detailPayload("plain", { creator: true, owned: true },
      transfer ? [{ id: "plain-v1", version: 1, status: "private", import: { status: "importing" } }] : undefined)),
    [`DELETE /api/v1/artifacts/plain`]: () => {
      transfer = true
      return Response.json({ message: "artifact is unavailable or has a transfer in progress" }, { status: 409 })
    },
  })
  renderArtifacts(me, "/artifacts?selected=plain", refresh)

  // The sheet and the confirm are both dialogs; the confirm is the one named by its title.
  const confirm = () => screen.getByRole("dialog", { name: "Delete plain?" })
  fireEvent.click(await screen.findByRole("button", { name: "Delete" }))
  fireEvent.click(await within(confirm()).findByRole("button", { name: "Delete" }))
  expect(await within(confirm()).findByText("artifact is unavailable or has a transfer in progress")).toBeVisible()
  const deletes = () => fetch.mock.calls.filter(([path, init]) => String(path).startsWith("/api/v1/artifacts/plain") && init?.method === "DELETE").length
  expect(deletes()).toBe(1)
  expect(fetch.mock.calls.filter(([path]) => path === "/api/v1/artifacts/plain?group=lab").length).toBeGreaterThanOrEqual(2)
  expect(refresh).toHaveBeenCalled()
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(deletes()).toBe(1)
  // The dialog stays open for a deliberate second click; the sheet behind shows the phase.
  expect(within(confirm()).getByRole("button", { name: "Delete" })).toBeVisible()
  expect(await screen.findByText(/^importing$/i)).toBeVisible()
})

test("a refused version delete refreshes the sheet and the list, keeps the dialog's error, and never retries", async () => {
  // quiet has no self-advancing phase, so the sheet does not poll: the second detail read can
  // only be the explicit refresh the refusal performs.
  const refresh = vi.fn()
  const fetch = mockAPI({
    ["/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"]: { artifacts: [], total: 0 },
    ["/api/v1/artifacts/quiet?group=lab"]: detailPayload("quiet", { creator: true, owned: true }),
    [`DELETE /api/v1/artifacts/quiet/versions/1`]: () => Response.json({ message: "artifact version is unavailable" }, { status: 409 }),
  })
  renderArtifacts(me, "/artifacts?selected=quiet", refresh)

  const menu = await openVersionMenu(1)
  fireEvent.click(within(menu).getByRole("menuitem", { name: "Delete version" }))
  const confirm = () => screen.getByRole("dialog", { name: "Delete v1 of quiet?" })
  fireEvent.click(await within(confirm()).findByRole("button", { name: "Delete version" }))
  expect(await within(confirm()).findByText("artifact version is unavailable")).toBeVisible()
  const deletes = () => fetch.mock.calls.filter(([path, init]) => String(path) === "/api/v1/artifacts/quiet/versions/1" && init?.method === "DELETE").length
  expect(deletes()).toBe(1)
  expect(fetch.mock.calls.filter(([path]) => path === "/api/v1/artifacts/quiet?group=lab").length).toBeGreaterThanOrEqual(2)
  expect(refresh).toHaveBeenCalled()
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(deletes()).toBe(1)
  expect(within(confirm()).getByRole("button", { name: "Delete version" })).toBeVisible()
})

test("a refused recovery retry refreshes the sheet and the list, shows the error, and never retries", async () => {
  const refresh = vi.fn()
  const fetch = mockAPI({
    ["/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"]: { artifacts: [], total: 0 },
    ["/api/v1/artifacts/pausedOnly?group=lab"]: detailPayload("pausedOnly", { creator: true, owned: true }),
    [`POST /api/v1/artifacts/pausedOnly/retry-recovery`]: () => Response.json({ message: "artifact version or upload is unavailable" }, { status: 409 }),
  })
  renderArtifacts(me, "/artifacts?selected=pausedOnly", refresh)

  const menu = await openVersionMenu(1)
  fireEvent.click(within(menu).getByRole("menuitem", { name: "Retry recovery" }))
  expect(await screen.findByText("artifact version or upload is unavailable")).toBeVisible()
  const posts = () => fetch.mock.calls.filter(([path, init]) => String(path) === "/api/v1/artifacts/pausedOnly/retry-recovery" && init?.method === "POST").length
  expect(posts()).toBe(1)
  expect(fetch.mock.calls.filter(([path]) => path === "/api/v1/artifacts/pausedOnly?group=lab").length).toBeGreaterThanOrEqual(2)
  expect(refresh).toHaveBeenCalled()
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(posts()).toBe(1)
})

test("the detail polls while a phase advances and stops when it ends or the sheet unmounts", async () => {
  let versions = [{ id: "copyingSet-v1", version: 1, status: "copying" }]
  const detailPath = "/api/v1/artifacts/copyingSet?group=lab"
  const fetch = mockAPI({
    ["/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"]: { artifacts: [], total: 0 },
    [detailPath]: () => Response.json({ ...detailPayload("copyingSet", { creator: true, owned: true }), versions }),
  })
  vi.useFakeTimers()
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const view = renderArtifacts(me, "/artifacts?selected=copyingSet", () => {}, client)
  const reads = (path: string) => fetch.mock.calls.filter(([url]) => url === path).length
  await vi.advanceTimersByTimeAsync(0)
  expect(reads(detailPath)).toBe(1)
  await vi.advanceTimersByTimeAsync(100)
  expect(reads(detailPath)).toBeGreaterThan(1)

  // The copy finishes: the next poll observes it and the polling stops.
  versions = [{ id: "copyingSet-v1", version: 1, status: "approved" }]
  await vi.advanceTimersByTimeAsync(100)
  const settled = reads(detailPath)
  await vi.advanceTimersByTimeAsync(200)
  expect(reads(detailPath)).toBe(settled)

  // The state moves on again while the sheet is open: the next poll re-arms the interval.
  versions = [{ id: "copyingSet-v1", version: 1, status: "copying" }]
  await act(async () => { await client.refetchQueries() })
  await vi.advanceTimersByTimeAsync(100)
  expect(reads(detailPath)).toBeGreaterThan(settled)

  // An advancing sheet polls until it unmounts, and not past that.
  view.unmount()
  const atUnmount = reads(detailPath)
  await vi.advanceTimersByTimeAsync(200)
  expect(reads(detailPath)).toBe(atUnmount)
})

test("the listing polls the same advancing phases and stops when they end", async () => {
  let rowVersions = [{ id: "copyingSet-v1", version: 1, status: "copying" }]
  const listPath = "/api/v1/artifacts?type=dataset&limit=50&offset=0&group=lab"
  const fetch = mockAPI({
    [listPath]: () => Response.json({ artifacts: [{ id: "copyingSet", name: "copying", owner: "riley", versions: rowVersions }], total: 1 }),
    ["/api/v1/artifacts/copyingSet?group=lab"]: detailPayload("copyingSet", { creator: true, owned: true }),
  })
  vi.useFakeTimers()
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  renderArtifacts(me, "/artifacts", () => {}, client)
  await vi.advanceTimersByTimeAsync(0)
  expect(reads(listPath)).toBe(1)
  await vi.advanceTimersByTimeAsync(100)
  expect(reads(listPath)).toBeGreaterThan(1)

  // The copy finishes: the next poll observes it and the listing stops polling.
  rowVersions = [{ id: "copyingSet-v1", version: 1, status: "approved" }]
  await vi.advanceTimersByTimeAsync(100)
  const settled = reads(listPath)
  await vi.advanceTimersByTimeAsync(200)
  expect(reads(listPath)).toBe(settled)
  function reads(path: string) {
    return fetch.mock.calls.filter(([url]) => url === path).length
  }
})
