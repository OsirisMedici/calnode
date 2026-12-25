// Package calendar abstracts external calendar providers (Google, Microsoft, …)
// behind a single Provider interface and a Service that routes per-user by the
// provider stored on their calendar_connections row. The booking/slot/reconciler
// code talks only to *Service and never to a concrete provider.
package calendar

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/calnode/calnode/internal/slots"
)

// CreateEventParams holds the data needed to create a calendar event. Provider-
// agnostic: AddMeet requests the provider's online-meeting (Google Meet / Teams).
type CreateEventParams struct {
	BookingID      string // stable for retries of the same host event, empty for legacy callers
	Summary        string
	Description    string
	Location       string // optional; e.g. the meeting link on secondary hosts' events
	Start, End     time.Time
	OrganizerName  string
	OrganizerEmail string
	AddMeet        bool
	Generation     int // host changes on this booking when the event was first created
}

// EventKey keeps a booking's retries on the same provider resource. Hosts sharing
// one calendar still need distinct events. Lowercase hex is valid in a Google
// event ID, a Graph transactionId and a CalDAV resource path.
func (p CreateEventParams) EventKey(hostID string) string {
	if p.BookingID == "" {
		return ""
	}
	seed := "calnode-event-v1\x00" + p.BookingID + "\x00" + hostID
	if p.Generation > 0 {
		// A provider refuses the ID of an event it already deleted.
		seed += "\x00" + strconv.Itoa(p.Generation)
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// CalendarInfo is one calendar the provider exposes for a connected account.
type CalendarInfo struct {
	ID      string `json:"id"`      // provider calendar id ("primary", an address, a URL)
	Name    string `json:"name"`    // display name
	Primary bool   `json:"primary"` // the account's default calendar
	// Writable reports whether events can be created here. A calendar shared with the user
	// read-only is perfectly valid for conflict checking but cannot be a write target, and
	// finding that out at booking time means a failed booking rather than a disabled radio.
	Writable bool `json:"writable"`
}

// CalendarSelection is a CalendarInfo plus the user's per-calendar settings.
type CalendarSelection struct {
	CalendarInfo
	CheckConflicts bool `json:"check_conflicts"` // include in free/busy
	IsDestination  bool `json:"is_destination"`  // write new events here
}

// Provider is one calendar backend for a connected user. All operations are keyed
// by userID and resolve that user's stored credentials internally; they return
// zero values (not errors) when the user has no matching connection.
type Provider interface {
	Name() string        // "google" | "microsoft"
	InvitesGuests() bool // provider emails guests itself → suppress our own .ics

	// OAuth
	AuthURL(state string) string
	EncryptState(userID string) (string, error)
	DecryptState(state string) (string, error)
	Exchange(ctx context.Context, userID, code, calendarID string) error

	// Connection state
	Connected(ctx context.Context, userID string) (bool, error)
	Disconnect(ctx context.Context, userID string) error
	HasDestination(ctx context.Context, userID string) (bool, error)

	// ListCalendars returns the calendars in one connected account (by account email).
	ListCalendars(ctx context.Context, userID, accountEmail string) ([]CalendarInfo, error)

	// Operations
	FreeBusy(ctx context.Context, userID string, from, to time.Time) ([]slots.Interval, error)

	// CreateEvent writes to the user's destination calendar and also returns WHICH calendar
	// that was, so the caller can store it against the booking. Update and Cancel then act
	// on that stored calendar rather than re-resolving the current destination, which would
	// break every existing booking the moment a host changes their destination.
	CreateEvent(ctx context.Context, userID string, p CreateEventParams) (eventID, joinURL, calendarID string, err error)

	// calendarID is the one CreateEvent reported. Empty means "resolve the destination the
	// old way" - correct for bookings made before that was recorded.
	UpdateEvent(ctx context.Context, userID, calendarID, eventID string, start, end time.Time) error
	CancelEvent(ctx context.Context, userID, calendarID, eventID string) error
}

// EventRecognizer is implemented by a provider whose event ids identify the provider by
// themselves. The Service sends an update or cancel of such an event to that provider whatever
// the user's destination is now, so moving the destination to another provider neither strands
// the events written before the move nor hands their ids to a provider that never issued them.
//
// CalDAV implements it: its event id is the absolute URL of the event resource. Google and
// Microsoft ids are opaque and never URLs; for them the stamped provider recorded at creation
// (booking_hosts.external_provider, migration 00062) decides, falling back to recognition and
// then the destination for rows written before stamping.
type EventRecognizer interface {
	RecognizesEvent(eventID string) bool
}

// ErrEventUnreachable matches an UpdateEvent or CancelEvent error that was refused before
// anything was sent, because the stored ids do not identify one connected account to act as.
// It is a verdict on stored state, not a failed request: a retry re-reads the same connections
// and refuses the same way, so the reconciler stops retrying an event that returns it.
var ErrEventUnreachable = errors.New("calendar: no single connected account holds this event")

// Service holds the configured providers and dispatches per-user operations to
// whichever provider that user has connected.
type Service struct {
	db        *sql.DB
	providers map[string]Provider
	primary   string // default provider for new connections (first registered)
}

// NewService returns an empty Service. Register one provider per configured backend.
func NewService(db *sql.DB) *Service {
	return &Service{db: db, providers: map[string]Provider{}}
}

// Register adds a provider (keyed by Name()); the first registered becomes primary.
func (s *Service) Register(p Provider) {
	s.providers[p.Name()] = p
	if s.primary == "" {
		s.primary = p.Name()
	}
}

// Any reports whether at least one provider is configured.
func (s *Service) Any() bool { return s != nil && len(s.providers) > 0 }

// Primary returns the default provider for new connections (nil if none).
func (s *Service) Primary() Provider { return s.providers[s.primary] }

// Provider returns the named provider, or nil.
func (s *Service) Provider(name string) Provider { return s.providers[name] }

// ProviderNames returns the configured provider names, sorted, so the UI can
// offer the right connect options.
func (s *Service) ProviderNames() []string {
	names := make([]string, 0, len(s.providers))
	for n := range s.providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// providerForDestination resolves the provider of the user's DESTINATION connection — the one
// calendar bookings are written to (is_destination = 1). Write/capability ops route here.
// Returns nil if the user has no destination.
func (s *Service) providerForDestination(ctx context.Context, userID string) Provider {
	var name string
	if err := s.db.QueryRowContext(ctx,
		`SELECT provider FROM calendar_connections WHERE user_id = ? AND is_destination = 1 LIMIT 1`, userID).Scan(&name); err != nil {
		return nil
	}
	return s.providers[name]
}

// Connected reports whether the user has any calendar connection, and which provider.
func (s *Service) Connected(ctx context.Context, userID string) (bool, string, error) {
	var name string
	err := s.db.QueryRowContext(ctx,
		`SELECT provider FROM calendar_connections WHERE user_id = ? ORDER BY is_destination DESC, created_at ASC LIMIT 1`, userID).Scan(&name)
	if err == sql.ErrNoRows {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return true, name, nil
}

// CanAutoGenerate reports whether the user's connected calendar can natively
// auto-generate the meeting link for an online location type: Google Meet from any
// connected Google calendar, Microsoft Teams only from a connected work/school
// Microsoft account (personal Microsoft accounts can't mint Teams-for-Business
// links). An account_kind of "" (unknown — legacy rows) is treated as capable.
// Returns false when the user has no connection or the type isn't an online type.
func (s *Service) CanAutoGenerate(ctx context.Context, userID, locType string) (bool, error) {
	var provider, kind string
	err := s.db.QueryRowContext(ctx,
		`SELECT provider, COALESCE(account_kind, '') FROM calendar_connections WHERE user_id = ? AND is_destination = 1 LIMIT 1`,
		userID).Scan(&provider, &kind)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch locType {
	case "google_meet":
		return provider == "google", nil
	case "teams":
		return provider == "microsoft" && kind != "personal", nil
	default:
		return false, nil
	}
}

// Disconnect removes all calendar connections for the user (any provider), including their
// per-account calendar selections.
//
// Calendar selections survive grant replacement. Explicit disconnects must
// clear those rows themselves (see migration 00049).
func (s *Service) Disconnect(ctx context.Context, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_connections WHERE user_id = ?`, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM connection_calendars WHERE user_id = ?`, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// Connection is one connected calendar account for the multi-calendar UI/API.
type Connection struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	AccountEmail   string `json:"account_email"`
	IsDestination  bool   `json:"is_destination"`
	CheckConflicts bool   `json:"check_conflicts"`
}

// Connections lists the user's connected calendars (all providers), destination first.
func (s *Service) Connections(ctx context.Context, userID string) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, provider, COALESCE(account_email,''), is_destination, check_conflicts
		FROM calendar_connections WHERE user_id = ?
		ORDER BY is_destination DESC, created_at ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		var c Connection
		var dest, check int
		if err := rows.Scan(&c.ID, &c.Provider, &c.AccountEmail, &dest, &check); err != nil {
			return nil, err
		}
		c.IsDestination = dest != 0
		c.CheckConflicts = check != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetDestination makes one connected ACCOUNT the user's single write destination (clearing
// the flag on the rest).
//
// A reconnect can replace the connection row, so identify the account by
// provider and email to keep existing account pickers usable.
func (s *Service) SetDestination(ctx context.Context, userID, provider, accountEmail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var owned int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM calendar_connections
		 WHERE user_id = ? AND provider = ? AND COALESCE(account_email,'') = ?`,
		userID, provider, accountEmail).Scan(&owned); err != nil {
		return err
	}
	if owned == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE calendar_connections SET is_destination = 0 WHERE user_id = ?`, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE calendar_connections SET is_destination = 1
		 WHERE user_id = ? AND provider = ? AND COALESCE(account_email,'') = ?`,
		userID, provider, accountEmail); err != nil {
		return err
	}
	// Choosing the account clears any sub-calendar pick inside a DIFFERENT account, which
	// would otherwise still claim to be the write target in the picker while the write path
	// resolved this account instead.
	if _, err := tx.ExecContext(ctx,
		`UPDATE connection_calendars SET is_destination = 0
		 WHERE user_id = ? AND NOT (provider = ? AND account_email = ?)`,
		userID, provider, accountEmail); err != nil {
		return err
	}
	return tx.Commit()
}

// DisconnectOne removes ONE connected account and its calendar selections. If it was the
// write destination, the oldest remaining connection is promoted so the user keeps a target.
//
// As with SetDestination, account identity survives a grant replacement.
// A missing account is reported to the caller.
func (s *Service) DisconnectOne(ctx context.Context, userID, provider, accountEmail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	var wasDest int
	switch err := tx.QueryRowContext(ctx,
		`SELECT is_destination FROM calendar_connections
		 WHERE user_id = ? AND provider = ? AND COALESCE(account_email,'') = ?`,
		userID, provider, accountEmail).Scan(&wasDest); err {
	case nil:
	case sql.ErrNoRows:
		return sql.ErrNoRows
	default:
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM calendar_connections
		 WHERE user_id = ? AND provider = ? AND COALESCE(account_email,'') = ?`,
		userID, provider, accountEmail); err != nil {
		return err
	}
	// Without this the account's calendar picks survive the disconnect, and reconnecting the
	// same address silently inherits them - including a destination pointing at a calendar
	// the user may no longer have. COALESCE matches the lookup above: a legacy row with a
	// NULL account_email would otherwise keep its calendars while losing its connection.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM connection_calendars
		 WHERE user_id = ? AND provider = ? AND COALESCE(account_email,'') = ?`,
		userID, provider, accountEmail); err != nil {
		return err
	}

	if wasDest != 0 {
		var nextID string
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM calendar_connections WHERE user_id = ? ORDER BY created_at ASC LIMIT 1`, userID).Scan(&nextID); err == nil {
			if _, err := tx.ExecContext(ctx,
				`UPDATE calendar_connections SET is_destination = 1 WHERE id = ?`, nextID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// HasDestination reports whether the user has a destination calendar to write events to.
// Used to gate the email .ics fallback and skip pointless retries.
func (s *Service) HasDestination(ctx context.Context, userID string) (bool, error) {
	if p := s.providerForDestination(ctx, userID); p != nil {
		return p.HasDestination(ctx, userID)
	}
	return false, nil
}

// InvitesGuests reports whether the user's DESTINATION provider emails guests itself.
func (s *Service) InvitesGuests(ctx context.Context, userID string) bool {
	if p := s.providerForDestination(ctx, userID); p != nil {
		return p.InvitesGuests()
	}
	return false
}

// FreeBusy unions the user's busy intervals across every configured provider. The
// providers are queried concurrently: a host with Google and Microsoft both connected
// used to wait for one round-trip after the other, which counts twice against the
// booking-time check's deadline. Any provider error still fails the whole call — a
// partial union would read the unchecked provider's meetings as free time.
func (s *Service) FreeBusy(ctx context.Context, userID string, from, to time.Time) ([]slots.Interval, error) {
	return s.FreeBusyExcluding(ctx, userID, from, to, nil)
}

// FreeBusyExcluding removes only exact identified events whose occupancy remains
// protected by Raven's atomic capacity ledger. Providers without event identity
// support keep all busy time rather than making an unsafe interval subtraction.
func (s *Service) FreeBusyExcluding(ctx context.Context, userID string, from, to time.Time, exclusions []EventExclusion) ([]slots.Interval, error) {
	// An unavailable provider must not turn a selected busy calendar into
	// free time. An account with every calendar explicitly unchecked is inert.
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT c.provider FROM calendar_connections c
   WHERE c.user_id=? AND c.check_conflicts=1 AND COALESCE((
     SELECT MAX(cc.check_conflicts) FROM connection_calendars cc WHERE cc.user_id=c.user_id
      AND cc.provider=c.provider AND cc.account_email=COALESCE(c.account_email,'')),1)=1`, userID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			if s.providers[name] == nil {
				return nil, errors.New("calendar: selected conflict provider unavailable")
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	type result struct {
		busy []slots.Interval
		err  error
	}
	results := make(chan result, len(s.providers))
	for _, p := range s.providers {
		go func(p Provider) {
			var refs []EventExclusion
			for _, ref := range exclusions {
				if ref.Provider == p.Name() {
					refs = append(refs, ref)
				}
			}
			var iv []slots.Interval
			var err error
			if provider, ok := p.(BusyEventExcluder); ok && len(refs) > 0 {
				iv, err = provider.FreeBusyExcluding(ctx, userID, from, to, refs)
			} else {
				iv, err = p.FreeBusy(ctx, userID, from, to)
			}
			results <- result{iv, err}
		}(p)
	}
	var out []slots.Interval
	var firstErr error
	for range s.providers {
		r := <-results
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		out = append(out, r.busy...)
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// CreateEvent creates an event on the user's DESTINATION calendar. Returns the event id,
// the join URL, the calendar it was written to, and the provider that wrote it;
// ("","","","",nil) if they have no destination. Persist the calendar id AND the provider
// alongside the event id: the provider stamp is what routes later updates and cancels
// after a destination move (issue #58).
func (s *Service) CreateEvent(ctx context.Context, userID string, p CreateEventParams) (string, string, string, string, error) {
	var pr Provider
	var target eventTarget
	if p.BookingID != "" {
		var err error
		target, err = s.pinTarget(ctx, userID, p)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", "", nil
		}
		if err != nil {
			return "", "", "", "", err
		}
		pr = s.providers[target.provider]
		if pr == nil {
			return "", "", "", "", errors.New("calendar: booking provider unavailable")
		}
		if target.attemptedAt != "" {
			id, link, err := s.readAttempt(ctx, userID, p.BookingID, target)
			if err != nil {
				return "", "", "", "", err
			}
			if id != "" {
				return id, link, target.calendar, target.provider, nil
			}
		}
		// A second caller can have loaded its missing seat before another
		// worker committed the attachment. Never replay a completed create.
		if target.attemptedStart != "" && target.eventID != "" {
			return "", "", "", "", errTargetChanged
		}
		if _, ok := pr.(BookingEventReader); ok && target.eventID == "" {
			if err := s.beginAttempt(ctx, userID, p, &target); err != nil {
				return "", "", "", "", err
			}
		}
		ctx = context.WithValue(ctx, targetKey{}, target)
		p.AddMeet, p.Generation = target.addMeet, target.generation
	} else {
		pr = s.providerForDestination(ctx, userID)
		if pr == nil {
			return "", "", "", "", nil
		}
	}
	eventID, joinURL, calendarID, err := pr.CreateEvent(ctx, userID, p)
	if err != nil {
		return "", "", "", "", err
	}
	if p.BookingID != "" && eventID != "" {
		if err := s.bindEvent(ctx, userID, p.BookingID, eventID, target); err != nil {
			return "", "", "", "", err
		}
	}
	return eventID, joinURL, calendarID, pr.Name(), nil
}

// providerForEvent resolves the provider an existing event belongs to: the stamped
// provider recorded at creation (empty for rows written before stamping), else one
// that recognizes its id (EventRecognizer), else the user's destination provider.
// A known provider that is unavailable must leave the event pending for a
// retry. An unrelated provider can return 404 on delete, hiding an orphan.
func (s *Service) providerForEvent(ctx context.Context, userID, eventID, storedProvider string) (Provider, error) {
	if eventID == "" {
		return nil, nil
	}
	pr := s.providers[storedProvider]
	switch storedProvider {
	case "google", "microsoft", "caldav":
		if pr == nil {
			return nil, errors.New("calendar: original event provider unavailable")
		}
		// Legacy Google and Microsoft events use destination credentials.
		// CalDAV can locate a non-destination connection by the event URL.
		check := pr.HasDestination
		if _, _, pinned := EventDestination(ctx); pinned || storedProvider == "caldav" {
			check = pr.Connected
		}
		if ok, err := check(ctx, userID); err != nil {
			return nil, err
		} else if !ok {
			return nil, errors.New("calendar: original event connection unavailable")
		}
	}
	if pr != nil {
		return pr, nil
	}
	for _, name := range s.ProviderNames() {
		if r, ok := s.providers[name].(EventRecognizer); ok && r.RecognizesEvent(eventID) {
			return s.providers[name], nil
		}
	}
	return s.providerForDestination(ctx, userID), nil
}

// UpdateEvent moves an event. calendarID is the one recorded at creation; provider is
// the stamped provider recorded alongside it ("" for pre-stamp rows: recognition, then
// the user's current destination).
func (s *Service) UpdateEvent(ctx context.Context, userID, calendarID, eventID, provider string, start, end time.Time) error {
	ctx, err := s.eventContext(ctx, userID, provider, eventID)
	if err != nil {
		return err
	}
	pr, err := s.providerForEvent(ctx, userID, eventID, provider)
	if err != nil || pr == nil {
		return err
	}
	return pr.UpdateEvent(ctx, userID, calendarID, eventID, start, end)
}

// CancelEvent deletes an event. calendarID and provider are the ones recorded at
// creation; provider "" falls back as for UpdateEvent.
func (s *Service) CancelEvent(ctx context.Context, userID, calendarID, eventID, provider string) error {
	ctx, err := s.eventContext(ctx, userID, provider, eventID)
	if err != nil {
		return err
	}
	pr, err := s.providerForEvent(ctx, userID, eventID, provider)
	if err != nil || pr == nil {
		return err
	}
	if err := pr.CancelEvent(ctx, userID, calendarID, eventID); err != nil {
		return err
	}
	if _, _, pinned := EventDestination(ctx); pinned {
		_, err = s.db.ExecContext(ctx, `DELETE FROM booking_calendar_targets WHERE user_id=? AND provider=? AND event_id=?
   AND NOT EXISTS(SELECT 1 FROM booking_hosts bh WHERE bh.booking_id=booking_calendar_targets.booking_id AND bh.user_id=booking_calendar_targets.user_id)`, userID, provider, eventID)
	}
	return err
}
