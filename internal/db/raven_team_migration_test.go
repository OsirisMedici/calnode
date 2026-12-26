package db_test

import (
	"testing"

	"github.com/pressly/goose/v3"
)

// Rolling back releases team pages, because the earlier version could only
// protect them as fixed pages. Fixed pages and every booking stay as they were.
func TestMigrateRavenTeamPages(t *testing.T) {
	database := migrateTo70WithInviteModes(t)
	if err := goose.UpTo(database, "migrations", 92); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := database.Exec(query); err != nil {
			t.Fatal(query, err)
		}
	}
	count := func(query string, want int) {
		t.Helper()
		var got int
		if err := database.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %d want %d err %v", query, got, want, err)
		}
	}
	exec(`INSERT INTO users(id,email,name,iana_timezone) VALUES('team-a','a@example.invalid','A','UTC'),('team-b','b@example.invalid','B','UTC')`)
	exec(`INSERT INTO event_types(id,user_id,slug,name,duration_minutes,routing_mode) VALUES('team','team-a','team','Team',30,'round_robin'),('solo','team-a','solo','Solo',30,'fixed')`)
	exec(`INSERT INTO raven_fixed_pages(event_type_id,host_id) VALUES('team','team-a'),('solo','team-a')`)
	exec(`INSERT INTO raven_page_hosts(event_type_id,host_id) VALUES('team','team-a'),('team','team-b')`)
	blocked := func(query string) {
		t.Helper()
		if _, err := database.Exec(query); err == nil {
			t.Fatal("allowed", query)
		}
	}
	blocked(`UPDATE event_types SET routing_mode='collective' WHERE id='team'`)
	blocked(`UPDATE event_types SET user_id='team-b' WHERE id='solo'`)
	exec(`UPDATE event_types SET user_id='team-b' WHERE id='team'`)
	exec(`UPDATE raven_page_hosts SET offered=0 WHERE host_id='team-a'`)
	blocked(`UPDATE event_types SET user_id='team-a' WHERE id='team'`)

	if err := goose.DownTo(database, "migrations", 91); err != nil {
		t.Fatal(err)
	}
	count(`SELECT count(*) FROM raven_fixed_pages WHERE event_type_id='solo'`, 1)
	count(`SELECT count(*) FROM raven_fixed_pages WHERE event_type_id='team'`, 0)
	count(`SELECT count(*) FROM bookings`, 2)
	exec(`UPDATE event_types SET is_active=0,slug='renamed' WHERE id='team'`)
	blocked(`UPDATE event_types SET slug='other' WHERE id='solo'`)
	if err := goose.UpTo(database, "migrations", 92); err != nil {
		t.Fatal(err)
	}
	count(`SELECT count(*) FROM raven_page_hosts`, 0)
	count(`SELECT count(*) FROM pragma_foreign_key_check`, 0)
	blocked(`UPDATE event_types SET slug='other' WHERE id='solo'`)
}
