package booking_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/calnode/calnode/internal/booking"
)

func TestRavenCapacity_crossClientRaceAndNativeBypass(t *testing.T) {
	database := newTestDB(t)
	service := booking.New(database)
	host := seedHost(t, database)
	event := seedEventType(t, database, host)
	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for _, scope := range []string{"client-a", "client-b"} {
		wg.Go(func() {
			_, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: scope, Scope: scope, Items: []booking.CapacityItem{{ID: scope, Session: scope, SeatLimit: 1, Start: slot(9, 0), End: slot(10, 0), Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}}})
			outcomes <- err
		})
	}
	wg.Wait()
	close(outcomes)
	success, conflict := 0, 0
	for err := range outcomes {
		if err == nil {
			success++
		} else if errors.Is(err, booking.ErrDoubleBooked) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("success=%d conflict=%d", success, conflict)
	}
	_, err := service.Create(context.Background(), booking.CreateParams{EventTypeID: event, HostIDs: []string{host}, StartAt: slot(9, 30), EndAt: slot(10, 0), Organizer: booking.Attendee{Name: "Test", Email: "native@example.invalid"}})
	if !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("native path bypassed reservation: %v", err)
	}
	// Exact adjacency remains available even when native RFC3339 precision differs.
	_, err = service.Create(context.Background(), booking.CreateParams{EventTypeID: event, HostIDs: []string{host}, StartAt: slot(10, 0), EndAt: slot(10, 30), Organizer: booking.Attendee{Name: "Test", Email: "native@example.invalid"}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRavenCapacity_atomicVisitReplayAndReplacement(t *testing.T) {
	database := newTestDB(t)
	service := booking.New(database)
	host := seedHost(t, database)
	item := func(id string, h int) booking.CapacityItem {
		return booking.CapacityItem{ID: id, Session: id, SeatLimit: 1, Start: slot(h, 0), End: slot(h+1, 0), Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}
	}
	first := booking.CapacityCommand{ID: "first", Scope: "a", Items: []booking.CapacityItem{item("one", 9), item("two", 10)}}
	result, err := service.ReserveCapacity(context.Background(), first)
	if err != nil || len(result.IDs) != 2 {
		t.Fatalf("initial: %v %v", result, err)
	}
	if _, err = service.ReserveCapacity(context.Background(), first); err != nil {
		t.Fatalf("replay: %v", err)
	}
	changed := first
	changed.Items = []booking.CapacityItem{item("one", 11)}
	if _, err = service.ReserveCapacity(context.Background(), changed); !errors.Is(err, booking.ErrCapacityCommand) {
		t.Fatalf("changed replay accepted: %v", err)
	}
	_, err = service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "busy", Scope: "b", Items: []booking.CapacityItem{item("busy", 12)}})
	if err != nil {
		t.Fatal(err)
	}
	replacement := booking.CapacityCommand{ID: "replace", Scope: "a", Replace: []string{"one", "two"}, Items: []booking.CapacityItem{item("one", 11), item("two", 12)}}
	if _, err = service.ReserveCapacity(context.Background(), replacement); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("partial replacement accepted: %v", err)
	}
	var count int
	database.QueryRow("SELECT count(*) FROM raven_capacity_items WHERE id IN('one','two') AND start_at<'2026-06-15T11:00:00Z'").Scan(&count)
	if count != 2 {
		t.Fatalf("old visit lost after failure: %d", count)
	}
	replacement.Items = []booking.CapacityItem{item("one", 14), item("two", 15)}
	replacement.DryRun = true
	if _, err = service.ReserveCapacity(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	database.QueryRow("SELECT count(*) FROM raven_capacity_items WHERE id='one' AND start_at<'2026-06-15T11:00:00Z'").Scan(&count)
	if count != 1 {
		t.Fatal("dry run mutated capacity")
	}
	replacement.DryRun = false
	if _, err = service.ReserveCapacity(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "cancel", Scope: "a", Replace: []string{"one", "two"}}); err != nil {
		t.Fatal(err)
	}
}

func TestRavenCapacity_classSeatsAndResourceSessions(t *testing.T) {
	database := newTestDB(t)
	service := booking.New(database)
	host := seedHost(t, database)
	reserve := func(id, session string) error {
		_, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: id, Scope: "a", Items: []booking.CapacityItem{{ID: id, Session: session, SeatLimit: 2, Start: slot(9, 0), End: slot(10, 0), Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}, {Key: "resource:room", Capacity: 1}}}}})
		return err
	}
	if err := reserve("seat-one", "class-one"); err != nil {
		t.Fatal(err)
	}
	if err := reserve("seat-two", "class-one"); err != nil {
		t.Fatalf("second seat should share the host and room: %v", err)
	}
	if err := reserve("seat-three", "class-one"); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("class over capacity: %v", err)
	}
	if err := reserve("other-event", "other-session"); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatalf("shared person or resource reused: %v", err)
	}
}

