package sourcestream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/product"
	"backend/internal/readprofiles"

	"backend/internal/runtimeenv"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestReadProfilesThroughStream(t *testing.T) {
	canDeploy := product.SupportsInstallation(runtimeenv.Identity())
	if canDeploy {
	}
	testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source.manage", "uns.source", "uns.source.credentials", "uns.read", "uns.write")
	for _, p := range readprofiles.Catalog() {
		t.Run(p.ID, func(t *testing.T) {
			var reads atomic.Int64
			var writeMethod string
			var writes atomic.Int64
			var lastBody []byte
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if writeMethod != "" {
					if r.Method != writeMethod {
						http.Error(w, "unexpected method", 405)
						return
					}
					if p.ID == "abb-rws" && !strings.HasPrefix(r.Header.Get("Authorization"), "Digest ") {
						w.Header().Set("WWW-Authenticate", `Digest realm="fixture", nonce="fixture-nonce", qop="auth", algorithm=MD5`)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if p.ID == "microsoft-outlook" && r.Method == http.MethodPatch {
						require.True(t, strings.HasSuffix(r.URL.Path, "/AAMkOutlook+7=="))
					}
					received, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "body", 400)
						return
					}
					lastBody = received
					writes.Add(1)
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"accepted":true}`)
					return
				}
				reads.Add(1)
				require.Contains(t, []string{"GET", "POST"}, r.Method)
				switch p.ID {
				case "amazon-s3", "amazon-redshift", "aws-iot-sitewise":
					require.Contains(t, r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
				case "ptc-arena":
					require.Equal(t, "fixture-private-token", r.Header.Get("arena_session_id"))
				case "openbom":
					require.Equal(t, "fixture-private-appKey", r.Header.Get("X-OpenBOM-AppKey"))
					require.Equal(t, "fixture-private-token", r.Header.Get("X-OpenBOM-AccessToken"))
				case "cetec-erp":
					require.Equal(t, "fixture-private-token", r.URL.Query().Get("preshared_token"))
				case "duro":
					require.Equal(t, "fixture-private-apiKey", r.Header.Get("X-Api-Key"))
					require.Equal(t, "@factory", r.Header.Get("x-organization"))
					require.Equal(t, "@factory/plant", r.Header.Get("x-library"))
				case "zerokey":
					require.Equal(t, "fixture-private-token", r.Header.Get("X-Api-Key"))
				case "shippo":
					require.Equal(t, "ShippoToken fixture-private-token", r.Header.Get("Authorization"))
				case "trello":
					require.Equal(t, "OAuth oauth_consumer_key=\"fixture-private-appKey\", oauth_token=\"fixture-private-token\"", r.Header.Get("Authorization"))
				case "monday", "veeva-vault", "elabnext":
					require.Equal(t, "fixture-private-token", r.Header.Get("Authorization"))
				case "influxdb-v2":
					require.Equal(t, "Token fixture-private-token", r.Header.Get("Authorization"))
				default:
					if p.Auth == "basic" {
						user, _, valid := r.BasicAuth()
						require.True(t, valid)
						require.Equal(t, "reader", user)
					} else {
						require.Equal(t, "Bearer fixture-private-token", r.Header.Get("Authorization"))
					}
					if p.ID == "emaint" {
						require.Equal(t, "tier0-fixture", r.Header.Get("Xt-Useragent"))
					}
				}
				if p.ID == "amazon-s3" || p.ID == "azure-blob" {
					if r.URL.Query().Get("comp") == "list" {
						w.Header().Set("Content-Type", "application/xml")
						io.WriteString(w, "<EnumerationResults><Blobs><Blob><Name>0007</Name></Blob></Blobs></EnumerationResults>")
						return
					}
					if r.URL.Query().Get("list-type") == "2" {
						w.Header().Set("Content-Type", "application/xml")
						io.WriteString(w, "<ListBucketResult><Contents><Key>0007</Key></Contents></ListBucketResult>")
						return
					}
					w.Header().Set("Content-Range", "bytes 0-2/3")
					w.WriteHeader(206)
					w.Write([]byte{0xff, 0, 1})
					return
				}
				if p.ID == "influxdb-v2" && r.URL.Path == "/api/v2/query" {
					w.Header().Set("Content-Type", "application/csv")
					io.WriteString(w, ",result,table,_time,_value\n,,0,2025-01-01T00:00:00Z,0007\n")
					return
				}
				if p.ID == "amazon-redshift" {
					require.Equal(t, "application/x-amz-json-1.1", r.Header.Get("Content-Type"))
					require.Contains(t, r.Header.Get("X-Amz-Target"), "RedshiftData.")
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"Id":"d9b6c0c9-0747-4bf4-b142-e8883122f766","Status":"FINISHED","Records":[[{"stringValue":"0007"}]]}`)
					return
				}
				if p.ID == "google-bigquery" {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"schema":{"fields":[{"name":"id","type":"STRING"}]},"rows":[{"f":[{"v":"0007"}]}]}`)
					return
				}
				if p.ID == "mtconnect" {
					w.Header().Set("Content-Type", "application/xml")
					if strings.HasSuffix(r.URL.Path, "/probe") {
						io.WriteString(w, `<MTConnectDevices><Header instanceId="3"/><Devices><Device uuid="mill"/></Devices></MTConnectDevices>`)
					} else {
						io.WriteString(w, `<MTConnectStreams><Header instanceId="3" firstSequence="1" nextSequence="3" lastSequence="2"/><Streams><DeviceStream uuid="mill"><ComponentStream componentId="spindle"><Samples><Load dataItemId="load" sequence="2" timestamp="2025-01-01T00:00:00Z">9.3</Load></Samples></ComponentStream></DeviceStream></Streams></MTConnectStreams>`)
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"value":[{"id":"0007","updatedAt":"2025-01-01T00:00:00Z"}]}`)
			}))
			defer fixture.Close()
			s := New(nil, programV2RealExecutor{}, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			t.Cleanup(s.Close)
			s.SetProgramAuthorityResolver(testProgramAuthority(ctx))
			s.SetAsyncReady(func() bool { return true })
			require.NoError(t, s.StartProgramExecutions(ctx))
			httpTestManager(t, s.httpManager, fixture)
			d := SourceDefinition{Name: "Read " + p.ID, Protocol: HTTP, Role: ClientRole, SourceType: p.ID, Endpoint: "http://fixture.internal/", RuntimeLocation: "local", HTTP: &HTTPConnection{Authentication: p.Auth, Parameters: map[string]any{}}}
			fixtureSettings := map[string]string{"project": "tier0-factory", "dataset": "operations", "workgroup": "factory-warehouse", "database": "FACTORY", "schema": "PUBLIC", "table": "ORDERS", "warehouse": "WH", "region": "us-east-1", "container": "events", "bucket": "events", "measurement": "spindle", "org": "factory", "elementId": "urn:fixture/pump", "organization": "@factory", "library": "@factory/plant", "userAgent": "tier0-fixture", "assetId": "d9b6c0c9-0747-4bf4-b142-e8883122f766", "propertyId": "d9b6c0c9-0747-4bf4-b142-e8883122f765"}
			for _, key := range p.Parameters {
				value := fixtureSettings[key]
				if strings.HasSuffix(key, "Path") {
					value = "site/" + key
					if p.ID == "google-sheets" && key == "rangePath" {
						value = "spreadsheets/0007/values/Sheet1!A1:B10"
					}
				}
				d.HTTP.Parameters[key] = value
			}
			view, err := s.CreateSource(ctx, d, 0)
			require.NoError(t, err)
			id := view["id"].(int64)
			cred := Credential{Kind: p.Auth, Secret: "fixture-private-token"}
			if p.Auth == "custom" {
				cred.Secret = ""
				cred.Values = map[string]string{}
				for _, key := range readprofiles.Keys(p) {
					cred.Values[key] = "fixture-private-" + key
				}
			}
			if p.Auth == "basic" {
				cred.Username = "reader"
			}
			_, err = s.SaveCredential(ctx, id, view["revision"].(int64), cred, "")
			require.NoError(t, err)
			view, err = s.Source(ctx, id)
			require.NoError(t, err)
			resources, err := s.Discover(ctx, id, view["revision"].(int64), "")
			require.NoError(t, err)
			require.Equal(t, len(p.Resources)+len(readprofiles.Mutations(p.ID)), resources["total"])
			for _, r := range p.Resources {
				ref := "vendor:" + p.ID + ":" + r.ID
				opts := map[string]any{}
				if strings.Contains(r.Path, "{id}") {
					opts["params"] = map[string]string{"id": "42"}
				}
				if r.ID == "sample" && p.ID == "mtconnect" {
					opts["cursor"] = readprofiles.MTCursor{InstanceID: "3", NextSequence: "2"}
				}
				if readprofiles.IsDataProfile(p.ID) {
					opts = map[string]any{}
					if params := readprofiles.DataParams(p.ID, r.ID); len(params) > 0 {
						opts["params"] = params
					}
				}
				raw, _ := json.Marshal(opts)
				start := time.Now()
				doc := programV2Definition(fmt.Sprintf(`module.exports=api=>{const s=api.sources.use({id:%q,resources:[%q]});api.stream.onRequest({id:'fetch'},async()=>{const r=await s.read(%q,%s);if(r.status<200||r.status>299||r.data===undefined)throw Error('bad response');return r.data;});};`, fmt.Sprint(id), ref, ref, raw))
				before := reads.Load()
				_, err = s.TestEntry(ctx, doc, map[string]any{"data": nil}, 0, "fetch", "fetch")
				require.NoError(t, err, ref)
				require.Greater(t, reads.Load(), before)
				t.Logf("%s source.read %s", ref, time.Since(start))
			}

			if !canDeploy {
				t.Log("Published writes require a supported Enterprise installation")
				return
			}
			for _, m := range readprofiles.Mutations(p.ID) {
				ref := "vendor:" + p.ID + ":" + m.ID
				example := m.Example()
				if p.ID == "microsoft-outlook" && m.Method == http.MethodPatch {
					example["params"] = map[string]string{"id": "AAMkOutlook+7=="}
				}
				raw, err := json.Marshal(example)
				require.NoError(t, err)
				code := fmt.Sprintf(`module.exports=api=>{const s=api.sources.use({id:%q,resources:[%q]});api.stream.onRequest({id:"put"},async()=>{const r=await s.invoke(%q,%s);if(r.status<200||r.status>299)throw Error("write rejected");return r.status;});};`, fmt.Sprint(id), ref, ref, raw)
				doc := programV2Definition(code)
				doc.Name = p.ID + " " + m.ID
				saved, err := s.SaveStream(ctx, 0, 0, doc)
				require.NoError(t, err, ref)
				active, err := s.Deploy(ctx, saved["id"].(int64), saved["revision"].(int64), 0, 0)
				require.NoError(t, err, ref)
				sid, version := active["id"].(int64), active["activeVersion"].(int64)
				writeMethod = m.Method
				before := writes.Load()
				ts := time.Now()
				_, err = s.InvokeEntry(ctx, sid, version, "put", "same-request", nil, 3000)
				require.NoError(t, err, ref)
				require.Equal(t, before+1, writes.Load(), ref)
				if m.Encoding == "query" || m.Encoding == "empty" {
					require.Empty(t, lastBody, ref)
				} else {
					require.NotEmpty(t, lastBody, ref)
				}
				_, err = s.InvokeEntry(ctx, sid, version, "put", "same-request", nil, 3000)
				require.NoError(t, err)
				require.Equal(t, before+1, writes.Load(), "journal replay sent a second mutation", ref)
				t.Logf("%s deployed write and replay %s", ref, time.Since(ts))
				writeMethod = ""
			}
		})
	}
}

