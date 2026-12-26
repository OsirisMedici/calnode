package handler

import (
	"encoding/json"
	"net/http"
)

// RavenBookings returns an ordered, private projection for a specific binding.
// The isolated integration credential never travels with the public link.
func (h *Handler) RavenBookings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, ok := userFromContext(r.Context())
	if !ok || !user.IsAdmin || !user.ravenOnly {
		h.writeError(w, 403, "Raven service credential required")
		return
	}
	var q struct {
		Event    string                                                  `json:"event"`
		Host     string                                                  `json:"host"`
		Slug     string                                                  `json:"slug"`
		Duration int                                                     `json:"duration"`
		Consent  string                                                  `json:"consent"`
		Timing   *struct{ Notice, Horizon, Interval, Before, After int } `json:"timing"`
		After    int64                                                   `json:"after"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if json.NewDecoder(r.Body).Decode(&q) != nil || q.Event == "" || q.Host == "" || q.After < 0 || q.Slug == "" || q.Duration <= 0 {
		h.writeError(w, 400, "invalid booking query")
		return
	}
	ctx := r.Context()
	var active bool
	var notice, horizon, interval, before, after int
	if err := h.db.QueryRowContext(ctx, `SELECT (e.is_active=1 AND e.is_public=1
 AND (SELECT count(*) FROM event_type_hosts WHERE event_type_id=e.id)=1
 AND EXISTS(SELECT 1 FROM event_type_hosts WHERE event_type_id=e.id AND user_id=e.user_id AND role='required')
 AND (?='' OR EXISTS(SELECT 1 FROM event_type_questions WHERE event_type_id=e.id AND type='checkbox' AND required=1 AND label=?))),e.min_notice_minutes,e.max_future_days,e.slot_interval_minutes,e.buffer_before_minutes,e.buffer_after_minutes
 FROM event_types e JOIN users u ON e.user_id=u.id
 WHERE e.id=? AND e.user_id=? AND e.slug=? AND e.duration_minutes=? AND e.routing_mode='fixed' AND e.price_cents=0 AND u.archived_at IS NULL`, q.Consent, q.Consent, q.Event, q.Host, q.Slug, q.Duration).Scan(&active, &notice, &horizon, &interval, &before, &after); err != nil {
		h.writeError(w, 422, "review event binding")
		return
	}
	if t := q.Timing; t != nil {
		active = active && t.Notice == notice && t.Horizon == horizon && t.Interval == interval && t.Before == before && t.After == after
	}
	type change struct {
		Seq      int64           `json:"seq"`
		ID       string          `json:"id"`
		Event    string          `json:"event_type_id"`
		Host     string          `json:"host_id"`
		Start    string          `json:"start_at"`
		End      string          `json:"end_at"`
		Status   string          `json:"status"`
		Location string          `json:"location_value"`
		Guest    bool            `json:"guest"`
		Name     string          `json:"name"`
		Email    string          `json:"email"`
		Answers  json.RawMessage `json:"answers"`
	}
	const limit = 50
	rows, err := h.db.QueryContext(ctx, `
 SELECT c.seq,b.id,b.event_type_id,b.host_id,b.start_at,b.end_at,b.status,
 coalesce(b.location_value,''),c.guest_page,
 coalesce(a.name,''),coalesce(a.email,''),c.answers_json
 FROM raven_booking_changes c JOIN bookings b ON b.id=c.booking_id
 LEFT JOIN booking_attendees a ON a.booking_id=b.id AND a.is_organizer=1
 WHERE c.seq>? AND b.event_type_id=? ORDER BY c.seq LIMIT ?`, q.After, q.Event, limit+1)
	if err != nil {
		h.writeError(w, 500, "booking query failed")
		return
	}
	defer rows.Close()
	items := make([]change, 0, limit)
	more := false
	for rows.Next() {
		if len(items) == limit {
			more = true
			break
		}
		var v change
		var answers string
		if err := rows.Scan(&v.Seq, &v.ID, &v.Event, &v.Host, &v.Start, &v.End, &v.Status, &v.Location, &v.Guest, &v.Name, &v.Email, &answers); err != nil {
			h.writeError(w, 500, "booking projection failed")
			return
		}
		if v.Host != q.Host {
			h.writeError(w, 422, "review host assignment")
			return
		}
		v.Answers = json.RawMessage(answers)
		items = append(items, v)
	}
	if rows.Err() != nil {
		h.writeError(w, 500, "booking query interrupted")
		return
	}
	h.writeJSON(w, 200, map[string]any{"items": items, "more": more, "active": active})
}
