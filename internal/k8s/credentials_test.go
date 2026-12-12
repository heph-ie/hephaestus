package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/internal/config"
	apps "k8s.io/api/apps/v1"
	apie "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

func TestDeleteExpiredGitCredentials(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	secret := func(name string, managed bool, expires time.Time) *meta.PartialObjectMetadata {
		o := &meta.PartialObjectMetadata{
			TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "u-alice", UID: "secret-uid",
				Annotations:     map[string]string{gitCredentialExpiry: expires.Format(time.RFC3339)},
				OwnerReferences: []meta.OwnerReference{{APIVersion: jobSetVersion, Kind: jobSetKind, Name: "training", UID: "job-uid"}},
			},
		}
		if managed {
			o.Labels = map[string]string{gitCredentialLabel: "true"}
		}
		return o
	}
	scheme := runtime.NewScheme()
	workflow := secret("expired-workflow", true, now.Add(-time.Minute))
	workflow.OwnerReferences[0].APIVersion = workflowVersion
	workflow.OwnerReferences[0].Kind = "Workflow"
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, &meta.PartialObjectMetadata{})
	client := metadatafake.NewSimpleMetadataClient(scheme,
		secret("expired", true, now.Add(-time.Minute)),
		secret("current", true, now.Add(time.Minute)),
		secret("unmanaged", false, now.Add(-time.Minute)),
		workflow,
	)
	if err := deleteExpiredGitCredentials(ctx, client, now, func(string, meta.OwnerReference) bool { return false }); err != nil {
		t.Fatal(err)
	}
	secrets := client.Resource(secretsResource).Namespace("u-alice")
	if _, err := secrets.Get(ctx, "expired", meta.GetOptions{}); !apie.IsNotFound(err) {
		t.Fatalf("expired Secret lookup = %v", err)
	}
	if _, err := secrets.Get(ctx, "expired-workflow", meta.GetOptions{}); !apie.IsNotFound(err) {
		t.Fatalf("expired Workflow Secret lookup = %v", err)
	}
	for _, name := range []string{"current", "unmanaged"} {
		if _, err := secrets.Get(ctx, name, meta.GetOptions{}); err != nil {
			t.Errorf("%s Secret lookup = %v", name, err)
		}
	}
}

// TestDeleteExpiredDevPodCredential pins the Deployment branch of the sweep: a DevPod's
// client-header credential Secret is extended while the DevPod runs and deleted once it stops,
// so a later start relies on the optional mount and the already-present checkout.
func TestDeleteExpiredDevPodCredential(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	secret := func(name, devpod string, running bool) *meta.PartialObjectMetadata {
		return &meta.PartialObjectMetadata{
			TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "u-alice", UID: types.UID("uid-" + name),
				Annotations:     map[string]string{gitCredentialExpiry: now.Add(-time.Minute).Format(time.RFC3339)},
				OwnerReferences: []meta.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: devpod, UID: types.UID("uid-" + devpod)}},
				Labels:          map[string]string{gitCredentialLabel: "true"},
			},
		}
	}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, &meta.PartialObjectMetadata{})
	client := metadatafake.NewSimpleMetadataClient(scheme, secret("running", "live-devpod", true), secret("stopped", "halted-devpod", false))
	if err := deleteExpiredGitCredentials(ctx, client, now, func(_ string, owner meta.OwnerReference) bool {
		return owner.Name == "live-devpod"
	}); err != nil {
		t.Fatal(err)
	}
	secrets := client.Resource(secretsResource).Namespace("u-alice")
	kept, err := secrets.Get(ctx, "running", meta.GetOptions{})
	if err != nil {
		t.Fatalf("running DevPod's Secret was deleted: %v", err)
	}
	extended, err := time.Parse(time.RFC3339, kept.Annotations[gitCredentialExpiry])
	if err != nil || extended.Sub(now) < 50*time.Minute {
		t.Fatalf("running DevPod's expiry = %v, want about an hour out", kept.Annotations[gitCredentialExpiry])
	}
	if _, err := secrets.Get(ctx, "stopped", meta.GetOptions{}); !apie.IsNotFound(err) {
		t.Fatalf("stopped DevPod's Secret lookup = %v", err)
	}
}

