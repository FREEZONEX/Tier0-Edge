package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
	"github.com/stretchr/testify/require"
)

// One Source, one Session and ten thousand native variables through the
// production /watch entry point, including fixed-point metadata and quality.
func TestFixedPollWatchTenThousandRealNodes(t *testing.T) {
	const count, limit = 10000, 128
	port := freePort(t)
	srv := server.New(server.EndPoint("127.0.0.1", port), server.EnableSecurity("None", ua.MessageSecurityModeNone), server.EnableAuthMode(ua.UserTokenTypeAnonymous))
	ns, err := srv.Namespace(0)
	require.NoError(t, err)
	space := ns.(*server.NodeNameSpace)
	folderID := ua.NewStringNodeID(0, "Plant")
	folder := server.NewNode(folderID, nodeAttributes("Plant"), nil, nil)
	folder.SetNodeClass(ua.NodeClassObject)
	space.AddNode(folder)
	nodes := make([]string, count)
	for i := range nodes {
		name := fmt.Sprintf("Poll-%d", i)
		node := ua.NewStringNodeID(0, name)
		attrs := nodeAttributes(name)
		attrs[ua.AttributeIDBrowseName] = variantDataValue(&ua.QualifiedName{Name: name})
		attrs[ua.AttributeIDDisplayName] = variantDataValue(ua.NewLocalizedText(name))
		value := variantDataValue(float64(i))
		if i%10 == 0 {
			value.Status = ua.StatusBadSensorFailure
			value.EncodingMask |= ua.DataValueStatusCode
		}
		variable := server.NewNode(node, attrs, nil, func() *ua.DataValue { return value })
		space.AddNode(variable)
		folder.AddRef(variable, server.RefTypeIDOrganizes, true)
		nodes[i] = nodeIDString(node)
	}
	capability := ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead)
	space.AddNode(server.NewNode(capability, nodeAttributes("MaxNodesPerRead"), nil, func() *ua.DataValue { return variantDataValue(uint32(limit)) }))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	require.NoError(t, srv.Start(ctx))
	defer srv.Close()
	adapter, err := New(Config{PKIRoot: t.TempDir()}, nil)
	require.NoError(t, err)
	defer adapter.Close()
	api := httptest.NewServer(adapter)
	defer api.Close()
	def := clientDefinition(nodes...)
	def.Endpoint = fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	req := handlerProbeBody(81, def)
	preview := req
	preview.Parent = "opcua:" + nodeIDString(folderID)
	preview.Definition = clientDefinition()
	preview.Definition.Endpoint = def.Endpoint
	folderReq, err := http.NewRequestWithContext(ctx, http.MethodPost, api.URL+"/discover", bytes.NewReader(mustJSON(preview)))
	require.NoError(t, err)
	startPreview := time.Now()
	folderResp, err := api.Client().Do(folderReq)
	require.NoError(t, err)
	defer folderResp.Body.Close()
	var listed struct {
		Data  []struct{ ID string }
		Error string
	}
	require.NoError(t, json.NewDecoder(folderResp.Body).Decode(&listed))
	require.Empty(t, listed.Error)
	require.Len(t, listed.Data, count)
	seen := make(map[string]struct{}, count)
	for _, item := range listed.Data {
		seen[item.ID] = struct{}{}
	}
	for _, node := range nodes {
		_, ok := seen["opcua:"+node]
		require.True(t, ok, node)
	}
	t.Logf("browsed and described %d children through HTTP in %v", count, time.Since(startPreview))
	req.Method, req.PointIdentity, req.PointSchema, req.IncludeReadBatches = "poll", true, true, true
	req.NamespaceURIs = map[string]string{"0": "http://opcfoundation.org/UA/"}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, api.URL+"/watch", bytes.NewReader(mustJSON(req)))
	require.NoError(t, err)
	start := time.Now()
	response, err := api.Client().Do(httpReq)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "1", response.Header.Get("X-Tier0-Watch-Ready"))
	ready := time.Since(start)
	decoder := json.NewDecoder(response.Body)
	good, bad, events, batches := 0, 0, 0, 0
	for {
		var line pollLine
		require.NoError(t, decoder.Decode(&line))
		if line.ReadBatch == nil {
			require.Less(t, events, count)
			require.Equal(t, "opcua:"+nodes[events], line.ResourceRef)
			if events%10 == 0 {
				require.Contains(t, string(line.Data), `"statusCode":"BadSensorFailure"`)
			}
			events++
			continue
		}
		b := line.ReadBatch
		batches++
		require.Equal(t, batches, b.BatchNumber)
		require.Equal(t, min(limit, count-good-bad), b.Requested)
		require.Equal(t, b.Requested, b.Returned)
		require.Zero(t, b.Unknown)
		good += b.Good
		bad += b.Bad
		if b.Unattempted == 0 {
			require.Equal(t, []int{count, (count + limit - 1) / limit, 9000, 1000}, []int{events, batches, good, bad})
			t.Logf("ready after %v, first cycle %d ms, through HTTP %v; %d batches, %d good, %d bad", ready, b.CycleDurationMs, time.Since(start), batches, good, bad)
			return
		}
	}
}

