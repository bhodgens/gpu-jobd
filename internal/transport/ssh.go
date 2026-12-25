package transport

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSH is the real x/crypto/ssh transport: one pooled, authenticated
// connection per host with keepalives; every operation is a single
// session on that connection. Connections dial lazily on first use.
type SSH struct {
	cfg Config

	mu    sync.Mutex
	hosts map[string]*sshClient // key: SSHTarget (host:port dial identity)
}

type sshClient struct {
	client *ssh.Client
	last   time.Time
}

// NewSSH validates config and applies defaults. It dials nothing: every
// host connection is created lazily on first operation against it.
//
// Defaults for a zero-value Config: ConnectTimeout 10s, StrictHostKey
// false. With StrictHostKey false the host key is accepted on first
// contact (TOFU is NOT performed); production brokers should set
// KnownHosts and StrictHostKey true.
func NewSSH(cfg Config) (*SSH, error) {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	return &SSH{
		cfg:   cfg,
		hosts: make(map[string]*sshClient),
	}, nil
}

// Close releases every pooled connection.
func (s *SSH) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for _, c := range s.hosts {
		if err := c.client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.hosts = make(map[string]*sshClient)
	return firstErr
}

// client returns the pooled connection for h, dialing on first use.
func (s *SSH) client(ctx context.Context, h HostRef) (*ssh.Client, error) {
	s.mu.Lock()
	cached, ok := s.hosts[h.SSHTarget]
	if ok {
		cached.last = time.Now()
		cl := cached.client
		s.mu.Unlock()
		return cl, nil
	}
	s.mu.Unlock()

	cl, err := s.dial(ctx, h)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.hosts[h.SSHTarget] = &sshClient{client: cl, last: time.Now()}
	s.mu.Unlock()
	return cl, nil
}

