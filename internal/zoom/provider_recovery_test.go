package zoom

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/secret"
	"golang.org/x/oauth2"
)

func TestProviderLateRefreshCannotReplaceZoomGrant(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		c := newTestClient(t)
		ctx := t.Context()
		seedUser(t, c.db, "host")
		if err := c.saveToken(ctx, "host", &oauth2.Token{AccessToken: "initial", RefreshToken: "rotate", Expiry: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/token" {
				t.Error("stale authorization used")
				return
			}
			if err := c.Disconnect(ctx, "host"); err != nil {
				t.Error(err)
			}
			if reconnect {
				if err := c.saveToken(ctx, "host", &oauth2.Token{AccessToken: "new", Expiry: time.Now().Add(time.Hour)}); err != nil {
					t.Error(err)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"stale","refresh_token":"rotated","expires_in":3600}`))
		}))
		c.config.Endpoint.TokenURL = srv.URL + "/token"
		c.apiBase = srv.URL
		err := c.DeleteMeeting(ctx, "host", "123")
		srv.Close()
		if err == nil {
			t.Fatal("stale request allowed")
		}
		if ok, err := c.Connected(ctx, "host"); err != nil || ok != reconnect {
			t.Fatalf("unexpected grant %v %v", ok, err)
		}
		if reconnect {
			var enc string
			if err := c.db.QueryRow("SELECT access_token_enc FROM zoom_connections WHERE user_id='host'").Scan(&enc); err != nil {
				t.Fatal(err)
			}
			if got, err := secret.Decrypt(c.key, enc); err != nil || got != "new" {
				t.Fatal("new grant replaced")
			}
		}
	}
}

func TestProviderZoomJoinURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://us02web.zoom.us/j/123?pwd=example": true,
		"https://zoom.us/s/123":                     false, "https://zoom.us/j/456": false,
		"https://zoom.us.other.test/j/123": false, "https://user@zoom.us/j/123": false,
	} {
		u, err := url.Parse(raw)
		if err != nil || validJoinURL(u, "123") != want {
			t.Errorf("wrong validation for %s", raw)
		}
	}
}
