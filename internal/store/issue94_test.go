package store_test

// issue94_store_test.go covers the issue #94 store surfaces (brief E, new
// file only — committed gate assertions untouched):
//   - Open() file DSN carries busy_timeout(5000): a contended write blocks
//     and then succeeds instead of erroring SQLITE_BUSY (empirical proof,
//     class B fix),
//   - migration 004: device.last_probe_at round-trips through
//     UpsertDevice / SetDeviceProbe / MarkDeviceForeign,
//   - SetHostDevicesState / MarkDevicesProbeStale freshness helpers.

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"gpu-jobd/internal/store"
)

// ---------------------------------------------------------------- class B: busy timeout

// TestOpenFileBusyTimeout: two store.Open handles on one file-backed DB.
// A second raw connection holds a write transaction briefly; the store's
// own write must BLOCK (busy_timeout 5000 via the DSN) and then succeed.
// Without the timeout modernc errors SQLITE_BUSY immediately. The elapsed
// floor also proves the store connection actually waited, and the fresh
// WAL journal_mode read proves the DSN pragma applied to pooled conns.
func TestOpenFileBusyTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q) error = %v", path, err)
	}
	defer st.Close()
	if _, err := st.UpsertHost(mkHost("gpu-box-1")); err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}

	// Contender: its OWN connection with busy_timeout 0 (never waits).
	raw, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	defer raw.Close()

	tx, err := raw.Begin()
	if err != nil {
		t.Fatalf("Begin error = %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('hold', '1')`); err != nil {
		tx.Rollback()
		t.Fatalf("contended write error = %v", err)
	}

	// Release the lock shortly after the store write has had time to hit it.
	go func() {
		time.Sleep(250 * time.Millisecond)
		_ = tx.Rollback()
	}()

	start := time.Now()
	id, err := st.CreateJob(mkJob("gpu", "busy-contended", 100))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("CreateJob under transient lock error = %v, want block-then-success (SQLITE_BUSY regression)", err)
	}
	if id <= 0 {
		t.Fatalf("CreateJob id = %d, want > 0", id)
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("CreateJob returned in %v; want it to wait for the lock (busy_timeout not applied?)", elapsed)
	}

	// DSN journal_mode(WAL) applied to a fresh pooled connection: WAL is
	// persistent in the file header, and the store's reopen path must find it.
	db2, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	defer db2.Close()
	var mode string
	if err := db2.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode error = %v", err)
	}
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("journal_mode = %q, want wal (Open must DSN-pragma file paths)", mode)
	}
}

// ---------------------------------------------------------------- migration 004: last_probe_at

func TestDeviceLastProbeAtRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		stamp     *int64
		wantStamp *int64
	}{
		{name: "explicit stamp persists", stamp: int64Ptr(900), wantStamp: int64Ptr(900)},
		{name: "nil stays null", stamp: nil, wantStamp: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)
			hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
			if err != nil {
				t.Fatalf("UpsertHost error = %v", err)
			}
			d := mkDevice(hostID, "gpu0")
			d.LastProbeAt = tt.stamp
			if _, err := st.UpsertDevice(d); err != nil {
				t.Fatalf("UpsertDevice error = %v", err)
			}
			devices, _ := st.ListDevices()
			if len(devices) != 1 {
				t.Fatalf("device count = %d, want 1", len(devices))
			}
			got := devices[0].LastProbeAt
			if (got == nil) != (tt.wantStamp == nil) {
				t.Fatalf("LastProbeAt = %v, want %v", got, tt.wantStamp)
			}
			if got != nil && *got != *tt.wantStamp {
				t.Fatalf("LastProbeAt = %d, want %d", *got, *tt.wantStamp)
			}
		})
	}

	t.Run("blind re-probe keeps stored stamp", func(t *testing.T) {
		st := newTestStore(t)
		hostID, _ := st.UpsertHost(mkHost("gpu-box-1"))
		d := mkDevice(hostID, "gpu0")
		d.LastProbeAt = int64Ptr(500)
		if _, err := st.UpsertDevice(d); err != nil {
			t.Fatalf("UpsertDevice seed error = %v", err)
		}
		reprobe := mkDevice(hostID, "gpu0") // LastProbeAt nil
		reprobe.Model = "RTX 4090"
		if _, err := st.UpsertDevice(reprobe); err != nil {
			t.Fatalf("UpsertDevice reprobe error = %v", err)
		}
		devices, _ := st.ListDevices()
		if devices[0].LastProbeAt == nil || *devices[0].LastProbeAt != 500 {
			t.Fatalf("LastProbeAt = %v after blind reprobe, want 500 preserved", devices[0].LastProbeAt)
		}
	})
}

