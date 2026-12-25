package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

type lateLocationCalendar struct {
	inviteProvider
	provider, link string
	writes         []calendar.LocationUpdate
	duringRead     func()
	fail           bool
}

func (p *lateLocationCalendar) Name() string { return p.provider }
func (p *lateLocationCalendar) MeetingLink(ctx context.Context, user, event string) (string, error) {
	return p.link, nil
}
func (p *lateLocationCalendar) FillLocation(ctx context.Context, user string, u calendar.LocationUpdate) error {
	account, dest, ok := calendar.EventDestination(ctx)
	if !ok || account != "original@example.invalid" || dest != "primary" || u.EventID != "evt-1" {
		return calendar.ErrLocationConflict
	}
	if p.fail {
		return errors.New("temporary error")
	}
	if p.duringRead != nil {
		p.duringRead()
	}
	if err := u.Current(ctx); err != nil {
		return err
	}
	p.writes = append(p.writes, u)
	return nil
}

func TestRecoveredConferenceDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, kind, provider, mode string
		wantMail, wantPatch        bool
	}{
		{"zoom", "zoom", "google", "calnode", true, true},
		{"calendar owns invite", "zoom", "google", "calendar", false, true},
		{"no invite", "zoom", "google", "none", false, true},
		{"meet", "google_meet", "google", "calnode", true, false},
		{"teams", "teams", "microsoft", "calnode", true, false},
		{"cancel", "zoom", "google", "calnode", false, false},
		{"move", "zoom", "google", "calnode", false, false},
		{"host control", "zoom", "google", "calnode", false, false},
		{"replaced", "zoom", "google", "calnode", false, false},
		{"other account", "zoom", "google", "calendar", false, false},
		{"target changed", "zoom", "google", "calendar", false, false},
		{"cancel during read", "zoom", "google", "calendar", false, false},
		{"lost meeting id", "zoom", "google", "calnode", false, false},
		{"changed recipient", "zoom", "google", "calnode", false, true},
		{"uncertain mail", "zoom", "google", "calnode", false, true},
		{"secondary copy", "google_meet", "google", "calnode", true, true},
		{"pending move", "zoom", "google", "calnode", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newInviteFixture(t, true)
			f.guestEvent(t)
			h := f.h
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := h.db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE event_types SET location_type=?,location_value='',max_guests=0,invite_delivery=?`, tc.kind, tc.mode)
			exec(`UPDATE calendar_connections SET provider=?,account_email='original@example.invalid',account_kind='work'`, tc.provider)
			if tc.provider == "microsoft" {
				exec(`INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination)
 SELECT 'dest',user_id,provider,account_email,'primary',1,1 FROM calendar_connections`)
			}
			pr := &lateLocationCalendar{provider: tc.provider}
			gc := calendar.NewService(h.db)
			gc.Register(pr)
			h.SetCalendar(gc)
			id := f.postGuests(t, nil, 10, 201, "")
			first := f.waitFor(t, inviteBookerEmail, 1)
			if (icsOf(first) != "") != (tc.mode == "calnode") {
				t.Fatal("wrong original invitation sender")
			}
			if tc.mode == "calnode" {
				deadline := time.Now().Add(time.Second)
				var count int
				for {
					if err := h.db.QueryRow("SELECT count(*) FROM booking_link_mail").Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count == 1 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("missing recovery receipt")
					}
					time.Sleep(time.Millisecond)
				}
			}
			if tc.name == "secondary copy" {
				exec(`INSERT INTO users (id,email,name,iana_timezone) VALUES('co','other@example.invalid','Co','UTC')`)
				exec(`INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id,check_conflicts,is_destination)
				 VALUES('conn-2','co','google','original@example.invalid','e','primary',1,1)`)
				exec(`INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_event_id,external_calendar_id,external_provider)
				 VALUES('secondary',?,'co',0,'evt-1','primary','google')`, id)
				exec(`INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,event_id)
				 VALUES(?,'co','google','original@example.invalid','primary',0,'evt-1')`, id)
			}
			link := "https://zoom.us/j/987?pwd=example"
			if tc.kind == "zoom" {
				exec(`INSERT INTO zoom_booking_sync(booking_id,owner_id,recovery_proof) SELECT id,host_id,'verified' FROM bookings`)
				if tc.name == "host control" {
					link = "https://zoom.us/s/987?zak=test"
				}
				exec(`UPDATE bookings SET zoom_meeting_id='987',location_value=?`, link)
			} else {
				link = "https://meet.google.com/late"
				if tc.kind == "teams" {
					link = "https://teams.microsoft.com/l/meetup-join/room"
				}
				pr.link = link
				h.reconcileMeetingLinks(ctx, gc)
			}
			w := f.guestWorker()
			w.RegisterHandler("conference.invite", h.JobConferenceInvite)
			switch tc.name {
			case "changed recipient":
				exec("UPDATE booking_attendees SET email='replacement@example.invalid' WHERE is_organizer=1")
			case "uncertain mail":
				exec("UPDATE booking_link_mail SET state='sending'")
			case "cancel":
				exec("UPDATE bookings SET status='cancelled'")
			case "move":
				exec(`UPDATE bookings SET start_at='2099-01-01T10:00:00Z',end_at='2099-01-01T10:30:00Z',updated_at='2025-01-01T00:00:00Z'`)
			case "replaced":
				exec("UPDATE bookings SET location_value='https://zoom.us/j/987?pwd=other'")
			case "other account":
				exec("UPDATE calendar_connections SET account_email='other@example.invalid'")
			case "target changed":
				pr.duringRead = func() { exec("UPDATE booking_calendar_targets SET calendar_id='other'") }
			case "cancel during read":
				pr.duringRead = func() { exec("UPDATE bookings SET status='cancelled'") }
			case "lost meeting id":
				exec("UPDATE bookings SET zoom_meeting_id='98'")
			case "pending move":
				exec("UPDATE zoom_booking_sync SET pending=1")
				w.Poll(ctx)
				h.reconcileConferenceLocations(ctx, gc)
				if len(pr.writes) != 0 || strings.Count(strings.Join(f.mail.recipients(), ","), inviteBookerEmail) != 1 {
					t.Fatal("announced an unsynced Zoom slot")
				}
				exec("UPDATE zoom_booking_sync SET pending=0")
			}
			pr.fail = true
			h.reconcileConferenceLocations(ctx, gc)
			pr.fail = false
			for range 2 {
				w.Poll(ctx)
				h.reconcileConferenceLocations(ctx, gc)
			}
			if len(pr.events()) != 1 || (len(pr.writes) == 1) != tc.wantPatch || len(pr.writes) > 1 {
				t.Fatalf("events=%d location writes=%d", len(pr.events()), len(pr.writes))
			}
			if tc.wantPatch && (pr.writes[0].Location != link || (pr.writes[0].OrganizerEmail == inviteBookerEmail) != (tc.mode == "calendar")) {
				t.Fatal("wrong provider location or recipient")
			}
			if tc.name == "uncertain mail" {
				var reason string
				if err := h.db.QueryRow("SELECT last_error FROM jobs WHERE type='conference.invite'").Scan(&reason); err != nil || !strings.Contains(reason, "uncertain") {
					t.Fatal("did not preserve uncertain SMTP outcome", err)
				}
			}
			if f.mail.find("replacement@example.invalid") != nil {
				t.Fatal("mailed a different recipient")
			}
			want := 1
			if tc.wantMail {
				want++
				updated := f.waitFor(t, inviteBookerEmail, 2)
				ics := icsOf(updated)
				if !strings.Contains(ics, "UID:"+id+"@calnode") || !strings.Contains(ics, "LOCATION:"+link) || !strings.Contains(ics, inviteSenderEmail) || strings.Contains(updated.Text, "/manage/") {
					t.Fatalf("bad update: %s", ics)
				}
				var old, next int
				if _, err := fmt.Sscanf(strings.Split(icsOf(first), "SEQUENCE:")[1], "%d", &old); err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Sscanf(strings.Split(ics, "SEQUENCE:")[1], "%d", &next); err != nil {
					t.Fatal(err)
				}
				if next <= old {
					t.Fatal("update did not advance sequence")
				}
				var payload string
				if err := h.db.QueryRow("SELECT payload FROM jobs WHERE type='conference.invite'").Scan(&payload); err != nil {
					t.Fatal(err)
				}
				if err := h.JobConferenceInvite(ctx, payload); err != nil {
					t.Fatal(err)
				}
			}
			if n := strings.Count(strings.Join(f.mail.recipients(), ","), inviteBookerEmail); n != want {
				t.Fatalf("got %d attendee emails want %d", n, want)
			}
		})
	}
}

func TestRecoveredConferenceAfterReschedule(t *testing.T) {
	ctx := t.Context()
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	h := f.h
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE event_types SET location_type='zoom',location_value=''`)
	exec(`UPDATE calendar_connections SET account_email='original@example.invalid'`)
	pr := &lateLocationCalendar{provider: "google"}
	gc := calendar.NewService(h.db)
	gc.Register(pr)
	h.SetCalendar(gc)
	id := f.postGuests(t, nil, 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
	previous, err := h.bookingSvc.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO zoom_booking_sync(booking_id,owner_id,recovery_proof) SELECT id,host_id,'verified' FROM bookings`)
	moved, err := h.bookingSvc.Reschedule(ctx, id, previous.StartAt.Add(time.Hour), previous.EndAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	h.rescheduleWithReceipt(*moved, moved.EventTypeID, previous.StartAt, previous.EndAt, "")
	f.waitFor(t, inviteBookerEmail, 2)
	const link = "https://zoom.us/j/987?pwd=example"
	exec(`UPDATE bookings SET zoom_meeting_id='987',location_value=?`, link)
	exec("UPDATE zoom_booking_sync SET pending=0")
	w := f.guestWorker()
	w.RegisterHandler("conference.invite", h.JobConferenceInvite)
	for range 2 {
		w.Poll(ctx)
		h.reconcileConferenceLocations(ctx, gc)
	}
	msg := f.waitFor(t, inviteBookerEmail, 3)
	if !strings.Contains(icsOf(msg), "DTSTART:"+moved.StartAt.UTC().Format("20060102T150405Z")) || !strings.Contains(icsOf(msg), "LOCATION:"+link) ||
		strings.Count(strings.Join(f.mail.recipients(), ","), inviteBookerEmail) != 3 || len(pr.writes) != 1 || !pr.writes[0].Start.Equal(moved.StartAt) {
		t.Fatal("link did not follow only the new slot")
	}
	if err := h.bookingSvc.Cancel(ctx, moved.HostID, id, ""); err != nil {
		t.Fatal(err)
	}
	cancelled, err := h.bookingSvc.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var seq int
	if _, err := fmt.Sscanf(strings.Split(icsOf(msg), "SEQUENCE:")[1], "%d", &seq); err != nil {
		t.Fatal(err)
	}
	if h.inviteSequence(ctx, cancelled) <= seq {
		t.Fatal("cancellation did not supersede link update")
	}
}