func TestOracleSourceThroughStream(t *testing.T) {
	endpoint := os.Getenv("TIER0_ORACLE_FIXTURE")
	if endpoint == "" {
		t.Skip("requires a disposable Oracle instance")
	}
	testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.source.credentials", "uns.read", "uns.write")
	s := New(nil, programV2RealExecutor{}, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	defer s.Close()
	def := SourceDefinition{Name: "Oracle reads", Protocol: EdgeSQL, Endpoint: endpoint, RuntimeLocation: "local", SQL: &SQLConnection{TLSMode: "disable", Queries: map[string]string{"orders": "SELECT '0007' AS CODE FROM DUAL CONNECT BY LEVEL <= 4"}}}
	created, e := s.CreateSource(ctx, def, 0)
	require.NoError(t, e)
	id := created["id"].(int64)
	_, e = s.SaveCredential(ctx, id, created["revision"].(int64), Credential{Kind: "basic", Username: os.Getenv("TIER0_ORACLE_USER"), Secret: os.Getenv("TIER0_ORACLE_PASSWORD")}, "")
	require.NoError(t, e)
	code := fmt.Sprintf(` module.exports=api=>{const src=api.sources.use({id:%q,resources:['sql:orders']});api.stream.onRequest({id:'fetch'},async()=>{let r=await src.read('sql:orders',{limit:1});if(!r.truncated || r.items.length!==1 || r.items[0].CODE!=='0007')throw Error('Oracle read contract');return r.items[0];});};`, fmt.Sprint(id))
	start := time.Now()
	_, e = s.TestEntry(ctx, programV2Definition(code), map[string]any{"data": nil}, 0, "fetch", "fetch")
	require.NoError(t, e)
	t.Logf("oracle:orders source.read %s", time.Since(start))
}

// RunDuplexFixture exercises the normal save, deploy, invoke and replay paths.
// An opt-in isolated fixture supplies the disposable device, broker and database endpoints.
func RunDuplexFixture(t *testing.T, rt ProtocolRuntime) {
	file, err := os.ReadFile(os.Getenv("TIER0_DUPLEX_CASES"))
	require.NoError(t, err)
	var cases []struct {
		Name                             string
		Document                         SourceDefinition
		Credential                       *Credential
		WriteRef, ReadRef, Method, Check string
		Input                            json.RawMessage
		ExpectUnknown                    bool
	}
	require.NoError(t, json.Unmarshal(file, &cases))
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source.manage", "uns.source", "uns.source.credentials", "uns.read", "uns.write")
	s := New(rt, programV2RealExecutor{}, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(s.Close)
	s.SetProgramAuthorityResolver(testProgramAuthority(ctx))
	s.SetAsyncReady(func() bool { return true })
	require.NoError(t, s.StartProgramExecutions(ctx))
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			d := c.Document
			d.Name = "Duplex " + c.Name
			d.Role = ClientRole
			d.RuntimeLocation = "local"
			v, err := s.CreateSource(ctx, d, 0)
			require.NoError(t, err)
			id := v["id"].(int64)
			if c.Credential != nil {
				v, err = s.SaveCredential(ctx, id, v["revision"].(int64), *c.Credential, "")
				require.NoError(t, err)
			}
			v, err = s.Source(ctx, id)
			require.NoError(t, err)
			_, err = s.Probe(ctx, id, nil, 9000)
			require.NoError(t, err)
			v, err = s.Source(ctx, id)
			require.NoError(t, err)
			var pointRefs []string
			if d.Protocol == OPCUA {
				pointRefs = []string{c.WriteRef}
			}
			_, err = s.Discover(ctx, id, v["revision"].(int64), "", pointRefs...)
			require.NoError(t, err)
			refs := []string{c.WriteRef}
			if c.ReadRef != "" && c.ReadRef != c.WriteRef {
				refs = append(refs, c.ReadRef)
			}
			rr, _ := json.Marshal(refs)
			script := fmt.Sprintf(`module.exports=api=>{const s=api.sources.use({id:%q,resources:%s});api.stream.onRequest({id:"roundtrip"},async()=>{const receipt=await s.%s(%q,%s);const read=await s.read(%q,%s);if(!(%s))throw Error("readback "+JSON.stringify(read));return {receipt,read};});}`, fmt.Sprint(id), rr, c.Method, c.WriteRef, c.Input, c.ReadRef, duplexReadOptions(c.Method), c.Check)
			if c.ExpectUnknown {
				script = fmt.Sprintf(`module.exports=api=>{const s=api.sources.use({id:%q,resources:%s});api.stream.onRequest({id:"roundtrip"},async()=>{try{await s.write(%q,%s)}catch(e){try{await s.write(%q,%s)}catch(e){}}return {caught:true};});};`, fmt.Sprint(id), rr, c.WriteRef, c.Input, c.WriteRef, c.Input)
			}
			if d.Protocol == MQTT && d.MQTT.DeviceIdentity {
				require.Equal(t, "publish", c.Method)
				require.Empty(t, c.ReadRef)
				_, _, snapshot, err := s.connectionSnapshot(ctx, id, nil)
				require.NoError(t, err)
				require.Positive(t, snapshot.ConfigRevision)
				ready := make(chan struct{}, 1)
				watchCtx, stop := context.WithCancel(WithWatchObserver(ctx, func(active bool) {
					if active {
						select {
						case ready <- struct{}{}:
						default:
						}
					}
				}))
				watched := make(chan error, 1)
				go func() {
					watched <- s.WatchInputs(watchCtx, id, snapshot.ConfigRevision, []string{"mqtt:" + d.MQTT.TopicFilters[0]}, d.MQTT.QoS, func(SourceInput) error { return nil })
				}()
				defer stop()
				select {
				case <-ready:
					defer func() {
						stop()
						select {
						case <-watched:
						case <-time.After(5 * time.Second):
							t.Error("device watch did not stop")
						}
					}()
				case err := <-watched:
					t.Fatalf("open device subscription: %v", err)
				case <-time.After(9 * time.Second):
					t.Fatal("device subscription did not become ready")
				}
				script = fmt.Sprintf(`module.exports=api=>{const s=api.sources.use({id:%q,resources:%s});api.stream.onRequest({id:"roundtrip"}, async()=>s.publish(%q,%s));};`, fmt.Sprint(id), rr, c.WriteRef, c.Input)
			}
			doc := programV2Definition(script)
			doc.Name = "Exchange " + c.Name
			v, err = s.SaveStream(ctx, 0, 0, doc)
			require.NoError(t, err)
			v, err = s.Deploy(ctx, v["id"].(int64), v["revision"].(int64), 0, 0)
			require.NoError(t, err)
			if c.ExpectUnknown {
				for range 2 {
					_, err := s.InvokeEntry(ctx, v["id"].(int64), v["activeVersion"].(int64), "roundtrip", "unconfirmed-write", nil, 9000)
					require.ErrorIs(t, err, ErrUnknownResult)
				}
				return
			}
			for i := 0; i < 5; i++ {
				key := fmt.Sprintf("roundtrip-%d", i)
				start := time.Now()
				_, err = s.InvokeEntry(ctx, v["id"].(int64), v["activeVersion"].(int64), "roundtrip", key, nil, 9000)
				require.NoError(t, err)
				t.Logf("duplex %s %s", c.Name, time.Since(start))
				_, err = s.InvokeEntry(ctx, v["id"].(int64), v["activeVersion"].(int64), "roundtrip", key, nil, 9000)
				require.NoError(t, err)
			}
		})
	}
}
func duplexReadOptions(method string) string {
	if method == "publish" {
		return "{offset:receipt.offset,limit:1}"
	}
	return "{}"
}
