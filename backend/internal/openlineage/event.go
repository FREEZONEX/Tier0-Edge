// Package openlineage encodes lineage as OpenLineage 2-0-2 run events.
//
// It has no dependency on Enterprise storage or services, so the same encoder
// can be reused by other Tier0 editions. Producers describe each job with a
// JobSpec; Events turns it into the run events a target profile accepts.
package openlineage

// Producer identifies Tier0 Enterprise on every event and facet it emits.
const Producer = "https://github.com/FREEZONEX/Tier0-Edge"

const (
	specRoot = "https://openlineage.io/spec/"
	// RunEventSchemaURL pins the core event schema the encoder targets.
	RunEventSchemaURL = specRoot + "2-0-2/OpenLineage.json#/$defs/RunEvent"

	// Custom facets have no published schema of their own; the base facet
	// definitions are the documented default for them.
	customDatasetFacetSchemaURL = specRoot + "2-0-2/OpenLineage.json#/$defs/DatasetFacet"
	customJobFacetSchemaURL     = specRoot + "2-0-2/OpenLineage.json#/$defs/JobFacet"
	customOutputFacetSchemaURL  = specRoot + "2-0-2/OpenLineage.json#/$defs/OutputDatasetFacet"

	schemaFacetSchemaURL           = specRoot + "facets/1-2-0/SchemaDatasetFacet.json#/$defs/SchemaDatasetFacet"
	datasetDocumentationSchemaURL  = specRoot + "facets/1-1-0/DocumentationDatasetFacet.json#/$defs/DocumentationDatasetFacet"
	datasetTypeSchemaURL           = specRoot + "facets/1-0-1/DatasetTypeDatasetFacet.json#/$defs/DatasetTypeDatasetFacet"
	symlinksSchemaURL              = specRoot + "facets/1-0-1/SymlinksDatasetFacet.json#/$defs/SymlinksDatasetFacet"
	tagsSchemaURL                  = specRoot + "facets/1-0-0/TagsDatasetFacet.json#/$defs/TagsDatasetFacet"
	catalogSchemaURL               = specRoot + "facets/1-1-0/CatalogDatasetFacet.json#/$defs/CatalogDatasetFacet"
	columnLineageSchemaURL         = specRoot + "facets/1-2-0/ColumnLineageDatasetFacet.json#/$defs/ColumnLineageDatasetFacet"
	dataSourceSchemaURL            = specRoot + "facets/1-0-1/DatasourceDatasetFacet.json#/$defs/DatasourceDatasetFacet"
	jobTypeSchemaURL               = specRoot + "facets/2-0-4/JobTypeJobFacet.json#/$defs/JobTypeJobFacet"
	jobDocumentationSchemaURL      = specRoot + "facets/1-1-0/DocumentationJobFacet.json#/$defs/DocumentationJobFacet"
	processingEngineFacetSchemaURL = specRoot + "facets/1-1-1/ProcessingEngineRunFacet.json#/$defs/ProcessingEngineRunFacet"
	lifecycleStateChangeSchemaURL  = specRoot + "facets/1-0-1/LifecycleStateChangeDatasetFacet.json#/$defs/LifecycleStateChangeDatasetFacet"
)

// Event types used by the encoder. A run is always closed by COMPLETE.
const (
	EventStart    = "START"
	EventComplete = "COMPLETE"
)

// Integration is the jobType.integration value of every Tier0 job.
const Integration = "TIER0"

// RunEvent is the OpenLineage RunEvent wire shape.
type RunEvent struct {
	EventType string          `json:"eventType"`
	EventTime string          `json:"eventTime"`
	Run       Run             `json:"run"`
	Job       Job             `json:"job"`
	Inputs    []InputDataset  `json:"inputs"`
	Outputs   []OutputDataset `json:"outputs"`
	Producer  string          `json:"producer"`
	SchemaURL string          `json:"schemaURL"`
}

type Run struct {
	RunID  string         `json:"runId"`
	Facets map[string]any `json:"facets,omitempty"`
}

type Job struct {
	Namespace string         `json:"namespace"`
	Name      string         `json:"name"`
	Facets    map[string]any `json:"facets,omitempty"`
}

type Dataset struct {
	Namespace string         `json:"namespace"`
	Name      string         `json:"name"`
	Facets    map[string]any `json:"facets,omitempty"`
}

type InputDataset struct {
	Dataset
}

type OutputDataset struct {
	Dataset
	OutputFacets map[string]any `json:"outputFacets,omitempty"`
}

// BaseFacet carries the fields every facet must declare.
type BaseFacet struct {
	Producer  string `json:"_producer"`
	SchemaURL string `json:"_schemaURL"`
}

func base(schemaURL string) BaseFacet { return BaseFacet{Producer: Producer, SchemaURL: schemaURL} }

type SchemaFacet struct {
	BaseFacet
	Fields []SchemaField `json:"fields"`
}

type SchemaField struct {
	Name        string        `json:"name"`
	Type        string        `json:"type,omitempty"`
	Description string        `json:"description,omitempty"`
	Fields      []SchemaField `json:"fields,omitempty"`
}

type DocumentationFacet struct {
	BaseFacet
	Description string `json:"description"`
	ContentType string `json:"contentType,omitempty"`
}

type DatasetTypeFacet struct {
	BaseFacet
	DatasetType string `json:"datasetType"`
	SubType     string `json:"subType,omitempty"`
}

type SymlinksFacet struct {
	BaseFacet
	Identifiers []Identifier `json:"identifiers"`
}

// Identifier is an alternative name of a dataset, such as a tree path.
type Identifier struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Type      string `json:"type"`
}

type TagsFacet struct {
	BaseFacet
	Tags []Tag `json:"tags"`
}

type Tag struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Source string `json:"source,omitempty"`
	Field  string `json:"field,omitempty"`
}

type CatalogFacet struct {
	BaseFacet
	Framework   string `json:"framework"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	MetadataURI string `json:"metadataUri,omitempty"`
}

type DataSourceFacet struct {
	BaseFacet
	Name string `json:"name,omitempty"`
	URI  string `json:"uri,omitempty"`
}

type ColumnLineageFacet struct {
	BaseFacet
	Fields map[string]ColumnLineageField `json:"fields"`
}

type ColumnLineageField struct {
	InputFields []InputField `json:"inputFields"`
}

// InputField is one source of an output field.
type InputField struct {
	Namespace       string           `json:"namespace"`
	Name            string           `json:"name"`
	Field           string           `json:"field"`
	Transformations []Transformation `json:"transformations,omitempty"`
}

type Transformation struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
}

type LifecycleStateChangeFacet struct {
	BaseFacet
	LifecycleStateChange string `json:"lifecycleStateChange"`
}

type JobTypeFacet struct {
	BaseFacet
	ProcessingType string `json:"processingType"`
	Integration    string `json:"integration"`
	JobType        string `json:"jobType,omitempty"`
}

type ProcessingEngineFacet struct {
	BaseFacet
	Version string `json:"version"`
	Name    string `json:"name,omitempty"`
}

// CustomFacetPrefix starts the key of every Tier0-specific facet, as the
// specification requires for non-standard facets.
const CustomFacetPrefix = "tier0_"

func customFacet(schemaURL string, values map[string]any) map[string]any {
	facet := make(map[string]any, len(values)+2)
	for key, value := range values {
		facet[key] = value
	}
	facet["_producer"] = Producer
	facet["_schemaURL"] = schemaURL
	return facet
}
