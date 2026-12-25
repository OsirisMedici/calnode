package handler

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/zoom"
)

func zoomExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestZoomReconcileRescheduleThenCancel(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	z := &fakeZoomWriter{}
	ctx := t.Context()
	link := h.bookingZoomLink(ctx, z, bid, "host-1", zoom.MeetingParams{})
	if link == "" {
		t.Fatal(logs.String())
	}
	zoomExec(t, db, `INSERT INTO users (id,email,name,iana_timezone) VALUES ('other','other@example.com','Other','UTC')`)
	zoomExec(t, db, `UPDATE bookings SET host_id='other'`)
	start := time.Now().UTC().Truncate(time.Second).Add(36 * time.Hour)
	move := func(at time.Time) {
		zoomExec(t, db, `UPDATE bookings SET start_at=?,end_at=?`, at.Format(time.RFC3339), at.Add(45*time.Minute).Format(time.RFC3339))
	}
	move(start)
	z.moveErr = errors.New("disconnected")
	h.syncZoomMeeting(ctx, z, bid)
	if len(z.moves) != 1 {
		t.Fatal("inline move was not attempted")
	}
	// Another booking change supersedes the failed time before recovery.
	move(start.Add(time.Hour))
	z.moveErr = nil
	h.reconcileZoom(ctx, z)
	h.reconcileZoom(ctx, z)
	if len(z.moves) != 2 || z.moves[1].owner != "host-1/123" || !z.moves[1].start.Equal(start.Add(time.Hour)) || z.moves[1].duration != 45 {
		t.Fatalf("bad replay %+v logs=%s", z.moves, logs.String())
	}
	var stored string
	if err := db.QueryRow(`SELECT location_value FROM bookings`).Scan(&stored); err != nil || stored != link {
		t.Fatalf("join link changed: %q, err=%v", stored, err)
	}
	move(start.Add(2 * time.Hour))
	// Cancellation wins over an older pending move even without inline dispatch.
	zoomExec(t, db, `UPDATE bookings SET status='cancelled'`)
	z.deleteErr = errors.New("lost delete response")
	h.reconcileZoom(ctx, z)
	h.reconcileZoom(ctx, z)
	if len(z.deleted) != 1 {
		t.Fatalf("failed deletes ignored retry delay %v", z.deleted)
	}
	zoomExec(t, db, `UPDATE zoom_booking_sync SET last_attempt=0`)
	z.deleteErr = nil
	h.reconcileZoom(ctx, z)
	h.reconcileZoom(ctx, z)
	if len(z.moves) != 2 || len(z.deleted) != 2 || z.deleted[1] != "host-1/123" || z.creates != 1 {
		t.Fatalf("moves=%v deletes=%v creates=%d", z.moves, z.deleted, z.creates)
	}
}

func TestZoomReconcileMoveSurvivesCrashAndNewerChange(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	z := &fakeZoomWriter{}
	h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{})
	zoomExec(t, db, `UPDATE bookings SET end_at=?`, time.Now().UTC().Add(25*time.Hour).Format(time.RFC3339))
	zoomExec(t, db, `UPDATE zoom_booking_sync SET lease_until=?,last_attempt=?`, time.Now().Unix()+60, time.Now().Unix())
	h.reconcileZoom(t.Context(), z)
	if len(z.moves) != 0 {
		t.Fatal("stole unexpired lease")
	}
	zoomExec(t, db, `UPDATE zoom_booking_sync SET lease_until=1,last_attempt=1`)
	z.duringMove = func() {
		zoomExec(t, db, `UPDATE bookings SET status='cancelled'`)
		h.syncZoomMeeting(t.Context(), z, bid)
	}
	h.reconcileZoom(t.Context(), z)
	if len(z.moves) != 1 || len(z.deleted) != 0 {
		t.Fatal("concurrent update bypassed lease")
	}
	h.reconcileZoom(t.Context(), z)
	if len(z.deleted) != 1 {
		t.Fatal("older move acknowledgement cleared newer cancellation")
	}
}

func TestZoomReconcileUnknownCreateNeverReposts(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	z := &fakeZoomWriter{createErr: errors.New("response lost")}
	for range 2 {
		if h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{}) != "" {
			t.Fatal("gave out unconfirmed meeting link")
		}
	}
	zoomExec(t, db, `UPDATE bookings SET status='cancelled'`)
	h.reconcileZoom(t.Context(), z)
	if z.creates != 1 || len(z.deleted) != 0 || len(z.moves) != 0 {
		t.Fatal("replayed an unidentified meeting")
	}
}

func TestZoomReconcileCancelDuringCreate(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	z := &fakeZoomWriter{deleteErr: errors.New("timed out")}
	z.create = func() { zoomExec(t, db, `UPDATE bookings SET status='cancelled'`) }
	if h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{}) != "" {
		t.Fatal("returned cancelled link")
	}
	zoomExec(t, db, `UPDATE zoom_booking_sync SET last_attempt=0`)
	z.deleteErr = nil
	h.reconcileZoom(t.Context(), z)
	if len(z.deleted) != 2 || z.deleted[1] != "host-1/123" {
		t.Fatalf("lost cleanup on creation race %v", z.deleted)
	}
}

type zoomMove struct {
	owner    string
	start    time.Time
	duration int
}

func (z *fakeZoomWriter) UpdateMeeting(_ context.Context, host, id string, start time.Time, duration int, _ string) error {
	z.moves = append(z.moves, zoomMove{host + "/" + id, start, duration})
	if z.duringMove != nil {
		z.duringMove()
	}
	return z.moveErr
}

func TestZoomRetryAfterPreflightFailure(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	z := &fakeZoomWriter{}
	zoomExec(t, db, `UPDATE bookings SET start_at='unreadable'`)
	if h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{}) != "" || z.creates != 0 {
		t.Fatal("sent invalid slot to Zoom")
	}
	at := time.Now().UTC().Truncate(time.Second).Add(36 * time.Hour)
	zoomExec(t, db, `UPDATE bookings SET start_at=?,end_at=?`, at.Format(time.RFC3339), at.Add(30*time.Minute).Format(time.RFC3339))
	if h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{}) == "" || z.creates != 1 {
		t.Fatalf("local failure permanently blocked creation: %s", logs.String())
	}
}

func TestZoomReconcileMoveDuringCreate(t *testing.T) {
	var logs bytes.Buffer
	h, db, bid := newReconcileFixture(t, "confirmed", &logs)
	next := time.Now().UTC().Truncate(time.Second).Add(36 * time.Hour)
	z := &fakeZoomWriter{create: func() {
		zoomExec(t, db, `UPDATE bookings SET start_at=?,end_at=?`, next.Format(time.RFC3339), next.Add(45*time.Minute).Format(time.RFC3339))
	}}
	h.bookingZoomLink(t.Context(), z, bid, "host-1", zoom.MeetingParams{})
	h.reconcileZoom(t.Context(), z)
	h.reconcileZoom(t.Context(), z)
	if z.creates != 1 || len(z.moves) != 1 || !z.moves[0].start.Equal(next) || z.moves[0].duration != 45 {
		t.Fatalf("lost concurrent move: creates=%d moves=%v logs=%s", z.creates, z.moves, logs.String())
	}
}
