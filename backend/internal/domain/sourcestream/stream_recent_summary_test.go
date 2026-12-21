package sourcestream

import (
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRecentSummaryUsesPublishedEntryKind(t *testing.T) {
	manifest := func(kind string) streamexec.ProgramManifest {
		return streamexec.ProgramManifest{Entries: []streamexec.ProgramEntry{{Kind: kind}}}
	}
	require.True(t, isContinuousStreamView(map[string]any{"manifest": manifest("source-event")}))
	require.False(t, isContinuousStreamView(map[string]any{"manifest": manifest("request"), "draftManifest": manifest("source-event")}))
}
