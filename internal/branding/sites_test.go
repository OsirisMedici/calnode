package branding

import (
	"strings"
	"testing"
)

func TestSiteConfig(t *testing.T) {
	raw := `[{"origin":"https://north.example","name":"North","locale":"es","events":{"design":"id-1"},"accent":"#183452","privacy_url":"https://north.example/privacy"}]`
	sites, err := ParseSites(raw, "https://admin.example")
	if err != nil || sites.ByEvent["id-1"] != sites.ByHost["north.example"] || sites.ByHost["north.example"].Settings().BusinessName != "North" {
		t.Fatal(err)
	}
	for _, bad := range []string{"[]", "null", raw + "{}",
		strings.Replace(raw, `"events"`, `"embed_origins":["https://*.example"],"events"`, 1),
		strings.Replace(raw, `"events"`, `"embed_origins":["https://admin.example"],"events"`, 1),
		strings.Replace(raw, `"events"`, `"embed_origins":["https://allowed.example/path"],"events"`, 1),
		strings.Replace(raw, "north.example", "north.example:443", 1),
		strings.Replace(raw, "north.example", "north.example:65536", 1),
		strings.Replace(raw, "north.example", "north.-example", 1),
		strings.Replace(raw, "north.example", "north.example:0", 1),
		strings.Replace(raw, "https://north.example", "https://admin.example", 1),
		strings.Replace(raw, "https://north.example", "http://north.example", 1),
		strings.Replace(raw, "https://north.example", "https://north.example/path", 1),
		strings.Replace(raw, "https://north.example", "https://x@north.example", 1),
		strings.Replace(raw, "https://north.example", "https://*.example", 1),
		strings.Replace(raw, "\"events\"", "\"event\"", 1),
		strings.Replace(raw, "#183452", "red", 1),
		strings.Replace(raw, "https://north.example/privacy", "javascript:alert()", 1),
		strings.Replace(raw, "\"es\"", "\"xx\"", 1),
		raw[:len(raw)-1] + `,{"origin":"https://second.example","name":"Second","events":{"new":"id-1"}}]`,
		raw[:len(raw)-1] + `,{"origin":"https://north.example","name":"Second","events":{"new":"id-2"}}]`,
	} {
		if _, err := ParseSites(bad, "https://admin.example"); err == nil {
			t.Errorf("accepted invalid mapping %s", bad)
		}
	}
}
