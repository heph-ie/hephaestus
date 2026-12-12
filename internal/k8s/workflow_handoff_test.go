package k8s

import (
	"strings"
	"testing"

	"github.com/heph-ie/hephaestus/internal/config"
	"github.com/heph-ie/hephaestus/internal/store"
	"github.com/heph-ie/hephaestus/pkg/api"
	apie "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// Termination is requested, not done: the shutdown field says Terminating while the phase has
// not reached a terminal value, and a terminal phase keeps its verdict.
func TestWorkflowInfoTerminatingOnShutdown(t *testing.T) {
	obj := func(shutdown, phase string) *unstructured.Unstructured {
		spec := map[string]any{}
		if shutdown != "" {
			spec["shutdown"] = shutdown
		}
		status := map[string]any{}
		if phase != "" {
			status["phase"] = phase
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": workflowVersion, "kind": "Workflow", "spec": spec, "status": status,
		}}
	}
	for _, tc := range []struct {
		name, shutdown, phase, want string
	}{
		{"terminate while running", "Terminate", "Running", "Terminating"},
		{"terminate while pending", "Terminate", "", "Terminating"},
		{"terminal keeps succeeded", "Terminate", "Succeeded", "Succeeded"},
		{"terminal keeps failed", "Terminate", "Failed", "Failed"},
		{"no shutdown stays running", "", "Running", "Running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workflowInfo(obj(tc.shutdown, tc.phase), nil).Status; got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

// The input handoff only unsuspends the run it created: if the same name answered with a
// different uid, the handoff answers NotFound and nothing is ever unsuspended.
func TestWorkflowHandoffRefusesReplacedWorkflow(t *testing.T) {
	ctx := groupContext(t.Context())
	db, err := store.Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	flavor := api.FlavorInfo{Name: "small", CPU: "1", Memory: "1Gi", SupportedKinds: []string{api.KindWorkflow}}
	cfg := &config.Config{Flavors: []api.FlavorInfo{flavor}, Images: []config.Image{{Name: "studio", Image: "alpine:3"}}}
	// The repo rides the issuer's own origin: a managed host needs no allowlist entry.
	cfg.Auth.IssuerURL = "https://git.example.test"
	if err := db.SeedCatalog(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateGroup(ctx, api.CreateGroupRequest{DisplayName: "lab"}, "admin"); err != nil {
		t.Fatal(err)
	}
	// The handoff's get finds a namesake: the same name came back with a different uid.
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		Workflows: "WorkflowList",
	})
	namesake := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": workflowVersion, "kind": "Workflow", "spec": map[string]any{"suspend": true},
	}}
	namesake.SetName("pipe")
	namesake.SetNamespace("u-alice")
	namesake.SetUID("uid-rebuilt")
	dyn.PrependReactor("get", "workflows", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetVerb() == "get" {
			return true, namesake.DeepCopy(), nil
		}
		return false, nil, nil
	})
	manager := New(fake.NewSimpleClientset(), dyn, cfg)
	manager.WorkflowService.dataStore = db

	_, err = manager.WorkflowService.SubmitWorkflow(groupContext(ctx), "u-alice",
		api.SubmitWorkflowRequest{
			Name: "pipe", Flavor: "small", Image: "studio",
			// A git checkout arms the input handoff: the run is created suspended until the
			// inputs land, and the handoff is what must refuse the replaced uid.
			RepoURL: "https://git.example.test/alice/demo.git", Commit: strings.Repeat("a", 40),
			Steps: []api.WorkflowStep{
				{Name: "run", Image: "studio", Command: []string{"true"}},
			},
		}, "submit-token")
	if !apie.IsNotFound(err) {
		t.Fatalf("replaced handoff = %v, want NotFound", err)
	}
	for _, action := range dyn.Actions() {
		if action.GetResource().Resource != "workflows" {
			continue
		}
		if action.GetVerb() == "update" || action.GetVerb() == "patch" {
			t.Errorf("the handoff unsuspended a replaced workflow: %s", action.GetVerb())
		}
	}
}
