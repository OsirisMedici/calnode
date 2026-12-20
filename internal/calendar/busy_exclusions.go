package calendar

import (
	"context"
	"github.com/calnode/calnode/internal/slots"
	"time"
)

// EventExclusion identifies a provider event already protected by native capacity.
// The exact recorded time must still match: manual provider edits remain busy.
type EventExclusion struct {
	Provider, CalendarID, EventID string
	Start, End                    time.Time
}

type BusyEventExcluder interface {
	FreeBusyExcluding(context.Context, string, time.Time, time.Time, []EventExclusion) ([]slots.Interval, error)
}

func ExcludesBusyEvent(refs []EventExclusion, calendarID, eventID string, start, end time.Time) bool {
	for _, ref := range refs {
		if eventID != "" && ref.CalendarID == calendarID && ref.EventID == eventID && ref.Start.Equal(start) && ref.End.Equal(end) {
			return true
		}
	}
	return false
}
