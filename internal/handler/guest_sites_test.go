package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/branding"
)

func TestClientSites(t *testing.T) {
	f := newInviteFixture(t, true)
	f.guestEvent(t)
	if rec := f.createEventType(t, "second", booking.InviteByCalnode); rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	h := f.h
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET handle='ava',avatar_url='https://unrelated.example/avatar' WHERE email=?`, inviteHostEmail)
	exec(`UPDATE server_settings SET business_name='Unrelated Publisher',head_html='<script>globalTracking()</script>'`)
	exec(`INSERT INTO teams (id,name,slug) VALUES ('teamid','Ava team','ava-team')`)
	exec(`UPDATE event_types SET team_id='teamid'`)
	exec(`INSERT INTO team_members(id,team_id,user_id) SELECT 'member','teamid',id FROM users WHERE handle='ava'`)
	exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin,handle) VALUES ('out','else@other.invalid','Private Teammate','UTC',0,'else')`)
	exec(`INSERT INTO team_members(id,team_id,user_id) VALUES('outside','teamid','out')`)
	var a, b, uid string
	if err := h.db.QueryRow("SELECT id,user_id FROM event_types WHERE slug='guest-list'").Scan(&a, &uid); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow("SELECT id FROM event_types WHERE slug='second'").Scan(&b); err != nil {
		t.Fatal(err)
	}
	sites, err := branding.ParseSites(fmt.Sprintf(`[{"origin":"https://one.example","name":"North Studio","events":{"guest-list":%q},"people":{"ava":%q},"teams":{"ava-team":"teamid"},"accent":"#007055","privacy_url":"https://one.example/policy"},
 {"origin":"https://two.example","name":"South Studio","events":{"second":%q},"people":{"ava":%q},"accent":"#842451","locale":"es"}]`, a, uid, b, uid), "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	h.SetGuestSites(sites)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /book/{slug}", h.BookPage)
	mux.HandleFunc("GET /u/{handle}", h.PersonPage)
	mux.HandleFunc("GET /team/{slug}", h.TeamPage)
	mux.HandleFunc("GET /v1/event-types/{slug}/public", h.PublicEventType)
	mux.HandleFunc("GET /v1/event-types/{slug}/questions", h.ListQuestions)
	mux.HandleFunc("GET /v1/event-types/{slug}/slots", h.GetSlots)
	mux.HandleFunc("GET /manage/{token}", h.ManagePage)
	mux.HandleFunc("POST /manage/{token}/cancel", h.CancelByToken)
	mux.HandleFunc("POST /manage/{token}/reschedule", h.RescheduleByToken)
	mux.HandleFunc("POST /manage/slots", h.ManageSlots)
	mux.HandleFunc("POST /v1/bookings", h.CreateBooking)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(418) })
	router := h.GuestDomains(mux)
	call := func(site, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, "https://"+site+".example"+path, strings.NewReader(body))
		req.Header.Set("X-Forwarded-Host", "two.example")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-Calnode-Manage", "1")
		req.Header.Set("Idempotency-Key", "per-site-retry")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s expected %d got %d: %.100s", site, method, want, rec.Code, rec.Body.String())
		}
		if site != "admin" {
			for _, secret := range []string{"Unrelated Publisher", "globalTracking", "Private Teammate", "unrelated.example/avatar"} {
				if strings.Contains(rec.Body.String(), secret) {
					t.Fatalf("cross-client content: %q", secret)
				}
			}
		}
		return rec
	}
	for _, path := range []string{"/v1/users", "/admin/", "/u/else", "/book/second", "/v1/event-types/second/slots", "/v1/event-types/second/questions", "/v1/event-types/second/public", "/v1/event-types/guest-list/questions/admin", "/v1/bookings", "/v1/bookings/id", "/v1/settings", "/book/%2e%2e/admin"} {
		call("one", path, "", 404)
	}
	call("unknown", "/book/guest-list", "", 404)
	call("admin", "/book/guest-list", "", 404)
	call("admin", "/admin/", "", 418)
	call("one", "/v1/raven/bookings", "{}", 404)
	if got := call("one", "/", "", 302).Header().Get("Location"); got != "/team/ava-team" {
		t.Fatal("unexpected landing page", got)
	}
	for _, path := range []string{"/u/ava", "/team/ava-team", "/book/guest-list", "/v1/event-types/guest-list/public"} {
		resp := call("one", path, "", 200)
		if !strings.Contains(resp.Body.String(), "North Studio") || strings.Contains(resp.Body.String(), "/book/second") {
			t.Fatal("wrong brand or events", path)
		}
		if path == "/team/ava-team" || path == "/u/ava" {
			if !strings.Contains(resp.Body.String(), "#007055") || !strings.Contains(resp.Body.String(), `property="og:url" content="https://one.example`+path+`"`) {
				t.Fatal("missing directory brand", path)
			}
		}
	}
	if body := call("one", "/book/guest-list?lang=en", "", 200).Body.String(); !strings.Contains(body, `property="og:url" content="https://one.example/book/guest-list"`) || !strings.Contains(body, "#007055") || !strings.Contains(body, "https://one.example/policy") {
		t.Fatal("missing canonical preview or branding")
	}
	if body := call("two", "/book/second", "", 200).Body.String(); !strings.Contains(body, "South Studio") || strings.Contains(body, "North Studio") || !strings.Contains(body, `lang="es"`) {
		t.Fatal("incorrect locale or brand")
	}
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(83 * time.Hour)
	body := fmt.Sprintf(`{"event_type_slug":"guest-list","name":"Booker","email":%q,"start_at":%q,"guests":[%q]}`, inviteBookerEmail, start.Format(time.RFC3339), guestOne)
	receipt := call("one", "/v1/bookings", body, 201).Header().Get("X-Calnode-Manage")
	if !strings.HasPrefix(receipt, "/manage/") {
		t.Fatal("missing private receipt")
	}
	call("two", "/v1/bookings", body, 404)
	token := strings.TrimPrefix(receipt, "/manage/")
	other := call("two", receipt, "", 200).Body.String()
	if strings.Contains(other, "Design consultation") || !strings.Contains(other, "token-invalid-view") {
		t.Fatal("wrong site disclosed booking")
	}
	call("two", receipt+"/cancel", "{}", 404)
	call("two", receipt+"/reschedule", fmt.Sprintf(`{"start_at":%q}`, start.Add(time.Hour).Format(time.RFC3339)), 404)
	call("two", "/manage/slots", fmt.Sprintf(`{"token":%q,"from":"2030-01-02","to":"2030-01-02","tz":"UTC"}`, token), 404)
	private := call("one", receipt, "", 200).Body.String()
	head, _, _ := strings.Cut(private, "</head>")
	for _, leak := range []string{"Design consultation", token, "property=\"og:", "unrelated.example/avatar", "globalTracking"} {
		if strings.Contains(head, leak) {
			t.Fatal("sensitive content in receipt preview")
		}
	}
	if html := private; strings.Contains(html, "calnodePush") || !strings.Contains(html, "North Studio") || strings.Contains(html, "og:url") || !strings.Contains(html, "Design consultation") {
		t.Fatal("receipt lost site branding")
	}
	primary := f.waitFor(t, inviteBookerEmail, 1)
	if !strings.Contains(primary.Text, "https://one.example/manage/") || !strings.Contains(primary.HTML, "North Studio") {
		t.Fatal("wrong sender brand or management URL")
	}
	f.guestWorker().Poll(context.Background())
	if !strings.Contains(f.waitFor(t, guestOne, 1).HTML, "North Studio") {
		t.Fatal("guest email used shared branding")
	}
	call("one", receipt+"/cancel", "{}", 200)
	f.waitFor(t, inviteBookerEmail, 2)
	// A slug reused for a different event cannot inherit the public domain.
	sites.ByHost["one.example"].Events["guest-list"] = "replacement"
	call("one", "/book/guest-list", "", 404)
	call("one", "/v1/event-types/guest-list/public", "", 404)
	call("one", "/v1/event-types/guest-list/slots", "", 404)
	call("one", "/v1/event-types/guest-list/questions", "", 404)
	call("one", "/v1/bookings", body, 404)
}

