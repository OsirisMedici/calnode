package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func teamEventWorkspace(t *testing.T) adminWorkspace {
	t.Helper()
	ws := setupAdminWorkspace(t)
	mustExec(t, ws.db, `INSERT INTO teams (id,name,slug) VALUES ('design','Design','design'),('sales','Sales','sales')`)
	mustExec(t, ws.db, `INSERT INTO team_members (id,team_id,user_id) VALUES ('m1','design',?),('m2','sales',?)`, ws.memberID, ws.adminID)
	return ws
}

func checkTeamListing(t *testing.T, ws adminWorkspace, slug string, want bool) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/team/design", nil)
	req.SetPathValue("slug", "design")
	rec := httptest.NewRecorder()
	ws.h.TeamPage(rec, req)
	mustStatus(t, rec, http.StatusOK, "team page")
	if got := strings.Contains(rec.Body.String(), `href="/book/`+slug+`"`); got != want {
		t.Fatalf("team page lists %s = %v, want %v", slug, got, want)
	}
}

func TestEventTypeTeamPageCreateAndVisibility(t *testing.T) {
	ws := teamEventWorkspace(t)
	create := func(slug, fields string) *httptest.ResponseRecorder {
		t.Helper()
		return etCall(t, ws.h.RequireAuth(ws.h.CreateEventType), "POST", "/v1/event-types", "",
			fmt.Sprintf(`{"name":"Private meeting","slug":%q,"duration_minutes":30,%s}`, slug, fields), ws.memberKey)
	}
	// Reusing the same slug proves the invalid create rolled back.
	mustStatus(t, create("meeting", `"team_id":"sales"`), 400, "foreign team")
	private := mustCreated(t, create("meeting", `"team_id":"design","is_public":false`), "member create")
	if private["team_id"] != "design" || private["is_public"] != false {
		t.Fatalf("private create: %v", private)
	}
	checkTeamListing(t, ws, "meeting", false)
	mustCreated(t, create("inactive", `"team_id":"design","is_active":false`), "inactive create")
	checkTeamListing(t, ws, "inactive", false)

	for _, tc := range []struct {
		key, body string
		team      any
		listed    bool
	}{
		{ws.memberKey, `{"is_public":true}`, "design", true},
		{ws.adminKey, `{"team_id":null}`, nil, false},
		{ws.adminKey, `{"team_id":"design"}`, "design", true},
		{ws.memberKey, `{"team_id":""}`, nil, false},
		{ws.memberKey, `{"team_id":"design","is_public":false}`, "design", false},
	} {
		status, got := patchET(t, ws.h, tc.key, "meeting", tc.body)
		if team, ok := got["team_id"]; status != 200 || !ok || team != tc.team {
			t.Fatalf("patch %s: %d %v", tc.body, status, got)
		}
		checkTeamListing(t, ws, "meeting", tc.listed)
	}
}

