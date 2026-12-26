package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/calnode/calnode/internal/branding"
)

// A copied link or embed from the identity host must work from a guest browser.
func TestEditorBookingLinks(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	h := f.h
	h.publicBaseURL = "https://public.example"
	var id string
	if err := h.db.QueryRow("SELECT id FROM event_types WHERE slug='guest-list'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	check := func(slug, want string) {
		t.Helper()
		for _, list := range []bool{false, true} {
			path, fn := "/v1/event-types/"+slug, h.GetEventType
			if list {
				path, fn = "/v1/event-types", h.ListEventTypes
			}
			r := f.do(t, fn, http.MethodGet, path, "")
			if r.Code != 200 {
				t.Fatalf("get %s: %d", path, r.Code)
			}
			var result map[string]any
			if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if list {
				result = result["items"].([]any)[0].(map[string]any)
			}
			if got := result["booking_url"]; got != want {
				t.Errorf("%s returned %v, want %q", path, got, want)
			}
		}
	}
	check("guest-list", "https://public.example/book/guest-list")
	sites, err := branding.ParseSites(fmt.Sprintf(`[{"origin":"https://studio.example","name":"North","events":{"guest-list":%q}}]`, id), "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	h.SetGuestSites(sites)
	check("guest-list", "https://studio.example/book/guest-list")
	// A stale deployment binding must not produce either the old URL or an admin link.
	if _, err := h.db.Exec("UPDATE event_types SET slug='renamed' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	check("renamed", "")
}
