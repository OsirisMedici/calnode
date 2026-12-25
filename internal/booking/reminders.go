package booking

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/uid"
)

// ScheduleReminders only queues reminders for the current time. Paid
// bookings call this after payment has been received.
func (s *Service) ScheduleReminders(ctx context.Context, etID, bookingID string, start time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := scheduleReminders(ctx, tx, etID, bookingID, start); err != nil {
		return err
	}
	return tx.Commit()
}

// A move retires pending jobs and queues their replacements before commit.
func scheduleReminders(ctx context.Context, tx *sql.Tx, etID, bookingID string, newStart time.Time) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT hours_before FROM event_type_reminders WHERE event_type_id = ? ORDER BY hours_before DESC`, etID)
	if err != nil {
		return fmt.Errorf("replace reminder jobs: load reminders: %w", err)
	}
	defer rows.Close()
	var hours []int
	for rows.Next() {
		var hb int
		if err := rows.Scan(&hb); err != nil {
			return fmt.Errorf("replace reminder jobs: scan: %w", err)
		}
		hours = append(hours, hb)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(hours) == 0 {
		hours = []int{24}
	}

	var start string
	err = tx.QueryRowContext(ctx, "SELECT start_at FROM bookings WHERE id=? AND event_type_id=? AND status='confirmed'", bookingID, etID).Scan(&start)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := time.Parse(time.RFC3339Nano, start)
	if err != nil {
		return err
	}
	if !current.Equal(newStart) {
		return nil
	}
	// The booking trigger retires earlier pending jobs. The live payload
	// index deduplicates callbacks for this slot, even during a retry.
	now := time.Now().UTC()
	for _, hb := range hours {
		runAt := newStart.UTC().Add(-time.Duration(hb) * time.Hour)
		if runAt.Before(now) {
			runAt = now
		}
		payload, err := json.Marshal(map[string]any{"booking_id": bookingID, "hours_before": hb, "start_at": start})
		if err != nil {
			return fmt.Errorf("replace reminder jobs: marshal payload: %w", err)
		}
		// One independent retry per additional recipient. Superseded jobs
		// cannot send after a move because delivery checks the revision.
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO jobs(id,type,payload,run_at)
			SELECT lower(hex(randomblob(16))),'guest.invite',
			    json_object('attendee_id',g.attendee_id,'revision',g.revision,'hours_before',?),?
			FROM booking_attendees a JOIN guest_invites g ON g.attendee_id=a.id
			WHERE a.booking_id=? AND a.is_organizer=0`, hb, runAt.Format(time.RFC3339), bookingID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
			VALUES (?, 'reminder.send', ?, ?, 'pending', 0, 3)`,
			uid.New(), string(payload), runAt.Format(time.RFC3339)); err != nil {
			return fmt.Errorf("replace reminder jobs: insert: %w", err)
		}
	}
	return nil
}
