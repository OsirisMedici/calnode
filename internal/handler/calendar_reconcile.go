package handler

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/zoom"
)

// calReconcileInterval is how often the reconciler sweeps for divergence between
// booking state and Google Calendar. Failed inline ops also nudge it to run sooner.
const calReconcileInterval = 2 * time.Minute

// StartCalendarReconciler launches the calendar reconciler: a pass at startup,
// then on a ticker, plus whenever an inline calendar op fails (nudge). It heals
// divergence between booking state and the calendar — deleting events left behind
// by cancelled bookings, and creating events missing from upcoming confirmed
// bookings (e.g. when the original attempt failed due to a network blip). It
// stops when ctx is cancelled. Zoom and calendar clients are independent.
func (h *Handler) StartCalendarReconciler(ctx context.Context) {
	go func() {
		h.reconcileCalendar()
		ticker := time.NewTicker(calReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.reconcileCalendar()
			case <-h.calNudge:
				h.reconcileCalendar()
			}
		}
	}()
}

// nudgeCalendarReconcile asks the reconciler to run soon. Non-blocking and
// coalesced (a pending nudge is enough); safe to call from inline op goroutines.
func (h *Handler) nudgeCalendarReconcile() {
	select {
	case h.calNudge <- struct{}{}:
	default:
	}
}

func (h *Handler) reconcileCalendar() {
	if gc := h.getCal(); gc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		h.reconcileCancellations(ctx, gc)
		h.reconcileRetiredHostEvents(ctx, gc)
		h.reconcileCreations(ctx, gc)
		h.reconcileReschedules(ctx, gc)
		h.reconcileMeetingLinks(ctx, gc)
		h.reconcileConferenceLocations(ctx, gc)
	}
	if zc := h.getZoom(); zc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h.reconcileZoom(ctx, zc)
	}
}

// A booking may move while the provider is processing a create or update.
// Compare the time sent with the committed slot in the same statement that
// acknowledges the provider. A late response can then only mark work pending,
// never erase a newer move. Cancellation has its own recovery pass.
const calendarTimeDrift = `EXISTS (
    SELECT 1 FROM bookings b WHERE b.id=booking_hosts.booking_id AND b.status='confirmed'
    AND (julianday(b.start_at)<>julianday(?) OR julianday(b.end_at)<>julianday(?))
)`

func (h *Handler) saveHostEvent(ctx context.Context, bookingID, userID, eventID, calID, provider string, start, end time.Time) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	// A provider lookup proves the slot originally sent, which can differ
	// from the latest booking loaded by the current sweep. Clear the intent
	// only in the same commit that records a seat or a cleanup job.
	var originalStart, originalEnd string
	err = tx.QueryRowContext(ctx, `
        UPDATE booking_calendar_targets SET attempted_at=NULL
        WHERE booking_id=? AND user_id=? AND event_id=? AND provider=? AND calendar_id=?
          AND attempted_at IS NOT NULL
        RETURNING attempted_start,attempted_end`, bookingID, userID, eventID, provider, calID).Scan(&originalStart, &originalEnd)
	if err == nil {
		if start, err = time.Parse(time.RFC3339, originalStart); err != nil {
			return err
		}
		if end, err = time.Parse(time.RFC3339, originalEnd); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE booking_hosts SET external_event_id=?, external_calendar_id=?, external_provider=?,
            needs_sync=CASE WHEN external_event_id=? AND needs_sync=1 THEN 1 ELSE `+calendarTimeDrift+` END
		WHERE booking_id=? AND user_id=?`,
		eventID, calID, provider, eventID, start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano), bookingID, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 && eventID != "" {
		// A reassignment won the race with this provider response.
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO retired_host_events(booking_id,user_id,event_id,calendar_id,provider) VALUES(?,?,?,?,?)`, bookingID, userID, eventID, calID, provider); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (h *Handler) acknowledgeCalendarMove(ctx context.Context, bookingID, userID, eventID string, start, end time.Time) {
	if _, err := h.db.ExecContext(ctx, `
		UPDATE booking_hosts SET needs_sync=`+calendarTimeDrift+`
		WHERE booking_id=? AND user_id=? AND external_event_id=?`,
		start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano), bookingID, userID, eventID); err != nil {
		h.logger.Error("calendar: acknowledge move", "error", err, "booking_id", bookingID, "host", userID)
	}
}

