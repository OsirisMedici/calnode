package handler

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/calnode/calnode/internal/booking"
)

// The reconciler deliberately has no CreateMeeting method. It can only
// converge an identified meeting on its booking's latest committed state.
type zoomMeetingSyncer interface {
	UpdateMeeting(context.Context, string, string, time.Time, int, string) error
	DeleteMeeting(context.Context, string, string) error
}

func (h *Handler) rescheduleZoomMeeting(ctx context.Context, b *booking.Booking) {
	h.syncBookingZoom(ctx, b.ID)
}

func (h *Handler) cancelZoomMeeting(ctx context.Context, b *booking.Booking) {
	h.syncBookingZoom(ctx, b.ID)
}

func (h *Handler) syncBookingZoom(ctx context.Context, bookingID string) {
	if zc := h.getZoom(); zc != nil {
		h.syncZoomMeeting(ctx, zc, bookingID)
	}
}

func (h *Handler) reconcileZoom(ctx context.Context, zc zoomMeetingSyncer) {
	now := time.Now().UTC()
	rows, err := h.db.QueryContext(ctx, `
  SELECT s.booking_id FROM zoom_booking_sync s JOIN bookings b ON b.id=s.booking_id
  WHERE s.pending>0 AND s.lease_until<=? AND s.last_attempt<=?
    AND b.zoom_meeting_id<>''
    AND (b.status='cancelled' OR (b.status='confirmed' AND b.end_at>?))
  ORDER BY s.last_attempt,s.booking_id LIMIT 100`, now.Unix(), now.Add(-time.Minute).Unix(), now.Format(time.RFC3339))
	if err != nil {
		h.logger.Error("zoom: load pending meetings", "error", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			h.logger.Error("zoom: scan meeting", "error", err)
			continue
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("zoom: list meetings", "error", err)
	}
	if err := rows.Close(); err != nil {
		h.logger.Error("zoom: close meetings", "error", err)
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		h.syncZoomMeeting(ctx, zc, id)
	}
}

func (h *Handler) syncZoomMeeting(ctx context.Context, zc zoomMeetingSyncer, bookingID string) {
	// Inline dispatch and the periodic sweep share a short lease. A stopped
	// process cannot permanently strand work, or hold a DB lock over HTTP.
	now := time.Now().Unix()
	lease := now + 60
	var host string
	var version int64
	err := h.db.QueryRowContext(ctx, `
  UPDATE zoom_booking_sync SET lease_until=?,last_attempt=?
  WHERE booking_id=? AND pending>0 AND lease_until<=?
    AND EXISTS (SELECT 1 FROM bookings WHERE id=? AND zoom_meeting_id<>'')
  RETURNING owner_id,pending`, lease, now, bookingID, now, bookingID).Scan(&host, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		h.logger.Error("zoom: claim meeting", "booking_id", bookingID, "error", err)
		return
	}

	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = h.applyZoomChange(callCtx, zc, bookingID, host)
	if err != nil {
		h.logger.Error("zoom: pending meeting change", "booking_id", bookingID, "error", err)
		version = 0 // release the lease without acknowledging this version
	}
	ackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if _, err := h.db.ExecContext(ackCtx, `
  UPDATE zoom_booking_sync SET lease_until=0,pending=CASE WHEN pending=? THEN 0 ELSE pending END
  WHERE booking_id=? AND lease_until=?`, version, bookingID, lease); err != nil {
		h.logger.Error("zoom: release meeting", "booking_id", bookingID, "error", err)
	}
}

func (h *Handler) applyZoomChange(ctx context.Context, zc zoomMeetingSyncer, bookingID, host string) error {
	var status, mid, startText, endText string
	if err := h.db.QueryRowContext(ctx, `SELECT status,zoom_meeting_id,start_at,end_at FROM bookings WHERE id=?`, bookingID).Scan(&status, &mid, &startText, &endText); err != nil {
		return err
	}
	if mid == "" {
		return nil
	}
	if status == "cancelled" {
		return zc.DeleteMeeting(ctx, host, mid)
	}
	if status != "confirmed" {
		return nil
	}
	start, err := time.Parse(time.RFC3339Nano, startText)
	if err != nil {
		return err
	}
	end, err := time.Parse(time.RFC3339Nano, endText)
	if err != nil {
		return err
	}
	if !end.After(time.Now()) {
		return nil
	}
	return zc.UpdateMeeting(ctx, host, mid, start, int(end.Sub(start).Minutes()), "")
}
