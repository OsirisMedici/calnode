package handler_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
)

func TestPublicBookingGrid(t *testing.T) {
	for _, tc := range []struct {
		zone, at string
		interval int
		want     int
	}{
		{"UTC", "2026-06-15T10:07:00Z", 30, 409},
		{"UTC", "2026-06-15T10:30:01Z", 30, 409},
		{"UTC", "2026-06-15T10:30:00.001Z", 30, 409},
		{"Asia/Kathmandu", "2026-06-15T10:00:00Z", 60, 409},
		{"Asia/Kathmandu", "2026-06-15T10:15:00Z", 60, 201},
		// 45 minutes does not divide the lost or repeated hour. Alignment
		// must follow the host's local midnight, not elapsed UTC time.
		{"America/New_York", "2027-03-14T03:00:00-04:00", 45, 201},
		{"America/New_York", "2027-03-14T03:15:00-04:00", 45, 409},
		{"America/New_York", "2026-11-01T01:30:00-04:00", 45, 201},
		{"America/New_York", "2026-11-01T01:30:00-05:00", 45, 201},
	} {
		t.Run(tc.zone+"/"+tc.at, func(t *testing.T) {
			h, db, key, owner := setupWorkspaceWithDB(t)
			slug, event := seedEventTypeHTTP(t, h, key)
			calendarCheckExec(t, db, "UPDATE users SET iana_timezone=? WHERE id=?", tc.zone, owner)
			calendarCheckExec(t, db, "UPDATE event_types SET slot_interval_minutes=? WHERE id=?", tc.interval, event)
			body := fmt.Sprintf(`{"event_type_slug":%q,"start_at":%q,"name":"Guest","email":"guest@example.invalid"}`, slug, tc.at)
			rec := httptest.NewRecorder()
			h.CreateBooking(rec, authReq("POST", "/v1/bookings", body, ""))
			mustStatus(t, rec, tc.want, "public slot grid")
			if tc.want == 409 {
				mustStatus(t, adminCall(h, h.RavenStaffBooking, key, "POST", "/v1/raven/staff-bookings", "", body), 201, "staff appointment")
			}
		})
	}
}

func TestPublicSlotsCrossEventMargins(t *testing.T) {
	h, db, key, host := setupWorkspaceWithDB(t)
	slug, incoming := seedEventTypeHTTP(t, h, key)
	calendarCheckExec(t, db, `UPDATE event_types SET slot_interval_minutes=15,buffer_before_minutes=15,buffer_after_minutes=30,max_future_days=3650 WHERE id=?`, incoming)
	calendarCheckExec(t, db, `INSERT INTO event_types(id,user_id,slug,name,duration_minutes,buffer_before_minutes,buffer_after_minutes) VALUES('existing',?,'existing','Consultation',30,30,15)`, host)
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(14*24*time.Hour + 12*time.Hour)
	calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('b','existing',?,?,?,'confirmed')`, host, start.Format(time.RFC3339), start.Add(30*time.Minute).Format(time.RFC3339))
	calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('seat','b',?,1)`, host)
	free := publicSlotStarts(t, h, slug, start.Format(time.DateOnly))
	// Existing occupies 11:30–12:45. Incoming occupies 15 minutes before
	// and 30 minutes after its 30-minute appointment.
	for _, tc := range []struct{ offset, want int }{{-75, 409}, {45, 409}, {-90, 201}, {60, 201}} {
		at := start.Add(time.Duration(tc.offset) * time.Minute)
		if free[at.Format(time.RFC3339)] != (tc.want == 201) {
			t.Errorf("wrong public availability for %s", at)
		}
		mustStatus(t, calendarCheckRequest(h, slug, at), tc.want, "cross-event buffers")
	}
}

func TestPendingCalendarDeletionPreservesNestedConflict(t *testing.T) {
	for _, tc := range []struct {
		name                string
		identified, overlap bool
		want                int
	}{
		{"known cancellation only", true, false, http.StatusCreated},
		{"nested event", true, true, http.StatusConflict},
		{"anonymous aggregate", false, true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db, key, host := setupWorkspaceWithDB(t)
			slug, event := seedEventTypeHTTP(t, h, key)
			start := time.Now().UTC().Truncate(24 * time.Hour).Add(14*24*time.Hour + 11*time.Hour)
			end := start.Add(30 * time.Minute)
			calendarCheckExec(t, db, "UPDATE event_types SET max_future_days=3650 WHERE id=?", event)
			calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('deleted',?,?,?,?,'cancelled')`, event, host, start.Format(time.RFC3339), end.Format(time.RFC3339))
			calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_provider,external_calendar_id,external_event_id) VALUES('seat','deleted',?,1,'google','primary','external')`, host)
			svc := calendar.NewService(db)
			orig := slots.Interval{Start: start, End: end}
			provider := &moveCalendar{original: orig, overlap: tc.overlap, conflictCalendar: conflictCalendar{name: "google", busy: map[string][]slots.Interval{host: {orig}}}}
			if tc.identified {
				svc.Register(provider)
			} else {
				svc.Register(&provider.conflictCalendar)
			}
			h.SetCalendar(svc)
			free := publicSlotStarts(t, h, slug, start.Format(time.DateOnly))
			if free[start.Format(time.RFC3339)] != (tc.want == 201) {
				t.Error("wrong availability while provider deletion pending")
			}
			mustStatus(t, calendarCheckRequest(h, slug, start), tc.want, "recheck provider at submit")
		})
	}
}

// A rotation's grid is anchored to the first non-optional host, including
// when that host is away and another time zone supplies the winning seat.
func TestPublicBookingGridForRotation(t *testing.T) {
	h, db, key, host := setupWorkspaceWithDB(t)
	slug, event := seedEventTypeHTTP(t, h, key)
	calendarCheckExec(t, db, "UPDATE users SET iana_timezone='Asia/Kathmandu' WHERE id=?", host)
	calendarCheckExec(t, db, "UPDATE event_types SET routing_mode='round_robin',slot_interval_minutes=60,max_future_days=3650 WHERE id=?", event)
	calendarCheckExec(t, db, "UPDATE event_type_hosts SET role='rotation',priority=1 WHERE event_type_id=?", event)
	calendarCheckExec(t, db, `INSERT INTO users(id,email,name,iana_timezone) VALUES('optional','optional@example.invalid','Optional','UTC'),('winner','other@example.invalid','Other','UTC')`)
	seedFullAvailabilityDB(t, db, "winner")
	calendarCheckExec(t, db, `INSERT INTO event_type_hosts(id,event_type_id,user_id,role,priority)
		VALUES('early',?,'optional','optional',0),('late',?,'winner','rotation',2)`, event, event)
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(14*24*time.Hour + 10*time.Hour)
	day := start.Format(time.DateOnly)
	calendarCheckExec(t, db, "INSERT INTO availability_overrides(id,user_id,date,is_available) VALUES('off',?,?,0)", host, day)
	free := publicSlotStarts(t, h, slug, day)
	aligned := start.Add(15 * time.Minute)
	if free[start.Format(time.RFC3339)] || !free[aligned.Format(time.RFC3339)] {
		t.Fatal("picker used the wrong rotation clock")
	}
	mustStatus(t, calendarCheckRequest(h, slug, start), 409, "off-grid rotation")
	mustStatus(t, calendarCheckRequest(h, slug, aligned), 201, "rotation fallback")
	var assigned string
	if err := db.QueryRow("SELECT host_id FROM bookings WHERE event_type_id=?", event).Scan(&assigned); err != nil || assigned != "winner" {
		t.Fatalf("rotation winner %q, err=%v", assigned, err)
	}
}
