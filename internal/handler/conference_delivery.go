package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/worker"
)

// Keep the original Unix-time sequence convention, but make an invitation
// that follows an immediate link recovery strictly newer than the update.
func (h *Handler) inviteSequence(ctx context.Context, b *booking.Booking) int {
	var seq int
	if err := h.db.QueryRowContext(ctx, `SELECT invite_sequence FROM bookings WHERE id=? AND updated_at=?`,
		b.ID, b.UpdatedAt.UTC().Format(time.RFC3339Nano)).Scan(&seq); err != nil {
		return int(b.UpdatedAt.Unix())
	}
	return max(seq, int(b.UpdatedAt.Unix()))
}

// Called only after a successful attendee send. Calendar-owned invites are
// updated on the calendar itself. Never infer delivery from a booking alone.
func (h *Handler) awaitConference(parent context.Context, b *booking.Booking, d mailer.BookingData) {
	if !d.AttachICS || d.LocationValue != "" || !h.isEmailEnabled() || (!onlineMeetingLocation(d.LocationType) && d.LocationType != "zoom") {
		return
	}
	organizer := d.HostEmail
	if d.HideHostInInvite {
		organizer = d.InviteOrganizerEmail
	}
	if organizer == "" || d.OrganizerEmail == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	_, err := h.db.ExecContext(ctx, `
        INSERT INTO booking_link_mail(booking_id,attendee_id,revision,host_id,organizer,mode)
        SELECT b.id,a.id,b.updated_at,b.host_id,?,b.invite_delivery
        FROM bookings b JOIN booking_attendees a ON a.booking_id=b.id AND a.is_organizer=1
        WHERE b.id=? AND b.host_id=? AND b.updated_at=? AND b.status='confirmed'
          AND b.invite_delivery IN ('calnode','calendar') AND b.location_type=? AND a.email=? COLLATE NOCASE
        ON CONFLICT(booking_id) DO NOTHING`, organizer, b.ID, b.HostID, b.UpdatedAt.UTC().Format(time.RFC3339Nano), d.LocationType, d.OrganizerEmail)
	if err != nil {
		h.logger.Error("record pending conference invitation", "booking_id", b.ID)
	}
}

// A pinned, successfully adopted conference is the only source of a late link.
// An old unsafe URL, a replaced link or an unresolved Zoom move cannot be sent.
func (h *Handler) conferenceReady(ctx context.Context, b *booking.Booking) (bool, error) {
	if b.Status != "confirmed" || !b.StartAt.After(time.Now()) || (b.PaymentStatus != "none" && b.PaymentStatus != "paid") || !safeGuestConference(b.LocationType, b.LocationValue) {
		return false, nil
	}
	var path string
	if b.LocationType == "zoom" {
		u, err := url.Parse(b.LocationValue)
		if err != nil {
			return false, nil
		}
		path = u.Path
	}
	var ready, waiting bool
	err := h.db.QueryRowContext(ctx, `
        SELECT CASE b.location_type WHEN 'zoom' THEN EXISTS(
          SELECT 1 FROM zoom_booking_sync z WHERE z.booking_id=b.id AND z.owner_id=b.host_id
            AND z.recovery_proof<>'' AND b.zoom_meeting_id<>'' AND z.pending=0
            AND ?='/j/'||b.zoom_meeting_id
        ) ELSE EXISTS(
          SELECT 1 FROM booking_calendar_targets t JOIN booking_hosts bh
            ON bh.booking_id=t.booking_id AND bh.user_id=t.user_id
          WHERE t.booking_id=b.id AND t.user_id=b.host_id AND bh.is_primary=1
            AND t.add_meet=1 AND t.event_id=bh.external_event_id AND t.provider=bh.external_provider
            AND t.calendar_id=COALESCE(bh.external_calendar_id,'') AND t.account_email<>''
            AND EXISTS(SELECT 1 FROM calendar_connections c WHERE c.user_id=t.user_id
              AND c.provider=t.provider AND c.account_email=t.account_email)
            AND ((b.location_type='google_meet' AND t.provider='google') OR (b.location_type='teams' AND t.provider='microsoft'))
        ) END, EXISTS(SELECT 1 FROM zoom_booking_sync z WHERE z.booking_id=b.id AND z.pending>0)
          OR (b.location_type IN ('google_meet','teams') AND EXISTS(
              SELECT 1 FROM booking_hosts bh WHERE bh.booking_id=b.id AND bh.user_id=b.host_id AND bh.needs_sync=1))
        FROM bookings b WHERE b.id=? AND b.status='confirmed' AND b.link_revision=1 AND b.host_id=?
          AND b.updated_at=? AND b.location_type=? AND b.location_value=?`, path, b.ID, b.HostID, b.UpdatedAt.UTC().Format(time.RFC3339Nano), b.LocationType, b.LocationValue).Scan(&ready, &waiting)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && waiting {
		return false, worker.ErrGuestLinkPending
	}
	return ready, err
}

