package sourcestream

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestCodeExcerptUsesOriginalLines(t *testing.T) {
	code := "first\r\nsecond\u2028third\rlast"
	require.Equal(t, &runCodeExcerpt{Start: 2, Lines: []string{"second", "third", "last"}}, codeExcerpt(code, 3))
	require.Nil(t, codeExcerpt(code, 0))
	require.Nil(t, codeExcerpt(code, 5))
}
