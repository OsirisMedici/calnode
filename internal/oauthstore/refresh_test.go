package oauthstore

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/secret"
	"golang.org/x/oauth2"
	_ "modernc.org/sqlite"
)

type countingSource struct{ calls atomic.Int32 }

func (c *countingSource) Token() (*oauth2.Token, error) {
	n := c.calls.Add(1)
	time.Sleep(20 * time.Millisecond)
	return &oauth2.Token{AccessToken: "fresh-" + string(rune('0'+n)), RefreshToken: "rotated-" + string(rune('0'+n)), Expiry: time.Now().Add(time.Hour)}, nil
}

func grantDB(t *testing.T, access string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "grant.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE calendar_connections(user_id TEXT,provider TEXT,account_email TEXT,access_token_enc TEXT,refresh_token_enc TEXT,expiry_at TEXT);
		INSERT INTO calendar_connections VALUES('host','google','a@example.invalid',?,'','')`, access); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestConcurrentRefreshesShareOneResult(t *testing.T) {
	var key [32]byte
	old, err := secret.Encrypt(key, "expired")
	if err != nil {
		t.Fatal(err)
	}
	db := grantDB(t, old)
	expired := &oauth2.Token{AccessToken: "expired", RefreshToken: "original", Expiry: time.Now().Add(-time.Minute)}
	inner := &countingSource{}
	got := make([]string, 6)
	var wg sync.WaitGroup
	for i := range got {
		src := RefreshSource(db, key, testLogger(), "host", "google", "a@example.invalid", old, expired, inner)
		wg.Go(func() {
			if tok, err := src.Token(); err != nil {
				t.Error(err)
			} else {
				got[i] = tok.AccessToken
			}
		})
	}
	wg.Wait()
	for _, v := range got {
		if v != "fresh-1" {
			t.Fatalf("tokens %v", got)
		}
	}
	if n := inner.calls.Load(); n != 1 {
		t.Fatalf("%d refreshes, want 1", n)
	}
}

func TestRefreshNeverPicksUpAReconnect(t *testing.T) {
	var key [32]byte
	old, err := secret.Encrypt(key, "expired-2")
	if err != nil {
		t.Fatal(err)
	}
	db := grantDB(t, old)
	expired := &oauth2.Token{AccessToken: "expired-2", Expiry: time.Now().Add(-time.Minute)}
	open := func() oauth2.TokenSource {
		return RefreshSource(db, key, testLogger(), "host", "google", "a@example.invalid", old, expired, &countingSource{})
	}
	first, late, later := open(), open(), open()
	other, err := secret.Encrypt(key, "someone-else")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Token(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE calendar_connections SET access_token_enc=?`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := late.Token(); !errors.Is(err, errGrantChanged) {
		t.Fatalf("replaced grant used: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM calendar_connections`); err != nil {
		t.Fatal(err)
	}
	if _, err := later.Token(); !errors.Is(err, errGrantChanged) {
		t.Fatalf("disconnected grant used: %v", err)
	}
}
