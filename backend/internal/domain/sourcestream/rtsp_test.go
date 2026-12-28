package sourcestream

// 以独立 PostgreSQL 和真实脚本编译验证相机的配置、凭据、订阅和只读边界。
// 预览覆盖本机会话权限与读取时的版本切换。驱动夹具不访问现场摄像头。
import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"

	"backend/internal/camera"
	"backend/internal/contextx"
	"backend/internal/domain/sourcehealth"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func cameraSource(t *testing.T) SourceDefinition {
	t.Helper()
	for _, item := range (&Service{}).Protocols()["list"].([]map[string]any) {
		if item["id"] != RTSP {
			continue
		}
		require.Equal(t, []ConnectionRole{ClientRole}, item["roles"])
		require.Equal(t, []AccessModel{Publish}, item["models"])
		require.Equal(t, []string{"basic"}, item["credentialKinds"])
		d := item["document"].(SourceDefinition)
		d.Name = "Inspection"
		d.Endpoint = "rtsp://camera.local:554/stream1"
		return d
	}
	t.Fatal("RTSP is missing from the Source protocol catalog")
	return SourceDefinition{}
}

func TestRTSPSourceDefinition(t *testing.T) {
	d := cameraSource(t)
	raw, err := json.Marshal(d.Camera)
	require.NoError(t, err)
	require.JSONEq(t, `{"maxFps":0.2,"maxWidth":640,"jpegQuality":80,"sampling":{"mode":"fixed"}}`, string(raw))
	require.NoError(t, d.Validate())
	require.True(t, d.Supports(Publish))
	require.False(t, d.Supports(Subscribe))
	require.False(t, d.Supports(RequestReply))
	require.Empty(t, declaredResources(d, repo.Source{ConfigRevision: 1}))
	for _, mutate := range []func(*SourceDefinition){
		func(d *SourceDefinition) { d.Protocol = MQTT },
		func(d *SourceDefinition) { d.Role = ServerRole },
		func(d *SourceDefinition) { d.RuntimeLocation = "cloud" },
		func(d *SourceDefinition) { d.Endpoint = "http://camera.local" },
		func(d *SourceDefinition) { d.Endpoint = "rtsps://camera.local" },
		func(d *SourceDefinition) { d.Endpoint = "rtsp://backend/stream" },
		func(d *SourceDefinition) { d.Endpoint = "rtsp://user:private@camera.local/stream1" },
		func(d *SourceDefinition) { d.Endpoint = "rtsp://camera.local/stream1?token=private" },
		func(d *SourceDefinition) { d.CredentialRef = "../private" },
		func(d *SourceDefinition) { d.MQTT = &MQTTOptions{ClientID: "other"} },
		func(d *SourceDefinition) { d.Industrial = json.RawMessage(`{}`) },
		func(d *SourceDefinition) { d.Camera = nil },
		func(d *SourceDefinition) { d.Camera.MaxFPS = math.NaN() },
		func(d *SourceDefinition) { d.Camera.MaxFPS = 0 },
		func(d *SourceDefinition) { d.Camera.MaxFPS = 5.01 },
		func(d *SourceDefinition) { d.Camera.MaxWidth = 63 },
		func(d *SourceDefinition) { d.Camera.MaxWidth = 4097 },
		func(d *SourceDefinition) { d.Camera.JPEGQuality = 0 },
		func(d *SourceDefinition) { d.Camera.JPEGQuality = 101 },
		func(d *SourceDefinition) { d.Camera.Sampling.Mode = "roi_change" },
	} {
		invalid := d.Connection()
		mutate(&invalid)
		err := invalid.Validate()
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private")
	}
	for _, c := range []CameraOptions{{0.01, 64, 1, CameraSampling{"fixed"}}, {5, 4096, 100, CameraSampling{"fixed"}}} {
		d.Camera = &c
		require.NoError(t, d.Validate())
	}
}

type cameraWatchFixture struct {
	sourceEventTestRuntime
	credential   Credential
	callsToWatch int
	preview      func(context.Context, int64, string) (camera.Frame, error)
}

func (*cameraWatchFixture) Discover(context.Context, int64, RuntimeSource, Credential, string) ([]NativeResource, error) {
	return []NativeResource{{ID: CameraEventsResource, Models: []AccessModel{Publish}}}, nil
}

