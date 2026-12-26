package microsoft

import (
	"context"
	"github.com/calnode/calnode/internal/calendar"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFreeBusyExcludingKeepsNestedExternalEvent(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "host")
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("$select"), "id") {
			t.Error("provider event ids not requested")
		}
		_, _ = w.Write([]byte(`{"value":[{"id":"owned","start":{"dateTime":"2031-01-06T09:00:00","timeZone":"UTC"},"end":{"dateTime":"2031-01-06T10:00:00","timeZone":"UTC"}},{"id":"external","start":{"dateTime":"2031-01-06T09:40:00","timeZone":"UTC"},"end":{"dateTime":"2031-01-06T09:50:00","timeZone":"UTC"}}]}`))
	}))
	defer server.Close()
	c.apiBase = server.URL
	refs := []calendar.EventExclusion{{Provider: "microsoft", CalendarID: "primary", EventID: "owned", Start: start, End: end}}
	busy, err := c.FreeBusyExcluding(context.Background(), "host", start, end, refs)
	if err != nil || len(busy) != 1 || !busy[0].Start.Equal(start.Add(40*time.Minute)) {
		t.Fatalf("nested external event lost: %v %v", busy, err)
	}
	refs[0].Start = start.Add(time.Minute)
	busy, err = c.FreeBusyExcluding(context.Background(), "host", start, end, refs)
	if err != nil || len(busy) != 2 {
		t.Fatalf("changed event was incorrectly excluded: %v %v", busy, err)
	}
}
func TestMalformedBusyEventFailsClosed(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "host")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"value":[{"start":{"dateTime":"bad"},"end":{"dateTime":"bad"}}]}`))
	}))
	defer server.Close()
	c.apiBase = server.URL
	if _, err := c.FreeBusy(context.Background(), "host", time.Now(), time.Now().Add(time.Hour)); err == nil {
		t.Fatal("malformed provider event opened busy time")
	}
}

func TestFreeBusyReportsRevokedLogin(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "host")
	status := http.StatusUnauthorized
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
	defer server.Close()
	c.apiBase = server.URL
	for _, want := range []bool{true, false} {
		if _, err := c.FreeBusy(context.Background(), "host", time.Now(), time.Now().Add(time.Hour)); err == nil || calendar.IsReauthErr(err) != want {
			t.Errorf("status %d: reconnect=%v, want %v (%v)", status, calendar.IsReauthErr(err), want, err)
		}
		status = http.StatusInternalServerError
	}
}
