package calendar

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type eventTarget struct {
	provider, account, calendar                        string
	addMeet                                            bool
	generation                                         int
	attemptedStart, attemptedEnd, attemptedAt, eventID string
}
type targetKey struct{}

// EventDestination allows adapters to resolve the original account for a
// booking operation without changing the provider interface for legacy events.
func EventDestination(ctx context.Context) (account, calendarID string, ok bool) {
	t, ok := ctx.Value(targetKey{}).(eventTarget)
	return t.account, t.calendar, ok
}

// Pick the destination before sending anything. A timeout may leave a real
// event at the provider, so retries must reuse both its key and its account.
func (s *Service) pinTarget(ctx context.Context, user string, p CreateEventParams) (eventTarget, error) {
	var t eventTarget
	_, err := s.db.ExecContext(ctx, `
  INSERT INTO booking_calendar_targets(booking_id,user_id,provider,account_email,calendar_id,add_meet,generation)
  SELECT ?,c.user_id,c.provider,COALESCE(c.account_email,''),COALESCE(
   (SELECT cc.calendar_id FROM connection_calendars cc WHERE cc.user_id=c.user_id
    AND cc.provider=c.provider AND cc.account_email=COALESCE(c.account_email,'') AND cc.is_destination=1 LIMIT 1),
   CASE WHEN c.provider='microsoft' THEN '' ELSE c.calendar_id END),?,
   (SELECT b.host_generation FROM bookings b WHERE b.id=?)
  FROM calendar_connections c WHERE c.user_id=? AND c.is_destination=1
   AND EXISTS(SELECT 1 FROM booking_hosts bh WHERE bh.booking_id=? AND bh.user_id=c.user_id)
  ON CONFLICT(booking_id,user_id) DO NOTHING`, p.BookingID, p.AddMeet, p.BookingID, user, p.BookingID)
	if err != nil {
		return t, err
	}
	return s.bookingTarget(ctx, user, p.BookingID)
}

func (s *Service) bookingTarget(ctx context.Context, user, booking string) (eventTarget, error) {
	var t eventTarget
	err := s.db.QueryRowContext(ctx, `SELECT provider,account_email,calendar_id,add_meet,generation,
        COALESCE(attempted_start,''),COALESCE(attempted_end,''),COALESCE(attempted_at,''),COALESCE(event_id,'')
        FROM booking_calendar_targets WHERE booking_id=? AND user_id=?`, booking, user).Scan(
		&t.provider, &t.account, &t.calendar, &t.addMeet, &t.generation, &t.attemptedStart, &t.attemptedEnd, &t.attemptedAt, &t.eventID)
	return t, err
}

func (s *Service) eventContext(ctx context.Context, user, provider, event string) (context.Context, error) {
	if s.db == nil || event == "" || provider == "" {
		return ctx, nil
	}
	var t eventTarget
	err := s.db.QueryRowContext(ctx, `SELECT provider,account_email,calendar_id FROM booking_calendar_targets
  WHERE user_id=? AND provider=? AND event_id=?`, user, provider, event).Scan(&t.provider, &t.account, &t.calendar)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil
	}
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, targetKey{}, t), nil
}

// MeetingLink reads the conference on an already-created event. No provider
// call that can create another event or send another invitation is needed.
func (s *Service) MeetingLink(ctx context.Context, user, provider, event string) (string, error) {
	ctx, err := s.eventContext(ctx, user, provider, event)
	if err != nil {
		return "", err
	}
	if _, _, ok := EventDestination(ctx); !ok {
		return "", nil
	}
	reader, ok := s.providers[provider].(interface {
		MeetingLink(context.Context, string, string) (string, error)
	})
	if !ok {
		return "", nil
	}
	return reader.MeetingLink(ctx, user, event)
}

// BookingEventReader reads a booking's stable provider key on the pinned
// destination and verifies the exact slot sent. Only a definitive absence can
// return an empty ID without an error. It must never create or change an event.
type BookingEventReader interface {
	ReadBookingEvent(ctx context.Context, user string, attempt CreateEventParams) (id, link string, err error)
}

var errTargetChanged = errors.New("calendar: booking target changed")

// Remember the attempted time before the network call. The same guard prevents
// a missing-event read racing a move, cancellation, or host change from writing
// a stale invitation. Times sent by all three adapters have second precision.
func (s *Service) beginAttempt(ctx context.Context, user string, p CreateEventParams, t *eventTarget) error {
	sent := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
        UPDATE booking_calendar_targets SET attempted_at=?,attempted_start=?,attempted_end=?,missing_location=?
        WHERE booking_id=? AND user_id=? AND provider=? AND account_email=? AND calendar_id=?
          AND COALESCE(attempted_at,'')=? AND event_id IS NULL
          AND EXISTS (SELECT 1 FROM booking_hosts bh JOIN bookings b ON b.id=bh.booking_id
            WHERE bh.booking_id=? AND bh.user_id=? AND b.status='confirmed'
              AND COALESCE(bh.external_event_id,'')=''
              AND julianday(b.start_at)=julianday(?) AND julianday(b.end_at)=julianday(?))`,
		sent, p.Start.UTC().Format(time.RFC3339), p.End.UTC().Format(time.RFC3339), p.Location == "",
		p.BookingID, user, t.provider, t.account, t.calendar, t.attemptedAt,
		p.BookingID, user, p.Start.UTC().Format(time.RFC3339Nano), p.End.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errTargetChanged
	}
	t.attemptedAt = sent
	return nil
}

func (s *Service) bindEvent(ctx context.Context, user, booking, id string, t eventTarget) error {
	res, err := s.db.ExecContext(ctx, `UPDATE booking_calendar_targets SET event_id=?
        WHERE booking_id=? AND user_id=? AND provider=? AND account_email=? AND calendar_id=?
          AND COALESCE(attempted_at,'')=? AND (event_id IS NULL OR event_id=?)`,
		id, booking, user, t.provider, t.account, t.calendar, t.attemptedAt, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errTargetChanged
	}
	return nil
}

func (s *Service) readAttempt(ctx context.Context, user, booking string, t eventTarget) (string, string, error) {
	reader, ok := s.providers[t.provider].(BookingEventReader)
	if !ok || t.attemptedAt == "" {
		return "", "", errors.New("calendar: original event lookup unavailable")
	}
	start, e1 := time.Parse(time.RFC3339, t.attemptedStart)
	end, e2 := time.Parse(time.RFC3339, t.attemptedEnd)
	if e1 != nil || e2 != nil || !start.Before(end) {
		return "", "", errors.New("calendar: invalid original event time")
	}
	ctx = context.WithValue(ctx, targetKey{}, t)
	id, link, err := reader.ReadBookingEvent(ctx, user, CreateEventParams{BookingID: booking, Start: start, End: end, AddMeet: t.addMeet, Generation: t.generation})
	if err != nil {
		return "", "", err
	}
	if t.eventID != "" && t.eventID != id {
		return "", "", errTargetChanged
	}
	if id != "" {
		if err := s.bindEvent(ctx, user, booking, id, t); err != nil {
			return "", "", err
		}
	}
	return id, link, nil
}

// RecoverPendingEvent only reads an outstanding attempt. A cancelled booking
// or retired seat must never use the creation path, even on a provider 404.
func (s *Service) RecoverPendingEvent(ctx context.Context, user, booking string) (id, calID, provider string, err error) {
	t, err := s.bookingTarget(ctx, user, booking)
	if err != nil {
		return "", "", "", err
	}
	id, _, err = s.readAttempt(ctx, user, booking, t)
	return id, t.calendar, t.provider, err
}
