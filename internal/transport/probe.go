package transport

// probe.go holds the F6 parser entry points. The concrete parsers are
// implemented by leaf 02-probes.md; until that leaf lands these stubs
// return ErrProbeNotImplemented so the gate package compiles and the F6
// rows fail at runtime (not build time).

import "fmt"

// ParseNvidiaSmi parses `nvidia-smi --query-gpu=... --format=csv,noheader,nounits`
// output into DeviceReports. STUB: implemented by leaf 02-probes.md.
func ParseNvidiaSmi(b []byte) ([]DeviceReport, error) {
	return nil, fmt.Errorf("%w: nvidia-smi parser", ErrProbeNotImplemented)
}

// ParseRocmSmiJSON parses `rocm-smi --showmeminfo vram --json` output.
// STUB: implemented by leaf 02-probes.md.
func ParseRocmSmiJSON(b []byte) ([]DeviceReport, error) {
	return nil, fmt.Errorf("%w: rocm-smi parser", ErrProbeNotImplemented)
}

// ParseSysctl parses `sysctl hw.ncpu hw.memsize` (or /proc equivalents)
// into (cores, memTotalMB). STUB: implemented by leaf 02-probes.md.
func ParseSysctl(b []byte) (int, int64, error) {
	return 0, 0, fmt.Errorf("%w: sysctl parser", ErrProbeNotImplemented)
}
