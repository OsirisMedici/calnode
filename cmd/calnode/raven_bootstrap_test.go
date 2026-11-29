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
	directory := t.TempDir()
	path := filepath.Join(directory, ravenCredentialsFile)
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = bootstrapRaven(database, root); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	if err = bootstrapRaven(database, root); err != nil {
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
	if bootstrapRaven(database, root) == nil {
		t.Fatal("world-readable credentials accepted")
	}
}

func TestRavenBootstrapRejectsSymlinkAndArbitraryOutput(t *testing.T) {
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	target := filepath.Join(t.TempDir(), "outside.json")
	if err = os.WriteFile(target, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(target, filepath.Join(directory, ravenCredentialsFile)); err != nil {
		t.Fatal(err)
	}
	if bootstrapRaven(nil, root) == nil {
		t.Fatal("symlink accepted")
	}
	if initializeRaven([]string{target}) == nil {
		t.Fatal("arbitrary output accepted")
	}
}
