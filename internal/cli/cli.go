// Package cli implements the jobd command-line front-end (leaf 02-cli.md):
// thin HTTP client over the /v1 API of docs/api.md. One entry point
// cli.Main(args []string) int; exit codes 0 success, 1 usage/HTTP error,
// 2 connection error. Human fixed-width tables by default, --json raw
// everywhere. stdlib flag only; no external CLI framework.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/mcp"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// Exit codes (docs/api.md CLI contract).
const (
	exitOK   = 0
	exitUse  = 1 // usage error, unknown verb, or HTTP-level error
	exitConn = 2 // connection error (JOBD_URL missing or unreachable)
)

// verbs is the dispatch table; usage lists them in this order.
var verbs = []string{
	"submit", "status", "list", "estimate", "cancel", "beat", "move", "logs",
	"hosts", "devices", "device", "why", "lease", "fence", "serve", "mcp",
}

// Main runs one CLI invocation and returns the process exit code. All
// output (including errors) goes to os.Stdout, which the caller may
// replace (tests swap it via os.Stdout).
func Main(args []string) int {
	if len(args) == 0 {
		usage()
		return exitUse
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "submit":
		return cmdSubmit(rest)
	case "status":
		return cmdStatus(rest)
	case "list":
		return cmdList(rest)
	case "estimate":
		return cmdEstimate(rest)
	case "cancel":
		return cmdCancel(rest)
	case "beat":
		return cmdBeat(rest)
	case "move":
		return cmdMove(rest)
	case "logs":
		return cmdLogs(rest)
	case "hosts":
		return cmdHosts(rest)
	case "devices":
		return cmdDevices(rest)
	case "device":
		return cmdDevice(rest)
	case "why":
		return cmdWhy(rest)
	case "lease":
		return cmdLease(rest)
	case "fence":
		return cmdFence(rest)
	case "serve":
		return cmdServe(rest)
	case "mcp":
		// Audit fix #14: `jobd mcp` serves the MCP stdio front-end from
		// cli.Main too (same path cmd/jobd uses — no import cycle: mcp
		// depends only on stdlib HTTP).
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		if err := mcp.RunStdio(ctx); err != nil {
			fmt.Fprintf(os.Stdout, "jobd mcp: %v\n", err)
			return exitUse
		}
		return exitOK
	default:
		fmt.Fprintf(os.Stdout, "jobd: unknown verb %q\n", verb)
		usage()
		return exitUse
	}
}

func usage() {
	fmt.Fprintln(os.Stdout, "usage: jobd <verb> [flags] [args]")
	fmt.Fprintf(os.Stdout, "verbs: %s\n", strings.Join(verbs, " "))
	fmt.Fprintln(os.Stdout, "JOBD_URL selects the broker (e.g. http://127.0.0.1:7677)")
}

// ---------------------------------------------------------------- plumbing

// client returns the HTTP client and broker base URL from JOBD_URL.
// An empty/unset JOBD_URL is a connection error (exit 2).
func brokerURL() (string, int) {
	u := strings.TrimSpace(os.Getenv("JOBD_URL"))
	if u == "" {
		fmt.Fprintln(os.Stdout, "jobd: JOBD_URL is not set; point it at the broker (e.g. http://127.0.0.1:7677)")
		return "", exitConn
	}
	return strings.TrimRight(u, "/"), exitOK
}

// call issues one HTTP request against the broker. It prints the raw
// response body when asJSON, else returns it for human rendering.
// Returns (body, exitCode).
func call(method, path string, body []byte, asJSON bool) ([]byte, int) {
	base, code := brokerURL()
	if code != exitOK {
		return nil, code
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd: bad request: %v\n", err)
		return nil, exitUse
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Issue #8: transport identity for the broker audit log (the
	// resolveActor chain adds the ":cli" suffix server-side).
	req.Header.Set("X-Jobd-Transport", "cli")
	if a := os.Getenv("JOBD_ACTOR"); a != "" {
		req.Header.Set("X-Jobd-Default-Actor", a)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd: cannot reach broker %s: %v\n", base, err)
		return nil, exitConn
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd: read response: %v\n", err)
		return nil, exitConn
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(b))
		// Surface the api {"error": ...} text verbatim (brief L: the CLI
		// must print the lint CRITICAL message exactly); fall back to the
		// raw body/status when the payload is not that shape.
		var e struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(b, &e); err == nil && e.Error != "" {
			msg = e.Error
		} else if msg == "" {
			msg = resp.Status
		}
		fmt.Fprintf(os.Stdout, "jobd: %s: %s\n", path, msg)
		return nil, exitUse
	}
	if asJSON {
		out := bytes.TrimSpace(b)
		if len(out) > 0 {
			os.Stdout.Write(out)
			fmt.Println()
		}
		return b, exitOK
	}
	return b, exitOK
}

// parseArgs parses argv into fs, tolerating flags after positional
// arguments (stdlib flag stops at the first positional). Returns the
// positional arguments.
func parseArgs(fs *flag.FlagSet, argv []string) ([]string, error) {
	// A literal "--" ends flag parsing: everything after it is positional
	// verbatim (brief L: `jobd submit ... -- llama-bench -m big.gguf` must
	// not re-feed the command's own flags into the flag set). Splitting
	// up front beats the stdlib terminator, which leaves the tail for the
	// loop below to mis-parse.
	for i, a := range argv {
		if a == "--" {
			if err := fs.Parse(argv[:i]); err != nil {
				return nil, err
			}
			return append(fs.Args(), argv[i+1:]...), nil
		}
	}
	rest := argv
	var pos []string
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		// "--" ends flag parsing: everything after is positional verbatim.
		if rest[0] == "--" {
			pos = append(pos, rest[1:]...)
			return pos, nil
		}
		// Head of the remainder is a positional; remember it, drop it,
		// and keep parsing in case more flags follow.
		pos = append(pos, rest[0])
		rest = rest[1:]
		if len(rest) == 0 {
			return pos, nil
		}
	}
}

