package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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
	calendarCheckExec(t, db, "UPDATE api_keys SET raven_only=1")
	query(0, "other", 422)
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(250 * time.Hour)
	body := fmt.Sprintf(`{"event_type_slug":%q,"start_at":%q,"name":"Test","email":"test@example.com","answers":[{"question_id":%q,"value":"yes"}]}`, slug, start.Format(time.RFC3339), question)
	req := httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.CreateBooking(rec, req)
	mustStatus(t, rec, 201, "create")
	first := query(0, id, 200)
	if len(first) != 1 || first[0]["guest"] != true || first[0]["email"] == "" || first[0]["manage_token"] != nil {
		t.Fatal("guest projection is incomplete or unsafe")
	}
	assertConsent := func(item map[string]any) {
		t.Helper()
		answers, ok := item["answers"].([]any)
		if !ok || len(answers) != 1 {
			t.Fatalf("missing consent: %v", item["answers"])
		}
		answer, ok := answers[0].(map[string]any)
		if !ok || answer["question"] != "Allow contact about this booking?" || answer["value"] != "yes" || answer["required_checkbox"] != float64(1) {
			t.Fatalf("changed consent: %v", answers)
		}
	}
	assertConsent(first[0])
	calendarCheckExec(t, db, "UPDATE event_type_questions SET label='Allow marketing?' WHERE id=?", question)
	assertConsent(query(0, id, 200)[0])
	calendarCheckExec(t, db, "DELETE FROM event_type_questions WHERE id=?", question)
	assertConsent(query(0, id, 200)[0])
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
	assertConsent(changed[0])
	for i := 0; i < 55; i++ {
		calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status) VALUES(?,?,?,'2030-01-02T10:00:00Z','2030-01-02T10:30:00Z','cancelled')`, fmt.Sprint(i), id, host)
	}
	page := query(0, id, 200)
	if len(page) != 50 || len(query(int64(page[49]["seq"].(float64)), id, 200)) != 6 {
		t.Fatal("incomplete pagination")
	}
}