// TestDeleteExpiredGitCredentialsQueued pins the queue-aware contract: an expired Secret
// whose owning workload can still start cloning keeps its credential with a pushed-out
// expiry instead of being deleted, while an expired Secret with a terminal owner goes.
func TestDeleteExpiredGitCredentialsQueued(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	secret := func(name, owner string) *meta.PartialObjectMetadata {
		return &meta.PartialObjectMetadata{
			TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "u-alice", UID: types.UID("uid-" + name),
				Annotations:     map[string]string{gitCredentialExpiry: now.Add(-time.Minute).Format(time.RFC3339)},
				OwnerReferences: []meta.OwnerReference{{APIVersion: jobSetVersion, Kind: jobSetKind, Name: owner, UID: types.UID("uid-" + owner)}},
				Labels:          map[string]string{gitCredentialLabel: "true"},
			},
		}
	}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, &meta.PartialObjectMetadata{})
	client := metadatafake.NewSimpleMetadataClient(scheme, secret("queued", "queued-job"), secret("finished", "done-job"))
	if err := deleteExpiredGitCredentials(ctx, client, now, func(_ string, owner meta.OwnerReference) bool {
		return owner.Name == "queued-job"
	}); err != nil {
		t.Fatal(err)
	}
	secrets := client.Resource(secretsResource).Namespace("u-alice")
	kept, err := secrets.Get(ctx, "queued", meta.GetOptions{})
	if err != nil {
		t.Fatalf("queued owner's Secret was deleted: %v", err)
	}
	extended, err := time.Parse(time.RFC3339, kept.Annotations[gitCredentialExpiry])
	if err != nil || extended.Sub(now) < 50*time.Minute {
		t.Fatalf("queued owner's expiry = %v, want about an hour out", kept.Annotations[gitCredentialExpiry])
	}
	if _, err := secrets.Get(ctx, "finished", meta.GetOptions{}); !apie.IsNotFound(err) {
		t.Fatalf("terminal owner's Secret lookup = %v", err)
	}
}

