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
}

// DeviceInventory is the full probe result for a host.
type DeviceInventory struct {
	Devices    []DeviceReport
	CPUCores   int
	MemTotalMB int64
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
	_ Transport = (*SSH)(nil)
	_ Transport = (*Fake)(nil)
)

// errString is a tiny constant-error type.
type errString string

func (e errString) Error() string { return string(e) }
