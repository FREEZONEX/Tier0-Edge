package appinstall

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"backend/internal/domain/common"
	"backend/internal/domain/unsmeta"
	"github.com/go-json-experiment/json"
	"github.com/go-json-experiment/json/jsontext"
)

// BundleKiosk describes candidate views only. It grants no access to the App
// or its data and must never substitute for device or user authorization.
type BundleKiosk struct {
	SchemaVersion int         `json:"schemaVersion"`
	Views         []KioskView `json:"views"`
}

type KioskView struct {
	Key         string   `json:"key"`
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	EntryPath   string   `json:"entryPath"`
	ReadPaths   []string `json:"readPaths"`
}

// InstalledKioskViews applies the same strict validation at the point of use.
// Old releases have no declaration. Do not infer one from other manifest fields.
func InstalledKioskViews(manifest []byte) ([]KioskView, error) {
	var m struct {
		Kiosk jsontext.Value `json:"kiosk"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil || len(m.Kiosk) == 0 {
		return nil, err
	}
	k, err := parseBundleKiosk(m.Kiosk)
	if err != nil {
		return nil, err
	}
	return k.Views, nil
}

// ResolveKiosk checks the release and its live port in a single route snapshot.
// Never follow an old screen grant to a newly installed process.
func (s *Service) ResolveKiosk(id, release string) (port int, root bool, err error) {
	route, err := s.resolveRoute(id)
	if err != nil || release == "" || route.releaseID != release {
		return 0, false, errors.New("kiosk release is not running")
	}
	return route.port, route.servesAtRoot(), nil
}

// Exact, App-relative GET paths. Reject ambiguous spellings instead of
// normalizing a declaration into a different endpoint.
var kioskPath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)

func validKioskPath(p string) bool {
	// The native gateway owns this namespace when an App serves at root.
	return len(p) <= 512 && p != "/__tier0" && !strings.HasPrefix(p, "/__tier0/") &&
		kioskPath.MatchString(p) && path.Clean(p) == p
}

// Optional text may be omitted, but an explicit null must not silently become
// an empty string. PostgreSQL jsonb also cannot store U+0000.
var kioskStrings = json.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst *string) error {
	token, err := dec.ReadToken()
	if err != nil {
		return err
	}
	s := token.String()
	if token.Kind() != '"' || strings.TrimSpace(s) == "" || strings.ContainsRune(s, 0) {
		return errors.New("expected a nonblank string without NUL")
	}
	*dst = s
	return nil
})

func parseBundleKiosk(raw []byte) (*BundleKiosk, error) {
	var k BundleKiosk
	// Unlike encoding/json v1, this decoder rejects duplicate keys and
	// matches field names case-sensitively. Move to encoding/json/v2
	// once stable, preserving these checks.
	if err := json.Unmarshal(raw, &k, json.RejectUnknownMembers(true), json.WithUnmarshalers(kioskStrings)); err != nil {
		return nil, fmt.Errorf("kiosk.json: %w", err)
	}
	if k.SchemaVersion != 1 || len(k.Views) == 0 || len(k.Views) > 32 {
		return nil, errors.New("kiosk.json requires schemaVersion=1 and 1 to 32 views")
	}
	keys := map[string]bool{}
	for i := range k.Views {
		view := &k.Views[i]
		if !unsmeta.ValidID(view.Key) || keys[view.Key] {
			return nil, fmt.Errorf("kiosk.json: invalid or duplicate views[%d].key", i)
		}
		keys[view.Key] = true
		view.Name = strings.TrimSpace(view.Name)
		view.Description = strings.TrimSpace(view.Description)
		if common.ExceedNameLimit(view.Name) || common.ExceedDescLimit(view.Description) {
			return nil, fmt.Errorf("kiosk.json: views[%d] name or description exceeds length limit", i)
		}
		if !validKioskPath(view.EntryPath) {
			return nil, fmt.Errorf("kiosk.json: invalid views[%d].entryPath", i)
		}
		if len(view.ReadPaths) == 0 || len(view.ReadPaths) > 32 {
			return nil, fmt.Errorf("kiosk.json: views[%d] requires 1 to 32 readPaths", i)
		}
		seen := map[string]bool{view.EntryPath: true}
		for j, p := range view.ReadPaths {
			if !validKioskPath(p) || seen[p] {
				return nil, fmt.Errorf("kiosk.json: invalid or duplicate views[%d].readPaths[%d]", i, j)
			}
			seen[p] = true
		}
	}
	return &k, nil
}
