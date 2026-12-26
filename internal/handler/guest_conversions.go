package handler

import (
	"context"
	"net/http"
	"time"
)

// First-party counts are independent of analytics scripts or marketing
// permissions. The visitor must actively opt in on this booking.
func countGuestConversions(ctx context.Context, price int) bool {
	s := guestSite(ctx)
	return s != nil && s.CountConversions && price == 0
}

// GuestConversionTotals returns at most 30 UTC days to the event owner or an
// administrator. The count is of successful submissions, not attendance.
func (h *Handler) GuestConversionTotals(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	user, ok := userFromContext(r.Context())
	if !ok {
		h.writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, _ := h.eventTypeForEditor(w, r, r.PathValue("slug"), user)
	if id == "" {
		return
	}
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -29).Format(time.DateOnly)
	to := now.Format(time.DateOnly)
	rows, err := h.db.QueryContext(r.Context(), `SELECT day,total FROM guest_conversion_totals WHERE event_type_id=? AND day BETWEEN ? AND ? ORDER BY day`, id, from, to)
	if err != nil {
		h.writeError(w, 500, "could not load booking totals")
		return
	}
	defer rows.Close()
	type result struct {
		Day   string `json:"day"`
		Total int    `json:"total"`
	}
	days := make([]result, 0)
	total := 0
	for rows.Next() {
		var d result
		if err := rows.Scan(&d.Day, &d.Total); err != nil {
			h.writeError(w, 500, "could not load booking totals")
			return
		}
		days = append(days, d)
		total += d.Total
	}
	if rows.Err() != nil {
		h.writeError(w, 500, "could not load booking totals")
		return
	}
	h.writeJSON(w, 200, map[string]any{"from": from, "to": to, "total": total, "days": days})
}
