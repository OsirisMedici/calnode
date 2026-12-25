package gcal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

func TestBookingRetryRecoversTheOriginalGoogleMeeting(t *testing.T) {
	c := newTestClient(t)
	saveDestinationConnection(t, c, "host", "primary")
	start := time.Date(2027, 4, 8, 7, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "booking-one", Start: start, End: start.Add(time.Hour), AddMeet: true}
	var event calEventReq
	var creates, reads int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var req calEventReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			if req.ID == "" || req.ID != p.EventKey("host") || req.ConferenceData == nil || req.ConferenceData.CreateRequest == nil || req.ConferenceData.CreateRequest.RequestID != req.ID {
				t.Errorf("wrong id or conference key: %+v", req)
			}
			if event.ID != "" && event.ID == req.ID {
				w.WriteHeader(http.StatusConflict)
				return
			}
			event = req
			creates++
			// The provider recorded the event, but its response never arrived intact.
			w.WriteHeader(http.StatusBadGateway)
		case http.MethodGet:
			reads++
			if r.URL.Path != "/calendars/primary/events/"+event.ID {
				t.Errorf("wrong lookup path %s", r.URL.Path)
			}
			_ = json.NewEncoder(w).Encode(calEventResp{ID: event.ID, HangoutLink: "https://meet.google.com/a-b-c", Start: event.Start, End: event.End})
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	if _, _, _, err := c.CreateEvent(t.Context(), "host", p); err == nil {
		t.Fatal("expected uncertain first result")
	}
	id, link, _, err := c.CreateEvent(t.Context(), "host", p)
	if err != nil || id != p.EventKey("host") || link != "https://meet.google.com/a-b-c" || creates != 1 || reads != 1 {
		t.Fatalf("id=%q join=%q err=%v creates=%d reads=%d", id, link, err, creates, reads)
	}
	if id == p.EventKey("participant") {
		t.Fatal("co-host event key reused")
	}
}