// newFlagSet builds a ContinueOnError flag set that reports on stdout.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	return fs
}

// jsonFlag registers the shared --json flag.
func jsonFlag(fs *flag.FlagSet) *bool {
	return fs.Bool("json", false, "print raw JSON instead of a human table")
}

// parseComma splits a comma-separated flag value into a list.
func parseComma(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseVRAM parses a per-GPU VRAM requirement: "16g" -> 16384,
// "16000mb"/"16000m"/"16000" -> 16000 (MB).
func parseVRAM(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return 0, fmt.Errorf("empty vram")
	}
	switch {
	case strings.HasSuffix(t, "gib"), strings.HasSuffix(t, "gb"), strings.HasSuffix(t, "g"):
		t = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(t, "gib"), "gb"), "g")
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("bad vram %q", s)
		}
		return n * 1024, nil
	case strings.HasSuffix(t, "mib"), strings.HasSuffix(t, "mb"), strings.HasSuffix(t, "m"):
		t = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(t, "mib"), "mb"), "m")
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("bad vram %q", s)
		}
		return n, nil
	default:
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("bad vram %q (want e.g. 16g or 16000mb)", s)
		}
		return n, nil
	}
}

// parseDurationS parses an estimated duration: "45m", "2700s", "2h",
// or a bare number of seconds.
func parseDurationS(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return 0, fmt.Errorf("empty duration")
	}
	unit := time.Second
	switch {
	case strings.HasSuffix(t, "s"):
		t, unit = strings.TrimSuffix(t, "s"), time.Second
	case strings.HasSuffix(t, "m"):
		t, unit = strings.TrimSuffix(t, "m"), time.Minute
	case strings.HasSuffix(t, "h"):
		t, unit = strings.TrimSuffix(t, "h"), time.Hour
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad duration %q (want 45m | 2700s | 2h)", s)
	}
	return int64(time.Duration(n) * unit / time.Second), nil
}

// parseTimeArg parses --not-before / --after / --until: "HH:MM" in the
// local timezone as the next occurrence (today if still ahead, else
// tomorrow), RFC3339, or unix seconds. Returns unix seconds UTC.
func parseTimeArg(s string) (int64, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		return n, nil
	}
	if len(t) == 5 && t[2] == ':' {
		hh, err1 := strconv.Atoi(t[:2])
		mm, err2 := strconv.Atoi(t[3:])
		if err1 != nil || err2 != nil || hh > 23 || mm > 59 {
			return 0, fmt.Errorf("bad time %q (want HH:MM, RFC3339, or unix seconds)", s)
		}
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
		if !next.After(now) {
			next = next.Add(24 * time.Hour)
		}
		return next.UTC().Unix(), nil
	}
	if ts, err := time.Parse(time.RFC3339, t); err == nil {
		return ts.UTC().Unix(), nil
	}
	return 0, fmt.Errorf("bad time %q (want HH:MM, RFC3339, or unix seconds)", s)
}

// table renders rows as a fixed-width human table on stdout.
func table(head []string, rows [][]string) {
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(head, "\t"))
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	_ = tw.Flush()
}

// keyvals renders a single record as KEY: VALUE lines.
func keyvals(pairs [][2]string) {
	w := 0
	for _, p := range pairs {
		if len(p[0]) > w {
			w = len(p[0])
		}
	}
	for _, p := range pairs {
		fmt.Fprintf(os.Stdout, "%-*s  %s\n", w, p[0], p[1])
	}
}

// prettyTime renders unix seconds in the local timezone (0 stays 0).
func prettyTime(s *int64) string {
	if s == nil || *s == 0 {
		return "-"
	}
	return time.Unix(*s, 0).Local().Format("2006-01-02 15:04:05")
}

// ---------------------------------------------------------------- submit

type reqFlags struct {
	gpus    int
	vram    string
	memMB   int64
	cpus    int
	tags    string
	pin     string
	runtime string
	model   string
	arch    string
}

