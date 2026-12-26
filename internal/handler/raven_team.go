package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
)

const maxRavenTeam = 50

// ravenTeam is sent for a shared page. Without it, a page has one fixed host.
// Hosts and Known are only needed to share the page. A sync uses the people
// already agreed.
type ravenTeam struct {
	Routing string   `json:"routing"`
	Hosts   []string `json:"hosts"`
	// Known lists people Raven has recorded before. They may have left, but
	// Raven can still place their bookings.
	Known []string `json:"known"`
}

func (t *ravenTeam) valid(publish bool) bool {
	if t.Routing != "round_robin" && t.Routing != "collective" || len(t.Hosts) > maxRavenTeam || publish && len(t.Hosts) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range t.Hosts {
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

type ravenHost struct {
	ID       string `json:"id"`
	Priority int    `json:"priority"`
}

// ravenTeamHosts returns the people a guest can currently be booked with, in
// rotation order. ok is false when a role would not carry over to Raven, such
// as an optional host or someone who joins every round-robin meeting.
func ravenTeamHosts(ctx context.Context, tx *sql.Tx, eventID, mode string) (hosts []ravenHost, ok bool, err error) {
	want := "required"
	if mode == "round_robin" {
		want = "rotation"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT h.user_id,h.priority,CASE WHEN e.routing_mode='priority' AND h.role='required' THEN 'rotation' ELSE h.role END
		FROM event_type_hosts h JOIN event_types e ON e.id=h.event_type_id JOIN users u ON u.id=h.user_id
		WHERE h.event_type_id=? AND u.archived_at IS NULL AND u.id NOT IN `+ravenServiceUserIDs+`
		ORDER BY h.priority,h.user_id`, eventID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	ok = true
	hosts = []ravenHost{}
	for rows.Next() {
		var h ravenHost
		var role string
		if err := rows.Scan(&h.ID, &h.Priority, &role); err != nil {
			return nil, false, err
		}
		ok = ok && role == want
		hosts = append(hosts, h)
	}
	return hosts, ok && len(hosts) > 0, rows.Err()
}

// pinRavenTeam records who may take bookings on a published page. A page that
// is already live accepts new people before they join the event, so Raven can
// place their first booking.
//
// It reports false when someone is archived, so the page is not confirmed.
func pinRavenTeam(ctx context.Context, tx *sql.Tx, eventID string, hosts []string) (bool, error) {
	complete := true
	for _, id := range hosts {
		res, err := tx.ExecContext(ctx, `INSERT INTO raven_page_hosts(event_type_id,host_id)
			SELECT ?,id FROM users WHERE id=? AND archived_at IS NULL AND id NOT IN `+ravenServiceUserIDs+`
			ON CONFLICT(event_type_id,host_id) DO UPDATE SET offered=1`, eventID, id)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		complete = complete && n == 1
	}
	return complete, nil
}

// startRavenTeam clears the previous team before a confirmed one is pinned, so
// nobody dropped from it can return without Raven agreeing again. It also
// restores people Raven recorded earlier, whose bookings must still sync.
func startRavenTeam(ctx context.Context, tx *sql.Tx, eventID string, known []string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE raven_page_hosts SET offered=0 WHERE event_type_id=?`, eventID); err != nil {
		return err
	}
	for _, id := range known {
		if _, err := tx.ExecContext(ctx, `INSERT INTO raven_page_hosts(event_type_id,host_id,offered)
			SELECT ?,id,0 FROM users WHERE id=? AND id NOT IN `+ravenServiceUserIDs+`
			ON CONFLICT(event_type_id,host_id) DO NOTHING`, eventID, id); err != nil {
			return err
		}
	}
	return nil
}

// ravenOwnerAgreed reports whether the event's owner is, or was, on the team.
// Anyone else could change a client's page without being part of it.
func ravenOwnerAgreed(ctx context.Context, tx *sql.Tx, eventID, owner string, team *ravenTeam) (bool, error) {
	if slices.Contains(team.Hosts, owner) || slices.Contains(team.Known, owner) {
		return true, nil
	}
	pinned, err := ravenPageHosts(ctx, tx, eventID)
	return slices.Contains(pinned, owner), err
}

// ravenPageHosts returns everyone agreed for a team page, past and present.
func ravenPageHosts(ctx context.Context, tx *sql.Tx, eventID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT host_id FROM raven_page_hosts WHERE event_type_id=? ORDER BY host_id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// foreignRavenHost reports whether an earlier booking belongs to someone the
// page would not cover. Raven has no calendar to place that booking on.
func foreignRavenHost(ctx context.Context, tx *sql.Tx, eventID, owner string, team *ravenTeam) (bool, error) {
	if team == nil {
		var foreign bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bookings WHERE event_type_id=? AND host_id<>?)`, eventID, owner).Scan(&foreign)
		return foreign, err
	}
	// People who left a live team keep the bookings they already have.
	rows, err := tx.QueryContext(ctx, `SELECT host_id FROM bookings WHERE event_type_id=?1
		UNION SELECT s.user_id FROM booking_hosts s JOIN bookings b ON b.id=s.booking_id WHERE b.event_type_id=?1
		EXCEPT SELECT host_id FROM raven_page_hosts WHERE event_type_id=?1`, eventID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		if !slices.Contains(team.Hosts, id) && !slices.Contains(team.Known, id) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// knownRavenHosts checks everyone attending against the people agreed for the
// page. agreed is nil for a fixed page, which has only its owner.
func knownRavenHosts(owner string, agreed []string, host, coHosts string) bool {
	if agreed == nil {
		return host == owner
	}
	var others []string
	if json.Unmarshal([]byte(coHosts), &others) != nil {
		return false
	}
	for _, id := range append(others, host) {
		if !slices.Contains(agreed, id) {
			return false
		}
	}
	return true
}

// ravenTeamAllows reports whether the latest agreed team has these hosts in
// these roles. isTeam is false for fixed and unpublished events.
func ravenTeamAllows(ctx context.Context, tx *sql.Tx, eventID string, roles map[string]string) (isTeam, allowed bool, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.host_id,CASE e.routing_mode WHEN 'collective' THEN 'required' ELSE 'rotation' END,e.routing_mode,p.offered
		FROM raven_page_hosts p JOIN event_types e ON e.id=p.event_type_id WHERE p.event_type_id=?`, eventID)
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	matched := 0
	for rows.Next() {
		var id, want, mode string
		var offered bool
		if err := rows.Scan(&id, &want, &mode, &offered); err != nil {
			return false, false, err
		}
		isTeam = true
		if role, ok := roles[id]; ok && offered && (role == want || mode == "priority" && role == "required") {
			matched++
		}
	}
	return isTeam, matched == len(roles), rows.Err()
}
