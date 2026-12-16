package transport

// probe.go implements the F6 probe-output parsers (leaf 02-probes.md):
// nvidia-smi CSV, rocm-smi JSON, and sysctl / proc output. All parsers
// are pure (no I/O) and total (no panic on any input): malformed lines
// are skipped silently, and wholly unparseable input yields an error.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ParseNvidiaSmi parses `nvidia-smi --query-gpu=index,name,memory.total,
// memory.free --format=csv,noheader,nounits` output into DeviceReports.
// Header lines, blank lines, and malformed rows are skipped without
// error; input with no valid GPU rows is an error.
func ParseNvidiaSmi(b []byte) ([]DeviceReport, error) {
	reports, _, err := ParseNvidiaSmiWithUUIDs(b)
	return reports, err
}

// ParseNvidiaSmiWithUUIDs parses nvidia-smi GPU CSV output that carries an
// optional 5th `gpu_uuid` column
// (`--query-gpu=index,name,memory.total,memory.free,gpu_uuid`). It returns
// the DeviceReports (UUID populated when the column is present) plus a
// gpu_uuid -> device Key map used to attribute compute-app rows from
// `nvidia-smi --query-compute-apps=gpu_uuid,...` to probed devices.
// 4-field rows (no uuid column) parse exactly as in ParseNvidiaSmi and
// simply contribute no uuid mapping.
func ParseNvidiaSmiWithUUIDs(b []byte) ([]DeviceReport, map[string]string, error) {
	var reports []DeviceReport
	uuidToKey := make(map[string]string)
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 4 {
			continue // header, garbage, or truncated row
		}
		total, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		if err != nil {
			continue
		}
		free, err := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
		if err != nil {
			continue
		}
		t, f := total, free // capture for pointers
		r := DeviceReport{
			Key:         strings.TrimSpace(fields[0]),
			Model:       strings.TrimSpace(fields[1]),
			Runtime:     "cuda",
			VRAMTotalMB: &t,
			VRAMFreeMB:  &f,
		}
		if len(fields) >= 5 {
			r.UUID = strings.TrimSpace(fields[4])
			if r.UUID != "" && !strings.EqualFold(r.UUID, "[N/A]") {
				uuidToKey[r.UUID] = r.Key
			}
		}
		reports = append(reports, r)
	}
	if len(reports) == 0 {
		return nil, nil, fmt.Errorf("transport: nvidia-smi output has no valid GPU rows")
	}
	return reports, uuidToKey, nil
}

// ForeignCatchAllKey is the map key used by the foreign-process parsers
// for processes that cannot be attributed to a specific probed device.
// assembleInventory routes everything under this key (and any key that
// matches no device) into DeviceInventory.HostForeign instead of lying
// about which card holds the process.
const ForeignCatchAllKey = "*"

// ParseNvidiaApps parses `nvidia-smi --query-compute-apps=gpu_uuid,pid,
// process_name,used_memory --format=csv,noheader,nounits` output into
// foreign processes keyed by device Key (via the uuidToKey mapping built
// from the main nvidia-smi query). Processes whose gpu_uuid is not in the
// mapping are returned under ForeignCatchAllKey rather than guessed.
//
// The parser is tolerant: header/blank/malformed rows are skipped, a
// non-numeric used_memory ("[N/A]") yields VRAMMB 0, and process names
// containing commas survive. Rows with no parseable pid are dropped.
// A wholly empty output (tool absent or no processes — both arrive as an
// empty section because the probe command ends in `|| true`) yields a nil
// map: unknown occupancy, distinct from a non-nil map with no rows.
func ParseNvidiaApps(b []byte, uuidToKey map[string]string) (map[string][]ForeignProcess, error) {
	var out map[string][]ForeignProcess
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 4 {
			continue // header, garbage, or truncated row
		}
		uuid := strings.TrimSpace(fields[0])
		pid, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err != nil || pid <= 0 {
			continue
		}
		if out == nil {
			out = make(map[string][]ForeignProcess)
		}
		key, ok := uuidToKey[uuid]
		if !ok {
			key = ForeignCatchAllKey
		}
		// used_memory is the last column; everything between the pid
		// and it is the process name (nvidia quotes none, and names may
		// contain commas).
		mem, _ := strconv.ParseInt(strings.TrimSpace(fields[len(fields)-1]), 10, 64)
		name := strings.TrimSpace(strings.Join(fields[2:len(fields)-1], ","))
		out[key] = append(out[key], ForeignProcess{PID: pid, Name: name, VRAMMB: mem})
	}
	return out, nil
}

