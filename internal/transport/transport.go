// Package transport implements the C2 execution seam: launch, poll, log
// read-back, and signal against remote GPU hosts over SSH, plus an
// in-memory Fake used by the scheduler and e2e tests.
//
// See docs/transport.md for command shapes and race rules.
package transport

import (
	"context"
	"time"
)

// HostRef identifies a remote host: a logical broker-side name plus the
// SSH dial target (user@host) and port.
type HostRef struct {
	Name      string
	SSHTarget string
	Port      int
}

// DeviceReport describes one accelerator found by a host probe.
type DeviceReport struct {
	Key         string
	Model       string
	Runtime     string // "cuda" | "rocm"
	VRAMTotalMB *int64
	VRAMFreeMB  *int64
	// Arch is the compute architecture the probe reported directly for
	// this card (ROCm: rocm-smi --showproductname "GFX Version", e.g.
	// "gfx1201"). Empty when the tool did not report one — the
	// scheduler derives a best-effort arch from the model name (brief
	// O capability targeting). CUDA cards carry no probe-reported arch
	// today (nvidia-smi has no such field); sm_xx comes from the model
	// map.
	Arch string
	// UUID is the accelerator's stable hardware UUID when the probe
	// could resolve one (nvidia-smi gpu_uuid). Empty means unknown.
	UUID string
	// ForeignPIDs lists compute processes on this device that the
	// broker does not manage. Optional: nil means occupancy is
	// UNKNOWN for this device, not "no foreign processes" — a host
	// without nvidia-smi compute-apps support reports nil, never an
	// empty-but-trusted slice.
	ForeignPIDs []ForeignProcess
}

// ForeignProcess is one GPU compute process observed on a device that
// the broker did not launch (occupancy visibility for the scheduler).
type ForeignProcess struct {
	PID    int
	Name   string
	VRAMMB int64 // VRAM used in MiB; 0 means unknown/not reported
}

// DeviceInventory is the full probe result for a host.
type DeviceInventory struct {
	Devices    []DeviceReport
	CPUCores   int
	MemTotalMB int64
	// HostForeign holds foreign processes whose owning card could not
	// be attributed by the probe (e.g. rocm-smi --showpids without a
	// card field). They are visible host-wide without lying about
	// which device they occupy. nil means no occupancy data collected.
	HostForeign []ForeignProcess
	// Load1 is the host's 1-minute load average from the latest probe
	// (brief T cpu_pool activity evidence). -1 = the host did not report
	// one (absent /proc/loadavg and no usable vm.loadavg).
	Load1 float64
}

// JobRuntime is the outcome of a Poll. Status is one of
// "running", "exited" (ExitCode set), or "gone" (no marker, PID dead).
type JobRuntime struct {
	Status   string
	ExitCode *int
}

// Transport is the execution seam every backend implements. It is the
// only path by which the broker touches remote hosts.
type Transport interface {
	Probe(ctx context.Context, h HostRef) (DeviceInventory, error)
	Launch(ctx context.Context, h HostRef, cmd, logPath string) (int, error)
	Poll(ctx context.Context, h HostRef, pid int, donePath string) (JobRuntime, error)
	ReadLog(ctx context.Context, h HostRef, logPath string, offset int64) ([]byte, int64, error)
	Signal(ctx context.Context, h HostRef, pid int, sig string) error
}

// GroupKiller is an OPTIONAL capability interface (the Transport contract
// itself is frozen): backends whose Launch puts the job wrapper at the
// head of a dedicated process group can signal that whole group by pgid.
// gpu-jobd's SSH.Launch does exactly this — `setsid nohup bash -c '<cmd>;
// echo exit=$? > <done>'` makes the wrapper pid == pgid — so grandchildren
// that outlive the wrapper (daemonized servers, orphaned workers) stay in
// a group the scheduler can sweep after the job exits. Callers discover
// the capability with a type assertion; transports that do not implement
// it simply never offer group cleanup.
type GroupKiller interface {
	KillGroup(ctx context.Context, h HostRef, pgid int, sig string) error
}

// Config tunes SSH connections. Zero values get defaults applied by
// NewSSH: ConnectTimeout 10s, StrictHostKey false.
type Config struct {
	KnownHosts     string
	StrictHostKey  bool
	ConnectTimeout time.Duration
}

// ErrProbeNotImplemented is returned by SSH.Probe and the probe parser
// stubs until the probe-parsing leaf (02-probes.md) lands in this package.
var ErrProbeNotImplemented = errString("transport: probe not implemented")

// Compile-time contract checks (C2).
var (
	_ Transport   = (*SSH)(nil)
	_ Transport   = (*Fake)(nil)
	_ GroupKiller = (*SSH)(nil)
	_ GroupKiller = (*Fake)(nil)
)

// errString is a tiny constant-error type.
type errString string

func (e errString) Error() string { return string(e) }