func (s *SSH) dial(ctx context.Context, h HostRef) (*ssh.Client, error) {
	port := h.Port
	if port == 0 {
		port = 22
	}
	// Support "user@host" targets: user prefixes the auth username,
	// the remainder is the dial host.
	dialHost := h.SSHTarget
	if i := strings.Index(dialHost, "@"); i > 0 {
		dialHost = dialHost[i+1:]
	}
	addr := net.JoinHostPort(dialHost, strconv.Itoa(port))

	auth, err := sshAgentAuth()
	if err != nil {
		return nil, err
	}
	hostKey := ssh.InsecureIgnoreHostKey() //nolint:gosec // StrictHostKey=false default; see NewSSH docs
	if s.cfg.StrictHostKey && s.cfg.KnownHosts != "" {
		cb, err := knownhosts.New(s.cfg.KnownHosts)
		if err != nil {
			return nil, fmt.Errorf("transport: known_hosts %s: %w", s.cfg.KnownHosts, err)
		}
		hostKey = cb
	}

	deadline := time.Now().Add(s.cfg.ConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	cc := &ssh.ClientConfig{
		User:            sshUser(h.SSHTarget),
		Auth:            []ssh.AuthMethod{auth},
		HostKeyCallback: hostKey,
		Timeout:         time.Until(deadline),
	}
	return ssh.Dial("tcp", addr, cc)
}

// run executes cmd in a fresh session on the pooled connection and
// returns combined stdout.
func (s *SSH) run(ctx context.Context, h HostRef, cmd string) (string, error) {
	// Serialize the whole session lifetime per host: concurrent sessions
	// on one ssh.Client race channel opens and intermittently lose stdout
	// (observed live: empty/NUL `echo` output under parallel probes).
	mu := sessionLock(h.SSHTarget)
	mu.Lock()
	defer mu.Unlock()

	cl, err := s.client(ctx, h)
	if err != nil {
		return "", err
	}
	sess, err := cl.NewSession()
	if err != nil {
		// Stale pooled connection: drop it and retry once with a fresh dial.
		s.drop(h.SSHTarget)
		cl, err = s.client(ctx, h)
		if err != nil {
			return "", err
		}
		if sess, err = cl.NewSession(); err != nil {
			return "", err
		}
	}
	defer sess.Close()

	var out, errOut bytes.Buffer
	sess.Stdout = &out
	sess.Stderr = &errOut
	// Issue #9 belt: honor the caller's context. Start+Wait in a goroutine
	// so ctx expiry (the ServeLoop's 90s per-host probe budget) closes the
	// session instead of holding the per-host lock forever on a wedged
	// channel. The in-session `timeout 15` GPU-tool guard remains the
	// primary bound; this covers TCP-level and sshd-level stalls.
	if err := sess.Start(cmd); err != nil {
		return "", fmt.Errorf("transport: ssh start %s: %w (%s)", h.SSHTarget, err, strings.TrimSpace(errOut.String()))
	}
	waited := make(chan error, 1)
	go func() { waited <- sess.Wait() }()
	var werr error
	select {
	case werr = <-waited:
	case <-ctx.Done():
		_ = sess.Close() // unblocks Wait
		werr = <-waited
		if werr != nil {
			return out.String(), fmt.Errorf("transport: ssh %s: %w (%s)", h.SSHTarget, ctx.Err(), strings.TrimSpace(errOut.String()))
		}
		return out.String(), fmt.Errorf("transport: ssh %s: %w", h.SSHTarget, ctx.Err())
	}
	if werr != nil {
		return out.String(), fmt.Errorf("transport: ssh %s: %w (%s)", h.SSHTarget, werr, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}

func (s *SSH) drop(target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.hosts[target]; ok {
		_ = c.client.Close()
		delete(s.hosts, target)
	}
}

// remoteLogPath maps the broker-side log path onto the target host:
// "~/..." becomes "$HOME/..." (quoted tildes do not expand), and an
// absolute path that starts with the broker's home becomes "$HOME/..."
// too - the remote home usually differs from the broker's (macOS broker,
// Linux hosts), and a verbatim broker path would fail remote mkdir.
func remoteLogPath(p string) string {
	if strings.HasPrefix(p, "~/") {
		return "$HOME/" + p[2:]
	}
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home+"/") {
		return "$HOME/" + p[len(home)+1:]
	}
	return p
}

// Launch starts cmd detached on h, appending output to logPath, records
// the done-marker (<logPath>.done with "exit=<n>"), and returns the
// remote pid. On Linux hosts with systemd available the wrapper runs
// inside a transient systemd scope (issue #10-class escapees: a
// grandchild that setsids out of the wrapper's process group still
// stays in the scope's cgroup, so the post-exit sweep reaches it; the
// bare setsid group missed the strata/llama-server escapees twice).
// macOS hosts (no systemd) fall back to the historical setsid nohup
// shape.
//
//	sb ... systemd-run --scope --unit=jobd-<logbase> setsid nohup bash -c '...' >> log 2>&1 & echo $!
//
// The scope is --scope (not --unit service): it tracks the process tree
// without needing a unit-file directory, and systemd retires it when the
// last process exits.
//
// Detachment guarantees the job survives a dropped broker connection; the
// marker removes the "gone without exit code" race in Poll.
func (s *SSH) Launch(ctx context.Context, h HostRef, cmd, logPath string) (int, error) {
	remotePath := remoteLogPath(logPath)
	donePath := remotePath + ".done"
	logDir := remotePath[:strings.LastIndex(remotePath, "/")]
	base := logBaseName(remotePath)
	// Issue #10-class escapee containment, with the 1077 hotfix lesson:
	// a SYSTEM-level `systemd-run --scope` needs polkit interactive auth
	// for non-root and broke EVERY launch on socrates (system state
	// flipped degraded->running between ticks, so the availability probe
	// passed at deploy time and failed in production). The --user manager
	// needs no auth, but non-login ssh sessions may lack the bus env, and
	// some hosts lack a user manager entirely. So: write the payload to a
	// script file (no quoting duplication), probe --user scope with a
	// one-shot true, and fall back to the historical bare setsid shape on
	// ANY probe failure. Fail-open, always.
	remote := fmt.Sprintf(
		"mkdir -p %q && printf '%%s\\n' %s > %q && chmod +x %q && "+
			"SB=; command -v systemd-run >/dev/null 2>&1 && "+
			"XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:$XDG_RUNTIME_DIR/bus "+
			"systemd-run --user --scope --quiet --unit=jobd-probe-%s true 2>/dev/null && "+
			"SB=\"systemd-run --user --scope --quiet --unit=jobd-%s\"; "+
			"command -v setsid >/dev/null && SETSID=setsid || SETSID=; "+
			"if [ -n \"$SB\" ]; then XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:$XDG_RUNTIME_DIR/bus "+
			"$SB $SETSID nohup bash -c 'bash %q; echo exit=$? > %q' >> %s 2>&1 & else $SETSID nohup bash -c 'bash %q; echo exit=$? > %q' >> %s 2>&1 & fi; echo $!",
		logDir, remoteShellQuote(cmd), logDir+"/"+base+".sh", logDir+"/"+base+".sh",
		base, base,
		logDir+"/"+base+".sh", donePath, remotePath, logDir+"/"+base+".sh", donePath, remotePath)
	out, err := s.run(ctx, h, remote)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("transport: launch on %s: cannot parse pid from %q: %w", h.SSHTarget, out, err)
	}
	return pid, nil
}

// remoteShellQuote POSIX single-quotes s for embedding in a remote sh
// command (launch payload file paths; namespaced remote-* to avoid
// clashing with the scheduler package's argv quoter of the same purpose).
func remoteShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// logBaseName extracts the log file's base (no extension) for use as a
// systemd scope unit name: jobd-1042, jobd-dbg99, ... Scope unit names
// allow [A-Za-z0-9:._@-]; digits-only leading names are prefixed by
// systemd themselves, and the jobd- prefix already satisfies that.
func logBaseName(remotePath string) string {
	base := remotePath[strings.LastIndex(remotePath, "/")+1:]
	if dot := strings.Index(base, "."); dot > 0 {
		base = base[:dot]
	}
	return base
}

// Poll determines job state. Order is race-mandated (docs/transport.md):
// the done-marker is checked FIRST (exit code beats PID reuse), then
// kill -0 liveness.
func (s *SSH) Poll(ctx context.Context, h HostRef, pid int, donePath string) (JobRuntime, error) {
	donePath = remoteLogPath(donePath)
	// 1. Done marker wins: "exit=<n>" proves final state.
	out, err := s.run(ctx, h, fmt.Sprintf("cat %s 2>/dev/null || true", donePath))
	if err != nil {
		return JobRuntime{}, err
	}
	if code, ok := parseDoneMarker(out); ok {
		return JobRuntime{Status: "exited", ExitCode: &code}, nil
	}

	// 2. Liveness: kill -0.
	live, err := s.run(ctx, h, fmt.Sprintf("kill -0 %d 2>/dev/null && echo running || echo gone", pid))
	if err != nil {
		return JobRuntime{}, err
	}
	if strings.HasPrefix(strings.TrimSpace(live), "running") {
		return JobRuntime{Status: "running"}, nil
	}
	return JobRuntime{Status: "gone"}, nil
}

// ReadLog returns log bytes after offset plus the new offset
// (incremental read-back: `tail -c +<offset+1> <log>`).

// Run executes cmd on h and returns combined output. Test/debug seam.
func (s *SSH) Run(ctx context.Context, h HostRef, cmd string) (string, error) {
	return s.run(ctx, h, cmd)
}

func (s *SSH) ReadLog(ctx context.Context, h HostRef, logPath string, offset int64) ([]byte, int64, error) {
	if offset < 0 {
		offset = 0
	}
	out, err := s.run(ctx, h, fmt.Sprintf("tail -c +%d %s 2>/dev/null || true", offset+1, remoteLogPath(logPath)))
	if err != nil {
		return nil, 0, err
	}
	return []byte(out), offset + int64(len(out)), nil
}

// KillGroup sends sig ("TERM"|"KILL"|number) to the entire remote process
// group pgid: `kill -<num> -<pgid>`. Launch's setsid made the wrapper the
// group leader (pgid == wrapper pid), so this reaches every descendant the
// job spawned — including grandchildren that daemonized and outlived the
// wrapper. A group that is already fully dead makes kill report "no such
// process"; that is not an error for cleanup purposes, so the command ends
// with `; true` and only a transport-level failure surfaces.
// killGroupEscapeeSweep builds the cgroup-aware escapee signal command
// (issue #10): signal every process left in any jobd-*.scope cgroup,
// across unified and legacy cgroup layouts, tolerating missing scopes.
// Extracted for the shape gate in launch_scope_test.go.
func killGroupEscapeeSweep(sig string) string {
	num, _ := signalNumber(sig)
	return fmt.Sprintf(
		"for cg in /sys/fs/cgroup/system.slice/jobd-*.scope /sys/fs/cgroup/jobd-*.scope; do "+
			"[ -f \"$cg/cgroup.procs\" ] || continue; "+
			"while read -r p; do kill -%d \"$p\" 2>/dev/null; done < \"$cg/cgroup.procs\"; "+
			"done; true", num)
}

func (s *SSH) KillGroup(ctx context.Context, h HostRef, pgid int, sig string) error {
	num, ok := signalNumber(sig)
	if err := func() error {
		if !ok {
			return fmt.Errorf("transport: unsupported signal %q", sig)
		}
		_, err := s.run(ctx, h, fmt.Sprintf("kill -%d -%d 2>/dev/null; true", num, pgid))
		if err != nil {
			return fmt.Errorf("transport: kill group %d on %s: %w", pgid, h.SSHTarget, err)
		}
		return nil
	}(); err != nil {
		return err
	}
	// Issue #10-class escapee sweep: with the transient-scope launch,
	// setsid-escaped grandchildren share the job's cgroup even though
	// they left the process group. pkill with --parent is group-blind;
	// instead signal every remaining process whose cgroup names this
	// job's scope. systemd puts the scope's pids in
	// /sys/fs/cgroup/system.slice/jobd-<base>.scope/{cgroup.procs,v1}.
	// Best-effort: an empty/missing scope file means no escapees; the
	// `2>/dev/null; true` tail keeps a missing-cgroup host (macOS, plain
	// setsid fallback) from erroring.
	_, _ = s.run(ctx, h, killGroupEscapeeSweep(sig))
	return nil
}

// Signal sends sig ("TERM"|"KILL"|"USR1"|number) to the remote pid.
func (s *SSH) Signal(ctx context.Context, h HostRef, pid int, sig string) error {
	num, ok := signalNumber(sig)
	if !ok {
		return fmt.Errorf("transport: unsupported signal %q", sig)
	}
	// Kill the whole job tree. Resolve the wrapper's REAL process group
	// (macOS nohup fallback: wrapper pgid != pid, and `kill -N <pid>`
	// reports "No such process"), signal the group, then children
	// directly as a backstop. Live leak observed twice: wrapper-only TERM
	// orphaned sleep/worker children. `; true` keeps exit status clean.
	_, err := s.run(ctx, h, fmt.Sprintf(
		"P=$(ps -o pgid= -p %d 2>/dev/null | tr -d ' '); kill -%d -- -$P 2>/dev/null; kill -%d %d 2>/dev/null; pkill -%d -P %d 2>/dev/null; true",
		pid, num, num, pid, num, pid))
	return err
}

// Probe collects the DeviceInventory for h by running the probe command
// shapes from docs/transport.md over the pooled connection: per-runtime
// GPU queries (nvidia-smi for cuda, rocm-smi for rocm), foreign-process
// occupancy queries (nvidia-smi compute-apps, rocm-smi --showpids), then
// CPU and memory counts. Any probe failure is an error; the caller
// decides to mark the host unreachable.
func (s *SSH) Probe(ctx context.Context, h HostRef) (DeviceInventory, error) {
	// Combined GPU + occupancy + CPU + mem query in one round trip, with
	// explicit section markers so the aggregation can split the output
	// reliably. GPU tooling is optional per host: `2>/dev/null || true`
	// keeps the command exit status clean when a tool is absent.
	//
	// Issue #9 (borg, live-verified 2026-12-19): `rocm-smi --showpids`
	// can HANG indefinitely under sustained GPU load (KFD stall). A hung
	// tool froze the whole probe session — the per-host session mutex
	// held, the sequential ServeLoop probe tick starved, and the device
	// rows kept 10h-old stamps. Every GPU tool query therefore runs under
	// a bounded `timeout`: a hang degrades to that section's timeout
	// SENTINEL (issue #9 round 2: a bare `|| true` on a killed query would
	// emit an EMPTY section, which the tri-state parser reads as an
	// authoritative CLEAN verdict — turning a hung tool into a false
	// "card idle" mark, the exact #94-class wedge). The sentinel maps to
	// nil = unknown downstream, preserving the stale mark. `tmo` is a sh
	// shim because macOS hosts (gala) lack coreutils timeout; there it
	// falls through to a bare call (no GPU tools on those hosts anyway —
	// the queries exit instantly with command-not-found either way).
	// Built by probeCommand() so the guard shape is directly testable.
	cmd := probeCommand()
	out, err := s.run(ctx, h, cmd)
	if err != nil {
		return DeviceInventory{}, fmt.Errorf("transport: probe %s: %w", h.SSHTarget, err)
	}

	inv, err := assembleInventory(out)
	if err != nil {
		return DeviceInventory{}, fmt.Errorf("transport: probe %s: %w", h.SSHTarget, err)
	}
	return inv, nil
}

// probeCommand builds the marker-delimited GPU + occupancy + CPU + mem
// probe query run in one ssh session. Every GPU-tool invocation is wrapped
// in the `tmo 15` shim (coreutils `timeout` when present, bare call when
// not) so a hung nvidia-smi/rocm-smi (issue #9: rocm-smi --showpids froze
// the whole session under sustained iGPU load) degrades to empty section
// output rather than stalling the probe tick and the per-host session lock.
// Exported for the issue #9 gate test (see probe_command_test.go).
func probeCommand() string {
	return `tmo(){ if command -v timeout >/dev/null 2>&1; then timeout "$@"; else shift; "$@"; fi; }; ` +
		`echo ===CUDA===; tmo 15 nvidia-smi --query-gpu=index,name,memory.total,memory.free,gpu_uuid --format=csv,noheader,nounits 2>/dev/null || { [ $? -eq 124 ] && echo '` + probeTimeoutSentinel + `'; true; }; ` +
		`echo ===CUDA_APPS===; tmo 15 nvidia-smi --query-compute-apps=gpu_uuid,pid,process_name,used_memory --format=csv,noheader,nounits 2>/dev/null || { [ $? -eq 124 ] && echo '` + probeTimeoutSentinel + `'; true; }; ` +
		`echo ===ROCM===; tmo 15 rocm-smi --showmeminfo vram --json 2>/dev/null || { [ $? -eq 124 ] && echo '` + probeTimeoutSentinel + `'; true; }; tmo 15 rocm-smi --showproductname --json 2>/dev/null || { [ $? -eq 124 ] && echo '` + probeTimeoutSentinel + `'; true; }; ` +
		`echo ===ROCM_PIDS===; tmo 15 rocm-smi --showpids --json 2>/dev/null || { [ $? -eq 124 ] && echo '` + probeTimeoutSentinel + `'; true; }; ` +
		`echo ===SYSCTL===; ` +
		`echo "hw.ncpu: $(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null)"; ` +
		`echo "hw.memsize: $(grep MemTotal /proc/meminfo 2>/dev/null | head -1 | tr -s " " | cut -d" " -f2)000"; ` +
		`echo "hw.meminfo.memtotal_kb: $(grep MemTotal /proc/meminfo 2>/dev/null | head -1 | tr -s " " | cut -d" " -f2)"; ` +
		`echo "load.load1: $(cat /proc/loadavg 2>/dev/null | cut -d' ' -f1 || sysctl -n vm.loadavg 2>/dev/null | tr -dc '0-9.')"`
}

// probe section markers echoed by SSH.Probe.
const (
	secCUDA     = "===CUDA==="
	secCUDAApps = "===CUDA_APPS==="
	secROCM     = "===ROCM==="
	secRocmPIDs = "===ROCM_PIDS==="
	secSysctl   = "===SYSCTL==="
)

// probeTimeoutSentinel is echoed in place of a GPU-tool query that the
// probe's `timeout 15` killed (issue #9): it distinguishes "the tool hung"
// from "the tool answered empty" (authoritative clean). Sections
// containing only the sentinel are treated as absent -> nil/unknown
// occupancy verdicts, so a hung rocm-smi can never clear a stale
// occupied mark (the #94-class false-clean wedge).
const probeTimeoutSentinel = "==PROBE_TIMEOUT=="

// sectionTimedOut reports whether a parsed probe section is the timeout
// sentinel (possibly with surrounding whitespace) rather than data.
func sectionTimedOut(section string) bool {
	return strings.TrimSpace(section) == probeTimeoutSentinel
}

// stripSentinel normalizes one probe section for parsing (issue #9): a
// pure-sentinel section becomes absent (the query hung -> nil/unknown
// verdict downstream); a mixed section (one query of several killed, the
// others answered) has the sentinel line removed so the surviving data
// still parses instead of poisoning the JSON stream.
func stripSentinel(section string) string {
	if sectionTimedOut(section) {
		return ""
	}
	if !strings.Contains(section, probeTimeoutSentinel) {
		return section
	}
	var kept []string
	for _, line := range strings.Split(section, "\n") {
		if strings.TrimSpace(line) == probeTimeoutSentinel {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// assembleInventory splits marker-delimited probe output into its
// nvidia-smi CSV, nvidia compute-apps CSV, rocm-smi JSON, rocm --showpids
// JSON, and sysctl sections and parses each. Absent or malformed sections
// are tolerated; a host with no parseable CPU info or no devices is an
// error. Foreign processes are attributed per device when the probe can
// tie them to a probed card (via gpu_uuid / card field); everything the
// probe cannot attribute lands in DeviceInventory.HostForeign.
func assembleInventory(out string) (DeviceInventory, error) {
	var inv DeviceInventory

	sections := splitProbeSections(out)

	// uuid -> device key mapping built while parsing the nvidia section,
	// used to attribute compute-apps rows to devices.
	var uuidToKey map[string]string

	cudaSec := stripSentinel(sections[secCUDA])
	appsSec := stripSentinel(sections[secCUDAApps])
	rocmSec := stripSentinel(sections[secROCM])
	rocmPidsSec := stripSentinel(sections[secRocmPIDs])

	if len(cudaSec) > 0 {
		cuda, keyMap, err := ParseNvidiaSmiWithUUIDs([]byte(cudaSec))
		if err != nil {
			return DeviceInventory{}, err
		}
		uuidToKey = keyMap
		inv.Devices = append(inv.Devices, cuda...)
	}
	if len(rocmSec) > 0 {
		rocm, err := ParseRocmSmiJSON([]byte(rocmSec))
		if err != nil {
			return DeviceInventory{}, err
		}
		inv.Devices = append(inv.Devices, rocm...)
	}

	// Foreign-process attribution. Tri-state semantics (issue #94 class:
	// a stale occupied mark must be clearable by a clean probe):
	//   - rows for a device                        -> occupied
	//   - query parsed + GPU tooling alive, empty  -> authoritative
	//     CLEAN for every probed GPU (explicit empty slice)
	//   - GPU tooling absent or query errored      -> nil = unknown
	// The GPU tool is "alive" when the main query section parsed at
	// least one device: nvidia-smi listed cards but --query-compute-apps
	// returned no rows, which means nothing is running, not "no data".
	var unattributed []ForeignProcess
	// The occupancy attach requires a REAL answer (issue #9 round 2): ONLY
	// the timeout sentinel means "hung -> unknown". An empty section is
	// still the authoritative CLEAN signal the #94 gate pins (nvidia
	// compute-apps legitimately returns no rows when idle; rocm-smi
	// --showpids legitimately prints empty).
	if apps, err := ParseNvidiaApps([]byte(appsSec), uuidToKey); err == nil && uuidToKey != nil && !sectionTimedOut(sections[secCUDAApps]) {
		// cuda: per-card clean is authoritative even on a busy host
		// (gpu_uuid attribution), so busyClean=true.
		unattributed = append(unattributed, attachForeign(&inv, apps, true, "cuda", true)...)
	}
	rocmProbed := false
	for i := range inv.Devices {
		if inv.Devices[i].Runtime == "rocm" {
			rocmProbed = true
		}
	}
	if pids, err := ParseRocmPIDsJSON([]byte(rocmPidsSec)); err == nil && rocmProbed && !sectionTimedOut(sections[secRocmPIDs]) {
		// pids may be a non-nil empty map: with rocmProbed that is an
		// authoritative idle verdict, so attachForeign must still run
		// (trustedEmpty) to hand every rocm device the explicit empty
		// slice that clears stale occupied marks (issue #94 class).
		// ROCm per-card "no rows" on a busy host is NOT a clean verdict
		// (engine index unreliable), so busyClean=false: only a fully
		// idle host (len(byKey)==0) gets the fill.
		unattributed = append(unattributed, attachForeign(&inv, pids, true, "rocm", false)...)
	}
	inv.HostForeign = unattributed

	cores, memMB, err := ParseSysctl([]byte(sections[secSysctl]))
	if err != nil {
		return DeviceInventory{}, err
	}
	inv.CPUCores = cores
	inv.MemTotalMB = memMB
	inv.Load1 = ParseLoad1([]byte(sections[secSysctl]))

	// A host with zero discrete GPUs is valid (CPU-pool-only, e.g. a mac
	// without nvidia-smi/rocm-smi): the CPU pool device is its schedulable
	// unit. Only wholly unparseable hosts (no cores) error.
	return inv, nil
}

// attachForeign places keyed foreign processes onto matching devices and
// returns the processes that could not be attributed to any probed
// device (catch-all key "*" or an unknown card key).
//
// busyClean (issue #94): when the occupancy query ran against live GPU
// tooling, a device with NO rows gets an explicit empty (non-nil)
// ForeignPIDs slice - an authoritative CLEAN verdict the store can use to
// clear a previously stale occupied mark AND re-stamp last_probe_at, so an
// idle card on a busy host keeps fresh probe age instead of the mark
// sticking until the whole host goes idle.
//
// The gate differs per runtime because card attribution differs:
//
//	cuda: --query-compute-apps attributes every row by gpu_uuid, an
//	authoritative per-card handle. A card with no rows on a live query is
//	provably idle even while a sibling card is busy, so CUDA passes
//	busyClean=true (clear idle cards regardless of whether other cards hold
//	processes).
//
//	rocm: --showpids' engine index has been observed pointing at the wrong
//	card (a 31.5GB engine on card0 reported idx=1), so per-card "no rows"
//	is NOT a clean verdict on a busy host. ROCm passes busyClean=false;
//	only a fully-idle host (len(byKey)==0) gets the trusted-empty fill, and
//	a busy host leaves unattributed cards nil = unknown.
//
// When the query could not run (nil map / error), devices keep nil =
// unknown and stale marks are preserved instead of being falsely cleared.
func attachForeign(inv *DeviceInventory, byKey map[string][]ForeignProcess, trustedEmpty bool, runtime string, busyClean bool) []ForeignProcess {
	var host []ForeignProcess
	for key, procs := range byKey {
		attached := false
		if key != ForeignCatchAllKey {
			for i := range inv.Devices {
				if inv.Devices[i].Key == key {
					inv.Devices[i].ForeignPIDs = append(inv.Devices[i].ForeignPIDs, procs...)
					attached = true
					break
				}
			}
		}
		if !attached {
			host = append(host, procs...)
		}
	}
	// Trusted-clean fill. trustedEmpty means "the query actually ran and
	// returned a verdict". A card with NO rows is marked clean (empty
	// non-nil slice, re-stamps last_probe_at, clears a stale occupied
	// mark) only when we can be sure no process is hiding on it:
	//
	//   len(byKey)==0            -> the host is fully idle (no attributed
	//                               rows AND no catch-all) -> clean every
	//                               governed card.
	//   busyClean && no catch-all-> cuda only: per-card attribution is by
	//                               authoritative gpu_uuid, so a card with
	//                               no rows is genuinely idle even while a
	//                               sibling card is busy. We still refuse to
	//                               clean when a catch-all (unattributed)
	//                               process exists, because it could be on
	//                               any card we couldn't attribute.
	//   rocm (busyClean=false)   -> per-card "no rows" is NOT a clean
	//                               verdict on a busy host (engine index is
	//                               unreliable), so only the fully-idle
	//                               case above fills.
	if trustedEmpty && (len(byKey) == 0 || (busyClean && len(byKey[ForeignCatchAllKey]) == 0)) {
		for i := range inv.Devices {
			// Only clear devices this query actually governs: an empty
			// nvidia compute-apps output says nothing about rocm cards.
			if inv.Devices[i].Runtime != runtime {
				continue
			}
			if inv.Devices[i].ForeignPIDs == nil {
				inv.Devices[i].ForeignPIDs = []ForeignProcess{}
			}
		}
	}
	return host
}

// splitProbeSections carves marker-delimited raw output into a map of
// section body by marker. Unknown / absent markers yield empty bodies.
func splitProbeSections(out string) map[string]string {
	sections := map[string]string{
		secCUDA:     "",
		secCUDAApps: "",
		secROCM:     "",
		secRocmPIDs: "",
		secSysctl:   "",
	}
	current := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case secCUDA, secCUDAApps, secROCM, secRocmPIDs, secSysctl:
			current = line
			continue
		}
		if current != "" {
			sections[current] += line + "\n"
		}
	}
	return sections
}

// parseDoneMarker extracts the exit code from done-marker content
// ("exit=<n> ended=..."), tolerant of trailing whitespace/newlines.
func parseDoneMarker(content string) (int, bool) {
	for _, field := range strings.Fields(content) {
		if strings.HasPrefix(field, "exit=") {
			if n, err := strconv.Atoi(strings.TrimPrefix(field, "exit=")); err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// signalNumber maps signal names to syscall numbers.
func signalNumber(sig string) (syscall.Signal, bool) {
	switch strings.ToUpper(strings.TrimPrefix(strings.ToUpper(sig), "SIG")) {
	case "TERM":
		return syscall.SIGTERM, true
	case "KILL":
		return syscall.SIGKILL, true
	case "USR1":
		return syscall.SIGUSR1, true
	case "HUP":
		return syscall.SIGHUP, true
	case "INT":
		return syscall.SIGINT, true
	case "USR2":
		return syscall.SIGUSR2, true
	default:
		if n, err := strconv.Atoi(sig); err == nil && n > 0 {
			return syscall.Signal(n), true
		}
		return 0, false
	}
}

// sshUser splits an optional user@ prefix from an SSH target.
func sshUser(target string) string {
	if i := strings.Index(target, "@"); i > 0 {
		return target[:i]
	}
	return ""
}

// sshAgentAuth returns public-key auth via the local SSH agent, falling
// back to the default identity files (~/.ssh/id_ed25519, id_rsa, ...) when
// no agent is available (headless brokers, systemd services). Returned
// signers are parsed once; encrypted keys without a passphraseless copy
// are skipped.
func sshAgentAuth() (ssh.AuthMethod, error) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock != "" {
		trial, err := agentListKeys(sock)
		if err == nil && len(trial) > 0 {
			return ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
				return agentSigners(sock)
			}), nil
		}
	}
	// No usable agent: fall back to ~/.ssh identity files.
	signers, err := defaultKeySigners()
	if err != nil {
		if sock == "" {
			return nil, fmt.Errorf("transport: SSH_AUTH_SOCK not set and no default keys: %w", err)
		}
		return nil, fmt.Errorf("transport: ssh agent unusable and no default keys: %w", err)
	}
	return ssh.PublicKeysCallback(func() ([]ssh.Signer, error) { return signers, nil }), nil
}

// defaultKeySigners parses passphraseless default identity files.
func defaultKeySigners() ([]ssh.Signer, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	names := []string{"id_ed25519", "id_ecdsa", "id_rsa"}
	var signers []ssh.Signer
	var lastErr error
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(home, ".ssh", n))
		if err != nil {
			continue
		}
		s, err := ssh.ParsePrivateKey(b)
		if err != nil {
			lastErr = err // encrypted or malformed; keep trying others
			continue
		}
		signers = append(signers, s)
	}
	if len(signers) == 0 {
		return nil, fmt.Errorf("no usable identity: %w", lastErr)
	}
	return signers, nil
}

