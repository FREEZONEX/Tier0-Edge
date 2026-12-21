package openlineage

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
)

// The testdata/spec files are the published OpenLineage 1.55.0 schemas.
func specLoader(t *testing.T) jsonschema.Loader {
	t.Helper()
	schemas := map[string]*jsonschema.Schema{}
	files, err := filepath.Glob("testdata/spec/*.json")
	require.NoError(t, err)
	facetFiles, err := filepath.Glob("testdata/spec/facets/*.json")
	require.NoError(t, err)
	for _, file := range append(files, facetFiles...) {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		var schema jsonschema.Schema
		require.NoError(t, json.Unmarshal(raw, &schema), file)
		schemas[schema.ID] = &schema
	}
	return func(uri *url.URL) (*jsonschema.Schema, error) {
		key := *uri
		key.Fragment = ""
		if schema, ok := schemas[key.String()]; ok {
			return schema, nil
		}
		return nil, fmt.Errorf("schema %s is not vendored", key.String())
	}
}

func validateAgainst(t *testing.T, loader jsonschema.Loader, schemaURL string, instance any) {
	t.Helper()
	root := &jsonschema.Schema{Ref: schemaURL}
	resolved, err := root.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://tier0.test/root.json", Loader: loader})
	require.NoError(t, err, schemaURL)
	require.NoError(t, resolved.Validate(instance), schemaURL)
}

// validateFacets checks every facet object against the schema it names.
func validateFacets(t *testing.T, loader jsonschema.Loader, facets any) int {
	t.Helper()
	count := 0
	for name, facet := range facets.(map[string]any) {
		object := facet.(map[string]any)
		schemaURL, _ := object["_schemaURL"].(string)
		require.NotEmpty(t, schemaURL, name)
		require.Equal(t, Producer, object["_producer"], name)
		if strings.HasPrefix(name, CustomFacetPrefix) {
			require.Contains(t, schemaURL, "/2-0-2/OpenLineage.json#/$defs/", name)
		}
		validateAgainst(t, loader, schemaURL, object)
		count++
	}
	return count
}

func sampleJob() JobSpec {
	return JobSpec{
		Name:           "sources/8800101001/bindings/bind-turning",
		JobType:        "SOURCE_BINDING",
		ProcessingType: ProcessingStreaming,
		Description:    "车削温度",
		Facets:         map[string]map[string]any{"stream": {"streamId": "8800103001", "release": 1}},
		Inputs: []DatasetSpec{{
			Namespace: "mqtt://gateway.example:1883", Name: "factory/turning/temp", Type: "TOPIC",
			DataSource: &DataSourceSpec{Name: "MES MQTT 来源", URI: "mqtt://gateway.example:1883"},
		}},
		Outputs: []DatasetSpec{{
			Namespace: "tier0://tier0.example", Name: "collections/c_signal/samples",
			Description: "温度测点", Type: "TABLE", SubType: "TIMESERIES",
			Fields: []SchemaField{
				{Name: "recordId", Type: "string"},
				{Name: "time", Type: "timestamp"},
				{Name: "value", Type: "double", Description: "unit: °C"},
				{Name: "detail", Type: "struct", Fields: []SchemaField{{Name: "raw", Type: "long"}}},
			},
			Symlinks:     []Identifier{{Namespace: "tier0://tier0.example", Name: "namespace/车间/温度", Type: "TOPIC"}},
			Tags:         []Tag{{Key: "sensitive", Value: "true", Source: "TIER0", Field: "detail.raw"}},
			Catalog:      &CatalogSpec{Framework: "tier0", Type: "uns", Name: "tier0.example"},
			Facets:       map[string]map[string]any{"collection": {"collectionId": "c_signal", "revision": 3}},
			OutputFacets: map[string]map[string]any{"target": {"recordId": "turning-temp"}},
			ColumnLineage: map[string][]InputField{"value": {{
				Namespace: "mqtt://gateway.example:1883", Name: "factory/turning/temp", Field: "rawTemp",
				Transformations: []Transformation{{Type: "DIRECT", Subtype: "TRANSFORMATION"}},
			}}},
		}},
	}
}

