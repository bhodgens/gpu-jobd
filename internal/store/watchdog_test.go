package store_test

// Watchdog contract tests (leaf 02b, brief A §1): Beat, SetLeaseExpiry,
// ExpireLeases (with the expires_at == now NOT-expired boundary), and the
// new-column round-trips (job.last_beat_at / job.stall_after_s /
// lease.expires_at) added by migration 002.

import (
	"testing"

	"gpu-jobd/internal/store"
)

// ---------------------------------------------------------------- Beat

func TestBeat(t *testing.T) {
	st := newTestStore(t)
	id, err := st.CreateJob(mkJob("gpu", "beat-1", 100))
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}

	j, err := st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if j.LastBeatAt != nil {
		t.Fatalf("fresh job LastBeatAt = %v, want nil", *j.LastBeatAt)
	}

	if err := st.Beat(id, 500); err != nil {
		t.Fatalf("Beat(%d,500) error = %v", id, err)
	}
	j, err = st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if j.LastBeatAt == nil || *j.LastBeatAt != 500 {
		t.Fatalf("LastBeatAt = %v, want 500", j.LastBeatAt)
	}

	// Beat overwrites (latest heartbeat wins).
	if err := st.Beat(id, 700); err != nil {
		t.Fatalf("Beat(%d,700) error = %v", id, err)
	}
	j, _ = st.GetJob(id)
	if j.LastBeatAt == nil || *j.LastBeatAt != 700 {
		t.Fatalf("LastBeatAt = %v, want 700 after re-beat", j.LastBeatAt)
	}

	// Unknown job id is an error.
	if err := st.Beat(999999, 1); err == nil {
		t.Fatal("Beat(unknown job) error = nil, want error")
	}
}

// ---------------------------------------------------------------- column round-trip

func TestWatchdogColumnRoundTrip(t *testing.T) {
	st := newTestStore(t)
	id, err := st.CreateJob(store.Job{
		IdempotencyKey: "wd-cols",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1},
		Command:        []string{"sleep", "1"},
		Submitter:      "tester",
		State:          "queued",
		DeadlineS:      iptr64(60),
		StallAfterS:    iptr64(30),
		LastBeatAt:     iptr64(555),
		QueuedAt:       100,
		CreatedAt:      100,
	})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	j, err := st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if j.StallAfterS == nil || *j.StallAfterS != 30 {
		t.Fatalf("StallAfterS = %v, want 30", j.StallAfterS)
	}
	if j.LastBeatAt == nil || *j.LastBeatAt != 555 {
		t.Fatalf("LastBeatAt = %v, want 555", j.LastBeatAt)
	}
	if j.DeadlineS == nil || *j.DeadlineS != 60 {
		t.Fatalf("DeadlineS = %v, want 60 (pre-existing column must survive)", j.DeadlineS)
	}

	// NULLs stay NULL on a plain job.
	id2, err := st.CreateJob(mkJob("gpu", "wd-plain", 100))
	if err != nil {
		t.Fatalf("CreateJob(plain) error = %v", err)
	}
	j2, err := st.GetJob(id2)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if j2.StallAfterS != nil || j2.LastBeatAt != nil {
		t.Fatalf("plain job watchdog columns = %v/%v, want nil/nil", j2.StallAfterS, j2.LastBeatAt)
	}
}

// ---------------------------------------------------------------- lease TTL

