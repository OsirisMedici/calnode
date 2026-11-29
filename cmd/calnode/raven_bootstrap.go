package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/calnode/calnode/internal/config"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/uid"
)

// The key is written once to a private file, never stdout or a command argument.
// This identity cannot sign in and its key cannot access the normal admin API.
func bootstrapRaven(database *sql.DB, path string) error {
	if existing, err := os.ReadFile(path); err == nil {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("credentials must be private")
		}
		keys := map[string]string{}
		if json.Unmarshal(existing, &keys) != nil || len(keys) != 1 {
			return fmt.Errorf("invalid credentials file")
		}
		for id, key := range keys {
			digest := sha256.Sum256([]byte(key))
			var count int
			if err := database.QueryRow("SELECT count(*) FROM api_keys k JOIN users u ON u.id=k.user_id WHERE u.id=? AND k.key_hash=? AND k.raven_only=1 AND u.is_admin=1 AND u.email_login=0 AND u.archived_at IS NULL", id, hex.EncodeToString(digest[:])).Scan(&count); err != nil || count != 1 {
				return fmt.Errorf("existing credentials do not match this database")
			}
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	key := "cno_" + base64.RawURLEncoding.EncodeToString(random[:])
	person := uid.New()
	digest := sha256.Sum256([]byte(key))
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO users(id,email,name,is_admin,email_login) VALUES(?,?,?,1,0)", person, "raven-service-"+person+"@scheduling.invalid", "Raven scheduling service"); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO api_keys(id,user_id,name,key_hash,raven_only) VALUES(?,?,?,?,1)", uid.New(), person, "Private Raven scheduling", hex.EncodeToString(digest[:])); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	saved := false
	defer func() {
		file.Close()
		if !saved {
			os.Remove(path)
		}
	}()
	if err = json.NewEncoder(file).Encode(map[string]string{person: key}); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	saved = true
	return nil
}
func runRavenBootstrap(args []string) {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: calnode raven-bootstrap <private-credentials-file>")
		os.Exit(1)
	}
	database, err := db.Open(config.Load().DatabaseURL)
	if err == nil {
		defer database.Close()
		err = db.Migrate(database)
	}
	if err == nil {
		err = bootstrapRaven(database, args[0])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Raven service initialization failed:", err)
		os.Exit(1)
	}
	fmt.Println("Raven scheduling service initialized. Credentials remain in the private file.")
}
