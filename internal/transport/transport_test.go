package transport_test

import (
	"context"
	"testing"

	"gpu-jobd/internal/transport"
)

// Compile-time: *Fake must satisfy the Transport contract (C2).
var _ transport.Transport = (*transport.Fake)(nil)

func newTestHost() transport.HostRef {
	return transport.HostRef{Name: "h1", SSHTarget: "gpu@10.0.0.5", Port: 22}
}

// T1 / F5: Fake lifecycle - Launch returns increasing pids; Finish(pid, code)
// makes Poll report Status "exited" with that ExitCode.
func TestFakeLaunchFinishLifecycle(t *testing.T) {
	f := transport.NewFake()
	ctx := context.Background()
	h := newTestHost()

	pid1, err := f.Launch(ctx, h, "train.sh --epochs 3", "~/.gpu-jobd/logs/j1.log")
	if err != nil {
		t.Fatalf("Launch #1: unexpected error: %v", err)
	}
	if pid1 <= 0 {
		t.Fatalf("Launch #1: pid = %d, want > 0", pid1)
	}

	pid2, err := f.Launch(ctx, h, "eval.sh", "~/.gpu-jobd/logs/j2.log")
	if err != nil {
		t.Fatalf("Launch #2: unexpected error: %v", err)
	}
	if pid2 <= pid1 {
		t.Fatalf("Launch pids not increasing: first=%d second=%d", pid1, pid2)
	}

	rt, err := f.Poll(ctx, h, pid1, "~/.gpu-jobd/logs/j1.done")
	if err != nil {
		t.Fatalf("Poll before Finish: unexpected error: %v", err)
	}
	if rt.Status != "running" {
		t.Fatalf("Poll before Finish: Status = %q, want %q", rt.Status, "running")
	}

	f.Finish(pid1, 7)

	rt, err = f.Poll(ctx, h, pid1, "~/.gpu-jobd/logs/j1.done")
	if err != nil {
		t.Fatalf("Poll after Finish: unexpected error: %v", err)
	}
	if rt.Status != "exited" {
		t.Fatalf("Poll after Finish: Status = %q, want %q", rt.Status, "exited")
	}
	if rt.ExitCode == nil {
		t.Fatalf("Poll after Finish: ExitCode is nil, want 7")
	}
	if *rt.ExitCode != 7 {
		t.Fatalf("Poll after Finish: ExitCode = %d, want 7", *rt.ExitCode)
	}
}

// T1 / F5: Launched(host) records the commands launched on that host.
func TestFakeLaunchedRecordsCommands(t *testing.T) {
	f := transport.NewFake()
	ctx := context.Background()
	h1 := newTestHost()
	h2 := transport.HostRef{Name: "h2", SSHTarget: "gpu@10.0.0.6", Port: 22}

	f.Launch(ctx, h1, "train.sh --epochs 3", "~/.gpu-jobd/logs/j1.log")
	f.Launch(ctx, h2, "eval.sh", "~/.gpu-jobd/logs/j2.log")
	f.Launch(ctx, h1, "preprocess.sh", "~/.gpu-jobd/logs/j3.log")

	got := f.Launched("h1")
	if len(got) != 2 {
		t.Fatalf("Launched(h1) = %v (%d cmds), want 2 commands", got, len(got))
	}
	if got[0] != "train.sh --epochs 3" || got[1] != "preprocess.sh" {
		t.Fatalf("Launched(h1) = %v, want recorded launch order [train, preprocess]", got)
	}

	got2 := f.Launched("h2")
	if len(got2) != 1 || got2[0] != "eval.sh" {
		t.Fatalf("Launched(h2) = %v, want [eval.sh]", got2)
	}
}

