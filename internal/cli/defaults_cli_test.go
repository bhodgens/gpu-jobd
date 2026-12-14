package cli_test

// defaults_cli_test.go covers brief R (cli half, new file): the fit
// default does not disturb explicit opt-outs — `--foreign-policy block`
// still sends block on the wire (the opt-out), and a bare submit omits
// foreign_policy entirely so the server applies the fit default.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestCLISubmitExplicitBlockStillSent(t *testing.T) {
	ts := newCLIFixture(t)

	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--foreign-policy", "block", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit --foreign-policy block exit = %d, want 0 (stdout %q)", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("submit --json output not JSON %q: %v", out, err)
	}
	id := int64(m["id"].(float64))
	resp, err := http.Get(fmt.Sprintf("%s/v1/jobs/%d", ts.URL, id))
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	defer resp.Body.Close()
	var job map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if job["foreign_policy"] != "block" {
		t.Fatalf("foreign_policy = %v, want block (explicit opt-out honored)", job["foreign_policy"])
	}

	// Bare submit: no policy field -> server-side fit default.
	out, code = runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("bare submit exit = %d, want 0 (stdout %q)", code, out)
	}
	m = nil
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("bare submit not JSON %q: %v", out, err)
	}
	resp, err = http.Get(fmt.Sprintf("%s/v1/jobs/%d", ts.URL, int64(m["id"].(float64))))
	if err != nil {
		t.Fatalf("GET job 2: %v", err)
	}
	defer resp.Body.Close()
	job = nil
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("decode job 2: %v", err)
	}
	if job["foreign_policy"] != "fit" {
		t.Fatalf("bare submit foreign_policy = %v, want fit (server default)", job["foreign_policy"])
	}
}
