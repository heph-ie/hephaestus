import { readFileSync } from "node:fs"
import { expect, test } from "vitest"
import {
  artifactDeleteBlocked, bindableVersion, browsableVersion, importReady, importableVersion,
  publishableVersion, recoverableVersion, uploadableVersion, versionAdvancing, versionDeletable,
  withdrawableVersion,
} from "./artifacts"

// The contract table the store tests run on drives the web predicates too: same samples, same
// expectations, one source in internal/store/testdata. Every expectation is compared against a
// production predicate — none are recomputed here — so mutating a rule turns these red.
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
  const actor = { creator: c.actor.creator, owned: c.actor.owned }
  const ready = importReady(version)
  expect(browsableVersion(version), "browse").toBe(e.browse)
  // The sheet offers private versions of personal artifacts to their creator alone.
  expect(bindableVersion(version, artifact.owner) && (version.status === "approved" || actor.creator), "bindable").toBe(e.bindable)
  expect(actor.owned && publishableVersion(version), "publishable").toBe(e.publishable)
  expect(actor.owned && publishableVersion(version) && ready, "publishEnabled").toBe(e.publishEnabled)
  expect(withdrawableVersion(version, actor), "withdrawable").toBe(e.withdrawable)
  expect(actor.owned && versionDeletable(version), "versionDeletable").toBe(e.versionDeletable)
  expect(artifactDeleteBlocked({ versions }), "artifactDeleteBlocked").toBe(e.artifactDeleteBlocked)
  expect(recoverableVersion(version, actor), "recoverable").toBe(e.recoverable)
  expect(importableVersion(version, actor), "importable").toBe(e.importable)
  expect(uploadableVersion(version, actor), "uploadable").toBe(e.uploadable)
  expect(versionAdvancing(version), "advancing").toBe(e.advancing)
})
