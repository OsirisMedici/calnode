package gcal

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"golang.org/x/oauth2"
)

func TestProviderBookingRetryUsesOriginalAccount(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	seedUser(t, c.db, "host")
	svc := calendar.NewService(c.db)
	svc.Register(c)
	save := func(email, token string) {
		t.Helper()
		if err := c.saveToken(ctx, "host", "primary", email, &oauth2.Token{AccessToken: token, Expiry: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	save("original@example.test", "original")
	save("other@example.test", "other")
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('b','et','host','2028-05-01T10:00:00Z','2028-05-01T10:30:00Z','confirmed')`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('bh','b','host',1)`,
		`INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination)
    VALUES('cc','host','google','original@example.test','work',1,1)`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2028, 5, 1, 10, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "b", AddMeet: true, Start: start, End: start.Add(30 * time.Minute)}
	id := p.EventKey("host")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if !strings.HasPrefix(r.URL.Path, "/calendars/work/events") || r.Header.Get("Authorization") != "Bearer original" {
			t.Errorf("wrong target on %s", r.Method)
		}
		switch r.Method {
		case http.MethodPost:
			if calls == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if r.URL.Query().Get("conferenceDataVersion") != "1" {
				t.Error("lost conference request")
			}
			_ = json.NewEncoder(w).Encode(calEventResp{ID: id})
		case http.MethodGet:
			if calls == 2 {
				// A failed original POST permits a retry only after an exact miss.
				if r.URL.Path != "/calendars/work/events/"+id {
					t.Error("wrong recovery path")
				}
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(calEventResp{ID: id, HangoutLink: "https://meet.google.com/recovered"})
		case http.MethodPatch:
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	if _, _, _, _, err := svc.CreateEvent(ctx, "host", p); err == nil {
		t.Fatal("expected uncertain first result")
	}
	if err := svc.SetDestination(ctx, "host", "google", "other@example.test"); err != nil {
		t.Fatal(err)
	}
	p.AddMeet = false
	got, _, cal, provider, err := svc.CreateEvent(ctx, "host", p)
	if err != nil || got != id || cal != "work" || provider != "google" {
		t.Fatalf("wrong retry %q %q %q %v", got, cal, provider, err)
	}
	if link, err := svc.MeetingLink(ctx, "host", provider, id); err != nil || link != "https://meet.google.com/recovered" {
		t.Fatalf("lookup %q %v", link, err)
	}
	if err := svc.UpdateEvent(ctx, "host", cal, id, provider, start, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := svc.DisconnectOne(ctx, "host", provider, "original@example.test"); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelEvent(ctx, "host", cal, id, provider); !errors.Is(err, calendar.ErrReauthRequired) {
		t.Fatalf("disconnected owner: %v", err)
	}
	save("original@example.test", "original")
	if err := svc.CancelEvent(ctx, "host", cal, id, provider); err != nil {
		t.Fatal(err)
	}
	if calls != 6 {
		t.Fatalf("got %d provider calls", calls)
	}
}

func TestProviderPermissionsAndRevocation(t *testing.T) {
	c := newTestClient(t)
	saveDestinationConnection(t, c, "host", "primary")
	svc := calendar.NewService(c.db)
	svc.Register(c)
	revoked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revoked {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"work","summary":"Actual","accessRole":"writer"},{"id":"shared","accessRole":"reader"}]}`))
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	ctx := t.Context()
	save := func(id string, dest1, dest2 bool) error {
		return svc.SetAccountCalendars(ctx, "host", "google", "", []calendar.CalendarSelection{
			{CalendarInfo: calendar.CalendarInfo{ID: "work", Name: "Injected"}, IsDestination: dest1},
			{CalendarInfo: calendar.CalendarInfo{ID: id, Writable: true}, IsDestination: dest2},
		})
	}
	if err := save("shared", true, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"shared", "work", "foreign"} {
		if err := save(id, false, true); !errors.Is(err, calendar.ErrInvalidSelection) {
			t.Fatalf("accepted unsafe %s: %v", id, err)
		}
	}
	var name string
	if err := c.db.QueryRow("SELECT name FROM connection_calendars WHERE is_destination=1").Scan(&name); err != nil || name != "Actual" {
		t.Fatalf("destination changed: %q %v", name, err)
	}
	revoked = true
	if err := save("shared", false, false); !calendar.IsReauthErr(err) {
		t.Fatalf("reconnect not reported: %v", err)
	}
}

func TestProviderOAuthRequiresGoogleAccountIdentity(t *testing.T) {
	c := newTestClient(t)
	saveDestinationConnection(t, c, "host", "primary")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"new","expires_in":3600}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	c.config.Endpoint.TokenURL = srv.URL + "/token"
	if err := c.Exchange(t.Context(), "host", "code", "primary"); !errors.Is(err, ErrNoAccountIdentity) {
		t.Fatalf("unidentified account: %v", err)
	}
	var encrypted string
	if err := c.db.QueryRow("SELECT access_token_enc FROM calendar_connections").Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	if got, err := c.decrypt(encrypted); err != nil || string(got) != "dst-token" {
		t.Fatal("existing account changed")
	}
}

func TestProviderGoogleLostCreateReadBeforeMove(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	saveDestinationConnection(t, c, "host", "primary")
	svc := calendar.NewService(c.db)
	svc.Register(c)
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('b','et','host','2028-05-01T10:00:00Z','2028-05-01T10:30:00Z','confirmed')`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('bh','b','host',1)`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2028, 5, 1, 10, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "b", AddMeet: true, Start: start, End: start.Add(30 * time.Minute)}
	id := p.EventKey("host")
	var stored calEventReq
	var writes, reads int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writes++
			if err := json.NewDecoder(r.Body).Decode(&stored); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusBadGateway)
		case http.MethodGet:
			reads++
			if r.URL.Path != "/calendars/primary/events/"+id {
				t.Error("wrong recovery path")
			}
			ev := calEventResp{ID: stored.ID, Start: stored.Start, End: stored.End, HangoutLink: "https://meet.google.com/test"}
			switch reads {
			case 1:
				ev.ID = "unrelated"
			case 2:
				ev.Start.DateTime = "2028-05-01T11:00:00Z"
			case 3:
				ev.Status = "cancelled"
			}
			_ = json.NewEncoder(w).Encode(ev)
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	if _, _, _, _, err := svc.CreateEvent(ctx, "host", p); err == nil {
		t.Fatal("missing initial error")
	}
	p.Start, p.End = p.Start.Add(time.Hour), p.End.Add(time.Hour)
	if _, err := c.db.Exec(`UPDATE bookings SET start_at=?,end_at=?`, p.Start.Format(time.RFC3339), p.End.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, _, _, _, err := svc.CreateEvent(ctx, "host", p); err == nil {
			t.Fatal("adopted mismatched event")
		}
	}
	got, link, _, _, err := svc.CreateEvent(ctx, "host", p)
	if err != nil || got != id || link != "https://meet.google.com/test" || writes != 1 || reads != 4 {
		t.Fatalf("id=%q link=%q creates=%d reads=%d err=%v", got, link, writes, reads, err)
	}
}

func TestProviderGoogleLateLocation(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	seedUser(t, c.db, "host")
	if err := c.saveToken(ctx, "host", "primary", "original", &oauth2.Token{AccessToken: "original", Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	svc := calendar.NewService(c.db)
	svc.Register(c)
	start := time.Date(2032, 5, 1, 10, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "b", Location: "https://zoom.us/j/333", Start: start, End: start.Add(30 * time.Minute), OrganizerEmail: "guest@example.invalid"}
	key := p.EventKey("host")
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status,updated_at,location_value,link_revision,invite_delivery) VALUES('b','et','host','2032-05-01T10:00:00Z','2032-05-01T10:30:00Z','confirmed','current','https://zoom.us/j/333',1,'calendar')`,
		`INSERT INTO booking_attendees(id,booking_id,name,email,iana_timezone,is_organizer) VALUES('a','b','A','guest@example.invalid','UTC',1)`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_event_id,external_calendar_id,external_provider,link_pending) VALUES('bh','b','host',1,'` + key + `','work','google',1)`,
		`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,event_id) VALUES('b','host','google','original','work',0,'` + key + `')`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	reads, writes := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/calendars/work/events/"+key || r.Header.Get("Authorization") != "Bearer original" {
			t.Error("wrong target")
		}
		switch r.Method {
		case http.MethodGet:
			reads++
			ev := map[string]any{"id": key, "status": "confirmed", "etag": `"v1"`, "start": calEventDateTime{DateTime: p.Start.Format(time.RFC3339)}, "end": calEventDateTime{DateTime: p.End.Format(time.RFC3339)}, "attendees": []calEventAttendee{{Email: p.OrganizerEmail}}}
			switch reads {
			case 1:
				ev["location"] = "custom location"
			case 2:
				ev["attendees"] = []calEventAttendee{{Email: "extra@example.invalid"}}
			case 3:
				ev["etag"] = ""
			case 5:
				ev["location"] = p.Location
			}
			_ = json.NewEncoder(w).Encode(ev)
		case http.MethodPatch:
			writes++
			var body map[string]string
			if r.Header.Get("If-Match") != `"v1"` || r.URL.Query().Get("sendUpdates") != "all" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["location"] != p.Location {
				t.Error("not a conditional location-only update")
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Error("unexpected provider operation")
		}
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	for range 4 {
		if err := svc.FillBookingLocation(ctx, "host", "host", "current", p); err == nil {
			t.Fatal("unverified write acknowledged")
		}
	}
	if err := svc.FillBookingLocation(ctx, "host", "host", "current", p); err != nil {
		t.Fatal(err)
	}
	if reads != 5 || writes != 1 {
		t.Fatalf("reads=%d writes=%d", reads, writes)
	}
}
