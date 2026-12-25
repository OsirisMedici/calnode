package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/slots"
)

type unavailableInviteMailer struct{}

func (unavailableInviteMailer) Send(context.Context, mailer.Message) error {
	return errors.New("synthetic delivery failed")
}

func adminCall(h *handler.Handler, fn http.HandlerFunc, key, method, path, id, body string) *httptest.ResponseRecorder {
	req := authReq(method, path, body, key)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h.RequireAuth(fn)(rec, req)
	return rec
}

func TestMemberAdminInviteRetryAndClaim(t *testing.T) {
	h, db, owner, _ := setupWorkspaceWithDB(t)
	h.SetMailer(unavailableInviteMailer{}, "https://calendar.example.invalid")
	create := func(addr string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.RequireAuth(h.CreateInvite)(rec, createInviteReq(addr, owner))
		return rec
	}
	for _, addr := range []string{"not-an-email", "Ada <ada@example.invalid>"} {
		mustStatus(t, create(addr), 400, "invalid mailbox")
	}
	first := mustCreated(t, create("ADA@example.invalid"), "create invite")
	if first["email_sent"] != false {
		t.Fatal("failed mail reported as sent")
	}
	id := first["id"].(string)
	resend := func() *httptest.ResponseRecorder {
		return adminCall(h, h.ResendInvite, owner, "POST", "/v1/invites/"+id+"/resend", id, "")
	}
	// A failed replacement must not consume the still usable original link.
	calendarCheckExec(t, db, `CREATE TRIGGER broken_invite BEFORE INSERT ON invite_tokens BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
	mustStatus(t, resend(), 500, "failed replacement")
	calendarCheckExec(t, db, `DROP TRIGGER broken_invite`)
	sink := &stubMailer{}
	h.SetMailer(sink, "https://calendar.example.invalid")
	rec := resend()
	mustStatus(t, rec, 200, "resend")
	var second map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second["email_sent"] != true || len(sink.lastMsg.To) != 1 || sink.lastMsg.To[0] != "ada@example.invalid" || !strings.Contains(sink.lastMsg.Text, second["invite_url"].(string)) {
		t.Fatal("wrong email or link")
	}
	claim := func(invite map[string]any, tz string) *httptest.ResponseRecorder {
		parts := strings.Split(invite["invite_url"].(string), "/")
		token := parts[len(parts)-1]
		req := httptest.NewRequest("POST", "/v1/invites/"+token+"/claim", strings.NewReader(fmt.Sprintf(`{"name":"Ada","timezone":%q,"password":"synthetic-only-password","role":"admin","email":"other@example.invalid"}`, tz)))
		req.SetPathValue("token", token)
		r := httptest.NewRecorder()
		h.ClaimInvite(r, req)
		return r
	}
	mustStatus(t, claim(first, "UTC"), 404, "superseded link")
	mustStatus(t, claim(second, "Invalid/Zone"), 400, "invalid timezone")
	got := mustCreated(t, claim(second, "Asia/Kolkata"), "valid retry")
	mustStatus(t, claim(second, "UTC"), 404, "replay")
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM users WHERE id=? AND email='ada@example.invalid' AND iana_timezone='Asia/Kolkata' AND is_admin=0 AND is_owner=0`, got["user_id"]).Scan(&count); err != nil || count != 1 {
		t.Fatalf("claimed member: count=%d, err=%v", count, err)
	}
}

