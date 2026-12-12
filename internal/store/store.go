// Package store implements the gpu-jobd persistence layer (contract C1).
//
// This file (leaf 01-schema-and-migrate) provides the C1 types, the Store
// interface, embedded schema migrations, and Open()/Migrations()/Close().
// The remaining Store methods are implemented by leaf 02-store; until then
// they are stubs returning "not implemented" errors.
package store

import (
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	_ "modernc.org/sqlite" // driver name "sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// ---------------------------------------------------------------- C1 types

type Host struct {
	ID              int64
	Name, SSHTarget string
	SSHPort         int
	Tags            []string
	ProbeIntervalS  int
	State           string // up|unreachable|draining|retired
	LastProbeAt     *int64
}

type Device struct {
	ID                                     int64
	HostID                                 int64
	DeviceKey, ExtID, Kind, Model, Runtime string
	VRAMTotalMB, VRAMFreeMB                *int64 // gpu only
	CPUCores, MemTotalMB                   *int64 // cpu_pool only
	Tags                                   []string
	MaxConcurrent                          int
	Fenced                                 bool
	State                                  string // ok|unknown|error|stale
	LastSeenPidSummary                     string
	ForeignOccupied                        bool   // probe saw foreign compute on this device
	LastProbeAt                            *int64 // unix s UTC of last successful probe; NULL = never probed (migration 004)
}

type Requirements struct {
	GPUs         int
	VRAMEachMB   int64
	MemMB        int64
	CPUs         int
	Tags         []string
	HostPin      string // "" = any host
	AllowForeign bool   `json:"allow_foreign,omitempty"` // opt in to devices with foreign occupancy (wire name per docs/data-model.md migration-002 note)
}

type Job struct {
	ID                    int64
	IdempotencyKey, Queue string
	Req                   Requirements
	Command               []string
	IsShell               bool
	Submitter, Priority   string // low|normal|high
	EstDurationS          *int64
	Signature             string
	NotBefore, DependsOn  *int64 // unix s UTC
	MayPreemptTags        []string
	DeadlineS             *int64
	LastBeatAt            *int64 // progress heartbeat (unix s UTC), watchdog stall input
	StallAfterS           *int64 // stall threshold; NULL = no stall watchdog
	State                 string // queued|admitted|running|done|failed|canceled|preempted|timed_out
	HostID                *int64
	DeviceIDs             []string
	RemotePID             *int
	LogPath               string
	ExitCode              *int
	StartedAt, EndedAt    *int64
	QueuedAt, CreatedAt   int64
}

type Lease struct {
	ID              int64
	Holder          string
	DeviceIDs, Tags []string
	AcquiredAt      int64
	ReleasedAt      *int64
	ExpiresAt       *int64 // TTL; NULL = no expiry. Past -> 'expired' via ExpireLeases
	State           string // held|released|revoked|expired
}

type Event struct {
	ID, Ts                  int64
	Actor, Type, EntityType string
	EntityID                int64
	Detail                  map[string]any
}

type Fence struct {
	ID                          int64
	DeviceIDs                   []string
	Reason, Actor               string
	CreatedAt, Until, ClearedAt *int64
	State                       string // active|cleared
}

// Store is the C1 persistence contract.
type Store interface {
	Close() error
	UpsertHost(h Host) (int64, error)
	GetHost(name string) (*Host, error)
	ListHosts() ([]Host, error)
	SetHostState(name, state string, ts int64) error
	UpsertDevice(d Device) (int64, error)
	ListDevices() ([]Device, error)
	SetDeviceProbe(extID string, vramFreeMB *int64, pidSummary string, ts int64) error
	SetHostDevicesState(hostID int64, state string, ts int64) error
	MarkDevicesProbeStale(hostID int64, now int64) error
	MarkDeviceForeign(extID string, occupied bool, pidSummary string, ts int64) error
	UpdateDeviceConfig(extID string, maxConcurrent int, tags []string) error
	CreateJob(j Job) (int64, error) // idempotency_key hit returns existing id
	GetJob(id int64) (*Job, error)
	ListJobs(state, queue string) ([]Job, error) // "" = wildcard
	QueueFront(queue string) ([]Job, error)      // FIFO: queued_at, id
	Reorder(jobID, position int64, actor string, ts int64) error
	TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error
	CreateLease(l Lease) (int64, error)
	ReleaseLease(id int64, to string, ts int64) error // released|revoked|expired
	ActiveLeases() ([]Lease, error)
	Beat(jobID int64, ts int64) error // record a progress heartbeat
	SetLeaseExpiry(leaseID int64, expiresAt int64) error
	ExpireLeases(now int64) ([]int64, error) // held AND expires_at < now -> expired, returns ids
	SetFence(f Fence) (int64, error)
	ClearFence(id int64, ts int64) error
	ActiveFences() ([]Fence, error)
	ExpireFences(now int64) ([]int64, error) // active AND until < now -> cleared (+fence_cleared event), returns ids
	AddEvent(e Event) error
	EventsFor(entityType string, entityID int64) ([]Event, error)
	AddDurationSample(sig string, durS int64, jobID int64, ts int64) error
	DurationMedian(sig string) (*float64, error)
}

// Open opens (creating if needed) the sqlite database at path, applies any
// pending embedded migrations, and returns the store. ":memory:" is supported.
//
// Issue #94 class B: the API server + ServeLoop goroutines write
// concurrently, so a file-backed database must not surface SQLITE_BUSY (5)
// on first collision. The modernc.org/sqlite driver honours _pragma query
// parameters on EVERY pooled connection it opens (verified empirically by
// TestOpenFileBusyTimeout: PRAGMA busy_timeout returns 5000 on a fresh
// connection and a contended write blocks and then succeeds instead of
// erroring), so file paths get busy_timeout(5000) + WAL through the DSN.
// ":memory:" keeps its single-connection behavior unchanged.
func Open(path string) (Store, error) {
	dsn := path
	if isPlainFilePath(path) {
		dsn = path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %q: %w", path, err)
	}
	if path == ":memory:" {
		// Keep a single pooled connection so the in-memory database survives
		// between calls (each bare :memory: connection is its own database).
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	}
	s := &sqliteStore{db: db}
	if err := s.applyMigrations(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// isPlainFilePath reports whether path is a bare filesystem path that the
// store may decorate with _pragma DSN parameters. URIs ("file:..."),
// in-memory opens, and paths already carrying a query string are left
// exactly as the caller wrote them.
func isPlainFilePath(path string) bool {
	if path == ":memory:" || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		return false
	}
	return path != ""
}

// Migrations returns the embedded migration SQL strings in file order.
func Migrations() []string {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, n := range names {
		b, err := migrationFS.ReadFile("migrations/" + n)
		if err != nil {
			return nil
		}
		out = append(out, string(b))
	}
	return out
}

// sqliteStore is the concrete Store implementation.
type sqliteStore struct {
	db *sql.DB
}

// applyMigrations applies pending migrations, guarded by meta.schema_version
// so an already-migrated file is not touched again (idempotent re-Open).
func (s *sqliteStore) applyMigrations() error {
	migrations := Migrations()
	if len(migrations) == 0 {
		return fmt.Errorf("store: no embedded migrations found")
	}

	applied := 0
	var version string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version)
	if err == nil {
		// Migration i (0-based) records version "%03d" of i+1.
		for i := range migrations {
			want := fmt.Sprintf("%03d", i+1)
			if version >= want {
				applied = i + 1
			}
		}
	} else if err != sql.ErrNoRows {
		// On a fresh database the meta table itself does not exist; that is
		// the expected fresh-DB signal, so treat it as nothing applied. Any
		// other error is fatal.
		if !strings.Contains(err.Error(), "no such table") {
			return fmt.Errorf("store: read schema_version: %w", err)
		}
	}

	for i := applied; i < len(migrations); i++ {
		if _, err := s.db.Exec(migrations[i]); err != nil {
			return fmt.Errorf("store: apply migration %d: %w", i+1, err)
		}
	}
	return nil
}

// Close closes the underlying database.
func (s *sqliteStore) Close() error {
	return s.db.Close()
}

// ------------------------------------------------- (leaf 02-store methods
// live in fleet.go, jobs.go, leases.go, events.go)
