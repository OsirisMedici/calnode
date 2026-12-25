package handler_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
)

// A fresh rotation must have one eligible candidate immediately, and use the
// requested strategy. Verify durable intake and duration on a real reservation.
func TestRoutingFreshRotationAndIntake(t *testing.T) {
	h, db, key, owner := setupWorkspaceWithDB(t)
	seedFullAvailability(t, h, key)
	req := authReq(http.MethodPost, "/v1/event-types", `{"slug":"discovery","name":"Discovery","duration_minutes":45,"routing_mode":"round_robin","rr_strategy":"priority","slot_interval_minutes":15,"max_future_days":3650}`, key)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.CreateEventType)(rec, req)
	mustStatus(t, rec, http.StatusCreated, "create discovery")
	var strategy, role string
	if err := db.QueryRow("SELECT rr_strategy,role FROM event_types e JOIN event_type_hosts h ON e.id=h.event_type_id WHERE e.slug='discovery' AND h.user_id=?", owner).Scan(&strategy, &role); err != nil {
		t.Fatal(err)
	}
	if strategy != "priority" || role != "rotation" {
		t.Fatalf("persisted %s/%s", strategy, role)
	}
	question := createQuestion(t, h, "discovery", key, `{"label":"Your goal","type":"text","required":true}`)
	start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 14).Add(10*time.Hour + 15*time.Minute)
	if !publicSlotStarts(t, h, "discovery", start.Format(time.DateOnly))[start.Format(time.RFC3339)] {
		t.Fatal("fresh rotation has no slot")
	}
	mustStatus(t, calendarCheckRequest(h, "discovery", start), http.StatusBadRequest, "missing required answer")
	body := fmt.Sprintf(`{"event_type_slug":"discovery","start_at":%q,"name":"Guest","email":"guest@example.invalid","answers":[{"question_id":%q,"value":"Project review"}]}`, start.Format(time.RFC3339), question)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.CreateBooking(rec, req)
	mustStatus(t, rec, http.StatusCreated, "valid intake")
	var end, answer string
	if err := db.QueryRow("SELECT b.end_at,a.value FROM bookings b JOIN booking_answers a ON a.booking_id=b.id WHERE b.host_id=? AND a.question_id=?", owner, question).Scan(&end, &answer); err != nil {
		t.Fatal(err)
	}
	if end != start.Add(45*time.Minute).Format(time.RFC3339) || answer != "Project review" {
		t.Fatalf("saved end %s and answer %q", end, answer)
	}
}

func TestRoutingMultipleHostsAgreeWithSubmission(t *testing.T) {
	for _, tc := range []struct {
		mode, role string
		want       int
	}{
		{"fixed", "required", 409},
		{"collective", "required", 409},
		{"fixed", "optional", 201},
		{"priority", "required", 201},
	} {
		t.Run(tc.mode+"_"+tc.role, func(t *testing.T) {
			h, db, key, _ := setupWorkspaceWithDB(t)
			slug, id := seedEventTypeHTTP(t, h, key)
			calendarCheckExec(t, db, `UPDATE event_types SET routing_mode=?,max_future_days=3650 WHERE id=?`, tc.mode, id)
			calendarCheckExec(t, db, `INSERT INTO users (id,email,name,iana_timezone) VALUES ('other','other@example.invalid','Other','UTC')`)
			seedFullAvailabilityDB(t, db, "other")
			calendarCheckExec(t, db, `INSERT INTO event_type_hosts (id,event_type_id,user_id,role,priority) VALUES ('other-seat',?,'other',?,?)`, id, tc.role, 1)
			start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 14).Add(10 * time.Hour)
			calendarCheckExec(t, db, `INSERT INTO availability_overrides (id,user_id,date,is_available) VALUES ('blocked','other',?,0)`, start.Format(time.DateOnly))
			free := publicSlotStarts(t, h, slug, start.Format(time.DateOnly))
			if free[start.Format(time.RFC3339)] != (tc.want == 201) {
				t.Error("wrong availability with an unavailable second host")
			}
			mustStatus(t, calendarCheckRequest(h, slug, start), tc.want, "submission")
			var seats int
			if err := db.QueryRow("SELECT COUNT(*) FROM booking_hosts WHERE user_id='other'").Scan(&seats); err != nil {
				t.Fatal(err)
			}
			if seats != 0 {
				t.Fatal("unavailable host received a booking")
			}
		})
	}
}

func TestRoutingInvalidTimingRules(t *testing.T) {
	h, key, _ := setupWorkspace(t)
	slug, _ := seedEventTypeHTTP(t, h, key)
	for _, rule := range []string{
		`"buffer_before_minutes":-1`, `"buffer_after_minutes":-1`, `"min_notice_minutes":-1`, `"max_future_days":-1`,
		`"slot_interval_minutes":200000000`, `"max_future_days":200000`, `"rr_strategy":"unknown"`,
	} {
		req := authReq(http.MethodPost, "/v1/event-types", fmt.Sprintf(`{"slug":"invalid","name":"Invalid","duration_minutes":30,%s}`, rule), key)
		rec := httptest.NewRecorder()
		h.RequireAuth(h.CreateEventType)(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("created %s: %d", rule, rec.Code)
		}
		if code, _ := patchET(t, h, key, slug, "{"+rule+"}"); code != http.StatusBadRequest {
			t.Errorf("patched %s: %d", rule, code)
		}
	}
}