// rocmSmiJSON is the fixture shape of `rocm-smi --showmeminfo vram --json`:
// card keys map to objects with an optional "vram" object (string or
// number total/used/free values) and an optional "name". The second JSON
// document from `rocm-smi --showproductname --json` uses the same card
// keys with descriptive fields ("Card Series", ...) - its entries are
// merged into the memory-shape cards by key before parsing.
type rocmSmiJSON map[string]map[string]any

// ParseRocmSmiJSON parses `rocm-smi --showmeminfo vram --json` (optionally
// followed by `rocm-smi --showproductname --json` in the same stream) into
// DeviceReports. Cards with missing or empty vram values get nil VRAM
// pointers; malformed JSON is an error.
func ParseRocmSmiJSON(b []byte) ([]DeviceReport, error) {
	cards := mergeRocmSmiDocs(b)
	if len(cards) == 0 {
		return nil, fmt.Errorf("transport: rocm-smi JSON has no cards")
	}

	var reports []DeviceReport
	for key, card := range cards {
		r := DeviceReport{Key: key, Model: key, Runtime: "rocm"}
		if name, ok := cardString(card, "name"); ok && name != "" {
			r.Model = name
		}
		if series, ok := cardString(card, "Card Series"); ok && series != "" {
			r.Model = series
		}
		// Brief O: `rocm-smi --showproductname --json` (merged into the
		// same card entries above) carries "GFX Version" — the card's
		// compute architecture (e.g. gfx1201 on the R9700, gfx1151 on
		// Strix Halo). This is the authoritative arch source; the
		// scheduler only falls back to its model table when a probe
		// reports none.
		if gfx, ok := cardString(card, "GFX Version"); ok {
			r.Arch = strings.ToLower(strings.TrimSpace(gfx))
		}
		if vram, ok := card["vram"].(map[string]any); ok {
			if v, ok := cardValue(vram, "total"); ok {
				r.VRAMTotalMB = &v
			}
			if v, ok := cardValue(vram, "free"); ok {
				r.VRAMFreeMB = &v
			}
		} else if total, ok := cardValue(card, "VRAM Total Memory (B)"); ok {
			// Real rocm-smi --showmeminfo vram shape: flat per-card keys
			// in bytes. Free = total - used (used missing -> free=total).
			// Values convert bytes -> MiB to match DeviceReport units.
			const mib = int64(1024 * 1024)
			totalMB := total / mib
			r.VRAMTotalMB = &totalMB
			freeMB := totalMB
			if used, ok := cardValue(card, "VRAM Total Used Memory (B)"); ok && used < total {
				freeMB = (total - used) / mib
			}
			r.VRAMFreeMB = &freeMB
		}
		reports = append(reports, r)
	}
	return reports, nil
}

