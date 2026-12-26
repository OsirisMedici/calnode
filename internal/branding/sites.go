package branding

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/calnode/calnode/internal/i18n"
)

// Site is a deployment-owned guest origin. Bind names to stable IDs so a
// deleted slug, handle or team cannot publish its replacement by accident.
type Site struct {
	EmbedOrigins     []string          `json:"embed_origins"`
	CountConversions bool              `json:"count_conversions"`
	Origin           string            `json:"origin"`
	Name             string            `json:"name"`
	Locale           string            `json:"locale"`
	Accent           string            `json:"accent"`
	PrivacyURL       string            `json:"privacy_url"`
	TermsURL         string            `json:"terms_url"`
	Events           map[string]string `json:"events"`
	People           map[string]string `json:"people"`
	Teams            map[string]string `json:"teams"`
}
type Sites struct {
	ByHost        map[string]*Site
	ByEvent       map[string]*Site
	InternalHosts map[string]bool
}

func (s *Site) Settings() Settings {
	return Settings{SiteWordmark: true, BusinessName: s.Name, LogoHeight: 28, LogoOpacity: 100, BannerOpacity: 100,
		PrivacyURL: s.PrivacyURL, TermsURL: s.TermsURL, FallbackLocale: s.Locale}
}

var (
	siteKey   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
	siteLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	siteColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

// Require canonical names, so default ports, trailing dots and differently
// spelled aliases cannot select conflicting brand configurations.
func canonicalSiteHost(u *url.URL) bool {
	if len(u.Hostname()) > 253 || strings.HasSuffix(u.Host, ":") {
		return false
	}
	for _, label := range strings.Split(u.Hostname(), ".") {
		if !siteLabel.MatchString(label) {
			return false
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || strconv.Itoa(n) != port || n < 1 || n > 65535 || n == 443 {
			return false
		}
	}
	return true
}

func ParseSites(raw string, serverURLs ...string) (Sites, error) {
	var sites Sites
	if strings.TrimSpace(raw) == "" {
		return sites, nil
	}
	var list []Site
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil || dec.Decode(new(any)) != io.EOF || len(list) == 0 {
		return sites, errors.New("expected a non-empty array of guest sites")
	}
	sites = Sites{ByHost: map[string]*Site{}, ByEvent: map[string]*Site{}, InternalHosts: map[string]bool{}}
	for _, base := range serverURLs {
		if base == "" {
			continue
		}
		u, err := url.Parse(base)
		if err != nil || u.Host == "" {
			return Sites{}, errors.New("invalid server origin")
		}
		sites.InternalHosts[strings.ToLower(u.Host)] = true
	}
	for i := range list {
		s := &list[i]
		bad := func(reason string) (Sites, error) { return Sites{}, fmt.Errorf("site %d: %s", i+1, reason) }
		u, err := url.Parse(s.Origin)
		if err != nil || u.Scheme != "https" || s.Origin != "https://"+u.Host || !canonicalSiteHost(u) || sites.InternalHosts[u.Host] || sites.ByHost[u.Host] != nil {
			return bad("expected a unique HTTPS origin separate from the server")
		}
		if strings.TrimSpace(s.Name) == "" || len(s.Name) > 120 || strings.ContainsAny(s.Name, "\r\n") || len(s.Events) == 0 {
			return bad("name and events required")
		}
		if s.Locale == "" {
			s.Locale = "en"
		}
		if i18n.Get(s.Locale) == nil || (s.Accent != "" && !siteColor.MatchString(s.Accent)) {
			return bad("invalid locale or accent")
		}
		for _, origin := range s.EmbedOrigins {
			v, err := url.Parse(origin)
			if err != nil || v.Scheme != "https" || origin != "https://"+v.Host || !canonicalSiteHost(v) || sites.InternalHosts[v.Host] {
				return bad("expected HTTPS embed origins outside the administrator site")
			}
		}
		for _, legal := range []string{s.TermsURL, s.PrivacyURL} {
			if legal == "" {
				continue
			}
			v, err := url.Parse(legal)
			if err != nil || v.Scheme != "https" || v.Host == "" || v.User != nil {
				return bad("invalid legal URL")
			}
		}
		for _, bindings := range []map[string]string{s.Events, s.People, s.Teams} {
			for key, id := range bindings {
				if !siteKey.MatchString(key) || !siteKey.MatchString(id) {
					return bad("invalid public name or stable ID")
				}
			}
		}
		for _, id := range s.Events {
			if sites.ByEvent[id] != nil {
				return bad("event already bound")
			}
			sites.ByEvent[id] = s
		}
		sites.ByHost[u.Host] = s
	}
	return sites, nil
}
