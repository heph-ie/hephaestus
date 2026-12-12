import { useRef, useState } from "react"
import { Plus } from "lucide-react"
import { Combobox, FormDialog, TextField, formText } from "@/components/dashboard"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Textarea } from "@/components/ui/textarea"
import { get, mutate, useGroupQuery, useQuery, withGroup } from "@/lib/api"
import { importReady } from "@/lib/artifacts"
import { formatCPU, formatCredits, formatMemory, number } from "@/lib/format"
import { readSecrets } from "./secrets"
import type { CloneConfig, DatasetInfo, FlavorInfo, ImageInfo, JobInfo, WorkflowInfo } from "@/lib/types"

export function FlavorField({ flavors, initial }: { flavors: FlavorInfo[]; initial?: string }) {
  return <Combobox name="flavor" label="Flavor" defaultValue={initial} options={flavors.map((flavor) => {
    const rate = flavor.estimated_hourly_rate_micros ?? flavor.hourly_rate_micros
    const vram = flavor.gpu_mem_mib ?? (flavor.gpu ?? 0) * (flavor.card_memory_mib ?? 0)
    return {
      value: flavor.name,
      description: [formatCPU(flavor.cpu), formatMemory(flavor.memory), flavor.gpu ? `${number(flavor.gpu)} GPU` : "",
        vram ? `${formatMemory(vram * 1024 ** 2)} VRAM` : "",
        rate == null ? "Rate unavailable" : `${formatCredits(rate, flavor.rate_currency || "credits")}/hr`].filter(Boolean).join(" / "),
    }
  })} />
}

type Binding = NonNullable<CloneConfig["bindings"]>[number]
type Artifact = { owner: string; name: string; versions: { version: number; status: string; import?: { status: string } }[] }

const artifactsPath = "/api/v1/artifacts?limit=100"
async function bindingArtifacts(group?: string, signal?: AbortSignal) {
    const items: Artifact[] = []
    let total: number
    do {
      const page = await get<{ artifacts: Artifact[]; total: number }>(
        withGroup(items.length ? `${artifactsPath}&offset=${items.length}` : artifactsPath, group), signal,
      )
      if (!page.artifacts?.length) break
      items.push(...page.artifacts)
      total = page.total
    } while (items.length < total)
    return items
}

function artifactOptions(items: Artifact[]) {
  // A group-scoped listing shows the caller only their own private versions, so the creator
  // check the artifact sheet makes is implied here; the server's me/ branch would take any
  // publish status, and the form offers private and approved only.
  return items.flatMap((item) => item.versions.filter((version) =>
    importReady(version) && (version.status === "approved" ||
      (version.status === "private" && !item.owner.startsWith("group/"))))
    .map((version) => ({ value: `${version.status === "private" ? "me" : item.owner}/${item.name}@v${version.version}` })))
}

export async function validateCatalogBinding(bindings: Binding[], source?: string, group?: string) {
  if (!source || !bindings.some((binding) => binding.source === source)) return
  if (!group || !artifactOptions(await bindingArtifacts(group)).some((option) => option.value === source)) {
    throw new Error("This artifact version is unavailable in the selected group.")
  }
}

