// Package unslineage derives OpenLineage job declarations from UNS
// definitions. It only depends on the plain snapshot types below, so any Tier0
// edition can fill a Snapshot from its own storage.
package unslineage

// Snapshot is the deployed definition set lineage is derived from. Only
// enabled and deployed objects belong in it.
type Snapshot struct {
	// Namespace is the dataset namespace of Tier0-owned datasets, such as
	// tier0://factory-a.
	Namespace string
	// CatalogName labels this instance in the catalog facet.
	CatalogName string
	Collections map[string]Collection
	Directories map[string]Directory
	// Topics present collections in the tree; records topics become aliases.
	Topics      []Topic
	Sources     []Source
	Programs    []Program
	Apps        []App
	IncludeApps bool
}

type Directory struct {
	Name     string
	ParentID string
}

type Topic struct {
	ID           string
	Name         string
	ParentID     string
	CollectionID string
}

type Collection struct {
	ID               string
	Name             string
	Description      string
	ParentID         string
	RecordSchema     *Schema
	SampleSchema     *Schema
	SampleSchemaMode string
	Revision         int64
}

// Schema is the restricted JSON Schema subset UNS collections use.
type Schema struct {
	Type        string             `json:"type"`
	Format      string             `json:"format,omitempty"`
	Title       string             `json:"title,omitempty"`
	Description string             `json:"description,omitempty"`
	Unit        string             `json:"unit,omitempty"`
	Properties  map[string]*Schema `json:"properties,omitempty"`
	Required    []string           `json:"required,omitempty"`
	Items       *Schema            `json:"items,omitempty"`
	Enum        []any              `json:"enum,omitempty"`
}

// Source is a connection. Endpoint must already be free of credentials; a
// Source served by this instance itself uses the host "managed".
type Source struct {
	ID       string
	Name     string
	Protocol string
	Role     string
	Endpoint string
	Bindings []Binding
}

// Binding is a Source instance that feeds one collection through a released
// Stream template.
type Binding struct {
	InstanceID    string
	Name          string
	StreamID      string
	StreamRelease int
	ResourceRefs  []string
	HTTPPath      string
	CollectionID  string
	RecordID      string
	RecordIDPath  string
	SampleEnabled bool
}

// Program is a deployed Stream program with the dependencies its active
// version declares.
type Program struct {
	StreamID    string
	Name        string
	Description string
	VersionID   string
	Sources     []ProgramSource
	Collections []ProgramCollection
}

type ProgramSource struct {
	SourceID  string
	Resources []string
}

type ProgramCollection struct {
	CollectionID string
	Read         bool
	Write        bool
	// CenterID marks a collection that lives in a Fleet center.
	CenterID string
}

type App struct {
	ID          string
	Name        string
	Description string
	Grants      []Grant
}

type Grant struct {
	CollectionID string
	Alias        string
	Permissions  []string
}
