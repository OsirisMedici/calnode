package main

import (
	"github.com/calnode/calnode/internal/db"
	"os"
	"path/filepath"
	"testing"
)

func TestRavenBootstrapPrivateAndIdempotent(t *testing.T) {
	database, err := db.Open("sqlite://" + filepath.Join(t.TempDir(), "calendar.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err = db.Migrate(database); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err = bootstrapRaven(database, path); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	if err = bootstrapRaven(database, path); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	if string(first) != string(second) {
		t.Fatal("retry rotated the key")
	}
	var count int
	if err = database.QueryRow("SELECT count(*) FROM api_keys WHERE raven_only=1").Scan(&count); err != nil || count != 1 {
		t.Fatal("unexpected key count", count, err)
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if bootstrapRaven(database, path) == nil {
		t.Fatal("world-readable credentials accepted")
	}
}
