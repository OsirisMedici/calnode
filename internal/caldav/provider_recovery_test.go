package caldav

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

func TestProviderCalDAVPermissionsAndReconnect(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	seedUser(t, c.db, "host")
	revoked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revoked {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
    <d:response><d:href>/home/shared/</d:href><d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
     <d:resourcetype><c:calendar/></d:resourcetype>
     <d:current-user-privilege-set><d:privilege><d:read/></d:privilege></d:current-user-privilege-set>
    </d:prop></d:propstat></d:response></d:multistatus>`))
	}))
	defer srv.Close()
	if err := c.saveConnection(ctx, "host", "owner", "password", srv.URL+"/home/shared/", srv.URL+"/home/"); err != nil {
		t.Fatal(err)
	}
	svc := newSvc(c)
	current, err := svc.AccountCalendars(ctx, "host", "caldav", "owner")
	if err != nil || len(current) != 1 || current[0].Writable {
		t.Fatalf("read-only collection %v %v", current, err)
	}
	current[0].Writable, current[0].IsDestination = true, true
	if err := svc.SetAccountCalendars(ctx, "host", "caldav", "owner", current); !errors.Is(err, calendar.ErrInvalidSelection) {
		t.Fatalf("accepted forged permission: %v", err)
	}
	revoked = true
	if _, err := svc.AccountCalendars(ctx, "host", "caldav", "owner"); !calendar.IsReauthErr(err) {
		t.Fatalf("revoked credential silently fell back to cached data: %v", err)
	}
}

func TestProviderCalDAVReconnectClearsOldServerSelections(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	seedUser(t, c.db, "host")
	old := newDAVServer(t, "owner", "old")
	next := newDAVServer(t, "owner", "next")
	if err := c.saveConnection(ctx, "host", "owner", "old", old.URL+"/home/", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.seedDiscoveredCalendars(ctx, "host", "owner", old.URL+"/home/", []discoveredCalendar{{URL: old.URL + "/home/"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.saveConnection(ctx, "host", "owner", "next", next.URL+"/home/", ""); err != nil {
		t.Fatal(err)
	}
	conns, err := c.conflictConns(ctx, "host")
	if err != nil || len(conns) != 1 || conns[0].calURL != next.URL+"/home/" {
		t.Fatal("stale server selected after reconnect", err)
	}
	if err := c.CancelEvent(ctx, "host", old.URL+"/home/", old.URL+"/home/meeting.ics"); err == nil {
		t.Fatal("stale event remained reachable")
	}
	old.noRequests(t, "old")
	next.noRequests(t, "new")
}

func TestProviderCalDAVLostCreateReadBeforeCancel(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	seedUser(t, c.db, "host")
	svc := newSvc(c)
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
	path := "/home/" + p.EventKey("host") + ".ics"
	var writes, reads, deletes int
	var stored string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("wrong recovery path %q", r.URL.Path)
		}
		if name, _, ok := r.BasicAuth(); !ok || name != "owner" {
			t.Error("wrong credentials")
		}
		switch r.Method {
		case http.MethodPut:
			writes++
			data, _ := io.ReadAll(r.Body)
			stored = string(data)
			w.WriteHeader(http.StatusBadGateway)
		case http.MethodGet:
			reads++
			body := stored
			switch reads {
			case 1:
				body = strings.Replace(stored, "UID:", "UID:foreign-", 1)
			case 2:
				body = strings.Replace(stored, "T100000Z", "T103000Z", 1)
			}
			_, _ = w.Write([]byte(body))
		case http.MethodDelete:
			deletes++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer srv.Close()
	if err := c.saveConnection(ctx, "host", "owner", "fake", srv.URL+"/home/", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := svc.CreateEvent(ctx, "host", p); err == nil {
		t.Fatal("missing initial error")
	}
	if _, err := c.db.Exec(`UPDATE bookings SET status='cancelled'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, _, err := svc.RecoverPendingEvent(ctx, "host", "b"); err == nil {
			t.Fatal("adopted mismatched event")
		}
	}
	id, cal, provider, err := svc.RecoverPendingEvent(ctx, "host", "b")
	if err != nil || id != srv.URL+path || cal != srv.URL+"/home/" || provider != "caldav" {
		t.Fatalf("id=%q cal=%q provider=%s err=%v", id, cal, provider, err)
	}
	if err := svc.CancelEvent(ctx, "host", cal, id, provider); err != nil {
		t.Fatal(err)
	}
	if writes != 1 || reads != 3 || deletes != 1 {
		t.Fatalf("writes=%d reads=%d deletes=%d", writes, reads, deletes)
	}
}

func TestProviderCalDAVLateLocation(t *testing.T) {
	ctx := t.Context()
	c := newTestClient(t)
	seedUser(t, c.db, "host")
	svc := newSvc(c)
	start := time.Date(2032, 5, 1, 10, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "b", Location: "https://zoom.us/j/333", Start: start, End: start.Add(30 * time.Minute)}
	key := p.EventKey("host")
	stored := buildICS(key, p.Start, p.End, "Original", "Private", "", "", "", 7)
	reads, writes := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, _, ok := r.BasicAuth(); !ok || user != "owner" || r.URL.Path != "/home/"+key+".ics" {
			t.Error("wrong resource or account")
		}
		switch r.Method {
		case http.MethodGet:
			reads++
			w.Header().Set("ETag", `"v1"`)
			body := stored
			switch reads {
			case 1:
				body = strings.Replace(stored, "UID:", "ATTENDEE:mailto:extra@example.invalid\r\nUID:", 1)
			case 2:
				body = strings.Replace(stored, key, "other", 1)
			case 3:
				body = strings.Replace(stored, "UID:", "LOCATION:My place\r\nUID:", 1)
			}
			_, _ = io.WriteString(w, body)
		case http.MethodPut:
			writes++
			data, _ := io.ReadAll(r.Body)
			stored = string(data)
			if r.Header.Get("If-Match") != `"v1"` || !strings.Contains(stored, "LOCATION:"+p.Location) || !strings.Contains(stored, "SEQUENCE:8") || !strings.Contains(stored, "SUMMARY:Original") {
				t.Error("not a conditional location update")
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Error("unexpected provider operation")
		}
	}))
	defer srv.Close()
	dest := srv.URL + "/home/"
	event := dest + key + ".ics"
	if err := c.saveConnection(ctx, "host", "owner", "fake", dest, ""); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO event_types(id,user_id,slug,name,duration_minutes) VALUES('et','host','intro','Intro',30)`,
		`INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status,updated_at,location_value,link_revision,invite_delivery) VALUES('b','et','host','2032-05-01T10:00:00Z','2032-05-01T10:30:00Z','confirmed','current','https://zoom.us/j/333',1,'calnode')`,
		`INSERT INTO booking_attendees(id,booking_id,name,email,iana_timezone,is_organizer) VALUES('a','b','A','guest@example.invalid','UTC',1)`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_event_id,external_calendar_id,external_provider,link_pending) VALUES('bh','b','host',1,'` + event + `','` + dest + `','caldav',1)`,
		`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,event_id) VALUES('b','host','caldav','owner','` + dest + `',0,'` + event + `')`,
	} {
		if _, err := c.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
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
