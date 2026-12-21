package product

import (
	"reflect"
	"strings"
	"testing"
)

func TestEdgeNativeCapabilities(t *testing.T) {
	for _, platform := range []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"} {
		id := Identity{Edition: "edge", Platform: platform, Deployment: "native"}
		caps := Resolve(id, false, nil)
		for _, key := range []string{"uns", "source", "stream", "fleetEdge", "openapi", "mcp", "runtime", "app", "appCatalog", "launchpad"} {
			if !caps[key].Enabled {
				t.Errorf("%s: %s unavailable", platform, key)
			}
		}
		for _, key := range []string{"fleetCenter", "uns.agent", "containerConsole", "audit"} {
			if caps[key].Enabled {
				t.Errorf("%s: unexpected capability %s", platform, key)
			}
		}
		id.Edition = "enterprise"
		if SupportsInstallation(id) {
			t.Errorf("%s: unexpected Enterprise installation", platform)
		}
	}
}

func TestSingleCapabilityMatchesCatalogResolution(t *testing.T) {
	for target := range catalog.Targets {
		slash := strings.LastIndexByte(target, '/')
		for edition := range catalog.Editions {
			id := Identity{Edition: edition, Platform: target[:slash], Deployment: target[slash+1:]}
			for _, activated := range []bool{false, true} {
				for _, featureAllowed := range []func(string) bool{nil, func(feature string) bool { return feature == "cluster" }, func(string) bool { return true }} {
					for name, want := range Resolve(id, activated, featureAllowed) {
						if got := ResolveCapability(id, name, activated, featureAllowed); !reflect.DeepEqual(want, got) {
							t.Fatalf("%+v activated=%t capability %s: got %+v, want %+v", id, activated, name, got, want)
						}
					}
				}
			}
		}
	}
}
