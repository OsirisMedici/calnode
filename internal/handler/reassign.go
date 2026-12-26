package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/webhook"
)

// ListUserUpcomingBookings handles GET /v1/users/{id}/upcoming-bookings (admin).
// Returns the member's upcoming, non-cancelled bookings as host — the list that
// drives the "resolve meetings" step before archiving.
func (h *Handler) ListUserUpcomingBookings(w http.ResponseWriter, r *http.Request) {
	actor, ok := userFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	hostID := r.PathValue("id")
	now := time.Now().UTC().Format(time.RFC3339Nano)

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT b.id, b.start_at, b.end_at, et.name, et.slug, b.host_id=?,
		       COALESCE(a.name,''), COALESCE(a.email,'')
		FROM bookings b
		JOIN event_types et ON et.id = b.event_type_id
		LEFT JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
		WHERE (b.host_id = ? OR EXISTS(SELECT 1 FROM booking_hosts bh WHERE bh.booking_id=b.id AND bh.user_id=?))
		  AND b.status != 'cancelled' AND julianday(b.end_at) > julianday(?)
		ORDER BY b.start_at ASC`, hostID, hostID, hostID, now)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list upcoming bookings: query", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer rows.Close()

	type row struct {
		ID            string `json:"id"`
		StartAt       string `json:"start_at"`
		EndAt         string `json:"end_at"`
		EventTypeName string `json:"event_type_name"`
		EventTypeSlug string `json:"event_type_slug"`
		IsPrimary     bool   `json:"is_primary"`
		AttendeeName  string `json:"attendee_name"`
		AttendeeEmail string `json:"attendee_email"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.StartAt, &x.EndAt, &x.EventTypeName, &x.EventTypeSlug, &x.IsPrimary,
			&x.AttendeeName, &x.AttendeeEmail); err != nil {
			continue
		}
		out = append(out, x)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// ReassignBooking handles POST /v1/bookings/{id}/reassign (admin).
