package store_test

// lease_activity_store_test.go covers brief T (migration 008): the
// last_activity_at column + CreateLease stamping + TouchLease round-trip,
// and host load1/last_load_at persistence via SetHostLoad.

import (
	"database/sql"
	"testing"

	"gpu-jobd/internal/store"
)

// TestMigration008Columns: a fresh Open lands schema_version 008 and both
// new tables carry their brief-T columns.
func TestMigration008Columns(t *testing.T) {
	st := newTestStore(t)
	id, err := st.CreateLease(store.Lease{
		Holder:     "agent-1",
		DeviceIDs:  []string{"gpu-box-1:gpu0"},
		AcquiredAt: 100,
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	leases, err := st.ActiveLeases()
	if err != nil || len(leases) != 1 {
		t.Fatalf("ActiveLeases = (%v, %v), want 1 lease", leases, err)
	}
	l := leases[0]
	if l.LastActivityAt == nil || *l.LastActivityAt != 100 {
		t.Fatalf("last_activity_at = %v, want stamp at acquired_at=100", l.LastActivityAt)
	}
	if l.ID != id {
		t.Fatalf("lease id = %d, want %d", l.ID, id)
	}
}

// TestTouchLease: the keepalive stamp round-trips through every lease
// reader (ActiveLeases and ListLeases share the scan).
func TestTouchLease(t *testing.T) {
	st := newTestStore(t)
	id, err := st.CreateLease(store.Lease{
		Holder:     "agent-1",
		DeviceIDs:  []string{"gpu-box-1:gpu0"},
		AcquiredAt: 100,
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	if err := st.TouchLease(id, 250); err != nil {
		t.Fatalf("TouchLease error = %v", err)
	}
	leases, err := st.ActiveLeases()
	if err != nil || len(leases) != 1 {
		t.Fatalf("ActiveLeases = (%v, %v), want 1", leases, err)
	}
	if got := leases[0].LastActivityAt; got == nil || *got != 250 {
		t.Fatalf("last_activity_at after touch = %v, want 250", got)
	}
	all, err := st.ListLeases("")
	if err != nil || len(all) != 1 {
		t.Fatalf("ListLeases = (%v, %v), want 1", all, err)
	}
	if got := all[0].LastActivityAt; got == nil || *got != 250 {
		t.Fatalf("ListLeases last_activity_at = %v, want 250", got)
	}
}

// TestTouchLeaseUnknownId: an unknown lease id is an error, not a silent
// no-op (matches SetLeaseExpiry semantics).
func TestTouchLeaseUnknownId(t *testing.T) {
	st := newTestStore(t)
	if err := st.TouchLease(9999, 10); err == nil {
		t.Fatal("TouchLease(unknown) error = nil, want error")
	}
}

// TestCreateLeaseActivityRoundTrip: an explicit LastActivityAt on the
// incoming struct survives the insert (historical rows re-created by the
// sweep path must not be silently re-stamped).
func TestCreateLeaseActivityRoundTrip(t *testing.T) {
	st := newTestStore(t)
	id, err := st.CreateLease(store.Lease{
		Holder:         "agent-1",
		DeviceIDs:      []string{"gpu-box-1:gpu0"},
		AcquiredAt:     100,
		LastActivityAt: int64Ptr(80),
		State:          "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	leases, err := st.ActiveLeases()
	if err != nil || len(leases) != 1 {
		t.Fatalf("ActiveLeases = (%v, %v), want 1", leases, err)
	}
	if got := leases[0].LastActivityAt; got == nil || *got != 80 {
		t.Fatalf("last_activity_at = %v, want 80 (explicit value preserved)", got)
	}
	_ = id
}

// TestSetHostLoad: the probe load1 lands on the host row and round-trips
// through GetHost/ListHosts; a negative load clears the stamp.
func TestSetHostLoad(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.UpsertHost(store.Host{
		Name: "h-load", SSHTarget: "user@h-load", SSHPort: 22, State: "up",
	}); err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	h, err := st.GetHost("h-load")
	if err != nil || h == nil {
		t.Fatalf("GetHost = (%v, %v), want row", h, err)
	}
	if h.Load1 != nil || h.LastLoadAt != nil {
		t.Fatalf("fresh host load = (%v, %v), want (nil, nil)", h.Load1, h.LastLoadAt)
	}
	if err := st.SetHostLoad("h-load", 3.25, 500); err != nil {
		t.Fatalf("SetHostLoad error = %v", err)
	}
	hosts, err := st.ListHosts()
	if err != nil || len(hosts) != 1 {
		t.Fatalf("ListHosts = (%v, %v), want 1", hosts, err)
	}
	if hosts[0].Load1 == nil || *hosts[0].Load1 != 3.25 {
		t.Fatalf("load1 = %v, want 3.25", hosts[0].Load1)
	}
	if hosts[0].LastLoadAt == nil || *hosts[0].LastLoadAt != 500 {
		t.Fatalf("last_load_at = %v, want 500", hosts[0].LastLoadAt)
	}
	// Negative = probe did not report a load: clear the stored verdict.
	if err := st.SetHostLoad("h-load", -1, 600); err != nil {
		t.Fatalf("SetHostLoad(-1) error = %v", err)
	}
	h, err = st.GetHost("h-load")
	if err != nil || h == nil {
		t.Fatalf("GetHost = (%v, %v), want row", h, err)
	}
	if h.Load1 != nil || h.LastLoadAt != nil {
		t.Fatalf("after clear load = (%v, %v), want (nil, nil)", h.Load1, h.LastLoadAt)
	}
	// Unknown host -> error.
	if err := st.SetHostLoad("nope", 1, 1); err == nil {
		t.Fatal("SetHostLoad(unknown) error = nil, want error")
	}
}

// TestMigration008UpgradeKeepsRows: a DB built at 007 opens cleanly at
// 008: lease/host rows survive with the new columns NULL/default.
func TestMigration008UpgradeKeepsRows(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/jobd.db"
	migs := store.Migrations()
	if len(migs) < 8 {
		t.Fatalf("Migrations() len = %d, want >= 8", len(migs))
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	for _, m := range migs[:7] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("apply migration error = %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO host (name, ssh_target, ssh_port, probe_interval_s, state, created_at)
		VALUES ('old-host', 'u@old', 22, 60, 'up', 10)`); err != nil {
		t.Fatalf("seed host error = %v", err)
	}
	if _, err := db.Exec(`INSERT INTO lease (holder, device_ids, acquired_at, state)
		VALUES ('legacy', '["gpu-box-1:gpu0"]', 10, 'held')`); err != nil {
		t.Fatalf("seed lease error = %v", err)
	}
	if _, err := db.Exec(`SELECT last_activity_at FROM lease`); err == nil {
		db.Close()
		t.Fatal("last_activity_at exists before migration 008")
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open (applies 008) error = %v", err)
	}
	defer st.Close()

	leases, err := st.ActiveLeases()
	if err != nil || len(leases) != 1 {
		t.Fatalf("ActiveLeases = (%v, %v), want the seeded row to survive", leases, err)
	}
	if leases[0].LastActivityAt != nil {
		t.Fatalf("legacy lease last_activity_at = %v, want NULL", leases[0].LastActivityAt)
	}
	hosts, err := st.ListHosts()
	if err != nil || len(hosts) != 1 {
		t.Fatalf("ListHosts = (%v, %v), want the seeded host to survive", hosts, err)
	}
	if hosts[0].Load1 != nil || hosts[0].LastLoadAt != nil {
		t.Fatalf("legacy host load columns = (%v, %v), want NULL", hosts[0].Load1, hosts[0].LastLoadAt)
	}
}
