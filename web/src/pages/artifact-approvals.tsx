import { useRef, useState } from "react"
import { Check, Ellipsis } from "lucide-react"
import { ConfirmDialog, ErrorAlert, QueryState, pageSize } from "@/components/dashboard"
import { DataTable } from "@/components/data-table"
import { FileBrowser } from "@/components/file-browser"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Switch } from "@/components/ui/switch"
import { messageOf, mutate, resource, useQuery } from "@/lib/api"
import type { ArtifactVersion } from "@/lib/artifacts"

type Settings = { require_public_approval: boolean }

const approvalColumns: React.ComponentProps<typeof DataTable<ArtifactVersion>>["columns"] = [
  { id: "artifact", header: "Artifact", accessorFn: (row) => `${row.owner}/${row.name}`, cell: ({ row }) => <>
    <div className="font-medium">{row.original.name}</div>
    <div className="font-mono text-xs text-muted-foreground">{row.original.owner}</div>
  </> },
  { accessorKey: "type", header: "Type", cell: ({ row }) => <span className="capitalize">{row.original.type}</span> },
  { accessorKey: "version", header: "Version", cell: ({ row }) => <span className="font-mono tabular-nums">v{row.original.version}</span> },
]

export function ArtifactApprovals({ refresh }: { refresh: () => void }) {
  const pending = useQuery<ArtifactVersion[]>("/api/v1/admin/artifacts/pending")
  const settings = useQuery<Settings>("/api/v1/admin/storage/settings")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const [reject, setReject] = useState<ArtifactVersion>()
  const rejectTrigger = useRef<HTMLButtonElement>(null)

  async function update(path: string, method: "POST" | "PATCH", data?: object) {
    setBusy(true)
    setError("")
    try {
      await mutate(path, method, data)
      refresh()
    } catch (err) {
      setError(messageOf(err))
    } finally {
      setBusy(false)
    }
  }

  return <section className="grid gap-4" aria-label="Public artifact approval">
    {error && <ErrorAlert>{error}</ErrorAlert>}
    <QueryState query={settings}>
      {settings.data && <label className="flex items-center gap-2 border-b pb-4 text-sm font-medium">
        <Switch checked={settings.data.require_public_approval} disabled={busy || settings.loading}
          onCheckedChange={(checked) => void update("/api/v1/admin/storage/settings", "PATCH", { require_public_approval: checked })} />
        Require approval for public publishing
      </label>}
    </QueryState>
    <h2 className="text-heading font-semibold">Pending approval</h2>
    <QueryState query={pending}>
      <DataTable columns={approvalColumns} data={pending.data} rowId={(v) => v.id}
        pageSize={pageSize} empty="No pending requests" actions={{ render: (v) =>
          <div className="flex justify-end gap-1">
            <FileBrowser endpoint={`${resource("artifact-versions", v.id)}/files`} label="Browse" title={`${v.name} v${v.version} files`} />
            <Button size="icon-sm" variant="outline" title="Approve" aria-label={`Approve ${v.name} v${v.version}`} disabled={busy || pending.loading}
              onClick={() => void update(resource("admin/artifacts", v.id) + "/approve", "POST")}><Check /></Button>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button size="icon-sm" variant="ghost" title="Approval actions" aria-label={`Actions for ${v.name} v${v.version}`}
                  disabled={busy || pending.loading} onFocus={(event) => { rejectTrigger.current = event.currentTarget }}><Ellipsis /></Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem variant="destructive" onSelect={() => setReject(v)}>Reject</DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>,
        }} />
    </QueryState>
    {reject && <ConfirmDialog title={`Reject ${reject.name} v${reject.version}?`} submit="Reject"
      onClose={() => setReject(undefined)}
      onCloseAutoFocus={(event) => {
        if (rejectTrigger.current?.isConnected) {
          event.preventDefault()
          rejectTrigger.current.focus()
        }
      }}
      onConfirm={async () => {
        await mutate(resource("admin/artifacts", reject.id) + "/reject", "POST")
        refresh()
      }} />}
  </section>
}
