// The lifecycle rules an artifact version's payload drives: one predicate per server rule so
// the detail sheet, the workload forms and the deep-link check cannot drift apart. Each names
// the store condition it mirrors; internal/store/testdata/artifact-cases.json pins both sides
// to the same samples.
export type ArtifactVersion = {
  id: string
  owner: string
  name: string
  type: "dataset" | "model"
  version: number
  status: string
  size_bytes?: number
  import?: { status: string; error?: string; can_retry_archive?: boolean }
}

type VersionLike = Pick<ArtifactVersion, "status" | "import">

// ArtifactBinding's (i.phase IS NULL OR i.phase='imported'): an unknown state is not ready.
export function importReady(v: Pick<ArtifactVersion, "import">): boolean {
  return !v.import || v.import.status === "imported"
}

// The file server serves a version in five publish states and answers NOT_FOUND for anything
// else, copying included (internal/k8s/browse.go artifactScope); an unknown state browses
// nothing. importReady on top is the page's own narrowing: nobody browses half-imported data.
export function browsableVersion(v: VersionLike): boolean {
  return importReady(v) && ["approved", "private", "pending_approval", "rejected", "failed"].includes(v.status)
}

// ArtifactBinding: the group branch demands an approved version; the me/ branch would bind any
// publish status of a personal version. Offering private versions only to their creator is the
// caller's knowledge, so the sheet composes it on top of this predicate.
export function bindableVersion(v: VersionLike, artifactOwner: string): boolean {
  return importReady(v) && (v.status === "approved" ||
    (v.status === "private" && !artifactOwner.startsWith("group/")))
}

// RequestPublication skips pending_approval, copying and approved and demands a finished
// import; a copy failure (failed) may be republished.
export function publishableVersion(v: VersionLike): boolean {
  return ["private", "rejected", "failed"].includes(v.status)
}

// WithdrawArtifactVersion returns pending and rejected publications to private.
export function withdrawableVersion(v: VersionLike, actor: { owned?: boolean }): boolean {
  return actor.owned === true && ["pending_approval", "rejected"].includes(v.status)
}

// The server's recovery path reads the version under the caller's tenant and demands status
// private, so recovery stays with the creator of a personal artifact.
export function recoverableVersion(v: VersionLike, actor: { creator?: boolean }): boolean {
  return actor.creator === true && v.status === "private" && v.import?.status === "recovery_paused"
}

// StartArtifactImport fills a private version that has no import yet.
export function importableVersion(v: VersionLike, actor: { creator?: boolean }): boolean {
  return actor.creator === true && v.status === "private" && !v.import
}

// The upload session awaits the client's archive, retries a failed one, or reuses the
// awaiting state.
export function uploadableVersion(v: VersionLike, actor: { creator?: boolean }): boolean {
  return actor.creator === true && v.status === "private" &&
    (!v.import || v.import.can_retry_archive || v.import.status === "awaiting_upload")
}

// DeleteArtifactVersion: publish status private, failed or rejected, no import still running
// or waiting, and no upload the sweep has not cleaned — that last check is server-only. An
// unknown status or import state offers nothing.
export function versionDeletable(v: VersionLike): boolean {
  return ["private", "failed", "rejected"].includes(v.status) &&
    (!v.import || ["imported", "failed"].includes(v.import.status))
}

const publishStatuses = ["private", "pending_approval", "rejected", "copying", "approved", "failed"]
const importStates = ["awaiting_upload", "importing", "imported", "recovery_paused", "failed"]
const transferringImports = ["awaiting_upload", "importing", "recovery_paused"]

// DeleteArtifact: no version may be copying or carry an import that is still running or
// waiting. Where the store reads only these, an unknown status or import state also blocks —
// the UI never offers a delete it cannot vouch for.
export function artifactDeleteBlocked(a: { versions: VersionLike[] }): boolean {
  return a.versions.some((v) => !publishStatuses.includes(v.status) ||
    (v.import != null && !importStates.includes(v.import.status)) ||
    v.status === "copying" || (v.import != null && transferringImports.includes(v.import.status)))
}

// The only states a server advances on its own; everything else waits for a person.
export function versionAdvancing(v: VersionLike): boolean {
  return v.import?.status === "importing" || v.status === "copying"
}
