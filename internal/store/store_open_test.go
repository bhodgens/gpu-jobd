// Package store_test — leaf 01-schema-and-migrate verification file (T3).
// Contains ONLY TestMigrations; the T2 gate rows (TestOpenAppliesMigrations,
// TestSchemaVersion) live in the committed gate file store_test.go.
package store_test

import (
	"strings"
	"testing"

	"gpu-jobd/internal/store"
)

func TestMigrations(t *testing.T) {
	migs := store.Migrations()
	if len(migs) < 1 {
		t.Fatal("Migrations() len = 0, want >= 1")
	}
	found := false
	for _, m := range migs {
		if strings.Contains(m, "CREATE TABLE host") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no migration contains 'CREATE TABLE host'")
	}
}
