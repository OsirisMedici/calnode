package handler

import (
	"context"
	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
	"time"
)

// Exclude an exact provider event only while its entire recorded occupancy is
// still protected by the shared capacity ledger. That ledger handles replacement,
// class seats and other clients; unrelated provider events are never subtracted.
func (h *Handler) ravenOwnedEvents(ctx context.Context, host string) ([]calendar.EventExclusion, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT e.provider,e.calendar_id,e.event_id,i.start_at,i.end_at,e.start_at,e.end_at FROM raven_capacity_items i JOIN raven_capacity_keys k ON k.item_id=i.id JOIN raven_external_events e ON e.scope=i.scope AND e.session_key=i.session_key AND e.host=? AND e.state='active' WHERE k.capacity_key=?`, host, "person:"+host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []calendar.EventExclusion{}
	for rows.Next() {
		var ref calendar.EventExclusion
		var rs, re, es, ee string
		if err = rows.Scan(&ref.Provider, &ref.CalendarID, &ref.EventID, &rs, &re, &es, &ee); err != nil {
			return nil, err
		}
		reservedStart, e1 := time.Parse(time.RFC3339Nano, rs)
		reservedEnd, e2 := time.Parse(time.RFC3339Nano, re)
		eventStart, e3 := time.Parse(time.RFC3339Nano, es)
		eventEnd, e4 := time.Parse(time.RFC3339Nano, ee)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || !eventEnd.After(eventStart) || eventStart.Before(reservedStart) || eventEnd.After(reservedEnd) {
			continue
		}
		ref.Start, ref.End = eventStart, eventEnd
		out = append(out, ref)
	}
	return out, rows.Err()
}

func ravenBusyConflicts(busy []slots.Interval, item booking.CapacityItem) bool {
	for _, interval := range busy {
		if interval.Start.Before(item.End) && interval.End.After(item.Start) {
			return true
		}
	}
	return false
}
