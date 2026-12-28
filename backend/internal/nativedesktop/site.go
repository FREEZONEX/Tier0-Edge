package nativedesktop

import (
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const SiteProfileEnv = "TIER0_NATIVE_SITE_PROFILE"
const DefaultSiteProfile = "aws-prod"

// LegacySiteProfile keeps installations created before site metadata on their original site.
const LegacySiteProfile = "ali-prod"

type SiteProfile struct {
	CloudOrigin     string `json:"cloudOrigin"`
	CenterOrigin    string `json:"centerOrigin"`
	UpdatePath      string `json:"updatePath"`
	DefaultLanguage string `json:"defaultLanguage"`
}

func (p SiteProfile) MatchesCenter(origin string) bool {
	origin = strings.TrimSuffix(origin, "/")
	return origin != "" && (origin == p.CloudOrigin || origin == p.CenterOrigin)
}

//go:embed site-profiles.json
var siteProfileJSON []byte

var siteProfiles = func() map[string]SiteProfile {
	var profiles map[string]SiteProfile
	if err := json.Unmarshal(siteProfileJSON, &profiles); err != nil {
		panic(err)
	}
	return profiles
}()

// SitePins is supplied at link time by the native builder. A package may
// carry an extra site, but cannot introduce an arbitrary login or OTA URL.
var SitePins string
var packageProfiles sync.Map

func LookupSiteProfile(name string) (SiteProfile, bool) {
	if profile, ok := siteProfiles[name]; ok {
		return profile, true
	}
	v, _ := packageProfiles.Load(name)
	profile, ok := v.(SiteProfile)
	return profile, ok
}

func pin(name string, p SiteProfile) string {
	fields := []string{name, p.CloudOrigin, p.CenterOrigin, p.UpdatePath, p.DefaultLanguage}
	return fmt.Sprintf("%x:%x", sha256.Sum256([]byte(name)), sha256.Sum256([]byte(strings.Join(fields, "\n"))))
}

func KnownSite(name string) bool {
	if _, found := LookupSiteProfile(name); found {
		return true
	}
	prefix := fmt.Sprintf("%x:", sha256.Sum256([]byte(name)))
	for _, entry := range strings.Split(SitePins, ",") {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

// ResolveSite validates the entire tuple, including the site name. Detached
// upgrade workers repeat the same check without relying on the launcher's cache.
func ResolveSite(name string, config *SiteProfile) (SiteProfile, bool) {
	if profile, ok := LookupSiteProfile(name); ok {
		return profile, config == nil || *config == profile
	}
	if config != nil && !strings.ContainsAny(name+config.CloudOrigin+config.CenterOrigin+config.UpdatePath+config.DefaultLanguage, "\r\n") {
		want := pin(name, *config)
		for _, entry := range strings.Split(SitePins, ",") {
			if entry == want {
				packageProfiles.Store(name, *config)
				return *config, true
			}
		}
	}
	return SiteProfile{}, false
}

func ExecutableSite() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Dir(exe)
	if filepath.Base(dir) == "backend" {
		dir = filepath.Dir(dir)
	}
	site, _ := PackageSiteProfile(dir)
	return site
}

func PackageSiteProfile(programRoot string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(programRoot, "package.json"))
	if err != nil {
		return "", err
	}
	return SiteFromManifest(raw)
}

func SiteFromManifest(raw []byte) (string, error) {
	var manifest struct {
		SiteConfig  *SiteProfile `json:"siteConfig"`
		SiteProfile string       `json:"siteProfile"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", err
	}
	if manifest.SiteProfile == "" {
		manifest.SiteProfile = LegacySiteProfile
	}
	_, found := ResolveSite(manifest.SiteProfile, manifest.SiteConfig)
	if !found {
		return "", fmt.Errorf("unknown native Edge site profile %q", manifest.SiteProfile)
	}
	return manifest.SiteProfile, nil
}
