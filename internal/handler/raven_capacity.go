package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/slots"
)

func (h *Handler) RavenProviderStatus(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var input struct {
		Host string `json:"host"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil {
		h.writeError(w, 400, "invalid host")
		return
	}
	providers := []string{}
	connections := []calendar.Connection{}
	svc := h.getCal()
	if svc != nil {
		providers = svc.ProviderNames()
		if input.Host != "" {
			var err error
			connections, err = svc.Connections(r.Context(), input.Host)
			if err != nil {
				h.writeError(w, 503, "connection status unavailable")
				return
			}
			if connections == nil {
				connections = []calendar.Connection{}
			}
		}
	}
	video := map[string]bool{"google_meet": false, "teams": false}
	if svc != nil && input.Host != "" {
		for kind, provider := range map[string]string{"google_meet": "google", "teams": "microsoft"} {
			if svc.Provider(provider) != nil {
				ready, err := svc.CanAutoGenerate(r.Context(), input.Host, kind)
				if err != nil {
					h.writeError(w, 503, "video connection status unavailable")
					return
				}
				video[kind] = ready
			}
		}
	}
	h.writeJSON(w, 200, map[string]any{"providers": providers, "video": video, "connections": connections, "unconfigured_providers": unconfiguredProviders(svc), "shared_capacity": true, "external_event_sync": true, "email_enabled": h.mailer != nil && h.isEmailEnabled()})
}

func (h *Handler) RavenConnectProvider(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var input struct {
		Host     string `json:"host"`
		Provider string `json:"provider"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || (input.Provider != "google" && input.Provider != "microsoft") {
		h.writeError(w, 400, "invalid provider")
		return
	}
	var count int
	if h.db.QueryRowContext(r.Context(), "SELECT count(*) FROM users WHERE id=? AND archived_at IS NULL", input.Host).Scan(&count) != nil || count != 1 {
		h.writeError(w, 422, "unknown person")
		return
	}
	svc := h.getCal()
	if svc == nil || svc.Provider(input.Provider) == nil {
		h.writeError(w, 422, "provider application credentials required")
		return
	}
	provider := svc.Provider(input.Provider)
	state, err := provider.EncryptState(input.Provider + stateSep + input.Host)
	if err != nil {
		h.writeError(w, 503, "authorization unavailable")
		return
	}
	h.writeJSON(w, 200, map[string]string{"url": provider.AuthURL(state)})
}

func (h *Handler) RavenDisconnectProvider(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var input struct {
		Host     string `json:"host"`
		Provider string `json:"provider"`
		Account  string `json:"account"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.Host == "" || input.Provider == "" {
		h.writeError(w, 400, "invalid connection")
		return
	}
	svc := h.getCal()
	if svc == nil {
		h.writeError(w, 422, "provider unavailable")
		return
	}
	if err := svc.DisconnectOne(r.Context(), input.Host, input.Provider, input.Account); err != nil {
		h.writeError(w, 422, "connection unavailable")
		return
	}
	h.writeJSON(w, 200, map[string]bool{"disconnected": true})
}

func (h *Handler) RavenAvailability(w http.ResponseWriter, r *http.Request) {
	h.ravenCalendarMu.RLock()
	defer h.ravenCalendarMu.RUnlock()
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var input struct {
		Candidates []booking.CapacityCommand `json:"candidates"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Candidates) > 1000 {
		h.writeError(w, 400, "invalid availability query")
		return
	}
	available := make([]bool, 0, len(input.Candidates))
	// One provider request per person and range, rather than one per time slot.
	type hostRange struct{ start, end time.Time }
	ranges := map[string]hostRange{}
	for _, command := range input.Candidates {
		for _, item := range command.Items {
			for _, key := range item.Keys {
				if !strings.HasPrefix(key.Key, "person:") {
					continue
				}
				host := strings.TrimPrefix(key.Key, "person:")
				window, exists := ranges[host]
				if !exists || item.Start.Before(window.start) {
					window.start = item.Start
				}
				if !exists || item.End.After(window.end) {
					window.end = item.End
				}
				ranges[host] = window
			}
		}
	}
	busyByHost := map[string][]slots.Interval{}
	// Name everyone who has to reconnect, not just whoever was checked first.
	var reconnect []string
	for host, window := range ranges {
		var count int
		if h.db.QueryRowContext(r.Context(), "SELECT count(*) FROM users WHERE id=? AND archived_at IS NULL", host).Scan(&count) != nil || count != 1 {
			h.writeError(w, 422, "unknown person")
			return
		}
		if cal := h.getCal(); cal != nil {
			owned, err := h.ravenOwnedEvents(r.Context(), host)
			if err != nil {
				h.writeError(w, 503, "provider event state unavailable")
				return
			}
			busy, err := cal.FreeBusyExcluding(r.Context(), host, window.start, window.end, owned)
			if calendar.IsReauthErr(err) {
				reconnect = append(reconnect, host)
				continue
			}
			if err != nil {
				h.writeError(w, 503, "provider availability unavailable")
				return
			}
			busyByHost[host] = busy
		}
	}
	if len(reconnect) > 0 {
		h.writeReconnect(w, "provider availability unavailable", reconnect)
		return
	}
	for _, command := range input.Candidates {
		command.DryRun = true
		free := true
		for _, item := range command.Items {
			for _, key := range item.Keys {
				if strings.HasPrefix(key.Key, "person:") {
					host := strings.TrimPrefix(key.Key, "person:")
					if ravenBusyConflicts(busyByHost[host], item) {
						free = false
					}
				}
			}
		}
		if !free {
			available = append(available, false)
			continue
		}
		_, err := h.bookingSvc.ReserveCapacity(r.Context(), command)
		if errors.Is(err, booking.ErrDoubleBooked) || errors.Is(err, booking.ErrCapacityCommand) {
			available = append(available, false)
			continue
		}
		if err != nil {
			h.writeError(w, 503, "capacity availability unavailable")
			return
		}
		available = append(available, true)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"available": available})
}

