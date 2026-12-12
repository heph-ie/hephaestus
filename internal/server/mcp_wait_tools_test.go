package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/internal/auth"
	"github.com/heph-ie/hephaestus/internal/client"
	"github.com/heph-ie/hephaestus/internal/config"
	"github.com/heph-ie/hephaestus/internal/k8s"
	"github.com/heph-ie/hephaestus/internal/mcp/stdio"
	"github.com/heph-ie/hephaestus/internal/tenant"
	"github.com/heph-ie/hephaestus/pkg/api"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// mcpWaitSession connects one MCP client to the test server over the named transport, so a
// wait tool runs the same code path a remote MCP client and a local stdio agent run.
func mcpWaitSession(t *testing.T, ctx context.Context, mode string, server *httptest.Server) *sdk.ClientSession {
	t.Helper()
	var transport sdk.Transport
	if mode == "remote" {
		transport = &sdk.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{
			Transport: shutdownTransport(func(r *http.Request) (*http.Response, error) {
				req := r.Clone(r.Context())
				req.Header.Set("Authorization", "Bearer alice-token")
				return server.Client().Transport.RoundTrip(req)
			}),
		}}
	} else {
		restClient, err := client.NewClient(server.URL, func(context.Context) (string, string, error) { return "alice-token", "", nil })
		if err != nil {
			t.Fatal(err)
		}
		serverPipe, clientPipe := net.Pipe()
		t.Cleanup(func() { _ = serverPipe.Close(); _ = clientPipe.Close() })
		transport = &sdk.IOTransport{Reader: clientPipe, Writer: clientPipe}
		go func() { _ = stdio.Run(ctx, restClient, &sdk.IOTransport{Reader: serverPipe, Writer: serverPipe}) }()
	}
	session, err := sdk.NewClient(&sdk.Implementation{Name: "wait-tools-test"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// mcpWaitCall invokes a wait tool and decodes its single text content into out.
func mcpWaitCall(t *testing.T, ctx context.Context, session *sdk.ClientSession, tool string, args map[string]any, out any) error {
	t.Helper()
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %+v, %v", tool, result, err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("%s: %+v, want one content entry", tool, result)
	}
	if result.IsError {
		return errors.New(result.Content[0].(*sdk.TextContent).Text)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(result.Content[0].(*sdk.TextContent).Text), out); err != nil {
		t.Fatalf("%s: %s: %v", tool, result.Content[0].(*sdk.TextContent).Text, err)
	}
	return nil
}

// A DevPod wait settles on Running, answers a timeout with the latest observation instead of
// an error, and refuses a uid that names another instance — over remote MCP and stdio alike.
func TestMCPWaitForDevPod(t *testing.T) {
	for _, mode := range []string{"remote", "stdio"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cfg, err := config.Load("../../configs/server.example.yaml")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Tenant.AutoApprove = true
			cfg.Auth.DevStaticTokens = map[string]string{"alice-token": "alice"}
			verifier, err := auth.NewStaticVerifier(cfg.Auth)
			if err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{"next-hephaestus.io/devpod": "studio", "next-hephaestus.io/kind": "devpod", "next-hephaestus.io/managed-by": "hephaestus"}
			d := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "studio", Namespace: "u-alice", UID: "deployment", Labels: labels}}
			rs := &apps.ReplicaSet{ObjectMeta: meta.ObjectMeta{Name: "rs", Namespace: d.Namespace, UID: "replicaset", Labels: labels,
				OwnerReferences: []meta.OwnerReference{*meta.NewControllerRef(d, apps.SchemeGroupVersion.WithKind("Deployment"))}}}
			pod := func(phase core.PodPhase, ready bool) *core.Pod {
				condition := core.PodCondition{Type: core.PodReady, Status: core.ConditionFalse}
				if ready {
					condition.Status = core.ConditionTrue
				}
				return &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "studio-pod", Namespace: d.Namespace, Labels: labels,
					OwnerReferences: []meta.OwnerReference{*meta.NewControllerRef(rs, apps.SchemeGroupVersion.WithKind("ReplicaSet"))}},
					Status: core.PodStatus{Phase: phase, Conditions: []core.PodCondition{condition}}}
			}
			clientset := fake.NewSimpleClientset(d, rs, pod(core.PodPending, false))
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				tenant.KueueResource(cfg.Tenant.KueueAPIVersion, "workloads"): "WorkloadList",
			})
			services := k8s.New(clientset, dyn, cfg)
			handler := New(cfg, verifier, tenant.New(clientset, dyn, cfg), services, nil, nil, Options{Store: phase4Store(t)})
			server := httptest.NewServer(handler)
			defer server.Close()

			session := mcpWaitSession(t, ctx, mode, server)
			wait := func(args map[string]any, out *api.DevPodInfo) error {
				return mcpWaitCall(t, ctx, session, "wait_for_devpod", args, out)
			}

			// The pending DevPod is transitional: the timeout returns the latest observation as
			// a result, which the caller continues from with the same name and uid.
			var pending api.DevPodInfo
			if err := wait(map[string]any{"name": "studio", "uid": "deployment", "timeout_seconds": 1}, &pending); err != nil {
				t.Fatalf("pending wait: %v", err)
			}
			if pending.Status != "Pending" || pending.UID != "deployment" {
				t.Fatalf("pending wait = %+v, want the Pending snapshot", pending)
			}
			// Another instance's uid is a conflict before any waiting.
			var conflict api.DevPodInfo
			if err := wait(map[string]any{"name": "studio", "uid": "other", "timeout_seconds": 25}, &conflict); err == nil ||
				!strings.Contains(err.Error(), "CONFLICT") {
				t.Fatalf("other-uid wait = %v, want CONFLICT", err)
			}

			// The pod becoming ready settles the wait.
			if err := clientset.CoreV1().Pods("u-alice").Delete(ctx, "studio-pod", meta.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := clientset.CoreV1().Pods("u-alice").Create(ctx, pod(core.PodRunning, true), meta.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			var running api.DevPodInfo
			if err := wait(map[string]any{"name": "studio", "uid": "deployment", "timeout_seconds": 25}, &running); err != nil {
				t.Fatalf("running wait: %v", err)
			}
			if running.Status != "Running" {
				t.Fatalf("running wait = %+v", running)
			}
		})
	}
}

