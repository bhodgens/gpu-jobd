// Package lint implements the brief L submit pre-flight lint: it scans a
// job's command string for model file paths (llama.cpp-style -m/--model/
// --model-* /--lora flags, including paths quoted inside `bash -c`
// strings), resolves their sizes on the LOCAL broker filesystem only,
// and compares the summed size against requirements.vram_each_mb.
//
// Motivating incident: jobs 259/261 declared --vram 16000mb but loaded a
// 44,400MiB two-shard GGUF onto a 32,494MiB V100 — instant exit 1, queue
// slot burned. Broker admission trusted the declared requirement; nothing
// checked the actual model.
//
// Hard rules (locked by brief L):
//   - never touch the network or ssh; only os.Stat/ReadDir on the broker
//     host filesystem;
//   - a model path not visible to the broker (e.g. borg-pinned models)
//     yields a WARN finding, never a block — no false rejects;
//   - a summed size above the declared vram_each_mb is CRITICAL: the
//     requirement is a submitter-lie signal. Device capacity is NOT
//     consulted here — that stays the scheduler's job.
//
// Check is a regex-lite O(argv) string scan; it never executes anything.
package lint

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gpu-jobd/internal/store"
)

// Finding levels.
const (
	LevelCritical = "critical"
	LevelWarn     = "warn"
)

// sizeSlackMB is the headroom appended to the "raise --vram to" advice in
// the CRITICAL message (KV cache + activations ride on top of the weight
// file size; mirrors the 2048MB fit-margin default).
const sizeSlackMB int64 = 2048

// modelExtensions are the weight-file suffixes a flag value must end with
// (case-insensitive) — or the value must look like a path (contain '/').
var modelExtensions = []string{".gguf", ".safetensors", ".pt"}

// shellWords are the argv tokens whose following "-c"/"-lc" string we
// re-scan for model flags (a submit wrapped in a shell launcher).
var shellWords = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true,
}

// maxShellScanDepth bounds recursion into nested shell -c strings.
const maxShellScanDepth = 2

// Finding is one lint result item.
type Finding struct {
	Level      string `json:"level"` // "critical" | "warn"
	Model      string `json:"model"` // model path as written in the command
	SizeMB     int64  `json:"size_mb,omitempty"`
	VRAMEachMB int64  `json:"vram_each_mb,omitempty"`
	Message    string `json:"message"`
}

// Findings is the outcome of one Check pass (possibly empty).
type Findings struct {
	Items []Finding `json:"items"`
}

// HasFindings reports whether any finding (critical or warn) was raised.
func (f Findings) HasFindings() bool { return len(f.Items) > 0 }

// HasCritical reports whether any CRITICAL finding was raised.
func (f Findings) HasCritical() bool { return len(f.Messages(LevelCritical)) > 0 }

// Messages returns the messages of all findings at the given level, in
// scan order.
func (f Findings) Messages(level string) []string {
	var out []string
	for _, item := range f.Items {
		if item.Level == level {
			out = append(out, item.Message)
		}
	}
	return out
}

