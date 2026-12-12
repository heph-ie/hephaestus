package mcp

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/heph-ie/hephaestus/internal/buildinfo"
	"github.com/heph-ie/hephaestus/internal/storage"
	"github.com/heph-ie/hephaestus/pkg/api"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type empty struct{}
type jobInput struct {
	Name string `json:"name"`
}
type jobInstanceInput struct {
	Name string `json:"name"`
	UID  string `json:"uid,omitempty" jsonschema:"Expected live job UID"`
}
type jobWaitInput struct {
	UID            string `json:"uid,omitempty" jsonschema:"Expected live job UID"`
	Name           string `json:"name"`
	TimeoutSeconds int    `json:"timeout_seconds" jsonschema:"Maximum wait in seconds (1 to 300; a timeout returns the latest status)"`
}

// WaitJobDescription is the wait contract the tool publishes; the discovery test pins it.
const WaitJobDescription = "Wait until a job reaches Succeeded or Failed, or return its latest status at the timeout; a timeout is a result to continue from with the same name and uid, never a reason to submit the job again. After a failure the job's pods carry their reasons and get_job_logs reads what they printed"

type eventsInput struct {
	After int64 `json:"after,omitempty" jsonschema:"Return events with IDs greater than this cursor"`
	Limit int   `json:"limit,omitempty"`
}
type logsInput struct {
	Group     string `json:"group,omitempty" jsonschema:"Group to read logs from"`
	UID       string `json:"uid,omitempty" jsonschema:"Expected live job UID"`
	Name      string `json:"name"`
	Pod       string `json:"pod,omitempty"`
	TailLines *int   `json:"tail_lines,omitempty" jsonschema:"Recent lines to return; defaults to 200"`
}
type billingLedgerInput struct {
	Group  string `json:"group,omitempty" jsonschema:"Group to read. Defaults to your default group"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Entries to return, 1 to 500. Defaults to 50"`
	Offset int    `json:"offset,omitempty" jsonschema:"Entries to skip, 0 or more"`
}
type trainingMetricsInput struct {
	UID   string `json:"uid" jsonschema:"UID of the job whose training metrics to read"`
	Group string `json:"group,omitempty" jsonschema:"Group to read from. Defaults to your default group"`
	Limit int    `json:"limit,omitempty" jsonschema:"Points to return, 1 to 500. Defaults to 500"`
	After string `json:"after,omitempty" jsonschema:"Cursor from a previous page's next field"`
}

// ledgerWindow validates the ledger page: an omitted limit is 50, anything outside 1 to 500
// and a negative offset are refused.
func ledgerWindow(limit, offset int) (int, int, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 500 {
		return 0, 0, api.Error{Code: "INVALID_ARGUMENT", Message: "limit must be between 1 and 500"}
	}
	if offset < 0 {
		return 0, 0, api.Error{Code: "INVALID_ARGUMENT", Message: "offset must not be negative"}
	}
	return limit, offset, nil
}

type groupInput struct {
	Group string `json:"group,omitempty" jsonschema:"Group to read. Defaults to your default group"`
}
type defaultGroupInput struct {
	Group string `json:"group" jsonschema:"Group to use. Run list_groups to see your groups"`
}

// serverInstructions is returned to clients at initialize. It orients a fresh agent on
// the workflow the tools assume instead of restating per-tool descriptions.
const serverInstructions = `Start with whoami and list_groups: most tools act under a group and take a "group" argument that defaults to your default group (set_default_group changes it).
Use DevPods (create_devpod, exec_in_devpod) for interactive debugging and one-off checks; use submit_job for batch runs and submit_workflow for multi-step pipelines.
Prefer wait_for_job, wait_for_workflow, and wait_for_devpod over polling list/get; they return the latest state at the timeout instead of failing.
Git credentials: never ask a user for a plaintext token or put one in tool arguments — call list_git_credentials first; a host bound there clones private repositories without any token passing through you, and unbound hosts need the user to bind once (secret add + git-credential add on the CLI or the web console). Workload main containers carry no Git credentials: git pull/push against private repositories does not work inside a pod.
Storage URIs: workspace:/path is your workspace, vol:<name>:/path a mounted volume, s3://prefix the tenant bucket, ext-s3://source/prefix an external source; mounts take vol:<name>:/path[:ro] or dataset:<name>:/path (read-only).`

