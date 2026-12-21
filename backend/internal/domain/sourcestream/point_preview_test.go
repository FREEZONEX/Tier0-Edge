// 验证实时点位快照、慢消费者合并、质量、会话与可见性边界。
package sourcestream

import (
	"context"
	"strconv"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestPointPreviewSubscription(t *testing.T) {
	f := newSourceEventFixture(t, "return;")
	ref := f.raw.Plans[0]
	version := strconv.FormatInt(ref.VersionID, 10)
	const key = `["urn:plant","s=temp"]`
	subscribe := func(ctx context.Context, v string) (*PointSubscription, error) {
		return f.service.SubscribePointValues(ctx, ref.StreamID, v, ref.EntryID, []string{key})
	}
	_, err := subscribe(repo.WithHiddenStreams(f.ctx, []int64{ref.StreamID}), version)
	require.ErrorIs(t, err, ErrForbidden)
	_, err = subscribe(f.ctx, "1"+version)
	require.ErrorIs(t, err, repo.ErrConflict)
	sub, err := subscribe(f.ctx, version)
	require.NoError(t, err)
	drain := func(s *PointSubscription, snapshot bool, expected ...PointValue) {
		list, reset := s.Drain()
		require.Equal(t, snapshot, reset)
		require.Equal(t, append([]PointValue{}, expected...), list)
	}
	drain(sub, true)
	plans := []ExecutionPlan{{ExecutionRef: ref, Entry: &streamexec.ProgramEntry{Kind: "source-event", ResourceRefs: []string{"opcua:ns=2;s=temp"}}}}
	end := f.service.OpenPointPreviews(plans)
	p := f.service.PointPreview(ref)
	require.NotNil(t, p)
	send := func(uri, status string, value float64) {
		p.Observe(SourceInput{ResourceRef: "opcua:ns=2;s=temp", ReceivedAt: 99, Data: map[string]any{
			"namespaceUri": uri, "nodeId": "ns=8;s=temp", "value": value, "sampleTime": float64(42), "statusCode": status,
		}})
	}
	send("urn:plant", "Good", 1)
	send("urn:other", "Good", 55)
	drain(sub, true, PointValue{key, 1.0, "Good", 42})
	drain(sub, false)
	late, err := subscribe(f.ctx, version)
	require.NoError(t, err)
	drain(late, true, PointValue{key, 1.0, "Good", 42})
	for i := range 10000 {
		send("urn:plant", "Good", float64(i))
	}
	drain(sub, false, PointValue{key, 9999.0, "Good", 42})
	send("urn:plant", "UncertainLastUsableValue", 7)
	drain(late, false, PointValue{key, nil, "UncertainLastUsableValue", 42})
	// A replacement attempt must not inherit readings. Late cleanup and
	// late events from the previous watch must not affect the new one.
	finish := f.service.OpenPointPreviews(plans)
	end()
	send("urn:plant", "Good", 10)
	drain(sub, true)
	p = f.service.PointPreview(ref)
	send("urn:plant", "Good", 0)
	drain(sub, false, PointValue{key, 0.0, "Good", 42})
	finish()
	drain(sub, true)
	drain(sub, false)
}

func TestPointPreviewBounds(t *testing.T) {
	s := &Service{}
	for _, keys := range [][]string{nil, {" "}, {"a", "a"}, make([]string, 201)} {
		_, err := s.SubscribePointValues(context.Background(), 1, "2", "entry", keys)
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
	p := &PointPreview{limit: 2}
	for _, tag := range []string{"a", "b", "a", "c"} {
		p.Observe(SourceInput{Data: map[string]any{"recordId": tag, "value": false}, ReceivedAt: 1})
	}
	count := 0
	p.latest.Range(func(_, v any) bool {
		require.Equal(t, &PointValue{Value: false, Quality: "Good", SampleTime: 1}, v)
		count++
		return true
	})
	require.Equal(t, 2, count)
}

func TestPointPreviewAfterDeadband(t *testing.T) {
	state := (&ExecutionPlan{Definition: StreamDefinition{pointOutput: &pointOutputConfig{Policy: pointReportPolicy{Mode: "change", Deadband: "absolute", Threshold: 1}}}}).NewPointOutput()
	p := &PointPreview{ua: true}
	for i, v := range []float64{10, 10.5, 12, 12.9} {
		input := SourceInput{ResourceRef: "opcua:ns=4;s=p", ReceivedAt: int64(i + 1), Data: map[string]any{"value": v}}
		for _, out := range state.Observe(input, time.Now()) {
			p.Observe(out)
		}
	}
	value, ok := p.latest.Load(pointIdentity{id: "ns=4;s=p"})
	require.True(t, ok)
	require.Equal(t, &PointValue{Value: 12.0, Quality: "Good", SampleTime: 3}, value)
}

func TestADSPointPreviewReportsQualityAndRecovery(t *testing.T) {
	tag := pointOutputTag{TagCode: "speed", DataType: "integer", ResourceRef: "ads:speed"}
	config := &pointOutputConfig{Policy: pointReportPolicy{Mode: "change"}, Tags: []pointOutputTag{tag}, byResource: map[string][]pointOutputTag{tag.ResourceRef: {tag}}}
	state := (&ExecutionPlan{Definition: StreamDefinition{pointOutput: config}}).NewPointOutput()
	preview := &PointPreview{}
	for i, status := range []string{"", "BadTypeMismatch", ""} {
		in := SourceInput{ResourceRef: tag.ResourceRef, Data: float64(12), PointStatus: status, ReceivedAt: int64(i + 1)}
		events := state.Observe(in, time.Now())
		require.Len(t, events, 1)
		preview.Observe(events[0])
		value, ok := preview.latest.Load(pointIdentity{id: "speed"})
		require.True(t, ok)
		if status != "" {
			require.Equal(t, &PointValue{Quality: status, SampleTime: in.ReceivedAt}, value)
		} else {
			require.Equal(t, &PointValue{Quality: "Good", Value: int64(12), SampleTime: in.ReceivedAt}, value)
		}
	}
}
