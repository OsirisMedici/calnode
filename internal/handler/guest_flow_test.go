package handler_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A fresh untracked browser confirmation can give its guest a private link.
// Nothing in replayable JSON, embed events or the analytics page may grant it.
func TestGuestReceiptLifecycle(t *testing.T) {
	h, database, key, _ := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, key)
	post := func(slot, id, site string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"event_type_slug":%q,"start_at":"2026-06-15T%s:00Z","name":"Avery","email":"a%s@example.com"}`, slug, slot, strings.ReplaceAll(slot, ":", ""))
		req := httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", site)
		req.Header.Set("X-Calnode-Manage", "1")
		req.Header.Set("Idempotency-Key", id)
		rec := httptest.NewRecorder()
		h.CreateBooking(rec, req)
		if rec.Code != 201 {
			t.Fatalf("booking failed %d %s", rec.Code, rec.Body.String())
		}
		return rec
	}
	link := func(rec *httptest.ResponseRecorder) string {
		t.Helper()
		path := rec.Header().Get("X-Calnode-Manage")
		token := strings.TrimPrefix(path, "/manage/")
		if path == token || len(token) != 64 || strings.Contains(rec.Body.String(), token) || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("expected a private, uncached manage path outside response body")
		}
		return token
	}
	first := post("09:00", "guest-1", "same-origin")
	tok := link(first)
	replay := post("09:00", "guest-1", "same-origin")
	if replay.Header().Get("X-Calnode-Manage") != "" || replay.Header().Get("Idempotency-Replayed") != "true" || replay.Body.String() != first.Body.String() {
		t.Fatal("a replay must return the original booking without its private link")
	}
	if post("10:00", "guest-2", "cross-site").Header().Get("X-Calnode-Manage") != "" {
		t.Fatal("embed received a management link")
	}
	if _, err := database.Exec(`UPDATE server_settings SET head_html='<script id="tracking-marker"></script>',gtm_container_id='GTM-TEST',datalayer_enabled=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if post("11:00", "guest-3", "same-origin").Header().Get("X-Calnode-Manage") != "" {
		t.Fatal("page with injected scripts received a management link")
	}
	read := func(token string) string {
		req := httptest.NewRequest(http.MethodGet, "/manage/"+token, nil)
		req.SetPathValue("token", token)
		rec := httptest.NewRecorder()
		h.ManagePage(rec, req)
		if rec.Code != 200 || rec.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") || !strings.Contains(rec.Header().Get("X-Robots-Tag"), "noindex") {
			t.Fatal("missing private response protections")
		}
		for _, marker := range []string{"tracking-marker", "GTM-TEST", "window.dataLayer =", "A confirmation email has been sent", "A cancellation email will be sent"} {
			if strings.Contains(rec.Body.String(), marker) {
				t.Errorf("manage page unexpectedly included %q", marker)
			}
		}
		return rec.Body.String()
	}
	if page := read(tok); !strings.Contains(page, `id="reschedule-btn"`) || !strings.Contains(page, `id="manage-updated"`) || !strings.Contains(page, `id="retry-month"`) {
		t.Fatal("guest could not manage their booking")
	}
	move := httptest.NewRequest(http.MethodPost, "/manage/"+tok+"/reschedule", strings.NewReader(`{"start_at":"2026-06-15T12:00:00Z"}`))
	move.SetPathValue("token", tok)
	move.Header.Set("Sec-Fetch-Site", "same-origin")
	move.Header.Set("X-Calnode-Manage", "1")
	moved := httptest.NewRecorder()
	h.RescheduleByToken(moved, move)
	if moved.Code != 200 {
		t.Fatalf("reschedule %d", moved.Code)
	}
	next := link(moved)
	if next == tok || !strings.Contains(read(tok), `id="token-invalid-view"`) || !strings.Contains(read(next), "2026-06-15T12:00:00Z") {
		t.Fatal("reschedule did not rotate the guest receipt")
	}
	cancel := httptest.NewRequest(http.MethodPost, "/manage/"+next+"/cancel", strings.NewReader("{}"))
	cancel.SetPathValue("token", next)
	cancelled := httptest.NewRecorder()
	h.CancelByToken(cancelled, cancel)
	if cancelled.Code != 200 {
		t.Fatalf("cancel %d", cancelled.Code)
	}
}

