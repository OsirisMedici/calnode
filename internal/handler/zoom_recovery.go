package handler

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// RecoverZoomMeeting handles POST /v1/zoom/bookings/{id}/recover. No request
// payload, meeting ID or join URL is accepted. Even workspace administrators
// must be the original host. A cancelled booking can recover only for deletion.
func (h *Handler) RecoverZoomMeeting(w http.ResponseWriter, r *http.Request) {
	user, ok := userFromContext(r.Context())
	if !ok || user.ID == "" {
		h.writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if h.demoMode || user.ravenOnly {
		h.writeError(w, http.StatusForbidden, "Zoom recovery unavailable")
		return
	}
	if r.ContentLength != 0 || r.URL.RawQuery != "" {
		h.writeError(w, http.StatusBadRequest, "Zoom recovery does not accept a meeting ID, URL or other input")
		return
	}
	zc := h.getZoom()
	if zc == nil {
		h.writeError(w, http.StatusNotImplemented, "Zoom integration not configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	bid := r.PathValue("id")
	var proof, grant, known string
	err := h.db.QueryRowContext(ctx, `
  SELECT s.recovery_proof,COALESCE(z.created_at,''),b.zoom_meeting_id
  FROM zoom_booking_sync s JOIN bookings b ON b.id=s.booking_id
  LEFT JOIN zoom_connections z ON z.user_id=s.owner_id
  WHERE s.booking_id=? AND s.owner_id=?
    AND (b.status='cancelled' OR (b.status='confirmed' AND b.host_id=s.owner_id))`, bid, user.ID).Scan(&proof, &grant, &known)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusNotFound, "Zoom booking not found")
		return
	}
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "could not load Zoom booking")
		return
	}
	if known != "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if proof == "" {
		h.writeError(w, http.StatusConflict, "The original Zoom account or booking reference was not recorded. Review the meeting manually in Zoom.")
		return
	}
	if grant == "" {
		h.writeError(w, http.StatusConflict, "Reconnect the original Zoom account.")
		return
	}
	mid, join, err := zc.RecoverMeeting(ctx, user.ID, proof)
	if err != nil {
		h.writeError(w, http.StatusConflict, "Zoom could not verify one matching meeting under the original account. Check read access or review the meeting in Zoom.")
		return
	}

	// The provider read can race a disconnect, cancellation, move, or the
	// original create response. Recheck all local ownership before adoption.
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "could not save Zoom meeting")
		return
	}
	defer tx.Rollback() //nolint:errcheck
	var status string
	err = tx.QueryRowContext(ctx, `UPDATE bookings SET zoom_meeting_id=?,
    location_value=CASE WHEN status='confirmed' AND COALESCE(location_value,'')='' THEN ? ELSE location_value END
    WHERE id=? AND zoom_meeting_id='' AND (status='cancelled' OR (status='confirmed' AND host_id=?))
    AND EXISTS(SELECT 1 FROM zoom_booking_sync s JOIN zoom_connections z ON z.user_id=s.owner_id
      WHERE s.booking_id=bookings.id AND s.owner_id=? AND s.recovery_proof=? AND z.created_at=?)
    AND NOT EXISTS(SELECT 1 FROM bookings other WHERE other.zoom_meeting_id=?)
    RETURNING status`, mid, join, bid, user.ID, user.ID, proof, grant, mid).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusConflict, "Zoom booking or account changed. Reload the booking.")
		return
	}
	if err == nil && status == "cancelled" {
		_, err = tx.ExecContext(ctx, `UPDATE zoom_booking_sync SET pending=MAX(1,pending),last_attempt=0 WHERE booking_id=?`, bid)
	}
	if err != nil || tx.Commit() != nil {
		h.writeError(w, http.StatusInternalServerError, "could not save Zoom meeting")
		return
	}
	// The existing versioned worker owns retries for cancellations and any
	// reschedule committed while the original POST was uncertain.
	h.syncZoomMeeting(ctx, zc, bid)
	if status == "confirmed" {
		h.nudgeCalendarReconcile()
	}
	w.WriteHeader(http.StatusNoContent)
}