export function BindingFields({ group, initial, datasetNames }: { group?: string; initial?: Binding[]; datasetNames?: string[] }) {
  const datasets = useGroupQuery<DatasetInfo[]>("/api/v1/datasets", group)
  const artifacts = useGroupQuery(artifactsPath, group, (_path, signal) => bindingArtifacts(group, signal))
  const options = [
    ...(datasets.data ?? []).map((item) => ({ value: `public/${item.name}@v1`, description: item.mount_path })),
    ...artifactOptions(artifacts.data ?? []),
  ].filter((option, index, list) => list.findIndex(({ value }) => value === option.value) === index)
  const defaults = [...(initial ?? []), ...(datasetNames ?? []).map((name) => ({
    source: `public/${name}@v1`, mount_path: datasets.data?.find((item) => item.name === name)?.mount_path,
  }))]
  const [rows, setRows] = useState(defaults.length)
  return <>
    {Array.from({ length: rows }, (_, index) => <div key={index} className="grid gap-2">
      <Combobox label="Artifact or dataset" name="binding_source" options={options} defaultValue={defaults[index]?.source} />
      <TextField key={defaults[index]?.mount_path} label="Mount path" name="binding_path" defaultValue={defaults[index]?.mount_path} required />
    </div>)}
    <Button type="button" variant="outline" onClick={() => setRows(rows + 1)}>Add data binding</Button>
    {rows > 0 && <Button type="button" variant="ghost" onClick={() => setRows(rows - 1)}>Remove last binding</Button>}
  </>
}

export function readBindings(form: FormData): Binding[] {
  const paths = form.getAll("binding_path")
  return form.getAll("binding_source").map((source, index) => {
    const mount_path = String(paths[index] ?? "").trim()
    if (!source || !mount_path.startsWith("/")) throw new Error("Select an artifact or dataset and enter an absolute mount path.")
    return { type: "artifact", source: String(source), mount_path, mode: "ro" }
  })
}

export function initialBinding(source?: string): Binding[] | undefined {
  return source ? [{ type: "artifact", source, mount_path: "", mode: "ro" }] : undefined
}

type MountSpec = { type: string; name: string; mount_path: string; read_only?: boolean }

// StorageFields adds the environment and storage every workload accepts: env vars, secret-backed
// env, and volume mounts. Rows follow the binding fields' shape; the secrets come from the
// tenant's secret list.
export function StorageFields() {
  const volumes = useQuery<{ name: string; phase: string }[]>("/api/v1/volumes")
  const secrets = useQuery("/api/v1/secrets", readSecrets)
  const bound = (volumes.data ?? []).filter((volume) => volume.phase === "Bound")
  const [envRows, setEnvRows] = useState(0)
  const [mountRows, setMountRows] = useState(0)
  const [secretNames, setSecretNames] = useState<string[]>([])
  return <>
    {Array.from({ length: envRows }, (_, index) => <div key={index} className="grid gap-2 sm:grid-cols-2">
      <TextField label={index === 0 ? "Env name" : undefined} name="env_name" placeholder="KEY" />
      <TextField label={index === 0 ? "Env value" : undefined} name="env_value" />
    </div>)}
    <Button type="button" variant="outline" onClick={() => setEnvRows(envRows + 1)}>Add env var</Button>
    {!!secrets.data?.length && <fieldset className="grid gap-1">
      <span className="text-sm">Environment from secrets</span>
      {secrets.data.map(({ name, keys }) => <label key={name} className="flex items-center gap-2 text-sm">
        <Checkbox name="env_secret" value={name} checked={secretNames.includes(name)} onCheckedChange={(checked) =>
          setSecretNames((current) => checked === true ? [...current, name] : current.filter((item) => item !== name))} />
        {name} <span className="text-muted-foreground">{keys.join(", ")}</span>
      </label>)}
    </fieldset>}
    {Array.from({ length: mountRows }, (_, index) => <div key={index} className="grid gap-2">
      <Combobox label="Volume" name="mount_volume"
        options={bound.map(({ name }) => ({ value: name }))} />
      <TextField label={index === 0 ? "Mount path" : undefined} name="mount_path" required />
      {/* The checkbox carries its row so the reader can pair it with the right mount. */}
      <label className="flex items-center gap-2 text-sm">
        <Checkbox name="mount_read_only" value={String(index)} />Read-only
      </label>
    </div>)}
    <Button type="button" variant="outline" onClick={() => setMountRows(mountRows + 1)}>Add volume mount</Button>
    {mountRows > 0 && <Button type="button" variant="ghost" onClick={() => setMountRows(mountRows - 1)}>Remove last mount</Button>}
  </>
}

