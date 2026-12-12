package store

import (
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/pkg/api"
)

// PostgreSQL wakes listeners through LISTEN/NOTIFY instead of these in-process signals.
func TestEventWakeAndMeterBatch(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u, err := db.UpsertIdentity(ctx, api.UserInfo{Issuer: "test", Subject: "alice", Username: "alice"}, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateGroup(ctx, api.CreateGroupRequest{DisplayName: "lab"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetGroupMember(ctx, api.UserInfo{Role: "admin"}, "lab", u.ID, "member"); err != nil {
		t.Fatal(err)
	}
	wake, unsubscribe := db.SubscribeEvents(u.ID)
	defer unsubscribe()
	b := api.UsageBucket{WorkloadUID: "pod", BucketStart: time.Now(), CostMicros: 10, VGPUFraction: 0.5}
	if err := db.MeterBatch(ctx, u.ID, "lab", []api.UsageBucket{b, b}, true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("missing committed billing event notification")
	}
	billings, err := db.GroupBillings(ctx, b.BucketStart)
	if err != nil || len(billings) != 1 || billings[0].ID != "lab" || billings[0].TotalSpendMicros != 10 || billings[0].MonthSpendMicros != 10 || billings[0].GPUHours != 0.5/60 {
		t.Fatalf("billings = %+v, err = %v", billings, err)
	}
}

func TestRepeatedArrearsChecksEmitOnlyOnTransitions(t *testing.T) {
	ctx := t.Context()
	db := groupStore(t)
	admin := api.UserInfo{Role: "admin"}
	if _, err := db.CreateGroup(ctx, api.CreateGroupRequest{DisplayName: "lab"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetGroupMember(ctx, admin, "lab", "alice", "member"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	for i := range 4 {
		b := api.UsageBucket{WorkloadUID: "pod", BucketStart: now.Add(time.Duration(i) * time.Minute), CostMicros: 10}
		if err := db.Meter(ctx, "alice", "lab", b, true); err != nil {
			t.Fatal(err)
		}
		if err := db.Meter(ctx, "alice", "lab", b, true); err != nil {
			t.Fatal(err)
		}
		if _, err := db.AdvanceArrears(ctx, b.BucketStart, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := db.Credit(ctx, "lab", "topup", 40, "", "admin", "carol"); err != nil {
			t.Fatal(err)
		}
	}
	events, err := db.Events(ctx, "alice", 0, 10)
	if err != nil || len(events) != 3 {
		t.Fatalf("arrears events = %+v, %v", events, err)
	}
	for i, kind := range []string{"billing.warning", "billing.suspended", "billing.recovered"} {
		if events[i].Kind != kind {
			t.Fatalf("event %d = %s, want %s", i, events[i].Kind, kind)
		}
	}
	// A repeated recovery and a tenant outside the group add no events.
	if _, err := db.Credit(ctx, "lab", "topup", 40, "", "admin", "carol"); err != nil {
		t.Fatal(err)
	}
	if events, err = db.Events(ctx, "alice", 0, 10); err != nil || len(events) != 3 {
		t.Fatalf("events after a second top-up = %+v, %v", events, err)
	}
	if events, err = db.Events(ctx, "bob", 0, 10); err != nil || len(events) != 0 {
		t.Fatalf("a tenant outside the group received %+v, %v", events, err)
	}
}

// A transaction that rolls back commits nothing, so its pending signals die with it: only a
// committed transaction wakes the subscribers.
func TestEventRollbackDoesNotWakeSubscribers(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wake, unsubscribe := db.SubscribeEvents("alice")
	defer unsubscribe()

	// The scenario is a rollback: queue a signal on the transaction and then roll the
	// transaction back — the pool's single sqlite connection goes back to the pool and no
	// signal may fire.
	rollback, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	db.events.queue(rollback, "alice")
	db.events.finish(rollback, false)
	if err := rollback.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
		t.Fatal("a rolled-back transaction woke the subscriber")
	case <-time.After(100 * time.Millisecond):
	}

	// The committed twin signals exactly once.
	commit, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	db.events.queue(commit, "alice")
	if err := commit.Commit(); err != nil {
		t.Fatal(err)
	}
	db.events.finish(commit, true)
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("the committed transaction did not wake the subscriber")
	}
}
