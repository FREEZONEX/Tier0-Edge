package lineage

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"backend/internal/openlineage"
	"backend/internal/openlineage/unslineage"
	"backend/internal/repo"
)

// UNSPlanner reads deployed definitions from uns_meta. It never writes.
type UNSPlanner struct {
	defaultNamespace string
}

// NewUNSPlanner names this instance tier0://<instance> unless the
// administrator sets a dataset namespace.
func NewUNSPlanner(instance string) *UNSPlanner {
	instance = strings.ToLower(strings.TrimSpace(instance))
	if instance == "" {
		instance = "enterprise"
	}
	return &UNSPlanner{defaultNamespace: "tier0://" + instance}
}

func (p *UNSPlanner) DefaultNamespace(context.Context) string { return p.defaultNamespace }

func (p *UNSPlanner) Plan(ctx context.Context, settings Settings) ([]openlineage.JobSpec, error) {
	rows, err := repo.NewLineageRepo(ctx).Definitions(ctx)
	if err != nil {
		return nil, err
	}
	// The runtime decides what executes; lineage follows the same decision.
	executions, err := repo.NewSourceStreamRepo(ctx).ActiveExecutions(ctx)
	if err != nil {
		return nil, err
	}
	snapshot := buildSnapshot(rows)
	snapshot.Programs = programs(executions)
	snapshot.Namespace = settings.DatasetNamespace
	if snapshot.Namespace == "" {
		snapshot.Namespace = p.defaultNamespace
	}
	snapshot.CatalogName = snapshot.Namespace
	if parsed := strings.SplitN(snapshot.Namespace, "://", 2); len(parsed) == 2 {
		snapshot.CatalogName = parsed[1]
	}
	snapshot.IncludeApps = settings.IncludeApps
	return unslineage.Derive(snapshot), nil
}

// sourceData covers both Source layouts: a native Source keeps its document
// in config.connection; a shared Source adds schemaVersion and bindings.
type sourceData struct {
	SchemaVersion int    `json:"schemaVersion"`
	Name          string `json:"name"`
	Adapter       string `json:"adapter"`
	Config        struct {
		Connection struct {
			Name     string `json:"name"`
			Protocol string `json:"protocol"`
			Role     string `json:"role"`
			Endpoint string `json:"endpoint"`
		} `json:"connection"`
		Streams map[string]struct {
			Name          string         `json:"name"`
			StreamID      string         `json:"streamId"`
			StreamRelease int            `json:"streamRelease"`
			Enabled       bool           `json:"enabled"`
			Acquisition   map[string]any `json:"acquisition"`
			Target        struct {
				CollectionID string `json:"collectionId"`
			} `json:"target"`
			Mapping struct {
				RecordID      string `json:"recordId"`
				RecordIDPath  string `json:"recordIdPath"`
				SampleEnabled bool   `json:"sampleEnabled"`
			} `json:"mapping"`
		} `json:"streams"`
	} `json:"config"`
}

type collectionData struct {
	Name             string             `json:"name"`
	Description      string             `json:"description"`
	ParentID         string             `json:"parentId"`
	RecordSchema     *unslineage.Schema `json:"recordSchema"`
	SampleSchema     *unslineage.Schema `json:"sampleSchema"`
	SampleSchemaMode string             `json:"sampleSchemaMode"`
	Retired          json.RawMessage    `json:"retired"`
}

type appData struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Status      string `json:"status"`
	Collections []struct {
		Alias        string   `json:"alias"`
		CollectionID string   `json:"collectionId"`
		Permissions  []string `json:"permissions"`
	} `json:"collections"`
}

