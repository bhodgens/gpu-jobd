package api_test

// lease_activity_api_test.go covers brief T's API surface (sanctioned
// field additions): GET /v1/leases rows expose last_activity_at (stamped
// at acquire by CreateLease), and POST /v1/leases/{id}/renew is the
// keepalive that re-stamps it.

import (
	"fmt"
	"testing"
	"time"
)

func TestLeaseListActivityField(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/leases", map[string]any{
		"holder":     "infer-srv",
		"device_ids": []string{"h1:gpu0"},
	})
	if code != 200 {
		t.Fatalf("POST /v1/leases: %d", code)
	}
	leaseID := idOf(t, m, "lease acquire")

	rows := getLeaseRows(t, ts.URL)
	row := leaseRow(t, rows, leaseID)
	v, ok := row["last_activity_at"]
	if !ok {
		t.Fatalf("lease row missing last_activity_at key: %v", row)
	}
	ts1, ok := v.(float64)
	if !ok || ts1 <= 0 {
		t.Fatalf("last_activity_at = %v (%T), want positive unix ts (stamped at acquire)", v, v)
	}

	// Renew = keepalive: the stamp moves forward.
	before := time.Now().UTC().Unix()
	code, _ = postJSON(t, fmt.Sprintf("%s/v1/leases/%d/renew", ts.URL, leaseID), nil)
	if code != 200 {
		t.Fatalf("POST renew: %d, want 200", code)
	}
	row = leaseRow(t, getLeaseRows(t, ts.URL), leaseID)
	after, ok := row["last_activity_at"].(float64)
	if !ok {
		t.Fatalf("last_activity_at after renew = %v, want number", row["last_activity_at"])
	}
	if int64(after) < before {
		t.Fatalf("renew did not advance last_activity_at: before=%d after=%d", before, int64(after))
	}
}

func getLeaseRows(t *testing.T, base string) []map[string]any {
	t.Helper()
	code, rows := getList(t, base+"/v1/leases")
	if code != 200 {
		t.Fatalf("GET /v1/leases: %d", code)
	}
	return rows
}

func leaseRow(t *testing.T, rows []map[string]any, id int64) map[string]any {
	t.Helper()
	for _, r := range rows {
		if f, ok := r["id"].(float64); ok && int64(f) == id {
			return r
		}
	}
	t.Fatalf("lease %d not in rows %v", id, rows)
	return nil
}
