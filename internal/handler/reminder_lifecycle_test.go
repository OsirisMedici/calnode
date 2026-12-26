package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/mailer"
)

// A slow confirmation or move must never replace a newer move's reminders.
func TestReminderFollowsLatestSlot(t *testing.T) {
	f := newInviteFixture(t, true)
	b, et := f.calnodeBooking(t)
	ctx := context.Background()
	start := b.StartAt.Add(48 * time.Hour)
	if _, err := f.h.bookingSvc.Reschedule(ctx, b.ID, start, start.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := f.h.bookingSvc.ScheduleReminders(ctx, et, b.ID, b.StartAt); err != nil {
		t.Fatal(err)
	}
	if err := f.h.sendWithRetry(ctx, b, "attendee", func() error { t.Fatal("obsolete confirmation sent"); return nil }); err != nil {
		t.Fatal(err)
	}
	assertPending := func(want int) {
		t.Helper()
		var count int
		var runAt string
		err := f.h.db.QueryRow("SELECT count(*),coalesce(max(run_at),'') FROM jobs WHERE type='reminder.send' AND status='pending' AND json_extract(payload,'$.booking_id')=?", b.ID).Scan(&count, &runAt)
		if err != nil || count != want || want == 1 && runAt != start.Add(-24*time.Hour).Format(time.RFC3339) {
			t.Fatalf("pending=%d time=%s err=%v, want %d at latest slot", count, runAt, err, want)
		}
	}
	assertPending(1)
	if err := f.h.bookingSvc.CancelByID(ctx, b.ID, "cancel"); err != nil {
		t.Fatal(err)
	}
	if err := f.h.bookingSvc.ScheduleReminders(ctx, et, b.ID, start); err != nil {
		t.Fatal(err)
	}
	assertPending(0)
}

// A rejected first send should leave one accepted message in the sink.
func TestConfirmationRetryToSink(t *testing.T) {
	f := newInviteFixture(t, true)
	b, _ := f.calnodeBooking(t)
	sink := &captureMailer{}
	attempts := 0
	ctx := context.Background()
	err := f.h.sendWithRetry(ctx, b, "attendee", func() error {
		attempts++
		if attempts == 1 {
			return errors.New("synthetic transport unavailable")
		}
		return sink.Send(ctx, mailer.Message{To: []string{inviteBookerEmail}})
	})
	if err != nil || attempts != 2 || len(sink.recipients()) != 1 {
		t.Fatalf("attempts=%d accepted=%d err=%v", attempts, len(sink.recipients()), err)
	}
}
