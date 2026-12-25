package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/secret"
	"github.com/calnode/calnode/internal/zoom"
	"golang.org/x/oauth2"
)

type syntheticZoomTransport func(*http.Request) (*http.Response, error)

func (f syntheticZoomTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Exercise the real OAuth transport, adapter, authenticated handler and
// versioned cleanup worker together. The base transport never opens a socket.
func TestZoomRecoverUncertainCreate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"success", 204}, {"cancel", 204}, {"cancel during lookup", 204}, {"move", 204}, {"cleanup retry", 204},
		{"wrong account", 409}, {"wrong user", 409}, {"wrong host", 409}, {"wrong booking", 409}, {"wrong duration", 409},
		{"old copy", 409}, {"duplicate", 409}, {"partial list", 409}, {"truncated list", 409}, {"missing grant", 409}, {"no identity", 409},
		{"host link", 409}, {"host credential", 409}, {"reconnected during lookup", 409}, {"reassigned", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h, db, bid := newReconcileFixture(t, "confirmed", &logs)
			zoomExec(t, db, `UPDATE bookings SET location_type='zoom',location_value=''`)
			zoomExec(t, db, `INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES('other','other@test.invalid','Other','UTC',1)`)
			zoomExec(t, db, `INSERT INTO api_keys(id,user_id,name,key_hash) VALUES ('k','host-1','host',?),('k2','other','other',?)`, hashAPIKey("host"), hashAPIKey("other"))
			keyHex := strings.Repeat("a", 64)
			key, err := secret.ParseKey(keyHex)
			if err != nil {
				t.Fatal(err)
			}
			enc, err := secret.Encrypt(key, "private-access")
			if err != nil {
				t.Fatal(err)
			}
			zoomExec(t, db, `INSERT INTO zoom_connections(user_id,access_token_enc,expiry_at) VALUES('host-1',?,?)`, enc, time.Now().Add(time.Hour).Format(time.RFC3339))
			z, err := zoom.New(db, "app", "sample", "http://localhost/cb", keyHex)
			if err != nil {
				t.Fatal(err)
			}
			h.SetZoom(z)
			var calls, posts, deletes, moves int
			var marker, start string
			transport := syntheticZoomTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "api.zoom.us" || r.Header.Get("Authorization") != "Bearer private-access" {
					t.Fatal("unexpected provider or authorization")
				}
				response := func(code int, body string) (*http.Response, error) {
					return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /v2/users/me":
					if tc.name == "no identity" {
						return response(403, `{"message":"private-credential"}`)
					}
					user, account := "original", "workspace"
					if posts > 0 && tc.name == "wrong account" {
						account = "different"
					}
					if posts > 0 && tc.name == "wrong user" {
						user = "different"
					}
					return response(200, fmt.Sprintf(`{"id":%q,"account_id":%q}`, user, account))
				case "POST /v2/users/me/meetings":
					posts++
					var sent struct {
						Agenda string `json:"agenda"`
						Start  string `json:"start_time"`
					}
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
						t.Fatal(err)
					}
					marker, start = sent.Agenda, sent.Start
					if tc.name != "no identity" && (!strings.HasPrefix(marker, "Calnode reference ") || strings.Contains(marker, bid)) {
						t.Fatal("missing or identifying booking reference")
					}
					return response(502, `{"start_url":"private-credential"}`)
				case "GET /v2/users/me/meetings":
					if r.URL.Query().Get("next_page_token") == "" {
						first := "unrelated"
						if tc.name == "duplicate" {
							first = marker
						}
						return response(200, fmt.Sprintf(`{"meetings":[{"agenda":%q,"id":456}],"next_page_token":"next + page"}`, first))
					}
					if r.URL.Query().Get("next_page_token") != "next + page" {
						t.Fatal("missing pagination")
					}
					if tc.name == "truncated list" {
						return response(200, fmt.Sprintf(`{"meetings":[{"agenda":%q,"id":123}],"total_records":3}`, marker))
					}
					if tc.name == "partial list" {
						return response(429, `{"message":"private-credential"}`)
					}
					return response(200, fmt.Sprintf(`{"meetings":[{"agenda":%q,"id":123}]}`, marker))
				case "GET /v2/meetings/123":
					host, agenda, duration, created, link := "original", marker, 30, time.Now().UTC(), "https://us02web.zoom.us/j/123?pwd=guest"
					switch tc.name {
					case "wrong host":
						host = "someone"
					case "wrong booking":
						agenda = "unrelated"
					case "wrong duration":
						duration = 60
					case "old copy":
						created = created.Add(-time.Hour)
					case "host link":
						link = "https://zoom.us/s/123?zak=private-credential"
					case "host credential":
						link = "https://zoom.us/j/123?zak=private-credential"
					case "cancel during lookup":
						zoomExec(t, db, `UPDATE bookings SET status='cancelled'`)
					case "reconnected during lookup":
						zoomExec(t, db, `UPDATE zoom_connections SET created_at='different'`)
					}
					return response(200, fmt.Sprintf(`{"id":123,"type":2,"host_id":%q,"agenda":%q,"start_time":%q,"duration":%d,"created_at":%q,"join_url":%q,"start_url":"private-credential"}`, host, agenda, start, duration, created.Format(time.RFC3339), link))
				case "DELETE /v2/meetings/123":
					deletes++
					if tc.name == "cleanup retry" && deletes == 1 {
						return response(503, "private-credential")
					}
					return response(204, "")
				case "PATCH /v2/meetings/123":
					moves++
					var payload struct {
						Duration int `json:"duration"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Duration != 45 {
						t.Fatal("moved to wrong duration")
					}
					return response(204, "")
				default:
					t.Fatalf("unexpected Zoom request %s %s", r.Method, r.URL.Path)
				}
				return nil, nil
			})
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: transport})
			for range 2 {
				if link := h.bookingZoomLink(ctx, z, bid, "host-1", zoom.MeetingParams{}); link != "" {
					t.Fatal("exposed unconfirmed meeting")
				}
			}
			switch tc.name {
			case "missing grant":
				zoomExec(t, db, `DELETE FROM zoom_connections`)
			case "reassigned":
				zoomExec(t, db, `UPDATE bookings SET host_id='other'`)
			case "move":
				next := time.Now().UTC().Truncate(time.Second).Add(36 * time.Hour)
				zoomExec(t, db, `UPDATE bookings SET start_at=?,end_at=?`, next.Format(time.RFC3339), next.Add(45*time.Minute).Format(time.RFC3339))
			case "cancel", "cleanup retry":
				zoomExec(t, db, `UPDATE bookings SET status='cancelled'`)
			}
			request := func(key, body string, want int) {
				t.Helper()
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/zoom/bookings/"+bid+"/recover", strings.NewReader(body))
				req.SetPathValue("id", bid)
				req.Header.Set("X-API-Key", key)
				rec := httptest.NewRecorder()
				h.RequireAuth(h.RecoverZoomMeeting)(rec, req)
				if rec.Code != want {
					t.Fatalf("status=%d want %d response=%s", rec.Code, want, rec.Body.String())
				}
				for _, s := range []string{"private-", "guest", "start_url", "access_token", "Calnode reference"} {
					if strings.Contains(rec.Body.String(), s) || strings.Contains(logs.String(), s) {
						t.Fatal("Zoom credentials or metadata in response or logs")
					}
				}
			}
			before := calls
			request("", "", 401)
			request("other", "", 404)
			request("host", `{"meeting_id":"123"}`, 400)
			if calls != before {
				t.Fatal("unauthorized provider lookup")
			}
			request("host", "", tc.status)
			if tc.status == 204 {
				before = calls
				request("host", "", 204)
				if calls != before {
					t.Fatal("replayed provider mutation")
				}
			}
			if tc.name == "cleanup retry" {
				zoomExec(t, db, `UPDATE zoom_booking_sync SET last_attempt=0`)
				h.reconcileZoom(ctx, z)
			}
			var id, link string
			var pending int
			if err := db.QueryRow(`SELECT b.zoom_meeting_id,b.location_value,s.pending FROM bookings b JOIN zoom_booking_sync s ON s.booking_id=b.id`).Scan(&id, &link, &pending); err != nil {
				t.Fatal(err)
			}
			if posts != 1 {
				t.Fatalf("non-idempotent creates=%d", posts)
			}
			if tc.status != 204 {
				if id != "" || link != "" || moves != 0 || deletes != 0 {
					t.Fatal("adopted or mutated unverified meeting")
				}
				return
			}
			if id != "123" || pending != 0 {
				t.Fatalf("wrong reference or pending work: %q %d", id, pending)
			}
			switch tc.name {
			case "cancel", "cancel during lookup", "cleanup retry":
				want := 1
				if tc.name == "cleanup retry" {
					want = 2
				}
				if deletes != want || moves != 0 || link != "" {
					t.Fatalf("wrong cancellation deletes=%d moves=%d", deletes, moves)
				}
			default:
				if link != "https://us02web.zoom.us/j/123?pwd=guest" || deletes != 0 || (tc.name == "move") != (moves == 1) {
					t.Fatal("missing guest link or wrong synchronization")
				}
			}
		})
	}
}
