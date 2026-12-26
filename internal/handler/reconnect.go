package handler

import (
	"net/http"
	"slices"
)

// reconnectCode tells an integration that a person has to sign in to their
// calendar again. Any other calendar failure may clear up by itself.
const reconnectCode = "calendar_reconnect"

// writeReconnect fails closed like any other calendar outage, and also names the
// hosts whose sign-in expired. Only authenticated integrations may receive it:
// guests must not learn about a host's account. Provider errors are never echoed.
func (h *Handler) writeReconnect(w http.ResponseWriter, msg string, hosts []string) {
	slices.Sort(hosts)
	h.writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": msg, "code": reconnectCode, "reconnect_hosts": hosts,
	})
}
