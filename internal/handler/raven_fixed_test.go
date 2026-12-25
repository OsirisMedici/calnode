package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/booking"
)

func TestRavenFixedPublication(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	h := f.h
	var id, host string
	var timing struct{ Notice, Horizon, Interval, Before, After int }
	if err := h.db.QueryRow(`SELECT id,user_id,min_notice_minutes,max_future_days,slot_interval_minutes,buffer_before_minutes,buffer_after_minutes FROM event_types WHERE slug='guest-list'`).Scan(&id, &host, &timing.Notice, &timing.Horizon, &timing.Interval, &timing.Before, &timing.After); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE api_keys SET raven_only=1")
	check := func(origin string, limit int, want bool) {
		t.Helper()
		args := map[string]any{"event": id, "host": host, "slug": "guest-list", "duration": 30, "timing": timing}
		if origin != "" {
			args["publish"] = map[string]any{"origin": origin, "max_guests": limit}
		}
		body, _ := json.Marshal(args)
		rec := f.do(t, h.RavenBookings, "POST", "/v1/raven/bookings", string(body))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), fmt.Sprintf(`"published":%t`, want)) {
			t.Fatal("unexpected publication", rec.Code, rec.Body.String())
		}
		var bound bool
		if err := h.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM raven_fixed_pages WHERE event_type_id=? AND host_id=?)`, id, host).Scan(&bound); err != nil || bound != want {
			t.Fatal("incorrect durable binding", err)
		}
	}
	check("", 0, false)
	check("https://wrong.example", 2, false)
	check("https://book.team.example", 1, false)
	for i := 0; i < 2; i++ {
		check("https://book.team.example", 2, true)
	}
	exec("UPDATE api_keys SET raven_only=0")
	exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('next','next@example.invalid','Next','UTC',0)`)
	for _, body := range []string{`{"slug":"renamed"}`, `{"duration_minutes":45}`, `{"routing_mode":"round_robin"}`} {
		if rec := f.do(t, h.PatchEventType, "PATCH", "/v1/event-types/guest-list", body); rec.Code != 409 {
			t.Fatalf("binding changed: %d %s", rec.Code, rec.Body.String())
		}
	}
	for _, v := range []struct {
		id     string
		status int
	}{{"next", 409}, {host, 200}} {
		rec := f.do(t, h.SetEventTypeHosts, "PUT", "/v1/event-types/guest-list", fmt.Sprintf(`{"hosts":[{"user_id":%q,"role":"required","priority":1}]}`, v.id))
		if rec.Code != v.status {
			t.Fatalf("host replacement: %d %s", rec.Code, rec.Body.String())
		}
	}
	b := f.postGuests(t, nil, 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
	if _, err := h.bookingSvc.ReassignHost(context.Background(), b, "next"); !errors.Is(err, booking.ErrFixedPage) {
		t.Fatal("host reassigned", err)
	}
	if rec := f.do(t, h.PatchEventType, "PATCH", "/v1/event-types/guest-list", `{"is_public":false}`); rec.Code != 200 {
		t.Fatal("could not pause publication", rec.Code)
	}
	exec("UPDATE api_keys SET raven_only=1")
	exec("UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id=?", host)
	// A separate active service principal can still read outstanding changes.
	exec(`UPDATE users SET is_admin=1 WHERE id='next'`)
	exec(`UPDATE api_keys SET user_id='next'`)
	rec := f.do(t, h.RavenBookings, "POST", "/v1/raven/bookings", fmt.Sprintf(`{"event":%q,"host":%q,"slug":"guest-list","duration":30}`, id, host))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), b) || !strings.Contains(rec.Body.String(), `"active":false`) {
		t.Fatal("paused event lost reconciliation", rec.Code)
	}
}

func TestGuestCalendarUIDDoesNotGrantBookingAccess(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	id := f.postGuests(t, []string{guestOne}, 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
	f.guestWorker().Poll(context.Background())
	if !strings.Contains(icsOf(f.waitFor(t, guestOne, 1)), "UID:"+id+"@calnode") {
		t.Fatal("expected a stable UID in guest attachment")
	}
	if _, err := f.h.db.Exec(`UPDATE bookings SET status='cancelled',cancellation_reason='private reason',location_value='+1 555 123 0000',payment_status='paid',amount_paid_cents=1000,amount_paid_currency='USD' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	get := func(u *AuthUser) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/bookings/"+id, nil)
		req.SetPathValue("id", id)
		if u != nil {
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyUser, *u))
		}
		rec := httptest.NewRecorder()
		f.h.GetBooking(rec, req)
		if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("cacheable receipt")
		}
		return rec
	}
	rec := get(nil)
	var got map[string]any
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got) != 3 || got["id"] != id || got["status"] != "cancelled" || got["invite_delivery"] != "calnode" {
		t.Fatal("unapproved public fields")
	}
	if rec := get(&AuthUser{ID: "unrelated"}); rec.Code != 404 {
		t.Fatal("unassigned member saw booking")
	}
	var host string
	if err := f.h.db.QueryRow("SELECT host_id FROM bookings WHERE id=?", id).Scan(&host); err != nil {
		t.Fatal(err)
	}
	for _, u := range []AuthUser{{ID: host}, {ID: "admin", IsAdmin: true}} {
		if rec := get(&u); rec.Code != 200 || !strings.Contains(rec.Body.String(), "private reason") {
			t.Fatal("authorized booking omitted private details")
		}
	}
}