// Check lints one submitted command against the declared requirements.
// It returns zero findings when the job requests no GPU resource (gpus
// and vram_each_mb both zero) or the command names no model path. Paths
// invisible to the broker filesystem produce WARN findings; summed shard
// sizes above req.VRAMEachMB produce CRITICAL findings. The error return
// is reserved for unexpected inspection failures — missing files are a
// WARN, not an error.
func Check(command []string, req store.Requirements) (Findings, error) {
	var out Findings
	if req.GPUs == 0 && req.VRAMEachMB == 0 {
		return out, nil
	}
	var candidates []string
	scanTokens(command, 0, &candidates)

	seen := make(map[string]bool, len(candidates))
	for _, cand := range candidates {
		key := shardGroupKey(cand)
		if seen[key] {
			continue
		}
		seen[key] = true

		sizeMB, state, err := inspectModel(cand)
		if err != nil {
			return out, fmt.Errorf("lint: inspect %q: %w", cand, err)
		}
		switch state {
		case inspectSkip:
			continue
		case inspectMissing:
			out.Items = append(out.Items, Finding{
				Level: LevelWarn,
				Model: cand,
				Message: fmt.Sprintf(
					"model path %s not visible to broker host; size not verified", cand),
			})
			continue
		}
		// sizeMB == 0 (empty file) is never a fit violation.
		if req.VRAMEachMB > 0 && sizeMB > req.VRAMEachMB {
			out.Items = append(out.Items, Finding{
				Level:      LevelCritical,
				Model:      cand,
				SizeMB:     sizeMB,
				VRAMEachMB: req.VRAMEachMB,
				Message: fmt.Sprintf(
					"model %s (%dMB) does not fit declared vram requirement (%dMB) - "+
						"admission will pass but the load will OOM; raise --vram to >= %dMB",
					cand, sizeMB, req.VRAMEachMB, sizeMB+sizeSlackMB),
			})
		}
	}
	return out, nil
}

// ------------------------------------------------------------ scanning

// scanTokens collects model-flag values from an argv slice, recursing
// once into quoted shell -c strings (depth-capped, no execution).
func scanTokens(tokens []string, depth int, out *[]string) {
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]

		// shell -c "..." / -lc "..." re-scan
		if depth < maxShellScanDepth && isShellWord(tok) &&
			i+2 < len(tokens) && (tokens[i+1] == "-c" || tokens[i+1] == "-lc") {
			scanTokens(splitShellWords(tokens[i+2]), depth+1, out)
			i += 2
			continue
		}

		val, takeNext, isFlag := modelFlag(tok)
		if !isFlag {
			continue
		}
		if val == "" && takeNext && i+1 < len(tokens) {
			i++
			val = stripQuotes(tokens[i])
		}
		if looksLikeModelPath(val) {
			*out = append(*out, stripQuotes(val))
		}
	}
}

// isShellWord reports whether tok names a POSIX shell launcher (bare or
// full path, e.g. /bin/bash).
func isShellWord(tok string) bool {
	return shellWords[filepath.Base(tok)]
}

// modelFlag classifies one token. isFlag is true when the token is a
// model-ish flag (-m, --model*, --lora*). val is the inline value when the
// token carries one (--model=/x.gguf, -m/x.gguf); takeNext is true when
// the value is the following token.
func modelFlag(tok string) (val string, takeNext bool, isFlag bool) {
	switch {
	case tok == "-m":
		return "", true, true
	case strings.HasPrefix(tok, "-m") && !strings.HasPrefix(tok, "--") && len(tok) > 2:
		val = strings.TrimPrefix(tok[2:], "=") // "-m=/x.gguf" form
		return val, false, true
	case strings.HasPrefix(tok, "--model"), strings.HasPrefix(tok, "--lora"):
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			return tok[eq+1:], false, true
		}
		return "", true, true
	}
	return "", false, false
}

// looksLikeModelPath reports whether a flag value plausibly names a model
// file: it ends in a known weight extension (case-insensitive) or looks
// like a path (contains '/').
func looksLikeModelPath(v string) bool {
	if v == "" || strings.HasPrefix(v, "-") {
		return false
	}
	lower := strings.ToLower(v)
	for _, ext := range modelExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return strings.Contains(v, "/")
}

