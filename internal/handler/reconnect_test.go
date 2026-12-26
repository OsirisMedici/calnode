package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
	"github.com/calnode/calnode/internal/uid"
	"golang.org/x/oauth2"
)

// loginProvider fails the free/busy check per host, as a real provider would.
type loginProvider struct {
	calendar.Provider
	errs map[string]error
}

func (*loginProvider) Name() string { return "google" }
func (p *loginProvider) FreeBusy(_ context.Context, host string, _, _ time.Time) ([]slots.Interval, error) {
	return nil, p.errs[host]
}

func expiredLogin() error {
	return fmt.Errorf("gcal: freeBusy call: %w", &oauth2.RetrieveError{ErrorCode: "invalid_grant", ErrorDescription: "Token has been expired or revoked. secret-detail"})
}

func capacityFor(start time.Time, hosts ...string) booking.CapacityCommand {
	item := booking.CapacityItem{ID: uid.New(), Session: uid.New(), SeatLimit: 1, Start: start, End: start.Add(time.Hour)}
	for _, host := range hosts {
		item.Keys = append(item.Keys, booking.CapacityKey{Key: "person:" + host, Capacity: 1})
	}
	return booking.CapacityCommand{ID: uid.New(), Scope: "client-a", Items: []booking.CapacityItem{item}}
}

func TestRavenNamesHostsWhoMustReconnect(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana", "ben", "cy")
	p := &loginProvider{errs: map[string]error{}}
	svc := calendar.NewService(f.h.db)
	svc.Register(p)
	f.h.SetCalendar(svc)
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	query := map[string]any{"candidates": []booking.CapacityCommand{capacityFor(start, "ana"), capacityFor(start, "ben"), capacityFor(start, "cy")}}
	ask := func() (int, map[string]any) {
		return ravenJSON(t, f.inviteFixture, f.h.RavenAvailability, "/v1/raven/availability", query)
	}

	p.errs = map[string]error{"ana": expiredLogin(), "cy": calendar.ErrReauthRequired}
	code, body := ask()
	if code != 503 || body["code"] != "calendar_reconnect" || !reflect.DeepEqual(body["reconnect_hosts"], []any{"ana", "cy"}) {
		t.Fatalf("expired logins: %d %v", code, body)
	}
	if raw, _ := json.Marshal(body); strings.Contains(string(raw), "secret-detail") {
		t.Fatalf("provider detail leaked: %s", raw)
	}
	if code, body = ravenJSON(t, f.inviteFixture, f.h.RavenCapacity, "/v1/raven/capacity", capacityFor(start, "ben", "cy")); code != 503 ||
		body["code"] != "calendar_reconnect" || !reflect.DeepEqual(body["reconnect_hosts"], []any{"cy"}) {
		t.Fatalf("hold with an expired login: %d %v", code, body)
	}

	// An ordinary outage must never ask anyone to sign in again.
	p.errs = map[string]error{"ben": errors.New("gcal: freeBusy status 500")}
	if code, body = ask(); code != 503 || body["code"] != nil || body["reconnect_hosts"] != nil {
		t.Fatalf("outage: %d %v", code, body)
	}
	p.errs = nil
	if code, body = ask(); code != 200 || !reflect.DeepEqual(body["available"], []any{true, true, true}) {
		t.Fatalf("recovered: %d %v", code, body)
	}
}

func TestSlotsReconnectReasonIsPrivate(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana")
	p := &loginProvider{errs: map[string]error{f.owner: expiredLogin()}}
	svc := calendar.NewService(f.h.db)
	svc.Register(p)
	f.h.SetCalendar(svc)
	day := time.Now().UTC().AddDate(0, 0, 7).Format(time.DateOnly)
	get := func(authed bool) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", "/v1/event-types/guest-list/slots?from="+day+"&to="+day, nil)
		req.SetPathValue("slug", "guest-list")
		rec := httptest.NewRecorder()
		if authed {
			req.Header.Set("X-API-Key", f.apiKey)
			f.h.RequireAuth(f.h.GetSlots)(rec, req)
		} else {
			f.h.GetSlots(rec, req)
		}
		var body map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["degraded"] != true {
			t.Fatalf("slots: %d %s", rec.Code, rec.Body)
		}
		return body
	}
	if body := get(true); body["code"] != "calendar_reconnect" || !reflect.DeepEqual(body["reconnect_hosts"], []any{f.owner}) {
		t.Errorf("integration was not told who must reconnect: %v", body)
	}
	if body := get(false); body["code"] != nil || body["reconnect_hosts"] != nil {
		t.Errorf("guest learned about a host's account: %v", body)
	}
}
