package handler

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/calnode/calnode/internal/zoom"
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
		Publish *struct {
			Origin    string `json:"origin"`
			MaxGuests *int   `json:"max_guests"`
		} `json:"publish"`
		Event    string                                                  `json:"event"`
		Host     string                                                  `json:"host"`
		Slug     string                                                  `json:"slug"`
		Duration int                                                     `json:"duration"`
		Consent  string                                                  `json:"consent"`
		Timing   *struct{ Notice, Horizon, Interval, Before, After int } `json:"timing"`
		After    int64                                                   `json:"after"`
		Team     *ravenTeam                                              `json:"team"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if json.NewDecoder(r.Body).Decode(&q) != nil || q.Event == "" || q.Host == "" || q.After < 0 || q.Slug == "" || q.Duration <= 0 || (q.Team != nil && !q.Team.valid(q.Publish != nil)) {
		h.writeError(w, 400, "invalid booking query")
		return
	}
	ctx := r.Context()
	// Read the mail setting before taking the single SQLite connection. The
	// binding and event checks must share a transaction with any publication.
	senderReady := h.inviteSenderReady(ctx)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.writeError(w, 500, "booking query failed")
		return
	}
	defer tx.Rollback()
	var active bool
	var mode, strategy, owner string
	var notice, horizon, interval, before, after, maxGuests int
	if err := tx.QueryRowContext(ctx, `SELECT (u.archived_at IS NULL AND e.is_active=1 AND e.is_public=1
 AND (?=1 OR ((SELECT count(*) FROM event_type_hosts WHERE event_type_id=e.id)=1
  AND EXISTS(SELECT 1 FROM event_type_hosts WHERE event_type_id=e.id AND user_id=e.user_id AND role='required')))
 AND (?='' OR EXISTS(SELECT 1 FROM event_type_questions WHERE event_type_id=e.id AND type='checkbox' AND required=1 AND label=?))),e.min_notice_minutes,e.max_future_days,e.slot_interval_minutes,e.buffer_before_minutes,e.buffer_after_minutes,e.max_guests,
 CASE WHEN e.routing_mode='priority' THEN 'round_robin' ELSE e.routing_mode END,
 CASE WHEN e.routing_mode='priority' THEN 'priority' ELSE e.rr_strategy END,e.user_id
 FROM event_types e JOIN users u ON e.user_id=u.id
 WHERE e.id=? AND (e.user_id=? OR ?=1) AND e.slug=? AND e.duration_minutes=? AND e.price_cents=0`, q.Team != nil, q.Consent, q.Consent, q.Event, q.Host, q.Team != nil, q.Slug, q.Duration).Scan(&active, &notice, &horizon, &interval, &before, &after, &maxGuests, &mode, &strategy, &owner); err != nil {
		h.writeError(w, 422, "review event binding")
		return
	}
	wantMode := "fixed"
	if q.Team != nil {
		wantMode = q.Team.Routing
	}
	if mode != wantMode {
		h.writeError(w, 422, "review event binding")
		return
	}
	var team []ravenHost
	teamMatches := true
	if q.Team != nil {
		if team, teamMatches, err = ravenTeamHosts(ctx, tx, q.Event, mode); err != nil {
			h.writeError(w, 500, "booking query failed")
			return
		}
		for _, host := range team {
			teamMatches = teamMatches && slices.Contains(q.Team.Hosts, host.ID)
		}
		teamMatches = teamMatches && len(team) == len(q.Team.Hosts)
	}
	if t := q.Timing; t != nil {
		active = active && t.Notice == notice && t.Horizon == horizon && t.Interval == interval && t.Before == before && t.After == after
	}
	origin := h.publicURL()
	if site := h.sites.ByEvent[q.Event]; site != nil {
		origin = site.Origin
		active = active && site.Events[q.Slug] == q.Event
	}
	if maxGuests > 0 && !senderReady {
		active = false
	}
	// A normal sync or a failed publication must never create a new binding.
	// Repeating a successful request after a lost response is safe.
	published := false
	if p := q.Publish; p != nil {
		active = active && q.After == 0 && q.Timing != nil && p.Origin == origin && p.MaxGuests != nil && *p.MaxGuests == maxGuests
		if active && q.Team != nil {
			if active, err = ravenOwnerAgreed(ctx, tx, q.Event, owner, q.Team); err != nil {
				h.writeError(w, 500, "booking query failed")
				return
			}
		}
		if active && !teamMatches {
			// Raven added someone who is not on the event yet. Agree to them on a
			// page that is already live, but do not confirm the page until the
			// event has the same people.
			active = false
			var live bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM raven_page_hosts WHERE event_type_id=?)`, q.Event).Scan(&live); err != nil {
				h.writeError(w, 500, "booking query failed")
				return
			}
			if live {
				if _, err := pinRavenTeam(ctx, tx, q.Event, q.Team.Hosts); err != nil {
					h.writeError(w, 500, "could not update calendar team")
					return
				}
			}
		}
		if active {
			foreign, err := foreignRavenHost(ctx, tx, q.Event, q.Host, q.Team)
			if err != nil {
				h.writeError(w, 500, "booking query failed")
				return
			}
			if foreign {
				h.writeError(w, 422, "review historical host assignments")
				return
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO raven_fixed_pages(event_type_id,host_id) VALUES(?,?) ON CONFLICT(event_type_id) DO NOTHING`, q.Event, owner); err != nil {
				h.writeError(w, 500, "could not protect booking identity")
				return
			}
			if q.Team != nil {
				if err := startRavenTeam(ctx, tx, q.Event, q.Team.Known); err != nil {
					h.writeError(w, 500, "could not protect calendar team")
					return
				}
				if complete, err := pinRavenTeam(ctx, tx, q.Event, q.Team.Hosts); err != nil || !complete {
					h.writeError(w, 500, "could not protect calendar team")
					return
				}
			}
			published = true
		}
	}
	type change struct {
		Seq         int64           `json:"seq"`
		ID          string          `json:"id"`
		Event       string          `json:"event_type_id"`
		Host        string          `json:"host_id"`
		CoHosts     json.RawMessage `json:"co_host_ids"`
		Start       string          `json:"start_at"`
		End         string          `json:"end_at"`
		Status      string          `json:"status"`
		Location    string          `json:"location_value"`
		Guest       bool            `json:"guest"`
		Name        string          `json:"name"`
		Email       string          `json:"email"`
		Answers     json.RawMessage `json:"answers"`
		GuestEmails json.RawMessage `json:"guest_emails"`
	}
	// Sharing a team page again must not depend on people who have left it.
	// Their bookings arrive through the normal sync, which still knows them.
	limit := 50
	var agreed []string
	if q.Team != nil {
		if agreed, err = ravenPageHosts(ctx, tx, q.Event); err != nil {
			h.writeError(w, 500, "booking query failed")
			return
		}
	}
	if q.Publish != nil && q.Team != nil {
		limit = 0
	}
	rows, err := tx.QueryContext(ctx, `
 SELECT c.seq,b.id,b.event_type_id,b.host_id,b.start_at,b.end_at,b.status,
 coalesce(b.location_type,''),coalesce(b.location_value,''),c.guest_page,
 coalesce(a.name,''),coalesce(a.email,''),c.answers_json,
 CASE WHEN c.guest_page=1 THEN (
   SELECT json_group_array(g.email ORDER BY g.rowid)
   FROM booking_attendees g JOIN guest_invites i ON i.attendee_id=g.id
   WHERE g.booking_id=b.id AND g.is_organizer=0
 ) ELSE '[]' END,
 (SELECT json_group_array(s.user_id ORDER BY s.user_id) FROM booking_hosts s WHERE s.booking_id=b.id AND s.user_id<>b.host_id)
 FROM raven_booking_changes c JOIN bookings b ON b.id=c.booking_id
 LEFT JOIN booking_attendees a ON a.booking_id=b.id AND a.is_organizer=1
 WHERE c.seq>? AND b.event_type_id=? ORDER BY c.seq LIMIT ?`, q.After, q.Event, limit+min(limit, 1))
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
		var kind, answers, guestEmails, coHosts string
		if err := rows.Scan(&v.Seq, &v.ID, &v.Event, &v.Host, &v.Start, &v.End, &v.Status, &kind, &v.Location, &v.Guest, &v.Name, &v.Email, &answers, &guestEmails, &coHosts); err != nil {
			h.writeError(w, 500, "booking projection failed")
			return
		}
		if !knownRavenHosts(q.Host, agreed, v.Host, coHosts) {
			h.writeError(w, 422, "review host assignment")
			return
		}
		v.CoHosts = json.RawMessage(coHosts)
		// An older booking can still hold a Zoom link with host controls.
		v.Location = zoom.GuestLocation(kind, v.Location)
		v.Answers = json.RawMessage(answers)
		v.GuestEmails = json.RawMessage(guestEmails)
		items = append(items, v)
	}
	if rows.Err() != nil {
		h.writeError(w, 500, "booking query interrupted")
		return
	}
	if err := tx.Commit(); err != nil {
		h.writeError(w, 500, "booking query interrupted")
		return
	}
	h.writeJSON(w, 200, map[string]any{"published": published, "items": items, "more": more, "active": active, "guest_origin": origin, "max_guests": maxGuests, "team": team, "page_hosts": agreed, "rr_strategy": strategy})
}
