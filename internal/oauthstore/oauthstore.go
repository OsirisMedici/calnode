// Package oauthstore holds small pieces shared by every OAuth-based calendar/meeting
// integration (Google Calendar, Microsoft Graph, Zoom) so their token-refresh
// persistence doesn't get re-derived from scratch per provider.
package oauthstore

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// SaveFunc persists a refreshed token for one connection.
type SaveFunc func(ctx context.Context, tok *oauth2.Token) error

// SavingTokenSource wraps an oauth2.TokenSource and calls Save whenever the access
// token actually changes (i.e. after a refresh) — every provider needs exactly this,
// differing only in what Save does with the new token.
type SavingTokenSource struct {
	Inner  oauth2.TokenSource
	Save   SaveFunc
	Logger *slog.Logger
	LogMsg string // e.g. "gcal: failed to persist refreshed token"
	UserID string // log context only

	mu                sync.Mutex
	last, lastRefresh string
}

func (s *SavingTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, err := s.Inner.Token()
	if err != nil {
		return nil, err
	}
	if tok.AccessToken != s.last || tok.RefreshToken != s.lastRefresh {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.Save(ctx, tok); err != nil {
			if errors.Is(err, errGrantChanged) {
				return nil, err
			}
			s.Logger.Error(s.LogMsg, "error", err, "user_id", s.UserID)
		} else {
			s.last, s.lastRefresh = tok.AccessToken, tok.RefreshToken
		}
	}
	return tok, nil
}
