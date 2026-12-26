package calendar

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// LocationUpdate can fill an empty location on this exact provider event.
// Adapters must read first and condition the write on both the remote version
// and a fresh local check. A lost PATCH response then needs only another read.
type LocationUpdate struct {
	CreateEventParams
	EventID string
	Current func(context.Context) error
}

var ErrLocationConflict = errors.New("calendar: existing event cannot safely accept a conference")

func (p LocationUpdate) Matches(start, end time.Time, attendees []string) bool {
	if !p.Start.Equal(start) || !p.End.Equal(end) {
		return false
	}
	if p.OrganizerEmail == "" {
		return len(attendees) == 0
	}
	return len(attendees) == 1 && strings.EqualFold(p.OrganizerEmail, attendees[0])
}

// FillBookingLocation never selects a new destination or creates an event.
// Re-read both the booking and the pinned target after the provider request.
func (s *Service) FillBookingLocation(ctx context.Context, user, owner, revision string, p CreateEventParams) error {
	type destination struct {
		provider, account, cal, event string
		primary                       bool
		generation                    int
	}
	lookup := func(ctx context.Context) (destination, error) {
		var d destination
		err := s.db.QueryRowContext(ctx, `
   SELECT t.provider,t.account_email,t.calendar_id,t.event_id,bh.is_primary,t.generation
   FROM booking_calendar_targets t JOIN booking_hosts bh ON bh.booking_id=t.booking_id AND bh.user_id=t.user_id
   JOIN bookings b ON b.id=t.booking_id
   JOIN booking_attendees a ON a.booking_id=b.id AND a.is_organizer=1
   WHERE t.booking_id=? AND t.user_id=? AND b.host_id=? AND b.updated_at=?
     AND b.status='confirmed' AND b.payment_status IN ('none','paid') AND b.link_revision=1 AND b.location_value=?
     AND b.start_at>? AND julianday(b.start_at)=julianday(?) AND julianday(b.end_at)=julianday(?)
     AND bh.link_pending=1 AND bh.needs_sync=0 AND t.add_meet=0 AND bh.is_primary=(b.host_id=bh.user_id)
     AND t.event_id=bh.external_event_id AND t.provider=bh.external_provider
     AND t.calendar_id=COALESCE(bh.external_calendar_id,'')
     AND CASE WHEN b.invite_delivery='calendar' AND bh.is_primary=1 THEN a.email ELSE '' END=?
     AND EXISTS (SELECT 1 FROM calendar_connections c WHERE c.user_id=t.user_id
       AND c.provider=t.provider AND c.account_email=t.account_email)`,
			p.BookingID, user, owner, revision, p.Location, time.Now().UTC().Format(time.RFC3339),
			p.Start.UTC().Format(time.RFC3339Nano), p.End.UTC().Format(time.RFC3339Nano), p.OrganizerEmail).
			Scan(&d.provider, &d.account, &d.cal, &d.event, &d.primary, &d.generation)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (d.event == "" || d.account == "")) {
			return d, ErrLocationConflict
		}
		return d, err
	}
	d, err := lookup(ctx)
	if err != nil {
		return err
	}
	adapter, ok := s.providers[d.provider].(interface {
		FillLocation(context.Context, string, LocationUpdate) error
	})
	if !ok {
		return ErrLocationConflict
	}
	ctx = context.WithValue(ctx, targetKey{}, eventTarget{provider: d.provider, account: d.account, calendar: d.cal})
	p.Generation = d.generation
	update := LocationUpdate{CreateEventParams: p, EventID: d.event, Current: func(ctx context.Context) error {
		now, err := lookup(ctx)
		if err != nil || now != d {
			return ErrLocationConflict
		}
		return nil
	}}
	if err := adapter.FillLocation(ctx, user, update); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE booking_hosts SET link_pending=0 WHERE booking_id=? AND user_id=? AND external_event_id=?
   AND external_provider=? AND COALESCE(external_calendar_id,'')=? AND EXISTS(
     SELECT 1 FROM bookings WHERE id=? AND status='confirmed' AND updated_at=? AND location_value=? AND link_revision=1)`,
		p.BookingID, user, d.event, d.provider, d.cal, p.BookingID, revision, p.Location)
	return err
}
