package nativeapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/types"
	"github.com/stretchr/testify/require"
	zerohttp "github.com/zeromicro/go-zero/rest/httpx"
)

// 旧客户端没有 folders，新客户端用 [] 清空。请求解析不能把两者合并。
func TestLaunchpadFolderPresence(t *testing.T) {
	const body = `{"revision":1,"orderedAppIds":[],"pinnedAppIds":[]`
	parse := func(field string) []types.NativeAppLaunchpadFolder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/core/app-runtime/launchpad/preferences", strings.NewReader(body+field+"}"))
		r.Header.Set("Content-Type", "application/json")
		var req types.NativeAppLaunchpadPreferencesReq
		require.NoError(t, zerohttp.Parse(r, &req))
		return req.Folders
	}
	require.Nil(t, parse(""))
	require.Equal(t, []types.NativeAppLaunchpadFolder{}, parse(`,"folders":[]`))
	require.Equal(t, []types.NativeAppLaunchpadFolder{{Id: "folder", Name: "QA", AppIds: []string{"b", "a"}}}, parse(`,"folders":[{"id":"folder","name":"QA","appIds":["b","a"]}]`))
}
