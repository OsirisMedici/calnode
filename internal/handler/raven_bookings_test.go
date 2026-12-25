package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/mailer"
)

type feedTestMailer struct{}

func (feedTestMailer) Send(context.Context, mailer.Message) error { return nil }

func TestRavenBookingChanges(t *testing.T) {
	h, db, key, host := setupWorkspaceWithDB(t)
	slug, id := seedEventTypeHTTP(t, h, key)
	wantActive := true
	query := func(after int64, event string, want int) []map[string]any {
		t.Helper()
		req := authReq(http.MethodPost, "/v1/raven/bookings", fmt.Sprintf(`{"event":%q,"host":%q,"slug":%q,"duration":30,"after":%d}`, event, host, slug, after), key)
		rec := httptest.NewRecorder()
		h.RequireAuth(h.RavenBookings)(rec, req)
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("got %d, wanted %d: %s", rec.Code, want, rec.Body.String())
		}
		var data struct {
			Items  []map[string]any `json:"items"`
			Active bool             `json:"active"`
			More   bool             `json:"more"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		if want == 200 && data.Active != wantActive {
			t.Fatal("wrong publication eligibility")
		}
		if data.More && len(data.Items) != 50 {
			t.Fatal("invalid page")
		}
		return data.Items
	}
	query(0, id, 403)
	question := createQuestion(t, h, slug, key, `{"label":"Allow contact about this booking?","type":"checkbox","required":true}`)
	h.SetMailer(feedTestMailer{}, "https://calendar.example.invalid")
	calendarCheckExec(t, db, "UPDATE server_settings SET email_from='owner@example.invalid' WHERE id=1")
	calendarCheckExec(t, db, "UPDATE event_types SET invite_delivery='calnode',max_guests=2 WHERE id=?", id)
	calendarCheckExec(t, db, "UPDATE api_keys SET raven_only=1")
	query(0, "other", 422)
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(250 * time.Hour)
	body := fmt.Sprintf(`{"event_type_slug":%q,"start_at":%q,"name":"Test","email":"test@example.com","guests":["two@guests.invalid","one@guests.invalid"],"answers":[{"question_id":%q,"value":"yes","revision":%q}]}`, slug, start.Format(time.RFC3339), question, publicQuestionRevision(t, h, slug, question))
	req := httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.CreateBooking(rec, req)
	mustStatus(t, rec, 201, "create")
	if strings.Contains(rec.Body.String(), "guests.invalid") {
		t.Fatal("public receipt exposed the guest list")
	}
	first := query(0, id, 200)
	if len(first) != 1 || first[0]["guest"] != true || first[0]["email"] == "" || first[0]["manage_token"] != nil {
		t.Fatal("guest projection is incomplete or unsafe")
	}
	assertIntake := func(item map[string]any) {
		t.Helper()
		guests, ok := item["guest_emails"].([]any)
		if !ok || len(guests) != 2 || guests[0] != "two@guests.invalid" || guests[1] != "one@guests.invalid" || item["email"] != "test@example.com" {
			t.Fatal("guest list or organizer changed")
		}
		answers, ok := item["answers"].([]any)
		if !ok || len(answers) != 1 {
			t.Fatalf("missing consent: %v", item["answers"])
		}
		answer, ok := answers[0].(map[string]any)
		if !ok || answer["question"] != "Allow contact about this booking?" || answer["value"] != "yes" || answer["required_checkbox"] != float64(1) {
			t.Fatalf("changed consent: %v", answers)
		}
	}
	assertIntake(first[0])
	// Legacy attendees without an invitation are not additional guests.
	calendarCheckExec(t, db, `INSERT INTO booking_attendees(id,booking_id,name,email,is_organizer) VALUES('legacy',?,'Legacy','unrelated@example.invalid',0)`, first[0]["id"])
	calendarCheckExec(t, db, "UPDATE event_types SET max_guests=0 WHERE id=?", id)
	calendarCheckExec(t, db, "UPDATE event_type_questions SET label='Allow marketing?' WHERE id=?", question)
	assertIntake(query(0, id, 200)[0])
	calendarCheckExec(t, db, "DELETE FROM event_type_questions WHERE id=?", question)
	assertIntake(query(0, id, 200)[0])
	wantActive = false
	calendarCheckExec(t, db, "UPDATE event_types SET is_public=0 WHERE id=?", id)
	if len(query(0, id, 200)) != 1 {
		t.Fatal("private event must still reconcile")
	}
	calendarCheckExec(t, db, "UPDATE event_types SET is_public=1 WHERE id=?", id)
	calendarCheckExec(t, db, "UPDATE event_type_hosts SET role='optional' WHERE event_type_id=?", id)
	query(0, id, 200)
	calendarCheckExec(t, db, "UPDATE event_type_hosts SET role='required' WHERE event_type_id=?", id)
	wantActive = true
	seq := int64(first[0]["seq"].(float64))
	if len(query(seq, id, 200)) != 0 {
		t.Fatal("cursor replayed a booking")
	}
	calendarCheckExec(t, db, `UPDATE bookings SET location_value='Room',status='cancelled' WHERE id=?`, first[0]["id"])
	changed := query(seq, id, 200)
	if len(changed) != 1 || changed[0]["guest"] != true || changed[0]["status"] != "cancelled" {
		t.Fatal("lost update")
	}
	// Older rows can hold a Zoom start link, which gives host controls.
	calendarCheckExec(t, db, `UPDATE bookings SET location_type='zoom',location_value='https://zoom.us/s/123?zak=private' WHERE id=?`, first[0]["id"])
	if got := query(seq, id, 200); len(got) != 1 || got[0]["location_value"] != "" {
		t.Fatal("Raven received a host link")
	}
	assertIntake(changed[0])
	for i := 0; i < 55; i++ {
		calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES(?,?,?,'2030-01-02T10:00:00Z','2030-01-02T10:30:00Z','cancelled')`, fmt.Sprint(i), id, host)
	}
	page := query(0, id, 200)
	if guests, ok := page[1]["guest_emails"].([]any); !ok || len(guests) != 0 {
		t.Fatal("guest list must be empty on unrelated bookings")
	}
	if len(page) != 50 || len(query(int64(page[49]["seq"].(float64)), id, 200)) != 6 {
		t.Fatal("incomplete pagination")
	}
}
