import { useEffect, useRef, useState } from "react"
import { Link, useSearchParams } from "react-router"
import { Ellipsis, Plus } from "lucide-react"
import { toast } from "sonner"
import { convergencePollMs } from "@/lib/intervals"
import { ConfirmDialog, DetailSheet, ErrorAlert, FormDialog, formText, Pagination, pageSize, QueryState, Status, TextField } from "@/components/dashboard"
import { DataTable } from "@/components/data-table"
import { Button } from "@/components/ui/button"
import { FileBrowser } from "@/components/file-browser"
import { Badge } from "@/components/ui/badge"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Progress } from "@/components/ui/progress"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Sheet } from "@/components/ui/sheet"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { ApiError, get, messageOf, mutate, resource, useGroupQuery, useQuery, withGroup } from "@/lib/api"
import { artifactDeleteBlocked, bindableVersion, importReady, publishableVersion, versionAdvancing, versionDeletable, type ArtifactVersion } from "@/lib/artifacts"
import type { PageProps } from "./overview"
import { formatBytes } from "@/lib/format"

type Artifact = {
  id: string
  owner: string
  name: string
  owned?: boolean
  creator?: boolean
  description?: string
  tags?: string[]
  versions: ArtifactVersion[]
}

type ArtifactDialog = { action: "create"; group?: string }
  | { action: "edit"; artifact: Artifact }
  | { action: "import"; artifact: Artifact; version: number; group?: string }
  | { action: "upload"; artifact: Artifact; version: number; group?: string }
  | { action: "delete"; artifact: Artifact }
  | { action: "delete-version"; artifact: Artifact; version: ArtifactVersion }

const kinds = ["dataset", "model"] as const
const filters = ["All", "Private", "Group", "Public"] as const
type ArtifactRow = Artifact & { open: (trigger: HTMLButtonElement) => void }
function visibility(item: Artifact) {
  if (item.owner.startsWith("group/")) return "Group"
  return item.versions.some((version) => version.status === "approved") ? "Public" : "Private"
}

function latest(item: Artifact) {
  return item.versions.reduce<ArtifactVersion | undefined>((current, version) =>
    !current || current.version < version.version ? version : current, undefined)
}

function Tags({ tags }: { tags?: string[] }) {
  return tags?.length ? <div className="flex flex-wrap gap-1">{tags.map((tag) =>
    <Badge key={tag} variant="secondary">{tag}</Badge>)}</div> : <span className="text-muted-foreground">—</span>
}

const artifactColumns: React.ComponentProps<typeof DataTable<ArtifactRow>>["columns"] = [
  { accessorKey: "name", header: "Name", cell: ({ row }) => <div>
    <Button variant="link" className="h-auto p-0" onClick={(event) => row.original.open(event.currentTarget)}>{row.original.name}</Button>
    <div className="font-mono text-xs text-muted-foreground">{row.original.owner}</div>
  </div> },
  { id: "visibility", header: "Visibility", cell: ({ row }) => <Badge variant="outline">{visibility(row.original)}</Badge> },
  { id: "latest", header: "Latest Version", cell: ({ row }) => {
    const version = latest(row.original)
    return <span className="font-mono tabular-nums">{version ? `v${version.version}` : "—"}</span>
  } },
  { id: "size", header: "Size", cell: ({ row }) =>
    <span className="text-muted-foreground">{formatBytes(latest(row.original)?.size_bytes || undefined)}</span> },
  { id: "tags", header: "Tags", cell: ({ row }) => <Tags tags={row.original.tags} /> },
]
type VersionRow = ArtifactVersion & { actions: React.ReactNode }
const versionColumns: React.ComponentProps<typeof DataTable<VersionRow>>["columns"] = [
  { accessorKey: "version", header: "Version", cell: ({ row }) => <span className="font-mono tabular-nums">v{row.original.version}</span> },
  { id: "status", header: "Status", cell: ({ row: { original: v } }) => <>
    <Status value={v.import?.status === "recovery_paused" ? "Recovery paused" : v.import?.status === "awaiting_upload" ? "Awaiting upload" : v.status === "private" && v.import ? v.import.status : v.status} />
    {v.import?.error && <p className="mt-1 max-w-xs whitespace-normal wrap-anywhere text-xs text-destructive">{v.import.error}</p>}
  </> },
  { id: "actions", header: "Actions", cell: ({ row }) => row.original.actions },
]