// T1 / F5: SetProbe feeds Probe with scripted inventory or error.
func TestFakeSetProbeFeedsProbe(t *testing.T) {
	f := transport.NewFake()
	ctx := context.Background()
	h := newTestHost()

	total := int64(32768)
	free := int64(30000)
	want := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "0", Model: "Tesla V100-SXM2", Runtime: "cuda", VRAMTotalMB: &total, VRAMFreeMB: &free},
		},
		CPUCores:   24,
		MemTotalMB: 65536,
	}
	f.SetProbe("h1", want, nil)

	got, err := f.Probe(ctx, h)
	if err != nil {
		t.Fatalf("Probe: unexpected error: %v", err)
	}
	if len(got.Devices) != 1 {
		t.Fatalf("Probe: len(Devices) = %d, want 1", len(got.Devices))
	}
	d := got.Devices[0]
	if d.Key != "0" || d.Model != "Tesla V100-SXM2" || d.Runtime != "cuda" {
		t.Fatalf("Probe: DeviceReport = %+v, want Key 0 / V100 / cuda", d)
	}
	if d.VRAMTotalMB == nil || *d.VRAMTotalMB != 32768 || d.VRAMFreeMB == nil || *d.VRAMFreeMB != 30000 {
		t.Fatalf("Probe: VRAM = %+v/%+v, want 32768/30000", d.VRAMTotalMB, d.VRAMFreeMB)
	}
	if got.CPUCores != 24 || got.MemTotalMB != 65536 {
		t.Fatalf("Probe: CPUCores/MemTotalMB = %d/%d, want 24/65536", got.CPUCores, got.MemTotalMB)
	}

	// A scripted probe error must surface from Probe.
	wantErr := errProbeScripted
	f.SetProbe("h1", transport.DeviceInventory{}, wantErr)
	if _, err := f.Probe(ctx, h); err == nil {
		t.Fatalf("Probe with scripted error: err = nil, want error")
	}
}

var errProbeScripted = errorString("probe failure scripted by SetProbe")

type errorString string

func (e errorString) Error() string { return string(e) }

// T2 / F5: FailSignals(host) makes Signal record instead of executing;
// Signal returns no error and Launch state is unaffected.
func TestSignalRecordedNotExecuted(t *testing.T) {
	f := transport.NewFake()
	ctx := context.Background()
	h := newTestHost()

	f.FailSignals("h1")
	pid, err := f.Launch(ctx, h, "train.sh", "~/.gpu-jobd/logs/j1.log")
	if err != nil {
		t.Fatalf("Launch: unexpected error: %v", err)
	}

	for _, sig := range []string{"TERM", "KILL", "USR1"} {
		if err := f.Signal(ctx, h, pid, sig); err != nil {
			t.Fatalf("Signal(%s): unexpected error: %v", sig, err)
		}
	}

	rt, err := f.Poll(ctx, h, pid, "~/.gpu-jobd/logs/j1.done")
	if err != nil {
		t.Fatalf("Poll: unexpected error: %v", err)
	}
	if rt.Status != "running" {
		t.Fatalf("Poll after signals: Status = %q, want %q (signals recorded, not executed)", rt.Status, "running")
	}
}

// T2 / F5: ReadLog returns bytes plus the new offset for incremental reads.
func TestReadLogReturnsBytesAndOffset(t *testing.T) {
	f := transport.NewFake()
	ctx := context.Background()
	h := newTestHost()

	logPath := "~/.gpu-jobd/logs/j1.log"
	if _, err := f.Launch(ctx, h, "echo hi", logPath); err != nil {
		t.Fatalf("Launch: unexpected error: %v", err)
	}

	data, newOff, err := f.ReadLog(ctx, h, logPath, 0)
	if err != nil {
		t.Fatalf("ReadLog(offset 0): unexpected error: %v", err)
	}
	if newOff < 0 {
		t.Fatalf("ReadLog: newOff = %d, want >= 0", newOff)
	}
	if newOff < int64(len(data)) {
		t.Fatalf("ReadLog: newOff = %d shorter than %d bytes returned", newOff, len(data))
	}

	// An incremental read from a positive offset must also return bytes + offset.
	_, newOff2, err := f.ReadLog(ctx, h, logPath, newOff)
	if err != nil {
		t.Fatalf("ReadLog(offset %d): unexpected error: %v", newOff, err)
	}
	if newOff2 < newOff {
		t.Fatalf("ReadLog: offset went backwards: %d -> %d", newOff, newOff2)
	}
}