// RavenCapacity is a private integration command. Only an instance administrator
// may manage capacity across people; customer-facing handlers cannot call it.
func (h *Handler) RavenCapacity(w http.ResponseWriter, r *http.Request) {
	h.ravenCalendarMu.RLock()
	defer h.ravenCalendarMu.RUnlock()
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var command booking.CapacityCommand
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&command); err != nil {
		h.writeError(w, 400, "invalid capacity command")
		return
	}
	if result, found, err := h.bookingSvc.ReplayCapacity(r.Context(), command); found || err != nil {
		if err != nil {
			h.writeError(w, 409, "capacity command changed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	// Connected providers must succeed before a reservation is accepted. Never
	// convert an unavailable provider into an empty busy calendar.
	for _, item := range command.Items {
		for _, key := range item.Keys {
			if !strings.HasPrefix(key.Key, "person:") {
				continue
			}
			host := strings.TrimPrefix(key.Key, "person:")
			var count int
			if err := h.db.QueryRowContext(r.Context(), "SELECT count(*) FROM users WHERE id=? AND archived_at IS NULL", host).Scan(&count); err != nil || count != 1 {
				h.writeError(w, 422, "unknown scheduling person")
				return
			}
			if cal := h.getCal(); cal != nil && command.Scope != "raven-native" {
				owned, err := h.ravenOwnedEvents(r.Context(), host)
				if err != nil {
					h.writeError(w, 503, "provider event state unavailable")
					return
				}
				busy, err := cal.FreeBusyExcluding(r.Context(), host, item.Start, item.End, owned)
				if calendar.IsReauthErr(err) {
					h.writeReconnect(w, "provider availability unavailable", []string{host})
					return
				}
				if err != nil {
					h.writeError(w, 503, "provider availability unavailable")
					return
				}
				if ravenBusyConflicts(busy, item) {
					h.writeError(w, 409, "time unavailable")
					return
				}
			}
		}
	}
	result, err := h.bookingSvc.ReserveCapacity(r.Context(), command)
	if errors.Is(err, booking.ErrDoubleBooked) {
		h.writeError(w, 409, "time unavailable")
		return
	}
	if errors.Is(err, booking.ErrCapacityCommand) {
		h.writeError(w, 409, "capacity command changed")
		return
	}
	if err != nil {
		h.logger.Error("raven capacity failed", "error", err)
		h.writeError(w, 503, "capacity unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}

func (h *Handler) RavenCapacityReceipt(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var input struct {
		ID    string `json:"command_id"`
		Scope string `json:"scope"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.ID == "" || input.Scope == "" {
		h.writeError(w, 422, "invalid receipt")
		return
	}
	if strings.HasSuffix(r.URL.Path, "/finalize") {
		if err := h.bookingSvc.FinalizeCapacity(r.Context(), input.ID, input.Scope); err != nil {
			h.writeError(w, 503, "capacity finalization unavailable")
			return
		}
		h.writeJSON(w, 200, map[string]bool{"finalized": true})
		return
	}
	committed, finalized, err := h.bookingSvc.CapacityReceipt(r.Context(), input.ID, input.Scope)
	if err != nil {
		h.writeError(w, 503, "capacity receipt unavailable")
		return
	}
	h.writeJSON(w, 200, map[string]bool{"committed": committed, "finalized": finalized})
}

// ProvisionRavenHost creates a non-login scheduling identity with a stable
// global Raven ID. It sends no invitation and grants no role or API credential.
func (h *Handler) ProvisionRavenHost(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var request struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Timezone string `json:"timezone"`
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.ID) != 36 || request.Name == "" || len(request.Name) > 150 {
		h.writeError(w, 400, "invalid host")
		return
	}
	if request.Timezone == "" {
		request.Timezone = "UTC"
	}
	_, err := h.db.ExecContext(r.Context(), `INSERT INTO users(id,email,name,iana_timezone) VALUES(?,?,?,?) ON CONFLICT(id) DO NOTHING`, request.ID, "raven-"+request.ID+"@scheduling.invalid", request.Name, request.Timezone)
	if err != nil {
		h.writeError(w, 503, "host provisioning unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": request.ID})
}
