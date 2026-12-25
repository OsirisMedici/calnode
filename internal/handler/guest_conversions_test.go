package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/branding"
)

func TestPrivateGuestCounts(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	h := f.h
	var id, host string
	if err := h.db.QueryRow("SELECT id,user_id FROM event_types WHERE slug='guest-list'").Scan(&id, &host); err != nil {
		t.Fatal(err)
	}
	sites, err := branding.ParseSites(fmt.Sprintf(`[{"origin":"https://first.example","name":"First","count_conversions":true,"events":{"guest-list":%q}}]`, id), "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	h.SetGuestSites(sites)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /book/{slug}", h.BookPage)
	mux.HandleFunc("POST /v1/bookings", h.CreateBooking)
	mux.HandleFunc("GET /v1/event-types/{slug}/conversions", h.GuestConversionTotals)
	router := h.GuestDomains(mux)
	const report = "/v1/event-types/guest-list/conversions"
	read := func(server, path string, actor *AuthUser, status int) string {
		t.Helper()
		req := httptest.NewRequest("GET", "https://"+server+".example"+path, nil)
		if actor != nil {
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyUser, *actor))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("expected %d, got %d", status, rec.Code)
		}
		return rec.Body.String()
	}
	read("first", report, nil, 404)
	read("admin", report, nil, 401)
	read("admin", report, &AuthUser{ID: "unrelated"}, 404)
	if page := read("first", "/book/guest-list?lang=es", nil, 200); !strings.Contains(page, "Incluir esta reserva") || strings.Contains(page, `id="f-count-conversion" type="checkbox" checked`) {
		t.Fatal("missing explicit opt-in")
	}
	assertTotal := func(n int) {
		t.Helper()
		raw := read("admin", report, &AuthUser{ID: host}, 200)
		var report struct {
			Total int
			Days  []map[string]any
		}
		if err := json.Unmarshal([]byte(raw), &report); err != nil || report.Total != n {
			t.Fatalf("expected %d committed conversions, got %d", n, report.Total)
		}
		for _, day := range report.Days {
			if len(day) != 2 || day["day"] == nil || day["total"] == nil {
				t.Fatal("unexpected report fields")
			}
		}
		for _, secret := range []string{"@", "attendee", "email", "booking_id", "time_zone", id, host} {
			if strings.Contains(raw, secret) {
				t.Fatal("report contained private data")
			}
		}
	}
	post := func(hour int, key string, opt bool, want int) string {
		t.Helper()
		start := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Duration(72+hour) * time.Hour)
		body := fmt.Sprintf(`{"event_type_slug":"guest-list","start_at":%q,"name":"Guest","email":"example-%d@guests.invalid","count_conversion":%t}`, start.Format(time.RFC3339), hour, opt)
		req := httptest.NewRequest("POST", "https://first.example/v1/bookings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("booking status %d, expected %d", rec.Code, want)
		}
		return rec.Body.String()
	}
	assertTotal(0)
	post(9, "declined", false, 201)
	assertTotal(0)
	post(9, "busy", true, 409)
	assertTotal(0)
	first := post(10, "accepted", true, 201)
	assertTotal(1)
	if post(10, "accepted", true, 201) != first {
		t.Fatal("lost response replay changed")
	}
	assertTotal(1)
	post(11, "accepted-second", true, 201)
	assertTotal(2)
	if _, err := h.db.Exec("INSERT INTO guest_conversion_totals VALUES (?,date('now','-30 days'),99)", id); err != nil {
		t.Fatal(err)
	}
	assertTotal(2)
	sites.ByEvent[id].CountConversions = false
	if html := read("first", "/book/guest-list", nil, 200); strings.Contains(html, `id="f-count-conversion"`) {
		t.Fatal("count opt-in exposed on disabled site")
	}
	post(12, "disabled", true, 201)
	assertTotal(2)
	f.waitFor(t, "example-12@guests.invalid", 1)
}
