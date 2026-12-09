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
	State                                  string // ok|unknown|error
	LastSeenPidSummary                     string
}

type Requirements struct {
	GPUs       int
	VRAMEachMB int64
	MemMB      int64
	CPUs       int
	Tags       []string
	HostPin    string // "" = any host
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
	CreateJob(j Job) (int64, error) // idempotency_key hit returns existing id
	GetJob(id int64) (*Job, error)
	ListJobs(state, queue string) ([]Job, error) // "" = wildcard
	QueueFront(queue string) ([]Job, error)      // FIFO: queued_at, id
	Reorder(jobID, position int64, actor string, ts int64) error
	TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error
	CreateLease(l Lease) (int64, error)
	ReleaseLease(id int64, to string, ts int64) error // released|revoked|expired
	ActiveLeases() ([]Lease, error)
	SetFence(f Fence) (int64, error)
	ClearFence(id int64, ts int64) error
	ActiveFences() ([]Fence, error)
	AddEvent(e Event) error
	EventsFor(entityType string, entityID int64) ([]Event, error)
	AddDurationSample(sig string, durS int64, jobID int64, ts int64) error
	DurationMedian(sig string) (*float64, error)
}

// Open opens (creating if needed) the sqlite database at path, applies any
// pending embedded migrations, and returns the store. ":memory:" is supported.
func Open(path string) (Store, error) {
	db, err := sql.Open("sqlite", path)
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

// ------------------------------------------------- stubs (leaf 02-store)

func notImplemented(op string) error { return fmt.Errorf("store: %s not implemented", op) }

func (s *sqliteStore) UpsertHost(h Host) (int64, error) { return 0, notImplemented("UpsertHost") }
func (s *sqliteStore) GetHost(name string) (*Host, error) {
	return nil, notImplemented("GetHost")
}
func (s *sqliteStore) ListHosts() ([]Host, error) { return nil, notImplemented("ListHosts") }
func (s *sqliteStore) SetHostState(name, state string, ts int64) error {
	return notImplemented("SetHostState")
}
func (s *sqliteStore) UpsertDevice(d Device) (int64, error) { return 0, notImplemented("UpsertDevice") }
func (s *sqliteStore) ListDevices() ([]Device, error)       { return nil, notImplemented("ListDevices") }
func (s *sqliteStore) SetDeviceProbe(extID string, vramFreeMB *int64, pidSummary string, ts int64) error {
	return notImplemented("SetDeviceProbe")
}
func (s *sqliteStore) CreateJob(j Job) (int64, error) { return 0, notImplemented("CreateJob") }
func (s *sqliteStore) GetJob(id int64) (*Job, error)  { return nil, notImplemented("GetJob") }
func (s *sqliteStore) ListJobs(state, queue string) ([]Job, error) {
	return nil, notImplemented("ListJobs")
}
func (s *sqliteStore) QueueFront(queue string) ([]Job, error) {
	return nil, notImplemented("QueueFront")
}
func (s *sqliteStore) Reorder(jobID, position int64, actor string, ts int64) error {
	return notImplemented("Reorder")
}
func (s *sqliteStore) TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error {
	return notImplemented("TransitionJob")
}
func (s *sqliteStore) CreateLease(l Lease) (int64, error) { return 0, notImplemented("CreateLease") }
func (s *sqliteStore) ReleaseLease(id int64, to string, ts int64) error {
	return notImplemented("ReleaseLease")
}
func (s *sqliteStore) ActiveLeases() ([]Lease, error)  { return nil, notImplemented("ActiveLeases") }
func (s *sqliteStore) SetFence(f Fence) (int64, error) { return 0, notImplemented("SetFence") }
func (s *sqliteStore) ClearFence(id int64, ts int64) error {
	return notImplemented("ClearFence")
}
func (s *sqliteStore) ActiveFences() ([]Fence, error) { return nil, notImplemented("ActiveFences") }
func (s *sqliteStore) AddEvent(e Event) error         { return notImplemented("AddEvent") }
func (s *sqliteStore) EventsFor(entityType string, entityID int64) ([]Event, error) {
	return nil, notImplemented("EventsFor")
}
func (s *sqliteStore) AddDurationSample(sig string, durS int64, jobID int64, ts int64) error {
	return notImplemented("AddDurationSample")
}
func (s *sqliteStore) DurationMedian(sig string) (*float64, error) {
	return nil, notImplemented("DurationMedian")
}