func NewServer(c Service, registerSubmissions func(*sdk.Server)) *sdk.Server {
	server := sdk.NewServer(&sdk.Implementation{Name: "hephaestus", Version: buildinfo.Version}, &sdk.ServerOptions{Instructions: serverInstructions})
	AddTool(server, "list_groups", "List the groups you belong to, each with your role and whether it is your default group", func(ctx context.Context, _ empty) (items[api.GroupMembership], error) {
		groups, err := c.Groups(ctx)
		return listOf(groups), err
	})
	AddTool(server, "set_default_group", "Select one of your groups as the default group for workloads submitted without a group", func(ctx context.Context, in defaultGroupInput) (map[string]string, error) {
		if err := c.SetDefaultGroup(ctx, in.Group); err != nil {
			return nil, err
		}
		return map[string]string{"group": in.Group, "status": "default"}, nil
	})
	AddTool(server, "get_group", "Read a group you administer with its member roster", func(ctx context.Context, in defaultGroupInput) (api.Group, error) {
		return c.GetGroup(ctx, in.Group)
	})
	AddTool(server, "lookup_group_members", "Find active tenants by username in order to add one to a group you administer", func(ctx context.Context, in struct {
		Group string `json:"group" jsonschema:"Group the member will join"`
		Query string `json:"q" jsonschema:"Username text to search for"`
	}) (items[api.GroupMemberCandidate], error) {
		found, err := c.LookupGroupMembers(ctx, in.Group, in.Query)
		return listOf(found), err
	})
	AddTool(server, "set_group_member", "Add a member to a group you administer or change their role", func(ctx context.Context, in struct {
		Group  string `json:"group" jsonschema:"Group to change"`
		Tenant string `json:"tenant" jsonschema:"Tenant ID from lookup_group_members"`
		Role   string `json:"role" jsonschema:"admin or member"`
	}) (map[string]string, error) {
		if err := c.SetGroupMember(ctx, in.Group, in.Tenant, in.Role); err != nil {
			return nil, err
		}
		return map[string]string{"group": in.Group, "tenant": in.Tenant, "role": in.Role}, nil
	})
	AddTool(server, "remove_group_member", "Remove a member from a group you administer", func(ctx context.Context, in struct {
		Group  string `json:"group" jsonschema:"Group to change"`
		Tenant string `json:"tenant" jsonschema:"Tenant ID of the member to remove"`
	}) (map[string]string, error) {
		if err := c.RemoveGroupMember(ctx, in.Group, in.Tenant); err != nil {
			return nil, err
		}
		return map[string]string{"group": in.Group, "tenant": in.Tenant, "status": "removed"}, nil
	})
	AddTool(server, "get_quota", "Read a group's Kueue quota and usage", func(ctx context.Context, in groupInput) (api.QuotaResponse, error) { return c.Quota(ctx, in.Group) })
	AddTool(server, "get_billing_summary", "Read a group's billing balance and usage costs", func(ctx context.Context, in groupInput) (api.BillingSummary, error) {
		return c.BillingSummary(ctx, in.Group)
	})
	AddTool(server, "get_billing_ledger", "Read a group's balance movements, newest first", func(ctx context.Context, in billingLedgerInput) (api.BillingLedger, error) {
		// Both servers share the closure so an omitted limit cannot reach the services as 0.
		limit, offset, err := ledgerWindow(in.Limit, in.Offset)
		if err != nil {
			return api.BillingLedger{}, err
		}
		return c.BillingLedger(ctx, in.Group, limit, offset)
	})
	AddTool(server, "get_billing_usage", "Read a group's usage buckets with their costs for the month to date", func(ctx context.Context, in groupInput) (api.BillingUsage, error) {
		return c.MonthBillingUsage(ctx, in.Group)
	})
	AddTool(server, "list_events", "List tenant platform events in cursor order", func(ctx context.Context, in eventsInput) (items[api.PlatformEvent], error) {
		events, err := c.Events(ctx, in.After, in.Limit)
		return listOf(events), err
	})
	AddTool(server, "list_flavors", "List compute flavors and supported workload kinds", func(ctx context.Context, _ empty) (items[api.FlavorInfo], error) {
		flavors, err := c.Flavors(ctx)
		return listOf(flavors), err
	})
	AddTool(server, "list_images", "List allowed container images", func(ctx context.Context, _ empty) (items[api.ImageInfo], error) {
		images, err := c.Images(ctx)
		return listOf(images), err
	})
	AddTool(server, "list_datasets", "List datasets available to the current user", func(ctx context.Context, in groupInput) (items[api.DatasetInfo], error) {
		datasets, err := c.Datasets(ctx, in.Group)
		return listOf(datasets), err
	})
	// The local-git servers (stdio) override the submissions and DevPod creation with variants
	// that read the checkout and its credential helper; the remote server takes the request as is.
	if registerSubmissions == nil {
		AddTool(server, "submit_job", "Submit a Job with explicit Git repository, commit, and optional patch", c.Submit)
		AddTool(server, "submit_workflow", WorkflowDescription, c.SubmitWorkflow)
		AddTool(server, "create_devpod", "Create an interactive development pod. on_idle delete removes the DevPod once it stays idle for idle_timeout_minutes; max_runtime_minutes stops it after that running time, 0 uses the platform default and a negative value turns the limit off", c.CreateDevPod)
	} else {
		registerSubmissions(server)
	}
	AddTool(server, "list_jobs", "List jobs with optional history", func(ctx context.Context, in api.JobListOptions) (items[api.JobInfo], error) {
		jobs, err := c.Jobs(ctx, in)
		return listOf(jobs), err
	})
	AddTool(server, "get_job", "Read job, pod, and Kueue admission status", func(ctx context.Context, in jobInstanceInput) (api.JobInfo, error) {
		return c.GetJob(api.WithExpectedJobUID(ctx, in.UID), in.Name)
	})
	AddTool(server, "wait_for_job", WaitJobDescription, func(ctx context.Context, in jobWaitInput) (api.JobInfo, error) {
		if _, err := api.MCPWaitTimeout(in.TimeoutSeconds); err != nil {
			return api.JobInfo{}, err
		}
		job, err := c.WaitJob(api.WithExpectedJobUID(ctx, in.UID), in.Name, in.TimeoutSeconds)
		// The client's deadline is a result, not a failure, when it holds an observation and
		// the caller itself did not go away.
		if errors.Is(err, context.DeadlineExceeded) && job.Name != "" && ctx.Err() == nil {
			err = nil
		}
		return job, err
	})
	AddTool(server, "get_job_metrics", "Read the live resource usage of a job's pods: CPU, memory and GPU sampled from its current containers", func(ctx context.Context, in jobInput) (api.WorkloadMetrics, error) { return c.JobMetrics(ctx, in.Name) })
	AddTool(server, "get_job_training_metrics", "Read the training metric curves a job recorded: TFEvent scalars collected from its run directory, returned as points keyed by tag and step. Read by the job's uid; pass a page's next cursor as after for the following one", func(ctx context.Context, in trainingMetricsInput) (storage.MetricsPage, error) {
		return c.JobHistoryMetrics(ctx, in.UID, in.Group, in.Limit, in.After)
	})
	AddTool(server, "whoami", "Read the current user and tenant", func(ctx context.Context, _ empty) (api.UserInfo, error) { return c.WhoAmI(ctx) })
	AddTool(server, "get_job_logs", "Read recent logs for a job or a specific pod", func(ctx context.Context, in logsInput) (logsOutput, error) {
		tail := api.DefaultTailLines
		if in.TailLines != nil {
			tail = *in.TailLines
		}
		var out strings.Builder
		ctx = api.WithJobLogGroup(api.WithExpectedJobUID(ctx, in.UID), in.Group)
		excerpt := &logExcerpt{w: &out, remaining: 1 << 20}
		if err := c.Logs(ctx, in.Name, in.Pod, tail, false, excerpt); err != nil {
			return logsOutput{}, err
		}
		return logsOutput{Logs: out.String(), Truncated: excerpt.remaining == 0}, nil
	})
	AddTool(server, "cancel_job", "Cancel and delete a job", func(ctx context.Context, in jobInstanceInput) (map[string]string, error) {
		if err := c.Cancel(api.WithExpectedJobUID(ctx, in.UID), in.Name); err != nil {
			return nil, err
		}
		return map[string]string{"name": in.Name, "status": "cancelled"}, nil
	})
	addComputeTools(server, c)
	addVolumeTools(server, c)
	addArtifactTools(server, c)
	addDataTools(server, c)
	return server
}