// Exercise the public adapter handler and the actual UA transport. Both an
// explicit service fault and a server that never answers must preserve earlier
// point results without inventing quality codes for the outstanding batch.
func TestFixedPollWatchRealServerTimeout(t *testing.T) {
	for _, mode := range []string{"service fault", "no response"} {
		t.Run(mode, func(t *testing.T) {
			const limit = 8
			port := freePort(t)
			srv := server.New(server.EndPoint("127.0.0.1", port), server.EnableSecurity("None", ua.MessageSecurityModeNone), server.EnableAuthMode(ua.UserTokenTypeAnonymous))
			ns, err := srv.Namespace(0)
			require.NoError(t, err)
			var nodes []string
			for i := range 2*limit + 1 {
				name := fmt.Sprintf("Poll-%02d", i)
				node := ua.NewStringNodeID(0, name)
				attrs := nodeAttributes(name)
				attrs[ua.AttributeIDBrowseName] = variantDataValue(&ua.QualifiedName{Name: name})
				attrs[ua.AttributeIDDisplayName] = variantDataValue(ua.NewLocalizedText(name))
				ns.(*server.NodeNameSpace).AddNode(server.NewNode(node, attrs, nil, func() *ua.DataValue {
					v := variantDataValue(float64(i))
					switch i {
					case 0:
						v.Status = ua.StatusBadSensorFailure
					case 1:
						v.Status = ua.StatusUncertainSensorNotAccurate
					case 2:
						v.Status = ua.StatusGoodClamped
					}
					v.EncodingMask |= ua.DataValueStatusCode
					return v
				}))
				nodes = append(nodes, nodeIDString(node))
			}
			srv.RegisterHandler(id.ReadRequest_Encoding_DefaultBinary, func(_ *uasc.SecureChannel, r ua.Request, _ uint32) (ua.Response, error) {
				req := r.(*ua.ReadRequest)
				first := req.NodesToRead[0]
				if first.AttributeID == ua.AttributeIDValue && nodeIDString(first.NodeID) == nodes[limit] {
					if mode == "no response" {
						return nil, nil
					}
					return nil, ua.StatusBadTimeout
				}
				values := make([]*ua.DataValue, len(req.NodesToRead))
				for i, n := range req.NodesToRead {
					if n.NodeID.Equal(ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead)) {
						values[i] = variantDataValue(uint32(limit))
					} else {
						values[i] = ns.Attribute(n.NodeID, n.AttributeID)
					}
				}
				return &ua.ReadResponse{ResponseHeader: &ua.ResponseHeader{Timestamp: time.Now(), RequestHandle: req.RequestHeader.RequestHandle}, Results: values}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*requestTimeout)
			defer cancel()
			require.NoError(t, srv.Start(ctx))
			defer srv.Close()
			adapter, err := New(Config{PKIRoot: t.TempDir()}, nil)
			require.NoError(t, err)
			defer adapter.Close()
			def := clientDefinition(nodes...)
			const configuredTimeoutMs = 1200
			def.OPCUA.RequestTimeoutMs = configuredTimeoutMs
			def.Endpoint = fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
			req := handlerProbeBody(81, def)
			req.Method, req.IncludeReadBatches = "poll", true
			w := httptest.NewRecorder()
			adapter.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/watch", bytes.NewReader(mustJSON(req))))
			require.Equal(t, "1", w.Header().Get("X-Tier0-Watch-Ready"), w.Body.String())
			lines := bytes.Split(bytes.TrimSpace(w.Body.Bytes()), []byte("\n"))
			require.Len(t, lines, limit+3, w.Body.String())
			var terminal watchErrorWire
			require.NoError(t, json.Unmarshal(lines[len(lines)-1], &terminal))
			require.Equal(t, codeProtocolFailed, terminal.Error)
			require.NotNil(t, terminal.Diagnostic)
			events, batches := pollLines(t, string(bytes.Join(lines[:len(lines)-1], []byte("\n"))))
			require.Len(t, events, limit)
			require.Contains(t, string(events[0].Data), `"statusCode":"BadSensorFailure"`)
			require.Contains(t, string(events[1].Data), `"statusCode":"UncertainSensorNotAccurate"`)
			require.Contains(t, string(events[2].Data), `"statusCode":"GoodClamped"`)
			require.Contains(t, string(events[2].Data), `"good":true`)
			require.Len(t, batches, 2)
			a, b := batches[0], batches[1]
			require.Equal(t, []int{limit, limit, 6, 1, 1, 9}, []int{a.Requested, a.Returned, a.Good, a.Bad, a.Uncertain, a.Unattempted})
			require.NotNil(t, a.ResponseHeaderObserved)
			require.True(t, *a.ResponseHeaderObserved)
			require.Equal(t, []int{17, 2, limit, 0, limit, 6, 1, 0}, []int{b.Total, b.BatchNumber, b.Requested, b.Returned, b.Unknown, b.CompletedGood, b.Unattempted, b.Bad})
			require.Nil(t, b.ResponseHeaderObserved)
			require.Equal(t, terminal.Diagnostic.Code, b.StatusCode)
			if mode == "service fault" {
				require.Equal(t, "BadTimeout", b.StatusCode)
			} else {
				require.GreaterOrEqual(t, b.DurationMs, int64(configuredTimeoutMs-100))
				require.Less(t, b.DurationMs, requestTimeout.Milliseconds())
			}
			t.Logf("first batch %d Good / %d Bad / %d Uncertain, second batch %s after %d ms, unknown %d, unattempted %d", a.Good, a.Bad, a.Uncertain, b.StatusCode, b.DurationMs, b.Unknown, b.Unattempted)
		})
	}
}