// splitShellWords splits a shell command string into words, honouring
// single and double quotes (so "/paths with spaces/x.gguf" survives as
// one token with its quotes stripped).
func splitShellWords(s string) []string {
	var (
		out   []string
		cur   strings.Builder
		quote rune // 0 = outside quotes
	)
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

// stripQuotes removes one matching pair of surrounding quotes.
func stripQuotes(s string) string {
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// ------------------------------------------------------ size inspection

type inspectState int

const (
	inspectSkip    inspectState = iota // not a statable model file (e.g. a directory)
	inspectMissing                     // not visible on this filesystem -> WARN
	inspectFound                       // size summed into sizeMB
)

// inspectModel resolves a model path to its size in MiB (rounded up).
// llama.cpp multi-shard GGUFs (name-00001-of-00002.gguf) are summed over
// all sibling shards found in the same directory.
func inspectModel(path string) (sizeMB int64, state inspectState, err error) {
	if prefix, idx, total, ext, ok := parseShard(path); ok {
		totalBytes, count, dirErr := sumShards(filepath.Dir(path), prefix, len(idx), total, ext)
		if dirErr != nil {
			// Directory unreadable: fall back to the single-path stat.
			return statModel(path)
		}
		if count == 0 {
			// No sibling shards visible: stat the given path itself.
			return statModel(path)
		}
		return bytesToMiB(totalBytes), inspectFound, nil
	}
	return statModel(path)
}

// statModel stats one file path (no shard expansion).
func statModel(path string) (int64, inspectState, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, inspectMissing, nil
		}
		// Permission/IO errors degrade to WARN: the lint must never
		// false-block (borg-pinned models, unmounted shares).
		if isNotReadable(err) {
			return 0, inspectMissing, nil
		}
		return 0, inspectSkip, err
	}
	if fi.IsDir() {
		return 0, inspectSkip, nil
	}
	return bytesToMiB(fi.Size()), inspectFound, nil
}

// isNotReadable treats stat permission-family errors as "not visible".
func isNotReadable(err error) bool {
	return os.IsPermission(err) || strings.Contains(err.Error(), "operation not permitted")
}

// bytesToMiB converts bytes to MiB rounded up (0 stays 0).
func bytesToMiB(b int64) int64 {
	if b <= 0 {
		return 0
	}
	return (b + (1 << 20) - 1) >> 20
}

// ------------------------------------------------------------ sharding

// parseShard splits a llama.cpp shard path into (prefix, index, total,
// ext): "dir/model-00001-of-00002.gguf" -> ("dir/model", "00001",
// "00002", ".gguf"). ok is false for non-sharded names.
func parseShard(path string) (prefix, idx, total, ext string, ok bool) {
	dir, base := filepath.Split(path)
	ext = filepath.Ext(base) // ".gguf" (or "" when un-extensioned)
	stem := strings.TrimSuffix(base, ext)
	sep := strings.LastIndex(stem, "-of-")
	if sep <= 0 {
		return "", "", "", "", false
	}
	total = stem[sep+4:]
	idxPart := stem[:sep]
	dash := strings.LastIndex(idxPart, "-")
	if dash < 0 {
		return "", "", "", "", false
	}
	idx = idxPart[dash+1:]
	if !allDigits(idx) || !allDigits(total) || len(idx) < 2 {
		return "", "", "", "", false
	}
	return dir + idxPart[:dash], idx, total, ext, true
}

// shardGroupKey normalizes a shard index to the group's canonical key so
// -00001-of-00002 and -00002-of-00002 lint exactly once.
func shardGroupKey(path string) string {
	if prefix, idx, total, ext, ok := parseShard(path); ok {
		return prefix + "-" + strings.Repeat("0", len(idx)) + "-of-" + total + ext
	}
	return path
}

// sumShards adds up every sibling shard in dir matching
// prefix-<width digits>-of-total<ext>, returning total bytes and the
// number of shards found. A dir read failure surfaces as err.
func sumShards(dir, prefix string, width int, total, ext string) (bytes int64, count int, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("lint: read shard dir %q: %w", dir, err)
	}
	marker := filepath.Base(prefix) + "-"
	tail := "-of-" + total + ext
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, marker) || !strings.HasSuffix(name, tail) {
			continue
		}
		idx := name[len(marker) : len(name)-len(tail)]
		if len(idx) != width || !allDigits(idx) {
			continue
		}
		fi, statErr := e.Info()
		if statErr != nil {
			continue
		}
		bytes += fi.Size()
		count++
	}
	return bytes, count, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
