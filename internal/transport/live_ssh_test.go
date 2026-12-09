package transport_test

// Live SSH gate (T4 / F5). Skipped by default; opt in with:
//
//	GPUJOBD_LIVE_SSH=1 GPUJOBD_LIVE_SSH_HOST=user@host go test ./internal/transport/ -run TestLiveSSH -v
//
// Exercises NewSSH + real Probe / Launch / Poll against a reachable host.

import (
	"context"
	"os"
	"testing"
	"time"

	"gpu-jobd/internal/transport"
)

func liveSSHEnabled(t *testing.T) (transport.HostRef, transport.Config) {
	t.Helper()
	if os.Getenv("GPUJOBD_LIVE_SSH") != "1" {
		t.Skip("GPUJOBD_LIVE_SSH != 1; skipping live SSH test")
	}
	host := os.Getenv("GPUJOBD_LIVE_SSH_HOST")
	if host == "" {
		t.Fatal("GPUJOBD_LIVE_SSH=1 but GPUJOBD_LIVE_SSH_HOST is empty")
	}
	h := transport.HostRef{Name: "live", SSHTarget: host, Port: 22}
	cfg := transport.Config{
		StrictHostKey:  true,
		ConnectTimeout: 10 * time.Second,
	}
	return h, cfg
}

func TestLiveSSHProbe(t *testing.T) {
	h, cfg := liveSSHEnabled(t)
	tp, err := transport.NewSSH(cfg)
	if err != nil {
		t.Fatalf("NewSSH: %v", err)
	}
	inv, err := tp.Probe(context.Background(), h)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if inv.CPUCores <= 0 || inv.MemTotalMB <= 0 {
		t.Fatalf("Probe: CPUCores=%d MemTotalMB=%d; want positive values", inv.CPUCores, inv.MemTotalMB)
	}
}

func TestLiveSSHLaunchPoll(t *testing.T) {
	h, cfg := liveSSHEnabled(t)
	tp, err := transport.NewSSH(cfg)
	if err != nil {
		t.Fatalf("NewSSH: %v", err)
	}
	ctx := context.Background()

	logPath := "~/.gpu-jobd/logs/live-test.log"
	donePath := logPath + ".done"
	pid, err := tp.Launch(ctx, h, "echo hi", logPath)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if pid <= 0 {
		t.Fatalf("Launch: pid = %d, want > 0", pid)
	}

	// Wait for the done marker (echo hi exits immediately) with a bounded deadline.
	deadline := time.Now().Add(15 * time.Second)
	var rt transport.JobRuntime
	for {
		rt, err = tp.Poll(ctx, h, pid, donePath)
		if err != nil {
			t.Fatalf("Poll: %v", err)
		}
		if rt.Status == "exited" || rt.Status == "gone" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Poll: job %d still Status %q after 15s", pid, rt.Status)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if rt.Status != "exited" || rt.ExitCode == nil || *rt.ExitCode != 0 {
		t.Fatalf("Poll final: Status=%q ExitCode=%v; want exited/0", rt.Status, rt.ExitCode)
	}
}