func TestMemberAdminTransferAndRestore(t *testing.T) {
	h, db, key, old := setupWorkspaceWithDB(t)
	calendarCheckExec(t, db, `INSERT INTO users (id,email,name,iana_timezone,archived_at) VALUES ('next','next@example.invalid','Next','UTC','2024-01-02')`)
	calendarCheckExec(t, db, `INSERT INTO api_keys (id,user_id,name,key_hash,created_at) VALUES ('key','next','test',?,'2024-01-01')`, sha256HexForTest("next-key"))
	transfer := func(actor, id string) *httptest.ResponseRecorder {
		return adminCall(h, h.TransferOwnership, actor, "POST", "/v1/users/"+id+"/transfer-ownership", id, "")
	}
	mustStatus(t, transfer(key, "next"), 400, "archived transfer")
	mustStatus(t, adminCall(h, h.RestoreUser, key, "POST", "/v1/users/next/restore", "next", ""), 200, "restore")
	// Capture a second request authenticated just before ownership changes.
	var stale *http.Request
	h.RequireAuth(func(_ http.ResponseWriter, r *http.Request) { stale = r })(httptest.NewRecorder(), authReq("POST", "/v1/users/another/transfer-ownership", "", key))
	if stale == nil {
		t.Fatal("failed to authenticate owner")
	}
	calendarCheckExec(t, db, `INSERT INTO users (id,email,name,iana_timezone) VALUES ('another','another@example.invalid','Another','UTC')`)
	stale.SetPathValue("id", "another")
	mustStatus(t, transfer(key, "next"), 200, "handoff")
	rec := httptest.NewRecorder()
	h.TransferOwnership(rec, stale)
	mustStatus(t, rec, 403, "stale transfer")
	mustStatus(t, adminCall(h, h.SetUserRole, key, "PATCH", "/v1/users/next/role", "next", `{"role":"member"}`), 403, "previous owner demotion")
	mustStatus(t, transfer("next-key", old), 200, "return ownership")
	var count int
	if err := db.QueryRow("SELECT count(*) FROM users WHERE is_owner=1 AND archived_at IS NULL AND is_admin=1").Scan(&count); err != nil || count != 1 {
		t.Fatalf("active owners=%d, err=%v", count, err)
	}
}