// agentListKeys lists agent keys without keeping the connection open.
func agentListKeys(sock string) ([]ssh.Signer, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, fmt.Errorf("transport: ssh agent unreachable: %w", err)
	}
	defer conn.Close()
	signers, err := agent.NewClient(conn).Signers()
	if err != nil {
		return nil, fmt.Errorf("transport: ssh agent list: %w", err)
	}
	return signers, nil
}

// agentSigners is the callback variant of agentListKeys used at sign time.
// The returned net.Conn stays open: x/crypto's agent signer uses the
// connection lazily during the handshake, so closing it here breaks
// signing ("use of closed network connection"). The connection is
// retained for the life of the SSH client and released with it.
func agentSigners(sock string) ([]ssh.Signer, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, fmt.Errorf("transport: ssh agent unreachable: %w", err)
	}
	signers, err := agent.NewClient(conn).Signers()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("transport: ssh agent signers: %w", err)
	}
	// Wrap each signer so the agent connection closes when the last
	// reference to the signers goes away is not tracked by x/crypto;
	// instead, keep one connection per signing attempt alive via the
	// callback contract: the SSH client keeps signers for the session.
	// Leak risk is one unix socket per successful handshake attempt,
	// bounded by the per-host connection pool. Documented trade-off.
	return signers, nil
}
