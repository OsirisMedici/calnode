package handler

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
	"github.com/calnode/calnode/internal/uid"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type testBusyEvent struct {
	ID string
	slots.Interval
}

type ravenEventProvider struct {
	inviteProvider
	updates, cancels int
	createErr        error
	busy             []testBusyEvent
}

func (p *ravenEventProvider) CreateEvent(ctx context.Context, host string, params calendar.CreateEventParams) (string, string, string, error) {
	id, _, cal, err := p.inviteProvider.CreateEvent(ctx, host, params)
	if p.createErr != nil {
		return "", "", "", p.createErr
	}
	return id, "https://meet.google.com/qa-synthetic", cal, err
}
func (p *ravenEventProvider) UpdateEvent(context.Context, string, string, string, time.Time, time.Time) error {
	p.updates++
	return nil
}
func (p *ravenEventProvider) CancelEvent(context.Context, string, string, string) error {
	p.cancels++
	return nil
}
func (p *ravenEventProvider) FreeBusy(context.Context, string, time.Time, time.Time) ([]slots.Interval, error) {
	var out []slots.Interval
	for _, event := range p.busy {
		out = append(out, event.Interval)
	}
	return out, nil
}
func (p *ravenEventProvider) FreeBusyExcluding(_ context.Context, _ string, _, _ time.Time, refs []calendar.EventExclusion) ([]slots.Interval, error) {
	var out []slots.Interval
	for _, event := range p.busy {
		if !calendar.ExcludesBusyEvent(refs, "primary", event.ID, event.Start, event.End) {
			out = append(out, event.Interval)
		}
	}
	return out, nil
}
func (p *ravenEventProvider) ListCalendars(context.Context, string, string) ([]calendar.CalendarInfo, error) {
	return []calendar.CalendarInfo{{ID: "primary", Name: "Work", Primary: true, Writable: true}, {ID: "readonly", Name: "Shared", Writable: false}}, nil
}
func ravenJSON(t *testing.T, f *inviteFixture, handler http.HandlerFunc, path string, value any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(value)
	req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
	req.Header.Set("X-API-Key", f.apiKey)
	rec := httptest.NewRecorder()
	f.h.RequireAuth(handler)(rec, req)
	var result map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &result)
	return rec.Code, result
}
func TestRavenEventsDurableLifecycleAndOwnBusyExclusion(t *testing.T) {
	f := newInviteFixture(t, false)
	p := &ravenEventProvider{}
	svc := calendar.NewService(f.h.db)
	svc.Register(p)
	f.h.SetCalendar(svc)
	var host string
	_ = f.h.db.QueryRow("SELECT id FROM users WHERE email=?", inviteHostEmail).Scan(&host)
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	item := booking.CapacityItem{ID: "raven:one", Session: "session-one", SeatLimit: 1, Start: start, End: end, Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}
	command := booking.CapacityCommand{ID: uid.New(), Scope: "client-a", Items: []booking.CapacityItem{item}, RetainReplaced: true}
	if _, err := f.h.bookingSvc.ReserveCapacity(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	if err := f.h.bookingSvc.FinalizeCapacity(context.Background(), command.ID, command.Scope); err != nil {
		t.Fatal(err)
	}
	effect := func(command booking.CapacityCommand, cancel bool) map[string]any {
		return map[string]any{"command_id": uid.New(), "capacity_command": command.ID, "scope": command.Scope, "session": item.Session, "item": item.ID, "host": host, "cancel": cancel, "start": item.Start, "end": item.End, "reserved_start": item.Start, "reserved_end": item.End, "title": "Consultation", "location": "", "add_meet": true}
	}
	first := effect(command, false)
	for range 2 {
		if code, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", first); code != 200 || r["status"] != "synced" {
			t.Fatal(code, r)
		}
	}
	if len(p.events()) != 1 {
		t.Fatal("duplicate provider create", len(p.events()))
	}
	first["title"] = "Changed"
	if code, _ := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", first); code != 409 {
		t.Fatal("changed effect key", code)
	}
	p.busy = []testBusyEvent{{"evt-1", slots.Interval{Start: start, End: end}}, {"external", slots.Interval{Start: end.Add(15 * time.Minute), End: end.Add(20 * time.Minute)}}}
	item.Start = start.Add(30 * time.Minute)
	item.End = end.Add(30 * time.Minute)
	moved := booking.CapacityCommand{ID: uid.New(), Scope: command.Scope, Replace: []string{item.ID}, Items: []booking.CapacityItem{item}, RetainReplaced: true}
	if code, _ := ravenJSON(t, f, f.h.RavenCapacity, "/v1/raven/capacity", moved); code != 409 {
		t.Fatal("unrelated external conflict ignored", code)
	}
	// A distinct external event entirely inside the owned event used to be
	// erased by interval subtraction, allowing an overlapping reschedule.
	p.busy[1].Interval = slots.Interval{Start: start.Add(40 * time.Minute), End: start.Add(50 * time.Minute)}
	if code, _ := ravenJSON(t, f, f.h.RavenCapacity, "/v1/raven/capacity", moved); code != 409 {
		t.Fatal("nested external event was hidden", code)
	}
	if code, result := ravenJSON(t, f, f.h.RavenAvailability, "/v1/raven/availability", map[string]any{"candidates": []booking.CapacityCommand{moved}}); code != 200 || result["available"].([]any)[0] != false {
		t.Fatal("nested conflict advertised available", code, result)
	}
	p.busy = p.busy[:1]
	foreignItem := item
	foreignItem.ID = "raven:foreign"
	foreign := booking.CapacityCommand{ID: uid.New(), Scope: "client-b", Items: []booking.CapacityItem{foreignItem}, RetainReplaced: true}
	if code, _ := ravenJSON(t, f, f.h.RavenCapacity, "/v1/raven/capacity", foreign); code != 409 {
		t.Fatal("provider event exclusion bypassed another client's ledger", code)
	}
	if code, r := ravenJSON(t, f, f.h.RavenCapacity, "/v1/raven/capacity", moved); code != 200 {
		t.Fatal("own calendar event blocked reschedule", code, r)
	}
	update := effect(moved, false)
	if _, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", update); r["status"] != "pending" {
		t.Fatal("provider moved before Raven commit", r)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), moved.ID, moved.Scope)
	if code, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", update); code != 200 || r["status"] != "synced" {
		t.Fatal(code, r)
	}
	if p.updates != 1 || len(p.events()) != 1 {
		t.Fatal("reschedule created a second provider event")
	}
	cancelled := booking.CapacityCommand{ID: uid.New(), Scope: command.Scope, Replace: []string{item.ID}, RetainReplaced: true}
	if _, err := f.h.bookingSvc.ReserveCapacity(context.Background(), cancelled); err != nil {
		t.Fatal(err)
	}
	cancelEffect := effect(cancelled, true)
	if _, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", cancelEffect); r["status"] != "pending" {
		t.Fatal(r)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), cancelled.ID, cancelled.Scope)
	for range 2 {
		if code, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", cancelEffect); code != 200 || r["status"] != "synced" {
			t.Fatal(code, r)
		}
	}
	if p.cancels != 1 {
		t.Fatal("duplicate provider cancellation", p.cancels)
	}
}
func TestRavenEventUnknownCreateNeverDuplicatesAndCalendarPickerValidatesProviderData(t *testing.T) {
	f := newInviteFixture(t, false)
	p := &ravenEventProvider{createErr: errors.New("provider accepted, response lost")}
	svc := calendar.NewService(f.h.db)
	svc.Register(p)
	f.h.SetCalendar(svc)
	var host string
	_ = f.h.db.QueryRow("SELECT id FROM users WHERE email=?", inviteHostEmail).Scan(&host)
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	cmd := booking.CapacityCommand{ID: uid.New(), Scope: "client-a", Items: []booking.CapacityItem{{ID: "raven:one", Session: "s", SeatLimit: 1, Start: start, End: end, Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}}}
	_, err := f.h.bookingSvc.ReserveCapacity(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), cmd.ID, cmd.Scope)
	effect := map[string]any{"command_id": uid.New(), "capacity_command": cmd.ID, "scope": cmd.Scope, "session": "s", "item": "raven:one", "host": host, "start": start, "end": end, "reserved_start": start, "reserved_end": end, "title": "Consultation"}
	for range 2 {
		if code, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", effect); code != 200 || r["status"] != "unknown" {
			t.Fatal(code, r)
		}
	}
	if len(p.events()) != 1 {
		t.Fatal("uncertain create was retried")
	}
	picker := map[string]any{"host": host, "provider": "google", "account": ""}
	if code, r := ravenJSON(t, f, f.h.RavenCalendars, "/v1/raven/calendars", picker); code != 200 || len(r["calendars"].([]any)) != 2 {
		t.Fatal(code, r)
	}
	picker["save"] = true
	picker["calendars"] = []calendar.CalendarSelection{{CalendarInfo: calendar.CalendarInfo{ID: "primary"}, CheckConflicts: true}, {CalendarInfo: calendar.CalendarInfo{ID: "readonly"}, IsDestination: true}}
	if code, _ := ravenJSON(t, f, f.h.RavenCalendars, "/v1/raven/calendars", picker); code != 422 {
		t.Fatal("read-only calendar accepted", code)
	}
	picker["calendars"] = []calendar.CalendarSelection{{CalendarInfo: calendar.CalendarInfo{ID: "primary", Name: "forged"}, CheckConflicts: true, IsDestination: true}, {CalendarInfo: calendar.CalendarInfo{ID: "readonly"}}}
	if code, r := ravenJSON(t, f, f.h.RavenCalendars, "/v1/raven/calendars", picker); code != 200 || r["calendars"].([]any)[0].(map[string]any)["name"] != "Work" {
		t.Fatal("provider identity not canonical", code, r)
	}
}