func TestLeaseExpiryRoundTrip(t *testing.T) {
	st := newTestStore(t)
	leaseID, err := st.CreateLease(store.Lease{
		Holder:     "agent-ttl",
		DeviceIDs:  []string{"h1:gpu0"},
		AcquiredAt: 100,
		ExpiresAt:  iptr64(500),
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	leases, err := st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases error = %v", err)
	}
	if len(leases) != 1 {
		t.Fatalf("ActiveLeases len = %d, want 1", len(leases))
	}
	if leases[0].ExpiresAt == nil || *leases[0].ExpiresAt != 500 {
		t.Fatalf("ActiveLeases ExpiresAt = %v, want 500", leases[0].ExpiresAt)
	}

	if err := st.SetLeaseExpiry(leaseID, 900); err != nil {
		t.Fatalf("SetLeaseExpiry error = %v", err)
	}
	leases, _ = st.ActiveLeases()
	if leases[0].ExpiresAt == nil || *leases[0].ExpiresAt != 900 {
		t.Fatalf("ExpiresAt after SetLeaseExpiry = %v, want 900", leases[0].ExpiresAt)
	}

	// Unknown lease id is an error.
	if err := st.SetLeaseExpiry(999999, 1); err == nil {
		t.Fatal("SetLeaseExpiry(unknown) error = nil, want error")
	}
}

func TestExpireLeases(t *testing.T) {
	st := newTestStore(t)
	const now = int64(1000)

	// expired: strictly-past expiry.
	expiring, err := st.CreateLease(store.Lease{
		Holder: "dying", DeviceIDs: []string{"h1:gpu0"},
		AcquiredAt: 1, ExpiresAt: iptr64(now - 1), State: "held",
	})
	if err != nil {
		t.Fatalf("CreateLease(expiring) error = %v", err)
	}
	// boundary: expires_at == now is NOT expired.
	boundary, err := st.CreateLease(store.Lease{
		Holder: "edge", DeviceIDs: []string{"h1:gpu1"},
		AcquiredAt: 1, ExpiresAt: iptr64(now), State: "held",
	})
	if err != nil {
		t.Fatalf("CreateLease(boundary) error = %v", err)
	}
	// no TTL: never expires.
	noTTL, err := st.CreateLease(store.Lease{
		Holder: "open", DeviceIDs: []string{"h1:gpu2"},
		AcquiredAt: 1, State: "held",
	})
	if err != nil {
		t.Fatalf("CreateLease(noTTL) error = %v", err)
	}
	// already released: untouched (still not held -> second release fails).
	released, err := st.CreateLease(store.Lease{
		Holder: "gone", DeviceIDs: []string{"h1:gpu3"},
		AcquiredAt: 1, ExpiresAt: iptr64(1), State: "released",
	})
	if err != nil {
		t.Fatalf("CreateLease(released) error = %v", err)
	}
	if err := st.ReleaseLease(released, "released", now); err == nil {
		t.Fatalf("ReleaseLease(%d) on an already-released lease error = nil, want lease-not-held", released)
	}

	ids, err := st.ExpireLeases(now)
	if err != nil {
		t.Fatalf("ExpireLeases error = %v", err)
	}
	if len(ids) != 1 || ids[0] != expiring {
		t.Fatalf("ExpireLeases(%d) ids = %v, want [%d] (strict < now only)", now, ids, expiring)
	}

	leases, err := st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases error = %v", err)
	}
	if len(leases) != 2 {
		t.Fatalf("ActiveLeases len = %d, want 2 (boundary + noTTL)", len(leases))
	}
	saw := map[int64]bool{}
	for _, l := range leases {
		saw[l.ID] = true
	}
	if !saw[boundary] || !saw[noTTL] {
		t.Fatalf("ActiveLeases = %v, want boundary(%d) and noTTL(%d) still held", leases, boundary, noTTL)
	}

	// Idempotent at the same clock: the expired lease is out of the held
	// set, nothing new passes the strict boundary at this instant.
	ids2, err := st.ExpireLeases(now)
	if err != nil {
		t.Fatalf("ExpireLeases second pass error = %v", err)
	}
	if len(ids2) != 0 {
		t.Fatalf("ExpireLeases second pass ids = %v, want none (already expired)", ids2)
	}

	// Time advances past the boundary: expires_at == old now is now < now+1,
	// so it expires on the next sweep.
	ids3, err := st.ExpireLeases(now + 1)
	if err != nil {
		t.Fatalf("ExpireLeases(now+1) error = %v", err)
	}
	if len(ids3) != 1 || ids3[0] != boundary {
		t.Fatalf("ExpireLeases(now+1) ids = %v, want [%d] (boundary crossed)", ids3, boundary)
	}

	// The expired lease is no longer held: ReleaseLease (a held-only CAS)
	// must now fail on it.
	if err := st.ReleaseLease(expiring, "released", now+20); err == nil {
		t.Fatalf("ReleaseLease(%d) after expiry error = nil, want lease-not-held", expiring)
	}
}

func iptr64(v int64) *int64 { return &v }
