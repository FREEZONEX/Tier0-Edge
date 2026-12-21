package fleetv2

import (
	"context"
	"strconv"
	"unicode/utf8"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
)

type alarmPointQuery struct {
	PageOnly           bool   `json:"pageOnly,omitempty"`
	ActiveVersion      string `json:"activeVersion,omitempty"`
	SampleStatus       string `json:"sampleStatus,omitempty"`
	CollectionID       string `json:"collectionId,omitempty"`
	HasRules           *bool  `json:"hasRules,omitempty"`
	LocateCollectionID string `json:"locateCollectionId,omitempty"`
	Page               int    `json:"page"`
	Size               int    `json:"size"`
	Search             string `json:"search,omitempty"`
	Locate             string `json:"locate,omitempty"`
}

func (q alarmPointQuery) list(ctx context.Context, streamID int64, rules []collectionalarm.Rule) (*repo.AlarmPointPage, error) {
	if streamID <= 0 || len(q.CollectionID) > 128 || (q.LocateCollectionID == "") != (q.Locate == "") || len(q.LocateCollectionID) > 128 || q.Page < 1 || q.Page > 1000000 || q.Size < 1 || q.Size > 100 || utf8.RuneCountInString(q.Search) > 256 || len(q.Locate) > 512 {
		return nil, ErrInvalid
	}
	sources := repo.NewSourceStreamRepo(ctx)
	stream, err := sources.Stream(ctx, streamID)
	if err != nil {
		return nil, err
	}
	version, err := sources.Version(ctx, streamID, stream.ActiveVersion)
	if err != nil {
		return nil, err
	}
	outputs, err := version.ProgramV2Bindings()
	if err != nil {
		return nil, err
	}
	var collections []string
	for _, output := range outputs {
		if (q.CollectionID == "" || q.CollectionID == output.CollectionID) && output.CollectionID != "" && output.Reference.Writable() && output.Reference.Location != "cloud" {
			collections = append(collections, output.CollectionID)
		}
	}
	if q.ActiveVersion != "" {
		if stream.ActiveVersion <= 0 || q.ActiveVersion != strconv.FormatInt(stream.ActiveVersion, 10) || q.HasRules != nil || q.Locate != "" {
			return nil, ErrInvalid
		}
		switch q.SampleStatus {
		case "", "all", "abnormal", "missing", "notGood":
		default:
			return nil, ErrInvalid
		}
		return repo.NewUnsMetaRepo(ctx).StreamSamplePage(ctx, streamID, stream.ActiveVersion, collections, sourcestream.FixedOPCUARecords(version), q.Search, q.SampleStatus, q.Page, q.Size)
	}
	if q.SampleStatus != "" {
		return nil, ErrInvalid
	}
	var bound [][]any
	for _, r := range rules {
		if r.Binding.StreamID == streamID && r.Binding.RecordID != "" {
			bound = append(bound, []any{r.Binding.CollectionID, r.Binding.RecordID})
		}
	}
	return repo.NewUnsMetaRepo(ctx).AlarmPoints(ctx, strconv.FormatInt(streamID, 10), collections, bound, q.HasRules, q.Search, q.Locate, q.LocateCollectionID, q.Page, q.Size)
}