type UploadTransfer = { id: string; url: string; headers: Record<string, string[]>; expires_at: string }

function putArchive(transfer: UploadTransfer, file: File, progress: (value: number) => void, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    xhr.open("PUT", transfer.url)
    for (const [name, values] of Object.entries(transfer.headers)) {
      // The browser supplies Content-Length for a File body.
      if (name.toLowerCase() !== "content-length") xhr.setRequestHeader(name, values.join(", "))
    }
    xhr.upload.onprogress = (event) => progress(Math.min(1, event.loaded / file.size))
    xhr.onerror = () => reject(new Error("Archive upload failed."))
    xhr.onabort = () => reject(new DOMException("Upload cancelled", "AbortError"))
    xhr.onload = () => {
      if ((xhr.status >= 200 && xhr.status < 300) || xhr.status === 412) resolve()
      else reject(new Error(`Archive upload failed (${xhr.status}).`))
    }
    signal.addEventListener("abort", () => xhr.abort())
    xhr.send(file)
  })
}

// The upload session is state, not a ref: the submit label and the file input depend on it, so
// every change re-renders. A running transfer can be cancelled in flight — the controller
// aborts, the dialog stays open and resets, and the server supersedes the awaiting upload row,
// so the next upload starts fresh. Closing the dialog aborts the transfer the same way.
export function ArchiveUploadDialog({ target, onClose, onCloseAutoFocus, refresh }: {
  target: Extract<ArtifactDialog, { action: "upload" }>
  onClose: () => void
  onCloseAutoFocus: (event: Event) => void
  refresh: () => Promise<void>
}) {
  const [progress, setProgress] = useState<number>()
  const [file, setFile] = useState<File>()
  const [session, setSession] = useState<{ transfer: UploadTransfer; uploaded: boolean }>()
  const controller = useRef<AbortController | undefined>(undefined)
  const cancelled = useRef(false)
  const path = resource("artifacts", target.artifact.id) + "/uploads"
  useEffect(() => () => controller.current?.abort(), [])

  function cancel() {
    cancelled.current = true
    controller.current?.abort()
    controller.current = undefined
    setSession(undefined)
    setProgress(undefined)
  }

  async function upload() {
    cancelled.current = false
    const done = new AbortController()
    controller.current = done
    try {
      await uploadAndConfirm(done.signal)
      await refresh()
    } catch (err) {
      if (cancelled.current) {
        // The user cancelled: the dialog stays open for a fresh upload, so the form reports
        // no error and keeps running.
        return false as const
      }
      throw err
    } finally {
      controller.current = undefined
    }
  }

  async function uploadAndConfirm(signal: AbortSignal) {
    if (!file || file.size === 0 || !/\.(tar\.gz|zip)$/i.test(file.name)) {
      throw new Error("Select a non-empty .tar.gz or .zip file.")
    }
    let current = session
    if (!current || (!current.uploaded && Date.parse(current.transfer.expires_at) <= Date.now())) {
      const response = await mutate(path, "POST", { version: target.version, group: target.group, size: file.size })
      current = { transfer: await response.json(), uploaded: false }
      setSession(current)
    }
    if (!current.uploaded) {
      setProgress(0)
      await putArchive(current.transfer, file, setProgress, signal)
      current.uploaded = true
      setSession({ ...current })
      setProgress(1)
    }
    try {
      await mutate(path + "/" + encodeURIComponent(current.transfer.id), "POST")
    } catch (error) {
      if (error instanceof ApiError && error.status === 410) {
        setSession(undefined)
        setProgress(undefined)
      }
      throw error
    }
  }

  return <FormDialog title="Upload archive" description={`${target.artifact.name} v${target.version}`}
    submit={session?.uploaded ? "Confirm import" : session ? "Retry upload" : "Upload and import"}
    submitDisabled={!file} onSubmit={upload}
    cancelBusy={session && !session.uploaded ? { label: "Cancel upload", onCancel: cancel } : undefined}
    onClose={onClose} onCloseAutoFocus={onCloseAutoFocus}>
    <label className="grid gap-1 text-sm">
      Archive
      <Input type="file" accept=".tar.gz,.zip" disabled={!!session} onChange={(event) => setFile(event.currentTarget.files?.[0])} />
    </label>
    {progress !== undefined && <Progress value={progress * 100} aria-label="Archive upload progress" />}
  </FormDialog>
}

