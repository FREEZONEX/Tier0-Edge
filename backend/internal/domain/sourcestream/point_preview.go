package sourcestream

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"

	"backend/internal/repo"
)

// One writer per watch attempt. The only work on the acquisition path is
// replacing a reading. Browser sessions never register callbacks or queues.
type PointPreview struct {
	ua     bool
	latest sync.Map // pointIdentity -> *PointValue
	limit  int
	keys   []pointIdentity
	next   int
}

type pointIdentity struct{ uri, id string }

type PointValue struct {
	Key        string `json:"key"`
	Value      any    `json:"value"`
	Quality    string `json:"quality"`
	SampleTime int64  `json:"sampleTime"`
}

func (s *Service) OpenPointPreviews(plans []ExecutionPlan) func() {
	open := make(map[discoveryTarget]*PointPreview)
	for _, plan := range plans {
		refs, _, ok := plan.SourceEventScope()
		if !ok || len(refs) == 0 || plan.IsCenterSource() {
			continue
		}
		ua := strings.HasPrefix(refs[0], "opcua:")
		if !ua && !plan.HasPointOutput() {
			continue
		}
		key := discoveryTarget{plan.StreamID, plan.VersionID, plan.EntryID}
		// Fixed mappings are already bounded by the published selection.
		// A discovery root can also see replacements between rescans.
		preview := &PointPreview{ua: ua}
		if ua && len(plan.programSourceBinding().Acquisition["discovery"]) > 0 {
			preview.limit = MaxDiscoveryRuleNodes
		}
		open[key] = preview
		s.pointPreviews.Store(key, preview)
	}
	return func() {
		for key, preview := range open {
			s.pointPreviews.CompareAndDelete(key, preview)
		}
	}
}

func (s *Service) PointPreview(ref ExecutionRef) *PointPreview {
	p, _ := s.pointPreviews.Load(discoveryTarget{ref.StreamID, ref.VersionID, ref.EntryID})
	preview, _ := p.(*PointPreview)
	return preview
}

func (p *PointPreview) Observe(input SourceInput) {
	fields, _ := input.Data.(map[string]any)
	var key pointIdentity
	if p.ua {
		key.uri, _ = fields["namespaceUri"].(string)
		key.id, _ = fields["nodeId"].(string)
		if key.id == "" {
			key.id, _ = OPCUANodeIDFromRef(input.ResourceRef)
		}
		if key.uri != "" && strings.HasPrefix(key.id, "ns=") {
			if _, id, ok := strings.Cut(key.id, ";"); ok {
				key.id = id
			}
		}
	} else {
		key.id, _ = fields["recordId"].(string)
	}
	if key.id == "" || fields == nil {
		return
	}
	r := pointEventReading(input, fields)
	if !r.good() {
		r.Value = nil
	}
	reading := &PointValue{Value: r.Value, Quality: r.Quality, SampleTime: r.SampleTime}
	_, loaded := p.latest.Swap(key, reading)
	if p.limit == 0 || loaded {
		return
	}
	if len(p.keys) < p.limit {
		p.keys = append(p.keys, key)
		return
	}
	p.latest.Delete(p.keys[p.next])
	p.keys[p.next] = key
	p.next = (p.next + 1) % p.limit
}

// A subscriber retains only the most recent pointers for the visible page.
// The writer and every reader can therefore run at independent rates.
type PointSubscription struct {
	service *Service
	target  discoveryTarget
	points  []subscribedPoint
	started bool
	current *PointPreview
}

type subscribedPoint struct {
	key  string
	ua   pointIdentity
	last *PointValue
}

func (s *Service) SubscribePointValues(ctx context.Context, streamID int64, activeVersion, entryID string, keys []string) (*PointSubscription, error) {
	version, err := strconv.ParseInt(activeVersion, 10, 64)
	if err != nil || version <= 0 || strconv.FormatInt(version, 10) != activeVersion || streamID <= 0 || strings.TrimSpace(entryID) == "" || len(keys) == 0 || len(keys) > 200 {
		return nil, repo.ErrInvalidArgument
	}
	sub := &PointSubscription{service: s, target: discoveryTarget{streamID, version, entryID}}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if strings.TrimSpace(key) == "" || len(key) > 8192 || seen[key] {
			return nil, repo.ErrInvalidArgument
		}
		seen[key] = true
		point := subscribedPoint{key: key}
		var pair []string
		if strings.HasPrefix(key, "[") && json.Unmarshal([]byte(key), &pair) == nil && len(pair) == 2 {
			point.ua = pointIdentity{pair[0], pair[1]}
		}
		sub.points = append(sub.points, point)
	}
	if err := sub.Validate(ctx); err != nil {
		return nil, err
	}
	return sub, nil
}

// Check only on opening and heartbeat, never per point or per delivery.
func (s *PointSubscription) Validate(ctx context.Context) error {
	if repo.StreamHidden(ctx, s.target.streamID) {
		return ErrForbidden
	}
	stream, err := repo.NewSourceStreamRepo(ctx).CollectorStream(ctx, s.target.streamID)
	if err != nil {
		return err
	}
	if stream.ActiveVersion != s.target.versionID || stream.Status != "enabled" {
		return repo.ErrConflict
	}
	return nil
}

func (s *PointSubscription) Drain() ([]PointValue, bool) {
	current, _ := s.service.pointPreviews.Load(s.target)
	preview, _ := current.(*PointPreview)
	snapshot := !s.started || s.current != preview
	s.started, s.current = true, preview
	list := []PointValue{}
	for i := range s.points {
		point := &s.points[i]
		if snapshot {
			point.last = nil
		}
		if preview == nil {
			continue
		}
		key := pointIdentity{id: point.key}
		if preview.ua {
			key = point.ua
		}
		raw, ok := preview.latest.Load(key)
		if !ok || raw == point.last {
			continue
		}
		point.last = raw.(*PointValue)
		event := *point.last
		event.Key = point.key
		list = append(list, event)
	}
	return list, snapshot
}
