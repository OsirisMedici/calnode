package db_test

import (
	"testing"

	"github.com/pressly/goose/v3"
)

func TestMigrateConferenceDelivery(t *testing.T) {
	database := migrateTo70WithInviteModes(t)
	if err := goose.UpTo(database, "migrations", 90); err != nil {
		t.Fatal(err)
	}
	count := func(query string, want int) {
		t.Helper()
		var got int
		if err := database.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %d want %d err %v", query, got, want, err)
		}
	}
	// Old bookings without proof of a linkless invitation are not re-mailed.
	count(`SELECT count(*) FROM booking_link_mail`, 0)
	if _, err := database.Exec(`INSERT INTO booking_link_mail(booking_id,attendee_id,revision,host_id,organizer,mode)
    SELECT id,'a-1',updated_at,host_id,'sender@example.invalid',invite_delivery FROM bookings WHERE id='b-cn'`); err != nil {
		t.Fatal(err)
	}
	count(`SELECT count(*) FROM jobs WHERE type='conference.invite'`, 1)
	if err := goose.DownTo(database, "migrations", 89); err != nil {
		t.Fatal(err)
	}
	count(`SELECT count(*) FROM jobs WHERE type='conference.invite'`, 0)
	count(`SELECT count(*) FROM bookings`, 2)
	count(`SELECT count(*) FROM booking_attendees`, 1)
	if err := goose.UpTo(database, "migrations", 90); err != nil {
		t.Fatal(err)
	}
	count(`SELECT count(*) FROM booking_link_mail`, 0)
	count(`SELECT count(*) FROM pragma_foreign_key_check`, 0)
}
