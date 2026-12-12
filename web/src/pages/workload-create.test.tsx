import { afterEach, expect, test, vi } from "vitest"
import { validateCatalogBinding } from "./workload-create"

afterEach(() => {
  vi.unstubAllGlobals()
})

// The binding options come from the same filter the deep-link check runs, so one fixture list
// covers both: the versions the create forms offer are the versions the catalog accepts.
const catalog = [
  { owner: "riley", name: "mixed", versions: [
    { version: 1, status: "private" },
    { version: 2, status: "private", import: { status: "awaiting_upload" } },
    { version: 3, status: "private", import: { status: "importing" } },
    { version: 5, status: "private", import: { status: "recovery_paused" } },
    { version: 6, status: "private", import: { status: "failed" } },
    { version: 10, status: "approved" },
  ] },
  { owner: "group/lab", name: "team", versions: [
    { version: 1, status: "approved" },
    { version: 2, status: "private" },
  ] },
]

function mockCatalog() {
  return vi.stubGlobal("fetch", vi.fn(async () => Response.json({ artifacts: catalog, total: catalog.length })))
}

const binding = (source: string) => [{ type: "artifact" as const, source, mount_path: "/data", mode: "ro" as const }]
const binds = async (source: string) => validateCatalogBinding(binding(source), source, "lab")

test("the create form offers clean private and approved versions", async () => {
  mockCatalog()
  await expect(binds("me/mixed@v1")).resolves.toBeUndefined()
  await expect(binds("riley/mixed@v10")).resolves.toBeUndefined()
  await expect(binds("group/lab/team@v1")).resolves.toBeUndefined()
})

test("the create form withholds versions whose import has not finished", async () => {
  mockCatalog()
  for (const source of ["me/mixed@v2", "me/mixed@v3", "me/mixed@v5", "me/mixed@v6"]) {
    await expect(binds(source)).rejects.toThrow("unavailable in the selected group")
  }
})

test("the create form withholds group-owned private versions", async () => {
  mockCatalog()
  await expect(binds("group/lab/team@v2")).rejects.toThrow("unavailable in the selected group")
})