// TestWorkloadOwnerLive pins the owner-state judgements the sweeps rely on: a cache that
// cannot answer keeps the owner alive, a finished JobSet or Workflow and a stopped DevPod
// answer false, and UID or phase mismatches are honoured.
func TestWorkloadOwnerLive(t *testing.T) {
	ctx := t.Context()
	jobSet := func(name, terminalState string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": jobSetVersion, "kind": jobSetKind,
			"metadata": map[string]any{"name": name, "namespace": "u-alice", "uid": "uid-" + name},
			"status":   map[string]any{},
		}}
		if terminalState != "" {
			u.Object["status"].(map[string]any)["terminalState"] = terminalState
		}
		return u
	}
	deployment := func(name string, replicas int32, reason string) *apps.Deployment {
		d := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "u-alice", UID: types.UID("uid-" + name),
			Annotations: map[string]string{stopReason: reason}}, Spec: apps.DeploymentSpec{Replicas: &replicas}}
		return d
	}
	workflow := func(name, phase string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": workflowVersion, "kind": "Workflow",
			"metadata": map[string]any{"name": name, "namespace": "u-alice", "uid": "uid-" + name},
			"status":   map[string]any{"phase": phase},
		}}
	}
	kueueCfg := &config.Config{Tenant: config.Tenant{KueueAPIVersion: "kueue.x-k8s.io/v1beta1"}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		JobSets: "JobSetList", Workflows: "WorkflowList",
		(&dependencies{cfg: kueueCfg}).workloadResource(): "WorkloadList",
	})
	for _, obj := range []*unstructured.Unstructured{jobSet("running", ""), jobSet("done", "Failed"),
		workflow("flowing", "Running"), workflow("finished", "Succeeded")} {
		gvr := JobSets
		if obj.GetKind() == "Workflow" {
			gvr = Workflows
		}
		if _, err := dyn.Resource(gvr).Namespace("u-alice").Create(ctx, obj, meta.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	client := fake.NewSimpleClientset()
	for _, d := range []*apps.Deployment{deployment("live", 1, ""), deployment("stopped", 0, "")} {
		if _, err := client.AppsV1().Deployments("u-alice").Create(ctx, d, meta.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	manager := New(client, dyn, kueueCfg)
	if err := manager.Observer.ConfigureWorkloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	manager.Observer.StartWorkloadCache(ctx)
	sync := make(chan struct{})
	defer close(sync)
	if !cache.WaitForCacheSync(sync, manager.Observer.workloadCache.deployments.HasSynced,
		manager.Observer.workloadCache.resources[JobSets].HasSynced, manager.Observer.workloadCache.resources[Workflows].HasSynced) {
		t.Fatal("workload cache did not sync")
	}
	live := func(namespace string, owner meta.OwnerReference) bool {
		return manager.Observer.workloadOwnerLive(namespace, owner)
	}
	owner := func(kind, version, name string) meta.OwnerReference {
		return meta.OwnerReference{Kind: kind, APIVersion: version, Name: name, UID: types.UID("uid-" + name)}
	}
	cases := []struct {
		name  string
		check func() bool
		want  bool
	}{
		{"cache-less keeps the owner", func() bool {
			return (&dependencies{}).workloadOwnerLive("u-alice", owner(jobSetKind, jobSetVersion, "running"))
		}, true},
		{"running JobSet", func() bool { return live("u-alice", owner(jobSetKind, jobSetVersion, "running")) }, true},
		{"terminal JobSet", func() bool { return live("u-alice", owner(jobSetKind, jobSetVersion, "done")) }, false},
		{"missing JobSet keeps the Secret", func() bool { return live("u-alice", owner(jobSetKind, jobSetVersion, "absent")) }, true},
		{"uid mismatch", func() bool {
			o := owner(jobSetKind, jobSetVersion, "running")
			o.UID = types.UID("uid-other")
			return live("u-alice", o)
		}, false},
		{"running Workflow", func() bool { return live("u-alice", owner("Workflow", workflowVersion, "flowing")) }, true},
		{"finished Workflow", func() bool { return live("u-alice", owner("Workflow", workflowVersion, "finished")) }, false},
		{"running DevPod", func() bool { return live("u-alice", owner("Deployment", "apps/v1", "live")) }, true},
		{"stopped DevPod", func() bool { return live("u-alice", owner("Deployment", "apps/v1", "stopped")) }, false},
		{"missing DevPod keeps the Secret", func() bool { return live("u-alice", owner("Deployment", "apps/v1", "absent")) }, true},
		{"unknown kind", func() bool { return live("u-alice", owner("DaemonSet", "apps/v1", "live")) }, false},
	}
	for _, tc := range cases {
		if got := tc.check(); got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Informers that have never synced answer nothing about an owner: the mounted Secret stays
// until the cache can vouch one way or the other.
func TestWorkloadOwnerLiveKeepsSecretsBeforeSync(t *testing.T) {
	ctx := t.Context()
	kueueCfg := &config.Config{Tenant: config.Tenant{KueueAPIVersion: "kueue.x-k8s.io/v1beta1"}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		JobSets: "JobSetList", Workflows: "WorkflowList",
		(&dependencies{cfg: kueueCfg}).workloadResource(): "WorkloadList",
	})
	manager := New(fake.NewSimpleClientset(), dyn, kueueCfg)
	if err := manager.Observer.ConfigureWorkloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	// The cache would call these owners finished — a terminal JobSet, a finished Workflow and
	// a scaled-in DevPod — but the informers have never synced, so their indexes are seeded
	// by hand. An unsynced cache must keep the Secret even when its own stale index would
	// answer dead; deleting the HasSynced guard turns these assertions red.
	deadSet := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": jobSetVersion, "kind": jobSetKind,
		"metadata": map[string]any{"name": "deadset", "namespace": "u-alice", "uid": "uid-deadset"},
		"status":   map[string]any{"terminalState": "Failed"},
	}}
	deadFlow := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": workflowVersion, "kind": "Workflow",
		"metadata": map[string]any{"name": "deadflow", "namespace": "u-alice", "uid": "uid-deadflow"},
		"status":   map[string]any{"phase": "Succeeded"},
	}}
	deadPod := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "deadpod", Namespace: "u-alice", UID: types.UID("uid-deadpod"),
		Annotations: map[string]string{stopReason: ""}}, Spec: apps.DeploymentSpec{Replicas: ptr.To(int32(0))}}
	if err := manager.Observer.workloadCache.resources[JobSets].GetIndexer().Add(deadSet); err != nil {
		t.Fatal(err)
	}
	if err := manager.Observer.workloadCache.resources[Workflows].GetIndexer().Add(deadFlow); err != nil {
		t.Fatal(err)
	}
	if err := manager.Observer.workloadCache.deployments.GetIndexer().Add(deadPod); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []meta.OwnerReference{
		{Kind: jobSetKind, APIVersion: jobSetVersion, Name: "running", UID: "uid-running"},
		{Kind: "Workflow", APIVersion: workflowVersion, Name: "flowing", UID: "uid-flowing"},
		{Kind: "Deployment", APIVersion: "apps/v1", Name: "live", UID: "uid-live"},
		// The stale index says these are dead; before the first sync the rule keeps them.
		{Kind: jobSetKind, APIVersion: jobSetVersion, Name: "deadset", UID: "uid-deadset"},
		{Kind: "Workflow", APIVersion: workflowVersion, Name: "deadflow", UID: "uid-deadflow"},
		{Kind: "Deployment", APIVersion: "apps/v1", Name: "deadpod", UID: "uid-deadpod"},
	} {
		if !manager.Observer.workloadOwnerLive("u-alice", owner) {
			t.Errorf("unsynced cache declared %s %s dead", owner.Kind, owner.Name)
		}
	}
}
