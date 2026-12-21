package openlineage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Profile selects the event sequence a lineage target accepts.
type Profile string

const (
	// ProfileGeneric suits Marquez, DataHub, OpenMetadata and other consumers.
	ProfileGeneric Profile = "generic"
	// ProfileAtlan sends START before COMPLETE; Atlan ignores runs without START.
	ProfileAtlan Profile = "atlan"
	// ProfileSnowflake sends COMPLETE only; Snowflake rejects other event types.
	ProfileSnowflake Profile = "snowflake"
)

func (p Profile) Valid() bool {
	return p == ProfileGeneric || p == ProfileAtlan || p == ProfileSnowflake
}

// Processing types of the jobType facet.
const (
	ProcessingStreaming = "STREAMING"
	ProcessingService   = "SERVICE"
)

// JobSpec describes one job and the datasets it currently reads and writes.
// A JobSpec with no inputs and outputs announces that the job no longer
// moves data.
type JobSpec struct {
	Name           string                    `json:"name"`
	JobType        string                    `json:"jobType"`
	ProcessingType string                    `json:"processingType"`
	Description    string                    `json:"description,omitempty"`
	Facets         map[string]map[string]any `json:"facets,omitempty"`
	Inputs         []DatasetSpec             `json:"inputs,omitempty"`
	Outputs        []DatasetSpec             `json:"outputs,omitempty"`
}

// DatasetSpec describes a dataset as one job sees it. Facets and
// OutputFacets hold Tier0-specific facets keyed without CustomFacetPrefix.
type DatasetSpec struct {
	Namespace     string                    `json:"namespace"`
	Name          string                    `json:"name"`
	Description   string                    `json:"description,omitempty"`
	Type          string                    `json:"type,omitempty"`
	SubType       string                    `json:"subType,omitempty"`
	Fields        []SchemaField             `json:"fields,omitempty"`
	Symlinks      []Identifier              `json:"symlinks,omitempty"`
	Tags          []Tag                     `json:"tags,omitempty"`
	Catalog       *CatalogSpec              `json:"catalog,omitempty"`
	DataSource    *DataSourceSpec           `json:"dataSource,omitempty"`
	Facets        map[string]map[string]any `json:"facets,omitempty"`
	OutputFacets  map[string]map[string]any `json:"outputFacets,omitempty"`
	ColumnLineage map[string][]InputField   `json:"columnLineage,omitempty"`
}