// Body: {"host_id":"<userId>","from_host_id":"<optional seat>"}. Defaults to the primary,
// checking the new host is free at that time, then (async) moves the Google
// Calendar event and notifies the attendee and the new host.
func (h *Handler) ReassignBooking(w http.ResponseWriter, r *http.Request) {
	actor, ok := userFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	id := r.PathValue("id")
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req struct {
		HostID     string `json:"host_id"`
		FromHostID string `json:"from_host_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.HostID == "" {
		h.writeError(w, http.StatusBadRequest, "host_id is required")
		return
	}

	// The new host must exist and be active (not archived).
	var dummy int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT 1 FROM users WHERE id = ? AND archived_at IS NULL AND id NOT IN `+ravenServiceUserIDs, req.HostID).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusBadRequest, "new host not found or archived")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reassign: validate host", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Capture the intended seat and notification details. The service snapshots
	// the old calendar destination inside the seat replacement transaction.
	var primaryHostID, etName, orgName, orgEmail, orgLocale, startAt, endAt, updatedAt string
	var et bookableEventType
	err = h.db.QueryRowContext(r.Context(), `
		SELECT b.host_id, b.start_at, b.end_at, b.updated_at, et.buffer_before_minutes, et.buffer_after_minutes,
		       et.name, COALESCE(a.name,''), COALESCE(a.email,''), COALESCE(a.locale,'')
		FROM bookings b
		JOIN event_types et ON et.id = b.event_type_id
		LEFT JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
		WHERE b.id = ?`, id).
		Scan(&primaryHostID, &startAt, &endAt, &updatedAt, &et.BufferBeforeMinutes, &et.BufferAfterMinutes, &etName, &orgName, &orgEmail, &orgLocale)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reassign: load booking", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	if req.FromHostID == "" {
		req.FromHostID = primaryHostID
	}
	primary := req.FromHostID == primaryHostID
	if req.FromHostID != req.HostID {
		start, errStart := time.Parse(time.RFC3339Nano, startAt)
		end, errEnd := time.Parse(time.RFC3339Nano, endAt)
		if errStart != nil || errEnd != nil || !validTimingPolicy(nil, &et.BufferBeforeMinutes, &et.BufferAfterMinutes) {
			h.writeError(w, http.StatusConflict, "review this booking's time before reassigning it")
			return
		}
		if _, _, err := h.calendarFreeHosts(r.Context(), &et, []string{req.HostID}, nil, nil, start, end); err != nil {
			if errors.Is(err, errSlotUnavailable) {
				h.writeError(w, http.StatusConflict, "the chosen host is busy at that time")
			} else {
				h.writeError(w, http.StatusServiceUnavailable, errCalendarUnavailable.Error())
			}
			return
		}
	}
	updated, err := h.bookingSvc.ReassignSeat(r.Context(), id, booking.SeatChange{
		FromHostID: req.FromHostID, ToHostID: req.HostID, AdminID: actor.ID, UpdatedAt: updatedAt,
	})
	if errors.Is(err, booking.ErrFixedPage) {
		h.writeError(w, http.StatusConflict, "This Raven calendar has a fixed host. Cancel the appointment before changing calendars.")
		return
	}
	if errors.Is(err, booking.ErrPageHost) {
		h.writeError(w, http.StatusConflict, "Add this person to the calendar in Raven and share its link again before giving them the booking.")
		return
	}
	if errors.Is(err, booking.ErrSeatChanged) {
		h.writeError(w, http.StatusConflict, "booking or access changed; reload before reassigning")
		return
	}
	if errors.Is(err, booking.ErrHostCleanupPending) {
		h.writeError(w, http.StatusConflict, "the chosen host's previous calendar event is still being removed")
		return
	}
	if errors.Is(err, booking.ErrDoubleBooked) {
		h.writeError(w, http.StatusConflict, "the chosen host already has a booking at that time")
		return
	}
	if errors.Is(err, booking.ErrAlreadyCancelled) {
		h.writeError(w, http.StatusConflict, "this booking has been cancelled")
		return
	}
	if errors.Is(err, booking.ErrHostAlreadyAssigned) {
		h.writeError(w, http.StatusConflict, "the chosen host already attends this booking")
		return
	}
	if errors.Is(err, booking.ErrNotFound) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reassign: update", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	h.writeJSON(w, http.StatusOK, toBookingJSON(updated))
	if req.HostID == req.FromHostID {
		return
	}

	// Side effects: move the calendar event and notify attendee + new host.
	bCopy := *updated
	newHostID := req.HostID
	go func() { // #nosec G118 -- deliberately its own context.Background(); the request context is cancelled the moment this handler returns
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		defer h.nudgeCalendarReconcile()

		// The reconciler removes the previous event using its original
		// destination. Provider retries share the same booking and host key.
		inviteMode := bCopy.InviteDelivery
		if gc := h.getCal(); gc != nil {
			loc := i18n.Get(orgLocale) // nil (→ English) if empty/unrecognized; i18n.Locale.T handles nil safely
			newEventID, _, newCalID, newProvider, err := gc.CreateEvent(ctx, newHostID, calendar.CreateEventParams{
				BookingID:      bCopy.ID,
				Summary:        loc.Tf("calendar_event_summary", etName, orgName),
				Description:    loc.Tf("calendar_event_booking_id", bCopy.ID),
				Location:       bCopy.LocationValue, // keep the existing Meet link (don't mint a new one)
				Start:          bCopy.StartAt,
				End:            bCopy.EndAt,
				OrganizerName:  orgName,
				OrganizerEmail: calendarInvitee(inviteMode, orgEmail, primary),
			})
			if err != nil {
				h.logger.Error("reassign: create new calendar event", "error", err, "booking_id", bCopy.ID)
			} else if newEventID != "" {
				if err := h.saveHostEvent(ctx, bCopy.ID, newHostID, newEventID, newCalID, newProvider, bCopy.StartAt, bCopy.EndAt); err != nil {
					h.logger.Error("reassign: persist host event id", "error", err, "booking_id", bCopy.ID)
				} else if primary {
					if _, err := h.db.ExecContext(ctx, `UPDATE bookings SET external_event_id=? WHERE id=? AND host_id=? AND status='confirmed'`, newEventID, bCopy.ID, newHostID); err != nil {
						h.logger.Error("reassign: persist new event id", "error", err, "booking_id", bCopy.ID)
					}
				}
			}
		}

		// Notify the attendee (their host changed) and the new host, reusing the
		// confirmation templates. Host details are overridden to the new host.
		d, err := h.loadCancellationData(ctx, &bCopy)
		if err != nil {
			h.logger.Error("reassign: load email data", "error", err, "booking_id", bCopy.ID)
			return
		}
		d.BaseURL = h.publicURL()
		h.applyBranding(ctx, &d)
		if err := h.loadHostIntoData(ctx, newHostID, &d); err != nil {
			h.logger.Error("reassign: load new host", "error", err, "booking_id", bCopy.ID)
		}
		// A Calnode-sent invite is re-issued (same UID, newer SEQUENCE) so the booker's
		// calendar entry follows the change. A calendar-sent one needs nothing here: the
		// new host's calendar invited the booker when the event was recreated above, and a
		// booking with no invite gets none now either (applyInviteDelivery says so).
		switch inviteMode {
		case booking.InviteByCalnode:
			h.applyInviteDelivery(ctx, &d, inviteMode, newHostID)
			d.ICSSequence = h.inviteSequence(ctx, &bCopy)
		case booking.InviteByNone:
			h.applyInviteDelivery(ctx, &d, inviteMode, newHostID)
		}
		prefs := h.hostPrefsOrDefault(ctx, bCopy.ID, newHostID)
		if primary && prefs.NotifyConfirmation {
			if err := mailer.SendConfirmationToAttendee(ctx, h.mailer, d); err != nil {
				h.logger.Error("reassign: email attendee", "error", err, "booking_id", bCopy.ID)
			} else {
				h.awaitConference(ctx, &bCopy, d)
			}
		}
		if prefs.NotifyHostBooking {
			hd := d
			h.applyHostInvite(ctx, &hd, inviteMode, newHostID)
			hd.ICSSequence = int(time.Now().Unix())
			if err := mailer.SendConfirmationToHost(ctx, h.mailer, hd); err != nil {
				h.logger.Error("reassign: email new host", "error", err, "booking_id", bCopy.ID)
			}
		}

		if primary && h.webhookSvc != nil {
			if err := h.webhookSvc.Enqueue(ctx, "booking.rescheduled", webhook.BookingPayload{
				ID:            bCopy.ID,
				EventTypeSlug: d.EventTypeSlug,
				HostID:        newHostID,
				StartAt:       bCopy.StartAt.UTC().Format(time.RFC3339),
				EndAt:         bCopy.EndAt.UTC().Format(time.RFC3339),
				Status:        bCopy.Status,
				LocationValue: bCopy.LocationValue,
				CreatedAt:     bCopy.CreatedAt.UTC().Format(time.RFC3339),
			}); err != nil {
				h.logger.Error("reassign: enqueue webhook", "error", err, "booking_id", bCopy.ID)
			}
		}
	}()
}
