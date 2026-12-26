package microsoft

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"golang.org/x/oauth2"
)

func TestProviderTeamsLookupAndCancelAfterDestinationChange(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	seedUser(t, c.db, "host")
	svc := calendar.NewService(c.db)
	svc.Register(c)
	for _, account := range []string{"original", "next"} {
		if err := c.saveToken(ctx, "host", "primary", account, "work", &oauth2.Token{AccessToken: account, Expiry: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('b','et','host','2028-05-01T10:00:00Z','2028-05-01T10:30:00Z','confirmed')`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('bh','b','host',1)`,
		`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,event_id)
   VALUES('b','host','microsoft','original','work',1,'meeting')`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.SetDestination(ctx, "host", "microsoft", "next"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer original" || r.URL.Path != "/me/events/meeting" {
			t.Error("wrong Graph account or event")
		}
		switch r.Method {
		case "GET":
			_, _ = w.Write([]byte(`{"id":"meeting","onlineMeeting":{"joinUrl":"https://teams.microsoft.com/l/meetup-join/test"}}`))
		case "DELETE":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	if link, err := svc.MeetingLink(ctx, "host", "microsoft", "meeting"); err != nil || link != "https://teams.microsoft.com/l/meetup-join/test" {
		t.Fatalf("link %q %v", link, err)
	}
	if err := svc.CancelEvent(ctx, "host", "work", "meeting", "microsoft"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestProviderTeamsLostCreateRequiresUniqueOriginalTransaction(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	connect(t, c, "host")
	svc := calendar.NewService(c.db)
	svc.Register(c)
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('b','et','host','2028-05-01T10:00:00Z','2028-05-01T10:30:00Z','confirmed')`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('bh','b','host',1)`,
		`INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination)
           VALUES('cc','host','microsoft','','work',1,1)`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2028, 5, 1, 10, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "b", AddMeet: true, Start: start, End: start.Add(30 * time.Minute)}
	var stored graphEventReq
	var writes, reads int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writes++
			if r.URL.Path != "/me/calendars/work/events" {
				t.Error("wrong calendar")
			}
			if err := json.NewDecoder(r.Body).Decode(&stored); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusBadGateway)
		case http.MethodGet:
			reads++
			if r.URL.Path != "/me/calendars/work/calendarView" || r.URL.Query().Get("startDateTime") != start.Format(time.RFC3339) || !strings.Contains(r.URL.Query().Get("$select"), "transactionId") {
				t.Error("lookup did not use original scoped calendar view")
			}
			item := map[string]any{"id": "graph-event", "transactionId": stored.TransactionID, "start": stored.Start, "end": stored.End, "onlineMeeting": map[string]string{"joinUrl": "https://teams.microsoft.com/l/meetup-join/test"}}
			view := map[string]any{"value": []any{item}}
			switch reads {
			case 1:
				item["isCancelled"] = true
			case 2:
				item["start"] = stored.End
			case 3:
				view["value"] = []any{item, item}
			case 4:
				view["@odata.nextLink"] = "unfollowed"
			}
			_ = json.NewEncoder(w).Encode(view)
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
	for range 4 {
		if _, _, _, _, err := svc.CreateEvent(ctx, "host", p); err == nil {
			t.Fatal("adopted mismatched event")
		}
	}
	id, link, _, _, err := svc.CreateEvent(ctx, "host", p)
	if err != nil || id != "graph-event" || link != "https://teams.microsoft.com/l/meetup-join/test" || writes != 1 || reads != 5 {
		t.Fatalf("id=%q link=%q creates=%d reads=%d err=%v", id, link, writes, reads, err)
	}
}

func TestProviderGraphLateLocation(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	seedUser(t, c.db, "host")
	if err := c.saveToken(ctx, "host", "primary", "original", "work", &oauth2.Token{AccessToken: "original", Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	svc := calendar.NewService(c.db)
	svc.Register(c)
	start := time.Date(2032, 5, 1, 10, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "b", Location: "https://zoom.us/j/333", Start: start, End: start.Add(30 * time.Minute)}
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status,updated_at,location_value,link_revision,invite_delivery) VALUES('b','et','host','2032-05-01T10:00:00Z','2032-05-01T10:30:00Z','confirmed','current','https://zoom.us/j/333',1,'calnode')`,
		`INSERT INTO booking_attendees(id,booking_id,name,email,iana_timezone,is_organizer) VALUES('a','b','A','guest@example.invalid','UTC',1)`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_event_id,external_calendar_id,external_provider,link_pending) VALUES('bh','b','host',1,'item','work','microsoft',1)`,
		`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,event_id) VALUES('b','host','microsoft','original','work',0,'item')`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	reads, writes := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me/calendars/work/events/item" || r.Header.Get("Authorization") != "Bearer original" {
			t.Error("wrong Graph destination")
		}
		switch r.Method {
		case http.MethodGet:
			reads++
			ev := map[string]any{"id": "item", "transactionId": p.EventKey("host"), "@odata.etag": `W/"v1"`, "start": graphDateTime{DateTime: p.Start.Format(graphTZ), TimeZone: "UTC"}, "end": graphDateTime{DateTime: p.End.Format(graphTZ), TimeZone: "UTC"}, "attendees": []graphAttendee{}}
			switch reads {
			case 1:
				ev["transactionId"] = "not-this-event"
			case 2:
				ev["isCancelled"] = true
			case 3:
				ev["attendees"] = []graphAttendee{{}}
			case 4:
				ev["start"] = graphDateTime{DateTime: p.End.Format(graphTZ), TimeZone: "UTC"}
			}
			_ = json.NewEncoder(w).Encode(ev)
		case http.MethodPatch:
			writes++
			var body map[string]graphLocation
			if r.Header.Get("If-Match") != `W/"v1"` || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["location"].DisplayName != p.Location {
				t.Error("not a conditional location-only update")
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Error("unexpected provider operation")
		}
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	for range 4 {
		if err := svc.FillBookingLocation(ctx, "host", "host", "current", p); err == nil {
			t.Fatal("unverified event acknowledged")
		}
	}
	if err := svc.FillBookingLocation(ctx, "host", "host", "current", p); err != nil {
		t.Fatal(err)
	}
	if reads != 5 || writes != 1 {
		t.Fatalf("reads=%d writes=%d", reads, writes)
	}
}

// Another appointment in the slot is not evidence about ours. Graph returns a
// transactionId only for events whose app set one.
func TestProviderTeamsRetryIgnoresOtherAppointments(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	connect(t, c, "host")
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
	p := calendar.CreateEventParams{BookingID: "b", Start: start, End: start.Add(30 * time.Minute)}
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"id": "all-day"}, map[string]any{"id": "other-app", "transactionId": "different"}}})
			return
		}
		var req graphEventReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		sent = append(sent, req.TransactionID)
		if len(sent) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ours"})
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	if _, _, _, _, err := svc.CreateEvent(ctx, "host", p); err == nil {
		t.Fatal("missing initial error")
	}
	id, _, _, _, err := svc.CreateEvent(ctx, "host", p)
	if err != nil || id != "ours" || len(sent) != 2 || sent[0] == "" || sent[0] != sent[1] {
		t.Fatalf("id=%q keys=%v err=%v", id, sent, err)
	}
}