func TestGuestPublicBookingAndEmbedContract(t *testing.T) {
	h, _, key, _ := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, key)
	for _, tc := range []struct {
		name, path string
		handler    http.HandlerFunc
	}{
		{"book", "/book/" + slug, h.BookPage}, {"embed", "/embed.js", h.EmbedJS},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.SetPathValue("slug", slug)
		rec := httptest.NewRecorder()
		tc.handler(rec, req)
		page := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(page, "Idempotency-Key") || !strings.Contains(page, "booking_pending") || strings.Contains(page, "confirmation_email_sent") {
			t.Errorf("%s must support retries and avoid claiming mail delivery", tc.name)
		}
		if tc.name == "embed" && (strings.Contains(page, "X-Calnode-Manage") || strings.Contains(page, "detail: res.data") || !strings.Contains(page, "form.reportValidity()") || !strings.Contains(page, "monthError")) {
			t.Fatal("embed must not request or forward private data")
		}
		if tc.name == "book" && (!strings.Contains(page, `id="manage-booking"`) || !strings.Contains(page, `id="retry-month"`) || !strings.Contains(page, "X-Calnode-Manage") || strings.Contains(page, "attendee_email: form")) {
			t.Fatal("expected a management link and no attendee details in conversions")
		}
	}
}

// A retry while the first request is still in flight is different from a
// genuine slot collision. Don't send the guest back to reserve a second slot.
func TestGuestPendingRetry(t *testing.T) {
	h, database, _, _ := setupWorkspaceWithDB(t)
	if _, err := database.Exec(`INSERT INTO idempotency_keys (idempotency_key, request_hash, created_at)
		VALUES ('guest-busy', 'test', '2026-06-01T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader("{}"))
	req.Header.Set("Idempotency-Key", "guest-busy")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Calnode-Manage", "1")
	rec := httptest.NewRecorder()
	h.CreateBooking(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"booking_pending"`) || rec.Header().Get("X-Calnode-Manage") != "" {
		t.Fatal("expected a pending result without a receipt")
	}
}

func TestGuestReceiptMeetingLink(t *testing.T) {
	h, database, key, owner := setupWorkspaceWithDB(t)
	_, eventID := seedEventTypeHTTP(t, h, key)
	calendarCheckExec(t, database, "UPDATE event_types SET location_type='zoom',location_value='https://zoom.us/j/template' WHERE id=?", eventID)
	calendarCheckExec(t, database, `INSERT INTO bookings(id,event_type_id,host_id,start_at,end_at,status)
		VALUES('video',?,?,'2027-01-15T09:00:00Z','2027-01-15T09:30:00Z','confirmed')`, eventID, owner)
	token := issueTestToken(t, database, "video")
	page := func() string {
		req := httptest.NewRequest(http.MethodGet, "/manage/"+token, nil)
		req.SetPathValue("token", token)
		rec := httptest.NewRecorder()
		h.ManagePage(rec, req)
		mustStatus(t, rec, http.StatusOK, "manage")
		return rec.Body.String()
	}
	for _, tc := range []struct {
		name, provider, link string
		want                 bool
	}{
		{"zoom", "zoom", "https://us02web.zoom.us/j/1234?pwd=synthetic", true},
		{"meet", "google_meet", "https://meet.google.com/abc-defg-hij", true},
		{"teams", "teams", "https://teams.microsoft.com/l/meetup-join/demo", true},
		{"missing", "zoom", "", false},
		{"wrong-provider", "teams", "https://meet.google.com/abc-defg-hij", false},
		{"invalid-zoom-host", "zoom", "https://zoom.us.example.invalid/j/1234", false},
		{"host-control", "zoom", "https://zoom.us/s/1234?zak=private", false},
		{"insecure", "google_meet", "http://meet.google.com/abc-defg-hij", false},
		{"custom", "custom_video", "https://meet.google.com/abc-defg-hij", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calendarCheckExec(t, database, "UPDATE bookings SET location_type=?,location_value=? WHERE id='video'", tc.provider, tc.link)
			body := page()
			if strings.Contains(body, `id="join-meeting"`) != tc.want || (tc.link != "" && strings.Contains(body, tc.link) != tc.want) || strings.Contains(body, "zoom.us/j/template") {
				t.Fatal("wrong meeting link on guest receipt")
			}
			if tc.want && (!strings.Contains(body, `href="`+tc.link+`"`) || !strings.Contains(body, `rel="noopener noreferrer"`)) {
				t.Fatal("expected a safe attendee link")
			}
		})
	}
	const link = "https://zoom.us/j/1234"
	calendarCheckExec(t, database, "UPDATE bookings SET location_type='zoom',location_value=?,payment_status='pending' WHERE id='video'", link)
	if strings.Contains(page(), link) {
		t.Fatal("unpaid hold disclosed a meeting link")
	}
	calendarCheckExec(t, database, "UPDATE bookings SET payment_status='none',status='cancelled' WHERE id='video'")
	if strings.Contains(page(), link) {
		t.Fatal("cancelled receipt disclosed a meeting link")
	}
	calendarCheckExec(t, database, "UPDATE bookings SET status='confirmed' WHERE id='video'")
	calendarCheckExec(t, database, "UPDATE booking_manage_tokens SET expires_at='2001-01-01T00:00:00Z' WHERE booking_id='video'")
	if body := page(); strings.Contains(body, link) || !strings.Contains(body, `id="token-invalid-view"`) {
		t.Fatal("expired receipt disclosed a meeting link")
	}
}