// ParseRocmPIDsJSON parses `rocm-smi --showpids --json` output into
// foreign processes. Tool versions differ (entries nested under a
// "taskinfo" object, keyed by pid or by engine index, or flat at the top
// level), so the walk is structural: any JSON object that carries a
// parseable "pid" field becomes a ForeignProcess, taking "process_name"
// (or "name") when present. VRAM usage is not reliably reported by
// --showpids, so VRAMMB stays 0 (unknown) unless a numeric
// "memory_usage" field is present and parseable.
//
// Card attribution: an entry naming its card via a "card" field that
// matches one of the probed card keys (rocm device keys are "card0"...)
// is keyed by that card; everything else is keyed under
// ForeignCatchAllKey ("*", host-wide) so unattributed processes become
// visible without lying about which card holds them.
//
// Occupancy semantics (issue #94 class, fix 2026-12): a non-nil map with
// no entries is an AUTHORITATIVE CLEAN verdict, not unknown. Idle
// rocm-smi --showpids legitimately produces empty output or "{}" — and
// tool-absent ambiguity is resolved upstream by assembleInventory's
// rocmProbed gate (a host with no rocm-smi never lists cards), so here a
// silent parse means "no compute processes" and must clear a stale
// occupied mark. Output containing no JSON document at all (garbage or a
// crash banner without --json payload), or a JSON document that fails to
// decode, is an error = unknown. Leading non-JSON noise (version banners,
// WARN lines, a TTY table header) before the JSON is skipped.
func ParseRocmPIDsJSON(b []byte) (map[string][]ForeignProcess, error) {
	out := make(map[string][]ForeignProcess)
	doc := bytes.TrimSpace(minusRocmJSON(b))
	if len(doc) == 0 {
		return out, nil // silent (empty) output from a live tool: no processes
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	sawEntry := false
	for dec.More() {
		var root any
		if err := dec.Decode(&root); err != nil {
			if !sawEntry {
				return nil, fmt.Errorf("transport: rocm-smi --showpids JSON: %w", err)
			}
			break // trailing garbage after valid docs: keep what decoded
		}
		sawEntry = true
		walkRocmPIDs(root, out)
	}
	if !sawEntry {
		return nil, fmt.Errorf("transport: rocm-smi --showpids JSON: no JSON document")
	}
	return out, nil
}

// minusRocmJSON returns b from the first JSON object/array opener onward,
// skipping any leading non-JSON lines rocm-smi prints before its JSON
// (version banners, "WARN" lines). If no opener exists the input is
// returned unchanged (banner-only / empty cases are handled by the
// caller's decode attempt).
func minusRocmJSON(b []byte) []byte {
	i := bytes.IndexByte(b, '{')
	j := bytes.IndexByte(b, '[')
	switch {
	case i < 0 && j < 0:
		return b
	case i < 0:
		return b[j:]
	case j < 0:
		return b[i:]
	case i < j:
		return b[i:]
	default:
		return b[j:]
	}
}

// walkRocmPIDs recursively visits JSON objects, collecting any that look
// like a process entry (have a numeric "pid" field, or a map key of the
// real-rocm-smi "PID<pid>" flat-string shape). Visits are depth-first;
// an entry object's own children are not re-visited as entries, so
// nesting oddities cannot double-count.
func walkRocmPIDs(v any, out map[string][]ForeignProcess) {
	switch node := v.(type) {
	case map[string]any:
		if fp, key, ok := rocmPidEntry(node); ok {
			out[key] = append(out[key], fp)
			return
		}
		for k, child := range node {
			// Live `rocm-smi --showpids --json` shape (borg capture
			// 2026-12-16): {"system":{"PID1518":"vllm, 0, 2097152, 0,
			// unknown", ...}} — pid lives in the KEY and the value is a
			// comma string, not an object with a numeric "pid" field.
			// Without this branch the parse returns an empty map, which
			// upstream reads as an AUTHORITATIVE CLEAN verdict while the
			// host is busy. Treat the entry as consumed (no recursion
			// into its value).
			if s, isStr := child.(string); isStr {
				if fp, ok := rocmPidFlatEntry(k, s); ok {
					// No card attribution: the index field inside the
					// string is NOT reliably our cardN key — the live
					// capture reported the 31.5GB engine (which sits on
					// card0 R9700) with idx=1, while our card1 is a
					// 512MB iGPU. Guessing from idx would lie, so the
					// process goes host-wide under the catch-all key.
					out[ForeignCatchAllKey] = append(out[ForeignCatchAllKey], fp)
					continue
				}
			}
			walkRocmPIDs(child, out)
		}
	case []any:
		for _, child := range node {
			walkRocmPIDs(child, out)
		}
	}
}

// rocmPidFlatEntry parses the real rocm-smi --showpids flat-string entry:
// key "PID<pid>", value "<name>, <idx>, <used_bytes>, <n>, <label>". The
// pid comes from the key; Name is field 0 and VRAMMB is field 2 converted
// bytes -> MiB (missing/unparseable field 2 leaves VRAMMB 0 = unknown).
// ok is false unless the key matches ^PID[0-9]+$ with a positive pid.
func rocmPidFlatEntry(key, value string) (ForeignProcess, bool) {
	if !strings.HasPrefix(key, "PID") {
		return ForeignProcess{}, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(key[len("PID"):]))
	if err != nil || pid <= 0 {
		return ForeignProcess{}, false
	}
	fields := strings.Split(value, ",")
	name := strings.TrimSpace(fields[0])
	if name == "" || strings.EqualFold(name, "unknown") {
		name = ""
	}
	fp := ForeignProcess{PID: pid, Name: name}
	// Field 1 is the engine index (unreliable, deliberately ignored — see
	// walkRocmPIDs); field 2 is used VRAM in bytes.
	if len(fields) >= 3 {
		if bytesUsed, perr := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64); perr == nil && bytesUsed > 0 {
			fp.VRAMMB = bytesUsed / bytesPerMiB
		}
	}
	return fp, true
}