func (r *cameraWatchFixture) Watch(_ context.Context, _ int64, _ RuntimeSource, c Credential, _ func(SourceInput) error) error {
	r.callsToWatch++
	r.credential = c
	return nil
}

func TestRTSPSourceLocalEventsOnly(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream", "uns.source", "uns.read")
	rt := &cameraWatchFixture{}
	s := New(rt, programV2RealExecutor{}, strings.Repeat("a", 64))
	t.Cleanup(s.Close)
	s.SetAsyncReady(func() bool { return true })
	d := cameraSource(t)
	source, err := s.CreateSource(ctx, d, 0)
	require.NoError(t, err)
	id, revision := source["id"].(int64), source["revision"].(int64)
	for _, credential := range []Credential{
		{Kind: "bearer", Secret: "opaque"},
		{Kind: "certificate", CertificateFileID: 1, PrivateKeyFileID: 2},
		{Kind: "basic", Username: "viewer", Secret: "private", Values: map[string]string{"other": "private"}},
	} {
		_, err := s.SaveCredential(ctx, id, revision, credential, "")
		require.ErrorIs(t, err, ErrCredential)
	}
	credential := Credential{Kind: "basic", Username: "viewer", Secret: "private"}
	saved, err := s.SaveCredential(ctx, id, revision, credential, "")
	require.NoError(t, err)
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	require.NotContains(t, string(raw), credential.Secret)
	require.NotContains(t, string(raw), credential.Username)
	require.NotEmpty(t, saved["document"].(map[string]any)["credentialRef"])
	_, err = s.Probe(ctx, id, nil, 1000)
	require.NoError(t, err)
	result, err := s.CheckSource(ctx, id, sourcehealth.Data, 1000)
	require.NoError(t, err)
	require.Equal(t, "SOURCE_DATA_CHECK_UNSUPPORTED", result.ErrorCode)
	ref := []string{CameraEventsResource}
	configRevision := saved["configRevision"].(int64)
	alias := ProgramSourceBinding{Alias: "camera", SourceID: strconv.FormatInt(id, 10), ConfigRevision: configRevision, Resources: ref}
	program := programV2Definition(`module.exports=api=>{
		const source=api.sources.use("camera");
		api.stream.onMessage({id:"inspect",source,resourceRefs:["camera:events"]},ctx=>ctx.input);
	};`)
	program.ProgramSources = []ProgramSourceBinding{alias}
	_, _, err = s.compileProgramV2(programV2ServiceContext("uns.stream.manage", "uns.read"), program, false)
	require.ErrorIs(t, err, ErrForbidden)
	_, snapshots, err := s.compileProgramV2(ctx, program, true)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.Equal(t, ref, snapshots[0].DeclaredResources, "a fixed watch needs no discovery")
	_, err = programAcquiredSource(d, ref, map[string]json.RawMessage{"maxFps": json.RawMessage("1")})
	require.Error(t, err, "Stream bindings cannot change the camera sampling rate")
	_, err = s.Discover(ctx, id, saved["revision"].(int64), "")
	require.NoError(t, err)
	direct := programV2Definition(`module.exports=api=>{
		const source=api.sources.use("camera");
		api.stream.onRequest({id:"read"},()=>source.read("camera:events"));
	};`)
	direct.ProgramSources = []ProgramSourceBinding{alias}
	_, _, err = s.compileProgramV2(ctx, direct, true)
	require.Error(t, err, "discovery must not authorize direct reads")
	for _, kind := range []string{"source.read", "source.write", "source.invoke", "source.publish"} {
		_, err := programV2Operation(d, &NativeResource{ID: CameraEventsResource, Models: []AccessModel{Publish}}, streamexec.ProgramCall{Kind: kind, ResourceRef: CameraEventsResource})
		require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	}
	view, err := s.SaveStream(ctx, 0, 0, program)
	require.NoError(t, err)
	require.Zero(t, rt.callsToWatch)
	_, err = s.Deploy(ctx, view["id"].(int64), view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	s.SetWatchState(func(WatchQuery) string { return "ready" })
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	plans, err := s.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	emit := func(SourceInput) error { return nil }
	require.NoError(t, s.WatchInputs(ctx, id, configRevision, ref, 0, emit))
	require.NoError(t, s.WatchMappedInputs(ctx, id, configRevision, plans, emit))
	require.Equal(t, credential, rt.credential)
	require.ErrorIs(t, s.WatchInputs(ctx, id, configRevision, []string{"camera:other"}, 0, emit), repo.ErrInvalidArgument)
	require.ErrorIs(t, s.WatchInputs(ctx, id, configRevision, ref, 1, emit), repo.ErrInvalidArgument)
	require.ErrorIs(t, s.WatchInputs(ctx, id, configRevision-1, ref, 0, emit), repo.ErrConflict)
	fleet := contextx.WithSubject(ctx, contextx.Subject{FleetTask: &contextx.FleetTaskSubject{NodeID: "edge", GrantID: "grant"}, ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.read": {}}})
	_, err = s.EdgeResourceRead(fleet, id, configRevision, CameraEventsResource, EdgeResourceReadParams{}, 1000)
	require.Error(t, err)
	_, err = s.ExchangeEdgeSubscription(fleet, EdgeSubscriptionRequest{Action: "exchange", ID: alias.SourceID, ConfigRevision: configRevision, SubscriptionID: "watch", Resources: ref})
	require.EqualError(t, err, "protocol: unsupportedSubscriptionProtocol")
	require.Equal(t, 2, rt.callsToWatch)
	require.Zero(t, rt.calls.Load())
}

func (r *cameraWatchFixture) CameraFrame(ctx context.Context, id int64, _ RuntimeSource, _ Credential, ref string) (camera.Frame, error) {
	if r.preview == nil {
		return camera.Frame{}, ErrUnavailable
	}
	return r.preview(ctx, id, ref)
}

func TestRTSPPreviewAuthorizationAndRevision(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.source", "uns.source.manage")
	rt := &cameraWatchFixture{}
	s := New(rt, nil, "")
	t.Cleanup(s.Close)
	def := cameraSource(t)
	source, err := s.CreateSource(ctx, def, 0)
	require.NoError(t, err)
	id, rev := source["id"].(int64), source["configRevision"].(int64)
	manager, _ := contextx.SubjectFrom(ctx)
	key, fleet, mcp, restricted := manager, manager, manager, manager
	key.AuthType = "apiKey"
	mcp.AuthType = "mcpOAuth"
	restricted.MCPRestricted = true
	fleet.FleetTask = &contextx.FleetTaskSubject{NodeID: "edge"}
	// No denied call may reach the driver, even with an existing frame reference.
	ref := uuid.NewString()
	for _, denied := range []context.Context{
		context.Background(),
		programV2ServiceContext("uns.source"),
		programV2ServiceContext("uns.source.manage"),
		contextx.WithSubject(ctx, key),
		contextx.WithSubject(ctx, mcp),
		contextx.WithSubject(ctx, restricted),
		contextx.WithSubject(ctx, fleet),
	} {
		_, err := s.CameraFrame(denied, id, rev, ref)
		require.ErrorIs(t, err, ErrForbidden)
	}
	_, err = s.CameraFrame(ctx, id, rev, "not-a-frame")
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	want := camera.Frame{JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}, Width: 640, Height: 480, CaptureMs: 101}
	for _, requested := range []string{"", ref} {
		rt.preview = func(call context.Context, sourceID int64, selected string) (camera.Frame, error) {
			require.Equal(t, id, sourceID)
			require.Equal(t, rev, WatchConfigRevision(call))
			require.Equal(t, requested, selected)
			return want, nil
		}
		got, err := s.CameraFrame(ctx, id, rev, requested)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	// A configuration replacement during decode must invalidate the result.
	rt.preview = func(context.Context, int64, string) (camera.Frame, error) {
		def.Camera.MaxWidth = 800
		var updateErr error
		source, updateErr = s.UpdateSource(ctx, id, source["revision"].(int64), def, "")
		require.NoError(t, updateErr)
		return want, nil
	}
	got, err := s.CameraFrame(ctx, id, rev, "")
	require.ErrorIs(t, err, repo.ErrConflict)
	require.Empty(t, got.JPEG)
	rt.preview = nil
	_, err = s.CameraFrame(ctx, id, rev, ref)
	require.ErrorIs(t, err, repo.ErrConflict)
	_, err = s.SetSourceState(ctx, id, source["revision"].(int64), "disabled", "")
	require.NoError(t, err)
	_, err = s.CameraFrame(ctx, id, source["configRevision"].(int64), "")
	require.EqualError(t, err, "desiredState: sourceDisabled")
}
