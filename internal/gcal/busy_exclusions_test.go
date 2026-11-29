package gcal

import (
	"context"
	"encoding/json"
	"github.com/calnode/calnode/internal/calendar"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFreeBusyExcludingKeepsNestedExternalEventsAndFollowsPages(t *testing.T) {
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	pages := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("singleEvents") != "true" {
			t.Error("recurring instances were not requested")
		}
		pages++
		if r.URL.Query().Get("pageToken") == "" {
			_, _ = w.Write([]byte(`{"timeZone":"UTC","nextPageToken":"second","items":[{"id":"owned","start":{"dateTime":"2031-01-06T09:00:00Z"},"end":{"dateTime":"2031-01-06T10:00:00Z"}},{"id":"free","transparency":"transparent"},{"id":"cancelled","status":"cancelled"},{"id":"declined","attendees":[{"self":true,"responseStatus":"declined"}]}]}`))
		} else {
			_, _ = w.Write([]byte(`{"timeZone":"UTC","items":[{"id":"external","start":{"dateTime":"2031-01-06T09:40:00Z"},"end":{"dateTime":"2031-01-06T09:50:00Z"}}]}`))
		}
	}))
	defer server.Close()
	c := newTestClient(t)
	c.apiBase = server.URL
	saveAndConnectClient(t, c, "host", "primary", "test-access")
	refs := []calendar.EventExclusion{{Provider: "google", CalendarID: "primary", EventID: "owned", Start: start, End: end}}
	busy, err := c.FreeBusyExcluding(context.Background(), "host", start, end, refs)
	if err != nil || len(busy) != 1 || !busy[0].Start.Equal(start.Add(40*time.Minute)) || pages != 2 {
		t.Fatalf("nested event lost or pages skipped: %v %v pages=%d", busy, err, pages)
	}
}

func TestIndividualBusyEventsRequireMatchingTimeAndCalendar(t *testing.T) {
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"timeZone":"Asia/Kolkata","items":[{"id":"owned","start":{"dateTime":"2031-01-06T09:05:00Z"},"end":{"dateTime":"2031-01-06T10:05:00Z"}},{"id":"all-day","start":{"date":"2031-01-06"},"end":{"date":"2031-01-07"}}]}`))
	}))
	defer server.Close()
	c := newTestClient(t)
	c.apiBase = server.URL
	refs := []calendar.EventExclusion{{Provider: "google", CalendarID: "primary", EventID: "owned", Start: start, End: end}}
	busy, err := c.eventBusy(context.Background(), server.Client(), "primary", start, end, refs)
	if err != nil || len(busy) != 2 {
		t.Fatalf("manually changed event disappeared: %v %v", busy, err)
	}
	if busy[1].Start.UTC().Format(time.RFC3339) != "2031-01-05T18:30:00Z" {
		t.Fatal("all-day timezone lost", busy[1])
	}
	refs[0].Start = start.Add(5 * time.Minute)
	refs[0].End = end.Add(5 * time.Minute)
	refs[0].CalendarID = "different"
	busy, err = c.eventBusy(context.Background(), server.Client(), "primary", start, end, refs)
	if err != nil || len(busy) != 2 {
		t.Fatalf("another calendar's event was excluded: %v %v", busy, err)
	}
}

func TestIndividualBusyFailuresNeverReturnPartialAvailability(t *testing.T) {
	for _, body := range []string{
		`{"items":[{"id":"bad","start":{"dateTime":"bad"},"end":{"dateTime":"bad"}}]}`,
		`{"nextPageToken":"repeat","items":[]}`,
	} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer server.Close()
			c := newTestClient(t)
			c.apiBase = server.URL
			if _, err := c.eventBusy(context.Background(), server.Client(), "primary", time.Now(), time.Now().Add(time.Hour), nil); err == nil {
				t.Fatal("incomplete availability accepted")
			}
		})
	}
}

func TestAmbiguousPrimaryExclusionKeepsBothGoogleAccountsBusy(t *testing.T) {
	c := newTestClient(t)
	seedUser(t, c.db, "host")
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	saveToken := func(email string) {
		enc, err := c.encrypt([]byte("test-access"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.db.Exec(`INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id,check_conflicts,is_destination,expiry_at) VALUES(?, 'host','google',?,?,'primary',1,0,?)`, email, email, enc, time.Now().Add(time.Hour).Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
	}
	saveToken("a@example.test")
	saveToken("b@example.test")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/freeBusy" {
			t.Error("ambiguous account event identity used", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"calendars": map[string]any{"primary": map[string]any{"busy": []map[string]string{{"start": start.Format(time.RFC3339), "end": end.Format(time.RFC3339)}}}}})
	}))
	defer server.Close()
	c.apiBase = server.URL
	busy, err := c.FreeBusyExcluding(context.Background(), "host", start, end, []calendar.EventExclusion{{Provider: "google", CalendarID: "primary", EventID: "owned", Start: start, End: end}})
	if err != nil || len(busy) != 2 {
		t.Fatalf("ambiguous identity opened busy time: %v %v", busy, err)
	}
	if _, err := c.db.Exec("UPDATE calendar_connections SET check_conflicts=0 WHERE account_email='b@example.test'"); err != nil {
		t.Fatal(err)
	}
	busy, err = c.FreeBusyExcluding(context.Background(), "host", start, end, []calendar.EventExclusion{{Provider: "google", CalendarID: "primary", EventID: "owned", Start: start, End: end}})
	if err != nil || len(busy) != 1 {
		t.Fatalf("deselected account made the old event identity ambiguous: %v %v", busy, err)
	}
}
