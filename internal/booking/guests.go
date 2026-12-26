package booking

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/calnode/calnode/internal/uid"
)

var ErrGuestList = errors.New("invalid or disabled additional guest list")

// Validate inside the reservation transaction. A settings edit, a concurrent
// invitation or a duplicate address must never leave a partial booking.
func insertGuests(ctx context.Context, tx *sql.Tx, p CreateParams, bookingID, zone, locale string) error {
	if len(p.GuestEmails) == 0 {
		return nil
	}
	if !p.GuestPage || p.InviteDelivery != InviteByCalnode || len(p.GuestEmails) > 10 {
		return ErrGuestList
	}
	var limit int
	if err := tx.QueryRowContext(ctx, `SELECT max_guests FROM event_types WHERE id=? AND is_active=1 AND is_public=1`, p.EventTypeID).Scan(&limit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrGuestList
		}
		return err
	}
	if len(p.GuestEmails) > limit {
		return ErrGuestList
	}
	seen := map[string]bool{strings.ToLower(p.Organizer.Email): true}
	since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	for _, raw := range p.GuestEmails {
		email := strings.TrimSpace(raw)
		a, err := mail.ParseAddress(email)
		key := strings.ToLower(email)
		if err != nil || len(email) > 254 || a.Address != email || seen[key] || strings.ContainsAny(email, "<>\" \t\r\n") {
			return ErrGuestList
		}
		seen[key] = true
		var host bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM booking_hosts h JOIN users u ON u.id=h.user_id
      WHERE h.booking_id=? AND u.email=? COLLATE NOCASE)`, bookingID, email).Scan(&host); err != nil {
			return err
		}
		if host {
			// Already invited as the host. Refusing the address would tell an
			// anonymous visitor that it belongs to one.
			continue
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM booking_attendees a JOIN bookings b ON b.id=a.booking_id
   WHERE a.email=? COLLATE NOCASE AND b.created_at>?`, email, since).Scan(&count); err != nil {
			return err
		}
		if p.MaxBookingsPerHour > 0 && count >= p.MaxBookingsPerHour {
			return ErrEmailThrottled
		}
		id := uid.New()
		if _, err := tx.ExecContext(ctx, `INSERT INTO booking_attendees(id,booking_id,name,email,iana_timezone,is_organizer,locale)
   VALUES(?,?,'',?,?,0,?)`, id, bookingID, email, zone, locale); err != nil {
			return fmt.Errorf("booking: add guest: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO guest_invites(attendee_id) VALUES(?)`, id); err != nil {
			return fmt.Errorf("booking: queue invitation: %w", err)
		}
	}
	return nil
}
