package handler

import (
	"encoding/json"
	"github.com/calnode/calnode/internal/calendar"
	"net/http"
)

func (h *Handler) RavenCalendars(w http.ResponseWriter, r *http.Request) {
	caller, ok := userFromContext(r.Context())
	if !ok || !caller.IsAdmin {
		h.writeError(w, 403, "admin access required")
		return
	}
	var in struct {
		Host      string                       `json:"host"`
		Provider  string                       `json:"provider"`
		Account   string                       `json:"account"`
		Save      bool                         `json:"save"`
		Calendars []calendar.CalendarSelection `json:"calendars"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || in.Host == "" || in.Provider == "" || len(in.Calendars) > 500 {
		h.writeError(w, 422, "invalid calendar selection")
		return
	}
	svc := h.getCal()
	if svc == nil {
		h.writeError(w, 422, "provider application credentials required")
		return
	}
	h.ravenCalendarMu.Lock()
	defer h.ravenCalendarMu.Unlock()
	current, err := svc.AccountCalendars(r.Context(), in.Host, in.Provider, in.Account)
	if err != nil {
		h.writeError(w, 503, "provider calendars unavailable")
		return
	}
	if in.Save {
		actual := map[string]calendar.CalendarSelection{}
		for _, c := range current {
			actual[c.ID] = c
		}
		seen := map[string]bool{}
		next := []calendar.CalendarSelection{}
		destinations := 0
		if len(in.Calendars) != len(current) {
			h.writeError(w, 409, "provider calendars changed; reload the picker")
			return
		}
		for _, wanted := range in.Calendars {
			c, found := actual[wanted.ID]
			if !found || seen[wanted.ID] || wanted.IsDestination && !c.Writable {
				h.writeError(w, 422, "invalid calendar selection")
				return
			}
			seen[c.ID] = true
			c.CheckConflicts = wanted.CheckConflicts
			c.IsDestination = wanted.IsDestination
			if c.IsDestination {
				destinations++
			}
			next = append(next, c)
		}
		if destinations > 1 {
			h.writeError(w, 422, "choose one linked calendar")
			return
		}
		if err = svc.SetAccountCalendars(r.Context(), in.Host, in.Provider, in.Account, next); err != nil {
			h.writeError(w, 503, "calendar selection could not be saved")
			return
		}
		current = next
	}
	if current == nil {
		current = []calendar.CalendarSelection{}
	}
	h.writeJSON(w, 200, map[string]any{"calendars": current})
}