func TestClientEmbedOriginsAndCookies(t *testing.T) {
	sites, err := branding.ParseSites(`[{"origin":"https://one.example","name":"One","events":{"consult":"e1"},"embed_origins":["https://allowed.example"]},{"origin":"https://two.example","name":"Two","events":{"consult-two":"e2"}}]`, "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{}
	h.SetGuestSites(sites)
	var userData bool
	router := h.GuestDomains(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "calnode_lang=es" || guestSite(r.Context()) == nil {
			userData = true
		}
		w.WriteHeader(204)
	}))
	for _, tc := range []struct {
		host, origin, path, method, credential string
		want                                   int
	}{
		{"one", "https://one.example", "/v1/bookings", "POST", "", 204},
		{"one", "https://allowed.example", "/v1/bookings", "POST", "", 204},
		{"one", "https://allowed.example", "/v1/bookings", "OPTIONS", "", 204},
		{"one", "https://allowed.example", "/v1/event-types/consult/public", "GET", "", 204},
		{"one", "https://allowed.example", "/manage/slots", "POST", "", 403},
		{"one", "https://two.example", "/v1/bookings", "POST", "", 403},
		{"one", "https://allowed.example.evil", "/v1/bookings", "OPTIONS", "", 403},
		{"two", "https://allowed.example", "/v1/event-types/consult-two/slots", "GET", "", 403},
		{"two", "null", "/v1/bookings", "POST", "", 403},
		{"one", "https://one.example", "/v1/bookings", "POST", "X-API-Key", 404},
		{"one", "https://one.example", "/v1/bookings", "POST", "Authorization", 404},
	} {
		r := httptest.NewRequest(tc.method, "https://"+tc.host+".example"+tc.path, nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Cookie", "calnode_session=ignored; calnode_lang=es; tracker=off")
		if tc.credential != "" {
			r.Header.Set(tc.credential, "invalid")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != tc.want || userData {
			t.Fatalf("incorrect client isolation for %s on %s: %d", tc.origin, tc.host, w.Code)
		}
	}
}

// Container and proxy probes use an address that is not a configured site.
func TestGuestDomainsAllowProbesOnly(t *testing.T) {
	sites, err := branding.ParseSites(`[{"origin":"https://one.example","name":"North Studio","events":{"intro":"e"}}]`, "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{}
	h.SetGuestSites(sites)
	router := h.GuestDomains(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		method, host, path string
		want               int
	}{
		{"GET", "localhost:8080", "/healthz", 204},
		{"GET", "10.0.0.7", "/readyz", 204},
		{"POST", "localhost:8080", "/healthz", 404},
		{"GET", "localhost:8080", "/v1/users/me", 404},
		{"GET", "one.example", "/readyz", 404},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s %s%s = %d, want %d", tc.method, tc.host, tc.path, rec.Code, tc.want)
		}
	}
}