export function readStorageForm(form: FormData): { env?: Record<string, string>; env_secrets?: string[]; mounts?: MountSpec[] } {
  const env: Record<string, string> = {}
  const names = form.getAll("env_name")
  const values = form.getAll("env_value")
  names.forEach((name, index) => {
    const key = String(name).trim()
    if (!key) return
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(key)) throw new Error(`Env name "${key}" must start with a letter or underscore and use letters, digits or underscores.`)
    env[key] = String(values[index] ?? "")
  })
  const mounts: MountSpec[] = []
  const volumeNames = form.getAll("mount_volume")
  const paths = form.getAll("mount_path")
  // Only the checked read-only boxes reach the form, and each carries its row index.
  const readonlyRows = new Set(form.getAll("mount_read_only").map(String))
  volumeNames.forEach((volume, index) => {
    const name = String(volume).trim()
    const mountPath = String(paths[index] ?? "").trim()
    if (!name && !mountPath) return
    if (!name || !mountPath.startsWith("/")) throw new Error("Select a volume and enter an absolute mount path.")
    // The server's mount types are vol, dataset, s3 and ext-s3; a volume mount is vol.
    mounts.push({ type: "vol", name, mount_path: mountPath, read_only: readonlyRows.has(String(index)) })
  })
  const envSecrets = form.getAll("env_secret").map(String)
  return {
    ...(Object.keys(env).length > 0 && { env }),
    ...(envSecrets.length > 0 && { env_secrets: envSecrets }),
    ...(mounts.length > 0 && { mounts }),
  }
}

// Rendered inside the dialog so every open starts from the initial values
// instead of reusing whatever the previous dialog left in the fields.
function JobFormFields({ initial }: { initial?: CloneConfig & { flavor?: string } }) {
  const [raw, setRaw] = useState(String(Math.max(1, initial?.replicas ?? 1)))
  const [workspace, setWorkspace] = useState(true)
  const parsed = Number(raw)
  const count = Math.max(1, Number.isFinite(parsed) ? Math.trunc(parsed) : 1)
  return <>
    <TextField label="Name" name="name" placeholder="Auto-generated"
      maxLength={47 - String(count - 1).length} pattern="[a-z]([-a-z0-9]*[a-z0-9])?" />
    <TextField label="Replicas" name="replicas" type="number" min={1} value={raw}
      onChange={(event) => setRaw(event.target.value)} />
    <label className="flex items-center gap-2 text-sm">
      <Checkbox name="mount_workspace" checked={workspace} onCheckedChange={(checked) => setWorkspace(checked === true)} />
      Mount workspace
    </label>
    <TextField label="Timeout (seconds)" name="active_deadline_seconds" type="number" min={1}
      defaultValue={initial?.active_deadline_seconds} />
    <TextField label="Retries" name="backoff_limit" type="number" min={0} max={5} defaultValue={initial?.backoff_limit} />
  </>
}

