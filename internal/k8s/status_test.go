package k8s

import (
	"testing"

	"github.com/heph-ie/hephaestus/internal/config"
	"github.com/heph-ie/hephaestus/pkg/api"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// The lifecycle table's queue row: Kueue-driven suspension, the submit's own suspend flag, a
// pending workload the queue has not admitted yet, and a failed replica among running ones all
// stay out of the terminal states.
func TestDescribeJobSetSuspensionQueues(t *testing.T) {
	condition := func(kind string) []any {
		return []any{map[string]any{"type": kind, "status": "True"}}
	}
	set := func(spec map[string]any, status map[string]any) *unstructured.Unstructured {
		if spec == nil {
			spec = map[string]any{}
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": jobSetVersion, "kind": jobSetKind, "spec": spec, "status": status,
		}}
	}
	for _, tc := range []struct {
		name string
		set  *unstructured.Unstructured
		want string
	}{
		{"suspended condition", set(nil, map[string]any{"conditions": condition("Suspended")}), "Queued"},
		{"spec suspend", set(map[string]any{"suspend": true}, nil), "Queued"},
		{"completed", set(nil, map[string]any{"conditions": condition("Completed")}), "Succeeded"},
		{"failed condition", set(nil, map[string]any{"conditions": condition("Failed")}), "Failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := describeJobSet(tc.set).status; got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

// A pending workload with a queue and no Kueue admission is queued, and the admission it
// reports names the wait.
func TestListJobsQueuesUnadmittedPending(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tenant.KueueAPIVersion = "kueue.x-k8s.io/v1beta1"
	set := jobSet("waiting", 1, false)
	set.SetLabels(map[string]string{queueLabel: "lq-lab", groupLabel: "lab"})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		JobSets: "JobSetList", {Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}: "WorkloadList",
	}, set)
	jobs := New(fake.NewSimpleClientset(), dyn, cfg).Jobs
	got, err := jobs.ListJobs(t.Context(), "tenant", api.JobListOptions{})
	if err != nil || len(got) != 1 {
		t.Fatalf("jobs = %v, %v", got, err)
	}
	if got[0].Status != "Queued" {
		t.Fatalf("unadmitted pending job = %q, want Queued", got[0].Status)
	}
	if got[0].Admission == nil || got[0].Admission.Admitted || got[0].Admission.Reason != "WaitingForWorkload" {
		t.Fatalf("admission = %+v, want the WaitingForWorkload reason", got[0].Admission)
	}
}

// One replica failing among running ones says nothing about the whole workload: the set keeps
// its running status instead of turning Failed.
func TestListJobsKeepsRunningWithAFailedReplica(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tenant.KueueAPIVersion = "kueue.x-k8s.io/v1beta1"
	set := jobSet("mixed", 1, false)
	// Pods attribute to the set through its UID, so the fixture carries a real one.
	set.SetUID("uid-mixed")
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		JobSets: "JobSetList", {Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}: "WorkloadList",
	}, set)
	clientset := fake.NewSimpleClientset()
	pod := func(name string, phase core.PodPhase) *core.Pod {
		return &core.Pod{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "tenant", Labels: map[string]string{jobSetLabel: "mixed"}},
			Status: core.PodStatus{Phase: phase}}
	}
	for _, p := range []*core.Pod{pod("mixed-crashed", core.PodFailed), pod("mixed-runner", core.PodRunning)} {
		if _, err := clientset.CoreV1().Pods("tenant").Create(t.Context(), p, meta.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	jobs := New(clientset, dyn, cfg).Jobs
	got, err := jobs.ListJobs(t.Context(), "tenant", api.JobListOptions{})
	if err != nil || len(got) != 1 {
		t.Fatalf("jobs = %v, %v", got, err)
	}
	if got[0].Status == "Failed" {
		t.Fatalf("a failed replica failed the whole workload: %+v", got[0])
	}
	if got[0].Status != "Running" {
		t.Fatalf("status = %q, want Running from the live replica", got[0].Status)
	}
	if len(got[0].Pods) != 2 {
		t.Fatalf("pods = %+v, want both replicas", got[0].Pods)
	}
}
