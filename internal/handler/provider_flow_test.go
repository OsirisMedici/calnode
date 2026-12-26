package handler

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/mailer"
)

type conferenceCalendar struct {
	stuckProvider
	name, link string
	events     []calendar.CreateEventParams
}

func (p *conferenceCalendar) Name() string                                         { return p.name }
func (p *conferenceCalendar) HasDestination(context.Context, string) (bool, error) { return true, nil }
func (p *conferenceCalendar) CreateEvent(_ context.Context, user string, in calendar.CreateEventParams) (string, string, string, error) {
	p.events = append(p.events, in)
	return "evt-" + user, p.link, "primary", nil
}

func TestProviderBookingJoinLink(t *testing.T) {
	const teams = "https://teams.microsoft.com/l/meetup-join/generated"
	const meet = "https://meet.google.com/generated"
	const manual = "https://teams.live.com/meet/manual"
	const zoom = "https://zoom.us/j/123"
	for _, tc := range []struct {
		name, provider, kind, platform, provided, returned, want string
		auto                                                     bool
	}{
		{"personal Teams keeps manual", "microsoft", "personal", "teams", manual, teams, manual, false},
		{"business Teams generates link", "microsoft", "work", "teams", "", teams, teams, true},
		{"Google generates Meet", "google", "", "google_meet", "", meet, meet, true},
		{"calendar must not replace Zoom", "google", "", "zoom", zoom, meet, zoom, false},
		{"wrong platform", "google", "", "google_meet", "", teams, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h, database, bid := newReconcileFixture(t, "confirmed", &logs)
			if _, err := database.Exec(`INSERT INTO calendar_connections (id,user_id,provider,account_kind,access_token_enc,calendar_id,is_destination) VALUES('c','host-1',?,?,'e','primary',1)`, tc.provider, tc.kind); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`UPDATE bookings SET created_at='2024-01-01T00:00:00Z',location_type=?,location_value=?`, tc.platform, tc.provided); err != nil {
				t.Fatal(err)
			}
			p := &conferenceCalendar{name: tc.provider, link: tc.returned}
			svc := calendar.NewService(database)
			svc.Register(p)
			h.SetCalendar(svc)
			b := &booking.Booking{ID: bid, HostID: "host-1", LocationValue: tc.provided}
			input := bookingConfirmationInput{LocationType: tc.platform}
			data := &mailer.BookingData{LocationValue: tc.provided}
			hosts := []assignedHost{{UserID: "host-1", IsPrimary: true}}
			location, auto, lk := h.mintMeetingLink(t.Context(), b, input, data, hosts)
			h.createHostEvents(t.Context(), b, input, data, hosts, location, auto, lk)
			if auto != tc.auto || data.LocationValue != tc.want {
				t.Fatalf("auto=%v email=%q logs=%s", auto, data.LocationValue, logs.String())
			}
			// Simulate missing host event and no saved response after the inline call.
			if _, err := database.Exec(`UPDATE booking_hosts SET external_event_id=NULL,needs_sync=0`); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`UPDATE bookings SET location_value=?`, tc.provided); err != nil {
				t.Fatal(err)
			}
			h.reconcileCreations(t.Context(), svc)
			h.reconcileCreations(t.Context(), svc)
			var got string
			if err := database.QueryRow(`SELECT location_value FROM bookings WHERE id=?`, bid).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want || len(p.events) != 2 {
				t.Fatalf("stored=%q creates=%d logs=%s", got, len(p.events), logs.String())
			}
			for _, event := range p.events {
				if event.BookingID != bid || event.AddMeet != tc.auto || event.Location != tc.provided {
					t.Fatalf("unexpected calendar event %+v", event)
				}
			}
		})
	}
}

