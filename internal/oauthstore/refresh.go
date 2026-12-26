package oauthstore

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/calnode/calnode/internal/secret"
	"golang.org/x/oauth2"
)

var errGrantChanged = errors.New("OAuth connection replaced or disconnected during refresh")

// RefreshSource writes only to the exact grant that initiated a refresh. OAuth
// exchanges may insert or replace grants, but delayed refreshes must never do so.
func RefreshSource(db *sql.DB, key [32]byte, logger *slog.Logger, user, provider, account, encrypted string, initial *oauth2.Token, src oauth2.TokenSource) oauth2.TokenSource {
	g := &grantSource{db: db, key: key, user: user, provider: provider, account: account, original: encrypted, initial: initial,
		slot: grantSlots.get(provider + "\x00" + account + "\x00" + user)}
	g.saving = &SavingTokenSource{
		Inner: src, Logger: logger, UserID: user, LogMsg: provider + ": persist refreshed token",
		last: initial.AccessToken, lastRefresh: initial.RefreshToken,
		Save: func(ctx context.Context, t *oauth2.Token) error {
			access, err := secret.Encrypt(key, t.AccessToken)
			if err != nil {
				return err
			}
			var refresh, expiry string
			if t.RefreshToken != "" {
				refresh, err = secret.Encrypt(key, t.RefreshToken)
				if err != nil {
					return err
				}
			}
			if !t.Expiry.IsZero() {
				expiry = t.Expiry.UTC().Format(time.RFC3339Nano)
			}
			var res sql.Result
			if provider == "zoom" {
				res, err = db.ExecContext(ctx, `UPDATE zoom_connections SET access_token_enc=?,refresh_token_enc=?,expiry_at=? WHERE user_id=? AND access_token_enc=?`, access, refresh, expiry, user, encrypted)
			} else {
				res, err = db.ExecContext(ctx, `UPDATE calendar_connections SET access_token_enc=?,refresh_token_enc=?,expiry_at=?
     WHERE user_id=? AND provider=? AND COALESCE(account_email,'')=? AND access_token_enc=?`, access, refresh, expiry, user, provider, account, encrypted)
			}
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errGrantChanged
			}
			g.slot.from, g.slot.to = encrypted, access
			encrypted = access
			return nil
		},
	}
	return g
}

// grantSlot lets one request refresh a grant while others wait and then share
// the result. It remembers only the last replacement made here, so a changed
// row that does not match it is a reconnect, never a token to pick up.
type grantSlot struct {
	mu       sync.Mutex
	from, to string
}

type grantSlotMap struct {
	mu sync.Mutex
	m  map[string]*grantSlot
}

var grantSlots = grantSlotMap{m: map[string]*grantSlot{}}

func (s *grantSlotMap) get(key string) *grantSlot {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.m[key]
	if slot == nil {
		slot = &grantSlot{}
		s.m[key] = slot
	}
	return slot
}

type grantSource struct {
	db                                *sql.DB
	key                               [32]byte
	user, provider, account, original string
	initial                           *oauth2.Token
	saving                            *SavingTokenSource
	slot                              *grantSlot
}

func (g *grantSource) Token() (*oauth2.Token, error) {
	// Tokens in their last minute may refresh, so they take the lock too.
	if g.initial.Valid() && (g.initial.Expiry.IsZero() || time.Until(g.initial.Expiry) > time.Minute) {
		return g.saving.Token()
	}
	g.slot.mu.Lock()
	defer g.slot.mu.Unlock()
	if g.slot.from == g.original {
		if tok, err := g.stored(g.slot.to); err != nil || tok != nil {
			return tok, err
		}
	}
	return g.saving.Token()
}

// stored returns the shared result while the row still holds it and it is
// valid. Otherwise the ordinary refresh runs, with its own ownership check.
func (g *grantSource) stored(want string) (*oauth2.Token, error) {
	q, args := `SELECT access_token_enc,COALESCE(expiry_at,'') FROM calendar_connections WHERE user_id=? AND provider=? AND COALESCE(account_email,'')=?`, []any{g.user, g.provider, g.account}
	if g.provider == "zoom" {
		q, args = `SELECT access_token_enc,COALESCE(expiry_at,'') FROM zoom_connections WHERE user_id=?`, []any{g.user}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var access, expiry string
	err := g.db.QueryRowContext(ctx, q, args...).Scan(&access, &expiry)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && access != want) {
		return nil, errGrantChanged
	}
	if err != nil {
		return nil, err
	}
	plain, err := secret.Decrypt(g.key, access)
	if err != nil {
		return nil, err
	}
	tok := &oauth2.Token{AccessToken: plain}
	if expiry != "" {
		if tok.Expiry, err = time.Parse(time.RFC3339Nano, expiry); err != nil {
			return nil, err
		}
	}
	if !tok.Valid() {
		return nil, nil
	}
	return tok, nil
}
