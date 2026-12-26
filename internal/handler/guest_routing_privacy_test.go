package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/calnode/calnode/internal/branding"
	"github.com/calnode/calnode/internal/llm"
)

func TestBoundGuestRoutes(t *testing.T) {
	h, _, _ := newRefundTestSetup(t)
	h.SetPublicBaseURL("https://default.example")
	sites, err := branding.ParseSites(`[{"origin":"https://studio.example","name":"Studio","events":{"et-pay":"et-pay"}}]`, "https://admin.example", "https://default.example")
	if err != nil {
		t.Fatal(err)
	}
	h.SetGuestSites(sites)

	t.Run("assistant blocked before the model", func(t *testing.T) {
		var calls atomic.Int32
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(w, "unexpected model request", 500)
		}))
		defer model.Close()
		h.SetLLM(llm.New(llm.Config{Endpoint: model.URL, Model: "fake"}))
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/event-types/{slug}/assistant", h.BookingAssistant)
		for _, host := range []string{"studio", "admin", "default"} {
			req := httptest.NewRequest(http.MethodPost, "https://"+host+".example/v1/event-types/et-pay/assistant",
				strings.NewReader(`{"messages":[{"role":"user","content":"show times"}]}`))
			rec := httptest.NewRecorder()
			h.GuestDomains(mux).ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound || calls.Load() != 0 {
				t.Fatalf("%s: status=%d model requests=%d", host, rec.Code, calls.Load())
			}
		}
	})

	t.Run("assistant rejects a reassigned slug during a model call", func(t *testing.T) {
		if _, err := h.loadBookableEventType(t.Context(), "et-pay"); err != nil {
			t.Fatalf("expected an active replacement event: %v", err)
		}
		ctx := context.WithValue(t.Context(), assistantEventKey{}, "old-event")
		if _, ok := h.assistantSystemPrompt(ctx, "et-pay", "UTC", "en"); ok {
			t.Fatal("sent a replacement event to the model")
		}
		out, _ := h.runAssistantTool(ctx, "et-pay", "UTC", "en", "find_available_slots", "{}")
		if !strings.HasPrefix(out, "error:") {
			t.Fatal("offered availability for the replacement event")
		}
		out, booked := h.runAssistantTool(ctx, "et-pay", "UTC", "en", "book", `{"slot_start":"2099-01-03T10:00:00Z","name":"Taylor","email":"taylor@example.invalid"}`)
		if booked != nil || !strings.Contains(out, "no longer available") {
			t.Fatalf("unexpected result for a reassigned slug: %q", out)
		}
	})

	t.Run("checkout returns to the bound event", func(t *testing.T) {
		refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
			const base = "https://studio.example/book/et-pay"
			if r.FormValue("success_url") != base+"?paid=1&session_id={CHECKOUT_SESSION_ID}" || r.FormValue("cancel_url") != base {
				t.Error("checkout did not use the client site for both returns")
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"cs_test","url":"https://checkout.invalid/session"}`)
		})
		link, err := h.startBookingCheckout(t.Context(), h.getPaymentProvider(), "b-pay", "et-pay", 100, "usd", "Call", "et-pay", "test@example.invalid")
		if err != nil || link != "https://checkout.invalid/session" {
			t.Fatalf("checkout: %q, %v", link, err)
		}
	})
}

func TestGuestZoomManualLinkPrivacy(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	for _, link := range []string{
		"https://zoom.us/s/123", "https://zoom.us/j/123?zak=private", "https://zoom.us/j/123?ZAK=private",
		"https://zoom.us/j/123?pwd=p&%7Aak=private", "https://zoom.us/j/123#zak=private", "https://user@zoom.us/j/123",
	} {
		for _, kind := range []string{"zoom", "custom_video", "link"} {
			if f.h.validateLocation(t.Context(), "", kind, &link) == nil {
				t.Fatalf("%s accepted a host-only URL", kind)
			}
		}
	}
	for _, link := range []string{"https://us02web.zoom.us/j/123?pwd=example", "https://example.zoom.us/my/room", "https://zoomgov.com/w/456"} {
		if !safeGuestConference("zoom", link) {
			t.Errorf("rejected guest link %q", link)
		}
	}
	// A dangerous older event must not put its location into the create response.
	if _, err := f.h.db.Exec(`UPDATE event_types SET location_type='zoom',location_value='https://zoom.us/s/123?zak=private' WHERE slug='guest-list'`); err != nil {
		t.Fatal(err)
	}
	f.postGuests(t, nil, 11, http.StatusNotFound, "")
	// An existing booking may still be managed without exposing its host URL.
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET location_type='zoom',location_value='https://zoom.us/s/123?zak=private' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	b, err := h.bookingSvc.Get(t.Context(), "b-pay")
	if err != nil || b.LocationValue != "" {
		t.Fatalf("legacy booking exposed a host link or failed to load: %v", err)
	}
}
