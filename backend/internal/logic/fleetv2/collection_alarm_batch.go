package fleetv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"backend/internal/contextx"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/svc"
)

// The local rules/put envelope accepts a pointBatch variant. Preview resolves
// membership on the server. Apply rebuilds the selection and checks the snapshot
// before making a single durable change.
type pointBatch struct {
	Kind         string      `json:"kind"`
	VersionID    int64       `json:"versionId,string"`
	EntryID      string      `json:"entryId"`
	CollectionID string      `json:"collectionId"`
	Search       string      `json:"search"`
	HasRules     *bool       `json:"hasRules"`
	All          bool        `json:"all"`
	Keys         [][2]string `json:"keys"` // exclusions for all, inclusions otherwise
	Snapshot     string      `json:"snapshot"`
	Group        *pointGroup `json:"group"`
	Replace      bool        `json:"replace"`
	Low          *float64    `json:"low"`
	High         *float64    `json:"high"`
	State        *bool       `json:"state"`
	Severity     string      `json:"severity"`
	DelayMS      int64       `json:"delayMs"`
	RecoveryMS   int64       `json:"recoveryMs"`
	Hysteresis   float64     `json:"hysteresis"`
}
type pointGroup struct {
	Field string `json:"field"`
	Unit  string `json:"unit"`
	Kind  string `json:"kind"`
}
type batchGroup struct {
	Group    pointGroup `json:"group"`
	Create   int        `json:"create"`
	Existing int        `json:"existing"`
}
type batchPreview struct {
	Snapshot  string        `json:"snapshot"`
	Total     int           `json:"total"`
	Remaining int           `json:"remaining"`
	Groups    []*batchGroup `json:"groups"`
}

func dispatchPointBatch(ctx context.Context, services *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	var req struct {
		StreamID         int64      `json:"streamId,string"`
		ExpectedRevision *int64     `json:"expectedRevision"`
		Rule             pointBatch `json:"rule"`
	}
	if unsv2.Decode(raw, &req) != nil || req.StreamID <= 0 || req.ExpectedRevision == nil || *req.ExpectedRevision != 0 {
		return nil, ErrInvalid
	}
	q := req.Rule
	if q.Kind != "pointBatch" || q.EntryID == "" || q.VersionID <= 0 || utf8.RuneCountInString(q.Search) > 256 || len(q.CollectionID) > 128 || (!q.All && len(q.Keys) == 0) {
		return nil, ErrInvalid
	}
	base := collectionalarm.Binding{StreamID: req.StreamID, VersionID: q.VersionID, EntryID: q.EntryID}
	if err := authorizeAlarmRuleWrite(ctx, subject, repo.FleetEngineerLocalNode, collectionalarm.Rule{Kind: collectionalarm.KindThreshold, Binding: base}); err != nil {
		return nil, err
	}
	sources := repo.NewSourceStreamRepo(ctx)
	stream, err := sources.Stream(ctx, req.StreamID)
	if err != nil {
		return nil, err
	}
	if stream.ActiveVersion != q.VersionID {
		return nil, repo.ErrConflict
	}
	version, err := sources.Version(ctx, stream.ID, stream.ActiveVersion)
	if err != nil {
		return nil, err
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return nil, err
	}
	found := false
	var cadence int64
	for _, entry := range manifest.Entries {
		if entry.ID == q.EntryID {
			found = true
			if entry.Kind == "interval" {
				cadence = int64(entry.IntervalMs)
			}
			break
		}
	}
	if !found || version.ActivatedAt <= 0 {
		return nil, ErrInvalid
	}
	bindings, err := sources.ActiveStreamRolloutBindings(ctx)
	if err != nil {
		return nil, err
	}
	release := bindings[stream.ID]
	if release.VersionID == q.VersionID && release.EntryID == q.EntryID {
		base.Generation = release.Identity
	}
	outputs, err := version.ProgramV2Bindings()
	if err != nil {
		return nil, err
	}
	var collections []string
	for _, o := range outputs {
		if o.CollectionID != "" && (q.CollectionID == "" || o.CollectionID == q.CollectionID) && o.Reference.Writable() && o.Reference.Location != "cloud" {
			collections = append(collections, o.CollectionID)
		}
	}
	if len(collections) == 0 {
		return nil, ErrInvalid
	}
	edge := services.App.AlarmEdge
	rules := edge.Rules()
	var bound [][]any
	for _, r := range rules {
		b := r.Binding
		if b.StreamID == stream.ID && b.RecordID != "" {
			bound = append(bound, []any{b.CollectionID, b.RecordID})
		}
	}
	meta := repo.NewUnsMetaRepo(ctx)
	rows, err := meta.AlarmBatchPoints(ctx, strconv.FormatInt(stream.ID, 10), collections, bound, q.HasRules, q.Search, q.All, q.Keys, collectionalarm.MaxRules+1)
	if err != nil {
		return nil, err
	}
	if len(rows) > collectionalarm.MaxRules && q.Snapshot == "" {
		return map[string]any{"limit": collectionalarm.MaxRules}, nil
	}
	if len(rows) > collectionalarm.MaxRules || (!q.All && len(rows) != len(q.Keys)) {
		return nil, repo.ErrConflict
	}
	docs := make(map[string]unsmeta.Document)
	for _, row := range rows {
		if _, ok := docs[row.CollectionID]; ok {
			continue
		}
		c, err := meta.Get(ctx, row.CollectionID, false, "collection")
		if err != nil {
			return nil, err
		}
		var d unsmeta.Document
		if json.Unmarshal(c.Data, &d) != nil {
			return nil, ErrInvalid
		}
		docs[row.CollectionID] = d
	}
	preview, changes, err := q.plan(base, release, cadence, rows, docs, rules)
	if err != nil {
		return nil, err
	}
	if q.Snapshot == "" {
		return preview, nil
	}
	if preview.Snapshot != q.Snapshot || len(changes) == 0 {
		return nil, repo.ErrConflict
	}
	// A republish while the preview was being rebuilt invalidates the bindings.
	current, err := sources.Stream(ctx, stream.ID)
	if err != nil {
		return nil, err
	}
	if current.ActiveVersion != q.VersionID {
		return nil, repo.ErrConflict
	}
	app := services.App
	if !license.Default().IsHost() && app.Cluster.CollaborationEnabled() {
		if target, _ := app.Cluster.CollectionAlarmTarget(); target != "" {
			if err := edge.SetTarget(target); err != nil {
				return nil, err
			}
		}
	}
	if err := edge.PutPointBatch(changes); err != nil {
		switch {
		case errors.Is(err, collectionalarm.ErrConflict):
			return nil, repo.ErrConflict
		case errors.Is(err, collectionalarm.ErrInvalid):
			return nil, ErrInvalid
		case errors.Is(err, collectionalarm.ErrCapacity):
			return nil, ErrUnavailable
		}
		return nil, err
	}
	return preview, nil
}

