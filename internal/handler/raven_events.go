package handler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/calendar"
)

// RavenEvent is a private, durable effect after Raven's canonical transaction.
// A provider's uncertain create outcome is never retried as another create.
func (h *Handler) RavenEvent(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	var in struct {
		ID              string    `json:"command_id"`
		CapacityCommand string    `json:"capacity_command"`
		Scope           string    `json:"scope"`
		Session         string    `json:"session"`
		Item            string    `json:"item"`
		Host            string    `json:"host"`
		Cancel          bool      `json:"cancel"`
		Start           time.Time `json:"start"`
		End             time.Time `json:"end"`
		ReservedStart   time.Time `json:"reserved_start"`
		ReservedEnd     time.Time `json:"reserved_end"`
		Title           string    `json:"title"`
		Location        string    `json:"location"`
		AddMeet         bool      `json:"add_meet"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32768)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || len(in.ID) != 36 || len(in.CapacityCommand) != 36 || in.Scope == "" || len(in.Session) > 500 || in.Session == "" || in.Host == "" || len(in.Title) > 1000 || len(in.Location) > 4000 || (!in.Cancel && (!in.End.After(in.Start) || in.Start.Before(in.ReservedStart) || in.End.After(in.ReservedEnd))) {
		h.writeError(w, 422, "invalid calendar effect")
		return
	}
	h.ravenCalendarMu.Lock()
	defer h.ravenCalendarMu.Unlock()
	raw, _ := json.Marshal(in)
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	var oldScope, oldFingerprint, state, response string
	err := h.db.QueryRowContext(r.Context(), "SELECT scope,fingerprint,state,response FROM raven_external_receipts WHERE command_id=?", in.ID).Scan(&oldScope, &oldFingerprint, &state, &response)
	if err == nil {
		if oldScope != in.Scope || oldFingerprint != fingerprint {
			h.writeError(w, 409, "calendar effect changed")
			return
		}
		if state == "inflight" {
			h.writeJSON(w, 200, map[string]string{"status": "unknown"})
			return
		}
		var result map[string]string
		_ = json.Unmarshal([]byte(response), &result)
		h.writeJSON(w, 200, result)
		return
	}
	if err != sql.ErrNoRows {
		h.writeError(w, 503, "calendar effect receipt unavailable")
		return
	}
	var finalized sql.NullString
	if err = h.db.QueryRowContext(r.Context(), "SELECT finalized_at FROM raven_capacity_commands WHERE command_id=? AND scope=?", in.CapacityCommand, in.Scope).Scan(&finalized); err != nil || !finalized.Valid {
		h.writeJSON(w, 200, map[string]string{"status": "pending"})
		return
	}
	var pending int
	err = h.db.QueryRowContext(r.Context(), "SELECT count(*) FROM raven_capacity_pending p JOIN raven_capacity_keys k ON k.item_id=p.item_id WHERE k.capacity_key=?", "person:"+in.Host).Scan(&pending)
	if err != nil {
		h.writeError(w, 503, "calendar capacity unavailable")
		return
	}
	if pending > 0 {
		h.writeJSON(w, 200, map[string]string{"status": "pending"})
		return
	}
	var provider, calendarID, eventID, joinURL, eventState string
	err = h.db.QueryRowContext(r.Context(), "SELECT provider,calendar_id,event_id,join_url,state FROM raven_external_events WHERE scope=? AND session_key=? AND host=?", in.Scope, in.Session, in.Host).Scan(&provider, &calendarID, &eventID, &joinURL, &eventState)
	if err != nil && err != sql.ErrNoRows {
		h.writeError(w, 503, "calendar event unavailable")
		return
	}
	var count int
	if in.Cancel {
		err = h.db.QueryRowContext(r.Context(), "SELECT count(*) FROM raven_capacity_items i JOIN raven_capacity_keys k ON k.item_id=i.id WHERE i.scope=? AND i.session_key=? AND k.capacity_key=?", in.Scope, in.Session, "person:"+in.Host).Scan(&count)
		if err != nil {
			h.writeError(w, 503, "calendar capacity unavailable")
			return
		}
		if count > 0 || eventID == "" || eventState == "cancelled" {
			h.writeJSON(w, 200, map[string]string{"status": "superseded"})
			return
		}
	} else {
		var start, end string
		err = h.db.QueryRowContext(r.Context(), "SELECT i.start_at,i.end_at FROM raven_capacity_items i JOIN raven_capacity_keys k ON k.item_id=i.id WHERE i.id=? AND i.scope=? AND i.session_key=? AND k.capacity_key=?", in.Item, in.Scope, in.Session, "person:"+in.Host).Scan(&start, &end)
		startTime, _ := time.Parse(time.RFC3339Nano, start)
		endTime, _ := time.Parse(time.RFC3339Nano, end)
		if err == sql.ErrNoRows || (err == nil && (!startTime.Equal(in.ReservedStart) || !endTime.Equal(in.ReservedEnd))) {
			h.writeJSON(w, 200, map[string]string{"status": "superseded"})
			return
		}
		if err != nil {
			h.writeError(w, 503, "calendar capacity unavailable")
			return
		}
	}
	svc := h.getCal()
	if svc == nil {
		h.writeJSON(w, 200, map[string]string{"status": "unconfigured"})
		return
	}
	if !in.Cancel && (eventID == "" || eventState == "cancelled") {
		ready, e := svc.HasDestination(r.Context(), in.Host)
		if e != nil || !ready {
			h.writeJSON(w, 200, map[string]string{"status": "unconfigured"})
			return
		}
	}
	if _, err = h.db.ExecContext(r.Context(), "INSERT INTO raven_external_receipts(command_id,scope,fingerprint,state) VALUES(?,?,?,'inflight')", in.ID, in.Scope, fingerprint); err != nil {
		h.writeError(w, 503, "calendar effect receipt unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if in.Cancel {
		err = svc.CancelEvent(ctx, in.Host, calendarID, eventID, provider)
		eventState = "cancelled"
	} else if eventID != "" && eventState == "active" {
		err = svc.UpdateEvent(ctx, in.Host, calendarID, eventID, provider, in.Start, in.End)
	} else {
		eventID, joinURL, calendarID, provider, err = svc.CreateEvent(ctx, in.Host, calendar.CreateEventParams{Summary: in.Title, Location: in.Location, Start: in.Start, End: in.End, AddMeet: in.AddMeet})
		eventState = "active"
		if err == nil && eventID == "" {
			err = calendar.ErrEventUnreachable
		}
	}
	result := map[string]string{"status": "synced", "join_url": joinURL}
	if err != nil {
		result["status"] = "unknown"
	} else {
		_, err = h.db.ExecContext(ctx, `INSERT INTO raven_external_events(scope,session_key,host,provider,calendar_id,event_id,join_url,start_at,end_at,state) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(scope,session_key,host) DO UPDATE SET provider=excluded.provider,calendar_id=excluded.calendar_id,event_id=excluded.event_id,join_url=excluded.join_url,start_at=excluded.start_at,end_at=excluded.end_at,state=excluded.state`, in.Scope, in.Session, in.Host, provider, calendarID, eventID, joinURL, in.Start.UTC().Format(time.RFC3339Nano), in.End.UTC().Format(time.RFC3339Nano), eventState)
		if err != nil {
			result["status"] = "unknown"
		}
	}
	encoded, _ := json.Marshal(result)
	receiptCtx, receiptCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer receiptCancel()
	if _, err = h.db.ExecContext(receiptCtx, "UPDATE raven_external_receipts SET state=?,response=? WHERE command_id=?", result["status"], string(encoded), in.ID); err != nil {
		h.writeError(w, 503, "calendar effect outcome needs confirmation")
		return
	}
	h.writeJSON(w, 200, result)
}
