package microsoft

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

func TestTeamsRetryHasOneTransactionPerHostAndBooking(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")
	start := time.Date(2027, 4, 8, 7, 0, 0, 0, time.UTC)
	p := calendar.CreateEventParams{BookingID: "booking-one", Start: start, End: start.Add(time.Hour), AddMeet: true}
	var transaction string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphEventReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if !req.IsOnlineMeeting || req.OnlineMeetingProvider != "teamsForBusiness" || req.TransactionID == "" {
			t.Errorf("missing Teams request or transaction: %+v", req)
		}
		if transaction == "" {
			transaction = req.TransactionID
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if transaction != req.TransactionID {
			t.Error("transaction changed on retry")
		}
		_, _ = w.Write([]byte(`{"id":"graph-event","onlineMeeting":{"joinUrl":"https://teams.microsoft.com/l/meetup-join/test"}}`))
	}))
	defer srv.Close()
	c.apiBase = srv.URL
	if _, _, _, err := c.CreateEvent(t.Context(), "u1", p); err == nil {
		t.Fatal("expected uncertain first result")
	}
	id, link, _, err := c.CreateEvent(t.Context(), "u1", p)
	if err != nil || id != "graph-event" || link != "https://teams.microsoft.com/l/meetup-join/test" {
		t.Fatalf("id=%q join=%q err=%v", id, link, err)
	}
	p.BookingID = "booking-two"
	if transaction == p.EventKey("u1") {
		t.Fatal("reused transaction for a different booking")
	}
}
