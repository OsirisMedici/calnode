package booking

import (
	"context"
	"database/sql"
	"fmt"
)

// HostCleanupPending reports whether a replaced host's old calendar event can
// still be deleted. If its account is no longer connected, no retry can reach
// it, so the job is dropped and the event stays on that calendar. An empty
// bookingID covers every booking the host left.
func HostCleanupPending(ctx context.Context, tx *sql.Tx, bookingID, userID string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT r.id, r.booking_id, r.event_id, EXISTS (
			SELECT 1 FROM calendar_connections c
			LEFT JOIN booking_calendar_targets t ON t.booking_id=r.booking_id AND t.user_id=r.user_id AND t.event_id=r.event_id
			WHERE c.user_id=r.user_id AND (r.provider='' OR c.provider=r.provider)
			  AND (t.account_email IS NULL OR COALESCE(c.account_email,'')=t.account_email))
		FROM retired_host_events r WHERE r.user_id=?1 AND (?2='' OR r.booking_id=?2)`, userID, bookingID)
	if err != nil {
		return false, fmt.Errorf("booking: host cleanup: %w", err)
	}
	type retired struct {
		id             int64
		booking, event string
	}
	var lost []retired
	pending := false
	for rows.Next() {
		var r retired
		var reachable bool
		if err := rows.Scan(&r.id, &r.booking, &r.event, &reachable); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("booking: host cleanup: %w", err)
		}
		if reachable {
			pending = true
		} else {
			lost = append(lost, r)
		}
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, r := range lost {
		if err := DropHostCleanup(ctx, tx, r.id, r.booking, userID, r.event); err != nil {
			return false, err
		}
	}
	return pending, nil
}

// DropHostCleanup forgets an event that will not be deleted, including the
// account it was pinned to, so the host can be given a new event later.
func DropHostCleanup(ctx context.Context, tx *sql.Tx, id int64, bookingID, userID, eventID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM booking_calendar_targets WHERE booking_id=? AND user_id=? AND event_id=?
		AND NOT EXISTS (SELECT 1 FROM booking_hosts bh WHERE bh.booking_id=booking_calendar_targets.booking_id AND bh.user_id=booking_calendar_targets.user_id)`,
		bookingID, userID, eventID); err != nil {
		return fmt.Errorf("booking: drop retired target: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM retired_host_events WHERE id=?`, id); err != nil {
		return fmt.Errorf("booking: drop host cleanup: %w", err)
	}
	return nil
}
