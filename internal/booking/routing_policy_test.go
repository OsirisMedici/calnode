package booking_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
)

func TestWriteChecksApplyEventBuffers(t *testing.T) {
	db := newTestDB(t)
	host, other := seedHost(t, db), seedHost(t, db)
	et := seedEventType(t, db, host)
	if _, err := db.Exec("UPDATE event_types SET buffer_before_minutes=30,buffer_after_minutes=15 WHERE id=?", et); err != nil {
		t.Fatal(err)
	}
	svc := booking.New(db)
	_, err := svc.ReserveCapacity(t.Context(), booking.CapacityCommand{ID: "first", Scope: "client", Items: []booking.CapacityItem{{
		ID: "hold", Session: "hold", Start: slot(10, 0), End: slot(11, 0), SeatLimit: 1, Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	book := func(id string, at time.Time) (*booking.Booking, error) {
		return svc.Create(t.Context(), booking.CreateParams{EventTypeID: et, HostIDs: []string{id}, StartAt: at, EndAt: at.Add(30 * time.Minute), Organizer: booking.Attendee{Name: "Guest", Email: "guest@example.invalid"}})
	}
	for _, at := range []time.Time{slot(9, 30), slot(11, 15)} {
		if _, err := book(host, at); !errors.Is(err, booking.ErrDoubleBooked) {
			t.Fatalf("created at %s within buffer: %v", at, err)
		}
	}
	b, err := book(host, slot(9, 15))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Reschedule(t.Context(), b.ID, slot(11, 15), slot(11, 45)); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("moved inside buffer: %v", err)
	}
	guest, err := book(other, slot(11, 15))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ReassignHost(t.Context(), guest.ID, host); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("reassigned inside buffer: %v", err)
	}
	if _, err = book(host, slot(11, 30)); err != nil {
		t.Fatalf("exact buffer boundary: %v", err)
	}
	// Native rows, like Raven holds, must also be protected.
	if _, err = book(host, slot(12, 0)); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("native buffer bypassed: %v", err)
	}
}

func TestRoutingRechecksArchivedHostsDuringAssignment(t *testing.T) {
	db := newTestDB(t)
	first, second, third := seedHost(t, db), seedHost(t, db), seedHost(t, db)
	et := seedEventType(t, db, first)
	svc := booking.New(db)
	// Simulate an archive between resolving the list and committing the reservation.
	if _, err := db.Exec("UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id=?", first); err != nil {
		t.Fatal(err)
	}
	_, err := svc.ReserveCapacity(t.Context(), booking.CapacityCommand{ID: "archived", Scope: "client", Items: []booking.CapacityItem{{
		ID: "hold", Session: "hold", Start: slot(10, 0), End: slot(11, 0), SeatLimit: 1, Keys: []booking.CapacityKey{{Key: "person:" + first, Capacity: 1}},
	}}})
	if !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("Raven assigned archived host: %v", err)
	}
	params := booking.CreateParams{EventTypeID: et, HostIDs: []string{first, second, third}, StartAt: slot(10, 0), EndAt: slot(10, 30), Organizer: booking.Attendee{Name: "Guest", Email: "guest@example.invalid"}}
	for _, mode := range []string{"fixed", "collective"} {
		params.RoutingMode = mode
		if _, err := svc.Create(t.Context(), params); !errors.Is(err, booking.ErrDoubleBooked) {
			t.Fatalf("%s accepted stale pool: %v", mode, err)
		}
	}
	params.RoutingMode = "round_robin"
	params.RRStrategy = "priority"
	b, err := svc.Create(t.Context(), params)
	if err != nil || b.HostID != second {
		t.Fatalf("priority pick %+v, %v", b, err)
	}
	if _, err = svc.ReassignHost(t.Context(), b.ID, first); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("reassigned to archived host: %v", err)
	}
	// The second host is booked. Only the third can win a race now.
	var wg sync.WaitGroup
	results := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			b, err := svc.Create(t.Context(), params)
			if err == nil && b.HostID != third {
				t.Errorf("picked %s instead of remaining host", b.HostID)
			}
			results <- err
		})
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, booking.ErrDoubleBooked) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("expected one winner, got %d", winners)
	}
}