// JobConferenceInvite updates only the same booker's existing calendar entry.
// The durable claim survives a process exit after SMTP accepted the message.
func (h *Handler) JobConferenceInvite(parent context.Context, payload string) error {
	var job struct {
		ID       string `json:"booking_id"`
		Revision string `json:"revision"`
	}
	if json.Unmarshal([]byte(payload), &job) != nil || job.ID == "" || job.Revision == "" {
		return errors.New("invalid conference invitation job")
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	b, err := h.bookingSvc.Get(ctx, job.ID)
	if errors.Is(err, booking.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if b.UpdatedAt.UTC().Format(time.RFC3339Nano) != job.Revision {
		return nil
	}
	if ok, err := h.conferenceReady(ctx, b); err != nil || !ok {
		return err
	}
	d, err := h.loadCancellationData(ctx, b)
	if err != nil {
		return err
	}
	if !h.isEmailEnabled() {
		return errors.New("conference invitation sender unavailable")
	}
	d.BaseURL = h.publicURL()
	d.HideManageLink = true
	h.applyBranding(ctx, &d)
	h.applyInviteDelivery(ctx, &d, b.InviteDelivery, b.HostID)
	if !d.AttachICS || d.OrganizerEmail == "" {
		return nil
	}
	organizer := d.HostEmail
	if d.HideHostInInvite {
		organizer = d.InviteOrganizerEmail
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.ExecContext(ctx, `UPDATE booking_link_mail SET state='sending'
          WHERE booking_id=? AND revision=? AND state='waiting' AND host_id=? AND mode=? AND organizer=?
          AND EXISTS (SELECT 1 FROM booking_attendees a WHERE a.id=booking_link_mail.attendee_id
            AND a.booking_id=booking_link_mail.booking_id AND a.is_organizer=1 AND a.email=? AND COALESCE(a.rsvp_status,'')<>'declined')
          AND NOT (mode='calendar' AND EXISTS (SELECT 1 FROM booking_calendar_targets t
            WHERE t.booking_id=booking_link_mail.booking_id AND t.user_id=booking_link_mail.host_id AND t.provider IN ('google','microsoft')))`,
		b.ID, job.Revision, b.HostID, b.InviteDelivery, organizer, d.OrganizerEmail)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		// If SMTP acceptance was ambiguous at process exit, alert the operator
		// instead of repeating an invitation that may already have arrived.
		var uncertain bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM booking_link_mail
			WHERE booking_id=? AND revision=? AND state='sending')`, b.ID, job.Revision).Scan(&uncertain); err != nil {
			return err
		}
		if uncertain {
			return errors.New("conference invitation delivery uncertain, check mail transport")
		}
		return nil
	}
	err = tx.QueryRowContext(ctx, `UPDATE bookings SET invite_sequence=MAX(invite_sequence,unixepoch(updated_at))+1
          WHERE id=? AND host_id=? AND updated_at=? AND status='confirmed' AND location_value=? AND link_revision=1
            AND invite_delivery=? AND payment_status IN ('none','paid') AND (invite_delivery<>'calnode' OR invite_organizer=?)
          RETURNING invite_sequence`, b.ID, b.HostID, job.Revision, b.LocationValue, b.InviteDelivery, organizer).Scan(&d.ICSSequence)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	sendErr := mailer.SendConfirmationToAttendee(ctx, h.mailer, d)
	state := "sent"
	if sendErr != nil {
		state = "waiting"
	}
	release, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if _, err := h.db.ExecContext(release, `UPDATE booking_link_mail SET state=? WHERE booking_id=? AND revision=? AND state='sending'`, state, b.ID, job.Revision); err != nil {
		return err
	}
	if sendErr != nil {
		return errors.New("conference invitation delivery failed")
	}
	return nil
}

// A provider event has a separate durable pending bit per assigned host.
// Primary Meet/Teams events already own the native conference. Only Zoom
// events and secondary calendar copies require a location-only patch.
func (h *Handler) reconcileConferenceLocations(ctx context.Context, gc *calendar.Service) {
	rows, err := h.db.QueryContext(ctx, `SELECT bh.booking_id,bh.user_id,bh.is_primary,a.email FROM booking_hosts bh
 JOIN bookings b ON b.id=bh.booking_id JOIN booking_attendees a ON a.booking_id=b.id AND a.is_organizer=1
 WHERE bh.link_pending=1 AND bh.needs_sync=0 AND b.status='confirmed' AND b.link_revision=1 AND b.start_at>?
 ORDER BY b.start_at`, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		h.logger.Error("load pending calendar locations", "error", err)
		return
	}
	type item struct {
		id, user string
		primary  bool
		email    string
	}
	var work []item
	for rows.Next() {
		var m item
		if err := rows.Scan(&m.id, &m.user, &m.primary, &m.email); err != nil {
			h.logger.Error("read pending calendar location", "error", err)
			continue
		}
		work = append(work, m)
	}
	rows.Close() // #nosec G104 -- errors checked below
	if err := rows.Err(); err != nil {
		h.logger.Error("scan pending calendar locations", "error", err)
		return
	}
	for _, m := range work {
		if ctx.Err() != nil {
			return
		}
		b, err := h.bookingSvc.Get(ctx, m.id)
		if err != nil {
			continue
		}
		if ok, err := h.conferenceReady(ctx, b); !ok || err != nil {
			continue
		}
		if err := gc.FillBookingLocation(ctx, m.user, b.HostID, b.UpdatedAt.UTC().Format(time.RFC3339Nano), calendar.CreateEventParams{
			BookingID: b.ID, Location: b.LocationValue, Start: b.StartAt, End: b.EndAt, OrganizerEmail: calendarInvitee(b.InviteDelivery, m.email, m.primary),
		}); err != nil {
			h.logger.Warn("pending calendar location", "booking_id", b.ID, "host", m.user)
		}
	}
}
