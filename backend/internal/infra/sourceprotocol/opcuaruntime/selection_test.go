package opcuaruntime

import (
	"context"
	"fmt"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

type measuredBrowseConnection struct {
	connection
	reads, browses, next, access, limits, namespaces int
}

func (c *measuredBrowseConnection) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	c.reads++
	for _, n := range nodes {
		switch {
		case n.AttributeID == ua.AttributeIDUserAccessLevel:
			c.access++
		case n.NodeID.Equal(ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead)):
			c.limits++
		default:
			return nil, fmt.Errorf("unexpected attribute %v during selection", n.AttributeID)
		}
	}
	return c.connection.Read(ctx, nodes...)
}
func (c *measuredBrowseConnection) Browse(ctx context.Context, d *ua.BrowseDescription) (*ua.BrowseResult, error) {
	c.browses++
	return c.connection.Browse(ctx, d)
}
func (c *measuredBrowseConnection) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	c.next++
	return c.connection.BrowseNext(ctx, point, release)
}
func (c *measuredBrowseConnection) NamespaceArray(ctx context.Context) ([]string, error) {
	c.namespaces++
	return c.connection.NamespaceArray(ctx)
}

func TestSelectionBrowseTenThousandVariables(t *testing.T) {
	const total = 10000
	port := freePort(t)
	srv := server.New(server.EndPoint("127.0.0.1", port), server.EnableSecurity(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone), server.EnableAuthMode(ua.UserTokenTypeAnonymous))
	ns := server.NewNodeNameSpace(srv, "urn:tier0:test:wide-folder")
	srv.AddNamespace(ns)
	folder := ns.AddNode(server.NewNode(ua.NewStringNodeID(ns.ID(), "Line"), map[ua.AttributeID]*ua.DataValue{ua.AttributeIDNodeClass: server.DataValueFromValue(uint32(ua.NodeClassObject))}, nil, nil))
	for i := 0; i < total; i++ {
		n := ns.AddNewVariableStringNode(fmt.Sprintf("Line.Tag%05d", i), float64(i))
		require.NoError(t, n.SetAttribute(ua.AttributeIDUserAccessLevel, server.DataValueFromValue(uint8(1))))
		folder.AddRef(n, server.RefType(id.HasComponent), true)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, srv.Start(ctx))
	defer srv.Close()
	body := connectBody(fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), "None", "None", "", sourcestream.Credential{})
	body.SelectionOnly = true
	body.Parent = "opcua:" + nodeIDString(folder.ID())
	lease, _ := newCountingLease()
	conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(ctx, body, *lease)
	require.NoError(t, err)
	defer conn.Close(ctx)
	c := &measuredBrowseConnection{connection: conn}
	start := time.Now()
	result, err := clientDiscover(ctx, c, &body.Definition, &body)
	require.NoError(t, err)
	rows := result.([]sourcestream.NativeResource)
	payload := mustJSON(map[string]any{"list": rows, "total": len(rows)})
	elapsed := time.Since(start)
	require.Len(t, rows, total)
	for i, row := range rows {
		require.Equal(t, fmt.Sprintf("Line.Tag%05d", i), row.Name)
		require.Contains(t, row.Models, sourcestream.Publish)
		require.NotContains(t, row.Metadata, "dataType")
	}
	require.Equal(t, total, c.access)
	require.Equal(t, 1, c.browses)
	require.Equal(t, 1, c.limits)
	// The gopcua fixture advertises MaxNodesPerRead=32.
	const serverReadLimit = 32
	require.Equal(t, 1+(total+serverReadLimit-1)/serverReadLimit, c.reads)
	t.Logf("nodes=%d bytes=%d elapsed=%s Browse=%d BrowseNext=%d Read=%d namespaceReads=%d", len(rows), len(payload), elapsed, c.browses, c.next, c.reads, c.namespaces)
}

func TestSelectionBrowseAccessAndContinuation(t *testing.T) {
	s := newSessionReplay([]string{"ua", "urn:test"})
	ref := func(n string, class ua.NodeClass) *ua.ReferenceDescription {
		return replayReference(ua.NewStringNodeID(1, n), class, n)
	}
	remote := ref("Remote", ua.NodeClassVariable)
	remote.NodeID.ServerIndex = 2
	s.browseQ.push(&ua.BrowseResult{ContinuationPoint: []byte{4}, References: []*ua.ReferenceDescription{ref("Folder", ua.NodeClassObject), remote, ref("WriteOnly", ua.NodeClassVariable), ref("Denied", ua.NodeClassVariable)}})
	s.readQ.push([]*ua.DataValue{replayValue(byte(2)), replayStatus(ua.StatusBadUserAccessDenied)})
	s.nextQ.push(goodBrowse(ref("Readable", ua.NodeClassVariable)))
	s.readQ.push([]*ua.DataValue{replayValue(byte(1))})
	rows, err := discoverSelection(context.Background(), s, "", nil)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, true, rows[0].Metadata["browsable"])
	require.Empty(t, rows[1].Models)
	require.Empty(t, rows[2].Models)
	require.Equal(t, []sourcestream.AccessModel{sourcestream.Publish}, rows[3].Models)
	require.Equal(t, []replayedBrowseNext{{point: []byte{4}}}, s.browseNexts)
}
func TestSelectionBrowseReleasesContinuationOnShortRead(t *testing.T) {
	s := newSessionReplay(nil)
	s.browseQ.push(&ua.BrowseResult{ContinuationPoint: []byte{4}, References: []*ua.ReferenceDescription{replayReference(describedID, ua.NodeClassVariable, "Level")}})
	s.readQ.push(nil)
	s.nextQ.push(goodBrowse())
	_, err := discoverSelection(context.Background(), s, "", nil)
	require.Error(t, err)
	require.Equal(t, []replayedBrowseNext{{point: []byte{4}, release: true}}, s.browseNexts)
}
func TestSelectionBrowseConfiguredNodes(t *testing.T) {
	s := newSessionReplay([]string{"ua", "urn:test"})
	s.readQ.push([]*ua.DataValue{replayValue(ua.NewLocalizedText("Level")), replayValue(int32(ua.NodeClassVariable)), replayValue(byte(1))})
	rows, err := discoverSelection(context.Background(), s, "", []string{"ns=1;s=Level"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Empty(t, s.browses)
	require.Contains(t, rows[0].Models, sourcestream.Publish)
	require.Equal(t, "Level", rows[0].Name)
}
