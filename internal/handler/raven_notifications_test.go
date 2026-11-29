package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/calnode/calnode/internal/mailer"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type ravenReceiptMailer struct {
	calls int
	err   error
	last  mailer.Message
}

func (m *ravenReceiptMailer) Send(_ context.Context, message mailer.Message) error {
	m.calls++
	m.last = message
	return m.err
}
func TestRavenNotificationReceiptsNeverClaimNoopOrRepeatUncertainMail(t *testing.T) {
	h, database, key, _ := setupWorkspaceWithDB(t)
	send := func(id, text string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"command_id": id, "scope": "client-a", "to": "synthetic@example.invalid", "subject": "Appointment", "text": text})
		request := httptest.NewRequest(http.MethodPost, "/v1/raven/notifications", strings.NewReader(string(body)))
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		h.RequireAuth(h.RavenNotification)(response, request)
		var result map[string]string
		json.Unmarshal(response.Body.Bytes(), &result)
		return response.Code, result["status"]
	}
	if code, status := send("no-sender", "Hello"); code != 200 || status != "unconfigured" {
		t.Fatal(code, status)
	}
	var count int
	database.QueryRow("SELECT count(*) FROM raven_notification_receipts").Scan(&count)
	if count != 0 {
		t.Fatal("Noop acquired a send receipt")
	}
	sender := &ravenReceiptMailer{}
	h.SetMailer(sender, "https://raven.example.invalid")
	for range 2 {
		if code, status := send("accepted", "<script>alert(1)</script> & meeting"); code != 200 || status != "accepted" {
			t.Fatal(code, status)
		}
	}
	if strings.Contains(sender.last.HTML, "<script>") || !strings.Contains(sender.last.HTML, "&lt;script&gt;") || strings.Contains(sender.last.Text, "<script>") || sender.last.Subject != "Raven appointment update" {
		t.Fatal("notification content was not escaped")
	}
	if sender.calls != 1 {
		t.Fatal("same receipt sent twice")
	}
	if code, _ := send("accepted", "Changed"); code != 409 {
		t.Fatal("changed send key accepted", code)
	}
	sender.err = errors.New("uncertain SMTP acceptance")
	for range 2 {
		if code, status := send("uncertain", "Hello"); code != 200 || status != "unknown" {
			t.Fatal(code, status)
		}
	}
	if sender.calls != 2 {
		t.Fatal("uncertain message was automatically resent", sender.calls)
	}
}
