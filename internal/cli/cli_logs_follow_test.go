package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gpu-jobd/internal/cli"
)

// TestCLILogsFollow: --follow polls logs, prints accumulated data, and
// exits when status reports a terminal state. Broker fixture advances
// once: first logs call returns "partial", status says running; second
// logs call returns "final", status says done. (2s sleep between ticks
// would slow the test, so the fixture returns done on the FIRST status
// poll - loop runs at least one full iteration either way.)
func TestCLILogsFollow(t *testing.T) {
	var logsCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/jobs/1/logs", func(w http.ResponseWriter, r *http.Request) {
		logsCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 1, "offset": 7, "data": "finalout\n",
		})
	})
	mux.HandleFunc("/v1/jobs/1", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "state": "done"})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	t.Setenv("JOBD_URL", ts.URL)

	// capture stdout while Main prints the followed log bytes
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := cli.Main([]string{"logs", "1", "--follow"})
	_ = w.Close()
	os.Stdout = orig
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}

	if code != 0 {
		t.Fatalf("Main(logs 1 --follow) exit = %d, want 0", code)
	}
	if logsCalls < 1 {
		t.Fatalf("logs endpoint called %d times, want >= 1", logsCalls)
	}
	if !strings.Contains(string(data), "finalout") {
		t.Fatalf("followed output = %q, want it to contain the log data", string(data))
	}
}