func cmdSubmit(argv []string) int {
	fs := newFlagSet("submit")
	jf := jsonFlag(fs)
	rf := &reqFlags{}
	fs.IntVar(&rf.gpus, "gpus", 0, "GPUs required")
	fs.StringVar(&rf.vram, "vram", "", "VRAM per GPU (16g | 16000mb)")
	fs.Int64Var(&rf.memMB, "mem", 0, "host memory MB required")
	fs.IntVar(&rf.cpus, "cpus", 0, "CPU cores required")
	fs.StringVar(&rf.tags, "tags", "", "comma-separated requirement tags")
	fs.StringVar(&rf.pin, "host-pin", "", "pin to one host name")
	fs.StringVar(&rf.runtime, "runtime", "", "require a GPU device runtime (cuda|rocm|none); empty = any (brief M)")
	// Capability targeting (brief O): target GPUs by MODEL/ARCH, never by
	// ordinal device position — device keys are probe-order and renumber
	// after hardware changes.
	fs.StringVar(&rf.model, "model", "", "require a GPU model substring, case-insensitive (e.g. 3090, v100, pg500); empty = any (brief O)")
	fs.StringVar(&rf.arch, "arch", "", "require a compute architecture (e.g. sm_86, sm_70, gfx1201); empty = any (brief O)")
	queue := fs.String("queue", "default", "queue name")
	est := fs.String("est", "", "estimated duration (45m | 2700s | 2h)")
	deadline := fs.String("deadline", "", "hard runtime limit (45m | 2700s | 2h); past it the watchdog TERM/KILLs the job")
	stallAfter := fs.String("stall-after", "", "stall threshold (45m | 2700s | 2h); no beat within it -> watchdog TERM/KILL")
	allowForeign := fs.Bool("allow-foreign", false, "legacy: admit on devices with foreign compute occupancy (maps to --foreign-policy ignore)")
	foreignPolicy := fs.String("foreign-policy", "", "foreign occupancy policy: fit (default; share with vram headroom + margin) | block (opt-out: refuse foreign-occupied cards) | ignore")
	fitMargin := fs.String("fit-margin", "", "policy=fit safety margin in MB below live free (16g | 2048m; default 2048)")
	notBefore := fs.String("not-before", "", "start gate: HH:MM local next occurrence | RFC3339 | unix")
	after := fs.String("after", "", "run after job id completes")
	mayPreempt := fs.String("may-preempt", "", "comma-separated preemptable tags")
	priority := fs.String("priority", "normal", "priority")
	idem := fs.String("idempotency-key", "", "idempotency key")
	submitter := fs.String("submitter", "", "submitter identity")
	notify := fs.String("notify", "", "webhook URL POSTed the job's terminal state (http/https); unset inherits the broker's JOBD_NOTIFY_URL fleet default, 'none' opts the job out of it")
	cleanupOrphans := fs.Bool("cleanup-orphans", false, "legacy no-op: orphan cleanup is now ON by default (broker TERM then KILL (after grace) the job's process group after exit); kept for compatibility, use --no-cleanup-orphans to disable")
	noCleanupOrphans := fs.Bool("no-cleanup-orphans", false, "disable the default post-exit process-group cleanup for this job")
	cpuOnly := fs.Bool("cpu-only", false, "deliberately submit an unconstrained job (zero requirements) to a non-cpu queue; validation-only bypass, not stored on the job")
	lintOverride := fs.Bool("lint-override", false, "accept the submit despite a CRITICAL submit lint (model file larger than --vram, or vram_each_mb above every candidate card's usable idle free); validation-only, not stored on the job")
	cmd, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(cmd) == 0 {
		fmt.Fprintln(os.Stdout, "jobd submit: command required after --")
		return exitUse
	}

	var vramMB int64
	if rf.vram != "" {
		var err error
		if vramMB, err = parseVRAM(rf.vram); err != nil {
			fmt.Fprintf(os.Stdout, "jobd submit: %v\n", err)
			return exitUse
		}
	}
	var estS *int64
	if *est != "" {
		secs, err := parseDurationS(*est)
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd submit: %v\n", err)
			return exitUse
		}
		estS = &secs
	}
	var deadlineS *int64
	if *deadline != "" {
		secs, err := parseDurationS(*deadline)
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd submit: %v\n", err)
			return exitUse
		}
		deadlineS = &secs
	}
	var stallS *int64
	if *stallAfter != "" {
		secs, err := parseDurationS(*stallAfter)
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd submit: %v\n", err)
			return exitUse
		}
		stallS = &secs
	}
	var nb *int64
	if *notBefore != "" {
		secs, err := parseTimeArg(*notBefore)
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd submit: %v\n", err)
			return exitUse
		}
		nb = &secs
	}
	var deps *int64
	if *after != "" {
		id, err := strconv.ParseInt(*after, 10, 64)
		if err != nil || id <= 0 {
			fmt.Fprintf(os.Stdout, "jobd submit: bad --after job id %q\n", *after)
			return exitUse
		}
		deps = &id
	}
	// foreign occupancy policy (migration 007): validated client-side so a
	// typo fails before the HTTP round-trip; omitted from the body when
	// unset so the server's legacy allow_foreign mapping still applies.
	if *foreignPolicy != "" && *foreignPolicy != "block" && *foreignPolicy != "fit" && *foreignPolicy != "ignore" {
		fmt.Fprintf(os.Stdout, "jobd submit: bad --foreign-policy %q (want block|fit|ignore)\n", *foreignPolicy)
		return exitUse
	}
	var fitMarginMB int64
	if *fitMargin != "" {
		mb, err := parseVRAM(*fitMargin)
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd submit: bad --fit-margin %v\n", err)
			return exitUse
		}
		fitMarginMB = mb
	}

	// Silent-zero guard (brief S): pre-check the requirement flags
	// client-side so `jobd submit -- bash` fails at exit 1 with guidance
	// instead of a round-trip; the server enforces the same rule. A
	// deliberately unconstrained non-cpu-queue submit opts in with
	// --cpu-only, which sets the validation-only body field.
	// --runtime counts as a dimension (brief M); --model/--arch count as
	// stated requirements (brief O).
	if rf.runtime != "" && rf.runtime != "cuda" && rf.runtime != "rocm" && rf.runtime != "none" {
		fmt.Fprintf(os.Stdout, "jobd submit: bad --runtime %q (want cuda|rocm|none)\n", rf.runtime)
		return exitUse
	}
	rf.model = strings.TrimSpace(rf.model)
	rf.arch = strings.TrimSpace(rf.arch)
	reqZero := rf.gpus == 0 && vramMB == 0 && rf.memMB == 0 && rf.cpus == 0 &&
		rf.tags == "" && rf.pin == "" && rf.runtime == "" &&
		rf.model == "" && rf.arch == ""
	if reqZero && *queue != "cpu" && !*cpuOnly {
		fmt.Fprintf(os.Stdout, "jobd submit: %s\n", api.ZeroRequirementsMessage)
		return exitUse
	}

	body := map[string]any{
		"idempotency_key": *idem,
		"queue":           *queue,
		"requirements": map[string]any{
			"gpus":          rf.gpus,
			"vram_each_mb":  vramMB,
			"mem_mb":        rf.memMB,
			"cpus":          rf.cpus,
			"tags":          parseComma(rf.tags),
			"host_pin":      rf.pin,
			"runtime":       rf.runtime,
			"model":         rf.model,
			"arch":          rf.arch,
			"allow_foreign": *allowForeign,
		},
		"command":          cmd,
		"est_duration_s":   estS,
		"deadline_s":       deadlineS,
		"stall_after_s":    stallS,
		"not_before":       nb,
		"depends_on":       deps,
		"may_preempt_tags": parseComma(*mayPreempt),
		"priority":         *priority,
		"submitter":        *submitter,
		"notify_url":       *notify,
	}
	// cleanup_orphans (brief R): default ON server-side. --no-cleanup-orphans
	// sends an explicit false (the opt-out); --cleanup-orphans sends an
	// explicit true (redundant with the default, kept for compatibility);
	// neither flag omits the field so the server-side default applies.
	switch {
	case *noCleanupOrphans:
		body["cleanup_orphans"] = false
	case *cleanupOrphans:
		body["cleanup_orphans"] = true
	}
	if *foreignPolicy != "" {
		body["foreign_policy"] = *foreignPolicy
	}
	if fitMarginMB > 0 {
		body["fit_margin_mb"] = fitMarginMB
	}
	if *cpuOnly {
		body["cpu_only"] = true // brief S: validation-only bypass, not persisted
	}
	if *lintOverride {
		body["lint_override"] = true // brief L: validation-only bypass, not persisted
	}
	b, err := json.Marshal(body)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd submit: encode body: %v\n", err)
		return exitUse
	}
	resp, code := call("POST", "/v1/jobs", b, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var m map[string]any
	if err := json.Unmarshal(resp, &m); err != nil {
		fmt.Fprintf(os.Stdout, "jobd submit: decode response: %v\n", err)
		return exitUse
	}
	fmt.Fprintf(os.Stdout, "submitted job %v (queue=%v state=%v duplicate=%v)\n",
		m["id"], m["queue"], m["state"], m["duplicate"])
	return exitOK
}

