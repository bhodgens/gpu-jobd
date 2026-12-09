package transport

// probe.go implements the F6 probe-output parsers (leaf 02-probes.md):
// nvidia-smi CSV, rocm-smi JSON, and sysctl / proc output. All parsers
// are pure (no I/O) and total (no panic on any input): malformed lines
// are skipped silently, and wholly unparseable input yields an error.

import (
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
	var reports []DeviceReport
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
		reports = append(reports, DeviceReport{
			Key:         strings.TrimSpace(fields[0]),
			Model:       strings.TrimSpace(fields[1]),
			Runtime:     "cuda",
			VRAMTotalMB: &t,
			VRAMFreeMB:  &f,
		})
	}
	if len(reports) == 0 {
		return nil, fmt.Errorf("transport: nvidia-smi output has no valid GPU rows")
	}
	return reports, nil
}

// rocmSmiJSON is the fixture shape of `rocm-smi --showmeminfo vram --json`:
// card keys map to objects with an optional "vram" object (string or
// number total/used/free values) and an optional "name".
type rocmSmiJSON map[string]map[string]any

// ParseRocmSmiJSON parses `rocm-smi --showmeminfo vram --json` output
// into DeviceReports. Cards with missing or empty vram values get nil
// VRAM pointers; malformed JSON is an error.
func ParseRocmSmiJSON(b []byte) ([]DeviceReport, error) {
	var cards rocmSmiJSON
	if err := json.Unmarshal(b, &cards); err != nil {
		return nil, fmt.Errorf("transport: rocm-smi JSON: %w", err)
	}
	if len(cards) == 0 {
		return nil, fmt.Errorf("transport: rocm-smi JSON has no cards")
	}

	var reports []DeviceReport
	for key, card := range cards {
		r := DeviceReport{Key: key, Model: key, Runtime: "rocm"}
		if name, ok := cardString(card, "name"); ok && name != "" {
			r.Model = name
		}
		if vram, ok := card["vram"].(map[string]any); ok {
			if v, ok := cardValue(vram, "total"); ok {
				r.VRAMTotalMB = &v
			}
			if v, ok := cardValue(vram, "free"); ok {
				r.VRAMFreeMB = &v
			}
		}
		reports = append(reports, r)
	}
	return reports, nil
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