// reconcileReschedules re-applies the calendar time for booking_hosts rows flagged
// needs_sync — i.e. an inline reschedule move (UpdateEvent) failed and the event is
// stranded at the old time. This is the time-drift counterpart to the presence/
// absence passes: drift can't be inferred from booking state, so it's signalled by
// the flag. Idempotent — re-applying the same time is a no-op on Google.
func (h *Handler) reconcileReschedules(ctx context.Context, gc *calendar.Service) {
	now := time.Now().UTC().Format(time.RFC3339)
	type drift struct {
		bookingID, userID, eventID, calendarID, provider, startStr, endStr string
	}
	// Read fully before acting — the single DB connection can't serve the inner
	// UpdateEvent/UPDATE while a cursor is open (would deadlock). Only upcoming
	// confirmed bookings matter; past ones need no calendar correction.
	var items []drift
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.booking_id, bh.user_id, bh.external_event_id, COALESCE(bh.external_calendar_id, ''), COALESCE(bh.external_provider, ''), b.start_at, b.end_at
		FROM booking_hosts bh JOIN bookings b ON b.id = bh.booking_id
		WHERE bh.needs_sync = 1 AND b.status = 'confirmed'
		  AND COALESCE(bh.external_event_id, '') != '' AND b.end_at > ?`, now)
	if err != nil {
		h.logger.Error("reconcile: query drifted events", "error", err)
		return
	}
	for rows.Next() {
		var d drift
		if err := rows.Scan(&d.bookingID, &d.userID, &d.eventID, &d.calendarID, &d.provider, &d.startStr, &d.endStr); err == nil {
			items = append(items, d)
		}
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, d := range items {
		start, err1 := time.Parse(time.RFC3339Nano, d.startStr)
		end, err2 := time.Parse(time.RFC3339Nano, d.endStr)
		if err1 != nil || err2 != nil {
			// Corrupt row: the stored times will never parse, so retrying every
			// sweep forever helps nothing. Quarantine it (clear the flag) with a
			// warning rather than spinning on it until the booking ends.
			h.logger.Warn("reconcile: unparseable booking times; clearing needs_sync",
				"booking_id", d.bookingID, "host", d.userID,
				"start", d.startStr, "end", d.endStr)
			if _, err := h.db.ExecContext(ctx,
				`UPDATE booking_hosts SET needs_sync = 0 WHERE booking_id = ? AND user_id = ?`,
				d.bookingID, d.userID); err != nil {
				h.logger.Error("reconcile: clear needs_sync", "error", err, "booking_id", d.bookingID)
			}
			continue
		}
		if err := gc.UpdateEvent(ctx, d.userID, d.calendarID, d.eventID, d.provider, start, end); err != nil {
			if !errors.Is(err, calendar.ErrEventUnreachable) {
				h.logger.Error("reconcile: re-apply event time", "error", err, "booking_id", d.bookingID, "host", d.userID)
				continue // leave the flag set; retry next sweep
			}
			// Nothing was sent, and the next sweep would re-read the same connections and
			// refuse the same way, so clear the flag rather than log this every sweep until
			// the booking ends. The event keeps its old time.
			h.logger.Warn("reconcile: not retrying an event no single account holds; it keeps its old time",
				"error", err, "booking_id", d.bookingID, "host", d.userID)
		}
		h.acknowledgeCalendarMove(ctx, d.bookingID, d.userID, d.eventID, start, end)
	}
}

// reconcileCancellations deletes calendar events still attached to cancelled
// bookings (the inline cancel never reached Google). On success the per-host
// event id is cleared so the row drops out of the next sweep.
func (h *Handler) reconcileCancellations(ctx context.Context, gc *calendar.Service) {
	h.recoverUnattachedEvents(ctx, gc)
	type orphan struct{ bookingID, userID, eventID, calendarID, provider string }
	// Read fully before acting — the single DB connection can't serve the inner
	// CancelEvent/UPDATE queries while a cursor is open (would deadlock).
	var orphans []orphan
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.booking_id, bh.user_id, bh.external_event_id, COALESCE(bh.external_calendar_id, ''), COALESCE(bh.external_provider, '')
		FROM booking_hosts bh JOIN bookings b ON b.id = bh.booking_id
		WHERE b.status = 'cancelled' AND COALESCE(bh.external_event_id, '') != ''`)
	if err != nil {
		h.logger.Error("reconcile: query orphaned events", "error", err)
		return
	}
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.bookingID, &o.userID, &o.eventID, &o.calendarID, &o.provider); err == nil {
			orphans = append(orphans, o)
		}
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, o := range orphans {
		if err := gc.CancelEvent(ctx, o.userID, o.calendarID, o.eventID, o.provider); err != nil {
			if !errors.Is(err, calendar.ErrEventUnreachable) {
				h.logger.Error("reconcile: cancel orphaned event", "error", err, "booking_id", o.bookingID, "host", o.userID)
				continue // leave the id in place; retry next sweep
			}
			// As for reschedules: no retry can succeed, and this query has no date bound, so
			// leaving the id would repeat the refusal every sweep forever. The event stays on
			// its calendar; its id is logged because clearing it drops the only copy. A CalDAV
			// id is a URL and could carry userinfo, so it is logged redacted, or not at all.
			eventForLog := ""
			if u, perr := url.Parse(o.eventID); perr == nil {
				eventForLog = u.Redacted()
			}
			h.logger.Warn("reconcile: not retrying the delete of an event no single account holds; it stays on its calendar",
				"error", err, "booking_id", o.bookingID, "host", o.userID, "event_id", eventForLog)
		} else if _, err := h.db.ExecContext(ctx,
			`UPDATE bookings SET external_event_id = NULL WHERE id = ? AND status = 'cancelled' AND external_event_id = ?`,
			o.bookingID, o.eventID); err != nil {
			h.logger.Error("reconcile: clear cancelled booking event id", "error", err, "booking_id", o.bookingID)
			continue
		}
		if _, err := h.db.ExecContext(ctx,
			`UPDATE booking_hosts SET external_event_id = NULL WHERE booking_id = ? AND user_id = ? AND external_event_id = ?`,
			o.bookingID, o.userID, o.eventID); err != nil {
			h.logger.Error("reconcile: clear orphaned event id", "error", err, "booking_id", o.bookingID)
		}
	}
}