// items wraps a list tool's output: the SDK requires an object output schema, and a nil slice
// would fail it, so lists go through this wrapper with a non-nil slice.
type items[T any] struct {
	Items []T `json:"items"`
}

func listOf[T any](values []T) items[T] {
	if values == nil {
		values = []T{}
	}
	return items[T]{Items: values}
}

// logsOutput is the typed output of the three log tools.
type logsOutput struct {
	Logs      string `json:"logs"`
	Truncated bool   `json:"truncated"`
}

// AddTool registers a tool from the table's row and lets the SDK derive the input and output
// schemas from the types, returning the output as StructuredContent with a text copy.
func AddTool[In, Out any](s *sdk.Server, name, description string, run func(context.Context, In) (Out, error)) {
	sdk.AddTool(s, &sdk.Tool{Name: name, Description: description, Annotations: toolAnnotations(name)}, func(ctx context.Context, _ *sdk.CallToolRequest, input In) (*sdk.CallToolResult, Out, error) {
		out, err := run(ctx, input)
		return nil, out, err
	})
}

type logExcerpt struct {
	w         io.Writer
	remaining int
}

func (l *logExcerpt) Write(p []byte) (int, error) {
	if l.remaining == 0 {
		return len(p), nil
	}
	n := min(len(p), l.remaining)
	if _, err := l.w.Write(p[:n]); err != nil {
		return 0, err
	}
	l.remaining -= n
	if l.remaining == 0 {
		_, _ = io.WriteString(l.w, "\n[Log output truncated at 1 MiB]\n")
	}
	return len(p), nil
}
