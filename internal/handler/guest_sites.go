package handler

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/calnode/calnode/internal/branding"
)

type guestSiteKey struct{}

func guestSite(ctx context.Context) *branding.Site {
	s, _ := ctx.Value(guestSiteKey{}).(*branding.Site)
	return s
}
func (h *Handler) SetGuestSites(sites branding.Sites) { h.sites = sites }

// GuestDomains runs before the main mux. A public origin can only reach
// guest routes, even when a visitor carries an admin cookie. The reverse
// proxy must pass the original Host and restrict the identity host separately.
func (h *Handler) GuestDomains(next http.Handler) http.Handler {
	if len(h.sites.ByHost) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		site := h.sites.ByHost[host]
		if site == nil {
			// Probes reach the process by container name or address.
			probe := r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/readyz")
			if probe || h.sites.InternalHosts[host] {
				next.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, no-store")
		if r.URL.RawPath != "" || !siteRoute(site, r.Method, r.URL.Path) || r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" {
			http.NotFound(w, r)
			return
		}
		// The global CORS list is only an upper bound. An approved site
		// must not be able to embed or post to another client's events.
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			origin := r.Header.Get("Origin")
			w.Header().Add("Vary", "Origin")
			if (origin != "" && origin != site.Origin && !slices.Contains(site.EmbedOrigins, origin)) ||
				(origin == "" && r.Header.Get("Sec-Fetch-Site") == "cross-site") {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/manage/") {
			origin, source := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
			if (origin != "" && origin != site.Origin) || (source != "" && source != "same-origin") {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
		}
		if r.URL.Path == "/" {
			// A site may have several calendars. Use a configured team or person
			// page only if it is unambiguous. Never forward a guest to the admin SPA.
			for _, pair := range []struct {
				path  string
				items map[string]string
			}{{"/team/", site.Teams}, {"/u/", site.People}, {"/book/", site.Events}} {
				if len(pair.items) == 1 {
					for name := range pair.items {
						http.Redirect(w, r, pair.path+name, http.StatusFound)
						return
					}
				}
			}
			h.siteDirectory(w, r.WithContext(context.WithValue(r.Context(), guestSiteKey{}, site)), site)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), guestSiteKey{}, site))
		// Retain only language selection. No ambient session may elevate a
		// public request or change its rate limit.
		cookies := r.Cookies()
		r.Header.Del("Cookie")
		for _, c := range cookies {
			if c.Name == langCookie {
				r.AddCookie(c)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func siteRoute(s *branding.Site, method, path string) bool {
	read := method == "GET" || method == "HEAD"
	switch path {
	case "/", "/favicon.ico", "/favicon.svg", "/booking.css", "/embed.js":
		return read
	case "/v1/bookings":
		return method == "POST" || method == "OPTIONS"
	case "/manage/slots":
		return method == "POST"
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) == 2 && read {
		switch parts[0] {
		case "avatars":
			return approvedAvatar(s, path) != ""
		case "book":
			return s.Events[parts[1]] != ""
		case "team":
			return s.Teams[parts[1]] != ""
		case "u":
			return s.People[parts[1]] != ""
		case "manage":
			return len(parts[1]) == 64
		}
	}
	if len(parts) == 3 && parts[0] == "manage" && len(parts[1]) == 64 && method == "POST" {
		return parts[2] == "reschedule" || parts[2] == "cancel"
	}
	if len(parts) == 4 && read && parts[0] == "v1" && parts[1] == "event-types" && s.Events[parts[2]] != "" {
		return parts[3] == "questions" || parts[3] == "public" || parts[3] == "slots"
	}
	return false
}

// A private API lookup can still read bound events by ID. Public clients
// must match both the allowed site and the current stable event ID.
func (h *Handler) siteEvent(ctx context.Context, slug, id string) bool {
	s := guestSite(ctx)
	if s == nil {
		return h.sites.ByEvent[id] == nil
	}
	return s.Events[slug] == id && id != ""
}
func (h *Handler) siteReceipt(ctx context.Context, eventID string) bool {
	return guestSite(ctx) == h.sites.ByEvent[eventID]
}

// A branded host may only serve local avatars of explicitly listed people.
// Unlisted hosts still get initials, without sending the browser off-site.
func approvedAvatar(s *branding.Site, path string) string {
	if s == nil {
		return path
	}
	for _, id := range s.People {
		if path == "/avatars/"+id {
			return path
		}
	}
	return ""
}

func (h *Handler) siteDirectory(w http.ResponseWriter, r *http.Request, s *branding.Site) {
	loc := h.resolveLocale(r)
	items, err := h.directoryItems(r.Context(), loc, `et.is_public=1 AND et.is_active=1 AND et.archived_at IS NULL AND EXISTS (SELECT 1 FROM users u WHERE u.id=et.user_id AND u.archived_at IS NULL)`)
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if len(items) == 0 {
		http.NotFound(w, r)
		return
	}
	h.renderDirectory(w, r, directoryPageData{Title: s.Name, Initial: firstRune(s.Name), Subtitle: loc.Tf("directory_team_subtitle", s.Name), Items: items})
}

func siteAccent(ctx context.Context, fallback string) string {
	if s := guestSite(ctx); s != nil {
		return accentOrDefault(s.Accent)
	}
	return fallback
}
func (h *Handler) siteTracking(ctx context.Context) trackingSettings {
	if guestSite(ctx) != nil {
		return trackingSettings{}
	}
	return h.loadTrackingSettings(ctx)
}