// reconcileCreations creates calendar events missing from upcoming confirmed
// bookings — hosts who should have an event but don't (the inline create failed).
// Hosts without a destination calendar are skipped so we don't retry forever.
func (h *Handler) reconcileCreations(ctx context.Context, gc *calendar.Service) {
	nowT := time.Now().UTC()
	now := nowT.Format(time.RFC3339)
	// Grace period: skip very recent bookings so we don't race (and duplicate) an
	// inline CreateEvent that simply hasn't stored its id yet.
	cutoff := nowT.Add(-5 * time.Minute).Format(time.RFC3339)
	type missing struct {
		pinnedMeeting                                                             int // -1 when creation has not yet been attempted
		bookingID, userID, etName, orgName, orgEmail, orgLocale, startStr, endStr string
		locationType, bookingLoc, inviteMode                                      string
		isPrimary                                                                 bool
	}
	var items []missing
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.booking_id, bh.user_id, bh.is_primary, et.name, COALESCE(NULLIF(b.location_type, ''), et.location_type),
		       COALESCE(b.location_value, ''), b.invite_delivery,
		       COALESCE(o.name, ''), COALESCE(o.email, ''), COALESCE(o.locale, ''), b.start_at, b.end_at, COALESCE(t.add_meet,-1)
		FROM booking_hosts bh
		JOIN bookings b ON b.id = bh.booking_id
		JOIN event_types et ON et.id = b.event_type_id
		LEFT JOIN booking_attendees o ON o.booking_id = b.id AND o.is_organizer = 1
		LEFT JOIN booking_calendar_targets t ON t.booking_id = bh.booking_id AND t.user_id = bh.user_id
		WHERE b.status = 'confirmed' AND b.end_at > ? AND b.created_at < ?
		  AND COALESCE(bh.external_event_id, '') = ''
		ORDER BY bh.booking_id, bh.is_primary DESC`, now, cutoff)
	if err != nil {
		h.logger.Error("reconcile: query missing events", "error", err)
		return
	}
	for rows.Next() {
		var m missing
		var primary int
		if err := rows.Scan(&m.bookingID, &m.userID, &primary, &m.etName, &m.locationType,
			&m.bookingLoc, &m.inviteMode, &m.orgName, &m.orgEmail, &m.orgLocale, &m.startStr, &m.endStr, &m.pinnedMeeting); err == nil {
			m.isPrimary = primary != 0
			items = append(items, m)
		}
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, m := range items {
		if m.pinnedMeeting < 0 {
			has, err := gc.HasDestination(ctx, m.userID)
			if err != nil {
				h.logger.Error("reconcile: check destination", "error", err, "host", m.userID)
				continue
			}
			if !has {
				continue // host has no calendar to write to — nothing to heal
			}
		}
		start, err1 := time.Parse(time.RFC3339, m.startStr)
		end, err2 := time.Parse(time.RFC3339, m.endStr)
		if err1 != nil || err2 != nil {
			continue
		}
		// Online meeting (Meet/Teams): the primary's healed event mints the link only
		// when its connected provider natively matches the platform (Meet↔Google,
		// Teams↔Microsoft) and the booking has no link yet; otherwise keep the
		// existing/manual link via Location and never fabricate the wrong kind.
		autoGenMeet := m.pinnedMeeting == 1
		if m.pinnedMeeting < 0 && m.isPrimary && m.bookingLoc == "" && onlineMeetingLocation(m.locationType) {
			capable, perr := gc.CanAutoGenerate(ctx, m.userID, m.locationType)
			if perr != nil {
				h.logger.Error("reconcile: check meeting capability", "error", perr, "booking_id", m.bookingID)
				continue
			}
			autoGenMeet = capable
		}
		// Primary creation may have just set the meeting link after the
		// initial scan. Co-hosts must receive the same conference.
		if !m.isPrimary && m.bookingLoc == "" && onlineMeetingLocation(m.locationType) {
			if err := h.db.QueryRowContext(ctx,
				`SELECT COALESCE(location_value, '') FROM bookings WHERE id = ? AND status='confirmed'`,
				m.bookingID).Scan(&m.bookingLoc); err != nil {
				h.logger.Error("reconcile: read primary link", "error", err, "booking_id", m.bookingID)
				continue
			}
		}
		loc := i18n.Get(m.orgLocale) // nil (→ English) if empty/unrecognized; i18n.Locale.T handles nil safely
		eventID, link, calID, provider, err := gc.CreateEvent(ctx, m.userID, calendar.CreateEventParams{
			BookingID:      m.bookingID,
			Summary:        loc.Tf("calendar_event_summary", m.etName, m.orgName),
			Description:    loc.Tf("calendar_event_booking_id", m.bookingID),
			Location:       zoom.GuestLocation(m.locationType, m.bookingLoc),
			Start:          start,
			End:            end,
			OrganizerName:  m.orgName,
			OrganizerEmail: calendarInvitee(m.inviteMode, m.orgEmail, m.isPrimary),
			AddMeet:        autoGenMeet,
		})
		if err != nil {
			h.logger.Error("reconcile: create missing event", "error", err, "booking_id", m.bookingID, "host", m.userID)
			continue
		}
		if eventID == "" {
			continue
		}
		if err := h.saveHostEvent(ctx, m.bookingID, m.userID, eventID, calID, provider, start, end); err != nil {
			h.logger.Error("reconcile: save healed event id", "error", err, "booking_id", m.bookingID)
		}
		if m.isPrimary {
			if _, err := h.db.ExecContext(ctx,
				`UPDATE bookings SET external_event_id = ? WHERE id = ? AND host_id=? AND status='confirmed'`, eventID, m.bookingID, m.userID); err != nil {
				h.logger.Error("reconcile: save healed booking event id", "error", err, "booking_id", m.bookingID)
			}
			if autoGenMeet && providerMintsPlatform(m.locationType, provider) && validMeetingLink(m.locationType, link) {
				if _, err := h.db.ExecContext(ctx,
					`UPDATE bookings SET location_value = ? WHERE id = ? AND COALESCE(location_value,'')='' AND status='confirmed' AND host_id=?`, link, m.bookingID, m.userID); err != nil {
					h.logger.Error("reconcile: save healed meet link", "error", err, "booking_id", m.bookingID)
				}
			}
		}
	}
}

// A successful event insert can return before the conference is provisioned.
// Only poll events for which the primary host requested a conference. A manual
// link, cancellation, or host change during the read wins over the response.
func (h *Handler) reconcileMeetingLinks(ctx context.Context, gc *calendar.Service) {
	type missing struct{ booking, host, provider, event, platform, revision, account, destination string }
	rows, err := h.db.QueryContext(ctx, `
  SELECT b.id,b.host_id,t.provider,t.event_id,COALESCE(NULLIF(b.location_type,''),et.location_type),b.updated_at,t.account_email,t.calendar_id
  FROM bookings b JOIN event_types et ON et.id=b.event_type_id
  JOIN booking_calendar_targets t ON t.booking_id=b.id AND t.user_id=b.host_id
  JOIN booking_hosts bh ON bh.booking_id=b.id AND bh.user_id=b.host_id AND bh.is_primary=1
  WHERE t.add_meet=1 AND t.event_id=bh.external_event_id AND bh.needs_sync=0 AND b.status='confirmed'
    AND b.end_at>? AND COALESCE(b.location_value,'')='' ORDER BY b.start_at`, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		h.logger.Error("reconcile: list pending conferences", "error", err)
		return
	}
	var work []missing
	for rows.Next() {
		var m missing
		if err := rows.Scan(&m.booking, &m.host, &m.provider, &m.event, &m.platform, &m.revision, &m.account, &m.destination); err != nil {
			h.logger.Error("reconcile: read pending conference", "error", err)
			continue
		}
		if providerMintsPlatform(m.platform, m.provider) {
			work = append(work, m)
		}
	}
	rows.Close() // #nosec G104 -- iteration errors checked below
	if err := rows.Err(); err != nil {
		h.logger.Error("reconcile: pending conferences", "error", err)
		return
	}
	for _, m := range work {
		if ctx.Err() != nil {
			return
		}
		link, err := gc.MeetingLink(ctx, m.host, m.provider, m.event)
		if err != nil {
			h.logger.Warn("reconcile: conference unavailable", "booking_id", m.booking, "provider", m.provider)
			continue
		}
		if !safeGuestConference(m.platform, link) {
			continue
		}
		if _, err := h.db.ExecContext(ctx, `UPDATE bookings SET location_value=? WHERE id=? AND host_id=?
     AND status='confirmed' AND COALESCE(location_value,'')=''
     AND updated_at=? AND EXISTS(
       SELECT 1 FROM booking_hosts bh JOIN booking_calendar_targets t ON bh.booking_id=t.booking_id AND bh.user_id=t.user_id
       WHERE bh.booking_id=bookings.id AND bh.user_id=bookings.host_id AND bh.is_primary=1 AND bh.needs_sync=0
         AND bh.external_event_id=? AND bh.external_provider=? AND t.add_meet=1 AND t.event_id=bh.external_event_id
         AND t.provider=bh.external_provider AND t.account_email=? AND t.calendar_id=?)`, link, m.booking, m.host, m.revision, m.event, m.provider, m.account, m.destination); err != nil {
			h.logger.Error("reconcile: save pending conference", "booking_id", m.booking, "error", err)
		}
	}
}

// A create may have reached the provider even though its response was lost.
// Recover only proven events. The regular cancellation and retired-seat queues
// then own deletion and retry, including if this process crashes after lookup.
func (h *Handler) recoverUnattachedEvents(ctx context.Context, gc *calendar.Service) {
	rows, err := h.db.QueryContext(ctx, `
        SELECT t.booking_id,t.user_id,t.attempted_at,t.attempted_start,t.attempted_end
        FROM booking_calendar_targets t JOIN bookings b ON b.id=t.booking_id
        LEFT JOIN booking_hosts bh ON bh.booking_id=t.booking_id AND bh.user_id=t.user_id
        WHERE t.attempted_at IS NOT NULL AND COALESCE(bh.external_event_id,'')=''
          AND (b.status='cancelled' OR bh.user_id IS NULL)`)
	if err != nil {
		h.logger.Error("reconcile: list unacknowledged calendar creates", "error", err)
		return
	}
	type item struct{ booking, user, at, start, end string }
	var work []item
	for rows.Next() {
		var x item
		if err := rows.Scan(&x.booking, &x.user, &x.at, &x.start, &x.end); err != nil {
			h.logger.Error("reconcile: read unacknowledged calendar create", "error", err)
			continue
		}
		work = append(work, x)
	}
	rows.Close() // #nosec G104 -- check iteration error below
	if err := rows.Err(); err != nil {
		h.logger.Error("reconcile: scan calendar creates", "error", err)
		return
	}
	for _, x := range work {
		id, cal, provider, err := gc.RecoverPendingEvent(ctx, x.user, x.booking)
		if err != nil {
			h.logger.Warn("reconcile: unable to verify prior calendar create", "booking_id", x.booking, "host", x.user)
			continue
		}
		if id == "" {
			// Allow time for an in-flight create or an eventually consistent
			// provider. Forget only a definitely absent, unchanged attempt.
			at, err := time.Parse(time.RFC3339Nano, x.at)
			if err == nil && time.Since(at) > 5*time.Minute {
				if _, err := h.db.ExecContext(ctx, `DELETE FROM booking_calendar_targets
                    WHERE booking_id=? AND user_id=? AND attempted_at=? AND event_id IS NULL
                      AND NOT EXISTS (SELECT 1 FROM booking_hosts bh JOIN bookings b ON b.id=bh.booking_id
                        WHERE bh.booking_id=? AND bh.user_id=? AND b.status='confirmed')`,
					x.booking, x.user, x.at, x.booking, x.user); err != nil {
					h.logger.Error("reconcile: clear missing calendar event", "booking_id", x.booking, "error", err)
				}
			}
			continue
		}
		start, _ := time.Parse(time.RFC3339, x.start)
		end, _ := time.Parse(time.RFC3339, x.end)
		if err := h.saveHostEvent(ctx, x.booking, x.user, id, cal, provider, start, end); err != nil {
			h.logger.Error("reconcile: queue recovered calendar event", "booking_id", x.booking, "error", err)
		}
	}
}
