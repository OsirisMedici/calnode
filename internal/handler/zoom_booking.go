package handler

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/calnode/calnode/internal/zoom"
)

type zoomMeetingWriter interface {
	Connected(context.Context, string) (bool, error)
	CreateMeeting(context.Context, string, zoom.MeetingParams) (string, string, error)
	zoomMeetingSyncer
}

// bookingZoomLink reuses a saved meeting. Persist a claim before the
// non-idempotent POST. A timeout can mean Zoom already created it; never
// automatically retry an uncertain create or guess the meeting ID.
func (h *Handler) bookingZoomLink(ctx context.Context, zc zoomMeetingWriter, bookingID, hostID string, params zoom.MeetingParams) string {
	read := func(ctx context.Context) (status, id, link string, err error) {
		err = h.db.QueryRowContext(ctx, `SELECT status, COALESCE(zoom_meeting_id,''), COALESCE(location_value,'') FROM bookings WHERE id=?`, bookingID).Scan(&status, &id, &link)
		return
	}
	status, id, link, err := read(ctx)
	if err != nil {
		h.logger.Error("zoom: read booking", "error", err, "booking_id", bookingID)
		return ""
	}
	if status != "confirmed" {
		return ""
	}
	if id != "" {
		return link
	}
	connected, err := zc.Connected(ctx, hostID)
	if err != nil {
		h.logger.Error("zoom: connection lookup", "error", err, "booking_id", bookingID)
		return ""
	}
	if !connected {
		return ""
	}
	var claimed string
	err = h.db.QueryRowContext(ctx, `
        INSERT INTO zoom_booking_sync(booking_id,owner_id)
        SELECT id,? FROM bookings WHERE id=? AND host_id=? AND status='confirmed' AND zoom_meeting_id=''
        ON CONFLICT(booking_id) DO NOTHING RETURNING booking_id`, hostID, bookingID, hostID).Scan(&claimed)
	if errors.Is(err, sql.ErrNoRows) {
		status, id, link, err = read(ctx)
		if err == nil && status == "confirmed" && id != "" {
			return link
		}
		return ""
	}
	if err != nil {
		h.logger.Error("zoom: reserve meeting", "error", err, "booking_id", bookingID)
		return ""
	}
	// A reschedule can commit before confirmation starts. Use the actual
	// slot now. Changes after the claim are recorded by the sync trigger.
	var startText, endText string
	err = h.db.QueryRowContext(ctx, `SELECT start_at,end_at FROM bookings WHERE id=? AND status='confirmed'`, bookingID).Scan(&startText, &endText)
	start, startErr := time.Parse(time.RFC3339Nano, startText)
	end, endErr := time.Parse(time.RFC3339Nano, endText)
	if err != nil || startErr != nil || endErr != nil || !end.After(start) || ctx.Err() != nil {
		// No request has left this process yet. A local read failure must
		// not leave a permanent claim that blocks a later valid dispatch.
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, releaseErr := h.db.ExecContext(release, `
			DELETE FROM zoom_booking_sync WHERE booking_id=? AND owner_id=?
			AND EXISTS (SELECT 1 FROM bookings WHERE id=? AND zoom_meeting_id='')`,
			bookingID, hostID, bookingID); releaseErr != nil {
			h.logger.Error("zoom: release unsent meeting", "error", releaseErr, "booking_id", bookingID)
		}
		return ""
	}
	params.BookingID = bookingID
	params.Start = start
	params.DurationMinutes = int(end.Sub(start).Minutes())
	join, mid, err := zc.CreateMeeting(ctx, hostID, params)
	if err != nil {
		h.logger.Error("zoom: create meeting could not be confirmed", "booking_id", bookingID)
		return ""
	}
	// Preserve the returned ID even if the request has just timed out.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = h.db.QueryRowContext(saveCtx, `
        UPDATE bookings SET zoom_meeting_id=?,
          location_value=CASE WHEN status='confirmed' THEN ? ELSE location_value END
        WHERE id=? AND zoom_meeting_id='' RETURNING status`, mid, join, bookingID).Scan(&status)
	if err == nil {
		if status == "confirmed" {
			return join
		}
		// A cancellation committed during creation. Keep the ID until
		// deletion succeeds so the periodic worker can recover a lost reply.
		h.syncZoomMeeting(saveCtx, zc, bookingID)
		return ""
	}
	if !errors.Is(err, sql.ErrNoRows) {
		h.logger.Error("zoom: save meeting", "error", err, "booking_id", bookingID)
	}
	// A cancellation or a concurrent dispatch won. Never delete a meeting
	// that the booking references, even after an uncertain database write.
	status, id, link, err = read(saveCtx)
	if err != nil {
		h.logger.Error("zoom: verify meeting", "error", err, "booking_id", bookingID)
		return ""
	}
	if id != mid {
		if err := zc.DeleteMeeting(saveCtx, hostID, mid); err != nil {
			h.logger.Error("zoom: delete unused meeting", "booking_id", bookingID)
		}
	}
	if status == "confirmed" && id != "" {
		return link
	}
	return ""
}
