package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/slots"
)

func publicSlotStarts(t *testing.T, h *handler.Handler, slug, day string) map[string]bool {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/event-types/"+slug+"/slots?from="+day+"&to="+day+"&tz=UTC", nil)
	req.SetPathValue("slug", slug)
	rec := httptest.NewRecorder()
	h.GetSlots(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "private-client") {
		t.Fatalf("invalid public response (%d)", rec.Code)
	}
	var result struct {
		Slots []slotResp `json:"slots"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	free := map[string]bool{}
	for _, s := range result.Slots {
		free[s.Start] = true
	}
	return free
}

// The standard booking page, embed and reschedule picker all read GetSlots.
// A Raven reservation must disappear there before a visitor tries to submit.
func TestPublicSlotsRespectRavenReservations(t *testing.T) {
	h, db, key, host := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, key)
	day := time.Now().UTC().AddDate(0, 0, 14).Format(time.DateOnly)
	start, err := time.Parse(time.RFC3339, day+"T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	svc := booking.New(db)
	check := func(want bool) {
		t.Helper()
		free := publicSlotStarts(t, h, slug, day)
		for _, minutes := range []int{-30, 0, 30, 60} {
			stamp := start.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339)
			if free[stamp] != (want || minutes < 0 || minutes >= 60) {
				t.Fatalf("%s free=%v, reserved hour available=%v", stamp, free[stamp], want)
			}
		}
	}
	check(true)
	reserve := func(id, owner string) {
		t.Helper()
		_, err := svc.ReserveCapacity(t.Context(), booking.CapacityCommand{ID: id, Scope: "private-client", Items: []booking.CapacityItem{{
			ID: id, Session: id, SeatLimit: 1, Start: start, End: start.Add(time.Hour), Keys: []booking.CapacityKey{{Key: "person:" + owner, Capacity: 1}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	reserve("own", host)
	check(false)
	mustStatus(t, calendarCheckRequest(h, slug, start), http.StatusConflict, "Raven reservation")
	if _, err := svc.ReserveCapacity(t.Context(), booking.CapacityCommand{ID: "release", Scope: "private-client", Replace: []string{"own"}}); err != nil {
		t.Fatal(err)
	}
	check(true)
	// A different client does not block this host unless they share a conflict calendar.
	if _, err := db.Exec("INSERT INTO users(id,email,name,iana_timezone) VALUES('other','other@example.invalid','Other','UTC')"); err != nil {
		t.Fatal(err)
	}
	reserve("second", "other")
	check(true)
	for _, person := range []string{host, "other"} {
		if _, err := db.Exec("INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination) VALUES(?,?,'google','shared@example.invalid','primary',1,1)", person, person); err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	mustStatus(t, calendarCheckRequest(h, slug, start), http.StatusConflict, "shared conflict calendar")
	if _, err := svc.ReserveCapacity(t.Context(), booking.CapacityCommand{ID: "release-second", Scope: "private-client", Replace: []string{"second"}}); err != nil {
		t.Fatal(err)
	}
	check(true)
	mustStatus(t, calendarCheckRequest(h, slug, start), http.StatusCreated, "released slot")
	if publicSlotStarts(t, h, slug, day)[start.Format(time.RFC3339)] {
		t.Fatal("new native booking still offered")
	}
}

// Host-local slots can fall on either side of the UTC day used in the query.
// The provider filters by the actual requested time range, as a real calendar does.
func TestPublicSlotsCheckExternalBusyAcrossUTCBoundaries(t *testing.T) {
	for _, tc := range []struct {
		zone string
		hour int
	}{
		{"Pacific/Kiritimati", 9}, // previous UTC day
		{"Pacific/Honolulu", 16},  // following UTC day
	} {
		t.Run(tc.zone, func(t *testing.T) {
			h, db, key, host := setupWorkspaceWithDB(t)
			slug, _ := seedEventTypeHTTP(t, h, key)
			calendarCheckExec(t, db, "UPDATE users SET iana_timezone=? WHERE id=?", tc.zone, host)
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			date := time.Now().UTC().AddDate(0, 0, 14)
			day := date.Format(time.DateOnly)
			start := time.Date(date.Year(), date.Month(), date.Day(), tc.hour, 0, 0, 0, loc).UTC()
			end := start.Add(30 * time.Minute)
			if !publicSlotStarts(t, h, slug, day)[start.Format(time.RFC3339)] {
				t.Fatal("expected slot before connecting provider")
			}
			svc := calendar.NewService(db)
			svc.Register(&conflictCalendar{name: "google", busy: map[string][]slots.Interval{
				host: {{Start: start, End: end}},
			}})
			h.SetCalendar(svc)
			free := publicSlotStarts(t, h, slug, day)
			if free[start.Format(time.RFC3339)] || !free[end.Format(time.RFC3339)] {
				t.Fatalf("expected %s unavailable and %s free", start, end)
			}
			mustStatus(t, calendarCheckRequest(h, slug, start), http.StatusConflict, "provider busy")
			mustStatus(t, calendarCheckRequest(h, slug, end), http.StatusCreated, "adjacent free slot")
		})
	}
}

// A checks B's destination, not vice versa. Both the Raven ledger and native
// bookings must honor that direction when listing and committing a slot.
func TestPublicSlotsSharedCalendarDirection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks bool
		want   int
	}{
		{"checking_only", true, http.StatusConflict},
		{"destination_only", false, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db, key, host := setupWorkspaceWithDB(t)
			slug, eventType := seedEventTypeHTTP(t, h, key)
			calendarCheckExec(t, db, "INSERT INTO users(id,email,name,iana_timezone) VALUES('other','other@example.invalid','Other','UTC')")
			for person, checks := range map[string]bool{host: tc.checks, "other": !tc.checks} {
				calendarCheckExec(t, db, `INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination)
				 VALUES(?,?,'google','shared@example.invalid','primary',?,?)`, person, person, checks, !checks)
			}
			start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 14).Add(19 * time.Hour)
			native := start.Add(time.Hour)
			// This booking's stored local date is tomorrow, but it blocks today in UTC.
			offset := time.FixedZone("UTC+05:30", 5*3600+30*60)
			calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status)
				 VALUES('private-client',?,'other',?,?,'confirmed')`, eventType, native.In(offset).Format(time.RFC3339), native.Add(30*time.Minute).In(offset).Format(time.RFC3339))
			calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('seat','private-client','other',1)`)
			_, err := booking.New(db).ReserveCapacity(t.Context(), booking.CapacityCommand{
				ID: "reserve", Scope: "private-client", Items: []booking.CapacityItem{{
					ID: "hold", Session: "hold", SeatLimit: 1, Start: start, End: start.Add(30 * time.Minute),
					Keys: []booking.CapacityKey{{Key: "person:other", Capacity: 1}},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			free := publicSlotStarts(t, h, slug, start.Format(time.DateOnly))
			for _, at := range []time.Time{start, native} {
				if free[at.Format(time.RFC3339)] != (tc.want == http.StatusCreated) {
					t.Fatalf("unexpected availability for %s", at)
				}
				mustStatus(t, calendarCheckRequest(h, slug, at), tc.want, "shared destination booking")
			}
		})
	}
}

// An anonymous provider interval remains busy even when a cancelled booking
// matches it in UTC. Neither a shared calendar nor a host match proves identity.
func TestPublicSlotsCancelledExternalEventOwnership(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"own", http.StatusConflict},
		{"other", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db, key, host := setupWorkspaceWithDB(t)
			slug, eventType := seedEventTypeHTTP(t, h, key)
			owner := host
			if tc.name == "other" {
				owner = "other"
				calendarCheckExec(t, db, "INSERT INTO users(id,email,name,iana_timezone) VALUES('other','other@example.invalid','Other','UTC')")
				calendarCheckExec(t, db, `INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination)
				VALUES('check',?,'google','shared@example.invalid','primary',1,0),('dest','other','google','shared@example.invalid','primary',0,1)`, host)
			}
			start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 14).Add(19 * time.Hour)
			end := start.Add(30 * time.Minute)
			offset := time.FixedZone("UTC+05:30", 5*3600+30*60)
			calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES('cancelled',?,?,?,?,'cancelled')`, eventType, owner, start.In(offset).Format(time.RFC3339), end.In(offset).Format(time.RFC3339))
			calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,external_event_id) VALUES('seat','cancelled',?,'old-event')`, owner)
			svc := calendar.NewService(db)
			svc.Register(&conflictCalendar{name: "google", busy: map[string][]slots.Interval{host: {{Start: start, End: end}}}})
			h.SetCalendar(svc)
			free := publicSlotStarts(t, h, slug, start.Format(time.DateOnly))
			if free[start.Format(time.RFC3339)] != (tc.want == http.StatusCreated) {
				t.Fatalf("unexpected availability for %s", start)
			}
			mustStatus(t, calendarCheckRequest(h, slug, start), tc.want, "cancelled external event")
		})
	}
}
