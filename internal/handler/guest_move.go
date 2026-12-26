package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/slots"
)

// ManageSlots serves the management page's month and single-day requests.
// Unlike the public event-type endpoint, this route takes a receipt in the
// request body. Neither the event nor the host pool can be supplied by a guest.
func (h *Handler) ManageSlots(w http.ResponseWriter, r *http.Request) {
	secureManageResponse(w)
	var req struct {
		Token string `json:"token"`
		From  string `json:"from"`
		To    string `json:"to"`
		TZ    string `json:"tz"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token == "" {
		h.writeError(w, http.StatusBadRequest, "a manage token and date range are required")
		return
	}
	// The picker asks for at most a calendar month, including on retries.
	from, fromErr := time.Parse(time.DateOnly, req.From)
	to, toErr := time.Parse(time.DateOnly, req.To)
	if fromErr != nil || toErr != nil || to.Before(from) || to.Sub(from) > 30*24*time.Hour {
		h.writeError(w, http.StatusBadRequest, "invalid calendar date range")
		return
	}
	b, err := h.bookingSvc.ValidateManageToken(r.Context(), req.Token)
	if errors.Is(err, booking.ErrTokenNotFound) || (err == nil && !h.siteReceipt(r.Context(), b.EventTypeID)) {
		h.writeError(w, http.StatusNotFound, "manage link not found or expired")
		return
	}
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	res, err := h.guestMoveSlots(r.Context(), b, req.TZ, req.From, req.To, true)
	switch {
	case errors.Is(err, errInvalidTimezone), errors.Is(err, errBadDateRange):
		h.writeError(w, http.StatusBadRequest, "invalid calendar date range or timezone")
	case errors.Is(err, errCalendarUnavailable):
		h.writeError(w, http.StatusServiceUnavailable, errCalendarUnavailable.Error())
	case errors.Is(err, errSlotUnavailable):
		h.writeError(w, http.StatusConflict, "this booking cannot be rescheduled")
	case err != nil:
		h.logger.ErrorContext(r.Context(), "manage: load slots", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
	default:
		h.writeSlots(w, res)
	}
}

// A move preserves all assigned seats, including optional hosts who accepted
// the original booking. Never resolve a fresh rotation or omit an archived
// seat. A legacy booking with no seat rows still has its primary host.
// Unpublishing an event only stops new bookings, so is_active is not checked.
func (h *Handler) guestMoveSlots(ctx context.Context, b *booking.Booking, tz, from, to string, picker bool) (slotsResult, error) {
	if b.Status != "confirmed" || (b.PaymentStatus != "none" && b.PaymentStatus != "paid") {
		return slotsResult{}, errSlotUnavailable
	}
	et := bookableEventType{ID: b.EventTypeID, RoutingMode: "collective"}
	rows, err := h.db.QueryContext(ctx, `
		SELECT e.duration_minutes, e.slot_interval_minutes, e.min_notice_minutes,
		       e.max_future_days, e.buffer_before_minutes, e.buffer_after_minutes,
		       e.show_taken_slots, COALESCE(bh.user_id,b.host_id), u.id IS NOT NULL AND u.archived_at IS NULL
		FROM bookings b JOIN event_types e ON e.id=b.event_type_id
		LEFT JOIN booking_hosts bh ON bh.booking_id=b.id
		LEFT JOIN users u ON u.id=COALESCE(bh.user_id,b.host_id)
		WHERE b.id=? AND e.id=? AND e.archived_at IS NULL
		  AND b.status='confirmed' AND b.payment_status IN ('none','paid')
		ORDER BY bh.is_primary DESC, bh.user_id`, b.ID, et.ID)
	if err != nil {
		return slotsResult{}, err
	}
	defer rows.Close()
	var hosts []EventHost
	for rows.Next() {
		host := EventHost{Role: "required"}
		var active bool
		if err := rows.Scan(&et.DurationMinutes, &et.SlotIntervalMinutes, &et.MinNoticeMinutes,
			&et.MaxFutureDays, &et.BufferBeforeMinutes, &et.BufferAfterMinutes, &et.ShowTakenSlots, &host.UserID, &active); err != nil {
			return slotsResult{}, err
		}
		if !active {
			return slotsResult{}, errSlotUnavailable
		}
		hosts = append(hosts, host)
	}
	if err := rows.Err(); err != nil {
		return slotsResult{}, err
	}
	if len(hosts) == 0 || et.DurationMinutes == 0 || et.SlotIntervalMinutes == 0 ||
		!validTimingPolicy(&et.MaxFutureDays, &et.DurationMinutes, &et.SlotIntervalMinutes, &et.MinNoticeMinutes, &et.BufferBeforeMinutes, &et.BufferAfterMinutes) {
		return slotsResult{}, errSlotUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, calendarCheckTimeout)
	defer cancel()
	return h.computeEventSlots(ctx, &et, hosts, tz, from, to, slotsWanted{Move: b, VisitorDates: true, Taken: picker, NoticeGap: picker})
}

// Recompute the grid on submit. This also covers a changed host schedule,
// booking window, duration or connected calendar since the last picker load.
// Reschedule rechecks local reservations again inside the write transaction.
func (h *Handler) guestMoveEnd(ctx context.Context, b *booking.Booking, start time.Time) (time.Time, error) {
	day := start.UTC().Format(time.DateOnly)
	result, err := h.guestMoveSlots(ctx, b, "UTC", day, day, false)
	if errors.Is(err, errBadDateRange) {
		return time.Time{}, errSlotUnavailable
	}
	if err != nil {
		return time.Time{}, err
	}
	stamp := start.UTC().Format(time.RFC3339Nano)
	for _, s := range result.Slots {
		if s.Start == stamp {
			return time.Parse(time.RFC3339, s.End)
		}
	}
	return time.Time{}, errSlotUnavailable
}

// An aggregate busy interval can contain both the old meeting and a different
// appointment. Only providers able to match the calendar, event and exact times
// may remove the meeting. Unidentified conflicts remain unavailable.
func (h *Handler) guestMoveProviderBusy(ctx context.Context, userID string, b *booking.Booking, from, to time.Time) ([]slots.Interval, error) {
	gc := h.getCal()
	rows, err := h.db.QueryContext(ctx, `SELECT DISTINCT provider FROM connection_calendars WHERE user_id=? AND check_conflicts=1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var provider string
		if err := rows.Scan(&provider); err != nil {
			return nil, err
		}
		if gc == nil || gc.Provider(provider) == nil {
			return nil, errCalendarUnavailable
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	refs, err := h.bookingExclusions(ctx, userID, from, to, b.ID)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if gc == nil || gc.Provider(ref.Provider) == nil {
			return nil, errCalendarUnavailable
		}
	}
	if gc == nil {
		return nil, nil
	}
	busy, err := gc.FreeBusyExcluding(ctx, userID, from, to, refs)
	if err != nil {
		return nil, errCalendarUnavailable
	}
	return busy, nil
}
