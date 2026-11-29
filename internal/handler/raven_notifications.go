package handler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"github.com/calnode/calnode/internal/mailer"
	"html"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

// A receipt means the mail transport accepted the message, not inbox delivery.
// An uncertain SMTP outcome is retained for review and is never auto-resubmitted.
func (h *Handler) RavenNotification(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var input struct {
		ID      string `json:"command_id"`
		Scope   string `json:"scope"`
		To      string `json:"to"`
		Subject string `json:"subject"`
		Text    string `json:"text"`
		ICS     string `json:"ics,omitempty"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || input.ID == "" || len(input.ID) > 150 || input.Scope == "" || len(input.Scope) > 100 || len(input.Subject) > 300 || strings.ContainsAny(input.Subject, "\r\n") || input.Text == "" || len(input.Text) > 65536 || len(input.ICS) > 32768 {
		h.writeError(w, 422, "invalid notification")
		return
	}
	if input.ICS != "" && !strings.HasPrefix(input.ICS, "BEGIN:VCALENDAR\r\n") {
		h.writeError(w, 422, "invalid calendar attachment")
		return
	}
	address, err := mail.ParseAddress(input.To)
	if err != nil || address.Address != input.To || strings.ContainsAny(input.To, "\r\n") {
		h.writeError(w, 422, "invalid recipient")
		return
	}
	raw, _ := json.Marshal(input)
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	var scope, oldFingerprint, state, created string
	err = h.db.QueryRowContext(r.Context(), "SELECT scope,fingerprint,state,created_at FROM raven_notification_receipts WHERE command_id=?", input.ID).Scan(&scope, &oldFingerprint, &state, &created)
	if err == nil {
		if scope != input.Scope || oldFingerprint != fingerprint {
			h.writeError(w, 409, "notification command changed")
			return
		}
		if state == "inflight" {
			stamp, _ := time.Parse(time.RFC3339Nano, created)
			if time.Since(stamp) > 2*time.Minute {
				state = "unknown"
			} else {
				state = "pending"
			}
		}
		h.writeJSON(w, 200, map[string]string{"status": state})
		return
	}
	if err != sql.ErrNoRows {
		h.writeError(w, 503, "notification receipt unavailable")
		return
	}
	if h.mailer == nil || !h.isEmailEnabled() {
		h.writeJSON(w, 200, map[string]string{"status": "unconfigured"})
		return
	}
	inserted, err := h.db.ExecContext(r.Context(), "INSERT OR IGNORE INTO raven_notification_receipts(command_id,scope,fingerprint,state) VALUES(?,?,?,'inflight')", input.ID, input.Scope, fingerprint)
	if err != nil {
		h.writeError(w, 503, "notification receipt unavailable")
		return
	}
	n, _ := inserted.RowsAffected()
	if n != 1 {
		h.writeJSON(w, 200, map[string]string{"status": "pending"})
		return
	}
	// Treat the private RPC's content as text, including in HTML-capable clients.
	// A constant envelope subject keeps caller input out of email headers.
	message := mailer.Message{To: []string{input.To}, Subject: "Raven appointment update",
		Text: html.EscapeString(input.Subject + "\n\n" + input.Text),
		HTML: "<h2>" + html.EscapeString(input.Subject) + "</h2><pre style=\"white-space:pre-wrap;font-family:inherit\">" + html.EscapeString(input.Text) + "</pre>"}
	if input.ICS != "" {
		message.Attachments = []mailer.Attachment{{Filename: "appointment.ics", ContentType: "text/calendar; charset=utf-8; method=PUBLISH", Content: []byte(input.ICS)}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	state = "accepted"
	if h.mailer.Send(ctx, message) != nil {
		state = "unknown"
	}
	receiptCtx, receiptCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer receiptCancel()
	if _, err = h.db.ExecContext(receiptCtx, "UPDATE raven_notification_receipts SET state=?,updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE command_id=?", state, input.ID); err != nil {
		h.writeError(w, 503, "notification outcome needs confirmation")
		return
	}
	h.writeJSON(w, 200, map[string]string{"status": state})
}
