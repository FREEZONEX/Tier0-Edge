package unslineage

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"backend/internal/openlineage"
)

// Job types of the jobType facet.
const (
	JobSourceBinding = "SOURCE_BINDING"
	JobStreamProgram = "STREAM_PROGRAM"
	JobApp           = "APP"
)

// Protocols whose resources are channels, queries or files; each one is a
// dataset, as OpenLineage names Kafka topics. Device protocols expose points,
// which become the fields of one dataset per Source.
var channelProtocols = map[string]bool{"mqtt": true, "http-api": true, "oauth2": true, "edge-sql": true, "file-read": true, "open-protocol": true}

// Prefixes of native resource references, such as "mqtt:factory/line/temp".
var resourcePrefixes = []string{"mqtt:", "opcua:", "modbus:", "s7:", "knx:", "bacnet:", "sql:", "edi:", "file-directory:", "file:",
	"openprotocol:", "usb-hid:", "http:"}

// Derive returns one job declaration per deployed Source binding, Stream
// program and (optionally) App, sorted by job name.
func Derive(s Snapshot) []openlineage.JobSpec {
	d := deriver{s: s, sources: map[string]Source{}, topics: map[string][]Topic{}}
	for _, source := range s.Sources {
		d.sources[source.ID] = source
	}
	for _, topic := range s.Topics {
		if topic.CollectionID != "" {
			d.topics[topic.CollectionID] = append(d.topics[topic.CollectionID], topic)
		}
	}
	jobs := make([]openlineage.JobSpec, 0, len(s.Programs)+len(s.Apps))
	for _, source := range s.Sources {
		for _, binding := range source.Bindings {
			if job, ok := d.binding(source, binding); ok {
				jobs = append(jobs, job)
			}
		}
	}
	for _, program := range s.Programs {
		if job, ok := d.program(program); ok {
			jobs = append(jobs, job)
		}
	}
	if s.IncludeApps {
		for _, app := range s.Apps {
			if job, ok := d.app(app); ok {
				jobs = append(jobs, job)
			}
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Name < jobs[j].Name })
	return jobs
}

type deriver struct {
	s       Snapshot
	sources map[string]Source
	topics  map[string][]Topic
}

func (d deriver) binding(source Source, binding Binding) (openlineage.JobSpec, bool) {
	collection, ok := d.s.Collections[binding.CollectionID]
	if !ok {
		return openlineage.JobSpec{}, false
	}
	refs := binding.ResourceRefs
	if binding.HTTPPath != "" {
		refs = append(append([]string{}, refs...), binding.HTTPPath)
	}
	output := d.collection(collection)
	target := map[string]any{"collectionId": collection.ID, "samples": binding.SampleEnabled}
	if binding.RecordID != "" {
		target["recordId"] = binding.RecordID
	}
	if binding.RecordIDPath != "" {
		target["recordIdPath"] = binding.RecordIDPath
	}
	output.OutputFacets = map[string]map[string]any{"target": target}
	stream := map[string]any{"sourceId": source.ID, "instanceId": binding.InstanceID}
	if binding.StreamID != "" {
		stream["streamId"] = binding.StreamID
		stream["streamRelease"] = binding.StreamRelease
	}
	description := binding.Name
	if description == "" {
		description = source.Name
	}
	return openlineage.JobSpec{
		Name:           "sources/" + source.ID + "/bindings/" + binding.InstanceID,
		JobType:        JobSourceBinding,
		ProcessingType: openlineage.ProcessingStreaming,
		Description:    description,
		Facets:         map[string]map[string]any{"stream": stream},
		Inputs:         d.sourceDatasets(source, refs),
		Outputs:        []openlineage.DatasetSpec{output},
	}, true
}

