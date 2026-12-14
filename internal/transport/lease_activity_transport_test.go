package transport_test

// lease_activity_transport_test.go covers brief T: the probe's load1
// parser — a real fixture line parses, absent/garbage input yields -1.

import (
	"testing"

	"gpu-jobd/internal/transport"
)

func TestParseLoad1(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want float64
	}{
		{"linux proc loadavg first field", "hw.ncpu: 16\nhw.memsize: 68719476736\nload.load1: 3.14\n", 3.14},
		{"zero load is a real reading", "load.load1: 0.00\n", 0.0},
		{"bare integer", "load.load1: 2\n", 2.0},
		{"vm.loadavg triple leaks through", "load.load1: 1.75 2.10 1.90\n", 1.75},
		{"absent key", "hw.ncpu: 8\nhw.memsize: 1024\n", -1},
		{"empty value", "load.load1: \n", -1},
		{"garbage value", "load.load1: n/a\n", -1},
		{"negative value rejected", "load.load1: -2.5\n", -1},
		{"empty section", "", -1},
		{"no colon separator", "load.load1 4.0\n", -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := transport.ParseLoad1([]byte(tc.in)); got != tc.want {
				t.Fatalf("ParseLoad1(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