func TestRoutingUnusableLegacyTiming(t *testing.T) {
	h, db, key, _ := setupWorkspaceWithDB(t)
	slug, id := seedEventTypeHTTP(t, h, key)
	calendarCheckExec(t, db, `UPDATE event_types SET min_notice_minutes=-10 WHERE id=?`, id)
	start := time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC)
	mustStatus(t, calendarCheckRequest(h, slug, start), http.StatusNotFound, "invalid time policy")
	if code, _ := patchET(t, h, key, slug, `{"min_notice_minutes":10}`); code != http.StatusOK {
		t.Fatalf("repair failed: %d", code)
	}
	mustStatus(t, calendarCheckRequest(h, slug, start), http.StatusCreated, "repaired time policy")
}

// A move must check every existing attendee again, even if another member
// of the original rotation could take the requested time.
func TestGuestMoveRechecksAssignedCalendars(t *testing.T) {
	for _, tc := range []struct {
		name        string
		busyFrom    int
		unavailable bool
		want        int
	}{
		{"busy", 0, false, 409},
		{"buffer", -30, false, 409},
		{"unavailable", 0, true, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db, key, owner := setupWorkspaceWithDB(t)
			_, eventID := seedEventTypeHTTP(t, h, key)
			calendarCheckExec(t, db, "UPDATE event_types SET buffer_before_minutes=15, routing_mode='round_robin' WHERE id=?", eventID)
			calendarCheckExec(t, db, "INSERT INTO users (id,email,name,iana_timezone) VALUES ('other','other@example.invalid','Other','UTC')")
			seedFullAvailabilityDB(t, db, "other")
			calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status)
			  VALUES('move',?,?,'2026-06-15T09:00:00Z','2026-06-15T09:30:00Z','confirmed')`, eventID, owner)
			calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('first','move',?,1),('second','move','other',0)`, owner)
			token := issueTestToken(t, db, "move")
			start := time.Date(2026, 6, 15, 12, tc.busyFrom, 0, 0, time.UTC)
			provider := &conflictCalendar{name: "google", busy: map[string][]slots.Interval{"other": {{Start: start, End: start.Add(30 * time.Minute)}}}}
			if tc.unavailable {
				provider.hostErr = map[string]error{"other": errors.New("private provider details")}
			}
			svc := calendar.NewService(db)
			svc.Register(provider)
			h.SetCalendar(svc)
			req := httptest.NewRequest(http.MethodPost, "/manage/"+token+"/reschedule", strings.NewReader(`{"start_at":"2026-06-15T12:00:00Z"}`))
			req.SetPathValue("token", token)
			rec := httptest.NewRecorder()
			h.RescheduleByToken(rec, req)
			mustStatus(t, rec, tc.want, "reschedule")
			if strings.Contains(rec.Body.String(), "private provider") || provider.calls.Load() != 2 {
				t.Fatal("expected a safe error after checking both attendees")
			}
			var saved string
			if err := db.QueryRow("SELECT start_at FROM bookings WHERE id='move'").Scan(&saved); err != nil || saved != "2026-06-15T09:00:00Z" {
				t.Fatalf("failed move changed reservation: %s (%v)", saved, err)
			}
		})
	}
}

// A guest asking for a single day near a month boundary may need a host's
// preceding or following date. The legacy API keeps its host-date contract.
func TestGuestDateRangeCrossesInternationalDateLine(t *testing.T) {
	for _, tc := range []struct{ hostZone, visitorZone string }{
		{"Pacific/Kiritimati", "Pacific/Honolulu"},
		{"Pacific/Honolulu", "Pacific/Kiritimati"},
	} {
		t.Run(tc.hostZone, func(t *testing.T) {
			h, db, key, host := setupWorkspaceWithDB(t)
			slug, id := seedEventTypeHTTP(t, h, key)
			calendarCheckExec(t, db, "UPDATE users SET iana_timezone=? WHERE id=?", tc.hostZone, host)
			calendarCheckExec(t, db, "UPDATE event_types SET show_taken_slots=1 WHERE id=?", id)
			visitor, err := time.LoadLocation(tc.visitorZone)
			if err != nil {
				t.Fatal(err)
			}
			date := time.Now().In(visitor).AddDate(0, 1, 0)
			first := time.Date(date.Year(), date.Month(), 1, 0, 0, 0, 0, visitor)
			day := first.Format(time.DateOnly)
			start := first.Add(9 * time.Hour)
			calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status)
			  VALUES('held',?,?,?,?,'confirmed')`, id, host, start.UTC().Format(time.RFC3339), start.Add(30*time.Minute).UTC().Format(time.RFC3339))
			calendarCheckExec(t, db, "INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('occupied','held',?,1)", host)
			req := httptest.NewRequest(http.MethodGet, "/v1/event-types/"+slug+"/slots?from="+day+"&to="+day+"&dates=visitor&tz="+tc.visitorZone, nil)
			req.SetPathValue("slug", slug)
			rec := httptest.NewRecorder()
			h.GetSlots(rec, req)
			mustStatus(t, rec, 200, "visitor range")
			var data struct{ Slots, Taken []slotResp }
			if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
				t.Fatal(err)
			}
			if len(data.Slots) == 0 || len(data.Taken) != 1 || data.Taken[0].Start != start.Format(time.RFC3339) {
				t.Fatalf("missing guest times for %s: %d free, %v taken", day, len(data.Slots), data.Taken)
			}
			for _, slot := range data.Slots {
				if !strings.HasPrefix(slot.Start, day+"T") || slot.Start == start.Format(time.RFC3339) {
					t.Fatalf("wrong guest day or busy start: %s", slot.Start)
				}
			}
		})
	}
}