func (d deriver) program(program Program) (openlineage.JobSpec, bool) {
	inputs := []openlineage.DatasetSpec{}
	outputs := []openlineage.DatasetSpec{}
	for _, use := range program.Sources {
		if source, ok := d.sources[use.SourceID]; ok {
			inputs = append(inputs, d.sourceDatasets(source, use.Resources)...)
		}
	}
	for _, use := range program.Collections {
		var dataset openlineage.DatasetSpec
		if use.CenterID != "" {
			// The center describes its own collections; only the name is known here.
			dataset = openlineage.DatasetSpec{Namespace: "tier0-center://" + strings.ToLower(use.CenterID), Name: "collections/" + use.CollectionID, Type: "TABLE"}
		} else if collection, ok := d.s.Collections[use.CollectionID]; ok {
			dataset = d.collection(collection)
		} else {
			continue
		}
		if use.Read {
			inputs = append(inputs, dataset)
		}
		if use.Write {
			outputs = append(outputs, dataset)
		}
	}
	if len(inputs) == 0 && len(outputs) == 0 {
		return openlineage.JobSpec{}, false
	}
	stream := map[string]any{"streamId": program.StreamID}
	if program.VersionID != "" {
		stream["versionId"] = program.VersionID
	}
	description := program.Name
	if program.Description != "" {
		description = program.Name + "\n\n" + program.Description
	}
	return openlineage.JobSpec{
		Name:           "streams/" + program.StreamID,
		JobType:        JobStreamProgram,
		ProcessingType: openlineage.ProcessingStreaming,
		Description:    description,
		Facets:         map[string]map[string]any{"stream": stream},
		Inputs:         dedupe(inputs),
		Outputs:        dedupe(outputs),
	}, true
}

func (d deriver) app(app App) (openlineage.JobSpec, bool) {
	inputs := []openlineage.DatasetSpec{}
	outputs := []openlineage.DatasetSpec{}
	grants := make([]map[string]any, 0, len(app.Grants))
	for _, grant := range app.Grants {
		collection, ok := d.s.Collections[grant.CollectionID]
		if !ok {
			continue
		}
		read, write := false, false
		for _, permission := range grant.Permissions {
			switch permission {
			case "record:read", "sample:read":
				read = true
			case "record:write", "record:delete", "sample:write":
				write = true
			}
		}
		if read {
			inputs = append(inputs, d.collection(collection))
		}
		if write {
			outputs = append(outputs, d.collection(collection))
		}
		permissions := append([]string{}, grant.Permissions...)
		sort.Strings(permissions)
		grants = append(grants, map[string]any{"collectionId": grant.CollectionID, "alias": grant.Alias, "permissions": permissions})
	}
	if len(inputs) == 0 && len(outputs) == 0 {
		return openlineage.JobSpec{}, false
	}
	sort.Slice(grants, func(i, j int) bool {
		return fmt.Sprint(grants[i]["collectionId"]) < fmt.Sprint(grants[j]["collectionId"])
	})
	description := app.Name
	if app.Description != "" {
		description = app.Name + "\n\n" + app.Description
	}
	return openlineage.JobSpec{
		Name:           "apps/" + app.ID,
		JobType:        JobApp,
		ProcessingType: openlineage.ProcessingService,
		Description:    description,
		// Grants say what the App may read and write, not what it did.
		Facets:  map[string]map[string]any{"app": {"appId": app.ID, "basis": "grants", "grants": grants}},
		Inputs:  dedupe(inputs),
		Outputs: dedupe(outputs),
	}, true
}

// collection is the dataset of one collection: its records, with the sample
// history as a nested field when the collection keeps samples.
func (d deriver) collection(c Collection) openlineage.DatasetSpec {
	spec := openlineage.DatasetSpec{Namespace: d.s.Namespace, Name: "collections/" + c.ID}
	spec.Type = "TABLE"
	spec.Description = c.Name
	if c.Description != "" {
		spec.Description = c.Name + "\n\n" + c.Description
	}
	fields := []openlineage.SchemaField{{Name: "id", Type: "string", Description: "Record ID"}}
	fields = append(fields, schemaFields(c.RecordSchema)...)
	hasSamples := c.SampleSchema != nil || c.SampleSchemaMode == "record"
	if hasSamples {
		sample := []openlineage.SchemaField{{Name: "time", Type: "timestamp"}, {Name: "quality", Type: "long"}}
		sample = append(sample, schemaFields(c.SampleSchema)...)
		fields = append(fields, openlineage.SchemaField{Name: "samples", Type: "array", Description: "Sample history", Fields: sample})
	}
	spec.Fields = fields
	spec.Symlinks = []openlineage.Identifier{{Namespace: d.s.Namespace, Name: "namespace/" + d.path(c.Name, c.ParentID), Type: "UNS_PATH"}}
	topics := append([]Topic{}, d.topics[c.ID]...)
	sort.Slice(topics, func(i, j int) bool { return topics[i].ID < topics[j].ID })
	for _, topic := range topics {
		spec.Symlinks = append(spec.Symlinks, openlineage.Identifier{Namespace: d.s.Namespace, Name: "namespace/" + d.path(topic.Name, topic.ParentID), Type: "UNS_TOPIC"})
	}
	if d.s.CatalogName != "" {
		spec.Catalog = &openlineage.CatalogSpec{Framework: "tier0", Type: "uns", Name: d.s.CatalogName}
	}
	info := map[string]any{"collectionId": c.ID, "name": c.Name, "revision": c.Revision, "samples": hasSamples}
	if c.SampleSchemaMode != "" {
		info["sampleSchemaMode"] = c.SampleSchemaMode
	}
	spec.Facets = map[string]map[string]any{"collection": info}
	return spec
}