export function Artifacts({ refresh, me, group, scope }: PageProps) {
  const [params, setParams] = useSearchParams()
  const selected = params.get("selected")
  const detail = useGroupQuery<Artifact>(resource("artifacts", selected ?? ""), group, get, {
    enabled: Boolean(selected),
    refetchInterval: (query) => query.state.data?.versions.some((v) => versionAdvancing(v)) ? convergencePollMs : false,
  })
  function select(id?: string) {
    const next = new URLSearchParams(params)
    if (id) next.set("selected", id)
    else next.delete("selected")
    setParams(next)
  }
  const [search, setSearch] = useState("")
  const [tag, setTag] = useState("")
  const [kind, setKind] = useState<ArtifactVersion["type"]>("dataset")
  const [filter, setFilter] = useState<typeof filters[number]>("All")
  const [page, setPage] = useState({ group, offset: 0 })
  const offset = page.group === group ? page.offset : 0
  if (page.group !== group) setPage({ group, offset: 0 })
  function setOffset(offset: number) {
    setPage({ group, offset })
  }
  const [dialog, setDialog] = useState<ArtifactDialog>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const createButton = useRef<HTMLButtonElement>(null)
  const dialogTrigger = useRef<HTMLButtonElement>(null)
  const query = new URLSearchParams({ type: kind, limit: String(pageSize), offset: String(offset) })
  if (filter !== "All") query.set("visibility", filter.toLowerCase())
  if (search.trim()) query.set("q", search.trim())
  if (tag.trim()) query.set("tag", tag.trim())
  const items = useGroupQuery<{ artifacts: Artifact[]; total: number }>(`/api/v1/artifacts?${query}`, group, undefined, {
    refetchInterval: (query) => query.state.data?.artifacts.some((a) => a.versions.some((v) => versionAdvancing(v))) ? convergencePollMs : false,
  })

  async function save(path: string, method: "POST" | "DELETE" | "PATCH", message: string, data?: object) {
    setError("")
    await mutate(path, method, data)
    toast.success(message)
    refresh()
  }

  async function update(path: string, message: string, data?: object) {
    setBusy(true)
    try {
      await save(path, "POST", message, data)
    } catch (err) {
      setError(messageOf(err))
      // The refusal may mean the version moved on; show the phases it has now.
      void detail.refetch()
      refresh()
    } finally {
      setBusy(false)
    }
  }

  function openDialog(next: ArtifactDialog, trigger: HTMLButtonElement | null) {
    dialogTrigger.current = trigger
    setDialog(next)
  }

  const dialogControls = {
    onClose: () => setDialog(undefined),
    onCloseAutoFocus: (event: Event) => {
      event.preventDefault()
      const trigger = dialogTrigger.current
      if (trigger?.isConnected) trigger.focus()
      else createButton.current?.focus()
    },
  }

  const a = detail.data
  const groupOwned = a?.owner.startsWith("group/")
  const detailTrigger = useRef<HTMLElement | null>(null)
  const menuTrigger = useRef<HTMLButtonElement | null>(null)
  const filtered = Boolean(search.trim() || tag.trim() || filter !== "All")

  return <section className="grid gap-3" aria-label="Artifacts">
    <Tabs value={kind} onValueChange={(value) => { setKind(value === "model" ? "model" : "dataset"); setOffset(0) }}>
      <div className="flex items-center justify-between gap-2">
        <TabsList aria-label="Artifact type">
          <TabsTrigger value="dataset">Dataset</TabsTrigger>
          <TabsTrigger value="model">Model</TabsTrigger>
        </TabsList>
        <Button ref={createButton} size="sm" disabled={busy} onClick={(event) => openDialog({ action: "create", group }, event.currentTarget)}><Plus />Create {kind}</Button>
      </div>
      <div className="grid grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)] items-center gap-2 sm:flex">
        <Input aria-label="Search artifacts" placeholder="Search artifacts" className="h-8 min-w-0 sm:w-60"
          value={search} onChange={(event) => { setSearch(event.target.value); setOffset(0) }} />
        <Select value={filter} onValueChange={(value: typeof filter) => { setFilter(value); setOffset(0) }}>
          <SelectTrigger size="sm" aria-label="Artifact visibility"><SelectValue /></SelectTrigger>
          <SelectContent position="popper">{filters.map((value) => <SelectItem key={value} value={value}>{value}</SelectItem>)}</SelectContent>
        </Select>
        <Input aria-label="Filter by tag" placeholder="Filter by tag" className="h-8 min-w-0 sm:w-40"
          value={tag} onChange={(event) => { setTag(event.target.value); setOffset(0) }} />
      </div>
      {kinds.map((value) => <TabsContent key={value} value={value} className="min-w-0 space-y-3">
        {kind === value && <QueryState query={items}>
          <DataTable columns={artifactColumns} rowId={(item) => item.id}
            data={items.data?.artifacts.map((item): ArtifactRow => ({ ...item, open: (trigger) => {
              detailTrigger.current = trigger
              select(item.id)
            } }))}
            empty={filtered ? "No matching artifacts" : kind === "dataset" ? "No datasets" : "No models"}
            emptyAction={filtered && <Button size="sm" variant="outline" onClick={() => {
              setSearch(""); setTag(""); setFilter("All"); setOffset(0)
            }}>Clear filters</Button>}
            enableSorting={false} />
          <Pagination offset={offset} total={items.data?.total ?? 0} onChange={setOffset} />
        </QueryState>}
      </TabsContent>)}
    </Tabs>
    <Sheet modal={false} open={Boolean(selected)} onOpenChange={(open) => { if (!open) select() }}>
      <DetailSheet title={a?.name ?? "Artifact details"} description={a?.owner}
        onCloseAutoFocus={(event) => {
          event.preventDefault()
          if (detailTrigger.current?.isConnected) detailTrigger.current.focus()
          else createButton.current?.focus()
        }}>
      <QueryState query={detail}>
        {a && <div className="grid gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <Badge variant="outline">{visibility(a)}</Badge>
            {!!a.tags?.length && <Tags tags={a.tags} />}
          </div>
          {a.description && <p className="whitespace-pre-wrap wrap-anywhere text-sm">{a.description}</p>}
          {error && <ErrorAlert>{error}</ErrorAlert>}
          {(a.owned || a.creator || me.role === "admin") && <div className="flex flex-wrap gap-2">
            {/* Creating and filling versions stays with the creator, whose claim holds the
                data; managing the artifact is the creator's and the group administrator's, and
                the platform administrator's. */}
            {a.creator && <Button size="sm" variant="outline" disabled={busy}
              onClick={() => void update(resource("artifacts", a.id) + "/versions", "Version created")}>New version</Button>}
            {a.owned && <Button size="sm" variant="outline" disabled={busy}
              onClick={(event) => openDialog({ action: "edit", artifact: a }, event.currentTarget)}>Edit</Button>}
            {a.owned && a.versions.some((version) => version.status === "approved") &&
              <Button size="sm" variant="outline" className="text-destructive" disabled={busy}
                onClick={() => void update(resource("artifacts", a.id) + "/unpublish", "Artifact unpublished")}>Unpublish</Button>}
            {(a.owned || me.role === "admin") && <Button size="sm" variant="outline" className="text-destructive" disabled={busy || artifactDeleteBlocked(a)}
              onClick={(event) => openDialog({ action: "delete", artifact: a }, event.currentTarget)}>Delete</Button>}
          </div>}
          <DataTable columns={versionColumns} rowId={(v) => v.id} enableSorting={false} empty="No versions"
            data={a.versions.map((v) => {
              const ready = importReady(v)
              // The me/ branch of the server's binding would take any personal publish status;
              // the sheet offers private versions to their creator only.
              const workload = bindableVersion(v, a.owner) && (v.status === "approved" || a.creator)
              const upload = a.creator && v.status === "private" && (!v.import || v.import.can_retry_archive || v.import.status === "awaiting_upload")
              // The server reads the version under the caller's tenant and demands status
              // private, so recovery stays with the creator of a personal artifact.
              const recover = a.creator && v.status === "private" && v.import?.status === "recovery_paused"
              const importable = a.creator && v.status === "private" && !v.import
              const publish = a.owned && publishableVersion(v)
              const withdraw = a.owned && (v.status === "pending_approval" || v.status === "rejected")
              const deletable = a.owned && versionDeletable(v)
              const actions = <div className="flex justify-end gap-1">
                {ready && <FileBrowser key={JSON.stringify([v.id, group])}
                  endpoint={`${resource("artifact-versions", v.id)}/files`} group={group}
                  label="Browse" title={`${a.name} v${v.version} files`} />}
                {(workload || upload || recover || importable || publish || withdraw || deletable) && <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <Button size="icon-sm" variant="ghost" aria-label={`Version v${v.version} actions`} title="Version actions"
                      onFocus={(event) => { menuTrigger.current = event.currentTarget }}
                      onPointerDown={(event) => { menuTrigger.current = event.currentTarget }}><Ellipsis /></Button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end" onCloseAutoFocus={(event) => { if (dialog) event.preventDefault() }}>
                {workload && ["devpods", "jobs"].map((kind) => {
                  const source = `${v.status === "private" ? "me" : a.owner}/${a.name}@v${v.version}`
                  return <DropdownMenuItem key={kind} asChild>
                    <Link to={withGroup(`/workloads/${kind}?binding=${encodeURIComponent(source)}`, group)}>
                      {kind === "devpods" ? "Create DevPod" : "Create Job"}
                    </Link>
                  </DropdownMenuItem>
                })}
                {upload && <DropdownMenuItem disabled={busy}
                  onSelect={() => openDialog({ action: "upload", artifact: a, version: v.version, group }, menuTrigger.current)}>{v.import ? "Retry archive import" : "Upload archive"}</DropdownMenuItem>}
                {recover && <DropdownMenuItem disabled={busy}
                  onSelect={() => void update(resource("artifacts", a.id) + "/retry-recovery", "Recovery restarted", { version: v.version, group })}>Retry recovery</DropdownMenuItem>}
                {importable && <DropdownMenuItem disabled={busy}
                  onSelect={() => openDialog({ action: "import", artifact: a, version: v.version, group }, menuTrigger.current)}>Import</DropdownMenuItem>}
                {publish && <DropdownMenuItem disabled={busy || !ready}
                  onSelect={() => void update(resource("artifacts", a.id) + "/publish", "Publication requested", { version: v.version })}>{groupOwned ? "Publish to group" : "Publish"}</DropdownMenuItem>}
                {withdraw && <DropdownMenuItem disabled={busy}
                  onSelect={() => void update(resource("artifacts", a.id) + `/versions/${v.version}/withdraw`, "Publication withdrawn")}>Withdraw</DropdownMenuItem>}
                {deletable && <DropdownMenuItem variant="destructive" disabled={busy}
                  onSelect={() => openDialog({ action: "delete-version", artifact: a, version: v }, menuTrigger.current)}>Delete version</DropdownMenuItem>}
                  </DropdownMenuContent>
                </DropdownMenu>}
              </div>
              return { ...v, actions }
            })} />
        </div>}
      </QueryState>
      </DetailSheet>
    </Sheet>
    {dialog?.action === "create" && <FormDialog title={`Create ${kind}`} submit={`Create ${kind}`} {...dialogControls}
      onSubmit={(form) => save("/api/v1/artifacts", "POST", kind === "dataset" ? "Dataset created" : "Model created", {
        name: form.get("name"), type: kind, group_id: form.get("scope") === "group" ? dialog.group : undefined,
      })}>
      <TextField label="Artifact name" name="name" required />
      {dialog.group && <div className="grid gap-1 text-sm">
        <label htmlFor="artifact-owner">Owner</label>
        <Select name="scope" defaultValue={filter === "Group" ? "group" : "private"}>
          <SelectTrigger id="artifact-owner" className="w-full"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="private">Private</SelectItem>
            <SelectItem value="group">Group ({scope.name(dialog.group)})</SelectItem>
          </SelectContent>
        </Select>
      </div>}
    </FormDialog>}
    {dialog?.action === "import" && <FormDialog title="Import artifact" description={`${dialog.artifact.name} v${dialog.version}`}
      submit="Start import" {...dialogControls}
      onSubmit={(form) => save(resource("artifacts", dialog.artifact.id) + "/import", "POST", "Import started", { version: dialog.version, source: form.get("source"), group: dialog.group })}>
      <TextField label="Import source" name="source" placeholder="workspace:path" required />
    </FormDialog>}
    {dialog?.action === "upload" && <ArchiveUploadDialog target={dialog} {...dialogControls} refresh={async () => {
      await detail.refetch()
      refresh()
    }} />}
    {dialog?.action === "delete" && <ConfirmDialog title={`Delete ${dialog.artifact.name}?`} description="All versions will be deleted."
      submit="Delete" {...dialogControls} onConfirm={async () => {
        try {
          await save(resource("artifacts", dialog.artifact.id), "DELETE", "Artifact deleted")
        } catch (err) {
          // A concurrent transfer refused the delete: show the phases the artifact has now and
          // keep the dialog's error on display. Retrying stays a fresh click.
          void detail.refetch()
          refresh()
          throw err
        }
        select()
        dialogTrigger.current = null
      }} />}
    {dialog?.action === "edit" && <FormDialog title={`Edit ${dialog.artifact.name}`} submit="Save" {...dialogControls}
      onSubmit={async (form) => {
        await save(resource("artifacts", dialog.artifact.id), "PATCH", "Artifact updated", {
          description: formText(form, "description"),
          tags: formText(form, "tags").split(",").map((tag) => tag.trim()).filter(Boolean),
        })
        void detail.refetch()
      }}>
      <TextField label="Description" name="description" maxLength={500} defaultValue={dialog.artifact.description} />
      <TextField label="Tags (comma-separated)" name="tags" defaultValue={dialog.artifact.tags?.join(", ")} />
    </FormDialog>}
    {dialog?.action === "delete-version" && <ConfirmDialog title={`Delete v${dialog.version.version} of ${dialog.artifact.name}?`}
      description="The version's number is never reused. Its files stay where they are."
      submit="Delete version" {...dialogControls} onConfirm={async () => {
        try {
          await save(resource("artifacts", dialog.artifact.id) + `/versions/${dialog.version.version}`, "DELETE", "Version deleted")
        } catch (err) {
          void detail.refetch()
          refresh()
          throw err
        }
        void detail.refetch()
      }} />}
  </section>
}
