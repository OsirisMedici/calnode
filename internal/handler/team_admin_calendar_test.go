package handler

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
)

type offboardingCalendar struct {
	stuckProvider
	attempts int
}

func (p *offboardingCalendar) CancelEvent(_ context.Context, user, cal, event string) error {
	if user != "host-1" || cal != "https://dav.example.com/calendars/host/home/" || event != "https://dav.example.com/calendars/host/home/ev1.ics" {
		return errors.New("wrong original calendar")
	}
	p.attempts++
	if p.attempts == 1 {
		return errors.New("synthetic outage")
	}
	return nil
}

func TestTeamAdminRetiredCalendarRecovery(t *testing.T) {
	var logs bytes.Buffer
	h, db, id := newReconcileFixture(t, "confirmed", &logs)
	if _, err := db.Exec(`INSERT INTO users(id,email,name,iana_timezone) VALUES('new','new@example.invalid','New','UTC')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE booking_hosts SET external_provider='caldav'`); err != nil {
		t.Fatal(err)
	}
	// An outage leaves the account connected, so cleanup keeps retrying.
	if _, err := db.Exec(`INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id) VALUES('dav','host-1','caldav','host','x','home')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE bookings SET external_event_id='legacy'`); err != nil {
		t.Fatal(err)
	}
	svc := booking.New(db)
	if _, err := svc.ReassignHost(t.Context(), id, "new"); err != nil {
		t.Fatal(err)
	}
	var cleared bool
	if err := db.QueryRow(`SELECT external_event_id IS NULL FROM bookings WHERE id=?`, id).Scan(&cleared); err != nil || !cleared {
		t.Fatal("new host inherited legacy calendar id")
	}
	gc := calendar.NewService(db)
	provider := &offboardingCalendar{}
	gc.Register(provider)
	h.reconcileRetiredHostEvents(t.Context(), gc)
	if _, err := svc.ReassignHost(t.Context(), id, "host-1"); !errors.Is(err, booking.ErrHostCleanupPending) {
		t.Fatalf("returned before old event cleanup: %v", err)
	}
	h.reconcileRetiredHostEvents(t.Context(), gc)
	h.reconcileRetiredHostEvents(t.Context(), gc)
	if provider.attempts != 2 {
		t.Fatalf("expected one failure and one successful delete, got %d attempts", provider.attempts)
	}
	if b, err := svc.ReassignHost(t.Context(), id, "host-1"); err != nil || b.HostID != "host-1" {
		t.Fatalf("return after cleanup: %v", err)
	}
}

// strictCalendar refuses an event ID it has already seen deleted, as Google does.
type strictCalendar struct {
	stuckProvider
	live, deleted map[string]bool
	lose          bool
}

func (p *strictCalendar) Name() string                                         { return "google" }
func (p *strictCalendar) InvitesGuests() bool                                  { return true }
func (p *strictCalendar) HasDestination(context.Context, string) (bool, error) { return true, nil }
func (p *strictCalendar) Connected(context.Context, string) (bool, error)      { return true, nil }
func (p *strictCalendar) CreateEvent(_ context.Context, user string, e calendar.CreateEventParams) (string, string, string, error) {
	id := e.EventKey(user)
	if p.deleted[id] {
		return "", "", "", errors.New("original event does not match booking")
	}
	p.live[id] = true
	if p.lose {
		p.lose = false
		return "", "", "", errors.New("lost response")
	}
	return id, "", "work", nil
}
func (p *strictCalendar) ReadBookingEvent(_ context.Context, user string, e calendar.CreateEventParams) (string, string, error) {
	if id := e.EventKey(user); p.live[id] {
		return id, "", nil
	}
	return "", "", nil
}
func (p *strictCalendar) CancelEvent(_ context.Context, _, _, id string) error {
	delete(p.live, id)
	p.deleted[id] = true
	return nil
}