func TestMemberAdminCohostOffboarding(t *testing.T) {
	h, db, key, owner := setupWorkspaceWithDB(t)
	calendarCheckExec(t, db, `INSERT INTO users (id,email,name,iana_timezone) VALUES ('co','co@example.invalid','Co','UTC'),('new','new@example.invalid','New','UTC')`)
	calendarCheckExec(t, db, `INSERT INTO api_keys (id,user_id,name,key_hash,created_at) VALUES ('key','co','test',?,'2024-01-01')`, sha256HexForTest("co-key"))
	calendarCheckExec(t, db, `INSERT INTO event_types (id,user_id,slug,name,duration_minutes) VALUES ('et',?,'meeting','Meeting',30)`, owner)
	calendarCheckExec(t, db, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status,external_event_id) VALUES('b','et',?,'2099-01-01T10:00:00Z','2099-01-01T10:30:00Z','confirmed','primary-event')`, owner)
	calendarCheckExec(t, db, `INSERT INTO booking_hosts(id,booking_id,user_id,is_primary,external_event_id,external_calendar_id,external_provider) VALUES('p','b',?,1,'primary-event','p-cal','google'),('c','b','co',0,'co-event','co-cal','google')`, owner)
	archive := func() *httptest.ResponseRecorder {
		return adminCall(h, h.ArchiveUser, key, "POST", "/v1/users/co/archive", "co", "")
	}
	move := func(actor, from, to string) *httptest.ResponseRecorder {
		return adminCall(h, h.ReassignBooking, actor, "POST", "/v1/bookings/b/reassign", "b", fmt.Sprintf(`{"host_id":%q,"from_host_id":%q}`, to, from))
	}
	mustStatus(t, archive(), 409, "upcoming co-host")
	upcoming := adminCall(h, h.ListUserUpcomingBookings, key, "GET", "/v1/users/co/upcoming-bookings", "co", "")
	mustStatus(t, upcoming, 200, "list co-host seat")
	if !strings.Contains(upcoming.Body.String(), `"is_primary":false`) {
		t.Fatal("missing co-host seat")
	}
	mustStatus(t, move("co-key", "co", "new"), 403, "member cannot reassign")
	mustStatus(t, move(key, "co", owner), 409, "cannot replace co-host with primary")
	start := time.Date(2099, 1, 1, 10, 0, 0, 0, time.UTC)
	gc := calendar.NewService(db)
	provider := &conflictCalendar{name: "google", busy: map[string][]slots.Interval{"new": {{Start: start, End: start.Add(15 * time.Minute)}}}}
	gc.Register(provider)
	h.SetCalendar(gc)
	mustStatus(t, move(key, "co", "new"), 409, "replacement's external calendar is busy")
	provider.err = errors.New("synthetic disconnect")
	mustStatus(t, move(key, "co", "new"), 503, "replacement calendar unavailable")
	h.SetCalendar(nil)
	mustStatus(t, move(key, "co", "new"), 200, "replace co-host")
	mustStatus(t, move(key, "co", "new"), 404, "stale seat")
	mustStatus(t, archive(), 200, "archive after transfer")
	mustStatus(t, move(key, "new", "co"), 400, "archived replacement")
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM bookings b JOIN booking_hosts p ON p.booking_id=b.id AND p.is_primary=1 JOIN booking_hosts c ON c.booking_id=b.id AND c.is_primary=0
 WHERE b.host_id=? AND p.user_id=b.host_id AND b.external_event_id='primary-event' AND p.external_event_id=b.external_event_id AND c.user_id='new' AND c.external_event_id IS NULL`, owner).Scan(&count); err != nil || count != 1 {
		t.Fatalf("incorrect seats: count=%d, err=%v", count, err)
	}

	if err := db.QueryRow(`SELECT count(*) FROM retired_host_events WHERE booking_id='b' AND user_id='co' AND calendar_id='co-cal' AND event_id='co-event' AND provider='google'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("wrong calendar queued for removal: %d, %v", count, err)
	}
	calendarCheckExec(t, db, `INSERT INTO calendar_connections(id,user_id,provider,account_email,access_token_enc,calendar_id) VALUES('conn','co','google','co@example.invalid','x','co-cal')`)
	mustStatus(t, adminCall(h, h.DeleteUser, key, "DELETE", "/v1/users/co", "co", ""), 409, "pending provider cleanup")
	// Once the account is gone nothing can retry, so it must not block removal forever.
	calendarCheckExec(t, db, `DELETE FROM calendar_connections WHERE id='conn'`)
	mustStatus(t, adminCall(h, h.DeleteUser, key, "DELETE", "/v1/users/co", "co", ""), 200, "unreachable provider cleanup")
}

func TestMemberAdminProtectsRavenService(t *testing.T) {
	h, db, key, owner := setupWorkspaceWithDB(t)
	// The integration has an admin credential but cannot sign in. Email login
	// alone cannot identify it, since real members can also use SSO or API keys.
	calendarCheckExec(t, db, `INSERT INTO users(id,email,name,is_admin,email_login) VALUES
		('svc','service@example.invalid','Integration',1,0),
		('member','member@example.invalid','Member',0,0)`)
	calendarCheckExec(t, db, `INSERT INTO api_keys(id,user_id,name,key_hash,raven_only) VALUES
		('raven','svc','Raven',?,1),('normal','member','Normal',?,0)`, sha256HexForTest("service-key"), sha256HexForTest("ordinary-key"))
	teamID, created := createTeamHTTP(t, h, key, `{"name":"Studio"}`)
	mustStatus(t, created, 201, "create team")
	for _, path := range []string{"/v1/users", "/v1/users?include_archived=true"} {
		rec := adminCall(h, h.ListUsers, key, "GET", path, "", "")
		mustStatus(t, rec, 200, "member list")
		if strings.Contains(rec.Body.String(), "service@example.invalid") || !strings.Contains(rec.Body.String(), "member@example.invalid") {
			t.Fatal("member list must exclude the service while retaining ordinary API users")
		}
	}
	for _, tc := range []struct {
		fn                   http.HandlerFunc
		method, suffix, body string
	}{
		{h.TransferOwnership, "POST", "/transfer-ownership", ""},
		{h.SetUserRole, "PATCH", "/role", `{"role":"member"}`},
		{h.AdminSetPassword, "POST", "/password", `{"password":"synthetic-only-password"}`},
		{h.ArchiveUser, "POST", "/archive", ""},
		{h.RestoreUser, "POST", "/restore", ""},
		{h.DeleteUser, "DELETE", "", ""},
	} {
		mustStatus(t, adminCall(h, tc.fn, key, tc.method, "/v1/users/svc"+tc.suffix, "svc", tc.body), 404, tc.method+" "+tc.suffix)
	}
	add := func(id string) *httptest.ResponseRecorder {
		return adminCall(h, h.AddTeamMember, key, "POST", "/v1/teams/"+teamID+"/members", teamID, fmt.Sprintf(`{"user_id":%q}`, id))
	}
	mustStatus(t, add("svc"), 400, "service cannot join team")
	mustStatus(t, add("member"), 200, "ordinary API user can join team")
	// A legacy team assignment must not make the service a visible member.
	calendarCheckExec(t, db, `INSERT INTO team_members(id,team_id,user_id,role) VALUES('legacy',?,'svc','member')`, teamID)
	for _, rec := range []*httptest.ResponseRecorder{
		adminCall(h, h.GetTeam, key, "GET", "/v1/teams/"+teamID, teamID, ""),
		adminCall(h, h.ListTeams, key, "GET", "/v1/teams", "", ""),
	} {
		mustStatus(t, rec, 200, "read teams")
		if strings.Contains(rec.Body.String(), "service@example.invalid") || !strings.Contains(rec.Body.String(), `"member_count":1`) {
			t.Fatal("legacy service assignment must not appear or count in teams")
		}
	}
	update := authReq("PATCH", "/v1/teams/"+teamID+"/members/svc", `{"routing_priority":1}`, key)
	update.SetPathValue("id", teamID)
	update.SetPathValue("userId", "svc")
	rec := httptest.NewRecorder()
	h.RequireAuth(h.UpdateTeamMember)(rec, update)
	mustStatus(t, rec, 404, "cannot promote legacy assignment")
	var intact bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND is_owner=1)
		AND EXISTS(SELECT 1 FROM users WHERE id='svc' AND is_admin=1 AND is_owner=0 AND archived_at IS NULL AND email_login=0)`, owner).Scan(&intact); err != nil || !intact {
		t.Fatalf("changed ownership or service account: %v", err)
	}
	mustStatus(t, adminCall(h, h.RavenProviderStatus, "service-key", "POST", "/v1/raven/status", "", "{}"), 200, "service still works")
}

