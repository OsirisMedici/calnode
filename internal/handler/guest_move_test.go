package handler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/slots"
)

type moveFixture struct {
	h                  *handler.Handler
	db                 *sql.DB
	token, owner, slug string
}

func newMoveFixture(t *testing.T, mode string) moveFixture {
	t.Helper()
	h, db, key, owner := setupWorkspaceWithDB(t)
	slug, event := seedEventTypeHTTP(t, h, key)
	calendarCheckExec(t, db, "UPDATE event_types SET routing_mode=?,slot_interval_minutes=15,show_taken_slots=1,min_notice_minutes=15 WHERE id=?", mode, event)
	calendarCheckExec(t, db, `INSERT INTO users (id,email,name,iana_timezone) VALUES ('assigned','assigned@example.invalid','Assigned','UTC')`)
	seedFullAvailabilityDB(t, db, "assigned")
	if mode == "round_robin" {
		calendarCheckExec(t, db, "UPDATE event_type_hosts SET role='rotation' WHERE event_type_id=?", event)
	}
	calendarCheckExec(t, db, `INSERT INTO event_type_hosts(id,event_type_id,user_id,role,priority)
		SELECT 'second',event_type_id,'assigned',role,1 FROM event_type_hosts WHERE event_type_id=?`, event)
	calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status)
		VALUES('managed',?,'assigned','2026-06-15T10:00:00Z','2026-06-15T10:30:00Z','confirmed')`, event)
	calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_event_id)
		VALUES('assigned-seat','managed','assigned',1,'external')`)
	if mode == "collective" {
		calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary)
			VALUES('other-seat','managed',?,0)`, owner)
	}
	return moveFixture{h: h, db: db, token: issueTestToken(t, db, "managed"), owner: owner, slug: slug}
}

func (f moveFixture) lookup(t *testing.T, tz string, code int) map[string]bool {
	t.Helper()
	body := fmt.Sprintf(`{"token":%q,"from":"2026-06-15","to":"2026-06-15","tz":%q,"host_id":%q,"slug":"ignored"}`, f.token, tz, f.owner)
	req := httptest.NewRequest(http.MethodPost, "/manage/slots", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.h.ManageSlots(rec, req)
	mustStatus(t, rec, code, "private calendar")
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") || rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("management availability must be a private response")
	}
	for _, s := range []string{f.token, f.owner, "assigned", "host_ids", `"hosts"`, "private diagnostic", f.slug} {
		if strings.Contains(rec.Body.String(), s) {
			t.Fatalf("exposed private metadata %q", s)
		}
	}
	if code != 200 {
		if strings.Contains(rec.Body.String(), `"slots"`) {
			t.Fatal("failed move returned availability")
		}
		return nil
	}
	var result struct {
		Slots, Taken []slotResp
		Notice       struct {
			Minutes int `json:"minutes"`
		} `json:"min_notice"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Notice.Minutes != 15 || result.Taken == nil {
		t.Fatal("missing notice or taken-slot policy")
	}
	free := map[string]bool{}
	for _, s := range append(result.Slots, result.Taken...) {
		if !strings.HasPrefix(s.Start, "2026-06-15T") {
			t.Fatalf("outside guest day: %s", s.Start)
		}
		at, err := time.Parse(time.RFC3339, s.Start)
		if err != nil || at.UTC().Format(time.RFC3339) == "2026-06-15T10:00:00Z" {
			t.Fatal("picker included current booking's own start")
		}
	}
	for _, s := range result.Slots {
		free[s.Start] = true
	}
	return free
}

func (f moveFixture) submit(t *testing.T, at string, code int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/manage/"+f.token+"/reschedule", strings.NewReader(fmt.Sprintf(`{"start_at":%q}`, at)))
	req.SetPathValue("token", f.token)
	rec := httptest.NewRecorder()
	f.h.RescheduleByToken(rec, req)
	mustStatus(t, rec, code, "guest move")
	if code != 200 {
		var start string
		if err := f.db.QueryRow("SELECT start_at FROM bookings WHERE id='managed'").Scan(&start); err != nil || start != "2026-06-15T10:00:00Z" {
			t.Fatalf("rejected move changed time %s (%v)", start, err)
		}
	}
}

// A free member of the wider pool cannot substitute for a busy assigned host.
// An assignment remains authoritative when the pool changes after booking.
func TestGuestMoveUsesAssignedHosts(t *testing.T) {
	for _, mode := range []string{"round_robin", "priority", "collective"} {
		t.Run(mode, func(t *testing.T) {
			f := newMoveFixture(t, mode)
			calendarCheckExec(t, f.db, "DELETE FROM event_type_hosts WHERE user_id='assigned'")
			free := f.lookup(t, "UTC", 200)
			if !free["2026-06-15T11:00:00Z"] {
				t.Fatal("expected a free slot before the calendar changed")
			}
			busy := "assigned"
			if mode == "collective" {
				busy = f.owner
			}
			calendarCheckExec(t, f.db, `INSERT INTO availability_overrides(id,user_id,date,is_available)
				VALUES('day-off',?,'2026-06-15',0)`, busy)
			if len(f.lookup(t, "UTC", 200)) != 0 {
				t.Fatal("offered an unassigned replacement host")
			}
			f.submit(t, "2026-06-15T11:00:00Z", 409)
		})
	}
}

