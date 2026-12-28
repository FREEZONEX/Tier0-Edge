package nativedesktop

import (
	"encoding/json"
	"testing"
)

func TestPackageSitePins(t *testing.T) {
	const site = "example"
	config := SiteProfile{CloudOrigin: "https://example.org", UpdatePath: "example/channel", DefaultLanguage: "en"}
	prior := SitePins
	t.Cleanup(func() { SitePins = prior; packageProfiles.Delete(site) })
	check := func(name string, p SiteProfile, want bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"siteProfile": name, "siteConfig": p})
		got, err := SiteFromManifest(b)
		if (err == nil) != want || want && got != name {
			t.Fatalf("unexpected site %q: %v", got, err)
		}
	}
	check(site, config, false)
	SitePins = pin(site, config)
	check("other", config, false)
	check(DefaultSiteProfile, config, false)
	check(site, config, true)
	wrong := config
	wrong.CloudOrigin = "https://other.example.org"
	check(site, wrong, false)
	wrong = config
	wrong.UpdatePath = "other/channel"
	check(site, wrong, false)
}
