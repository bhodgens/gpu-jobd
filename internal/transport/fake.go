package transport

import (
	"context"
	"sort"
	"sync"
)

// Fake is an in-memory Transport with no network I/O. It is scriptable
// via test seams and is used by the scheduler tests and the e2e suite.
type Fake struct {
	mu sync.Mutex

	nextPID  int
	commands map[int]fakeJob // pid -> job
	byHost   map[string][]int

	probes      map[string]probeScript
	failSignals map[string]bool

	// groupKills records every KillGroup call in delivery order
	// (orphan-cleanup escalations are asserted through KillGroups()).
	groupKills []groupKillCall
}

type fakeJob struct {
	host     string
	cmd      string
	logPath  string
	finished bool
	exitCode int
}

// groupKillCall is one recorded KillGroup invocation.
type groupKillCall struct {
	Host string
	PGID int
	Sig  string
}

type probeScript struct {
	inv DeviceInventory
	err error
}

// NewFake returns an empty, fully in-memory transport.
func NewFake() *Fake {
	return &Fake{
		commands:    make(map[int]fakeJob),
		byHost:      make(map[string][]int),
		probes:      make(map[string]probeScript),
		failSignals: make(map[string]bool),
	}
}

// Probe returns the scripted inventory for h.Name, or an empty inventory
// when nothing was scripted via SetProbe.
func (f *Fake) Probe(_ context.Context, h HostRef) (DeviceInventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.probes[h.Name]; ok {
		return s.inv, s.err
	}
	return DeviceInventory{}, nil
}

// SetProbe scripts the probe result for the named host.
func (f *Fake) SetProbe(name string, inv DeviceInventory, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes[name] = probeScript{inv: inv, err: err}
}

// Launch records the command, assigns an increasing pid, and returns it.
// Nothing executes.
func (f *Fake) Launch(_ context.Context, h HostRef, cmd, logPath string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPID++
	pid := f.nextPID
	f.commands[pid] = fakeJob{host: h.Name, cmd: cmd, logPath: logPath}
	f.byHost[h.Name] = append(f.byHost[h.Name], pid)
	return pid, nil
}

// Poll reports running until Finish(pid, code) is called; after Finish it
// reports exited with that exit code. An unknown pid reports gone.
func (f *Fake) Poll(_ context.Context, _ HostRef, pid int, _ string) (JobRuntime, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	job, ok := f.commands[pid]
	if !ok {
		return JobRuntime{Status: "gone"}, nil
	}
	if job.finished {
		code := job.exitCode
		return JobRuntime{Status: "exited", ExitCode: &code}, nil
	}
	return JobRuntime{Status: "running"}, nil
}

// ReadLog returns the bytes appended to the log after offset. Nothing
// writes to fake logs, so it returns empty data; the offset is echoed
// back unchanged.
func (f *Fake) ReadLog(_ context.Context, _ HostRef, _ string, offset int64) ([]byte, int64, error) {
	return []byte{}, offset, nil
}

// Signal records the signal against the pid. If FailSignals was enabled
// for the host, Signal still returns nil but takes no effect on job state
// (matching the gate: signals are recorded, not executed).
func (f *Fake) Signal(_ context.Context, h HostRef, pid int, sig string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSignals[h.Name] {
		return nil
	}
	// Without FailSignals, delivering a signal terminates the job.
	if job, ok := f.commands[pid]; ok && !job.finished {
		job.finished = true
		job.exitCode = signalExitCode(sig)
		f.commands[pid] = job
	}
	return nil
}

// FailSignals makes Signal a no-op recording seam for the named host:
// calls succeed but never change job state.
func (f *Fake) FailSignals(host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSignals[host] = true
}

// Finish completes the job identified by pid with the given exit code.
func (f *Fake) Finish(pid int, exitCode int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if job, ok := f.commands[pid]; ok {
		job.finished = true
		job.exitCode = exitCode
		f.commands[pid] = job
	}
}

// KillGroup records a group-signal request against (host, pgid) — the
// Fake's GroupKiller seam. Signals are recorded, never executed: a fake
// process group cannot die twice.
func (f *Fake) KillGroup(_ context.Context, h HostRef, pgid int, sig string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupKills = append(f.groupKills, groupKillCall{Host: h.Name, PGID: pgid, Sig: sig})
	return nil
}

// KillGroups returns the recorded KillGroup signals in delivery order
// (e.g. ["TERM", "KILL"]) — test seam for orphan-cleanup escalations.
func (f *Fake) KillGroups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.groupKills))
	for _, c := range f.groupKills {
		out = append(out, c.Sig)
	}
	return out
}

// KillGroupCalls returns every recorded KillGroup invocation with its
// host and pgid: entries are maps {"host": string, "pgid": int, "sig":
// string} in delivery order.
func (f *Fake) KillGroupCalls() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, 0, len(f.groupKills))
	for _, c := range f.groupKills {
		out = append(out, map[string]any{"host": c.Host, "pgid": c.PGID, "sig": c.Sig})
	}
	return out
}

// Launched returns the commands launched on the named host, in launch
// order. It returns nil for unknown hosts.
func (f *Fake) Launched(host string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	pids := f.byHost[host]
	if len(pids) == 0 {
		return nil
	}
	out := make([]string, 0, len(pids))
	for _, pid := range pids {
		out = append(out, f.commands[pid].cmd)
	}
	return out
}

// Hosts lists the hosts that have at least one launch recorded (sorted,
// for deterministic iteration in tests).
func (f *Fake) Hosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.byHost))
	for h := range f.byHost {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// signalExitCode maps a signal name to the shell convention exit status
// for a signal-terminated process (128 + signal number).
func signalExitCode(sig string) int {
	switch sig {
	case "TERM":
		return 128 + 15
	case "KILL":
		return 128 + 9
	case "USR1":
		return 128 + 10
	case "HUP":
		return 128 + 1
	case "INT":
		return 128 + 2
	default:
		return 128 + 15
	}
}
