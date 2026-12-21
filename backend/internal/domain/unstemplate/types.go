package unstemplate

import "encoding/json"

const (
	FormatVersion = 1

	MetaFile          = "meta.json"
	TreeFile          = "uns.json"
	CollectionsDir    = "tier0-collections/"
	ManifestFile      = CollectionsDir + "manifest.json"
	maxCollections    = 100
	maxRecords        = 10000
	maxRecordBytes    = 16 << 20
	maxLineBytes      = 256 << 10
	maxDirectoryDepth = 16
	maxZipBytes       = 500 << 20
)

type Meta struct {
	FormatVersion int    `json:"formatVersion"`
	TemplateID    string `json:"templateId"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Version       int    `json:"version"`
	Changelog     string `json:"changelog"`
	ExportedAt    string `json:"exportedAt"`
	Source        Source `json:"source"`
}

type Source struct {
	InstanceID  string `json:"instanceId,omitempty"`
	WorkspaceID string `json:"workspaceId,omitempty"`
}

type Tree struct {
	FormatVersion int        `json:"formatVersion"`
	Nodes         []TreeNode `json:"nodes"`
}

type TreeNode struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	ParentID string          `json:"parentId,omitempty"`
	Document json.RawMessage `json:"document"`
}

type Manifest struct {
	FormatVersion int               `json:"formatVersion"`
	ExportedAt    string            `json:"exportedAt"`
	Source        ManifestSource    `json:"source"`
	Collections   []CollectionEntry `json:"collections"`
}

type ManifestSource struct {
	WorkspaceID string `json:"workspaceId"`
	AppID       string `json:"appId"`
}

type CollectionEntry struct {
	CollectionID     string          `json:"collectionId"`
	File             string          `json:"file"`
	OwnerAppID       string          `json:"ownerAppId"`
	OwnedBySourceApp bool            `json:"ownedBySourceApp"`
	Alias            string          `json:"alias"`
	Name             string          `json:"name"`
	Description      string          `json:"description,omitempty"`
	DirectoryPath    []string        `json:"directoryPath"`
	Permissions      []string        `json:"permissions,omitempty"`
	RecordSchema     json.RawMessage `json:"recordSchema"`
	SampleSchema     json.RawMessage `json:"sampleSchema,omitempty"`
	SampleSchemaMode string          `json:"sampleSchemaMode,omitempty"`
	Indexes          json.RawMessage `json:"indexes,omitempty"`
	Semantics        json.RawMessage `json:"semantics,omitempty"`
	BindingMode      string          `json:"bindingMode,omitempty"`
	RecordCount      int             `json:"recordCount"`
	ExportedCount    int             `json:"exportedCount"`
	Truncated        bool            `json:"truncated"`
	TruncatedReason  string          `json:"truncatedReason,omitempty"`
}

type Record struct {
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data"`
}

type Summary struct {
	Directories int `json:"directories"`
	Topics      int `json:"topics"`
	Collections int `json:"collections"`
	Records     int `json:"records"`
	Truncated   int `json:"truncated"`
}

type ExportOptions struct {
	IncludeRecords bool
	All            bool
	NodeIDs        []string
	CollectionIDs  []string
	Name           string
}

type ExportFile struct {
	Path    string
	Name    string
	Summary Summary
}

type NodePlan struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Action string `json:"action"`
}

type CollectionPlan struct {
	CollectionID string `json:"collectionId"`
	Name         string `json:"name"`
	Path         string `json:"path"`
	Action       string `json:"action"`
	Records      int    `json:"records"`
	Truncated    bool   `json:"truncated"`
}

type Preview struct {
	Meta        Meta             `json:"meta"`
	Summary     Summary          `json:"summary"`
	Nodes       []NodePlan       `json:"nodes"`
	Collections []CollectionPlan `json:"collections"`
	Conflicts   []string         `json:"conflicts,omitempty"`
}

type ImportOptions struct {
	TargetRootID   string
	IdempotencyKey string
	NodeIDs        []string
	CollectionIDs  []string
}

type ImportResult struct {
	Directories int `json:"directories"`
	Topics      int `json:"topics"`
	Collections int `json:"collections"`
	Records     int `json:"records"`
	Reused      int `json:"reused"`
	Conflicts   int `json:"conflicts"`
}

type NodeInfo struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	ParentID string `json:"parentId,omitempty"`
	Path     string `json:"path"`
}

type CollectionInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parentId,omitempty"`
	Path     string `json:"path"`
	Records  int    `json:"records"`
}

type Exportable struct {
	Summary     Summary          `json:"summary"`
	Nodes       []NodeInfo       `json:"nodes"`
	Collections []CollectionInfo `json:"collections"`
}