// A job wait settles on Succeeded, answers a timeout with the latest observation, and refuses
// a uid that names another run — over remote MCP and stdio alike.
func TestMCPWaitForJob(t *testing.T) {
	for _, mode := range []string{"remote", "stdio"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cfg, err := config.Load("../../configs/server.example.yaml")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Tenant.AutoApprove = true
			cfg.Auth.DevStaticTokens = map[string]string{"alice-token": "alice"}
			verifier, err := auth.NewStaticVerifier(cfg.Auth)
			if err != nil {
				t.Fatal(err)
			}
			jobSet := func(uid string, succeeded bool) *unstructured.Unstructured {
				o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "jobset.x-k8s.io/v1alpha2", "kind": "JobSet", "spec": map[string]any{"suspend": false}}}
				o.SetName("slow")
				o.SetNamespace("u-alice")
				o.SetUID(types.UID(uid))
				o.SetLabels(map[string]string{"next-hephaestus.io/managed-by": "hephaestus"})
				if succeeded {
					o.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Completed", "status": "True"}}}
				}
				return o
			}
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				k8s.JobSets: "JobSetList",
				tenant.KueueResource(cfg.Tenant.KueueAPIVersion, "workloads"): "WorkloadList",
			})
			if _, err := dyn.Resource(k8s.JobSets).Namespace("u-alice").Create(ctx, jobSet("set-1", false), meta.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			clientset := fake.NewSimpleClientset()
			services := k8s.New(clientset, dyn, cfg)
			handler := New(cfg, verifier, tenant.New(clientset, dyn, cfg), services, nil, nil, Options{Store: phase4Store(t)})
			server := httptest.NewServer(handler)
			defer server.Close()

			session := mcpWaitSession(t, ctx, mode, server)
			wait := func(args map[string]any, out *api.JobInfo) error {
				return mcpWaitCall(t, ctx, session, "wait_for_job", args, out)
			}

			// The running job is transitional: the timeout returns the latest observation as a
			// result, which the caller continues from with the same name and uid.
			var running api.JobInfo
			if err := wait(map[string]any{"name": "slow", "uid": "set-1", "timeout_seconds": 1}, &running); err != nil {
				t.Fatalf("running wait: %v", err)
			}
			if running.Status != "Pending" || running.UID != "set-1" {
				t.Fatalf("running wait = %+v, want the Pending snapshot", running)
			}
			// Another run's uid is a conflict before any waiting.
			if err := wait(map[string]any{"name": "slow", "uid": "other", "timeout_seconds": 25}, new(api.JobInfo)); err == nil ||
				!strings.Contains(err.Error(), "CONFLICT") {
				t.Fatalf("other-uid wait = %v, want CONFLICT", err)
			}

			// The run completing settles the wait.
			if _, err := dyn.Resource(k8s.JobSets).Namespace("u-alice").Update(ctx, jobSet("set-1", true), meta.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			var done api.JobInfo
			if err := wait(map[string]any{"name": "slow", "uid": "set-1", "timeout_seconds": 25}, &done); err != nil {
				t.Fatalf("done wait: %v", err)
			}
			if done.Status != "Succeeded" {
				t.Fatalf("done wait = %+v", done)
			}
		})
	}
}