// buildSnapshot keeps definitions that move data now: live collections,
// enabled shared-Source bindings and active Apps. Native Sources are kept for
// naming whatever deployed programs read.
func buildSnapshot(rows []repo.LineageDefinition) unslineage.Snapshot {
	snapshot := unslineage.Snapshot{Collections: map[string]unslineage.Collection{}, Directories: map[string]unslineage.Directory{}}
	for _, row := range rows {
		switch row.Kind {
		case "directory":
			var data struct {
				Name     string `json:"name"`
				ParentID string `json:"parentId"`
			}
			if json.Unmarshal(row.Data, &data) == nil {
				snapshot.Directories[row.ID] = unslineage.Directory{Name: data.Name, ParentID: data.ParentID}
			}
		case "topic":
			var data struct {
				Name         string `json:"name"`
				ParentID     string `json:"parentId"`
				CollectionID string `json:"collectionId"`
			}
			if json.Unmarshal(row.Data, &data) == nil && data.CollectionID != "" {
				snapshot.Topics = append(snapshot.Topics, unslineage.Topic{ID: row.ID, Name: data.Name, ParentID: data.ParentID, CollectionID: data.CollectionID})
			}
		case "collection":
			var data collectionData
			if json.Unmarshal(row.Data, &data) != nil || (len(data.Retired) > 0 && string(data.Retired) != "null") {
				continue
			}
			snapshot.Collections[row.ID] = unslineage.Collection{ID: row.ID, Name: data.Name, Description: data.Description,
				ParentID: data.ParentID, RecordSchema: data.RecordSchema, SampleSchema: data.SampleSchema,
				SampleSchemaMode: data.SampleSchemaMode, Revision: row.Revision}
		case "source":
			var data sourceData
			if json.Unmarshal(row.Data, &data) != nil {
				continue
			}
			connection := data.Config.Connection
			source := unslineage.Source{ID: row.ID, Name: firstNonEmpty(data.Name, connection.Name),
				Protocol: firstNonEmpty(connection.Protocol, data.Adapter), Role: connection.Role, Endpoint: connection.Endpoint}
			if data.SchemaVersion == 1 {
				source.Bindings = bindings(data)
			}
			snapshot.Sources = append(snapshot.Sources, source)
		case "app":
			var data appData
			if json.Unmarshal(row.Data, &data) != nil || (data.Status != "" && data.Status != "active") {
				continue
			}
			app := unslineage.App{ID: row.ID, Name: data.Name, Description: data.Description}
			for _, grant := range data.Collections {
				app.Grants = append(app.Grants, unslineage.Grant{CollectionID: grant.CollectionID, Alias: grant.Alias, Permissions: grant.Permissions})
			}
			snapshot.Apps = append(snapshot.Apps, app)
		}
	}
	sort.Slice(snapshot.Topics, func(i, j int) bool { return snapshot.Topics[i].ID < snapshot.Topics[j].ID })
	return snapshot
}

// bindings lists the enabled instances of a shared Source. Shared Sources
// have no desired state; an enabled binding is what the runtime starts.
func bindings(data sourceData) []unslineage.Binding {
	instances := make([]string, 0, len(data.Config.Streams))
	for instance := range data.Config.Streams {
		instances = append(instances, instance)
	}
	sort.Strings(instances)
	out := []unslineage.Binding{}
	for _, instance := range instances {
		binding := data.Config.Streams[instance]
		if !binding.Enabled || binding.Target.CollectionID == "" {
			continue
		}
		refs, httpPath := acquisitionRefs(binding.Acquisition)
		out = append(out, unslineage.Binding{InstanceID: instance, Name: binding.Name, StreamID: binding.StreamID,
			StreamRelease: binding.StreamRelease, ResourceRefs: refs, HTTPPath: httpPath, CollectionID: binding.Target.CollectionID,
			RecordID: binding.Mapping.RecordID, RecordIDPath: binding.Mapping.RecordIDPath, SampleEnabled: binding.Mapping.SampleEnabled})
	}
	return out
}

// programs reads the dependencies frozen into each executing program version.
// Topic references resolve to the collections bound at deployment.
func programs(executions []repo.StreamExecution) []unslineage.Program {
	out := []unslineage.Program{}
	for _, execution := range executions {
		if execution.Stream.Model != "program" {
			continue
		}
		manifest, err := execution.Version.ProgramV2Manifest()
		if err != nil {
			continue
		}
		unsBindings, err := execution.Version.ProgramV2Bindings()
		if err != nil {
			continue
		}
		item := unslineage.Program{StreamID: strconv.FormatInt(execution.Stream.ID, 10), Name: execution.Stream.Name,
			VersionID: strconv.FormatInt(execution.Version.ID, 10)}
		for _, source := range manifest.Sources {
			item.Sources = append(item.Sources, unslineage.ProgramSource{SourceID: source.ID, Resources: source.Resources})
		}
		for _, binding := range unsBindings {
			ref := binding.Reference
			use := unslineage.ProgramCollection{CollectionID: binding.CollectionID, Read: ref.Readable(), Write: ref.Writable()}
			if binding.CloudTarget != nil {
				use.CollectionID, use.CenterID, use.Read = binding.CloudTarget.CollectionID, binding.CloudTarget.CenterID, false
			}
			if use.CollectionID != "" {
				item.Collections = append(item.Collections, use)
			}
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StreamID < out[j].StreamID })
	return out
}

// acquisitionRefs reads the declared native resources and HTTP path of a
// shared binding's acquisition settings.
func acquisitionRefs(acquisition map[string]any) ([]string, string) {
	refs := []string{}
	if values, ok := acquisition["nativeResourceRefs"].([]any); ok {
		for _, value := range values {
			refs = append(refs, fmt.Sprint(value))
		}
	}
	path := ""
	if http, ok := acquisition["http"].(map[string]any); ok {
		path, _ = http["path"].(string)
	}
	return refs, path
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
