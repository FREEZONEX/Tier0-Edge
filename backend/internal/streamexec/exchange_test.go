package streamexec

// 验证跨进程帧的边界；混合消息、超大消息和错序回执均拒绝。
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExchangeFrameValidation(t *testing.T) {
	for _, raw := range []string{
		`broken`, `{}`, `{"kind":"unknown","result":{}}`,
		`{"kind":"execute","result":{}}`,
		`{"kind":"result","result":{},"call":{}}`,
		`{"kind":"program-next","programInput":{"input":{},"context":{}},"manifestDigest":"unexpected"}`,
		`{"kind":"program-next","programInput":{"input":{},"context":{}},"compactFirst":true}`,
		`{"kind":"program-result","programResult":{},"compactFirst":true}`,
		strings.Repeat("x", MaxExchangeBytes),
	} {
		_, err := NewExchangeReader(strings.NewReader(raw + "\n")).Read()
		require.ErrorIs(t, err, ErrInput)
	}
	_, err := NewExchangeReader(strings.NewReader("")).Read()
	require.ErrorIs(t, err, io.EOF)
	var output bytes.Buffer
	require.NoError(t, WriteExchange(&output, Exchange{Kind: "result", Result: &Result{Drop: true}}))
	frame, err := NewExchangeReader(&output).Read()
	require.NoError(t, err)
	require.True(t, frame.Result.Drop)
}

func TestProgramSessionRejectsUnscopedNext(t *testing.T) {
	var input, output bytes.Buffer
	require.NoError(t, WriteExchange(&input, Exchange{Kind: "program-next", Sequence: 1, ProgramInput: &PureProgramBatchInput{Input: json.RawMessage(`{}`), Context: json.RawMessage(`{}`)}}))
	require.ErrorIs(t, RunControlledProgramSession(context.Background(), &input, &output), ErrInput)
	require.Empty(t, output.String())
}

func TestPureSessionCompactFirstNegotiation(t *testing.T) {
	code := `module.exports = function(api) {
		const source=api.sources.use('sensors');
		const output=api.uns.use({collectionId:'points',access:'write'});
		api.stream.onMessage({id:'collect',source},async function(ctx) {
			const p=ctx.input;
			if (!p || !p.recordId || !p.sample) return;
			await output.write({recordId:p.recordId,mode:'upsert',record:{name:p.name},sample:p.sample,time:p.time});
		});
	};`
	request := ProgramRequest{Code: code, SourceAliases: map[string]ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}}, TimeoutMs: 1000, CheckOnly: true}
	compiled, err := ExecuteProgram(context.Background(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.EntryID = "collect"
	request.ExpectedManifest = &compiled.Manifest
	request.WorkerScope = "compact-first-test"
	request.Input = json.RawMessage(`{"recordId":"p1","sample":{"value":1},"time":1}`)
	request.Context = json.RawMessage(`{}`)
	manifest, err := json.Marshal(request.ExpectedManifest)
	require.NoError(t, err)
	sum := sha256.Sum256(manifest)
	digest := hex.EncodeToString(sum[:])
	for _, compact := range []bool{false, true} {
		t.Run(strconv.FormatBool(compact), func(t *testing.T) {
			var input, output bytes.Buffer
			require.NoError(t, WriteExchange(&input, Exchange{Kind: "program-pure-start", Sequence: 1, ProgramRequest: &request, CompactFirst: compact}))
			require.NoError(t, WriteExchange(&input, Exchange{Kind: "program-next", Sequence: 2, ProgramInput: &PureProgramBatchInput{Input: request.Input, Context: request.Context}}))
			require.NoError(t, RunControlledProgramSession(context.Background(), &input, &output))
			reader := NewExchangeReader(&output)
			first, err := reader.Read()
			require.NoError(t, err)
			require.Equal(t, "program-result", first.Kind)
			require.Empty(t, first.ProgramResult.Error)
			if compact {
				require.Equal(t, digest, first.ManifestDigest)
				require.Equal(t, ProgramManifest{}, first.ProgramResult.Manifest)
			} else {
				require.Empty(t, first.ManifestDigest)
				require.Equal(t, compiled.Manifest, first.ProgramResult.Manifest)
			}
			ready, err := reader.Read()
			require.NoError(t, err)
			require.Equal(t, "program-ready", ready.Kind)
			second, err := reader.Read()
			require.NoError(t, err)
			require.Equal(t, digest, second.ManifestDigest)
			require.Equal(t, ProgramManifest{}, second.ProgramResult.Manifest)
			_, err = reader.Read()
			require.NoError(t, err)
			_, err = reader.Read()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestControlledChildExchange(t *testing.T) {
	request := sourceRequest(`return {data:sources.get("boiler").read("opcua:temperature"),drop:false};`)
	var input, output bytes.Buffer
	require.NoError(t, WriteExchange(&input, Exchange{Kind: "execute", Request: &request}))
	require.NoError(t, WriteExchange(&input, Exchange{Kind: "source-reply", Reply: &SourceReply{ID: 1, Data: json.RawMessage(`{"value":27}`)}}))
	require.NoError(t, RunControlledChild(context.Background(), &input, &output))
	reader := NewExchangeReader(&output)
	frame, err := reader.Read()
	require.NoError(t, err)
	require.Equal(t, "source-read", frame.Kind)
	require.Equal(t, 1, frame.Call.ID)
	frame, err = reader.Read()
	require.NoError(t, err)
	require.JSONEq(t, `{"value":27}`, string(frame.Result.Data))
	// 错序回执不能作为另一条 Source 请求的结果使用。
	input.Reset()
	output.Reset()
	require.NoError(t, WriteExchange(&input, Exchange{Kind: "execute", Request: &request}))
	require.NoError(t, WriteExchange(&input, Exchange{Kind: "source-reply", Reply: &SourceReply{ID: 2, Data: json.RawMessage(`{}`)}}))
	require.NoError(t, RunControlledChild(context.Background(), &input, &output))
	reader = NewExchangeReader(&output)
	_, err = reader.Read()
	require.NoError(t, err)
	frame, err = reader.Read()
	require.NoError(t, err)
	require.Equal(t, ErrExecution.Error(), frame.Result.Error)
}
