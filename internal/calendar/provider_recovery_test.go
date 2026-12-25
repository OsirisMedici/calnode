package calendar

import (
	"testing"
	"time"
)

func TestMissingConflictProviderBlocksOnlyCheckedCalendars(t *testing.T) {
	db := newTestDB(t)
	seedConn(t, db, "id", "u1", "google", "example@test.invalid", 1, 1)
	svc := NewService(db)
	check := func() error {
		_, err := svc.FreeBusy(t.Context(), "u1", time.Now(), time.Now().Add(time.Hour))
		return err
	}
	if err := check(); err == nil {
		t.Fatal("silently missing conflict provider")
	}
	if _, err := db.Exec(`INSERT INTO connection_calendars(id,user_id,provider,account_email,calendar_id,check_conflicts,is_destination)
    VALUES('cc','u1','google','example@test.invalid','work',0,1)`); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
}