// Two client pages share the same staff. Simultaneous submissions may fill a
// rotation twice but may never assign a seat twice or split a collective.
func TestRoutingSimultaneousClientPages(t *testing.T) {
	for _, tc := range []struct {
		mode, strategy string
		hosts, winners int
	}{
		{"fixed", "", 1, 1},
		{"collective", "", 2, 1},
		{"round_robin", "even", 2, 2},
		{"round_robin", "priority", 2, 2},
	} {
		t.Run(tc.mode+"_"+tc.strategy, func(t *testing.T) {
			db := newTestDB(t)
			svc := booking.New(db)
			hosts := []string{seedHost(t, db), seedHost(t, db)}
			events := []string{seedEventType(t, db, hosts[0]), seedEventType(t, db, hosts[0])}
			var wg sync.WaitGroup
			start := make(chan struct{})
			outcomes := make(chan error, 6)
			for i := range cap(outcomes) {
				wg.Go(func() {
					<-start
					_, err := svc.Create(t.Context(), booking.CreateParams{
						EventTypeID: events[i%2], HostIDs: hosts[:tc.hosts], RoutingMode: tc.mode, RRStrategy: tc.strategy,
						StartAt: slot(10, 0), EndAt: slot(10, 30), Organizer: booking.Attendee{Name: "Guest", Email: "guest@example.invalid"},
					})
					outcomes <- err
				})
			}
			close(start)
			wg.Wait()
			close(outcomes)
			winners := 0
			for err := range outcomes {
				if err == nil {
					winners++
				} else if !errors.Is(err, booking.ErrDoubleBooked) {
					t.Fatal(err)
				}
			}
			var seats, distinct, meetings int
			if err := db.QueryRow("SELECT count(*), count(DISTINCT user_id), count(DISTINCT booking_id) FROM booking_hosts").Scan(&seats, &distinct, &meetings); err != nil {
				t.Fatal(err)
			}
			if winners != tc.winners || meetings != winners || seats != tc.hosts || seats != distinct {
				t.Fatalf("winners=%d meetings=%d seats=%d distinct hosts=%d", winners, meetings, seats, distinct)
			}
		})
	}
}

func TestRavenRespectsExistingCalnodeBuffers(t *testing.T) {
	db := newTestDB(t)
	host := seedHost(t, db)
	event := seedEventType(t, db, host)
	if _, err := db.Exec("UPDATE event_types SET buffer_before_minutes=15,buffer_after_minutes=30 WHERE id=?", event); err != nil {
		t.Fatal(err)
	}
	svc := booking.New(db)
	b, err := svc.Create(t.Context(), booking.CreateParams{EventTypeID: event, HostIDs: []string{host}, StartAt: slot(10, 0), EndAt: slot(10, 30), Organizer: booking.Attendee{Name: "Guest", Email: "guest@example.invalid"}})
	if err != nil {
		t.Fatal(err)
	}
	reserve := func(id string, at time.Time, dry bool) error {
		_, err := svc.ReserveCapacity(t.Context(), booking.CapacityCommand{ID: id, Scope: "other-client", DryRun: dry, Items: []booking.CapacityItem{{
			ID: id, Session: id, Start: at, End: at.Add(15 * time.Minute), SeatLimit: 1, Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}},
		}}})
		return err
	}
	for _, at := range []time.Time{slot(9, 45), slot(10, 30), slot(10, 45)} {
		for _, dry := range []bool{true, false} {
			if err := reserve(at.Format("1504"), at, dry); !errors.Is(err, booking.ErrDoubleBooked) {
				t.Fatalf("Raven hold at %s dry=%v: %v", at, dry, err)
			}
		}
	}
	for _, at := range []time.Time{slot(9, 30), slot(11, 0)} {
		if err := reserve(at.Format("1504"), at, false); err != nil {
			t.Fatalf("touching boundary at %s: %v", at, err)
		}
	}
	if err := svc.CancelByID(t.Context(), b.ID, "cancelled"); err != nil {
		t.Fatal(err)
	}
	if err := reserve("released", slot(10, 45), false); err != nil {
		t.Fatalf("cancelled booking retained its buffer: %v", err)
	}
}

func TestConcurrentCrossEventBuffers(t *testing.T) {
	db := newTestDB(t)
	host := seedHost(t, db)
	first, second := seedEventType(t, db, host), seedEventType(t, db, host)
	if _, err := db.Exec("UPDATE event_types SET buffer_after_minutes=15 WHERE id=?", first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE event_types SET buffer_before_minutes=15 WHERE id=?", second); err != nil {
		t.Fatal(err)
	}
	// Both calls fit individually. Their combined margins overlap by 15
	// minutes, so either order must commit exactly one reservation.
	svc := booking.New(db)
	begin := make(chan struct{})
	results := make(chan error, 2)
	for _, item := range []struct {
		id string
		at time.Time
	}{{first, slot(10, 0)}, {second, slot(10, 45)}} {
		go func() {
			<-begin
			_, err := svc.Create(t.Context(), booking.CreateParams{EventTypeID: item.id, HostIDs: []string{host}, StartAt: item.at, EndAt: item.at.Add(30 * time.Minute), Organizer: booking.Attendee{Name: "Guest", Email: "guest@example.invalid"}})
			results <- err
		}()
	}
	close(begin)
	a, b := <-results, <-results
	if !(a == nil && errors.Is(b, booking.ErrDoubleBooked) || b == nil && errors.Is(a, booking.ErrDoubleBooked)) {
		t.Fatalf("overlapping buffered bookings: %v, %v", a, b)
	}
}
