package handler

import (
	"context"
	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/slots"
	"time"
)

type ravenOwnedEvent struct {
	item, scope, session string
	reserved, event      slots.Interval
}

func (h *Handler) ravenOwnedEvents(ctx context.Context, host string) ([]ravenOwnedEvent, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT i.id,i.scope,i.session_key,i.start_at,i.end_at,e.start_at,e.end_at FROM raven_capacity_items i JOIN raven_capacity_keys k ON k.item_id=i.id JOIN raven_external_events e ON e.scope=i.scope AND e.session_key=i.session_key AND e.host=? AND e.state='active' WHERE k.capacity_key=?`, host, "person:"+host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ravenOwnedEvent{}
	for rows.Next() {
		var row ravenOwnedEvent
		var rs, re, es, ee string
		if err = rows.Scan(&row.item, &row.scope, &row.session, &rs, &re, &es, &ee); err != nil {
			return nil, err
		}
		row.reserved.Start, _ = time.Parse(time.RFC3339Nano, rs)
		row.reserved.End, _ = time.Parse(time.RFC3339Nano, re)
		row.event.Start, _ = time.Parse(time.RFC3339Nano, es)
		row.event.End, _ = time.Parse(time.RFC3339Nano, ee)
		out = append(out, row)
	}
	return out, rows.Err()
}

// Exclude only the provider event belonging to this replacement or class session.
// Another client's reservations remain conflicts in the atomic capacity ledger.
func ravenBusyConflicts(busy []slots.Interval, item booking.CapacityItem, command booking.CapacityCommand, owned []ravenOwnedEvent) bool {
	allowed := []slots.Interval{}
	for _, row := range owned {
		if row.scope != command.Scope {
			continue
		}
		replace := false
		for _, id := range command.Replace {
			if row.item == id {
				replace = true
				break
			}
		}
		if replace || (row.session == item.Session && row.reserved.Start.Equal(item.Start) && row.reserved.End.Equal(item.End)) {
			allowed = append(allowed, row.event)
		}
	}
	for _, interval := range busy {
		if !interval.Start.Before(item.End) || !interval.End.After(item.Start) {
			continue
		}
		if interval.Start.Before(item.Start) {
			interval.Start = item.Start
		}
		if interval.End.After(item.End) {
			interval.End = item.End
		}
		remaining := []slots.Interval{interval}
		for _, exclude := range allowed {
			next := []slots.Interval{}
			for _, part := range remaining {
				if !exclude.Start.Before(part.End) || !exclude.End.After(part.Start) {
					next = append(next, part)
					continue
				}
				if exclude.Start.After(part.Start) {
					next = append(next, slots.Interval{Start: part.Start, End: exclude.Start})
				}
				if exclude.End.Before(part.End) {
					next = append(next, slots.Interval{Start: exclude.End, End: part.End})
				}
			}
			remaining = next
		}
		if len(remaining) > 0 {
			return true
		}
	}
	return false
}