func TestMemberAdminStalePasswordReset(t *testing.T) {
	h, db, key, _ := setupWorkspaceWithDB(t)
	calendarCheckExec(t, db, `INSERT INTO users(id,email,name,is_admin,email_login) VALUES
		('next','next@example.invalid','Next',0,0),
		('admin','admin@example.invalid','Admin',1,0)`)
	// The outgoing owner may no longer change another admin's password even
	// if the request was authenticated before ownership was handed over.
	var stale *http.Request
	req := authReq("POST", "/v1/users/admin/password", `{"password":"synthetic-only-password"}`, key)
	req.SetPathValue("id", "admin")
	h.RequireAuth(func(_ http.ResponseWriter, r *http.Request) { stale = r })(httptest.NewRecorder(), req)
	if stale == nil {
		t.Fatal("failed to authenticate owner")
	}
	mustStatus(t, adminCall(h, h.TransferOwnership, key, "POST", "/v1/users/next/transfer-ownership", "next", ""), 200, "transfer")
	rec := httptest.NewRecorder()
	h.AdminSetPassword(rec, stale)
	mustStatus(t, rec, 409, "stale password reset")
	var changed bool
	if err := db.QueryRow(`SELECT email_login OR coalesce(password_hash,'')<>'' FROM users WHERE id='admin'`).Scan(&changed); err != nil || changed {
		t.Fatalf("unexpected password change: %v", err)
	}
}
