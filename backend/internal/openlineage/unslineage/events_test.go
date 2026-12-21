package unslineage

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/openlineage"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
)

// Every derived job must produce events that match the published schemas.
func TestDerivedEventsMatchPublishedSchemas(t *testing.T) {
	schemas := map[string]*jsonschema.Schema{}
	files, _ := filepath.Glob("../testdata/spec/*.json")
	facetFiles, _ := filepath.Glob("../testdata/spec/facets/*.json")
	for _, file := range append(files, facetFiles...) {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		var schema jsonschema.Schema
		require.NoError(t, json.Unmarshal(raw, &schema))
		schemas[schema.ID] = &schema
	}
	loader := func(uri *url.URL) (*jsonschema.Schema, error) {
		key := *uri
		key.Fragment = ""
		if schema, ok := schemas[key.String()]; ok {
			return schema, nil
		}
		return nil, fmt.Errorf("schema %s is not vendored", key.String())
	}
	validate := func(schemaURL string, instance any) {
		resolved, err := (&jsonschema.Schema{Ref: schemaURL}).Resolve(&jsonschema.ResolveOptions{BaseURI: "https://tier0.test/root.json", Loader: loader})
		require.NoError(t, err)
		require.NoError(t, resolved.Validate(instance), schemaURL)
	}
	var checkFacets func(any)
	checkFacets = func(value any) {
		facets, _ := value.(map[string]any)
		for _, facet := range facets {
			object := facet.(map[string]any)
			validate(object["_schemaURL"].(string), object)
		}
	}
	for _, job := range Derive(snapshot()) {
		events := openlineage.Events(job, openlineage.BuildOptions{JobNamespace: "tier0-prod", Profile: openlineage.ProfileAtlan,
			RunID: openlineage.RunID("s", job.Name, openlineage.Fingerprint("s", job)), EventTime: time.Now()})
		for _, event := range events {
			raw, err := json.Marshal(event)
			require.NoError(t, err)
			var instance map[string]any
			require.NoError(t, json.Unmarshal(raw, &instance))
			validate(openlineage.RunEventSchemaURL, instance)
			checkFacets(instance["job"].(map[string]any)["facets"])
			for _, key := range []string{"inputs", "outputs"} {
				for _, dataset := range instance[key].([]any) {
					checkFacets(dataset.(map[string]any)["facets"])
					checkFacets(dataset.(map[string]any)["outputFacets"])
				}
			}
		}
	}
}
