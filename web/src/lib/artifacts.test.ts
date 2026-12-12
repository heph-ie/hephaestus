import { readFileSync } from "node:fs"
import { expect, test } from "vitest"
import { artifactDeleteBlocked, bindableVersion, importReady, versionAdvancing, versionDeletable } from "./artifacts"

// The contract table the store tests run on drives the web predicates too: same samples, same
// expectations, one source in internal/store/testdata. Vitest runs from web/, so the table is
// one directory up.
type CaseFile = {
  artifacts: { key: string; owner: string; versions: { version: number; status: string; import?: string | null; canRetryArchive?: boolean }[] }[]
  cases: {
    id: string
    artifact: string
    actor: { creator: boolean; owned: boolean; role: string }
    target: number
    expect: { web: Record<string, boolean>; server: Record<string, string> | null }
  }[]
}
const spec = JSON.parse(readFileSync("../internal/store/testdata/artifact-cases.json", "utf8")) as CaseFile

// The table names the import state as the API payload carries it, as an object with a status.
const asPayload = (v: { version: number; status: string; import?: string | null; canRetryArchive?: boolean }) => ({
  version: v.version, status: v.status,
  import: v.import ? { status: v.import, can_retry_archive: v.canRetryArchive } : undefined,
})

test.each(spec.cases.map((c) => [c.id, c] as const))("contract %s", (_, c) => {
  const artifact = spec.artifacts.find((a) => a.key === c.artifact)!
  const versions = artifact.versions.map(asPayload)
  const version = versions.find((v) => v.version === c.target)!
  const e = c.expect.web
  const creator = c.actor.creator
  const owned = c.actor.owned
  const ready = importReady(version)
  expect(ready, "browse").toBe(e.browse)
  // The sheet offers private versions of personal artifacts to their creator alone.
  expect(bindableVersion(version, artifact.owner) && (version.status === "approved" || creator), "bindable").toBe(e.bindable)
  expect(owned && ["private", "rejected", "failed"].includes(version.status), "publishable").toBe(e.publishable)
  expect(owned && ["private", "rejected", "failed"].includes(version.status) && ready, "publishEnabled").toBe(e.publishEnabled)
  expect(owned && ["pending_approval", "rejected"].includes(version.status), "withdrawable").toBe(e.withdrawable)
  expect(owned && versionDeletable(version), "versionDeletable").toBe(e.versionDeletable)
  expect(artifactDeleteBlocked({ versions }), "artifactDeleteBlocked").toBe(e.artifactDeleteBlocked)
  expect(creator && version.status === "private" && version.import?.status === "recovery_paused", "recoverable").toBe(e.recoverable)
  expect(creator && version.status === "private" && !version.import, "importable").toBe(e.importable)
  expect(creator && version.status === "private" &&
    (!version.import || version.import.can_retry_archive || version.import.status === "awaiting_upload"), "uploadable").toBe(e.uploadable)
  expect(versionAdvancing(version), "advancing").toBe(e.advancing)
})