func (q pointBatch) plan(base collectionalarm.Binding, release repo.StreamRolloutBinding, cadence int64, rows []repo.AlarmPoint, docs map[string]unsmeta.Document, rules []collectionalarm.Rule) (batchPreview, []collectionalarm.Rule, error) {
	preview := batchPreview{Total: len(rows), Remaining: collectionalarm.MaxRules - len(rules), Groups: []*batchGroup{}}
	type key struct{ collection, record, field, kind string }
	existing := make(map[key][]collectionalarm.Rule)
	for _, r := range rules {
		b := r.Binding
		if b.StreamID == base.StreamID && b.EntryID == base.EntryID {
			k := key{b.CollectionID, b.RecordID, b.Field, r.Kind}
			existing[k] = append(existing[k], r)
		}
	}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	groups := make(map[pointGroup]*batchGroup)
	var changes []collectionalarm.Rule
	for _, row := range rows {
		_ = enc.Encode([2]string{row.CollectionID, row.ID})
		schema, err := docs[row.CollectionID].RecordSampleSchema(row.Data)
		if err != nil || schema == nil || schema.Type != "object" {
			continue
		}
		var record struct {
			Unit string `json:"unit"`
		}
		_ = json.Unmarshal(row.Data, &record)
		fields := make([]string, 0, len(schema.Properties))
		for field := range schema.Properties {
			fields = append(fields, field)
		}
		slices.Sort(fields)
		for _, field := range fields {
			spec := schema.Properties[field]
			g := pointGroup{Field: field, Unit: spec.Unit, Kind: collectionalarm.KindThreshold}
			switch spec.Type {
			case "boolean":
				g.Kind = collectionalarm.KindState
			case "number", "integer":
			default:
				continue
			}
			if field == "value" && g.Unit == "" {
				g.Unit = strings.TrimSpace(record.Unit)
			}
			b := base
			b.CollectionID, b.RecordID, b.Field, b.Unit = row.CollectionID, row.ID, field, spec.Unit
			if b.Generation != "" && release.CollectionID == b.CollectionID && release.RecordID == b.RecordID && release.SampleField == field {
				b.SourceID, b.ResourceRef = release.SourceID, release.ResourceRef
			}
			prior := existing[key{row.CollectionID, row.ID, field, g.Kind}]
			if len(prior) > 1 || len(prior) == 1 && prior[0].Binding != b {
				continue
			}
			group := groups[g]
			if group == nil {
				group = &batchGroup{Group: g}
				groups[g] = group
				preview.Groups = append(preview.Groups, group)
			}
			r := collectionalarm.Rule{Kind: g.Kind, Binding: b, Enabled: true}
			if len(prior) == 1 {
				r = prior[0]
				group.Existing++
			} else {
				group.Create++
			}
			_ = enc.Encode(g)
			_ = enc.Encode(r)
			if q.Snapshot == "" || q.Group == nil || g != *q.Group || (!q.Replace && len(prior) > 0) {
				continue
			}
			r.DelayMS, r.RecoveryMS, r.Severity = q.DelayMS, q.RecoveryMS, q.Severity
			if g.Kind == collectionalarm.KindThreshold {
				if q.Low == nil && q.High == nil || q.State != nil {
					return preview, nil, ErrInvalid
				}
				r.Low, r.High, r.Hysteresis = q.Low, q.High, q.Hysteresis
			} else {
				if q.State == nil || q.Low != nil || q.High != nil || q.Hysteresis != 0 {
					return preview, nil, ErrInvalid
				}
				r.StateValue, _ = json.Marshal(*q.State)
				r.ExpectedIntervalMS = cadence
			}
			if r.Validate() != nil || !alarmFieldAccepts(r, spec) {
				return preview, nil, ErrInvalid
			}
			changes = append(changes, r)
		}
	}
	preview.Snapshot = hex.EncodeToString(hash.Sum(nil))
	return preview, changes, nil
}