// Tool discovery carries the wait contract to agents: the descriptions of all three wait
// tools are the published strings, verbatim.
func TestMCPWaitToolDescriptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg, err := config.Load("../../configs/server.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tenant.AutoApprove = true
	cfg.Auth.DevStaticTokens = map[string]string{"alice-token": "alice"}
	verifier, err := auth.NewStaticVerifier(cfg.Auth)
	if err != nil {
		t.Fatal(err)
	}
	clientset := fake.NewSimpleClientset()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		k8s.JobSets: "JobSetList",
		tenant.KueueResource(cfg.Tenant.KueueAPIVersion, "workloads"): "WorkloadList",
	})
	handler := New(cfg, verifier, tenant.New(clientset, dyn, cfg), k8s.New(clientset, dyn, cfg), nil, nil, Options{Store: phase4Store(t)})
	server := httptest.NewServer(handler)
	defer server.Close()

	session := mcpWaitSession(t, ctx, "remote", server)
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The expectations are literals, not the production constants: mutating a constant must
	// turn this test red, so the published contract cannot drift unnoticed.
	for _, tc := range []struct{ tool, description string }{
		{"wait_for_devpod", "Wait until a DevPod settles — Running or Failed, or Stopped; a non-empty stop_reason settles even when the status field still disagrees — or return its latest status at the timeout. A timeout is a result, not a failure: it means the DevPod is still Pending or Queued with an empty stop_reason — keep calling with the same name and uid, and never create the DevPod because a wait timed out. After a stop, stop_reason and admission say why and get_devpod_logs reads the pod when there is one; a Failed replica whose pod never came up exposes no cause on the API — get_devpod_logs answers NOT_FOUND — and start_devpod resumes a manual or max_runtime stop"},
		{"wait_for_job", "Wait until a job reaches Succeeded or Failed, or return its latest status at the timeout; a timeout is a result to continue from with the same name and uid, never a reason to submit the job again. After a failure the job's pods carry their reasons and get_job_logs reads what they printed"},
		{"wait_for_workflow", "Wait until an Argo workflow reaches Succeeded, Failed or Error — Error is terminal — or return its latest status at the timeout; a timeout is a result to continue from with the same name and uid, never a reason to submit the workflow again. On a failed run the workflow's nodes carry the messages that say what broke"},
	} {
		index := slices.IndexFunc(list.Tools, func(tool *sdk.Tool) bool { return tool.Name == tc.tool })
		if index < 0 {
			t.Fatalf("tools/list omitted %s", tc.tool)
		}
		if list.Tools[index].Description != tc.description {
			t.Errorf("%s description = %q, want the published wait contract", tc.tool, list.Tools[index].Description)
		}
	}
}