func TestRavenClassEventPersistsUntilLastSeatIsCancelled(t *testing.T) {
	f := newInviteFixture(t, false)
	p := &ravenEventProvider{}
	svc := calendar.NewService(f.h.db)
	svc.Register(p)
	f.h.SetCalendar(svc)
	var host string
	_ = f.h.db.QueryRow("SELECT id FROM users WHERE email=?", inviteHostEmail).Scan(&host)
	start := time.Date(2031, 1, 6, 9, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	first := booking.CapacityItem{ID: "raven:seat-1", Session: "class-session", SeatLimit: 3, Start: start, End: end, Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}
	command := booking.CapacityCommand{ID: uid.New(), Scope: "class-client", Items: []booking.CapacityItem{first}}
	_, err := f.h.bookingSvc.ReserveCapacity(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), command.ID, command.Scope)
	effect := func(cmd booking.CapacityCommand, item string, cancel bool) map[string]any {
		return map[string]any{"command_id": uid.New(), "capacity_command": cmd.ID, "scope": cmd.Scope, "session": first.Session, "item": item, "host": host, "cancel": cancel, "start": start, "end": end, "reserved_start": start, "reserved_end": end, "title": "Class"}
	}
	if code, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", effect(command, first.ID, false)); code != 200 || r["status"] != "synced" {
		t.Fatal(code, r)
	}
	p.busy = []testBusyEvent{{"evt-1", slots.Interval{Start: start, End: end}}}
	second := first
	second.ID = "raven:seat-2"
	next := booking.CapacityCommand{ID: uid.New(), Scope: command.Scope, Items: []booking.CapacityItem{second}}
	if code, r := ravenJSON(t, f, f.h.RavenCapacity, "/v1/raven/capacity", next); code != 200 {
		t.Fatal("same class event blocked another seat", code, r)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), next.ID, next.Scope)
	if code, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", effect(next, second.ID, false)); code != 200 || r["status"] != "synced" {
		t.Fatal(code, r)
	}
	if len(p.events()) != 1 {
		t.Fatal("class seats created separate provider events")
	}
	foreign := booking.CapacityCommand{ID: uid.New(), Scope: "different-client", Items: []booking.CapacityItem{{ID: "other", Session: "other", SeatLimit: 1, Start: start, End: end, Keys: first.Keys}}}
	if code, _ := ravenJSON(t, f, f.h.RavenCapacity, "/v1/raven/capacity", foreign); code != 409 {
		t.Fatal("other client reused the class event", code)
	}
	cancelOne := booking.CapacityCommand{ID: uid.New(), Scope: command.Scope, Replace: []string{first.ID}}
	_, err = f.h.bookingSvc.ReserveCapacity(context.Background(), cancelOne)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), cancelOne.ID, cancelOne.Scope)
	if _, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", effect(cancelOne, first.ID, true)); r["status"] != "superseded" {
		t.Fatal(r)
	}
	if p.cancels != 0 {
		t.Fatal("cancelling one attendee removed the whole class")
	}
	cancelLast := booking.CapacityCommand{ID: uid.New(), Scope: command.Scope, Replace: []string{second.ID}}
	_, err = f.h.bookingSvc.ReserveCapacity(context.Background(), cancelLast)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.h.bookingSvc.FinalizeCapacity(context.Background(), cancelLast.ID, cancelLast.Scope)
	if _, r := ravenJSON(t, f, f.h.RavenEvent, "/v1/raven/events", effect(cancelLast, second.ID, true)); r["status"] != "synced" {
		t.Fatal(r)
	}
	if p.cancels != 1 {
		t.Fatal("last class seat did not remove its event")
	}
}
