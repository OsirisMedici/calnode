package handler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
)

var errCalendarUnavailable = errors.New("calendar availability could not be checked; please try again shortly")

// calendarCheckTimeout bounds the whole booking-time free/busy check. Each host is
// checked concurrently, so this is roughly one provider round-trip (plus a token
// refresh), not one per host — the check used to run host by host under this same
// budget, which a collective with a few slow (often Microsoft Graph) calendars could
// exhaust, failing the booking with errCalendarUnavailable for no fault of any host.
var calendarCheckTimeout = 15 * time.Second

// calendarFreeHosts re-checks external calendar busy at booking time and returns the
// candidates and optional hosts who are actually free.
//
// Fail-closed only where a host's attendance is mandatory: an error on a required host,
// or on any fixed/collective candidate, is errCalendarUnavailable — booking a seat whose
// calendar could not be read risks a double-booking. Elsewhere an unreadable calendar
// just removes that host from consideration: a round-robin candidate is skipped (the
// rotation picks among the hosts verified free), and an optional host is left off the
// booking. One host's revoked token therefore no longer blocks every booking on a team.
func (h *Handler) calendarFreeHosts(ctx context.Context, et *bookableEventType, candidates, required, optional []string, start, end time.Time) ([]string, []string, error) {
	return h.calendarFreeHostsExcept(ctx, et, candidates, required, optional, start, end, "")
}

func (h *Handler) calendarFreeHostsExcept(ctx context.Context, et *bookableEventType, candidates, required, optional []string, start, end time.Time, moveID string) ([]string, []string, error) {
	gc := h.getCal()
	if gc == nil {
		return candidates, optional, nil
	}
	ctx, cancel := context.WithTimeout(ctx, calendarCheckTimeout)
	defer cancel()
	window := slots.Interval{
		Start: start.Add(-time.Duration(et.BufferBeforeMinutes) * time.Minute),
		End:   end.Add(time.Duration(et.BufferAfterMinutes) * time.Minute),
	}

	type verdict struct {
		free bool
		err  error
	}
	var ids []string
	for _, group := range [][]string{required, candidates, optional} {
		for _, id := range group {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	verdicts := make(map[string]verdict, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			free, err := h.calendarFreeAt(ctx, gc, id, window, moveID)
			mu.Lock()
			verdicts[id] = verdict{free, err}
			mu.Unlock()
		}(id)
	}
	wg.Wait()

	for _, id := range required {
		v := verdicts[id]
		if v.err != nil {
			return nil, nil, v.err
		}
		if !v.free {
			return nil, nil, errSlotUnavailable
		}
	}
	available := make([]string, 0, len(candidates))
	var candidateErr error
	for _, id := range candidates {
		v := verdicts[id]
		switch {
		case v.err != nil && et.RoutingMode != "round_robin":
			return nil, nil, v.err
		case v.err != nil:
			h.logger.WarnContext(ctx, "booking calendar check: skipping rotation host", "host", id, "error", v.err)
			candidateErr = v.err
		case v.free:
			available = append(available, id)
		case et.RoutingMode != "round_robin":
			return nil, nil, errSlotUnavailable
		}
	}
	if len(available) == 0 {
		if candidateErr != nil {
			return nil, nil, candidateErr // nobody verified free, and at least one unknown
		}
		return nil, nil, errSlotUnavailable
	}
	guests := make([]string, 0, len(optional))
	for _, id := range optional {
		v := verdicts[id]
		if v.err != nil {
			h.logger.WarnContext(ctx, "booking calendar check: leaving optional host off", "host", id, "error", v.err)
			continue
		}
		if v.free {
			guests = append(guests, id)
		}
	}
	return available, guests, nil
}

// An aggregated free/busy interval can contain unrelated appointments. Ask
// the provider to exclude only a cancelled event awaiting deletion or the
// booking being moved, identified by calendar, event and original timestamps.
// If an account has been reconnected, its replacement cannot own the old event.
func (h *Handler) bookingExclusions(ctx context.Context, userID string, from, to time.Time, moveID string) ([]calendar.EventExclusion, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.external_provider, bh.external_calendar_id, bh.external_event_id, b.start_at, b.end_at
		FROM booking_hosts bh JOIN bookings b ON b.id=bh.booking_id
		LEFT JOIN booking_calendar_targets t ON t.booking_id=b.id AND t.user_id=bh.user_id
		WHERE bh.user_id=? AND (b.status='cancelled' OR b.id=?)
		  AND bh.external_provider!='' AND bh.external_calendar_id!='' AND bh.external_event_id!=''
		  AND julianday(b.start_at)<julianday(?) AND julianday(b.end_at)>julianday(?)
		  AND (t.booking_id IS NULL OR (t.provider=bh.external_provider AND t.calendar_id=bh.external_calendar_id
		      AND t.event_id=bh.external_event_id AND EXISTS (
		        SELECT 1 FROM calendar_connections c WHERE c.user_id=t.user_id
		          AND c.provider=t.provider AND c.account_email=t.account_email)))`,
		userID, moveID, to.UTC().Format(time.RFC3339Nano), from.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []calendar.EventExclusion
	for rows.Next() {
		var ref calendar.EventExclusion
		var start, end string
		if err := rows.Scan(&ref.Provider, &ref.CalendarID, &ref.EventID, &start, &end); err != nil {
			return nil, err
		}
		ref.Start, err = time.Parse(time.RFC3339Nano, start)
		if err != nil {
			return nil, err
		}
		ref.End, err = time.Parse(time.RFC3339Nano, end)
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

func (h *Handler) calendarFreeAt(ctx context.Context, gc *calendar.Service, userID string, window slots.Interval, moveID string) (bool, error) {
	refs, err := h.bookingExclusions(ctx, userID, window.Start, window.End, moveID)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errCalendarUnavailable, err)
	}
	busy, err := gc.FreeBusyExcluding(ctx, userID, window.Start, window.End, refs)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errCalendarUnavailable, err)
	}
	for _, event := range busy {
		if event.Start.Before(window.End) && event.End.After(window.Start) {
			return false, nil
		}
	}
	return true, nil
}
