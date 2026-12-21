package sourceprotocol

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
)

// This opt-in integration test starts and stops an isolated local simulator.
// Port 135 must already forward localhost to the simulator's port 51350.
func TestOPCDARuntimeSimulatorRestart(t *testing.T) {
	dotnet, simulator := os.Getenv("OPCDA_SIMULATOR_DOTNET"), os.Getenv("OPCDA_SIMULATOR_DLL")
	if dotnet == "" || simulator == "" {
		t.Skip("set OPCDA_SIMULATOR_DOTNET and OPCDA_SIMULATOR_DLL to run")
	}
	var server *exec.Cmd
	stop := func() {
		if server != nil {
			_ = server.Process.Kill()
			_ = server.Wait()
			server = nil
		}
	}
	t.Cleanup(stop)
	start := func() {
		t.Helper()
		server = exec.Command(dotnet, simulator, "--go-interop")
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			conn, err := net.DialTimeout("tcp", "127.0.0.1:51350", 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("simulator did not start")
	}
	start()
	runtime := NewFieldbusRuntime(NewOPCDAHandler())
	defer runtime.Close()
	body := wireRequest{SourceID: 1, Definition: sourcestream.SourceDefinition{
		Name: "simulator", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local", CredentialRef: "credential",
		OPCDA: &sourcestream.OPCDAOptions{CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001", ItemIDs: []string{"Random.Int4", "Random.Real8"}},
	}, Credential: sourcestream.Credential{Kind: "basic", Username: `TEST\testuser`, Secret: "TestPass123!"}, ResourceRef: "opcda:Random.Int4", Input: map[string]any{"operation": "read"}}
	read := func() (wireResponse, error) {
		raw, err := json.Marshal(body)
		if err != nil {
			return wireResponse{}, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(raw)).WithContext(ctx))
		var response wireResponse
		err = json.Unmarshal(w.Body.Bytes(), &response)
		return response, err
	}
	assertReading := func(stage string) {
		t.Helper()
		response, err := read()
		if err != nil || response.Error != "" {
			t.Fatalf("%s: response error=%s decode=%v", stage, response.Error, err)
		}
		var value struct {
			Value           *int   `json:"value"`
			Quality         int    `json:"qualityWord"`
			SourceTimestamp string `json:"sourceTimestamp"`
		}
		if err := json.Unmarshal(response.Data, &value); err != nil || value.Value == nil || value.Quality != 192 || value.SourceTimestamp == "" {
			t.Fatalf("%s: invalid reading %s: %v", stage, response.Data, err)
		}
		t.Logf("%s: value=%d quality=%d timestamp=%s", stage, *value.Value, value.Quality, value.SourceTimestamp)
	}
	assertReading("initial")
	stop()
	response, err := read()
	if err != nil || response.Error == "" {
		t.Fatalf("stopped simulator should fail: response=%+v decode=%v", response, err)
	}
	start()
	assertReading("after restart")
}