func TestProviderPrimaryHealsBeforeSecondary(t *testing.T) {
	var logs bytes.Buffer
	h, database, _ := newReconcileFixture(t, "confirmed", &logs)
	for _, sql := range []string{
		`UPDATE bookings SET created_at='2024-01-01T00:00:00Z',location_type='google_meet',location_value=''`,
		`UPDATE booking_hosts SET external_event_id=NULL,needs_sync=0`,
		`INSERT INTO users (id,email,name,iana_timezone) VALUES ('co-host','co@example.com','Co-host','UTC')`,
		`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary) VALUES('bh-2','bk-1','co-host',0)`,
		`INSERT INTO calendar_connections (id,user_id,provider,access_token_enc,calendar_id,is_destination) VALUES('c','host-1','google','e','primary',1),('d','co-host','google','e','primary',1)`,
	} {
		if _, err := database.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	p := &conferenceCalendar{name: "google", link: "https://meet.google.com/generated"}
	svc := calendar.NewService(database)
	svc.Register(p)
	h.reconcileCreations(t.Context(), svc)
	if len(p.events) != 2 || !p.events[0].AddMeet || p.events[1].AddMeet || p.events[1].Location != p.link {
		t.Fatalf("the hosts did not share one conference: %+v logs=%s", p.events, logs.String())
	}
}

func TestProviderMissingThenRestored(t *testing.T) {
	var logs bytes.Buffer
	h, database, _ := newReconcileFixture(t, "cancelled", &logs)
	if _, err := database.Exec(`UPDATE booking_hosts SET external_provider='google',external_event_id='original'`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE bookings SET external_event_id='original'`); err != nil {
		t.Fatal(err)
	}
	wrong := &stuckProvider{}
	svc := calendar.NewService(database)
	svc.Register(wrong)
	assertPending := func(want bool) {
		t.Helper()
		h.reconcileCancellations(t.Context(), svc)
		host, _ := hostRow(t, database)
		var linked bool
		if err := database.QueryRow(`SELECT external_event_id IS NOT NULL FROM bookings WHERE id='bk-1'`).Scan(&linked); err != nil {
			t.Fatal(err)
		}
		if linked != want || host.Valid != want {
			t.Fatalf("expected pending=%t, booking=%t host=%t", want, linked, host.Valid)
		}
	}
	assertPending(true)
	if _, calls := wrong.calls(); calls != 0 {
		t.Fatal("sent event to wrong provider")
	}
	recovered := &conferenceCalendar{name: "google"}
	svc.Register(recovered)
	assertPending(false)
	assertPending(false)
	if _, calls := recovered.calls(); calls != 1 {
		t.Fatalf("delete requests after recovery: %d", calls)
	}
}

type movingCalendar struct {
	conferenceCalendar
	move    func()
	updates []time.Time
}

func (p *movingCalendar) CreateEvent(ctx context.Context, user string, in calendar.CreateEventParams) (string, string, string, error) {
	p.move()
	return p.conferenceCalendar.CreateEvent(ctx, user, in)
}

func (p *movingCalendar) UpdateEvent(_ context.Context, _, _, _ string, start, _ time.Time) error {
	p.updates = append(p.updates, start)
	if len(p.updates) == 1 {
		p.move()
	}
	return nil
}

func TestProviderOlderResponseCannotAcknowledgeANewerMove(t *testing.T) {
	for _, initial := range []string{"inline move", "recovered move", "recovered create"} {
		t.Run(initial, func(t *testing.T) {
			var logs bytes.Buffer
			h, database, bid := newReconcileFixture(t, "confirmed", &logs)
			if _, err := database.Exec(`INSERT INTO calendar_connections (id,user_id,provider,access_token_enc,calendar_id,is_destination) VALUES('c','host-1','google','e','primary',1)`); err != nil {
				t.Fatal(err)
			}
			start := time.Now().UTC().Truncate(time.Second).Add(36 * time.Hour)
			next := start.Add(time.Hour)
			setTime := func(at time.Time) {
				if _, err := database.Exec(`UPDATE bookings SET start_at=?,end_at=?,created_at='2024-01-01T00:00:00Z' WHERE id=?`, at.Format(time.RFC3339), at.Add(30*time.Minute).Format(time.RFC3339), bid); err != nil {
					t.Fatal(err)
				}
			}
			setTime(start)
			p := &movingCalendar{conferenceCalendar: conferenceCalendar{name: "google"}, move: func() { setTime(next) }}
			svc := calendar.NewService(database)
			svc.Register(p)
			h.SetCalendar(svc)
			switch initial {
			case "inline move":
				h.moveCalendarEvents(t.Context(), bid, start, start.Add(30*time.Minute))
			case "recovered move":
				h.reconcileReschedules(t.Context(), svc)
			case "recovered create":
				if _, err := database.Exec(`UPDATE booking_hosts SET external_event_id=NULL,needs_sync=0`); err != nil {
					t.Fatal(err)
				}
				h.reconcileCreations(t.Context(), svc)
			}
			if _, pending := hostRow(t, database); pending != 1 {
				t.Fatalf("lost pending move: %s", logs.String())
			}
			before := len(p.updates)
			h.reconcileReschedules(t.Context(), svc)
			h.reconcileReschedules(t.Context(), svc)
			if len(p.updates) != before+1 || !p.updates[before].Equal(next) {
				t.Fatalf("did not recover exactly the latest time: %v logs=%s", p.updates, logs.String())
			}
		})
	}
}
