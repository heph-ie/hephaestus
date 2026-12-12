import { readFileSync } from "node:fs"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, test, vi } from "vitest"
import { BindingFields, validateCatalogBinding } from "./workload-create"

// The contract table the store tests run on drives the form exactly as it drives the sheet:
// the offered options are the table's bindable versions, and the deep-link check runs on the
// same options. One source in internal/store/testdata.
type CaseFile = {
  artifacts: { key: string; owner: string; kind: string; name: string; pageOnly: boolean; versions: { version: number; status: string; import?: string | null; canRetryArchive?: boolean }[] }[]
  cases: {
    id: string
    artifact: string
    actor: { creator: boolean; owned: boolean; role: string }
    target: number
    expect: { web: Record<string, boolean>; server: Record<string, string> | null }
  }[]
}
const spec = JSON.parse(readFileSync("../internal/store/testdata/artifact-cases.json", "utf8")) as CaseFile

// What the catalog returns to the form: every fixture artifact with the import states the
// payload carries, page-only states included.
const listing = spec.artifacts.map((a) => ({
  id: a.key, name: a.name, owner: a.owner, type: a.kind,
  versions: a.versions.map((v) => ({
    version: v.version, status: v.status,
    ...(v.import ? { import: { status: v.import, can_retry_archive: v.canRetryArchive } } : {}),
  })),
}))

// The option value for a version: me/ while private, the owner's name once published.
const sourceOf = (artifact: CaseFile["artifacts"][number], version: number) => {
  const v = artifact.versions.find((candidate) => candidate.version === version)!
  return `${v.status === "private" ? "me" : artifact.owner}/${artifact.name}@v${v.version}`
}

// The offered set is every bindable case of the table, deduplicated across actors.
const offered = () => {
  const values = new Set<string>()
  for (const c of spec.cases) {
    if (!c.expect.web.bindable) continue
    const artifact = spec.artifacts.find((a) => a.key === c.artifact)!
    values.add(sourceOf(artifact, c.target))
  }
  return [...values].sort()
}

function mockCatalog() {
  return vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const path = String(input)
    if (path.startsWith("/api/v1/datasets")) return Response.json([])
    if (path.startsWith("/api/v1/artifacts?")) return Response.json({ artifacts: listing, total: listing.length })
    return Response.json({})
  }))
}

const binds = async (source: string) => validateCatalogBinding([{ type: "artifact" as const, source, mount_path: "/data", mode: "ro" as const }], source, "lab")

// Radix scrolls the focused option into view when a combobox opens.
Element.prototype.scrollIntoView ??= () => {}

beforeEach(() => {
  // Radix popovers observe their trigger's size.
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

test("the binding combobox offers exactly the contract table's bindable versions", async () => {
  mockCatalog()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><BindingFields group="lab" /></QueryClientProvider>)
  fireEvent.click(await screen.findByRole("button", { name: "Add data binding" }))
  fireEvent.click(await screen.findByRole("combobox", { name: "Artifact or dataset" }))
  const list = await screen.findByRole("listbox", { name: "Artifact or dataset options" })
  const values = within(list).getAllByRole("option").map((option) => option.textContent?.trim())
  expect(values?.sort()).toEqual(offered())
})

test("the deep-link check accepts the offered sources", async () => {
  mockCatalog()
  for (const source of offered()) {
    await expect(binds(source)).resolves.toBeUndefined()
  }
})

test("the deep-link check refuses every version the table does not offer", async () => {
  mockCatalog()
  const refused: string[] = []
  for (const artifact of spec.artifacts) {
    for (const v of artifact.versions) {
      for (const prefix of v.status === "private" ? ["me", artifact.owner] : [artifact.owner]) {
        const source = `${prefix}/${artifact.name}@v${v.version}`
        if (!offered().includes(source)) refused.push(source)
      }
    }
  }
  expect(refused.length).toBeGreaterThan(0)
  for (const source of refused) {
    await expect(binds(source)).rejects.toThrow("unavailable in the selected group")
  }
})