func TestRavenCapacityImportsExistingOverlapsWithoutReopeningCapacity(t *testing.T) {
	database := newTestDB(t)
	service := booking.New(database)
	host := seedHost(t, database)
	for index, window := range [][2]int{{9, 10}, {9, 11}} {
		id := fmt.Sprintf("legacy:%d", index)
		_, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: id, Scope: "raven-native", Items: []booking.CapacityItem{{ID: id, Session: id, SeatLimit: 1, Start: slot(window[0], 0), End: slot(window[1], 0), Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "new", Scope: "client", Items: []booking.CapacityItem{{ID: "new", Session: "new", SeatLimit: 1, Start: slot(10, 0), End: slot(10, 30), Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}}})
	if !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatal("legacy overlap did not block new capacity", err)
	}
}

func TestRavenCapacitySharesPhysicalProviderCalendarWithNativeBookings(t *testing.T) {
	database := newTestDB(t)
	service := booking.New(database)
	one, two := seedHost(t, database), seedHost(t, database)
	for _, host := range []string{one, two} {
		if _, err := database.Exec(`INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination) VALUES(?,?,'google','shared@example.invalid','primary',1,1)`, host, host); err != nil {
			t.Fatal(err)
		}
	}
	_, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "raven", Scope: "client-a", Items: []booking.CapacityItem{{ID: "raven", Session: "raven", SeatLimit: 1, Start: slot(9, 0), End: slot(10, 0), Keys: []booking.CapacityKey{{Key: "person:" + one, Capacity: 1}}}}})
	if err != nil {
		t.Fatal(err)
	}
	event := seedEventType(t, database, two)
	_, err = service.Create(context.Background(), booking.CreateParams{EventTypeID: event, HostIDs: []string{two}, StartAt: slot(9, 30), EndAt: slot(10, 30), Organizer: booking.Attendee{Name: "Test", Email: "test@example.invalid", IANATimezone: "UTC"}})
	if !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatal("native bypassed shared calendar", err)
	}
	_, err = service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "other", Scope: "client-b", Items: []booking.CapacityItem{{ID: "other", Session: "other", SeatLimit: 1, Start: slot(9, 30), End: slot(10, 30), Keys: []booking.CapacityKey{{Key: "person:" + two, Capacity: 1}}}}})
	if !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatal("Raven bypassed shared calendar", err)
	}
}

func TestRavenCapacityRetainsOldWindowsUntilCanonicalCommit(t *testing.T) {
	database := newTestDB(t)
	service := booking.New(database)
	host := seedHost(t, database)
	item := func(id string, hour int) booking.CapacityItem {
		return booking.CapacityItem{ID: id, Session: id, SeatLimit: 1, Start: slot(hour, 0), End: slot(hour+1, 0), Keys: []booking.CapacityKey{{Key: "person:" + host, Capacity: 1}}}
	}
	if _, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "original", Scope: "a", Items: []booking.CapacityItem{item("booking", 9)}}); err != nil {
		t.Fatal(err)
	}
	move := booking.CapacityCommand{ID: "move", Scope: "a", Replace: []string{"booking"}, Items: []booking.CapacityItem{item("booking", 11)}, RetainReplaced: true}
	if _, err := service.ReserveCapacity(context.Background(), move); err != nil {
		t.Fatal(err)
	}
	for _, hour := range []int{9, 11} {
		_, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: fmt.Sprint("other", hour), Scope: "b", Items: []booking.CapacityItem{item(fmt.Sprint("other", hour), hour)}})
		if !errors.Is(err, booking.ErrDoubleBooked) {
			t.Fatal("pending move released a protected window", hour, err)
		}
	}
	if err := service.FinalizeCapacity(context.Background(), "move", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "released-old", Scope: "b", Items: []booking.CapacityItem{item("released-old", 9)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReserveCapacity(context.Background(), move); err != nil {
		t.Fatal("same-key replay changed the finalized move", err)
	}
	if _, err := service.ReserveCapacity(context.Background(), booking.CapacityCommand{ID: "cancel", Scope: "a", Replace: []string{"booking"}, RetainReplaced: true}); err != nil {
		t.Fatal(err)
	}
	probe := booking.CapacityCommand{ID: "released-new", Scope: "b", Items: []booking.CapacityItem{item("released-new", 11)}}
	if _, err := service.ReserveCapacity(context.Background(), probe); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Fatal("pending cancellation released its window", err)
	}
	if err := service.FinalizeCapacity(context.Background(), "cancel", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReserveCapacity(context.Background(), probe); err != nil {
		t.Fatal(err)
	}
}