func returnFixture(t *testing.T) (*Handler, *sql.DB, string, func(string)) {
	t.Helper()
	h, db, id := newReconcileFixture(t, "confirmed", &bytes.Buffer{})
	for _, q := range []string{
		`INSERT INTO users(id,email,name,iana_timezone) VALUES('new','new@example.invalid','New','UTC')`,
		`DELETE FROM calendar_connections`,
		`INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id,is_destination) VALUES('c1','host-1','google','one@example.invalid','x','work',1),('c2','new','google','two@example.invalid','x','work',1)`,
		`UPDATE booking_hosts SET external_event_id=NULL,external_provider='',external_calendar_id=NULL`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	svc := booking.New(db)
	return h, db, id, func(host string) {
		t.Helper()
		if _, err := svc.ReassignHost(t.Context(), id, host); err != nil {
			t.Fatalf("assign %s: %v", host, err)
		}
	}
}

func TestTeamAdminReturningHostGetsNewEvent(t *testing.T) {
	h, _, id, assign := returnFixture(t)
	gc := calendar.NewService(h.db)
	p := &strictCalendar{live: map[string]bool{}, deleted: map[string]bool{}}
	gc.Register(p)
	b, err := booking.New(h.db).Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	create := func(host string) (string, error) {
		event, _, cal, provider, err := gc.CreateEvent(t.Context(), host, calendar.CreateEventParams{BookingID: id, Start: b.StartAt, End: b.EndAt})
		if err == nil {
			err = h.saveHostEvent(t.Context(), id, host, event, cal, provider, b.StartAt, b.EndAt)
		}
		return event, err
	}
	first, err := create("host-1")
	if err != nil {
		t.Fatal(err)
	}
	assign("new")
	if _, err := create("new"); err != nil {
		t.Fatal(err)
	}
	h.reconcileRetiredHostEvents(t.Context(), gc)
	assign("host-1")
	p.lose = true
	if _, err := create("host-1"); err == nil {
		t.Fatal("missing synthetic failure")
	}
	again, err := create("host-1")
	if err != nil || again == first || !p.live[again] {
		t.Fatalf("returning host has no event: %q %v", again, err)
	}
	h.reconcileRetiredHostEvents(t.Context(), gc)
	if len(p.live) != 1 {
		t.Fatalf("%d live events, want only the current host's", len(p.live))
	}
}

// A disconnected account cannot delete its old event. That must not block the
// host from returning, and must not reach for a different account.
func TestTeamAdminDisconnectedCleanupDoesNotBlock(t *testing.T) {
	for _, other := range []bool{false, true} {
		h, db, id, assign := returnFixture(t)
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := db.Exec(q, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,event_id) VALUES(?,'host-1','google','one@example.invalid','work',0,'old')`, id)
		exec(`UPDATE booking_hosts SET external_event_id='old',external_provider='google',external_calendar_id='work'`)
		assign("new")
		if _, err := booking.New(db).ReassignHost(t.Context(), id, "host-1"); !errors.Is(err, booking.ErrHostCleanupPending) {
			t.Fatalf("returned while the old event can still be deleted: %v", err)
		}
		exec(`DELETE FROM calendar_connections WHERE user_id='host-1'`)
		if other {
			exec(`INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id,is_destination) VALUES('c3','host-1','google','other@example.invalid','x','work',1)`)
		}
		assign("host-1")
		var left int
		if err := h.db.QueryRow(`SELECT (SELECT count(*) FROM retired_host_events WHERE user_id='host-1')+(SELECT count(*) FROM booking_calendar_targets WHERE user_id='host-1')`).Scan(&left); err != nil || left != 0 {
			t.Fatalf("stale cleanup remains: %d %v", left, err)
		}
	}
}

func TestTeamAdminUnreachableCleanupStops(t *testing.T) {
	h, db, id, _ := returnFixture(t)
	if _, err := db.Exec(`INSERT INTO retired_host_events(booking_id,user_id,event_id,calendar_id,provider) VALUES(?,'host-1','https://dav.example.com/calendars/host/home/ev1.ics','https://dav.example.com/calendars/host/home/','caldav')`, id); err != nil {
		t.Fatal(err)
	}
	gc := calendar.NewService(db)
	gc.Register(&stuckProvider{err: unreachable{}})
	h.reconcileRetiredHostEvents(t.Context(), gc)
	var left int
	if err := db.QueryRow(`SELECT count(*) FROM retired_host_events`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("still retrying: %d %v", left, err)
	}
}
