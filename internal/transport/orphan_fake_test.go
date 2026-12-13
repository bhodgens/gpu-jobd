package transport_test

// orphan_fake_test.go covers the optional GroupKiller capability on the
// Fake transport (brief I): Fake must satisfy the interface, record every
// KillGroup call in delivery order, and expose them through the
// KillGroups()/KillGroupCalls() test seams.

import (
	"context"
	"testing"

	"gpu-jobd/internal/transport"
)

// Compile-time capability pins: the real transports advertise GroupKiller.
var (
	_ transport.GroupKiller = (*transport.Fake)(nil)
	_ transport.GroupKiller = (*transport.SSH)(nil)
	// Fake stays a full Transport alongside the new capability.
	_ transport.Transport = (*transport.Fake)(nil)
)

func TestFakeGroupKillerRecordsCalls(t *testing.T) {
	tp := transport.NewFake()
	ctx := context.Background()
	h1 := transport.HostRef{Name: "h1", SSHTarget: "agent@h1", Port: 22}
	h2 := transport.HostRef{Name: "h2", SSHTarget: "agent@h2", Port: 22}

	// Fresh fake records nothing.
	if got := tp.KillGroups(); len(got) != 0 {
		t.Fatalf("KillGroups() on fresh Fake = %v, want empty", got)
	}

	// TERM then a cross-host KILL: order and identity are preserved.
	if err := tp.KillGroup(ctx, h1, 4242, "TERM"); err != nil {
		t.Fatalf("KillGroup(TERM) error = %v", err)
	}
	if err := tp.KillGroup(ctx, h2, 99, "KILL"); err != nil {
		t.Fatalf("KillGroup(KILL) error = %v", err)
	}
	if err := tp.KillGroup(ctx, h1, 4242, "KILL"); err != nil {
		t.Fatalf("KillGroup(escalation) error = %v", err)
	}

	if got, want := tp.KillGroups(), []string{"TERM", "KILL", "KILL"}; !eqStrSlice(got, want) {
		t.Fatalf("KillGroups() = %v, want %v", got, want)
	}

	calls := tp.KillGroupCalls()
	if len(calls) != 3 {
		t.Fatalf("KillGroupCalls() len = %d, want 3", len(calls))
	}
	for i, want := range []struct {
		host string
		pgid int
		sig  string
	}{
		{"h1", 4242, "TERM"},
		{"h2", 99, "KILL"},
		{"h1", 4242, "KILL"},
	} {
		c := calls[i]
		if c["host"] != want.host || c["pgid"] != want.pgid || c["sig"] != want.sig {
			t.Fatalf("calls[%d] = %v, want {host:%s pgid:%d sig:%s}", i, c, want.host, want.pgid, want.sig)
		}
	}

	// Returned slices are copies: mutating them must not corrupt state.
	tp.KillGroups()[0] = "TAMPERED"
	if got := tp.KillGroups(); got[0] != "TERM" {
		t.Fatalf("KillGroups() mutable aliasing: after tamper got[0] = %q, want TERM", got[0])
	}
}

func eqStrSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
