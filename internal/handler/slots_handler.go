package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
)

type slotJSON struct {
	Start   string   `json:"start"`
	End     string   `json:"end"`
	HostIDs []string `json:"host_ids,omitempty"`
}

// slotsResult is what computeSlots produces: the bookable slots, the host display map,
// and - only for surfaces that asked and event types that opted in - the starts a
// booking took away.
type slotsResult struct {
	Slots []slotJSON
	Taken []slotJSON
	Hosts map[string]map[string]string
	// ShowsTaken records whether Taken was computed at all, which is not the same
	// question as whether it is empty: an opted-in event type with a clear day has no
	// taken slots and must still render as one that greys them. Relying on the slice
	// being nil does not work, because converting an empty result yields an empty
	// non-nil slice.
	ShowsTaken bool
	// MinNoticeMinutes is the event type's minimum-notice policy; 0 = none.
	MinNoticeMinutes int
	// MinNoticeDates are the days (YYYY-MM-DD, in the requested timezone, so they match
	// the keys the booking surfaces group slots by) on which that policy removed at
	// least one start that was otherwise bookable. It is the only thing a surface needs
	// to decide whether to explain a thin or empty day, and it says nothing about which
	// times or which host - see slots.Result.NoticeGap.
	MinNoticeDates []string
	// Degraded reports that at least one host's external calendar could not be
	// checked, so the busy data behind these slots is incomplete. Booking stays
	// fail-closed (the recheck rejects), but the slots themselves are fail-open —
	// without this flag the page would offer times it cannot sell. Surfaces
	// render t('calendar_degraded_notice') when set.
	Degraded bool
	// Reconnect lists the hosts behind Degraded whose calendar sign-in expired.
	// Internal: only an authenticated caller may be told (see GetSlots).
	Reconnect []string
}

// Sentinel errors from computeSlots, so non-HTTP callers (the MCP tools) can map
// failures to their own protocol rather than to HTTP status codes.
var (
	errEventTypeNotFound = errors.New("event type not found")
	errInvalidTimezone   = errors.New("invalid timezone")
	errBadDateRange      = errors.New("from/to must be YYYY-MM-DD and from <= to")
)