// ---------------------------------------------------------------- read verbs

func cmdStatus(argv []string) int {
	fs := newFlagSet("status")
	jf := jsonFlag(fs)
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd status <id> [--json]")
		return exitUse
	}
	resp, code := call("GET", "/v1/jobs/"+rest[0], nil, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var j map[string]any
	if err := json.Unmarshal(resp, &j); err != nil {
		fmt.Fprintf(os.Stdout, "jobd status: decode response: %v\n", err)
		return exitUse
	}
	keyvals([][2]string{
		{"id", fmt.Sprint(j["id"])},
		{"queue", fmt.Sprint(j["queue"])},
		{"state", fmt.Sprint(j["state"])},
		{"priority", fmt.Sprint(j["priority"])},
		{"submitter", fmt.Sprint(j["submitter"])},
		{"idempotency_key", fmt.Sprint(j["idempotency_key"])},
		{"command", strings.Join(toStrings(j["command"]), " ")},
		{"queued_at", prettyTime(asInt64(j["queued_at"]))},
		{"devices", strings.Join(toInt64Strings(j["device_ids"]), ",")},
		{"log_path", fmt.Sprint(j["log_path"])},
	})
	return exitOK
}

func cmdList(argv []string) int {
	fs := newFlagSet("list")
	jf := jsonFlag(fs)
	state := fs.String("state", "", "filter by state (queued|running|...)")
	queue := fs.String("queue", "", "filter by queue")
	if _, err := parseArgs(fs, argv); err != nil {
		return exitUse
	}
	q := ""
	var conds []string
	if *state != "" {
		conds = append(conds, "state="+*state)
	}
	if *queue != "" {
		conds = append(conds, "queue="+*queue)
	}
	if len(conds) > 0 {
		q = "?" + strings.Join(conds, "&")
	}
	resp, code := call("GET", "/v1/jobs"+q, nil, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var items []map[string]any
	if err := json.Unmarshal(resp, &items); err != nil {
		fmt.Fprintf(os.Stdout, "jobd list: decode response: %v\n", err)
		return exitUse
	}
	rows := make([][]string, 0, len(items))
	for _, j := range items {
		rows = append(rows, []string{
			fmt.Sprint(j["id"]), fmt.Sprint(j["queue"]), fmt.Sprint(j["state"]),
			fmt.Sprint(j["priority"]), fmt.Sprint(j["submitter"]),
			prettyTime(asInt64(j["queued_at"])),
		})
	}
	table([]string{"ID", "QUEUE", "STATE", "PRIORITY", "SUBMITTER", "QUEUED AT"}, rows)
	return exitOK
}

func cmdEstimate(argv []string) int {
	fs := newFlagSet("estimate")
	jf := jsonFlag(fs)
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd estimate <id> [--json]")
		return exitUse
	}
	resp, code := call("GET", "/v1/jobs/"+rest[0]+"/estimate", nil, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var e map[string]any
	if err := json.Unmarshal(resp, &e); err != nil {
		fmt.Fprintf(os.Stdout, "jobd estimate: decode response: %v\n", err)
		return exitUse
	}
	keyvals([][2]string{
		{"position", fmt.Sprint(e["position"])},
		{"queue_depth", fmt.Sprint(e["queue_depth"])},
		{"blockers", fmt.Sprint(e["blockers"])},
		{"projected_start", prettyTime(asInt64(e["projected_start"]))},
	})
	return exitOK
}

func cmdWhy(argv []string) int {
	fs := newFlagSet("why")
	jf := jsonFlag(fs)
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd why <id> [--json]")
		return exitUse
	}
	resp, code := call("GET", "/v1/jobs/"+rest[0]+"/why", nil, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var w map[string]any
	if err := json.Unmarshal(resp, &w); err != nil {
		fmt.Fprintf(os.Stdout, "jobd why: decode response: %v\n", err)
		return exitUse
	}
	keyvals([][2]string{
		{"reason", fmt.Sprint(w["reason"])},
		{"detail", fmt.Sprint(w["detail"])},
	})
	return exitOK
}

func cmdLogs(argv []string) int {
	fs := newFlagSet("logs")
	jf := jsonFlag(fs)
	offset := fs.Int64("offset", 0, "byte offset into the log")
	follow := fs.Bool("follow", false, "poll for new log bytes until the job reaches a terminal state")
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd logs <id> [--offset N] [--follow] [--json]")
		return exitUse
	}
	if !*follow {
		resp, code := call("GET", fmt.Sprintf("/v1/jobs/%s/logs?offset=%d", rest[0], *offset), nil, *jf)
		if code != exitOK {
			return code
		}
		var l map[string]any
		if err := json.Unmarshal(resp, &l); err != nil {
			fmt.Fprintf(os.Stdout, "jobd logs: decode response: %v\n", err)
			return exitUse
		}
		if *jf {
			return exitOK
		}
		fmt.Print(fmt.Sprint(l["data"]))
		return exitOK
	}
	// --follow: incremental read loop; offset advances with each batch,
	// stop when the job is terminal (raw output; --json is ignored).
	off := *offset
	for {
		resp, code := call("GET", fmt.Sprintf("/v1/jobs/%s/logs?offset=%d", rest[0], off), nil, false)
		if code != exitOK {
			return code
		}
		var l map[string]any
		if err := json.Unmarshal(resp, &l); err != nil {
			fmt.Fprintf(os.Stdout, "jobd logs: decode response: %v\n", err)
			return exitUse
		}
		fmt.Print(fmt.Sprint(l["data"]))
		if n, ok := l["offset"].(float64); ok {
			off = int64(n)
		}
		st, code := call("GET", fmt.Sprintf("/v1/jobs/%s", rest[0]), nil, true)
		if code != exitOK {
			return code
		}
		var j struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(st, &j); err != nil {
			fmt.Fprintf(os.Stdout, "jobd logs: decode status: %v\n", err)
			return exitUse
		}
		switch j.State {
		case "done", "failed", "canceled", "preempted", "timed_out":
			return exitOK
		}
		time.Sleep(2 * time.Second)
	}
}

