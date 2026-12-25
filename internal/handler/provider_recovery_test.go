package handler

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

type pendingConference struct {
	conferenceCalendar
	reads        int
	whileReading func()
}

func (p *pendingConference) MeetingLink(ctx context.Context, user, event string) (string, error) {
	p.reads++
	if p.whileReading != nil {
		p.whileReading()
	}
	return p.link, nil
}

func TestProviderDelayedMeetingLinks(t *testing.T) {
	for _, tc := range []struct{ name, provider, platform, returned, want string }{
		{"meet", "google", "google_meet", "https://meet.google.com/generated", "https://meet.google.com/generated"},
		{"teams", "microsoft", "teams", "https://teams.microsoft.com/l/meetup-join/generated", "https://teams.microsoft.com/l/meetup-join/generated"},
		{"wrong platform", "google", "google_meet", "https://teams.live.com/meet/123", ""},
		{"manual edit", "google", "google_meet", "https://meet.google.com/generated", "https://meet.google.com/manual"},
		{"changed account", "google", "google_meet", "https://meet.google.com/generated", ""},
		{"changed revision", "google", "google_meet", "https://meet.google.com/generated", ""},
		{"cancel", "google", "google_meet", "https://meet.google.com/generated", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h, db, _ := newReconcileFixture(t, "confirmed", &logs)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE bookings SET created_at='2024-01-01T00:00:00Z',location_type=?,location_value=''`, tc.platform)
			exec(`UPDATE booking_hosts SET external_event_id=NULL,needs_sync=0`)
			exec(`INSERT INTO calendar_connections (id,user_id,provider,account_kind,access_token_enc,calendar_id,is_destination) VALUES('c','host-1',?,'work','e','primary',1)`, tc.provider)
			pr := &pendingConference{conferenceCalendar: conferenceCalendar{name: tc.provider}}
			svc := calendar.NewService(db)
			svc.Register(pr)
			h.reconcileCreations(t.Context(), svc)
			if len(pr.events) != 1 || !pr.events[0].AddMeet {
				t.Fatal("conference not requested", logs.String())
			}
			pr.link = tc.returned
			switch tc.name {
			case "manual edit":
				pr.whileReading = func() { exec(`UPDATE bookings SET location_value=?`, tc.want) }
			case "changed account":
				pr.whileReading = func() { exec(`UPDATE booking_calendar_targets SET account_email='unrelated@example.invalid'`) }
			case "changed revision":
				pr.whileReading = func() { exec(`UPDATE bookings SET updated_at='2025-01-01T10:00:00Z'`) }
			case "cancel":
				pr.whileReading = func() { exec(`UPDATE bookings SET status='cancelled'`) }
			}
			h.reconcileMeetingLinks(t.Context(), svc)
			h.reconcileCreations(t.Context(), svc)
			if tc.want != "" || tc.name == "cancel" {
				h.reconcileMeetingLinks(t.Context(), svc)
			}
			var got string
			if err := db.QueryRow("SELECT location_value FROM bookings").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want || pr.reads != 1 || len(pr.events) != 1 {
				t.Fatalf("link %q, reads %d, creates %d, logs %s", got, pr.reads, len(pr.events), logs.String())
			}
		})
	}
}

func TestProviderLateEventQueuedAfterReassignment(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	if _, err := db.Exec(`DELETE FROM booking_hosts`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.saveHostEvent(t.Context(), bid, "host-1", "event", "cal", "google", time.Now(), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM retired_host_events WHERE user_id='host-1' AND event_id='event' AND provider='google'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("queued %d, err %v", n, err)
	}
}

func TestProviderRetryWhenDestinationCleared(t *testing.T) {
	var logs bytes.Buffer
	h, db, _ := newReconcileFixture(t, "confirmed", &logs)
	for _, q := range []string{
		`UPDATE bookings SET created_at='2024-01-01T00:00:00Z',location_type='google_meet',location_value=''`,
		`UPDATE booking_hosts SET external_event_id=NULL,needs_sync=0`,
		`INSERT INTO calendar_connections (id,user_id,provider,account_email,access_token_enc,calendar_id,is_destination) VALUES('c','host-1','google','original','e','primary',0)`,
		`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet) VALUES('bk-1','host-1','google','original','work',1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	pr := &conferenceCalendar{name: "google", link: "https://meet.google.com/generated"}
	svc := calendar.NewService(db)
	svc.Register(pr)
	h.reconcileCreations(t.Context(), svc)
	h.reconcileCreations(t.Context(), svc)
	if len(pr.events) != 1 || !pr.events[0].AddMeet {
		t.Fatal("lost original create", logs.String())
	}
}