// path is the location of a tree node below its directories.
func (d deriver) path(name, parentID string) string {
	parts := []string{name}
	seen := map[string]bool{}
	for parent := parentID; parent != "" && !seen[parent]; {
		seen[parent] = true
		directory, ok := d.s.Directories[parent]
		if !ok {
			break
		}
		parts = append(parts, directory.Name)
		parent = directory.ParentID
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "/")
}

// sourceDatasets names what a Source reads: one dataset per channel for
// message protocols, one dataset per Source with the points as fields
// otherwise.
func (d deriver) sourceDatasets(source Source, refs []string) []openlineage.DatasetSpec {
	namespace, basePath := endpointNamespace(source, d.s.CatalogName)
	dataSource := &openlineage.DataSourceSpec{Name: source.Name, URI: namespace}
	info := map[string]map[string]any{"source": {"sourceId": source.ID, "protocol": source.Protocol, "role": source.Role}}
	if !channelProtocols[source.Protocol] {
		fields := make([]openlineage.SchemaField, 0, len(refs))
		for _, ref := range uniqueSorted(refs) {
			fields = append(fields, openlineage.SchemaField{Name: resourceName(ref)})
		}
		return []openlineage.DatasetSpec{{Namespace: namespace, Name: "sources/" + source.ID, Description: source.Name,
			Type: "TABLE", SubType: "DEVICE_POINTS", Fields: fields, DataSource: dataSource, Facets: info}}
	}
	datasets := []openlineage.DatasetSpec{}
	for _, ref := range uniqueSorted(refs) {
		name := resourceName(ref)
		if source.Protocol == "http-api" || source.Protocol == "oauth2" {
			name = joinPath(basePath, name)
		}
		datasets = append(datasets, openlineage.DatasetSpec{Namespace: namespace, Name: name, Description: source.Name,
			Type: "TOPIC", DataSource: dataSource, Facets: info})
	}
	if len(datasets) == 0 {
		// A binding without declared channels still reads from the Source.
		datasets = append(datasets, openlineage.DatasetSpec{Namespace: namespace, Name: "sources/" + source.ID,
			Description: source.Name, Type: "TOPIC", DataSource: dataSource, Facets: info})
	}
	return datasets
}

// endpointNamespace keeps scheme, host and port of a Source address. The
// path of an HTTP address is returned separately so it can prefix channels.
// A Source this instance serves itself is named after the instance.
func endpointNamespace(source Source, instance string) (string, string) {
	scheme := strings.ToLower(source.Protocol)
	raw := strings.TrimSpace(source.Endpoint)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = scheme + "://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "tier0-source://" + source.ID, ""
	}
	parsed.User = nil
	if parsed.Scheme == "" {
		parsed.Scheme = scheme
	}
	if strings.EqualFold(parsed.Hostname(), "managed") && instance != "" {
		return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(instance), ""
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host), strings.Trim(parsed.Path, "/")
}

// resourceName removes the protocol prefix of a native resource reference
// such as "mqtt:factory/line/temp".
func resourceName(ref string) string {
	ref = strings.TrimSpace(ref)
	for _, prefix := range resourcePrefixes {
		if strings.HasPrefix(ref, prefix) {
			return strings.TrimPrefix(ref, prefix)
		}
	}
	return ref
}

func joinPath(base, path string) string {
	path = strings.Trim(path, "/")
	switch {
	case base == "":
		return path
	case path == "":
		return base
	default:
		return base + "/" + path
	}
}

func uniqueSorted(values []string) []string {
	set := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !set[value] {
			set[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func dedupe(datasets []openlineage.DatasetSpec) []openlineage.DatasetSpec {
	seen := map[string]bool{}
	out := make([]openlineage.DatasetSpec, 0, len(datasets))
	for _, dataset := range datasets {
		key := dataset.Namespace + "\x00" + dataset.Name
		if !seen[key] {
			seen[key] = true
			out = append(out, dataset)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}