func TestSetDeviceProbeAndMarkForeignStampProbeAge(t *testing.T) {
	st := newTestStore(t)
	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(hostID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}

	if err := st.SetDeviceProbe("gpu-box-1:gpu0", int64Ptr(1000), "pid 1 x", 900); err != nil {
		t.Fatalf("SetDeviceProbe error = %v", err)
	}
	devices, _ := st.ListDevices()
	if devices[0].LastProbeAt == nil || *devices[0].LastProbeAt != 900 {
		t.Fatalf("LastProbeAt = %v after SetDeviceProbe, want 900", devices[0].LastProbeAt)
	}
	if devices[0].State != "ok" {
		t.Fatalf("State = %q after SetDeviceProbe, want ok", devices[0].State)
	}

	if err := st.MarkDeviceForeign("gpu-box-1:gpu0", true, "pid 2 y", 1200); err != nil {
		t.Fatalf("MarkDeviceForeign error = %v", err)
	}
	devices, _ = st.ListDevices()
	if devices[0].LastProbeAt == nil || *devices[0].LastProbeAt != 1200 {
		t.Fatalf("LastProbeAt = %v after MarkDeviceForeign, want 1200", devices[0].LastProbeAt)
	}
}

// ---------------------------------------------------------------- freshness state helpers

func TestSetHostDevicesState(t *testing.T) {
	st := newTestStore(t)
	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	otherID, err := st.UpsertHost(mkHost("gpu-box-2"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(hostID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(otherID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}
	if err := st.SetDeviceProbe("gpu-box-1:gpu0", int64Ptr(1), "", 5); err != nil {
		t.Fatalf("SetDeviceProbe error = %v", err)
	}

	// Scoped to the one host; legal states accepted (CHECK includes 'stale').
	for _, state := range []string{"unknown", "error", "stale", "ok"} {
		if err := st.SetHostDevicesState(hostID, state, 100); err != nil {
			t.Fatalf("SetHostDevicesState(%q) error = %v", state, err)
		}
		devices, _ := st.ListDevices()
		for _, d := range devices {
			want := state
			if d.HostID == otherID {
				want = "unknown" // untouched: default from mkDevice
			}
			if d.State != want {
				t.Fatalf("device %s state = %q, want %q", d.ExtID, d.State, want)
			}
		}
	}

	// Illegal state rejected without touching rows.
	if err := st.SetHostDevicesState(hostID, "banana", 100); err == nil {
		t.Fatal("SetHostDevicesState(banana) error = nil, want invalid-state error")
	}
	devices, _ := st.ListDevices()
	if devices[0].State != "ok" {
		t.Fatalf("state = %q after rejected call, want untouched ok", devices[0].State)
	}
}

func TestMarkDevicesProbeStale(t *testing.T) {
	st := newTestStore(t)
	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	otherID, err := st.UpsertHost(mkHost("gpu-box-2"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(hostID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}
	if err := st.SetDeviceProbe("gpu-box-1:gpu0", int64Ptr(1), "", 5); err != nil {
		t.Fatalf("SetDeviceProbe error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(otherID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}
	if err := st.SetDeviceProbe("gpu-box-2:gpu0", int64Ptr(1), "", 5); err != nil {
		t.Fatalf("SetDeviceProbe error = %v", err)
	}

	if err := st.MarkDevicesProbeStale(hostID, 100); err != nil {
		t.Fatalf("MarkDevicesProbeStale error = %v", err)
	}
	devices, _ := st.ListDevices()
	for _, d := range devices {
		want := "stale"
		if d.HostID == otherID {
			want = "ok"
		}
		if d.State != want {
			t.Fatalf("device %s state = %q, want %q", d.ExtID, d.State, want)
		}
	}
}

// ---------------------------------------------------------------- migration 004 rebuild

func TestMigration004RebuildsDeviceTable(t *testing.T) {
	// Build a DB at 003 by hand, seed a device row (with an occupancy
	// verdict), then store.Open applies 004: rows and the generated ext_id
	// must survive the rebuild, and 'stale' must be a legal state.
	dir := t.TempDir()
	path := dir + "/jobd.db"

	migs := store.Migrations()
	if len(migs) < 4 {
		t.Fatalf("Migrations() len = %d, want >= 4", len(migs))
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	for _, m := range migs[:3] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("apply migration error = %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO host (name, ssh_target, ssh_port, state, created_at)
		VALUES ('gpu-box-1', 'user@h', 22, 'up', 1)`); err != nil {
		t.Fatalf("seed host error = %v", err)
	}
	if _, err := db.Exec(`INSERT INTO device (host_id, device_key, host_ref, kind, state, foreign_occupied)
		VALUES (1, 'gpu0', 'gpu-box-1', 'gpu', 'ok', 1)`); err != nil {
		t.Fatalf("seed device error = %v", err)
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open (applies 004) error = %v", err)
	}
	defer st.Close()

	devices, err := st.ListDevices()
	if err != nil || len(devices) != 1 {
		t.Fatalf("ListDevices = (%v, %v), want the seeded row to survive the rebuild", devices, err)
	}
	d := devices[0]
	if d.ExtID != "gpu-box-1:gpu0" {
		t.Fatalf("ExtID = %q after rebuild, want the GENERATED column intact", d.ExtID)
	}
	if !d.ForeignOccupied {
		t.Fatal("ForeignOccupied lost across the rebuild")
	}
	if d.LastProbeAt != nil {
		t.Fatalf("LastProbeAt = %v, want null (column added empty)", d.LastProbeAt)
	}
	// 'stale' now passes the CHECK (it did not pre-rebuild).
	if err := st.SetHostDevicesState(d.HostID, "stale", 7); err != nil {
		t.Fatalf("SetHostDevicesState(stale) error = %v, want accepted", err)
	}
}
