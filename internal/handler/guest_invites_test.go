package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/worker"
)

const guestOne = "april@guests.invalid"
const guestTwo = "may@guests.invalid"

func (f *inviteFixture) guestEvent(t *testing.T) {
	t.Helper()
	r := f.do(t, f.h.CreateEventType, "POST", "/v1/event-types",
		`{"slug":"guest-list","name":"Design consultation","duration_minutes":30,"location_type":"in_person","location_value":"Studio B","max_active_bookings":0,"max_future_days":0,"invite_delivery":"calnode","max_guests":2}`)
	if r.Code != 201 || !strings.Contains(r.Body.String(), `"max_guests":2`) {
		t.Fatalf("guest settings: %d %s", r.Code, r.Body.String())
	}
}

func (f *inviteFixture) postGuests(t *testing.T, guests []string, hour, want int, key string) string {
	t.Helper()
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Duration(72+hour) * time.Hour)
	data, _ := json.Marshal(map[string]any{"event_type_slug": "guest-list", "name": "Private Booker", "email": inviteBookerEmail, "start_at": start, "timezone": "UTC", "guests": guests})
	req := httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(string(data)))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	f.h.CreateBooking(rec, req)
	if rec.Code != want {
		t.Fatalf("book: want %d got %d %s", want, rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "guests.invalid") {
		t.Fatal("public response included guest addresses")
	}
	var b struct {
		ID string `json:"id"`
	}
	if want == 201 && (json.Unmarshal(rec.Body.Bytes(), &b) != nil || b.ID == "") {
		t.Fatal("missing booking")
	}
	return b.ID
}
func (f *inviteFixture) guestWorker() *worker.Worker {
	w := worker.New(f.h.db, nil, f.h.logger, worker.WithMailer(f.mail))
	w.RegisterHandler("guest.invite", f.h.JobGuestInvitation)
	return w
}
func guestMessage(t *testing.T, m *mailer.Message, id, recipient, other, method string, seq int) {
	t.Helper()
	ics := icsOf(m)
	if len(m.To) != 1 || m.To[0] != recipient || len(m.Attachments) != 1 || !strings.Contains(ics, "UID:"+id+"@calnode") || !strings.Contains(ics, "METHOD:"+method) || !strings.Contains(ics, fmt.Sprintf("SEQUENCE:%d", seq)) || !strings.Contains(ics, "mailto:"+recipient) {
		t.Fatalf("incorrect guest invite %s: %s", m.Subject, ics)
	}
	for _, private := range []string{inviteBookerEmail, "Private Booker", other, inviteHostEmail, "private reason", "/manage/"} {
		if strings.Contains(m.Text+m.HTML+ics, private) {
			t.Errorf("extra guest received private data: %s", private)
		}
	}
}
func TestAdditionalGuestLifecycle(t *testing.T) {
	f := newRSVPFixture(t)
	f.guestEvent(t)
	ctx := context.Background()
	id := f.postGuests(t, []string{guestOne, guestTwo}, 10, 201, "replay-key")
	primary := f.waitFor(t, inviteBookerEmail, 1)
	if strings.Contains(primary.Text+primary.HTML+icsOf(primary), guestOne) {
		t.Fatal("guests included on primary invite")
	}
	if got := f.postGuests(t, []string{guestOne, guestTwo}, 10, 201, "replay-key"); got != id {
		t.Fatal("idempotent retry created a second booking")
	}
	w := f.guestWorker()
	w.Poll(ctx)
	w.Poll(ctx)
	first := f.waitFor(t, guestOne, 1)
	guestMessage(t, first, id, guestOne, guestTwo, "REQUEST", 1)
	guestMessage(t, f.waitFor(t, guestTwo, 1), id, guestTwo, guestOne, "REQUEST", 1)
	for _, p := range f.cal.events() {
		if p.OrganizerEmail != "" {
			t.Fatal("calendar provider also invited the guests")
		}
	}
	m := organizerLine.FindStringSubmatch(icsOf(first))
	if len(m) < 2 {
		t.Fatal("no reply address")
	}
	stubResend(t, sentBy(guestOne, replyMessage(id+"@calnode", guestOne, "DECLINED")))
	if rec := f.postInbound(t, m[1], rsvpSecret); rec.Code != 200 || !strings.Contains(rec.Body.String(), "declined") {
		t.Fatalf("guest reply: %d %s", rec.Code, rec.Body.String())
	}
	if f.rsvpStatus(t, id) != "needs-action" {
		t.Fatal("guest answered for the organizer")
	}
	var count int
	if err := f.h.db.QueryRow("SELECT count(*) FROM booking_attendees WHERE booking_id=? AND rsvp_status='declined' AND email=?", id, guestOne).Scan(&count); err != nil || count != 1 {
		t.Fatal("guest RSVP missing", err)
	}
	// A delayed reminder and a delayed reschedule cannot send an obsolete slot.
	b, err := f.h.bookingSvc.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		start := b.StartAt.Add(time.Duration(i) * time.Hour)
		if _, err = f.h.bookingSvc.Reschedule(ctx, id, start, start.Add(30*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	w.Poll(ctx)
	guestMessage(t, f.waitFor(t, guestOne, 2), id, guestOne, guestTwo, "REQUEST", 3)
	guestMessage(t, f.waitFor(t, guestTwo, 2), id, guestTwo, guestOne, "REQUEST", 3)
	requireGuestStatus := func(want string) {
		t.Helper()
		var got string
		if err := f.h.db.QueryRow("SELECT rsvp_status FROM booking_attendees WHERE booking_id=? AND email=?", id, guestOne).Scan(&got); err != nil || got != want {
			t.Fatalf("guest answer %q, want %q: %v", got, want, err)
		}
	}
	requireGuestStatus("needs-action")
	reply := func(sequence, answer string) {
		t.Helper()
		raw := string(replyMessage(id+"@calnode", guestOne, answer))
		if sequence != "" {
			raw = strings.Replace(raw, "UID:", "SEQUENCE:"+sequence+"\r\nUID:", 1)
		}
		stubResend(t, sentBy(guestOne, []byte(raw)))
		if rec := f.postInbound(t, m[1], rsvpSecret); rec.Code != http.StatusOK {
			t.Fatalf("guest reply: %d %s", rec.Code, rec.Body.String())
		}
	}
	reply("3", "ACCEPTED")
	requireGuestStatus("accepted")
	for _, stale := range []string{"1", "2", "", "4", "-1", "bad", "3\r\nSEQUENCE:3"} {
		reply(stale, "DECLINED")
		requireGuestStatus("accepted")
	}
	reply("3", "DECLINED")
	requireGuestStatus("declined")
	if _, err = f.h.db.Exec(`UPDATE jobs SET run_at='2001-01-01T00:00:00Z' WHERE type='guest.invite' AND status='pending'`); err != nil {
		t.Fatal(err)
	}
	w.Poll(ctx)
	if len(f.waitFor(t, guestTwo, 3).Attachments) != 0 {
		t.Fatal("reminder was a duplicate invitation")
	}
	if err = f.h.bookingSvc.CancelByID(ctx, id, "private reason"); err != nil {
		t.Fatal(err)
	}
	w.Poll(ctx)
	guestMessage(t, f.waitFor(t, guestOne, 3), id, guestOne, guestTwo, "CANCEL", 4)
	guestMessage(t, f.waitFor(t, guestTwo, 4), id, guestTwo, guestOne, "CANCEL", 4)
	if got := strings.Join(f.mail.recipients(), ","); strings.Count(got, guestOne) != 3 || strings.Count(got, guestTwo) != 4 {
		t.Fatalf("unexpected duplicate mail %s", got)
	}
}
func TestAdditionalGuestAuthorizationAndLimits(t *testing.T) {
	f := newInviteFixture(t, true)
	if rec := f.do(t, f.h.CreateEventType, "POST", "/v1/event-types", `{"slug":"bad","name":"No sender","location_type":"phone","duration_minutes":30,"max_guests":2}`); rec.Code != 400 {
		t.Fatalf("guest list without sender accepted: %d", rec.Code)
	}
	f.guestEvent(t)
	for _, list := range [][]string{{""}, {"bad"}, {guestOne, strings.ToUpper(guestOne)}, {strings.ToUpper(inviteBookerEmail)}, {guestOne, "invalid"}, {guestOne, guestTwo, "third@example.invalid"}, {guestOne + "\r\nBcc: extra@example.invalid"}} {
		f.postGuests(t, list, 10, 422, "")
	}
	var count int
	if err := f.h.db.QueryRow(`SELECT count(*) FROM bookings`).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed guest validation reserved capacity", err)
	}
	r := f.do(t, f.h.PatchEventType, "PATCH", "/v1/event-types/guest-list", `{"max_guests":0,"invite_delivery":"calendar"}`)
	if r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	f.postGuests(t, []string{guestOne}, 10, 422, "")
	f.postGuests(t, nil, 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
}
func TestAdditionalGuestCancellationBeforeDelivery(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	id := f.postGuests(t, []string{guestOne}, 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
	if err := f.h.bookingSvc.CancelByID(context.Background(), id, "private reason"); err != nil {
		t.Fatal(err)
	}
	f.guestWorker().Poll(context.Background())
	if f.mail.find(guestOne) != nil {
		t.Fatal("sent mail about a booking cancelled before its first delivery")
	}
}
func TestAdditionalGuestThrottle(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	var event, host string
	if err := f.h.db.QueryRow("SELECT id,user_id FROM event_types WHERE slug='guest-list'").Scan(&event, &host); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		start := time.Now().UTC().Add(time.Duration(40+i) * time.Hour)
		_, err := f.h.bookingSvc.Create(context.Background(), booking.CreateParams{GuestPage: true, EventTypeID: event, HostIDs: []string{host}, StartAt: start, EndAt: start.Add(30 * time.Minute), Organizer: booking.Attendee{Name: "Host", Email: fmt.Sprintf("user%d@example.invalid", i)}, GuestEmails: []string{guestOne}, InviteDelivery: booking.InviteByCalnode, MaxBookingsPerHour: 1})
		if (i == 0 && err != nil) || (i == 1 && err != booking.ErrEmailThrottled) {
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
}

func TestAdditionalGuestMaximum(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	for _, n := range []int{11, -1, 10} {
		r := f.do(t, f.h.PatchEventType, "PATCH", "/v1/event-types/guest-list", fmt.Sprintf(`{"max_guests":%d}`, n))
		if (n == 10 && r.Code != 200) || (n != 10 && r.Code != 400) {
			t.Fatalf("guest limit %d: %d", n, r.Code)
		}
	}
	list := make([]string, 11)
	for i := range list {
		list[i] = fmt.Sprintf("plus-%d@guests.invalid", i)
	}
	f.postGuests(t, list, 10, 422, "")
	f.postGuests(t, list[:10], 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
	var count int
	if err := f.h.db.QueryRow("SELECT count(*) FROM guest_invites").Scan(&count); err != nil || count != 10 {
		t.Fatal("missing invitation", err)
	}
}

func TestAdditionalGuestLateConference(t *testing.T) {
	for kind, link := range map[string]string{
		"google_meet": "https://meet.google.com/abc-defg-hij",
		"teams":       "https://teams.microsoft.com/l/meetup-join/test",
		"zoom":        "https://zoom.us/j/9876543210",
	} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			f := newInviteFixture(t, true)
			f.guestEvent(t)
			id := f.postGuests(t, []string{guestOne}, 10, 201, "")
			f.waitFor(t, inviteBookerEmail, 1)
			w := f.guestWorker()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := f.h.db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("UPDATE bookings SET location_type=?,location_value='' WHERE id=?", kind, id)
			// Exceed the ordinary retry budget without moving the real reminder forward.
			for i := 0; i < 5; i++ {
				exec(`UPDATE jobs SET run_at='2001-01-01T00:00:00Z' WHERE type='guest.invite' AND json_extract(payload,'$.hours_before') IS NULL`)
				w.Poll(ctx)
			}
			var waiting int
			if err := f.h.db.QueryRow(`SELECT count(*) FROM jobs WHERE type='guest.invite' AND status='pending' AND attempts=0 AND last_error=?`, worker.ErrGuestLinkPending.Error()).Scan(&waiting); err != nil || waiting != 1 || f.mail.find(guestOne) != nil {
				t.Fatal("missing link exhausted retries or sent a premature invite", waiting, err)
			}
			if kind == "teams" {
				// A reschedule supersedes the deferred job even if both become due.
				b, err := f.h.bookingSvc.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.h.bookingSvc.Reschedule(ctx, id, b.StartAt.Add(time.Hour), b.EndAt.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				w.Poll(ctx)
			}
			if kind == "zoom" {
				exec("UPDATE bookings SET location_value=? WHERE id=?", link+"?zak=private", id)
				w.Poll(ctx)
				if f.mail.find(guestOne) != nil {
					t.Fatal("unsafe Zoom link released the invitation")
				}
			}
			exec("UPDATE bookings SET location_value=? WHERE id=?", link, id)
			w.Poll(ctx)
			seq := 1
			if kind == "teams" {
				seq = 2
			}
			msg := f.waitFor(t, guestOne, 1)
			guestMessage(t, msg, id, guestOne, guestTwo, "REQUEST", seq)
			if !strings.Contains(icsOf(msg), link) {
				t.Fatalf("missing recovered link: %s", icsOf(msg))
			}
			exec("UPDATE bookings SET location_value=? WHERE id=?", link+"?retry=1", id)
			w.Poll(ctx)
			if strings.Count(strings.Join(f.mail.recipients(), ","), guestOne) != 1 {
				t.Fatal("extra invite or premature reminder")
			}
			exec(`UPDATE jobs SET run_at='2001-01-01T00:00:00Z' WHERE status='pending' AND type='guest.invite'`)
			w.Poll(ctx)
			w.Poll(ctx)
			if len(f.waitFor(t, guestOne, 2).Attachments) != 0 || strings.Count(strings.Join(f.mail.recipients(), ","), guestOne) != 2 {
				t.Fatal("expected only the current reminder after recovery")
			}
		})
	}
}

func TestAdditionalGuestDeferredReminder(t *testing.T) {
	for _, outcome := range []string{"recovered", "cancelled", "expired"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			f := newInviteFixture(t, true)
			f.guestEvent(t)
			id := f.postGuests(t, []string{guestOne}, 10, 201, "")
			f.waitFor(t, inviteBookerEmail, 1)
			w := f.guestWorker()
			w.Poll(ctx)
			f.waitFor(t, guestOne, 1)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := f.h.db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("UPDATE bookings SET location_type='zoom',location_value='' WHERE id=?", id)
			const due = `UPDATE jobs SET run_at='2001-01-01T00:00:00Z' WHERE type='guest.invite' AND status='pending'`
			for i := 0; i < 4; i++ {
				exec(due)
				w.Poll(ctx)
			}
			if strings.Count(strings.Join(f.mail.recipients(), ","), guestOne) != 1 {
				t.Fatal("reminder sent with no join link")
			}
			switch outcome {
			case "cancelled":
				if err := f.h.bookingSvc.CancelByID(ctx, id, "private reason"); err != nil {
					t.Fatal(err)
				}
			case "expired":
				exec("UPDATE bookings SET start_at='2001-02-01T01:00:00Z',end_at='2001-02-01T01:30:00Z' WHERE id=?", id)
			}
			const link = "https://zoom.us/j/55555555"
			exec("UPDATE bookings SET location_value=? WHERE id=?", link, id)
			w.Poll(ctx)
			switch outcome {
			case "recovered":
				m := f.waitFor(t, guestOne, 2)
				if len(m.Attachments) != 0 || !strings.Contains(m.Text+m.HTML, link) {
					t.Fatal("missing reminder with recovered conference")
				}
			case "cancelled":
				guestMessage(t, f.waitFor(t, guestOne, 2), id, guestOne, guestTwo, "CANCEL", 2)
			}
			exec(due)
			w.Poll(ctx)
			want := 2
			if outcome == "expired" {
				want = 1
			}
			if n := strings.Count(strings.Join(f.mail.recipients(), ","), guestOne); n != want {
				t.Fatalf("guest got %d messages, want %d", n, want)
			}
		})
	}
}

// The limit belongs inside the phrase, in whichever language the guest reads.
func TestGuestLimitReadsNaturallyInEveryLanguage(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	for _, lang := range i18n.SupportedLocales() {
		req := httptest.NewRequest(http.MethodGet, "/book/guest-list", nil)
		req.SetPathValue("slug", "guest-list")
		req.Header.Set("Accept-Language", lang.Code)
		rec := httptest.NewRecorder()
		f.h.BookPage(rec, req)
		_, rest, ok := strings.Cut(rec.Body.String(), `<label for="f-guests">`)
		label, _, closed := strings.Cut(rest, "</label>")
		if rec.Code != 200 || !ok || !closed || !strings.HasSuffix(label, " 2)") || strings.Contains(label, "%") {
			t.Errorf("%s: %d label %q", lang.Code, rec.Code, label)
		}
	}
}

// Refusing the host's address would reveal to a visitor that it is one.
func TestAdditionalGuestHostAddressIsNotRevealed(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	f.postGuests(t, []string{strings.ToUpper(inviteHostEmail), guestOne}, 10, 201, "")
	var emails string
	if err := f.h.db.QueryRow(`SELECT group_concat(email) FROM booking_attendees WHERE is_organizer=0`).Scan(&emails); err != nil || emails != guestOne {
		t.Fatalf("guests %q %v", emails, err)
	}
	f.waitFor(t, inviteBookerEmail, 1)
}

func TestAdditionalGuestToldWhenLinkNeverArrives(t *testing.T) {
	ctx := context.Background()
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	id := f.postGuests(t, []string{guestOne}, 10, 201, "")
	f.waitFor(t, inviteBookerEmail, 1)
	w := f.guestWorker()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.h.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	due := func(want int, why string) {
		t.Helper()
		for range 3 {
			exec(`UPDATE jobs SET run_at='2001-01-01T00:00:00Z' WHERE type='guest.invite' AND status='pending' AND json_extract(payload,'$.hours_before') IS NULL`)
			w.Poll(ctx)
		}
		if n := strings.Count(strings.Join(f.mail.recipients(), ","), guestOne); n != want {
			t.Fatalf("%s: guest got %d messages, want %d", why, n, want)
		}
	}
	exec("UPDATE bookings SET location_type='zoom',location_value='' WHERE id=?", id)
	due(0, "link may still arrive")
	exec("UPDATE bookings SET updated_at=? WHERE id=?", time.Now().UTC().Add(-guestLinkWait).Format(time.RFC3339Nano), id)
	due(1, "link overdue")
	first := f.waitFor(t, guestOne, 1)
	guestMessage(t, first, id, guestOne, guestTwo, "REQUEST", 1)
	if strings.Contains(icsOf(first), "zoom.us") {
		t.Fatal("unexpected link")
	}
	exec("UPDATE bookings SET location_value='https://zoom.us/s/123?zak=private' WHERE id=?", id)
	due(1, "host link is never sent")
	const link = "https://zoom.us/j/9876543210"
	exec("UPDATE bookings SET location_value=? WHERE id=?", link, id)
	due(2, "one follow-up")
	second := f.waitFor(t, guestOne, 2)
	guestMessage(t, second, id, guestOne, guestTwo, "REQUEST", 2)
	if !strings.Contains(icsOf(second), link) {
		t.Fatal("follow-up has no link")
	}
	exec("UPDATE bookings SET location_value=? WHERE id=?", link+"1", id)
	due(2, "a replaced link is not forwarded")
}
