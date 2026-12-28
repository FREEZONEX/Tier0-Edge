package nativeupgrade

import (
	"backend/internal/nativedesktop"
	"fmt"
	"strings"
	"testing"
)

func TestPlatformManifestIsolation(t *testing.T) {
	name := "Tier0-Edge-linux-amd64.run"
	p := nativedesktop.SiteProfile{UpdatePath: "example/channel"}
	raw := fmt.Sprintf(`{"tag_name":"v3.0.2","revision":129,"assets":[{"name":%q,"browser_download_url":%q,"revision":129,"digest":"sha256:%s","size":123}]}`, name, ossPrefix+p.UpdatePath+"/v3.0.2-revision-129-"+name, strings.Repeat("a", 64))
	parse := func(s string) (*Release, error) {
		return releaseFromManifest(strings.NewReader(s), p, name, "3.0.2", 122, false)
	}
	if r, err := parse(raw); err != nil || r == nil || r.Revision != 129 {
		t.Fatalf("release: %+v %v", r, err)
	}
	for _, bad := range []string{strings.Replace(raw, "example/channel", "another/site", 1), strings.Replace(raw, "129", "128", 1)} {
		if r, err := parse(bad); err == nil || r != nil {
			t.Fatal("accepted inconsistent platform manifest")
		}
	}
}
