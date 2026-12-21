package sourcestream_test

import (
	"backend/internal/contextx"
	domain "backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"context"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRunOnceTimerUsesPublishedEntry(t *testing.T) {
	s, store, _, ctx := actualProgramService(t)
	doc := actualProgramDocument(`module.exports=api=>{api.stream.onTimer({id:'tick',intervalMs:3600000},async ctx=>{if(!ctx.input.timestamp)throw Error("missing timestamp");await api.stream.checkpoint.set({seen:ctx.input.timestamp});});};`)
	view, err := s.SaveStream(ctx, 0, 0, doc)
	require.NoError(t, err)
	id := view["id"].(int64)
	view, err = s.Deploy(ctx, id, view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	view, err = s.Stream(ctx, id)
	require.NoError(t, err)
	version := view["activeVersion"].(int64)
	require.Contains(t, view["runOnceEntryIds"], "tick")
	_, err = s.InvokeEntry(ctx, id, version, "tick", "external", nil, 3000)
	require.Error(t, err)
	_, err = s.RunEntry(ctx, id, version, "tick", "wrong-input", map[string]any{"timestamp": 3}, 3000)
	require.Error(t, err)
	denied := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 2, ResourceKeys: map[string]struct{}{"uns.write": {}}})
	_, err = s.RunEntry(denied, id, version, "tick", "forbidden", nil, 3000)
	require.ErrorIs(t, err, domain.ErrForbidden)
	result, err := s.RunEntry(ctx, id, version, "tick", "operator", map[string]any{}, 3000)
	require.NoError(t, err)
	repeated, err := s.RunEntry(ctx, id, version, "tick", "operator", nil, 3000)
	require.NoError(t, err)
	require.Equal(t, result, repeated)
	cp, err := repo.NewSourceStreamRepo(store).ProgramCheckpoint(ctx, id, "tick")
	require.NoError(t, err)
	require.EqualValues(t, 1, cp.Revision)
	_, err = s.RunEntry(ctx, id, version+1, "tick", "stale", nil, 3000)
	require.ErrorIs(t, err, repo.ErrConflict)
}