func cmdCancel(argv []string) int {
	fs := newFlagSet("cancel")
	jf := jsonFlag(fs)
	actor := fs.String("actor", "", "actor recorded in the event log (default: $JOBD_ACTOR when set)")
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd cancel <id> [--json]")
		return exitUse
	}
	body, _ := json.Marshal(map[string]any{"actor": *actor})
	resp, code := call("POST", "/v1/jobs/"+rest[0]+"/cancel", body, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var m map[string]any
	_ = json.Unmarshal(resp, &m)
	fmt.Fprintf(os.Stdout, "job %v state=%v\n", m["id"], m["state"])
	return exitOK
}

// cmdBeat posts a progress heartbeat: jobd beat <id> [--actor WHO] [--json].
func cmdBeat(argv []string) int {
	fs := newFlagSet("beat")
	jf := jsonFlag(fs)
	actor := fs.String("actor", "", "actor recorded in the event log (default: $JOBD_ACTOR when set)")
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd beat <id> [--json]")
		return exitUse
	}
	body, _ := json.Marshal(map[string]any{"actor": *actor})
	resp, code := call("POST", "/v1/jobs/"+rest[0]+"/beat", body, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var m map[string]any
	_ = json.Unmarshal(resp, &m)
	fmt.Fprintf(os.Stdout, "job %s beat recorded\n", rest[0])
	return exitOK
}

