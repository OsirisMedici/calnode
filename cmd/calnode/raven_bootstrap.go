package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/calnode/calnode/internal/config"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/uid"
)

// The key is written once to a private file, never stdout or a command argument.
// This identity cannot sign in and its key cannot access the normal admin API.
const ravenCredentialsFile = "raven-service.json"

func bootstrapRaven(database *sql.DB, root *os.Root) (resultErr error) {
	if info, err := root.Lstat(ravenCredentialsFile); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("credentials must be private")
		}
		existing, err := root.ReadFile(ravenCredentialsFile)
		if err != nil {
			return err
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
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if _, err = tx.Exec("INSERT INTO users(id,email,name,is_admin,email_login) VALUES(?,?,?,1,0)", person, "raven-service-"+person+"@scheduling.invalid", "Raven scheduling service"); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO api_keys(id,user_id,name,key_hash,raven_only) VALUES(?,?,?,?,1)", uid.New(), person, "Private Raven scheduling", hex.EncodeToString(digest[:])); err != nil {
		return err
	}
	file, err := root.OpenFile(ravenCredentialsFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	saved := false
	closed := false
	defer func() {
		if !closed {
			resultErr = errors.Join(resultErr, file.Close())
		}
		if !saved {
			resultErr = errors.Join(resultErr, root.Remove(ravenCredentialsFile))
		}
	}()
	if err = json.NewEncoder(file).Encode(map[string]string{person: key}); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	closeErr := file.Close()
	closed = true
	if closeErr != nil {
		return closeErr
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	saved = true
	return nil
}

// Credential output is fixed beneath DATA_DIR. Arbitrary output paths are refused.
func initializeRaven(args []string) (resultErr error) {
	if len(args) != 1 {
		return fmt.Errorf("usage: calnode raven-bootstrap <DATA_DIR>/raven-service.json")
	}
	cfg := config.Load()
	expected, err := filepath.Abs(filepath.Join(cfg.DataDir, ravenCredentialsFile))
	if err != nil {
		return err
	}
	requested, err := filepath.Abs(args[0])
	if err != nil || requested != expected {
		return fmt.Errorf("credentials must be DATA_DIR/raven-service.json")
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	database, err := db.Open(cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, database.Close()) }()
	if err = db.Migrate(database); err != nil {
		return err
	}
	return bootstrapRaven(database, root)
}
func runRavenBootstrap(args []string) {
	if err := initializeRaven(args); err != nil {
		fmt.Fprintln(os.Stderr, "Raven service initialization failed:", err)
		os.Exit(1)
	}
	fmt.Println("Raven scheduling service initialized. Credentials remain in the private file.")
}
