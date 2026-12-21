package nativedesktop

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func LookupSiteProfile(name string) (SiteProfile, bool) {
	profile, found := siteProfiles[name]
	return profile, found
}

func PackageSiteProfile(programRoot string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(programRoot, "package.json"))
	if err != nil {
		return "", err
	}
	var manifest struct {
		SiteProfile string `json:"siteProfile"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", err
	}
	if manifest.SiteProfile == "" {
		manifest.SiteProfile = LegacySiteProfile
	}
	_, found := LookupSiteProfile(manifest.SiteProfile)
	if !found {
		return "", fmt.Errorf("unknown native Edge site profile %q", manifest.SiteProfile)
	}
	return manifest.SiteProfile, nil
}
