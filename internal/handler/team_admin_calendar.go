package handler

import (
	"context"
	"errors"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
)

// Drain retired seats before healing new events. The original host cannot
// return to this booking until their old provider has confirmed deletion.
func (h *Handler) reconcileRetiredHostEvents(ctx context.Context, gc *calendar.Service) {
	type pending struct {
		id                                       int64
		booking, user, event, calendar, provider string
	}
	rows, err := h.db.QueryContext(ctx, `SELECT id,booking_id,user_id,event_id,calendar_id,provider FROM retired_host_events ORDER BY id`)
	if err != nil {
		h.logger.Error("reassign: load retired calendars", "error", err)
		return
	}
	var jobs []pending
	for rows.Next() {
		var job pending
		if err := rows.Scan(&job.id, &job.booking, &job.user, &job.event, &job.calendar, &job.provider); err != nil {
			h.logger.Error("reassign: read retired calendar", "error", err)
			continue
		}
		jobs = append(jobs, job)
	}
	rows.Close() // #nosec G104 -- rows.Err reports iteration errors
	if err := rows.Err(); err != nil {
		h.logger.Error("reassign: read retired calendars", "error", err)
		return
	}
	for _, job := range jobs {
		if err := gc.CancelEvent(ctx, job.user, job.calendar, job.event, job.provider); err != nil {
			if !errors.Is(err, calendar.ErrEventUnreachable) {
				h.logger.Error("reassign: failed to remove previous calendar event", "booking_id", job.booking, "host", job.user)
				continue
			}
			// Every retry would be refused the same way. Leave the event in place.
			h.logger.Warn("reassign: previous event stays on a calendar no single account holds", "booking_id", job.booking, "host", job.user)
			if err := h.dropHostCleanup(ctx, job.id, job.booking, job.user, job.event); err != nil {
				h.logger.Error("reassign: drop calendar cleanup", "error", err)
			}
			continue
		}
		if _, err := h.db.ExecContext(ctx, "DELETE FROM retired_host_events WHERE id=?", job.id); err != nil {
			h.logger.Error("reassign: acknowledge calendar cleanup", "error", err)
		}
	}
}

func (h *Handler) dropHostCleanup(ctx context.Context, id int64, bookingID, userID, eventID string) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := booking.DropHostCleanup(ctx, tx, id, bookingID, userID, eventID); err != nil {
		return err
	}
	return tx.Commit()
}
