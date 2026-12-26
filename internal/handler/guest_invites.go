package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/worker"
	"github.com/calnode/calnode/internal/zoom"
)

// Guest invitations share the ordinary calendar UID and organizer but are
// delivered individually. Never copy a booker's management link, answer,
// phone number or cancellation reason into another attendee's message.
func (h *Handler) JobGuestInvitation(parent context.Context, payload string) error {
	var job struct {
		ID       string `json:"attendee_id"`
		Revision int    `json:"revision"`
		Reminder int    `json:"hours_before"`
	}
	if err := json.Unmarshal([]byte(payload), &job); err != nil || job.ID == "" || job.Revision <= 0 {
		return errors.New("invalid guest invitation job")
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	var d mailer.BookingData
	var delivered int
	var linkless bool
	var changed string
	var prevStart, prevEnd, start, end, state, locale, kind, rsvp string
	var reminders bool
	err := h.db.QueryRowContext(ctx, `
  SELECT g.linkless,b.updated_at,g.delivered,g.last_start,g.last_end,a.email,a.iana_timezone,a.locale,a.rsvp_status,
   b.id,b.event_type_id,b.status,b.start_at,b.end_at,coalesce(b.location_type,''),coalesce(b.location_value,''),
   e.name,e.slug,u.name,coalesce(u.notify_reminder,1)
  FROM guest_invites g JOIN booking_attendees a ON a.id=g.attendee_id AND a.is_organizer=0
  JOIN bookings b ON b.id=a.booking_id AND b.invite_delivery='calnode'
  JOIN event_types e ON e.id=b.event_type_id JOIN users u ON u.id=b.host_id
  WHERE g.attendee_id=? AND g.revision=?`, job.ID, job.Revision).Scan(
		&linkless, &changed, &delivered, &prevStart, &prevEnd, &d.OrganizerEmail, &d.OrganizerTimezone, &locale, &rsvp,
		&d.BookingID, &d.EventTypeID, &state, &start, &end, &kind, &d.LocationValue, &d.EventTypeName, &d.EventTypeSlug, &d.HostName, &reminders)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Reminder > 0 {
		if !reminders || state != "confirmed" || rsvp == "declined" {
			return nil
		}
	} else if delivered >= job.Revision || (state == "cancelled" && delivered == 0) {
		return nil
	}
	if d.StartAt, err = time.Parse(time.RFC3339Nano, start); err != nil {
		return err
	}
	if d.EndAt, err = time.Parse(time.RFC3339Nano, end); err != nil {
		return err
	}
	if state != "cancelled" && (state != "confirmed" || !d.StartAt.After(time.Now())) {
		return nil
	}
	link := d.LocationValue
	if state == "cancelled" || kind == "phone" {
		d.LocationValue = ""
	} else if onlineMeetingLocation(kind) || kind == "zoom" {
		if !safeGuestConference(kind, d.LocationValue) {
			// The booker already has a confirmation without a link. Give the
			// provider a moment, then tell the guest too. A guest who has been
			// told waits for the follow-up instead of a repeat.
			told := linkless && prevStart == start && prevEnd == end && job.Reminder == 0
			if told || !guestLinkOverdue(changed, d.StartAt) {
				return worker.ErrGuestLinkPending
			}
			d.LocationValue = ""
		}
	}
	if job.Reminder > 0 && delivered != job.Revision {
		return errors.New("guest invite is still pending")
	}
	if !h.inviteSenderReady(ctx) {
		return errors.New("guest invitation sender unavailable")
	}
	d.Locale = i18n.Get(locale)
	d.OrganizerName = d.Locale.T("guest_name")
	d.LocationValue = zoom.GuestLocation(kind, d.LocationValue)
	d.HideManageLink = true
	d.ICSSequence = job.Revision
	d.BaseURL = h.publicURL()
	h.applyBranding(ctx, &d)
	d.HideHostInInvite = true
	d.AttachICS = job.Reminder == 0
	d.InviteOrganizerName, d.InviteOrganizerEmail = h.bookingInviteOrganizer(ctx, d.BookingID)
	if d.InviteOrganizerEmail == "" {
		return errors.New("guest invitation organizer unavailable")
	}
	// Reload the revision just before sending. A newer slot owns its own job.
	var current bool
	if err = h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM guest_invites WHERE attendee_id=? AND revision=? AND delivered=?)`, job.ID, job.Revision, delivered).Scan(&current); err != nil || !current {
		return err
	}
	switch {
	case job.Reminder > 0:
		err = mailer.SendReminder(ctx, h.mailer, d)
	case state == "cancelled":
		err = mailer.SendCancellationToAttendee(ctx, h.mailer, d)
	case delivered == 0, prevStart == start && prevEnd == end:
		// The second case carries a link that arrived after the first message.
		err = mailer.SendConfirmationToAttendee(ctx, h.mailer, d)
	default:
		if d.PreviousStartAt, err = time.Parse(time.RFC3339Nano, prevStart); err != nil {
			return err
		}
		if d.PreviousEndAt, err = time.Parse(time.RFC3339Nano, prevEnd); err != nil {
			return err
		}
		err = mailer.SendRescheduleToAttendee(ctx, h.mailer, d)
	}
	if err != nil {
		return errors.New("guest mail delivery failed")
	}
	if job.Reminder > 0 {
		return nil
	}
	// Preserve what actually reached this attendee, even on a concurrent move.
	missing := state == "confirmed" && d.LocationValue == "" && (onlineMeetingLocation(kind) || kind == "zoom")
	save := context.WithoutCancel(ctx)
	if _, err = h.db.ExecContext(save, `UPDATE guest_invites SET delivered=?,last_start=?,last_end=?,linkless=? WHERE attendee_id=? AND delivered<?`,
		job.Revision, start, end, missing, job.ID, job.Revision); err != nil || !missing {
		return err
	}
	// The link can be saved while the message is being sent, before the
	// trigger could see that this guest needs it.
	_, err = h.db.ExecContext(save, `UPDATE guest_invites SET revision=revision+1 WHERE attendee_id=? AND linkless=1 AND delivered=revision
		AND EXISTS (SELECT 1 FROM booking_attendees a JOIN bookings b ON b.id=a.booking_id
			WHERE a.id=guest_invites.attendee_id AND b.status='confirmed' AND COALESCE(b.location_value,'')<>?)`, job.ID, link)
	return err
}

const guestLinkWait = 10 * time.Minute

func guestLinkOverdue(changed string, start time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, changed)
	return err != nil || time.Since(at) >= guestLinkWait || time.Until(start) < 2*guestLinkWait
}

// Only the saved attendee link belongs on a receipt or in an invitation.
// A Zoom start URL can grant host privileges.
func safeGuestConference(kind, link string) bool {
	u, err := url.Parse(link)
	if err != nil || u.User != nil || len(u.Path) <= 1 || u.Scheme != "https" {
		return false
	}
	if onlineMeetingLocation(kind) {
		return validMeetingLink(kind, link)
	}
	return kind == "zoom" && validVideoURL(kind, link)
}
