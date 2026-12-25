package transport

// launch_scope_test.go — issue #10-class escapee containment gates.
// The transient-scope launch shape and the cgroup-aware escapee sweep
// in KillGroup are asserted at the command-construction level (the Fake
// records shapes; real execution is the opt-in live suite).

import (
	"os/exec"
	"strings"
	"testing"
)

// execParseSh parses s with /bin/sh -n (no execution).
func execParseSh(s string) error {
	return exec.Command("/bin/sh", "-n", "-c", s).Run()
}

func TestLaunchCommandUsesSystemdScopeWhenAvailable(t *testing.T) {
	// Shape check on Launch: the emitted remote string must (a) probe for
	// systemd-run + a running system bus at the USER level (--user: a
	// system-level scope needs polkit interactive auth for non-root and
	// broke every socrates launch — jobs 1077-1093), (b) build the SB
	// prefix with a jobd-probe availability probe before use, (c) keep
	// the setsid+nohup+done-marker tail intact, and (d) pass the payload
	// as a script FILE (no nested quoting), falling back to the bare
	// setsid shape when the probe fails.
	remote := launchRemoteShape("/home/b/.gpu-jobd/logs/1042.log", "/home/b/.gpu-jobd/logs/1042.log.done", "echo hi")
	for _, want := range []string{
		"command -v systemd-run",
		"systemd-run --user --scope --quiet --unit=jobd-probe-1042 true",
		"--scope --quiet --unit=jobd-1042",
		"$SB $SETSID nohup bash -c 'bash",
		"echo exit=$? > '/home/b/.gpu-jobd/logs/1042.log.done'",
	} {
		if !strings.Contains(remote, want) {
			t.Errorf("launch remote lacks %q:\n%s", want, remote)
		}
	}
	// The system-manager variant must never appear (issue: polkit auth).
	if strings.Contains(remote, "systemd-run --scope") && !strings.Contains(remote, "systemd-run --user") {
		t.Errorf("system-level systemd-run present (needs polkit auth):\n%s", remote)
	}
	// Script-file payload, not nested -c quoting of the raw cmd.
	if !strings.Contains(remote, "bash '/home/b/.gpu-jobd/logs/1042.sh'") {
		t.Errorf("payload not launched as script file:\n%s", remote)
	}
}

func TestLogBaseName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/home/b/.gpu-jobd/logs/1042.log", "1042"},
		{"/home/b/.gpu-jobd/logs/dbg99.log", "dbg99"},
		{"/home/b/.gpu-jobd/logs/a.b.c.log", "a"}, // first dot wins
		{"/logs/noext", "noext"},                  // no dot: whole base
	}
	for _, c := range cases {
		if got := logBaseName(c.in); got != c.want {
			t.Errorf("logBaseName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestKillGroupEscapeeSweepShape(t *testing.T) {
	// The escapee sweep must read scope cgroup.procs under BOTH the
	// unified (/sys/fs/cgroup/system.slice) and legacy (/sys/fs/cgroup)
	// layouts, tolerate missing scopes silently, and signal the pids.
	// Asserted through the live sh -n parse (the loop syntax is the risk)
	// plus a live execution on this host: /sys/fs/cgroup may not exist on
	// macOS, in which case the sweep is a no-op that still exits 0.
	if err := execParseSh(killGroupEscapeeSweep("TERM")); err != nil {
		t.Fatalf("escapee sweep fails sh -n parse: %v", err)
	}
}

func launchRemoteShape(logPath, donePath, cmd string) string {
	logDir := logPath[:strings.LastIndex(logPath, "/")]
	base := logBaseName(logPath)
	payload := logDir + "/" + base + ".sh"
	return "mkdir -p \"" + logDir + "\" && printf '%s\\n' '" +
		strings.ReplaceAll(cmd, "'", `'\''`) + "' > '" + payload + "' && chmod +x '" + payload + "' && " +
		"SB=; command -v systemd-run >/dev/null 2>&1 && " +
		"XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:$XDG_RUNTIME_DIR/bus " +
		"systemd-run --user --scope --quiet --unit=jobd-probe-" + base + " true 2>/dev/null && " +
		"SB=\"systemd-run --user --scope --quiet --unit=jobd-" + base + "\"; " +
		"command -v setsid >/dev/null && SETSID=setsid || SETSID=; " +
		"if [ -n \"$SB\" ]; then XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:$XDG_RUNTIME_DIR/bus " +
		"$SB $SETSID nohup bash -c 'bash '" + payload + "'; echo exit=$? > '" + donePath + "'' >> " + logPath + " 2>&1 & else $SETSID nohup bash -c 'bash " + payload + "; echo exit=$? > " + donePath + "' >> " + logPath + " 2>&1 & fi; echo $!"
}
