package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRavenCredentialCannotAccessNormalAdminAPI(t *testing.T) {
	h, database, key, _ := setupWorkspaceWithDB(t)
	if _, err := database.Exec("UPDATE api_keys SET raven_only=1"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		want int
	}{{"/v1/users", 403}, {"/v1/raven/status", 200}} {
		request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		h.RequireAuth(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })(response, request)
		if response.Code != test.want {
			t.Fatalf("%s status=%d", test.path, response.Code)
		}
	}
}

// A staff appointment does not imply guest consent. Only the event owner's
// API key can use this route, even when the caller has feed access.
func TestRavenStaffBookingRequiresHostKey(t *testing.T) {
	h, database, key, _ := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, key)
	createQuestion(t, h, slug, key, `{"label":"Consent","type":"checkbox","required":true}`)
	body := `{"event_type_slug":"` + slug + `","start_at":"2026-06-15T10:00:00Z","name":"Staff QA","email":"staff@example.invalid"}`
	call := func(k string, want int) {
		t.Helper()
		req := authReq(http.MethodPost, "/v1/raven/staff-bookings", body, k)
		rec := httptest.NewRecorder()
		h.RequireAuth(h.RavenStaffBooking)(rec, req)
		mustStatus(t, rec, want, "staff booking")
	}
	call("invalid", 401)
	calendarCheckExec(t, database, "UPDATE api_keys SET raven_only=1")
	call(key, 403)
	calendarCheckExec(t, database, "UPDATE api_keys SET raven_only=0")
	req := authReq(http.MethodPost, "/v1/bookings", body, key)
	rec := httptest.NewRecorder()
	h.CreateBooking(rec, req)
	mustStatus(t, rec, 400, "public intake")
	call(key, 201)
	var count int
	if err := database.QueryRow("SELECT COUNT(*) FROM raven_booking_changes WHERE guest_page=0 AND answers_json='[]'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one staff record with no answers, got %d: %v", count, err)
	}
}
