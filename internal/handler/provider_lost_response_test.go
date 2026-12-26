package handler

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

type lostCreateCalendar struct {
	conferenceCalendar
	reads    int
	original calendar.CreateEventParams
	moved    []time.Time
	absent   bool
	readHook func()
	t        *testing.T
}

func (p *lostCreateCalendar) checkTarget(ctx context.Context, user string) {
	p.t.Helper()
	account, cal, ok := calendar.EventDestination(ctx)
	if !ok || user != "host-1" || account != "original" || cal != "work" {
		p.t.Error("provider operation not bound to original host, account and calendar")
	}
}

func (p *lostCreateCalendar) CreateEvent(ctx context.Context, user string, in calendar.CreateEventParams) (string, string, string, error) {
	p.checkTarget(ctx, user)
	p.events = append(p.events, in)
	p.original = in
	return "", "", "", errors.New("response lost after acceptance")
}

func (p *lostCreateCalendar) ReadBookingEvent(ctx context.Context, user string, in calendar.CreateEventParams) (string, string, error) {
	p.checkTarget(ctx, user)
	p.reads++
	if in.BookingID != p.original.BookingID || !in.Start.Equal(p.original.Start) || !in.End.Equal(p.original.End) {
		p.t.Error("lookup did not use original attempt")
	}
	if p.readHook != nil {
		p.readHook()
	}
	if p.absent {
		return "", "", nil
	}
	return in.EventKey(user), "https://meet.google.com/recovered", nil
}

func (p *lostCreateCalendar) UpdateEvent(ctx context.Context, user, cal, id string, start, end time.Time) error {
	p.checkTarget(ctx, user)
	if cal != "work" || id != p.original.EventKey(user) || end.Sub(start) != 30*time.Minute {
		p.t.Error("moved wrong event")
	}
	p.moved = append(p.moved, start)
	return nil
}

func (p *lostCreateCalendar) CancelEvent(ctx context.Context, user, cal, id string) error {
	p.checkTarget(ctx, user)
	if cal != "work" || id != p.original.EventKey(user) {
		p.t.Error("cancelled wrong event")
	}
	return p.stuckProvider.CancelEvent(ctx, user, cal, id)
}

func TestProviderLostResponseRecovery(t *testing.T) {
	for _, scenario := range []string{"move", "cancel", "retired", "retry delete", "cancel during miss", "already absent", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			var logs bytes.Buffer
			h, db, _ := newReconcileFixture(t, "confirmed", &logs)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE bookings SET created_at='2024-01-01T00:00:00Z',location_type='google_meet',location_value=''`)
			exec(`UPDATE booking_hosts SET external_event_id=NULL,external_calendar_id=NULL,needs_sync=0`)
			exec(`INSERT INTO calendar_connections (id,user_id,provider,account_email,access_token_enc,calendar_id,is_destination)
                    VALUES('c','host-1','google','original','e','work',1)`)
			pr := &lostCreateCalendar{conferenceCalendar: conferenceCalendar{name: "google"}, t: t}
			svc := calendar.NewService(db)
			svc.Register(pr)
			h.SetCalendar(svc)
			h.reconcileCalendar()
			if len(pr.events) != 1 || pr.reads != 0 {
				t.Fatal("did not attempt initial create", logs.String())
			}
			exec(`UPDATE calendar_connections SET is_destination=0`)
			exec(`INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id,is_destination)
                    VALUES('other','host-1','google','next','e','home',1)`)
			latest := pr.original.Start.Add(2 * time.Hour)
			exec(`UPDATE bookings SET start_at=?,end_at=?`, latest.Format(time.RFC3339), latest.Add(30*time.Minute).Format(time.RFC3339))
			cancel := func() { exec(`UPDATE bookings SET status='cancelled'`) }
			wantReads, wantDeletes := 1, 1
			switch scenario {
			case "move":
				wantDeletes = 0
				h.reconcileCreations(t.Context(), svc)
				// A stale sweep can finish reading the old provider response
				// after another worker has attached it. Preserve pending drift.
				if err := h.saveHostEvent(t.Context(), "bk-1", "host-1", pr.original.EventKey("host-1"), "work", "google", latest, latest.Add(30*time.Minute)); err != nil {
					t.Fatal(err)
				}
				if _, sync := hostRow(t, db); sync != 1 {
					t.Fatal("late attach cleared an unacknowledged move")
				}
				if _, _, _, _, err := svc.CreateEvent(t.Context(), "host-1", pr.original); err == nil {
					t.Fatal("stale worker replayed a completed create")
				}
			case "cancel":
				cancel()
			case "retired":
				exec("DELETE FROM booking_hosts")
			case "retry delete":
				cancel()
				pr.err = errors.New("transient delete failure")
				wantDeletes = 2
			case "cancel during miss":
				pr.absent = true
				pr.readHook = cancel
				wantDeletes = 0
				wantReads = 2
			case "already absent":
				cancel()
				exec("UPDATE booking_calendar_targets SET attempted_at='2024-01-01T00:00:00Z'")
				pr.absent = true
				wantDeletes = 0
			case "legacy":
				cancel()
				exec("UPDATE booking_calendar_targets SET attempted_at=NULL,attempted_start=NULL,attempted_end=NULL")
				wantReads, wantDeletes = 0, 0
			}
			h.reconcileCalendar()
			pr.err = nil
			h.reconcileCalendar()
			_, deletes := pr.calls()
			if len(pr.events) != 1 || pr.reads != wantReads || deletes != wantDeletes {
				t.Fatalf("creates=%d reads=%d deletes=%d logs=%s", len(pr.events), pr.reads, deletes, logs.String())
			}
			if scenario == "move" {
				id, sync := hostRow(t, db)
				if id.String != pr.original.EventKey("host-1") || sync != 0 || len(pr.moved) != 1 || !pr.moved[0].Equal(latest) {
					t.Fatalf("wrong recovered event %s sync=%d moves=%v logs=%s", id.String, sync, pr.moved, logs.String())
				}
				var link string
				if err := db.QueryRow("SELECT location_value FROM bookings").Scan(&link); err != nil || link != "https://meet.google.com/recovered" {
					t.Fatal("conference lost", link, err)
				}
			} else if len(pr.moved) > 0 {
				t.Fatal("moved a cancelled or retired event")
			}
			if scenario != "cancel during miss" {
				var count int
				if err := db.QueryRow(`SELECT count(*) FROM booking_calendar_targets WHERE attempted_at IS NOT NULL`).Scan(&count); err != nil || count != 0 {
					t.Fatal("resolved attempt still pending", count, err)
				}
			}
		})
	}
}