func TestEventTypeTeamPagePermissionsAndRevocation(t *testing.T) {
	ws := teamEventWorkspace(t)
	get := func(key string, want int) string {
		t.Helper()
		rec := etCall(t, ws.h.RequireAuth(ws.h.GetEventType), "GET", "/v1/event-types/"+ws.slug, ws.slug, "", key)
		mustStatus(t, rec, want, "single-event GET")
		return rec.Body.String()
	}
	patch := func(key, body string, want int) {
		t.Helper()
		if code, got := patchET(t, ws.h, key, ws.slug, body); code != want {
			t.Fatalf("patch %s: %d %v, want %d", body, code, got, want)
		}
	}
	const assign = `{"team_id":"design"}`
	get(ws.otherKey, 404)
	patch(ws.otherKey, assign, 404)
	patch(ws.memberKey, assign, 200)
	for _, key := range []string{ws.memberKey, ws.adminKey} {
		var et struct {
			TeamID string `json:"team_id"`
			Teams  []struct {
				ID string `json:"id"`
			} `json:"team_options"`
		}
		if err := json.Unmarshal([]byte(get(key, 200)), &et); err != nil || et.TeamID != "design" || len(et.Teams) != 1 || et.Teams[0].ID != "design" {
			t.Fatalf("wrong team choices: %+v, %v", et, err)
		}
		// The admin belongs to Sales. The event owner does not.
		patch(key, `{"team_id":"sales","is_public":false}`, 400)
		patch(key, `{"team_id":"missing"}`, 400)
		patch(key, `{"team_id":5}`, 400)
		checkTeamListing(t, ws, ws.slug, true)
	}

	mustStatus(t, putHosts(t, ws.h, ws.slug, ws.memberKey, fmt.Sprintf(`{"hosts":[{"user_id":%q,"role":"required"},{"user_id":%q,"role":"optional"}]}`, ws.memberID, ws.otherID)), 200, "add nonmember host")
	checkTeamListing(t, ws, ws.slug, false)
	if body := get(ws.otherKey, 200); strings.Contains(body, "team_options") || strings.Contains(body, "design") {
		t.Fatal("read-only host saw editor team details")
	}
	patch(ws.otherKey, `{"team_id":null}`, 404)
	patch(ws.memberKey, `{"team_id":"design","name":"Edited legacy event"}`, 200)
	patch(ws.memberKey, `{"team_id":null}`, 200)
	patch(ws.memberKey, assign, 400)
	mustExec(t, ws.db, `INSERT INTO team_members(id,team_id,user_id) VALUES ('m3','design',?)`, ws.otherID)
	patch(ws.memberKey, assign, 200)
	checkTeamListing(t, ws, ws.slug, true)
	mustExec(t, ws.db, `UPDATE users SET archived_at = '2026-01-01' WHERE id = ?`, ws.otherID)
	checkTeamListing(t, ws, ws.slug, false)
	patch(ws.memberKey, `{"team_id":null}`, 200)
	patch(ws.adminKey, assign, 400)
	mustExec(t, ws.db, `UPDATE users SET archived_at = NULL WHERE id = ?`, ws.otherID)
	patch(ws.adminKey, assign, 200)
	checkTeamListing(t, ws, ws.slug, true)
	mustExec(t, ws.db, `DELETE FROM team_members WHERE user_id = ?`, ws.memberID)
	checkTeamListing(t, ws, ws.slug, false)
	patch(ws.memberKey, `{"display_order":12}`, 200)
	if body := get(ws.memberKey, 200); strings.Contains(body, "team_options") || !strings.Contains(body, `"team_id":"design"`) {
		t.Fatal("an unrelated edit changed the legacy assignment or offered an ineligible team")
	}
	patch(ws.memberKey, `{"team_id":null}`, 200)
	patch(ws.adminKey, assign, 400)
}

func TestEventTypeTeamPageDuplicateRechecksMembership(t *testing.T) {
	ws := teamEventWorkspace(t)
	if code, got := patchET(t, ws.h, ws.memberKey, ws.slug, `{"team_id":"design"}`); code != 200 {
		t.Fatalf("assign team: %d %v", code, got)
	}
	checkDraft := func(want any) {
		t.Helper()
		got := mustCreated(t, duplicate(t, ws.h, ws.adminKey, ws.slug), "duplicate")
		if teamID, ok := got["team_id"]; !ok || teamID != want || got["is_active"] != false {
			t.Fatalf("expected inactive draft with team %v, got %v", want, got)
		}
	}
	checkDraft("design")
	mustExec(t, ws.db, `DELETE FROM team_members WHERE user_id = ?`, ws.memberID)
	checkDraft(nil)
}

func TestTeamPageOmitsServiceAccounts(t *testing.T) {
	ws := teamEventWorkspace(t)
	mustExec(t, ws.db, `UPDATE users SET handle = 'internal-bot' WHERE id = ?`, ws.memberID)
	mustExec(t, ws.db, `UPDATE api_keys SET raven_only = 1 WHERE user_id = ?`, ws.memberID)
	req := httptest.NewRequest(http.MethodGet, "/team/design", nil)
	req.SetPathValue("slug", "design")
	rec := httptest.NewRecorder()
	ws.h.TeamPage(rec, req)
	mustStatus(t, rec, http.StatusOK, "team page")
	if strings.Contains(rec.Body.String(), "/u/internal-bot") {
		t.Fatal("team roster exposed a service account")
	}
}
