package handler

import (
	"net/url"
	"slices"
	"strings"
)

// The admin UI can be on a private identity host. Never construct a guest
// link from the browser address, or substitute another host if a binding
// has gone stale. The editor must still be able to repair that event.
func (h *Handler) setBookingURL(et *eventTypeJSON) {
	origin := h.publicURL()
	if site := h.sites.ByEvent[et.ID]; site != nil {
		if site.Events[et.Slug] != et.ID {
			et.BookingURL = ""
			return
		}
		origin = site.Origin
	}
	et.BookingURL = strings.TrimRight(origin, "/") + "/book/" + url.PathEscape(et.Slug)
}

// A team or person may publish on several sites. Show all matched origins
// in a deterministic order, rather than picking one client's name at random.
func (h *Handler) directoryURLs(kind, key, id string) []string {
	links := []string{}
	if key == "" || id == "" {
		return links
	}
	path := "/" + kind + "/" + url.PathEscape(key)
	for _, site := range h.sites.ByHost {
		bindings := site.People
		if kind == "team" {
			bindings = site.Teams
		}
		if bindings[key] == id {
			links = append(links, site.Origin+path)
		}
	}
	if len(links) == 0 {
		return []string{strings.TrimRight(h.publicURL(), "/") + path}
	}
	slices.Sort(links)
	return links
}
