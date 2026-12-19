package api_test

// actor_api_test.go (issue #8): cancel/beat/move/fence events must name
// the transport that carried the call, so parallel agent sessions all
// sending actor "hermes" remain distinguishable. X-Jobd-Transport
// (mcp/cli clients set it) suffixes the actor; X-Jobd-Web-User (stamped
// by the SPA proxy after login) supplies both name and channel; an
// unmarked raw request keeps the historical bare actor (F11 pin).

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// postRaw posts a JSON body with extra headers and returns the status +
// decoded reply.
func postRaw(t *testing.T, url string, body map[string]any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	var m map[string]any
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&m); err != nil {
		m = map[string]any{}
	}
	return resp.StatusCode, m
}

// eventActor returns the actor recorded on the newest event of the given
// type on a job view (empty string when absent).
func eventActor(job map[string]any, typ string) string {
	events, _ := job["events"].([]any)
	for i := len(events) - 1; i >= 0; i-- {
		ev, _ := events[i].(map[string]any)
		if ev != nil && ev["type"] == typ {
			a, _ := ev["actor"].(string)
			return a
		}
	}
	return ""
}

func TestCancelActorCarriesTransportSuffix(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/jobs", submitBody("actor-xfer-key"))
	if code != http.StatusOK {
		t.Fatalf("submit: %d %v", code, m)
	}
	id := idOf(t, m, "actor submit")

	// MCP-marked request with an explicit actor: suffixed.
	code, m = postRaw(t, ts.URL+"/v1/jobs/"+itoaI(id)+"/cancel",
		map[string]any{"actor": "hermes"}, map[string]string{"X-Jobd-Transport": "mcp"})
	if code != http.StatusOK {
		t.Fatalf("mcp cancel: %d %v", code, m)
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoaI(id))
	if got := eventActor(job, "job_canceled"); got != "hermes:mcp" {
		t.Fatalf("mcp cancel actor = %q, want hermes:mcp", got)
	}
}

func TestDefaultActorHeaderLabelsUnnamedCancels(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/jobs", submitBody("actor-def-key"))
	if code != http.StatusOK {
		t.Fatalf("submit: %d %v", code, m)
	}
	id := idOf(t, m, "default-actor submit")

	// No body actor, but the client declares a session identity: the
	// event names that session over the transport (issue #8 shape:
	// every Hermes cancel used to be a bare 'hermes'/'api').
	code, m = postRaw(t, ts.URL+"/v1/jobs/"+itoaI(id)+"/cancel",
		map[string]any{}, map[string]string{
			"X-Jobd-Transport":     "mcp",
			"X-Jobd-Default-Actor": "hermes-llm-bench",
		})
	if code != http.StatusOK {
		t.Fatalf("cancel: %d %v", code, m)
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoaI(id))
	if got := eventActor(job, "job_canceled"); got != "hermes-llm-bench:mcp" {
		t.Fatalf("cancel actor = %q, want hermes-llm-bench:mcp", got)
	}
}

func TestUnmarkedRequestKeepsBareActor(t *testing.T) {
	// F11 pin: a raw POST with no transport headers behaves exactly as
	// before issue #8 — the body actor passes through verbatim.
	_, ts, _ := newAPIFixture(t)
	code, m := postJSON(t, ts.URL+"/v1/jobs", submitBody("actor-raw-key"))
	if code != http.StatusOK {
		t.Fatalf("submit: %d %v", code, m)
	}
	id := idOf(t, m, "raw submit")
	code, m = postJSON(t, ts.URL+"/v1/jobs/"+itoaI(id)+"/move",
		map[string]any{"position": 1, "actor": "hermes-test"})
	if code != http.StatusOK {
		t.Fatalf("raw move: %d %v", code, m)
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoaI(id))
	if got := eventActor(job, "job_reordered"); got != "hermes-test" {
		t.Fatalf("raw move actor = %q, want bare hermes-test", got)
	}
}

func TestFenceSetActorCarriesTransport(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	code, m := postRaw(t, ts.URL+"/v1/fences",
		map[string]any{"device_ids": []string{"h1:gpu0"}, "reason": "actor gate"},
		map[string]string{"X-Jobd-Transport": "cli", "X-Jobd-Default-Actor": "hermes-ops"})
	if code != http.StatusOK {
		t.Fatalf("fence set: %d %v", code, m)
	}
	fid := idOf(t, m, "fence")
	resp, err := http.Get(ts.URL + "/v1/fences")
	if err != nil {
		t.Fatalf("fences list: %v", err)
	}
	defer resp.Body.Close()
	var rows []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatalf("decode fences: %v", err)
	}
	found := false
	for _, row := range rows {
		if row["id"] == float64(fid) {
			if a, _ := row["actor"].(string); strings.HasPrefix(a, "hermes-ops:cli") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("fence %d row actor missing hermes-ops:cli prefix: %v", fid, rows)
	}
}

func itoaI(v int64) string {
	return strconv.FormatInt(v, 10)
}
