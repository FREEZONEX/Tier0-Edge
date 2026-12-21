package sourcestream

// 真实 PG 验证每条输入的活动版本发现、停用与连接配置失效，不等待轮询或 TTL。
import (
	"context"
	"fmt"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDurablePointPlansFollowActiveSubscription(t *testing.T) {
	s := &Service{}
	m := s.NewSourceInputMatcher()
	p := pointMQTTTestPlan(t)
	p.pointMQTT = &pointMQTTSubscription{version: repo.StreamVersion{ID: p.VersionID}, program: p.compilePointMQTT()}
	group := []ExecutionPlan{p}
	require.Nil(t, m.DurablePointPlans(group))
	s.indexActiveSourcePlans(group)
	require.Len(t, m.DurablePointPlans(group), 1)

	// Another Stream can share this Source with different watch settings.
	other := p
	other.StreamID++
	other.pointMQTT = nil
	s.indexActiveSourcePlans([]ExecutionPlan{other, p})
	require.Nil(t, m.DurablePointPlans(group))
	s.indexActiveSourcePlans(group)
	require.Len(t, m.DurablePointPlans(group), 1)

	// A newly pinned deployment supersedes an earlier unpinned lookup.
	fresh := p
	fresh.pointMQTT = &pointMQTTSubscription{version: p.pointMQTT.version, pin: &repo.CollectorDeployment{}}
	s.indexActiveSourcePlans([]ExecutionPlan{fresh})
	require.Nil(t, m.DurablePointPlans(group))
	candidate := p
	candidate.Candidate, candidate.pointMQTT = true, nil
	require.Nil(t, m.DurablePointPlans([]ExecutionPlan{candidate}))
	m.plans = []ExecutionPlan{fresh}
	require.Len(t, m.DurablePointPlans([]ExecutionPlan{candidate}), 1)

	changed := fresh
	changed.pointMQTT = &pointMQTTSubscription{version: repo.StreamVersion{ID: p.VersionID, Document: "changed"}, pin: fresh.pointMQTT.pin}
	s.indexActiveSourcePlans([]ExecutionPlan{changed})
	require.Nil(t, m.DurablePointPlans(group))
	changed.RolloutBindingIdentity = "generation"
	s.indexActiveSourcePlans([]ExecutionPlan{changed})
	require.Nil(t, m.DurablePointPlans([]ExecutionPlan{changed}))
	s.indexActiveSourcePlans(nil)
	require.Nil(t, m.DurablePointPlans(group))
}

// A window can finish on its original catalog snapshot while another
// connection disables the Stream. The following window must see the disable.
func TestSourcePlanSnapshotDuringDisable(t *testing.T) {
	f := newSourceEventFixture(t, "return;")
	r := repo.NewSourceStreamRepo(f.ctx)
	stream, err := r.Stream(f.ctx, f.raw.Plans[0].StreamID)
	require.NoError(t, err)
	token, err := r.ReadSourcePlanSnapshot(f.ctx, func(snapshot context.Context) error {
		_, err := r.DisableStream(f.ctx, stream.ID, stream.Revision, false)
		require.NoError(t, err)
		plans, err := f.service.Plans(snapshot)
		require.NoError(t, err)
		require.Len(t, plans, 1)
		require.Equal(t, stream.ID, plans[0].StreamID)
		return nil
	})
	require.NoError(t, err)
	current, err := r.SourcePlanCatalogToken(f.ctx)
	require.NoError(t, err)
	require.NotEqual(t, token, current)
	plans, err := f.service.NewSourceInputMatcher().Plans(f.ctx, f.raw.SourceID, f.raw.Plans[0].SourceRevision)
	require.NoError(t, err)
	require.Empty(t, plans)
}

func TestSourceInputPlansReuseAcrossObservations(t *testing.T) {
	f := newSourceEventFixture(t, "return;")
	id, revision := f.raw.SourceID, f.raw.Plans[0].SourceRevision
	matcher := f.service.NewSourceInputMatcher()
	first, err := matcher.Plans(f.ctx, id, revision)
	require.NoError(t, err)
	require.Len(t, first, 1)
	r := repo.NewSourceStreamRepo(f.ctx)
	source, err := r.Source(f.ctx, id)
	require.NoError(t, err)
	require.NoError(t, r.ObserveSource(f.ctx, id, source.Revision, "healthy", "fresh observation", nil))
	next, err := matcher.Plans(f.ctx, id, revision)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Same(t, first[0].Entry, next[0].Entry)
	cancelled, cancel := context.WithCancel(f.ctx)
	cancel()
	_, err = matcher.Plans(cancelled, id, revision)
	require.ErrorIs(t, err, context.Canceled)
}

func TestSourceInputMatcherSeesNewStreamAndDisableImmediately(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	matcher := f.service.NewSourceInputMatcher()
	match := func() []ExecutionRef {
		refs, err := matcher.Match(f.ctx, f.raw.SourceID, f.raw.Plans[0].SourceRevision, f.raw.Input.ResourceRef)
		require.NoError(t, err)
		return refs
	}
	require.Equal(t, f.raw.Plans, match())
	require.Equal(t, f.raw.Plans, match())
	code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use({id:'8101',resources:['opcua:ns=2;s=temp']});const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'new-entry',source,resourceRefs:['opcua:ns=2;s=temp']},ctx=>target.write({recordId:'sensor',sample:{value:ctx.input.value}}));};`, f.collection)
	def := programV2Definition(code)
	def.Name = "New subscription"
	view, err := f.service.SaveStream(f.ctx, 0, 0, def)
	require.NoError(t, err)
	_, err = f.service.Deploy(f.ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, f.service.ActivateReadyProgramV2(f.ctx))
	require.Len(t, match(), 2)
	r := repo.NewSourceStreamRepo(f.ctx)
	stream, err := r.Stream(f.ctx, f.raw.Plans[0].StreamID)
	require.NoError(t, err)
	_, err = r.DisableStream(f.ctx, stream.ID, stream.Revision, false)
	require.NoError(t, err)
	refs := match()
	require.Len(t, refs, 1)
	require.Equal(t, view["id"].(int64), refs[0].StreamID)
	refs, err = matcher.Match(f.ctx, f.raw.SourceID, f.raw.Plans[0].SourceRevision, "unmatched")
	require.NoError(t, err)
	require.Empty(t, refs)
}

func TestSourceInputMatcherRechecksSourceConfiguration(t *testing.T) {
	f := newSourceEventFixture(t, `await target.write({recordId:'sensor',sample:{value:ctx.input.value}});`)
	matcher := f.service.NewSourceInputMatcher()
	refs, err := matcher.Match(f.ctx, f.raw.SourceID, f.raw.Plans[0].SourceRevision, f.raw.Input.ResourceRef)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	r := repo.NewSourceStreamRepo(f.ctx)
	source, err := r.Source(f.ctx, f.raw.SourceID)
	require.NoError(t, err)
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, source *repo.Source) error {
		source.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	refs, err = matcher.Match(f.ctx, f.raw.SourceID, f.raw.Plans[0].SourceRevision, f.raw.Input.ResourceRef)
	require.NoError(t, err)
	require.Empty(t, refs)
}