// GetSlots handles GET /v1/event-types/{slug}/slots
// Query params:
//
//	from=YYYY-MM-DD  (default: today)
//	to=YYYY-MM-DD    (default: today + max_future_days)
//	tz=IANA/Zone     (default: UTC)
//	dates=visitor    (interpret from/to in tz instead of host dates)
func (h *Handler) GetSlots(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	tzName := r.URL.Query().Get("tz")
	// The public booking page is the one surface that may see taken slots, and only
	// when the event type opted in; computeSlots enforces the second half.
	res, err := h.computeSlots(r.Context(), slug, tzName,
		r.URL.Query().Get("from"), r.URL.Query().Get("to"),
		slotsWanted{CheckSite: extractAPIKey(r) == "", Taken: true, NoticeGap: true, VisitorDates: r.URL.Query().Get("dates") == "visitor"})
	switch {
	case errors.Is(err, errEventTypeNotFound):
		h.writeError(w, http.StatusNotFound, "event type not found")
		return
	case errors.Is(err, errInvalidTimezone):
		h.writeError(w, http.StatusBadRequest, "invalid tz: "+tzName)
		return
	case errors.Is(err, errBadDateRange):
		h.writeError(w, http.StatusBadRequest, "from/to must be YYYY-MM-DD and from <= to")
		return
	case err != nil:
		h.logger.ErrorContext(r.Context(), "slots", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if _, ok := userFromContext(r.Context()); !ok {
		res.Reconnect = nil
	}
	h.writeSlots(w, res)
}

func (h *Handler) writeSlots(w http.ResponseWriter, res slotsResult) {
	body := map[string]any{"slots": res.Slots}
	if res.Hosts != nil {
		body["hosts"] = res.Hosts
	}
	// Present only when an external calendar check failed mid-computation: the
	// slots may include times a busy calendar would have removed. Surfaces show
	// a warning; absent means fully checked (same absent-vs-empty convention as
	// `taken` and `min_notice` above).
	if res.Degraded {
		body["degraded"] = true
	}
	if len(res.Reconnect) > 0 {
		body["code"] = reconnectCode
		body["reconnect_hosts"] = res.Reconnect
	}
	// Absent rather than empty when the event type has not opted in, so a client can
	// tell "this event type does not show taken times" from "none are taken today".
	if res.ShowsTaken {
		body["taken"] = res.Taken
	}
	// Present whenever the event type sets a minimum notice, with an empty `dates` when
	// the policy happened to remove nothing in this range. Same reasoning as `taken`: a
	// client can tell "there is no such policy" from "the policy cost you nothing here",
	// and only the second is worth explaining. `minutes` lets a client that has no
	// localized label of its own still say something.
	//
	// On why this is NOT behind an opt-in the way show_taken_slots is (#19). This
	// endpoint is public and unauthenticated, and `dates` does disclose something: an
	// empty day is normally ambiguous between "the host does not work then", "the host
	// is fully booked" and "it is inside the notice window", and naming the day resolves
	// that to the third. So a reader learns the host had free working hours on it.
	//
	// It is shipped on by default anyway, for three reasons, and they are written down
	// here so the trade is re-argued rather than rediscovered:
	//
	//   - It is day-granularity. show_taken_slots discloses WHICH HOURS are booked
	//     across the whole visible range; this discloses that one or two days near now
	//     contained at least one free start. That is a much smaller statement.
	//   - It is bounded by the notice window, which is a day or two, not the calendar.
	//   - Most of it is already derivable. min_notice_minutes ships on the public event
	//     type payload, so any client can compute the window itself from `now`. The only
	//     genuinely new bit is that the host was free somewhere inside it.
	//
	// The deciding argument is that gating it would default the feature to off, and a
	// feature whose entire purpose is to explain an empty screen is worth nothing when
	// it is off. If that balance ever changes - a deployment fronting private internal
	// calendars, say - the gate belongs on the event type next to show_taken_slots, not
	// here.
	if res.MinNoticeMinutes > 0 {
		dates := res.MinNoticeDates
		if dates == nil {
			dates = []string{}
		}
		body["min_notice"] = map[string]any{
			"minutes": res.MinNoticeMinutes,
			"dates":   dates,
		}
	}
	h.writeJSON(w, http.StatusOK, body)
}

// slotsWanted selects the optional outputs of a slots computation. Both cost real work
// and both are public-booking-surface concerns, so every caller says what it needs
// rather than paying for the maximum.
//
// The agent-facing callers (the MCP tool, the booking assistant) want NEITHER, and for
// different reasons. Taken slots are times an agent would eventually offer with nothing
// in the payload to mark them unbookable. The notice gap is a presentation aid for a
// human staring at a thin calendar; an agent is handed only bookable times and has
// nothing to explain.
type slotsWanted struct {
	// Move is set only after validating a guest receipt. Remove that one
	// reservation from conflicts and withhold the original start and host IDs.
	Move *booking.Booking
	// VisitorDates limits results to the dates shown in the guest picker.
	CheckSite    bool
	VisitorDates bool
	// Taken asks for the starts a booking or calendar conflict removed. Still subject
	// to the event type's own show_taken_slots opt-in.
	Taken bool
	// NoticeGap asks which days the minimum-notice rule took a bookable start from.
	NoticeGap bool
}

// computeSlots returns the bookable slots (and the candidate hosts' display map) for
// an active+public event type over the given optional date range, in tzName. It's
// the shared core behind the REST GetSlots handler and the MCP get_available_slots
// tool. tzName "" → UTC; fromStr/toStr "" → today / the max-future cap. Returns one
// of the sentinel errors above on bad input, or a wrapped error on internal failure.
func (h *Handler) computeSlots(ctx context.Context, slug, tzName, fromStr, toStr string, want slotsWanted) (slotsResult, error) {
	et, err := h.loadBookableEventType(ctx, slug)
	if err != nil {
		return slotsResult{}, err
	}

	if want.CheckSite && !h.siteEvent(ctx, slug, et.ID) {
		return slotsResult{}, errEventTypeNotFound
	}
	hosts, err := h.resolveEventTypeHosts(ctx, et.ID)
	if err != nil {
		return slotsResult{}, fmt.Errorf("resolve event-type hosts: %w", err)
	}
	return h.computeEventSlots(ctx, et, hosts, tzName, fromStr, toStr, want)
}

// computeEventSlots shares the timing, timezone, conflict and buffer policy
// between new reservations and moves. Callers supply the correct host list.
func (h *Handler) computeEventSlots(ctx context.Context, et *bookableEventType, hosts []EventHost, tzName, fromStr, toStr string, want slotsWanted) (slotsResult, error) {
	if tzName == "" {
		tzName = "UTC"
	}
	bookerTZ, err := time.LoadLocation(tzName)
	if err != nil {
		return slotsResult{}, errInvalidTimezone
	}

	now := time.Now().UTC()
	if want.Move != nil {
		now = bookingNow().UTC()
	}
	rangeClock := now
	if want.VisitorDates {
		rangeClock = now.In(bookerTZ)
	}
	dateFrom, dateTo, ok := parseDateRangeStr(fromStr, toStr, rangeClock, et.MaxFutureDays)
	if !ok {
		return slotsResult{}, errBadDateRange
	}
	first, last := dateFrom, dateTo
	if want.VisitorDates {
		// Host dates can be up to 26 hours either side of the guest clock.
		// Generate the adjacent host days too, then trim all three outputs.
		dateFrom = dateFrom.AddDate(0, 0, -2)
		dateTo = dateTo.AddDate(0, 0, 2)
	}

	// Pool the hosts that gate this event's slots, tagged with the role the engine
	// needs. Round-robin: required (fixed, always attend) + rotation (pick one).
	// fixed/collective: the required hosts (all must be free).
	type poolHost struct{ id, role string }
	var pool []poolHost
	for _, hh := range hosts {
		if et.RoutingMode == "round_robin" {
			if hh.Role == "rotation" || hh.Role == "required" {
				pool = append(pool, poolHost{hh.UserID, hh.Role})
			}
		} else if hh.Role == "required" { // fixed + collective gate on required hosts
			pool = append(pool, poolHost{hh.UserID, hh.Role})
		}
	}
	if len(pool) == 0 {
		// No bookable hosts (e.g. all archived, or a round-robin with no rotation
		// members) — offer nothing rather than erroring. The notice policy still travels,
		// so the response shape doesn't depend on how the day turned out.
		res := slotsResult{Slots: []slotJSON{}, Hosts: map[string]map[string]string{}}
		if want.NoticeGap {
			res.MinNoticeMinutes = et.MinNoticeMinutes
		}
		return res, nil
	}

	// Load each host's availability concurrently. The slow part is the Google
	// Calendar free/busy round-trip (one per host); fetching them in parallel turns
	// N sequential network calls into ~one call's latency. The DB queries inside
	// serialize on the single-connection pool (fast) — only the network overlaps.
	hostAvails := make([]slots.HostAvailability, len(pool))
	errsByHost := make([]error, len(pool))
	uncheckedByHost := make([]error, len(pool))
	var wg sync.WaitGroup
	for i, ph := range pool {
		wg.Add(1)
		go func(i int, ph poolHost) {
			defer wg.Done()
			ha, unchecked, err := h.hostAvailabilityExcept(ctx, ph.id, et, dateFrom, dateTo, want.Move)
			if err != nil {
				errsByHost[i] = err
				return
			}
			ha.Role = ph.role
			hostAvails[i] = ha
			uncheckedByHost[i] = unchecked
		}(i, ph)
	}
	wg.Wait()
	for i, err := range errsByHost {
		if err != nil {
			return slotsResult{}, fmt.Errorf("load host availability (host %s): %w", pool[i].id, err)
		}
	}
	degraded := false
	var reconnect []string
	for i, err := range uncheckedByHost {
		degraded = degraded || err != nil
		if calendar.IsReauthErr(err) {
			reconnect = append(reconnect, pool[i].id)
		}
	}

	if want.Move != nil && degraded {
		return slotsResult{}, errCalendarUnavailable
	}

	req := slots.Request{
		Event: slots.EventConfig{
			DurationMinutes:     et.DurationMinutes,
			SlotIntervalMinutes: et.SlotIntervalMinutes,
			BufferBeforeMinutes: et.BufferBeforeMinutes,
			BufferAfterMinutes:  et.BufferAfterMinutes,
			MinNoticeMinutes:    et.MinNoticeMinutes,
			MaxFutureDays:       et.MaxFutureDays,
			RoutingMode:         et.RoutingMode,
		},
		Hosts:    hostAvails,
		DateFrom: dateFrom,
		DateTo:   dateTo,
		BookerTZ: bookerTZ,
		Now:      now,
	}

	// A fixed event with several required attendees gates on all of them,
	// just like the atomic booking operation. The engine's fixed mode only
	// checks one host, so intersect these hosts' schedules explicitly.
	if et.RoutingMode == "fixed" && len(pool) > 1 {
		req.Event.RoutingMode = "collective"
	}

	// Taken slots are produced only when the caller asked for them AND this event type
	// opted in. GenerateWithTaken walks the range a second time with busy ignored, so
	// it is not free, and it returns exactly the information the default must withhold.
	showsTaken := want.Taken && et.ShowTakenSlots
	result, err := slots.GenerateDetailed(req, slots.Extras{Taken: showsTaken, NoticeGap: want.NoticeGap})
	if err != nil {
		return slotsResult{}, fmt.Errorf("slots generate: %w", err)
	}

	if want.VisitorDates {
		trim := func(in []slots.Slot) []slots.Slot {
			out := in[:0]
			for _, s := range in {
				if want.Move != nil {
					if s.Start.Equal(want.Move.StartAt) {
						continue
					}
					s.HostIDs = nil
				}
				day := calendarDate(s.Start)
				if !day.Before(first) && !day.After(last) {
					out = append(out, s)
				}
			}
			return out
		}
		result.Free = trim(result.Free)
		result.Taken = trim(result.Taken)
		result.NoticeGap = trim(result.NoticeGap)
	}

	// Host metadata (name + avatar) for the candidate pool, so the booking page can
	// show whose face goes with each slot's host_ids (round-robin: the priority pick;
	// group: every required host).
	var display map[string]map[string]string
	if want.Move == nil {
		poolIDs := make([]string, len(pool))
		for i, ph := range pool {
			poolIDs[i] = ph.id
		}
		display = h.hostDisplayMap(ctx, poolIDs)
	}
	res := slotsResult{
		Slots:      toSlotJSON(result.Free),
		Taken:      toSlotJSON(result.Taken),
		Hosts:      display,
		ShowsTaken: showsTaken,
		Degraded:   degraded,
		Reconnect:  reconnect,
	}
	if want.NoticeGap {
		res.MinNoticeMinutes = et.MinNoticeMinutes
		res.MinNoticeDates = noticeDates(result.NoticeGap)
	}
	return res, nil
}

// noticeDates reduces the starts the minimum-notice rule withheld to the distinct days
// they fall on, ascending. The engine renders those starts in the booker's timezone, so
// formatting them here yields the same YYYY-MM-DD keys the booking surfaces group their
// slots by.
//
// A day is all a surface needs to explain the gap, and it is all that is sent: the
// individual withheld times would describe the host's working hours at a finer grain than
// the feature requires.
func noticeDates(gap []slots.Slot) []string {
	if len(gap) == 0 {
		return nil
	}
	out := make([]string, 0, 2) // the notice window spans a day or two at most
	seen := make(map[string]bool, 2)
	for _, s := range gap {
		day := s.Start.Format("2006-01-02")
		if seen[day] {
			continue
		}
		seen[day] = true
		out = append(out, day)
	}
	return out
}

// toSlotJSON renders engine slots for the wire. Taken slots carry no host ids, so
// host_ids is simply absent for them rather than invented.
func toSlotJSON(in []slots.Slot) []slotJSON {
	out := make([]slotJSON, len(in))
	for i, s := range in {
		out[i] = slotJSON{
			Start:   s.Start.Format(time.RFC3339),
			End:     s.End.Format(time.RFC3339),
			HostIDs: s.HostIDs,
		}
	}
	return out
}

// hostDisplayMap returns id → {name, avatar_url} for the given users, for rendering
// host faces on the public booking page.
func (h *Handler) hostDisplayMap(ctx context.Context, ids []string) map[string]map[string]string {
	out := map[string]map[string]string{}
	if len(ids) == 0 {
		return out
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := h.db.QueryContext(ctx,
		`SELECT id, name, COALESCE(avatar_url, '') FROM users WHERE id IN (`+strings.Join(ph, ",")+`)`, args...) // #nosec G202 -- ph is a fixed slice of literal "?" placeholders (one per id above); every value is bound via args..., never concatenated into the SQL text
	if err != nil {
		h.logger.ErrorContext(ctx, "slots: host display map", "error", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, avatar string
		if err := rows.Scan(&id, &name, &avatar); err != nil {
			continue
		}
		out[id] = map[string]string{"name": name, "avatar_url": approvedAvatar(guestSite(ctx), avatar)}
	}
	return out
}

func (h *Handler) hostLocation(ctx context.Context, userID string) (*time.Location, error) {
	var hostTZName string
	if err := h.db.QueryRowContext(ctx,
		`SELECT iana_timezone FROM users WHERE id = ?`, userID).Scan(&hostTZName); err != nil {
		return nil, err
	}
	hostLoc, err := time.LoadLocation(hostTZName)
	if err != nil {
		hostLoc = time.UTC
	}

	return hostLoc, nil
}

// loadHostSchedule loads a host's timezone plus the raw availability inputs (weekly
// rules + date overrides) that slots.ResolveDayWindows needs for eventTypeID. Shared by
// hostAvailability (slot generation, which layers busy-booking loading on top) and
// booking_handler.go's hostAvailableAt (booking-time validation), so the two can't
// drift. Returns materialized slices, closing each cursor before opening the next — the
// MaxOpenConns(1) pool can't hold two open cursors at once (see [[sqlite-single-connection]]).
func (h *Handler) loadHostSchedule(ctx context.Context, userID, eventTypeID string) (*time.Location, []slots.AvailabilityRule, []slots.AvailabilityOverride, error) {
	hostLoc, err := h.hostLocation(ctx, userID)
	if err != nil {
		return nil, nil, nil, err
	}

	ruleRows, err := h.db.QueryContext(ctx, `
		SELECT day_of_week, start_time, end_time
		FROM availability_rules
		WHERE user_id = ? AND (event_type_id = ? OR event_type_id IS NULL)
		ORDER BY day_of_week, start_time`, userID, eventTypeID)
	if err != nil {
		return nil, nil, nil, err
	}
	var rules []slots.AvailabilityRule
	for ruleRows.Next() {
		var dow int
		var start, end string
		if err := ruleRows.Scan(&dow, &start, &end); err != nil {
			ruleRows.Close() // #nosec G104 -- already returning the scan error; nothing more actionable
			return nil, nil, nil, err
		}
		rules = append(rules, slots.AvailabilityRule{DayOfWeek: time.Weekday(dow), StartTime: start, EndTime: end})
	}
	ruleRows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error
	if err := ruleRows.Err(); err != nil {
		return nil, nil, nil, err
	}

	ovRows, err := h.db.QueryContext(ctx, `
		SELECT date, is_available, COALESCE(start_time,''), COALESCE(end_time,'')
		FROM availability_overrides WHERE user_id = ?`, userID)
	if err != nil {
		return nil, nil, nil, err
	}
	var overrides []slots.AvailabilityOverride
	for ovRows.Next() {
		var dateStr string
		var isAvail int
		var startT, endT string
		if err := ovRows.Scan(&dateStr, &isAvail, &startT, &endT); err != nil {
			ovRows.Close() // #nosec G104 -- already returning the scan error; nothing more actionable
			return nil, nil, nil, err
		}
		date, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			continue
		}
		overrides = append(overrides, slots.AvailabilityOverride{Date: date, IsAvailable: isAvail != 0, StartTime: startT, EndTime: endT})
	}
	ovRows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error
	if err := ovRows.Err(); err != nil {
		return nil, nil, nil, err
	}

	return hostLoc, rules, overrides, nil
}

// hostAvailability loads one host's timezone, availability rules, overrides, and
// busy intervals (DB bookings + Google Calendar free/busy) for the date range.
func (h *Handler) hostAvailability(ctx context.Context, userID, eventTypeID string, dateFrom, dateTo time.Time) (slots.HostAvailability, bool, error) {
	ha, unchecked, err := h.hostAvailabilityExcept(ctx, userID, &bookableEventType{ID: eventTypeID}, dateFrom, dateTo, nil)
	return ha, unchecked != nil, err
}

func (h *Handler) hostAvailabilityExcept(ctx context.Context, userID string, et *bookableEventType, dateFrom, dateTo time.Time, move *booking.Booking) (ha slots.HostAvailability, unchecked, err error) {
	var excludeBookingID string
	if move != nil {
		excludeBookingID = move.ID
	}
	hostLoc, rules, overrides, err := h.loadHostSchedule(ctx, userID, et.ID)
	if err != nil {
		return slots.HostAvailability{}, nil, err
	}

	// Widen the busy window by a day on each side. Slots are generated for
	// host-local days, but bookings are stored in UTC — a morning slot for a
	// positive-UTC-offset host (e.g. NZ) maps to the *previous* UTC day, so a
	// tight [dateFrom, dateTo] UTC window would miss the booking that blocks it
	// and the slot would be wrongly offered (then 409 at booking time).
	// Over-fetching is harmless: the engine only subtracts busy that overlaps.
	busyFrom := dateFrom.Add(-24 * time.Hour).Add(-time.Duration(et.BufferBeforeMinutes) * time.Minute)
	busyTo := dateTo.Add(48 * time.Hour).Add(time.Duration(et.BufferAfterMinutes) * time.Minute)
	fromUTC, toUTC := busyFrom.Format(time.RFC3339), busyTo.Format(time.RFC3339)
	// Match hostBusy at confirmation time, including non-primary attendees,
	// shared calendar destinations and reservations made through Raven. Only
	// time intervals cross the workspace boundary, never booking metadata.
	busyRows, err := h.db.QueryContext(ctx, `
		WITH hosts(id) AS (
			SELECT ?1
			UNION
			SELECT destination.user_id FROM connection_calendars checked
			JOIN connection_calendars destination
			  ON destination.provider = checked.provider
			 AND destination.account_email = checked.account_email
			 AND destination.calendar_id = checked.calendar_id
			WHERE checked.user_id = ?1 AND checked.check_conflicts = 1
			  AND destination.is_destination = 1
		)
		SELECT b.start_at, b.end_at, max(0,e.buffer_before_minutes), max(0,e.buffer_after_minutes) FROM bookings b
		JOIN booking_hosts bh ON bh.booking_id = b.id
		JOIN event_types e ON e.id = b.event_type_id
		WHERE bh.user_id IN (SELECT id FROM hosts) AND b.status != 'cancelled' AND b.id != ?4
		  AND julianday(b.end_at, '+' || max(0,e.buffer_after_minutes) || ' minutes') > julianday(?2)
		  AND julianday(b.start_at, '-' || max(0,e.buffer_before_minutes) || ' minutes') < julianday(?3)
		UNION
		SELECT i.start_at, i.end_at, 0, 0 FROM raven_capacity_items i
		JOIN raven_capacity_keys k ON k.item_id = i.id
		WHERE k.capacity_key IN (SELECT 'person:' || id FROM hosts)
		  AND julianday(i.end_at) > julianday(?2) AND julianday(i.start_at) < julianday(?3)`,
		userID, fromUTC, toUTC, excludeBookingID)
	if err != nil {
		return slots.HostAvailability{}, nil, err
	}
	defer busyRows.Close()
	var busy []slots.Interval
	for busyRows.Next() {
		var startStr, endStr string
		var before, after int
		if err := busyRows.Scan(&startStr, &endStr, &before, &after); err != nil {
			return slots.HostAvailability{}, nil, err
		}
		s, err1 := time.Parse(time.RFC3339Nano, startStr)
		e, err2 := time.Parse(time.RFC3339Nano, endStr)
		if err1 != nil || err2 != nil || !validTimingPolicy(nil, &before, &after) {
			return slots.HostAvailability{}, nil, errSlotUnavailable
		}
		// Native rows store raw instants. Raven reservations already include
		// their margins, so those rows contribute zero extra minutes here.
		busy = append(busy, slots.Interval{
			Start: s.Add(-time.Duration(before) * time.Minute),
			End:   e.Add(time.Duration(after) * time.Minute),
		})
	}
	if err := busyRows.Err(); err != nil {
		return slots.HostAvailability{}, nil, err
	}

	if move != nil {
		// During a move the old reservation no longer protects this interval.
		// Only the matching provider event can be safely ignored.
		external, err := h.guestMoveProviderBusy(ctx, userID, move, busyFrom, busyTo)
		if err != nil {
			return slots.HostAvailability{}, nil, err
		}
		return slots.HostAvailability{HostID: userID, Location: hostLoc, Rules: rules, Overrides: overrides, Busy: append(busy, external...)}, nil, nil
	}

	// A cancelled provider event can overlap a separate conflict. Exclude
	// by identity before the provider merges busy periods, never by time.
	if gc := h.getCal(); gc != nil {
		refs, err := h.bookingExclusions(ctx, userID, busyFrom, busyTo, "")
		if err != nil {
			return slots.HostAvailability{}, nil, err
		}
		if external, err := gc.FreeBusyExcluding(ctx, userID, busyFrom, busyTo, refs); err != nil {
			h.logger.ErrorContext(ctx, "slots: calendar freebusy", "error", err, "host", userID)
			unchecked = err
		} else {
			busy = append(busy, external...)
		}
	}

	return slots.HostAvailability{HostID: userID, Location: hostLoc, Rules: rules, Overrides: overrides, Busy: busy}, unchecked, nil
}

// calendarDate represents a wall-clock date using the UTC-midnight convention
// of slots.Generate. Converting the instant to UTC first can change the date.
func calendarDate(at time.Time) time.Time {
	y, m, d := at.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// parseDateRangeStr resolves from/to date strings (either may be "") to UTC-midnight times.
// Returns (from, to, ok). ok=false means the params were malformed.
// maxFutureDays=0 is treated as 365 (no configured limit). The resolved
// cap is always enforced on the to= param to prevent CPU-DoS via far-future dates.
func parseDateRangeStr(fromStr, toStr string, now time.Time, maxFutureDays int) (time.Time, time.Time, bool) {
	today := calendarDate(now)

	// Mirror generate.go: 0 means "no configured limit"; use 365 as the cap.
	effectiveMax := maxFutureDays
	if effectiveMax <= 0 {
		effectiveMax = 365
	}
	cap := calendarDate(now.Add(time.Duration(effectiveMax) * 24 * time.Hour))

	var dateFrom, dateTo time.Time
	var err error

	if fromStr == "" {
		dateFrom = today
	} else {
		dateFrom, err = time.Parse("2006-01-02", fromStr)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
	}
	if toStr == "" {
		dateTo = cap
	} else {
		dateTo, err = time.Parse("2006-01-02", toStr)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		// Clamp caller-supplied to= against the cap to prevent DoS.
		if dateTo.After(cap) {
			dateTo = cap
		}
	}
	if dateTo.Before(dateFrom) {
		return time.Time{}, time.Time{}, false
	}
	// Keep the requested work bounded even for ancient from= values. A
	// previously requested day may still be active in a distant time zone.
	if earliest := today.AddDate(0, 0, -2); dateFrom.Before(earliest) {
		dateFrom = earliest
		if dateTo.Before(earliest) {
			dateFrom = dateTo
		}
	}
	return dateFrom, dateTo, true
}
