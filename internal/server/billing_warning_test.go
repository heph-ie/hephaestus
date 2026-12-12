package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/internal/auth"
	"github.com/heph-ie/hephaestus/internal/config"
	"github.com/heph-ie/hephaestus/internal/k8s"
	"github.com/heph-ie/hephaestus/internal/tenant"
	"github.com/heph-ie/hephaestus/pkg/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// Prepaid tenants with an outstanding balance stop submitting: a group in the warning state
// under billing.block_during_warning (the values-prod-gpu posture) is refused with
// PAYMENT_REQUIRED, and a settled group submits as usual.
func TestPrepaidWarningBlocksSubmissions(t *testing.T) {
	cfg, err := config.Load("../../configs/server.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Billing.Mode = "prepaid"
	cfg.Billing.BlockDuringWarning = true
	cfg.Auth.DevStaticTokens = map[string]string{"alice-token": "alice"}
	verifier, err := auth.NewStaticVerifier(cfg.Auth)
	if err != nil {
		t.Fatal(err)
	}
	db := phase4Store(t)
	ctx := t.Context()
	alice := joinGroup(t, db, "alice", "lab")
	bound := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": cfg.Tenant.KueueAPIVersion, "kind": "ClusterQueue",
		"metadata": map[string]any{"name": "research-cq"}, "spec": map[string]any{"cohortName": "research-pool"},
	}}
	client := fake.NewSimpleClientset()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		k8s.JobSets: "JobSetList", k8s.Workflows: "WorkflowList",
		tenant.KueueResource(cfg.Tenant.KueueAPIVersion, "clusterqueues"): "ClusterQueueList",
	}, bound)
	h := New(cfg, verifier, tenant.New(client, dyn, cfg), k8s.New(client, dyn, cfg), nil, nil, Options{Store: db})
	submitted := 0
	submit := func() *httptest.ResponseRecorder {
		submitted++
		body := `{"name":"demo-` + strings.Repeat("x", submitted) + `","flavor":"cpu-small","image":"pytorch-cpu","command":["true"],` +
			`"git":{"repo_url":"` + cfg.Auth.IssuerURL + `/alice/demo.git","commit_sha":"` + strings.Repeat("a", 40) + `"}}`
		r := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer alice-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Paid-up groups submit as usual.
	if w := submit(); w.Code != http.StatusCreated {
		t.Fatalf("paid-up submission = %d %s, want 201", w.Code, w.Body)
	}

	// Meter a ruinous batch against the group's own tenant: the prepaid balance goes deeply
	// negative, which parks the group in the warning state inside the suspension grace.
	if err := db.MeterBatch(ctx, alice.ID, "lab", []api.UsageBucket{{
		WorkloadUID: "run", BucketStart: time.Now(), CostMicros: 5_000_000_000,
	}}, true); err != nil {
		t.Fatal(err)
	}
	group, err := db.Group(ctx, api.UserInfo{Role: "admin"}, "lab")
	if err != nil || group.BillingState != "warning" {
		t.Fatalf("billing after the ruinous batch = %+v, %v, want warning", group, err)
	}

	// The warning state under block_during_warning is a refusal with the payment code.
	w := submit()
	if w.Code != http.StatusPaymentRequired || !strings.Contains(w.Body.String(), "PAYMENT_REQUIRED") {
		t.Fatalf("warning submission = %d %s, want 402 PAYMENT_REQUIRED", w.Code, w.Body)
	}

	// Settling the balance reopens submissions.
	if err := db.Settle(ctx, "fixture", "payment-1", "lab", 10_000_000_000); err != nil {
		t.Fatal(err)
	}
	if w := submit(); w.Code != http.StatusCreated {
		t.Fatalf("recovered submission = %d %s, want 201", w.Code, w.Body)
	}
}