export function CreateJob({ group, onCreated, initial, binding, onBindingClose, renderTrigger }: {
  group?: string; onCreated: (job: JobInfo) => void
  initial?: CloneConfig & { flavor?: string }
  binding?: string; onBindingClose?: () => void
  renderTrigger?: (trigger: React.ReactNode) => React.ReactNode
}) {
  const [manualOpen, setOpen] = useState(false)
  const created = useRef(false)
  const opener = useRef<HTMLButtonElement>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const open = manualOpen || Boolean(binding)
  const images = useQuery<ImageInfo[]>("/api/v1/images", get, { enabled: open })
  const flavors = useQuery<FlavorInfo[]>("/api/v1/flavors", get, { enabled: open })
  const initialCommand = initial?.command?.join("\n")
  const trigger = <Button ref={triggerRef} size="sm" variant={initial ? "outline" : "default"} onClick={(event) => {
    opener.current = event.currentTarget
    created.current = false
    setOpen(true)
  }}>{initial ? "Clone" : <><Plus />Create Job</>}</Button>
  return <>
    {renderTrigger ? renderTrigger(trigger) : trigger}
    {open && <FormDialog key={binding ? `${group}:${binding}` : undefined} title="Create Job" submit="Create Job" onClose={() => {
      setOpen(false)
      if (binding && !created.current) onBindingClose?.()
    }} onCloseAutoFocus={(event) => {
      event.preventDefault()
      if (!created.current) (opener.current?.isConnected ? opener.current : triggerRef.current)?.focus()
    }} onSubmit={async (form) => {
      const image = formText(form, "image")
      const flavor = formText(form, "flavor")
      if (!image || !flavor) throw new Error("Select an image and flavor.")
      const commandText = String(form.get("command") ?? "")
      const command = commandText === initialCommand?.replace(/\r\n?/g, "\n")
        ? initial?.command
        : commandText.split("\n").map((argument) => argument.trim()).filter(Boolean)
      const bindings = readBindings(form)
      await validateCatalogBinding(bindings, binding, group)
      const storage = readStorageForm(form)
      const count = Math.max(1, Math.trunc(Number(form.get("replicas")) || 1))
      const timeout = Math.trunc(Number(form.get("active_deadline_seconds")))
      const retries = form.get("backoff_limit")
      const result = await mutate("/api/v1/jobs", "POST", {
        group, name: formText(form, "name"), image, flavor, command,
        replicas: count === 1 ? undefined : count,
        active_deadline_seconds: timeout > 0 ? timeout : undefined,
        backoff_limit: retries == null || retries === "" ? undefined : Math.max(0, Math.trunc(Number(retries))),
        mount_workspace: form.has("mount_workspace") ? undefined : false, bindings, ...storage,
      })
      const job: JobInfo = await result.json()
      created.current = true
      onCreated(job)
    }}>
      <JobFormFields initial={initial} />
      <Combobox name="image" label="Image" defaultValue={initial?.image} options={(images.data ?? []).map(({ name, image }) => ({ value: name, description: image }))} />
      <FlavorField flavors={(flavors.data ?? []).filter((item) => item.supported_kinds?.includes("job"))} initial={initial?.flavor} />
      <label className="grid gap-2 text-sm">Command arguments (one per line)
        <Textarea name="command" required defaultValue={initialCommand} />
      </label>
      <BindingFields group={group} initial={initial?.bindings ?? initialBinding(binding)} datasetNames={initial?.datasets} />
      <StorageFields />
    </FormDialog>}
  </>
}

// SubmitWorkflow posts a manifest the server renders into an Argo Workflow. The YAML paste is
// the manifest route; the CLI and the MCP tool carry the steps and DAG builders.
export function SubmitWorkflow({ group, onCreated }: {
  group?: string; onCreated: (workflow: WorkflowInfo) => void
}) {
  const [open, setOpen] = useState(false)
  return <>
    <Button size="sm" onClick={() => setOpen(true)}><Plus />Submit Workflow</Button>
    {open && <FormDialog title="Submit workflow" submit="Submit workflow" onClose={() => setOpen(false)} onSubmit={async (form) => {
      const manifest = String(form.get("manifest") ?? "").trim()
      if (!manifest) throw new Error("Paste a workflow manifest.")
      const name = formText(form, "name")
      const result = await mutate("/api/v1/workflows", "POST", {
        ...(group && { group }), ...(name && { name }),
        manifest_yaml: manifest,
      })
      onCreated(await result.json())
    }}>
      <TextField label="Name" name="name" placeholder="Auto-generated" maxLength={63} pattern="[a-z]([-a-z0-9]*[a-z0-9])?" />
      <label className="grid gap-2 text-sm">Manifest YAML
        <Textarea name="manifest" required rows={12} className="font-mono text-xs" spellCheck={false} />
      </label>
    </FormDialog>}
  </>
}
