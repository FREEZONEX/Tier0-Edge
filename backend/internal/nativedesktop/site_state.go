package nativedesktop

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type FleetPaths struct {
	Identity string
	Network  string
	Agent    string
}

func DefaultFleetPaths(root string) FleetPaths {
	return FleetPaths{
		Identity: filepath.Join(root, "state", "fleet-identity"),
		Network:  filepath.Join(root, "state", "fleet-network"),
		Agent:    filepath.Join(root, "data", "fleet"),
	}
}

// FleetPathsForSite keeps the agent database, registration and network keys on
// the same site. Reuse the old layout only when its binding proves ownership.
func FleetPathsForSite(root, site string) (FleetPaths, error) {
	return fleetPathsForSite(root, site, true)
}

func fleetPathsForSite(root, site string, create bool) (FleetPaths, error) {
	profile, ok := LookupSiteProfile(site)
	if !ok {
		return FleetPaths{}, fmt.Errorf("unknown native Edge site profile %q", site)
	}
	state := filepath.Join(root, "state", "fleet-sites", site)
	paths := FleetPaths{
		Identity: filepath.Join(state, "identity"),
		Network:  filepath.Join(state, "network"),
		Agent:    filepath.Join(root, "data", "fleet-sites", site),
	}
	info, err := os.Lstat(state)
	if err == nil {
		if !info.IsDir() {
			return FleetPaths{}, fmt.Errorf("invalid native Edge Fleet state directory: %s", state)
		}
		return paths, nil
	}
	if !os.IsNotExist(err) {
		return FleetPaths{}, err
	}
	legacy := DefaultFleetPaths(root)
	if legacyFleetMatchesSite(legacy.Identity, profile) {
		return legacy, nil
	}
	if !create {
		return paths, nil
	}
	// Create the scoped directory before starting the agent so retries use the
	// same scope even if the backend has yet to write an identity there.
	return paths, os.MkdirAll(state, 0700)
}

func legacyFleetMatchesSite(dir string, profile SiteProfile) bool {
	matched := false
	for _, name := range []string{"connection.json", "connection-switch.json", "enrollment-pending.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		var record struct {
			CenterURL string `json:"centerUrl"`
		}
		if err != nil || json.Unmarshal(raw, &record) != nil || !profile.MatchesCenter(record.CenterURL) {
			return false
		}
		matched = true
	}
	return matched
}