func TestGuestMoveExcludesOnlyOwnReservation(t *testing.T) {
	f := newMoveFixture(t, "round_robin")
	calendarCheckExec(t, f.db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status)
		SELECT 'next',event_type_id,host_id,'2026-06-15T11:00:00Z','2026-06-15T11:30:00Z','confirmed' FROM bookings WHERE id='managed'`)
	calendarCheckExec(t, f.db, "INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('next-seat','next','assigned',1)")
	calendarCheckExec(t, f.db, "UPDATE event_types SET buffer_before_minutes=15")
	// The provider still sees our own calendar event. Its unavailability must
	// disappear with the native reservation, but a separate meeting remains.
	start := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	calendarCheckExec(t, f.db, "UPDATE booking_hosts SET external_provider='google',external_calendar_id='primary' WHERE booking_id='managed'")
	c := calendar.NewService(f.db)
	provider := &moveCalendar{conflictCalendar: conflictCalendar{name: "google"}, original: slots.Interval{Start: start, End: start.Add(30 * time.Minute)}}
	c.Register(provider)
	f.h.SetCalendar(c)
	free := f.lookup(t, "Asia/Kolkata", 200)
	if !free["2026-06-15T15:45:00+05:30"] || free["2026-06-15T16:00:00+05:30"] || free["2026-06-15T16:30:00+05:30"] {
		t.Fatal("wrong own-event, next-meeting or buffer handling")
	}
	f.submit(t, "2026-06-15T10:00:00Z", 409)
	f.submit(t, "2026-06-15T10:07:00Z", 409)
	f.submit(t, "2026-06-15T10:30:00Z", 409)
	provider.overlap = true
	if f.lookup(t, "UTC", 200)["2026-06-15T10:15:00Z"] {
		t.Fatal("unrelated calendar event was erased with the original meeting")
	}
	f.submit(t, "2026-06-15T10:15:00Z", 409)
	// Clear the synthetic connection before testing a successful local move.
	calendarCheckExec(t, f.db, "UPDATE booking_hosts SET external_event_id='',external_provider='',external_calendar_id=''")
	f.h.SetCalendar(nil)
	f.submit(t, "2026-06-15T15:45:00+05:30", 200)
	f.lookup(t, "UTC", 404) // successful move revoked the original link
}

func TestGuestMoveFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		code      int
	}{
		{"cancelled", "UPDATE bookings SET status='cancelled'", 409},
		{"unpaid", "UPDATE bookings SET payment_status='pending'", 409},
		{"event_archived", "UPDATE event_types SET archived_at=CURRENT_TIMESTAMP", 409},
		{"host_archived", "UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id='assigned'", 409},
		{"legacy_host_archived", "DELETE FROM booking_hosts; UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id='assigned'", 409},
		{"token_expired", "UPDATE booking_manage_tokens SET expires_at='2001-01-01T00:00:00Z'", 404},
		{"missing_provider", "INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination) VALUES('lost','assigned','google','guest@example.invalid','primary',1,1)", 503},
		{"provider_failure", "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMoveFixture(t, "collective")
			if tc.sql != "" {
				calendarCheckExec(t, f.db, tc.sql)
			} else {
				c := calendar.NewService(f.db)
				c.Register(&conflictCalendar{name: "google", hostErr: map[string]error{f.owner: errors.New("private diagnostic")}})
				f.h.SetCalendar(c)
			}
			f.lookup(t, "UTC", tc.code)
			f.submit(t, "2026-06-15T11:00:00Z", tc.code)
		})
	}
}

func TestGuestMovePrivateRequests(t *testing.T) {
	f := newMoveFixture(t, "priority")
	f.lookup(t, "Missing/Zone", 400)
	req := httptest.NewRequest(http.MethodGet, "/manage/"+f.token, nil)
	req.SetPathValue("token", f.token)
	rec := httptest.NewRecorder()
	f.h.ManagePage(rec, req)
	html := rec.Body.String()
	if !strings.Contains(html, `fetch('/manage/slots'`) || !strings.Contains(html, "moveSlots(ds, ds)") || !strings.Contains(html, "moveSlots(from, to)") || strings.Contains(html, "/v1/event-types/") || strings.Contains(html, "?token=") {
		t.Fatal("reschedule picker must load both month and day through the private route")
	}
	f.token = "unrecognized"
	f.lookup(t, "UTC", 404)
}

type moveCalendar struct {
	conflictCalendar
	original slots.Interval
	overlap  bool
}

func (p *moveCalendar) FreeBusyExcluding(_ context.Context, _ string, _, _ time.Time, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	if !calendar.ExcludesBusyEvent(refs, "primary", "external", p.original.Start, p.original.End) {
		return []slots.Interval{p.original}, nil
	}
	if p.overlap {
		return []slots.Interval{{Start: p.original.Start.Add(20 * time.Minute), End: p.original.End}}, nil
	}
	return nil, nil
}

// Unpublishing stops new bookings. People who already booked can still move.
func TestGuestMoveAfterUnpublish(t *testing.T) {
	f := newMoveFixture(t, "collective")
	calendarCheckExec(t, f.db, "UPDATE event_types SET is_active=0,is_public=0")
	f.lookup(t, "UTC", 200)
	f.submit(t, "2026-06-15T11:00:00Z", 200)
}
