package store

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/pkg/api"
)

func TestJobHistoryIgnoresStaleActiveSnapshot(t *testing.T) {
	old := api.JobRecord{Status: "Queued", ObservedAt: time.Unix(1, 0)}
	current := api.JobRecord{Status: "Running", ObservedAt: time.Unix(2, 0)}
	if got := mergeJobHistory(current, old); got.Status != "Running" {
		t.Fatalf("stale snapshot replaced Running: %+v", got)
	}
}

func TestJobHistoryLateCreateKeepsInformerStatus(t *testing.T) {
	running := api.JobRecord{UID: "job", Status: "Running", ObservedAt: time.Unix(1, 0)}
	created := api.JobRecord{UID: "job", Status: "Queued", ObservedAt: time.Unix(2, 0), InitialSnapshot: true}
	if got := mergeJobHistory(running, created); got.Status != "Running" {
		t.Fatalf("late create replaced informer status: %+v", got)
	}
}

func TestJobHistoryDevPodExitBelongsToCurrentRun(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Unix(20, 0)
	job := api.JobRecord{UID: "dev", Namespace: "ns", TenantID: "tenant", Group: "lab", Kind: api.KindDevPod, Status: "Stopped", StartedAt: &start, StoppedPodUID: "current"}
	if err := db.RecordJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordHistoryOwner(ctx, "ns", "rs", "dev"); err != nil {
		t.Fatal(err)
	}
	code := int32(42)
	if err := db.RecordHistoryPodEvidence(ctx, "ns", "old", "rs", time.Unix(10, 0), &code); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordHistoryPodEvidence(ctx, "ns", "previous", "rs", time.Unix(20, 0), &code); err != nil {
		t.Fatal(err)
	}
	rows, err := db.JobHistory(ctx, "tenant", "lab", "dev")
	if err != nil || len(rows) != 1 || rows[0].ExitCode != nil || rows[0].ExitUnavailableReason != "ExitEvidenceUnavailable" {
		t.Fatalf("history: %+v, %v", rows, err)
	}
	code = 7
	if err := db.RecordHistoryPodEvidence(ctx, "ns", "current", "rs", time.Unix(21, 0), &code); err != nil {
		t.Fatal(err)
	}
	rows, err = db.JobHistory(ctx, "tenant", "lab", "dev")
	if err != nil || len(rows) != 1 || rows[0].ExitCode == nil || *rows[0].ExitCode != 7 || rows[0].ExitUnavailableReason != "" {
		t.Fatalf("late evidence: %+v, %v", rows, err)
	}
}

func TestJobHistoryExitAfterReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := Open(ctx, "sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecordHistoryExit(ctx, "ns", "pod", "child", 42); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, "sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	job := api.JobRecord{UID: "parent", TenantID: "tenant", Group: "lab", Namespace: "ns", Status: "Failed", Terminal: true}
	if err := db.RecordJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordHistoryOwner(ctx, "ns", "child", "parent"); err != nil {
		t.Fatal(err)
	}
	jobs, err := db.JobHistory(ctx, "tenant", "lab", "parent")
	if err != nil || len(jobs) != 1 || jobs[0].ExitCode == nil || *jobs[0].ExitCode != 42 {
		t.Fatalf("history: %+v, %v", jobs, err)
	}
}

func TestJobHistoryDeletionOrder(t *testing.T) {
	db, err := Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, uid := range []string{"forward", "reverse"} {
		deleted := api.JobRecord{UID: uid, TenantID: "tenant", Group: "lab", Status: "Deleted", Terminal: true, Revision: "opaque-new"}
		finished := deleted
		finished.Status, finished.Revision = "Succeeded", "old"
		now := time.Now()
		finished.FinishedAt = &now
		events := []api.JobRecord{deleted, finished}
		if uid == "reverse" {
			events[0], events[1] = events[1], events[0]
		}
		for _, event := range events {
			if err := db.RecordJob(t.Context(), event); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := db.JobHistory(t.Context(), "tenant", "lab", uid)
		if err != nil || len(rows) != 1 || rows[0].Status != "Succeeded" || rows[0].FinishedAt == nil {
			t.Fatalf("%s: %+v, %v", uid, rows, err)
		}
	}
}

func TestJobHistoryLifecycle(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	finished := api.JobRecord{UID: "old", TenantID: "tenant", Group: "lab", Name: "train", Status: "Succeeded", Terminal: true, Revision: "20"}
	if err := db.RecordJob(ctx, finished); err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	for range 8 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			stale := finished
			stale.Status, stale.Terminal, stale.Revision = "Running", false, "19"
			if err := db.RecordJob(ctx, stale); err != nil {
				t.Error(err)
			}
		}()
	}
	writers.Wait()
	recreated := finished
	recreated.UID, recreated.Status, recreated.Terminal = "new", "Queued", false
	if err := db.RecordJob(ctx, recreated); err != nil {
		t.Fatal(err)
	}
	jobs, err := db.JobHistory(ctx, "tenant", "lab", "")
	if err != nil || len(jobs) != 2 || jobs[0].UID != "old" || jobs[0].Status != "Succeeded" {
		t.Fatalf("history = %+v, %v", jobs, err)
	}
	for _, scope := range [][2]string{{"other", "lab"}, {"tenant", "other"}} {
		jobs, err := db.JobHistory(ctx, scope[0], scope[1], "")
		if err != nil || len(jobs) != 0 {
			t.Fatalf("history leaked to %v: %+v, %v", scope, jobs, err)
		}
	}
}

// A deletion is priority 1 and an active snapshot priority 0, so a deletion beats an active
// snapshot however late the snapshot arrives — the informer can only have missed the tombstone.
func TestJobHistoryDeletedBeatsLaterActiveSnapshot(t *testing.T) {
	deleted := api.JobRecord{UID: "job", TenantID: "tenant", Group: "lab", Status: "Deleted", Terminal: true, ObservedAt: time.Unix(1, 0)}
	later := api.JobRecord{UID: "job", TenantID: "tenant", Group: "lab", Status: "Running", Terminal: false, ObservedAt: time.Unix(2, 0)}
	if got := mergeJobHistory(deleted, later); got.Status != "Deleted" {
		t.Fatalf("late active snapshot replaced the deletion: %+v", got)
	}
	db, err := Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, event := range []api.JobRecord{deleted, later} {
		if err := db.RecordJob(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.JobHistory(t.Context(), "tenant", "lab", "job")
	if err != nil || len(rows) != 1 || rows[0].Status != "Deleted" || !rows[0].Terminal {
		t.Fatalf("stored history = %+v, %v, want the deletion to stand", rows, err)
	}
}