func TestEventsMatchPublishedSchemas(t *testing.T) {
	loader := specLoader(t)
	for _, profile := range []Profile{ProfileGeneric, ProfileAtlan, ProfileSnowflake} {
		job := sampleJob()
		fingerprint := Fingerprint("target-a", job)
		events := Events(job, BuildOptions{
			JobNamespace: "tier0-prod", Profile: profile, RunID: RunID("target-a", job.Name, fingerprint),
			EventTime: time.UnixMilli(1791597600123), EngineName: "Tier0 Enterprise", EngineVersion: "3.0.0",
		})
		if profile == ProfileSnowflake {
			require.Len(t, events, 1)
		} else {
			require.Len(t, events, 2)
			require.Equal(t, EventStart, events[0].EventType)
			require.Equal(t, events[0].Run.RunID, events[1].Run.RunID)
		}
		last := events[len(events)-1]
		require.Equal(t, EventComplete, last.EventType)
		require.Equal(t, "2026-10-10T02:00:00.123Z", last.EventTime)
		facets := 0
		for _, event := range events {
			raw, err := json.Marshal(event)
			require.NoError(t, err)
			var instance map[string]any
			require.NoError(t, json.Unmarshal(raw, &instance))
			validateAgainst(t, loader, RunEventSchemaURL, instance)
			facets += validateFacets(t, loader, instance["job"].(map[string]any)["facets"])
			facets += validateFacets(t, loader, instance["run"].(map[string]any)["facets"])
			for _, key := range []string{"inputs", "outputs"} {
				for _, dataset := range instance[key].([]any) {
					object := dataset.(map[string]any)
					if object["facets"] != nil {
						facets += validateFacets(t, loader, object["facets"])
					}
					if object["outputFacets"] != nil {
						facets += validateFacets(t, loader, object["outputFacets"])
					}
				}
			}
		}
		require.Greater(t, facets, 12, "every facet kind is checked")
	}
}

func TestStartCarriesNamesOnly(t *testing.T) {
	events := Events(sampleJob(), BuildOptions{JobNamespace: "ns", Profile: ProfileAtlan, RunID: "00000000-0000-0000-0000-000000000001"})
	require.Nil(t, events[0].Outputs[0].Facets)
	require.Nil(t, events[0].Inputs[0].Facets)
	require.NotNil(t, events[1].Outputs[0].Facets["schema"])
	require.NotNil(t, events[1].Outputs[0].Facets["columnLineage"])
	require.NotNil(t, events[0].Job.Facets["jobType"])
}

func TestRemovalDeclaresNoDatasets(t *testing.T) {
	job := JobSpec{Name: "apps/a1", JobType: "APP", ProcessingType: ProcessingService}
	events := Events(job, BuildOptions{JobNamespace: "ns", Profile: ProfileGeneric, RunID: "00000000-0000-0000-0000-000000000002"})
	raw, err := json.Marshal(events[1])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"inputs":[]`)
	require.Contains(t, string(raw), `"outputs":[]`)
}

func TestFingerprintAndRunID(t *testing.T) {
	job := sampleJob()
	first := Fingerprint("scope", job)
	require.Equal(t, first, Fingerprint("scope", sampleJob()))
	require.NotEqual(t, first, Fingerprint("other-scope", job))
	job.Outputs[0].Fields = job.Outputs[0].Fields[:1]
	require.NotEqual(t, first, Fingerprint("scope", job))
	require.Equal(t, RunID("s", "j", first), RunID("s", "j", first))
	require.NotEqual(t, RunID("s", "j", first), RunID("s", "j2", first))
	require.Len(t, RunID("s", "j", first), 36)
	require.True(t, ProfileAtlan.Valid())
	require.False(t, Profile("marquez").Valid())
}

func TestSchemaValidationRejectsInvalidFacets(t *testing.T) {
	loader := specLoader(t)
	root := &jsonschema.Schema{Ref: jobTypeSchemaURL}
	resolved, err := root.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://tier0.test/root.json", Loader: loader})
	require.NoError(t, err)
	require.Error(t, resolved.Validate(map[string]any{"_producer": Producer, "_schemaURL": jobTypeSchemaURL, "processingType": "STREAMING"}))
	event := map[string]any{"eventTime": "2026-01-01T00:00:00Z", "producer": Producer, "schemaURL": RunEventSchemaURL,
		"run": map[string]any{}, "job": map[string]any{"namespace": "ns", "name": "j"}}
	root = &jsonschema.Schema{Ref: RunEventSchemaURL}
	resolved, err = root.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://tier0.test/root.json", Loader: loader})
	require.NoError(t, err)
	require.Error(t, resolved.Validate(event), "runId is required")
}