// rocmPidEntry converts an object with a parseable "pid" field into a
// ForeignProcess plus its attribution key (card key or
// ForeignCatchAllKey). ok is false for non-process objects.
func rocmPidEntry(obj map[string]any) (ForeignProcess, string, bool) {
	pid, ok := rocmPidNumber(obj["pid"])
	if !ok || pid <= 0 {
		return ForeignProcess{}, "", false
	}
	fp := ForeignProcess{PID: pid}
	for _, nameField := range []string{"process_name", "name"} {
		if s, ok := obj[nameField].(string); ok && strings.TrimSpace(s) != "" {
			fp.Name = strings.TrimSpace(s)
			break
		}
	}
	if mem, ok := cardValue(obj, "memory_usage"); ok && mem > 0 {
		fp.VRAMMB = mem
	}
	key := ForeignCatchAllKey
	if card, ok := obj["card"].(string); ok && strings.HasPrefix(card, "card") {
		key = card
	}
	return fp, key, true
}

// rocmPidNumber accepts a pid encoded as a JSON number or a numeric
// string (rocm-smi emits both across versions).
func rocmPidNumber(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), n >= 1
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false
		}
		return parsed, parsed >= 1
	default:
		return 0, false
	}
}

// mergeRocmSmiDocs unmarshals every concatenated JSON object in b (the
// probe concatenates the --showmeminfo and --showproductname documents)
// and merges them by card key.
func mergeRocmSmiDocs(b []byte) rocmSmiJSON {
	merged := rocmSmiJSON{}
	dec := json.NewDecoder(bytes.NewReader(b))
	for dec.More() {
		var doc rocmSmiJSON
		if err := dec.Decode(&doc); err != nil {
			break // trailing non-JSON (e.g. missing tool output) - keep what we have
		}
		for k, v := range doc {
			if existing, ok := merged[k]; ok {
				for fk, fv := range v {
					existing[fk] = fv
				}
			} else {
				merged[k] = v
			}
		}
	}
	return merged
}

// cardString extracts a string field from a card object.
func cardString(card map[string]any, field string) (string, bool) {
	s, ok := card[field].(string)
	return s, ok
}

// cardValue extracts an int64 MiB value from a vram object. Values may
// be JSON strings ("32768") or numbers; empty/invalid values yield ok=false.
func cardValue(vram map[string]any, field string) (int64, bool) {
	switch v := vram[field].(type) {
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	case float64:
		return int64(v), true
	default:
		return 0, false
	}
}

const bytesPerMiB = 1024 * 1024

// ParseLoad1 extracts the host's 1-minute load average from the probe's
// SYSCTL section (key "load.load1", a float like "3.14" or "0.00").
// Absent key, empty value, or unparseable value -> -1 (unknown). Total:
// never panics.
func ParseLoad1(b []byte) float64 {
	for _, line := range strings.Split(string(b), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found || strings.TrimSpace(key) != "load.load1" {
			continue
		}
		value = strings.TrimSpace(value)
		// vm.loadavg can leak the full triple ("3.14 2.71 2.31"); the
		// first field is the 1-minute average.
		if f := strings.Fields(value); len(f) > 0 {
			value = f[0]
		}
		if v, err := strconv.ParseFloat(value, 64); err == nil && v >= 0 {
			return v
		}
		return -1
	}
	return -1
}

// ParseSysctl parses `sysctl hw.ncpu hw.memsize` (or the /proc
// equivalents it is fed on Linux) into (cores, memTotalMB). Garbage
// input returns an error, never a panic.
func ParseSysctl(b []byte) (int, int64, error) {
	cores, memBytes := 0, int64(0)
	for _, line := range strings.Split(string(b), "\n") {
		key, value, found := cutSysctlField(line)
		if !found {
			continue
		}
		switch key {
		case "hw.ncpu":
			if n, err := strconv.Atoi(value); err == nil && n >= 0 {
				cores = n
			}
		case "hw.memsize":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
				memBytes = n
			}
		case "meminfo.memtotal_kb":
			// Linux /proc/meminfo MemTotal is reported in kB; the
			// SSH probe feeds it through this synthetic key.
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
				memBytes = n * 1024
			}
		}
	}
	if cores == 0 {
		return 0, 0, fmt.Errorf("transport: sysctl output missing hw.ncpu")
	}
	return cores, memBytes / bytesPerMiB, nil
}

// cutSysctlField splits a "key: value" sysctl line, returning the
// trimmed key and integer-string value. found is false for non-key
// lines, non-numeric values, and blank lines.
func cutSysctlField(line string) (key, value string, found bool) {
	key, value, found = strings.Cut(line, ":")
	if !found {
		return "", "", false
	}
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" || value == "" {
		return "", "", false
	}
	if _, err := strconv.ParseInt(value, 10, 64); err != nil {
		return "", "", false
	}
	return key, value, true
}
