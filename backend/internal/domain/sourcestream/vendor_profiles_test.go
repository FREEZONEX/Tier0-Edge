package sourcestream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"backend/internal/readprofiles"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestVendorProfileContracts(t *testing.T) {
	profiles := VendorProfiles()
	require.Len(t, profiles, 11+len(readprofiles.Catalog()))
	seen := map[string]bool{}
	for _, profile := range profiles {
		require.False(t, seen[profile.ID])
		seen[profile.ID] = true
		require.Equal(t, profile.ID, profile.Document.SourceType)
		require.Equal(t, ClientRole, profile.Document.ConnectionRole())
		d := profile.Document
		d.Name, d.Endpoint = "Vendor test", "https://business.example.test/"
		if d.Protocol == OAuth {
			d.HTTP.OAuth.ClientID, d.HTTP.OAuth.TokenURL = "fixture", "https://business.example.test/token"
		}
		require.NoError(t, d.Validate())
		d.Role = ServerRole
		require.Error(t, d.Validate(), "vendor profiles cannot expose an inbound server")
		require.NotEmpty(t, profile.Operations)
		resources := vendorResources(profile.ID)
		require.Len(t, resources, len(profile.Operations))
		for index, resource := range resources {
			require.True(t, json.Valid(resource.Schema))
			require.Equal(t, "vendor:"+profile.ID+":"+profile.Operations[index].ID, resource.ID)
			require.Equal(t, true, resource.Metadata["contractDeclared"])
			require.NotContains(t, resource.Metadata, "metadataVerifiedAt", "a code descriptor alone is not a live discovery")
		}
		if profile.ID == "ngp" {
			require.NotContains(t, profile.CredentialKeys, "refreshToken", "first-time merchant authorization has no refresh token")
		}
		if profile.ID == "kingdee-k3cloud" {
			require.Equal(t, []string{"password", "appSecret"}, profile.CredentialAnyOf)
		} else {
			require.Empty(t, profile.CredentialAnyOf)
		}
	}
	require.NotContains(t, seen, "plant0-simctl", "Plant0 test profiles must not appear in the public catalog")
	require.Len(t, (&Service{}).Protocols()["sourceTypes"].([]VendorProfile), len(profiles))
	unknown := SourceDefinition{Name: "unknown", Endpoint: "https://business.example.test", Protocol: HTTP, RuntimeLocation: "local", SourceType: "unknown"}
	require.Error(t, unknown.Validate())
}

// Removing the public template must not break persisted Source documents or
// Stream resource refs, and must not broaden their legacy read-only contract.
func TestLegacyPlant0BoardStillReadsAfterSourceUpdate(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.source.credentials", "uns.read")
	var reads atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		require.Equal(t, "GET", r.Method)
		require.Equal(t, "/portal/api/board?minutes=30", r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"run":"legacy-board"}`))
	}))
	defer fixture.Close()
	s := New(nil, programV2RealExecutor{}, "")
	t.Cleanup(s.Close)
	httpTestManager(t, s.httpManager, fixture)
	d := SourceDefinition{Name: "Existing board", Protocol: HTTP, SourceType: "plant0-simctl", RuntimeLocation: "local", Endpoint: "http://fixture.internal", HTTP: &HTTPConnection{Authentication: "none"}}
	view, err := s.CreateSource(ctx, d, 0)
	require.NoError(t, err)
	id := view["id"].(int64)
	resources, err := s.Discover(ctx, id, view["revision"].(int64), "")
	require.NoError(t, err)
	require.Equal(t, 1, resources["total"])
	const ref = "vendor:plant0-simctl:board"
	doc := programV2Definition(fmt.Sprintf(`module.exports=api=>{const source=api.sources.use({id:%q,resources:[%q]});api.stream.onRequest({id:'board'},async()=>source.read(%q,{query:{minutes:'30'}}));};`, fmt.Sprint(id), ref, ref))
	stream, err := s.SaveStream(ctx, 0, 0, doc)
	require.NoError(t, err)
	impact, err := s.Impact(ctx, id)
	require.NoError(t, err)
	view, err = s.Source(ctx, id)
	require.NoError(t, err)
	d.Name = "Renamed board"
	_, err = s.UpdateSource(ctx, id, view["revision"].(int64), d, impact["impactRevision"].(string))
	require.NoError(t, err)
	stored, err := repo.NewSourceStreamRepo(ctx).Stream(ctx, stream["id"].(int64))
	require.NoError(t, err)
	require.Contains(t, stored.Document, ref)
	_, err = s.TestEntry(ctx, doc, map[string]any{"data": nil}, 0, "fetch", "board")
	require.NoError(t, err)
	count := reads.Load()
	require.Positive(t, count)
	row, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	require.NoError(t, err)
	for _, request := range []string{
		`{"method":"POST","path":"portal/api/board","query":{"minutes":"30"}}`,
		`{"method":"GET","path":"portal/api/control","query":{"minutes":"30"}}`,
		`{"method":"GET","path":"portal/api/board","query":{"minutes":"60"}}`,
		`{"method":"GET","path":"portal/api/board","query":{"minutes":"30"},"headers":{"X-Other":"value"}}`,
	} {
		_, err = s.HTTPProgramCall(ctx, row, d, streamexec.ProgramCall{Kind: "source.request", Options: json.RawMessage(request)})
		require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	}
	require.Equal(t, count, reads.Load(), "rejected requests must not reach the endpoint")
}
