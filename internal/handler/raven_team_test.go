package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
)

type ravenTeamFixture struct {
	*inviteFixture
	id, owner string
	known     []string
	timing    struct{ Notice, Horizon, Interval, Before, After int }
}

type ravenFeed struct {
	Published bool
	Active    bool
	Strategy  string `json:"rr_strategy"`
	Team      []ravenHost
	Items     []struct {
		Seq     int64
		ID      string
		Host    string   `json:"host_id"`
		CoHosts []string `json:"co_host_ids"`
	}
}

func newRavenTeam(t *testing.T, mode string, people ...string) *ravenTeamFixture {
	t.Helper()
	f := &ravenTeamFixture{inviteFixture: newInviteFixture(t, true)}
	f.guestEvent(t)
	if err := f.h.db.QueryRow(`SELECT id,user_id,min_notice_minutes,max_future_days,slot_interval_minutes,buffer_before_minutes,buffer_after_minutes FROM event_types WHERE slug='guest-list'`).
		Scan(&f.id, &f.owner, &f.timing.Notice, &f.timing.Horizon, &f.timing.Interval, &f.timing.Before, &f.timing.After); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO users(id,email,name,iana_timezone,is_admin) VALUES('svc','svc@example.invalid','Service','UTC',1)`)
	for _, id := range people {
		f.exec(t, `INSERT INTO users(id,email,name,iana_timezone,is_admin) VALUES(?,?,?,'UTC',0)`, id, id+"@example.invalid", id)
		f.exec(t, `INSERT INTO availability_rules(id,user_id,day_of_week,start_time,end_time) SELECT lower(hex(randomblob(16))),?2,day_of_week,start_time,end_time FROM availability_rules WHERE user_id=?1`, f.owner, id)
	}
	if rec := f.do(t, f.h.PatchEventType, "PATCH", "/v1/event-types/guest-list", fmt.Sprintf(`{"routing_mode":%q}`, mode)); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	return f
}

func (f *ravenTeamFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.h.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *ravenTeamFixture) setHosts(t *testing.T, want int, role string, ids ...string) {
	t.Helper()
	hosts := []map[string]any{}
	for i, id := range ids {
		hosts = append(hosts, map[string]any{"user_id": id, "role": role, "priority": i + 1})
	}
	body, _ := json.Marshal(map[string]any{"hosts": hosts})
	if rec := f.do(t, f.h.SetEventTypeHosts, "PUT", "/v1/event-types/guest-list", string(body)); rec.Code != want {
		t.Fatalf("set hosts %v: want %d got %d %s", ids, want, rec.Code, rec.Body.String())
	}
}

// ask calls the private feed as Raven does.
func (f *ravenTeamFixture) ask(t *testing.T, want int, publish bool, after int64, routing string, ids ...string) ravenFeed {
	t.Helper()
	args := map[string]any{"event": f.id, "host": f.owner, "slug": "guest-list", "duration": 30, "after": after}
	if routing != "" {
		args["team"] = map[string]any{"routing": routing, "hosts": ids, "known": f.known}
	}
	if publish {
		args["timing"] = f.timing
		args["publish"] = map[string]any{"origin": "https://book.team.example", "max_guests": 2}
	}
	body, _ := json.Marshal(args)
	// Raven has its own service account, which can never be a host.
	f.exec(t, `UPDATE api_keys SET raven_only=1,user_id='svc'`)
	defer f.exec(t, `UPDATE api_keys SET raven_only=0,user_id=?`, f.owner)
	rec := f.do(t, f.h.RavenBookings, "POST", "/v1/raven/bookings", string(body))
	var got ravenFeed
	if rec.Code != want || want == 200 && json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("feed: want %d got %d %s", want, rec.Code, rec.Body.String())
	}
	return got
}

// book reserves one hour for several guests at the same moment.
func (f *ravenTeamFixture) book(hour, count int) []int {
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Duration(72+hour) * time.Hour)
	codes := make([]int, count)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			body, _ := json.Marshal(map[string]any{"event_type_slug": "guest-list", "name": "Guest", "email": fmt.Sprintf("g%d-%d@example.invalid", hour, i), "start_at": start, "timezone": "UTC"})
			rec := httptest.NewRecorder()
			f.h.CreateBooking(rec, httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(string(body))))
			codes[i] = rec.Code
		})
	}
	wg.Wait()
	slices.Sort(codes)
	return codes
}

func TestRavenRoundRobinPage(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana", "ben", "cam")
	f.setHosts(t, 200, "rotation", f.owner, "ana")
	pinned := func() (n int) {
		t.Helper()
		if err := f.h.db.QueryRow(`SELECT count(*) FROM raven_page_hosts WHERE event_type_id=?`, f.id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// A page that has never been live must match exactly before anyone is agreed.
	for _, ids := range [][]string{{f.owner}, {f.owner, "ana", "ben"}, {f.owner, "ben"}} {
		if f.ask(t, 200, true, 0, "round_robin", ids...).Published || pinned() != 0 {
			t.Fatal("published a different team", ids)
		}
	}
	f.ask(t, 422, true, 0, "collective", f.owner, "ana")
	f.ask(t, 422, true, 0, "")
	f.ask(t, 400, true, 0, "round_robin")
	f.ask(t, 400, true, 0, "round_robin", f.owner, "ana", "ana")
	got := f.ask(t, 200, true, 0, "round_robin", f.owner, "ana")
	if !got.Published || got.Strategy != "even" || len(got.Team) != 2 || got.Team[0].ID != f.owner || pinned() != 2 {
		t.Fatalf("not published: %+v", got)
	}

	// Two people means two simultaneous guests, never three.
	if codes := f.book(10, 5); !slices.Equal(codes, []int{201, 201, 409, 409, 409}) {
		t.Fatal("simultaneous guests", codes)
	}
	items := f.ask(t, 200, false, 0, "round_robin", f.owner, "ana").Items
	if len(items) != 2 || items[0].Host == items[1].Host {
		t.Fatalf("guests share a host: %+v", items)
	}

	// A new colleague is agreed first, then added to the event, then live.
	f.setHosts(t, 409, "rotation", f.owner, "ana", "ben")
	f.setHosts(t, 409, "required", f.owner, "ana")
	if f.ask(t, 200, true, 0, "round_robin", f.owner, "ana", "ben").Published {
		t.Fatal("confirmed a team the event does not have")
	}
	f.setHosts(t, 200, "rotation", f.owner, "ana", "ben")
	if !f.ask(t, 200, true, 0, "round_robin", f.owner, "ana", "ben").Published {
		t.Fatal("new colleague not published")
	}
	if rec := f.do(t, f.h.PatchEventType, "PATCH", "/v1/event-types/guest-list", `{"routing_mode":"collective"}`); rec.Code != 409 {
		t.Fatal("published routing changed", rec.Code)
	}

	// Reassignment stays inside the agreed team and reaches Raven.
	last := items[1].Seq
	if _, err := f.h.bookingSvc.ReassignHost(t.Context(), items[0].ID, "cam"); !errors.Is(err, booking.ErrPageHost) {
		t.Fatal("gave the booking to someone Raven does not know", err)
	}
	if _, err := f.h.bookingSvc.ReassignHost(t.Context(), items[0].ID, "ben"); err != nil {
		t.Fatal(err)
	}
	moved := f.ask(t, 200, false, last, "round_robin", f.owner, "ana", "ben").Items
	if len(moved) != 1 || moved[0].ID != items[0].ID || moved[0].Host != "ben" {
		t.Fatalf("reassignment missing from feed: %+v", moved)
	}

	// An archived colleague gets nothing new, and their bookings still sync.
	f.exec(t, `UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id='ben'`)
	if codes := f.book(14, 4); !slices.Equal(codes, []int{201, 201, 409, 409}) {
		t.Fatal("archived colleague was booked", codes)
	}
	all := f.ask(t, 200, false, 0, "round_robin", f.owner, "ana", "ben")
	if len(all.Items) != 4 {
		t.Fatalf("lost bookings: %+v", all.Items)
	}
	if f.ask(t, 200, true, 0, "round_robin", f.owner, "ana", "ben").Published {
		t.Fatal("published an archived colleague")
	}
	if !f.ask(t, 200, true, 0, "round_robin", f.owner, "ana").Published {
		t.Fatal("could not continue without the archived colleague")
	}

	// The first owner can hand the live page to a colleague and leave it.
	transfer := func(to string) int {
		req := fmt.Sprintf(`{"expected_owner_id":%q,"new_owner_id":%q}`, f.owner, to)
		return f.do(t, f.h.TransferEventType, "POST", "/v1/event-types/guest-list", req).Code
	}
	if code := transfer("cam"); code != 409 {
		t.Fatal("moved a page to someone outside its team", code)
	}
	if code := transfer("ben"); code != 409 {
		t.Fatal("moved a page to someone who has left its team", code)
	}
	f.exec(t, `INSERT INTO availability_rules(id,user_id,event_type_id,day_of_week,start_time,end_time) VALUES('own-hours',?,?,1,'05:00','06:00')`, f.owner, f.id)
	if code := transfer("ana"); code != 200 {
		t.Fatal("owner cannot leave the team", code)
	}
	var hours, page string
	if err := f.h.db.QueryRow(`SELECT (SELECT user_id FROM availability_rules WHERE id='own-hours'),(SELECT host_id FROM raven_fixed_pages WHERE event_type_id=?)`, f.id).Scan(&hours, &page); err != nil {
		t.Fatal(err)
	}
	if hours != f.owner || page != "ana" {
		t.Fatal("transfer moved personal hours or kept the first owner", hours, page)
	}
	f.setHosts(t, 200, "rotation", "ana")
	if !f.ask(t, 200, true, 0, "round_robin", "ana").Published {
		t.Fatal("could not share without the first owner")
	}
	if n := len(f.ask(t, 200, false, 0, "round_robin").Items); n != 4 {
		t.Fatal("lost the first owner's bookings", n)
	}
}

// Raven never agreed to a colleague who was archived when the page was shared.
func TestRavenTeamRestoredMember(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana", "cam")
	f.setHosts(t, 200, "rotation", f.owner, "ana", "cam")
	f.exec(t, `UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id='cam'`)
	if !f.ask(t, 200, true, 0, "round_robin", f.owner, "ana").Published {
		t.Fatal("not published")
	}
	f.exec(t, `UPDATE users SET archived_at=NULL WHERE id='cam'`)
	if codes := f.book(10, 4); !slices.Equal(codes, []int{201, 201, 409, 409}) {
		t.Fatal("booked a colleague Raven does not know", codes)
	}
	if n := len(f.ask(t, 200, false, 0, "round_robin").Items); n != 2 {
		t.Fatal("feed stopped", n)
	}
	if f.ask(t, 200, true, 0, "round_robin", f.owner, "ana").Published {
		t.Fatal("confirmed a team that no longer matches")
	}
}

// Dropping someone from the team is final until Raven agrees to them again.
func TestRavenTeamDroppedMember(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana", "ben")
	f.setHosts(t, 200, "rotation", f.owner, "ana", "ben")
	f.ask(t, 200, true, 0, "round_robin", f.owner, "ana", "ben")
	if codes := f.book(10, 3); !slices.Equal(codes, []int{201, 201, 201}) {
		t.Fatal(codes)
	}
	f.exec(t, `UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id='ben'`)
	if !f.ask(t, 200, true, 0, "round_robin", f.owner, "ana").Published {
		t.Fatal("not published")
	}
	f.exec(t, `UPDATE users SET archived_at=NULL WHERE id='ben'`)
	if codes := f.book(14, 4); !slices.Equal(codes, []int{201, 201, 409, 409}) {
		t.Fatal("booked a colleague Raven dropped", codes)
	}
	f.setHosts(t, 409, "rotation", f.owner, "ana", "ben")
	items := f.ask(t, 200, false, 0, "round_robin").Items
	if len(items) != 5 {
		t.Fatal("lost the dropped colleague's booking", len(items))
	}
	if _, err := f.h.bookingSvc.ReassignHost(t.Context(), items[4].ID, "ben"); !errors.Is(err, booking.ErrPageHost) {
		t.Fatal("gave a booking to a colleague Raven dropped", err)
	}
	// Swapping one colleague for another works without an extra step.
	f.setHosts(t, 200, "rotation", f.owner, "ana")
	if f.ask(t, 200, true, 0, "round_robin", f.owner, "ben").Published {
		t.Fatal("confirmed a team the event does not have")
	}
	f.setHosts(t, 200, "rotation", f.owner, "ben")
	if !f.ask(t, 200, true, 0, "round_robin", f.owner, "ben").Published {
		t.Fatal("could not swap colleagues")
	}
}

// A page belongs to someone on its team, and any admin can hand it over.
func TestRavenTeamOwner(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana", "ben")
	f.setHosts(t, 200, "rotation", "ana", "ben")
	if f.ask(t, 200, true, 0, "round_robin", "ana", "ben").Published {
		t.Fatal("published a page owned by someone outside the team")
	}
	f.exec(t, `UPDATE event_types SET user_id='ana' WHERE id=?`, f.id)
	if !f.ask(t, 200, true, 0, "round_robin", "ana", "ben").Published {
		t.Fatal("not published")
	}
	if rec := f.do(t, f.h.TransferEventType, "POST", "/v1/event-types/guest-list", `{"expected_owner_id":"ana","new_owner_id":"ben"}`); rec.Code != 200 {
		t.Fatal("admin could not move a colleague's page", rec.Code, rec.Body.String())
	}
}

// Raven can place earlier bookings again after a rollback cleared the list.
func TestRavenTeamSharedAgainAfterRollback(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana", "ben")
	f.setHosts(t, 200, "rotation", f.owner, "ana")
	f.ask(t, 200, true, 0, "round_robin", f.owner, "ana")
	f.book(10, 2)
	f.exec(t, `UPDATE users SET archived_at=CURRENT_TIMESTAMP WHERE id='ana'`)
	f.exec(t, `DELETE FROM raven_fixed_pages`)
	f.known = nil
	f.ask(t, 422, true, 0, "round_robin", f.owner)
	f.known = []string{"ana"}
	if !f.ask(t, 200, true, 0, "round_robin", f.owner).Published {
		t.Fatal("could not share again")
	}
	if n := len(f.ask(t, 200, false, 0, "round_robin").Items); n != 2 {
		t.Fatal("earlier bookings missing", n)
	}
}

func TestRavenCollectivePage(t *testing.T) {
	f := newRavenTeam(t, "collective", "ana", "ben")
	f.setHosts(t, 200, "required", f.owner, "ana")
	if !f.ask(t, 200, true, 0, "collective", f.owner, "ana").Published {
		t.Fatal("not published")
	}
	if codes := f.book(10, 4); !slices.Equal(codes, []int{201, 409, 409, 409}) {
		t.Fatal("simultaneous guests", codes)
	}
	items := f.ask(t, 200, false, 0, "collective", f.owner, "ana").Items
	if len(items) != 1 || items[0].Host != f.owner || !slices.Equal(items[0].CoHosts, []string{"ana"}) {
		t.Fatalf("missing co-host: %+v", items)
	}
	f.ask(t, 200, true, 0, "collective", f.owner, "ana", "ben")
	if _, err := f.h.bookingSvc.ReassignSeat(context.Background(), items[0].ID, booking.SeatChange{FromHostID: "ana", ToHostID: "ben"}); err != nil {
		t.Fatal(err)
	}
	moved := f.ask(t, 200, false, items[0].Seq, "collective", f.owner, "ana", "ben").Items
	if len(moved) != 1 || moved[0].Host != f.owner || !slices.Equal(moved[0].CoHosts, []string{"ben"}) {
		t.Fatalf("co-host change missing from feed: %+v", moved)
	}
}

func TestRavenTeamRejectsRolesItCannotShow(t *testing.T) {
	f := newRavenTeam(t, "round_robin", "ana")
	body := fmt.Sprintf(`{"hosts":[{"user_id":%q,"role":"rotation","priority":1},{"user_id":"ana","role":"required","priority":2}]}`, f.owner)
	if rec := f.do(t, f.h.SetEventTypeHosts, "PUT", "/v1/event-types/guest-list", body); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if f.ask(t, 200, true, 0, "round_robin", f.owner, "ana").Published {
		t.Fatal("published someone who joins every rotation meeting")
	}
}