// The failure the issue is about: a replica that never came up. The wait settles on Failed
// with no stop reason, admission or pod, the logs answer NOT_FOUND, and nothing in the flow
// writes — over remote MCP and stdio alike.
func TestMCPWaitForFailedDevPod(t *testing.T) {
	for _, mode := range []string{"remote", "stdio"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cfg, err := config.Load("../../configs/server.example.yaml")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Tenant.AutoApprove = true
			cfg.Auth.DevStaticTokens = map[string]string{"alice-token": "alice"}
			verifier, err := auth.NewStaticVerifier(cfg.Auth)
			if err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{"next-hephaestus.io/devpod": "studio", "next-hephaestus.io/kind": "devpod", "next-hephaestus.io/managed-by": "hephaestus"}
			d := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "studio", Namespace: "u-alice", UID: "deployment", Labels: labels},
				Status: apps.DeploymentStatus{Conditions: []apps.DeploymentCondition{{
					Type:    apps.DeploymentReplicaFailure,
					Status:  core.ConditionTrue,
					Reason:  "FailedCreate",
					Message: `pods "studio" is forbidden: exceeded quota`,
				}}}}
			clientset := fake.NewSimpleClientset(d)
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				tenant.KueueResource(cfg.Tenant.KueueAPIVersion, "workloads"): "WorkloadList",
			})
			services := k8s.New(clientset, dyn, cfg)
			handler := New(cfg, verifier, tenant.New(clientset, dyn, cfg), services, nil, nil, Options{Store: phase4Store(t)})
			var mu sync.Mutex
			var requests []string
			counting := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, r.Method+" "+r.URL.Path)
				mu.Unlock()
				handler.ServeHTTP(w, r)
			})
			server := httptest.NewServer(counting)
			defer server.Close()

			session := mcpWaitSession(t, ctx, mode, server)

			// The wait settles at once on Failed, and the observation carries no cause: the
			// pod never came up, so stop_reason, admission and pod_name are all empty.
			var failed api.DevPodInfo
			result, err := session.CallTool(ctx, &sdk.CallToolParams{
				Name: "wait_for_devpod", Arguments: map[string]any{"name": "studio", "timeout_seconds": 25},
			})
			if err != nil || result.IsError || len(result.Content) != 1 {
				t.Fatalf("failed wait: %+v, %v", result, err)
			}
			if err := json.Unmarshal([]byte(result.Content[0].(*sdk.TextContent).Text), &failed); err != nil {
				t.Fatalf("failed wait body: %v", err)
			}
			if failed.Status != "Failed" || failed.StopReason != "" || failed.PodName != "" || failed.Admission != nil {
				t.Fatalf("failed wait = %+v, want Failed with no cause fields", failed)
			}

			// The logs tool says so instead of pretending to read a pod.
			logs, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "get_devpod_logs", Arguments: map[string]any{"name": "studio"}})
			if err != nil || !logs.IsError || len(logs.Content) != 1 ||
				!strings.Contains(logs.Content[0].(*sdk.TextContent).Text, "NOT_FOUND") ||
				!strings.Contains(logs.Content[0].(*sdk.TextContent).Text, "DevPod has no pod") {
				t.Fatalf("logs for a podless DevPod = %+v, %v", logs, err)
			}

			// Nothing in the wait-and-inspect flow writes, so no DevPod gets recreated. The
			// REST path only sees GETs, and the fake client's recorded actions show no
			// deployment created or modified — a remote MCP tool call lands in-process, off
			// the REST path the request log can watch.
			mu.Lock()
			for _, request := range requests {
				if method, path, found := strings.Cut(request, " "); found && strings.HasPrefix(path, "/api/v1/devpods") && method != http.MethodGet {
					t.Errorf("wait flow wrote to the DevPod: %s %s", method, path)
				}
			}
			mu.Unlock()
			for _, action := range clientset.Actions() {
				if action.GetResource().Resource != "deployments" {
					continue
				}
				if action.GetVerb() == "create" || action.GetVerb() == "update" || action.GetVerb() == "patch" || action.GetVerb() == "delete" {
					t.Errorf("wait flow mutated the DevPod deployment: %s %s", action.GetVerb(), action.GetResource().Resource)
				}
			}
		})
	}
}