func cmdMove(argv []string) int {
	fs := newFlagSet("move")
	jf := jsonFlag(fs)
	actor := fs.String("actor", "", "actor recorded in the event log (default: $JOBD_ACTOR when set)")
	rest, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(rest) != 2 {
		fmt.Fprintln(os.Stdout, "usage: jobd move <id> <position> [--json]")
		return exitUse
	}
	pos, err := strconv.ParseInt(rest[1], 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd move: bad position %q\n", rest[1])
		return exitUse
	}
	body, _ := json.Marshal(map[string]any{"position": pos, "actor": *actor})
	resp, code := call("POST", "/v1/jobs/"+rest[0]+"/move", body, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var m map[string]any
	_ = json.Unmarshal(resp, &m)
	fmt.Fprintf(os.Stdout, "job %v moved to position %v\n", m["id"], m["position"])
	return exitOK
}

// ---------------------------------------------------------------- fleet

func cmdHosts(argv []string) int {
	// hosts add <name> <ssh_target> [--port N] [--tags a,b] registers a host.
	if len(argv) > 0 && argv[0] == "add" {
		return cmdHostAdd(argv[1:])
	}
	fs := newFlagSet("hosts")
	jf := jsonFlag(fs)
	if _, err := parseArgs(fs, argv); err != nil {
		return exitUse
	}
	resp, code := call("GET", "/v1/hosts", nil, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var hosts []map[string]any
	if err := json.Unmarshal(resp, &hosts); err != nil {
		fmt.Fprintf(os.Stdout, "jobd hosts: decode response: %v\n", err)
		return exitUse
	}
	rows := make([][]string, 0, len(hosts))
	for _, h := range hosts {
		rows = append(rows, []string{
			fmt.Sprint(h["id"]), fmt.Sprint(h["name"]),
			fmt.Sprint(h["ssh_target"]), fmt.Sprint(h["state"]),
			prettyTime(asInt64(h["last_probe_at"])),
		})
	}
	table([]string{"ID", "NAME", "SSH TARGET", "STATE", "LAST PROBE"}, rows)
	return exitOK
}

// cmdHostAdd registers a host: jobd hosts add <name> <ssh_target> [--port N] [--tags a,b]
func cmdHostAdd(argv []string) int {
	fs := newFlagSet("hosts add")
	port := fs.Int("port", 22, "ssh port")
	tags := fs.String("tags", "", "comma-separated tags")
	rest, err := parseArgs(fs, argv)
	if err != nil || len(rest) < 2 {
		fmt.Fprintln(os.Stdout, "usage: jobd hosts add <name> <ssh_target> [--port N] [--tags a,b]")
		return exitUse
	}
	body := map[string]any{
		"name":       rest[0],
		"ssh_target": rest[1],
		"ssh_port":   *port,
		"actor":      "cli",
	}
	if *tags != "" {
		body["tags"] = strings.Split(*tags, ",")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd hosts add: encode body: %v\n", err)
		return exitUse
	}
	if _, code := call("POST", "/v1/hosts", payload, false); code != exitOK {
		return code
	}
	fmt.Fprintf(os.Stdout, "host %s registered\n", rest[0])
	return exitOK
}

func cmdDevices(argv []string) int {
	fs := newFlagSet("devices")
	jf := jsonFlag(fs)
	if _, err := parseArgs(fs, argv); err != nil {
		return exitUse
	}
	resp, code := call("GET", "/v1/devices", nil, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var devs []map[string]any
	if err := json.Unmarshal(resp, &devs); err != nil {
		fmt.Fprintf(os.Stdout, "jobd devices: decode response: %v\n", err)
		return exitUse
	}
	rows := make([][]string, 0, len(devs))
	for _, d := range devs {
		rows = append(rows, []string{
			fmt.Sprint(d["id"]), fmt.Sprint(d["host_id"]),
			fmt.Sprint(d["device_key"]), fmt.Sprint(d["model"]),
			capabilityCell(d["tags"]),
			fmt.Sprint(orDash(d["vram_free_mb"])), fmt.Sprint(d["state"]),
			fmt.Sprint(d["fenced"]),
			fmt.Sprint(orDash(d["foreign_occupied"])),
			fmt.Sprint(orDash(d["last_seen_pid_summary"])),
			probeAge(d["last_probe_at"]),
		})
	}
	table([]string{"ID", "HOST", "DEVICE", "MODEL", "CAP", "VRAM FREE MB", "STATE", "FENCED", "FOREIGN", "OCCUPIED", "AGE"}, rows)
	return exitOK
}

// capabilityCell renders a device's capability auto-tags (arch:<x>/
// runtime:<x>/model:<x>, brief O) compactly for the human devices table:
// the arch (or "-"), then runtime. Operators target by these values via
// --model/--arch, never by the ordinal DEVICE column (probe-order, not
// stable across hardware changes).
func capabilityCell(tagsV any) string {
	arch, runtime := "-", "-"
	for _, t := range toStrings(tagsV) {
		if v, ok := strings.CutPrefix(t, "arch:"); ok {
			arch = v
		}
		if v, ok := strings.CutPrefix(t, "runtime:"); ok {
			runtime = v
		}
	}
	return arch + "/" + runtime
}

// probeAge renders seconds since the last successful probe as a compact
// Go duration ("3m12s"); null/absent last_probe_at -> "-".
func probeAge(v any) string {
	secs := asInt64(v)
	if secs == nil || *secs <= 0 {
		return "-"
	}
	age := time.Now().Unix() - *secs
	if age < 0 {
		age = 0
	}
	return (time.Duration(age) * time.Second).String()
}

// cmdDevice is the device admin verb: jobd device config <ext_id>
// [--max-concurrent N] [--tags a,b].
func cmdDevice(argv []string) int {
	if len(argv) > 0 && argv[0] == "config" {
		return cmdDeviceConfig(argv[1:])
	}
	fmt.Fprintln(os.Stdout, "usage: jobd device config <ext_id> [--max-concurrent N] [--tags a,b] [--json]")
	return exitUse
}

// cmdDeviceConfig posts POST /v1/devices/{ext_id}/config: jobd device
// config <ext_id> [--max-concurrent N] [--tags a,b] [--json].
func cmdDeviceConfig(argv []string) int {
	fs := newFlagSet("device config")
	jf := jsonFlag(fs)
	maxConcurrent := fs.Int("max-concurrent", 0, "max concurrent jobs on this device (0 = leave unchanged)")
	tags := fs.String("tags", "", "comma-separated device tags (replaces stored tags)")
	rest, err := parseArgs(fs, argv)
	if err != nil || len(rest) != 1 {
		fmt.Fprintln(os.Stdout, "usage: jobd device config <ext_id> [--max-concurrent N] [--tags a,b] [--json]")
		return exitUse
	}
	body := map[string]any{"actor": "cli"}
	if *maxConcurrent > 0 {
		body["max_concurrent"] = *maxConcurrent
	}
	if *tags != "" {
		body["tags"] = parseComma(*tags)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd device config: encode body: %v\n", err)
		return exitUse
	}
	_, code := call("POST", "/v1/devices/"+url.PathEscape(rest[0])+"/config", payload, *jf)
	if code != exitOK {
		return code
	}
	fmt.Fprintf(os.Stdout, "device %s configured\n", rest[0])
	return exitOK
}

// ---------------------------------------------------------------- leases

func cmdLease(argv []string) int {
	sub := ""
	rest := argv
	if len(argv) > 0 {
		sub, rest = argv[0], argv[1:]
	}
	switch sub {
	case "acquire":
		fs := newFlagSet("lease acquire")
		jf := jsonFlag(fs)
		holder := fs.String("holder", "", "lease holder identity")
		devices := fs.String("devices", "", "comma-separated device keys")
		tag := fs.String("tag", "", "comma-separated lease tags")
		expiresIn := fs.String("expires-in", "", "lease TTL (45m | 2700s | 2h); past it the lease expires")
		if _, err := parseArgs(fs, rest); err != nil {
			return exitUse
		}
		if *holder == "" || *devices == "" {
			fmt.Fprintln(os.Stdout, "usage: jobd lease acquire --holder <who> --devices a,b [--tag interruptible] [--expires-in 30m] [--json]")
			return exitUse
		}
		body := map[string]any{
			"holder":     *holder,
			"device_ids": parseComma(*devices),
			"tags":       parseComma(*tag),
		}
		if *expiresIn != "" {
			secs, err := parseDurationS(*expiresIn)
			if err != nil {
				fmt.Fprintf(os.Stdout, "jobd lease acquire: %v\n", err)
				return exitUse
			}
			body["expires_in_s"] = secs
		}
		payload, _ := json.Marshal(body)
		resp, code := call("POST", "/v1/leases", payload, *jf)
		if code != exitOK {
			return code
		}
		if *jf {
			return exitOK
		}
		var m map[string]any
		_ = json.Unmarshal(resp, &m)
		fmt.Fprintf(os.Stdout, "lease %v acquired\n", m["id"])
		return exitOK
	case "list":
		fs := newFlagSet("lease list")
		jf := jsonFlag(fs)
		state := fs.String("state", "", "filter by lease state (held|released|revoked|expired); empty = all states")
		if _, err := parseArgs(fs, rest); err != nil {
			return exitUse
		}
		q := ""
		if *state != "" {
			q = "?state=" + url.QueryEscape(*state)
		}
		resp, code := call("GET", "/v1/leases"+q, nil, *jf)
		if code != exitOK {
			return code
		}
		if *jf {
			return exitOK
		}
		var items []map[string]any
		if err := json.Unmarshal(resp, &items); err != nil {
			fmt.Fprintf(os.Stdout, "jobd lease list: decode response: %v\n", err)
			return exitUse
		}
		rows := make([][]string, 0, len(items))
		for _, l := range items {
			rows = append(rows, []string{
				fmt.Sprint(l["id"]), fmt.Sprint(l["holder"]),
				strings.Join(toStrings(l["device_ids"]), ","),
				strings.Join(toStrings(l["tags"]), ","),
				prettyTime(asInt64(l["acquired_at"])),
				prettyTime(asInt64(l["released_at"])),
				prettyTime(asInt64(l["expires_at"])),
				fmt.Sprint(l["state"]),
			})
		}
		table([]string{"ID", "HOLDER", "DEVICES", "TAGS", "ACQUIRED", "RELEASED", "EXPIRES", "STATE"}, rows)
		return exitOK
	case "release", "renew":
		fs := newFlagSet("lease " + sub)
		jf := jsonFlag(fs)
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return exitUse
		}
		rest = pos
		if len(rest) != 1 {
			fmt.Fprintf(os.Stdout, "usage: jobd lease %s <id> [--json]\n", sub)
			return exitUse
		}
		resp, code := call("POST", "/v1/leases/"+rest[0]+"/"+sub, []byte("{}"), *jf)
		if code != exitOK {
			return code
		}
		if *jf {
			return exitOK
		}
		var m map[string]any
		_ = json.Unmarshal(resp, &m)
		fmt.Fprintf(os.Stdout, "lease %v state=%v\n", m["id"], m["state"])
		return exitOK
	default:
		fmt.Fprintln(os.Stdout, "usage: jobd lease acquire|release|renew|list [flags]")
		return exitUse
	}
}

// ---------------------------------------------------------------- fences

func cmdFence(argv []string) int {
	if len(argv) > 0 && argv[0] == "clear" {
		fs := newFlagSet("fence clear")
		jf := jsonFlag(fs)
		rest, err := parseArgs(fs, argv[1:])
		if err != nil {
			return exitUse
		}
		if len(rest) != 1 {
			fmt.Fprintln(os.Stdout, "usage: jobd fence clear <id> [--json]")
			return exitUse
		}
		resp, code := call("POST", "/v1/fences/"+rest[0]+"/clear", []byte("{}"), *jf)
		if code != exitOK {
			return code
		}
		if *jf {
			return exitOK
		}
		var m map[string]any
		_ = json.Unmarshal(resp, &m)
		fmt.Fprintf(os.Stdout, "fence %v state=%v\n", m["id"], m["state"])
		return exitOK
	}
	if len(argv) > 0 && argv[0] == "list" {
		fs := newFlagSet("fence list")
		jf := jsonFlag(fs)
		state := fs.String("state", "", "filter by fence state (active|cleared); empty = all states")
		if _, err := parseArgs(fs, argv[1:]); err != nil {
			return exitUse
		}
		q := ""
		if *state != "" {
			q = "?state=" + url.QueryEscape(*state)
		}
		resp, code := call("GET", "/v1/fences"+q, nil, *jf)
		if code != exitOK {
			return code
		}
		if *jf {
			return exitOK
		}
		var items []map[string]any
		if err := json.Unmarshal(resp, &items); err != nil {
			fmt.Fprintf(os.Stdout, "jobd fence list: decode response: %v\n", err)
			return exitUse
		}
		rows := make([][]string, 0, len(items))
		for _, f := range items {
			rows = append(rows, []string{
				fmt.Sprint(f["id"]),
				strings.Join(toStrings(f["device_ids"]), ","),
				fmt.Sprint(f["reason"]),
				fmt.Sprint(f["actor"]),
				prettyTime(asInt64(f["created_at"])),
				prettyTime(asInt64(f["until"])),
				prettyTime(asInt64(f["cleared_at"])),
				fmt.Sprint(f["state"]),
			})
		}
		table([]string{"ID", "DEVICES", "REASON", "ACTOR", "CREATED", "UNTIL", "CLEARED", "STATE"}, rows)
		return exitOK
	}

	fs := newFlagSet("fence")
	jf := jsonFlag(fs)
	reason := fs.String("reason", "", "why the devices are fenced")
	until := fs.String("until", "", "expiry: HH:MM | RFC3339 | unix")
	actor := fs.String("actor", "", "actor recorded in the event log (default: $JOBD_ACTOR when set)")
	devices, err := parseArgs(fs, argv)
	if err != nil {
		return exitUse
	}
	if len(devices) == 0 {
		fmt.Fprintln(os.Stdout, "usage: jobd fence <device...> --reason TEXT [--until ...] [--json] | fence clear <id> | fence list")
		return exitUse
	}
	var untilS *int64
	if *until != "" {
		secs, err := parseTimeArg(*until)
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd fence: %v\n", err)
			return exitUse
		}
		untilS = &secs
	}
	body, _ := json.Marshal(map[string]any{
		"device_ids": devices,
		"reason":     *reason,
		"until":      untilS,
		"actor":      *actor,
	})
	resp, code := call("POST", "/v1/fences", body, *jf)
	if code != exitOK {
		return code
	}
	if *jf {
		return exitOK
	}
	var m map[string]any
	_ = json.Unmarshal(resp, &m)
	fmt.Fprintf(os.Stdout, "fence %v set on %s\n", m["id"], strings.Join(devices, ","))
	return exitOK
}

// ---------------------------------------------------------------- serve

// cmdServe wires the broker stack (store + transport + scheduler +
// api.Service) exactly like the api fixtures and runs ServeLoop plus
// the HTTP listener until interrupted.
func cmdServe(argv []string) int {
	fs := newFlagSet("serve")
	addr := fs.String("addr", "127.0.0.1:7677", "listen address")
	db := fs.String("db", filepath.Join(homeDir(), ".gpu-jobd", "state.db"), "sqlite database path")
	tr := fs.String("transport", envOr("GPUJOBD_TRANSPORT", "ssh"), "transport: ssh | fake")
	if _, err := parseArgs(fs, argv); err != nil {
		return exitUse
	}
	if *tr != "ssh" && *tr != "fake" {
		fmt.Fprintf(os.Stdout, "jobd serve: bad --transport %q (want ssh|fake)\n", *tr)
		return exitUse
	}
	if *tr == "fake" && !testingUnderGoTest() {
		fmt.Fprintln(os.Stdout, "jobd serve: WARNING: fake transport selected outside tests; jobs will not really run")
	}

	st, err := store.Open(*db)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd serve: store.Open(%s): %v\n", *db, err)
		return exitConn
	}
	defer func() { _ = st.Close() }()

	var tp transport.Transport
	if *tr == "fake" {
		tp = transport.NewFake()
	} else {
		ssh, err := transport.NewSSH(transport.Config{})
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd serve: transport.NewSSH: %v\n", err)
			return exitConn
		}
		tp = ssh
	}

	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60,
		PollIntervalS:  1,
		GraceTermS:     10,
		Backfill:       true,
		// Brief T: idle-lease expiry knobs (JOBD_LEASE_IDLE_S seconds,
		// default 600, 0 disables; JOBD_LEASE_IDLE_LOAD1, default 1.0).
		LeaseIdleS: envIntOr("JOBD_LEASE_IDLE_S", 600),
		IdleLoad1:  envFloatOr("JOBD_LEASE_IDLE_LOAD1", 1.0),
	})
	hosts, err := st.ListHosts()
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd serve: ListHosts: %v\n", err)
		return exitConn
	}
	for _, h := range hosts {
		if err := sched.RegisterHost(h); err != nil {
			fmt.Fprintf(os.Stdout, "jobd serve: RegisterHost(%s): %v\n", h.Name, err)
			return exitConn
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	svc := api.NewService(st, sched)
	srv := api.NewServer(svc, *addr)
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	loopErr := make(chan error, 1)
	go func() { loopErr <- svc.ServeLoop(ctx) }()

	fmt.Fprintf(os.Stdout, "jobd serve: listening on %s (transport=%s db=%s)\n", *addr, *tr, *db)
	// Web UI notice (contract W1): literal per brief — never reveals
	// whether JOBD_WEB_PASS was overridden.
	fmt.Fprintf(os.Stdout, "jobd serve: web UI: http://%s/ (user from env, default admin)\n", *addr)
	select {
	case err := <-errCh:
		fmt.Fprintf(os.Stdout, "jobd serve: %v\n", err)
		stop()
		return exitConn
	case err := <-loopErr:
		if err != nil && err != context.Canceled {
			fmt.Fprintf(os.Stdout, "jobd serve: loop: %v\n", err)
			return exitConn
		}
	}
	_ = srv.Close()
	fmt.Fprintln(os.Stdout, "jobd serve: stopped")
	return exitOK
}

// ---------------------------------------------------------------- helpers

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envIntOr reads an integer env override (brief T lease-idle knobs);
// unset/invalid falls back to def.
func envIntOr(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// envFloatOr reads a float env override; unset/invalid falls back to def.
func envFloatOr(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// testingUnderGoTest reports whether the binary is running under go
// test (used only to soften the fake-transport warning).
func testingUnderGoTest() bool {
	return flag.Lookup("test.v") != nil
}

func asInt64(v any) *int64 {
	switch t := v.(type) {
	case float64:
		n := int64(t)
		return &n
	case int64:
		return &t
	case int:
		n := int64(t)
		return &n
	default:
		return nil
	}
}

func toStrings(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		out = append(out, fmt.Sprint(e))
	}
	return out
}

func toInt64Strings(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		out = append(out, fmt.Sprintf("%v", e))
	}
	return out
}

func orDash(v any) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprint(v)
}