type CatalogSpec struct {
	Framework   string `json:"framework"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	MetadataURI string `json:"metadataUri,omitempty"`
}

type DataSourceSpec struct {
	Name string `json:"name,omitempty"`
	URI  string `json:"uri,omitempty"`
}

// BuildOptions are the per-delivery values that are not part of the job.
type BuildOptions struct {
	JobNamespace  string
	Profile       Profile
	RunID         string
	EventTime     time.Time
	EngineName    string
	EngineVersion string
}

// Events returns the run events that declare the job's current lineage. Each
// declaration is one short run: lineage targets record inputs and outputs
// when a run ends, so streaming jobs are declared rather than kept open.
func Events(job JobSpec, opts BuildOptions) []RunEvent {
	at := opts.EventTime.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	run := Run{RunID: opts.RunID}
	if opts.EngineVersion != "" {
		run.Facets = map[string]any{"processing_engine": ProcessingEngineFacet{
			BaseFacet: base(processingEngineFacetSchemaURL), Version: opts.EngineVersion, Name: opts.EngineName,
		}}
	}
	complete := RunEvent{
		EventType: EventComplete,
		EventTime: at,
		Run:       run,
		Job:       jobOf(job, opts.JobNamespace),
		Inputs:    make([]InputDataset, 0, len(job.Inputs)),
		Outputs:   make([]OutputDataset, 0, len(job.Outputs)),
		Producer:  Producer,
		SchemaURL: RunEventSchemaURL,
	}
	for _, input := range job.Inputs {
		complete.Inputs = append(complete.Inputs, InputDataset{Dataset: datasetOf(input)})
	}
	for _, output := range job.Outputs {
		complete.Outputs = append(complete.Outputs, outputOf(output))
	}
	if opts.Profile == ProfileSnowflake {
		return []RunEvent{complete}
	}
	start := complete
	start.EventType = EventStart
	start.Inputs = make([]InputDataset, 0, len(job.Inputs))
	start.Outputs = make([]OutputDataset, 0, len(job.Outputs))
	for _, input := range job.Inputs {
		start.Inputs = append(start.Inputs, InputDataset{Dataset: Dataset{Namespace: input.Namespace, Name: input.Name}})
	}
	for _, output := range job.Outputs {
		start.Outputs = append(start.Outputs, OutputDataset{Dataset: Dataset{Namespace: output.Namespace, Name: output.Name}})
	}
	return []RunEvent{start, complete}
}

func jobOf(job JobSpec, namespace string) Job {
	facets := map[string]any{"jobType": JobTypeFacet{
		BaseFacet: base(jobTypeSchemaURL), ProcessingType: job.ProcessingType, Integration: Integration, JobType: job.JobType,
	}}
	if job.Description != "" {
		facets["documentation"] = DocumentationFacet{BaseFacet: base(jobDocumentationSchemaURL), Description: job.Description}
	}
	for key, values := range job.Facets {
		facets[CustomFacetPrefix+key] = customFacet(customJobFacetSchemaURL, values)
	}
	return Job{Namespace: namespace, Name: job.Name, Facets: facets}
}

func datasetOf(spec DatasetSpec) Dataset {
	facets := map[string]any{}
	if len(spec.Fields) > 0 {
		facets["schema"] = SchemaFacet{BaseFacet: base(schemaFacetSchemaURL), Fields: spec.Fields}
	}
	if spec.Description != "" {
		facets["documentation"] = DocumentationFacet{BaseFacet: base(datasetDocumentationSchemaURL), Description: spec.Description}
	}
	if spec.Type != "" {
		facets["datasetType"] = DatasetTypeFacet{BaseFacet: base(datasetTypeSchemaURL), DatasetType: spec.Type, SubType: spec.SubType}
	}
	if len(spec.Symlinks) > 0 {
		facets["symlinks"] = SymlinksFacet{BaseFacet: base(symlinksSchemaURL), Identifiers: spec.Symlinks}
	}
	if len(spec.Tags) > 0 {
		facets["tags"] = TagsFacet{BaseFacet: base(tagsSchemaURL), Tags: spec.Tags}
	}
	if spec.Catalog != nil {
		facets["catalog"] = CatalogFacet{BaseFacet: base(catalogSchemaURL), Framework: spec.Catalog.Framework,
			Type: spec.Catalog.Type, Name: spec.Catalog.Name, MetadataURI: spec.Catalog.MetadataURI}
	}
	if spec.DataSource != nil {
		facets["dataSource"] = DataSourceFacet{BaseFacet: base(dataSourceSchemaURL), Name: spec.DataSource.Name, URI: spec.DataSource.URI}
	}
	for key, values := range spec.Facets {
		facets[CustomFacetPrefix+key] = customFacet(customDatasetFacetSchemaURL, values)
	}
	if len(facets) == 0 {
		facets = nil
	}
	return Dataset{Namespace: spec.Namespace, Name: spec.Name, Facets: facets}
}

func outputOf(spec DatasetSpec) OutputDataset {
	output := OutputDataset{Dataset: datasetOf(spec)}
	if len(spec.ColumnLineage) > 0 {
		fields := make(map[string]ColumnLineageField, len(spec.ColumnLineage))
		for field, inputs := range spec.ColumnLineage {
			fields[field] = ColumnLineageField{InputFields: inputs}
		}
		if output.Facets == nil {
			output.Facets = map[string]any{}
		}
		output.Facets["columnLineage"] = ColumnLineageFacet{BaseFacet: base(columnLineageSchemaURL), Fields: fields}
	}
	if len(spec.OutputFacets) > 0 {
		output.OutputFacets = make(map[string]any, len(spec.OutputFacets))
		for key, values := range spec.OutputFacets {
			output.OutputFacets[CustomFacetPrefix+key] = customFacet(customOutputFacetSchemaURL, values)
		}
	}
	return output
}

// Fingerprint identifies the declared content of a job for a delivery scope.
// The same job content sent to a different target gets another fingerprint.
func Fingerprint(scope string, job JobSpec) string {
	raw, err := json.Marshal(job)
	if err != nil {
		// JobSpec holds only JSON-safe values built by this module.
		panic(err)
	}
	sum := sha256.New()
	sum.Write([]byte(scope))
	sum.Write([]byte{0})
	sum.Write(raw)
	return hex.EncodeToString(sum.Sum(nil))
}

var runNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte(Producer+"/openlineage/run"))

// RunID is stable for one job declaration, so a retried delivery reuses the
// run instead of creating another one at the target.
func RunID(scope, jobName, fingerprint string) string {
	return uuid.NewSHA1(runNamespace, []byte(scope+"\x00"+jobName+"\x00"+fingerprint)).String()
}
