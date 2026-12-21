package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/streamexec"

	"github.com/stretchr/testify/require"
)

func TestPrivateProgramHeaderPauseWithinTransportBudget(t *testing.T) {
	pool, initial := programPoolFixture(t)
	directory := t.TempDir()
	socket := filepath.Join(directory, "executor.sock")
	ctx, cancel := context.WithCancel(context.Background())
	log, err := os.Create(filepath.Join(directory, "executor.log"))
	require.NoError(t, err)
	command := exec.CommandContext(ctx, pool.executable, "-socket", socket)
	command.Stdout, command.Stderr = log, log
	require.NoError(t, command.Start())
	t.Cleanup(func() { cancel(); _ = command.Wait(); _ = log.Close() })
	require.Eventually(t, func() bool {
		connection, err := net.DialTimeout("unix", socket, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = connection.Close()
		return true
	}, 5*time.Second, 10*time.Millisecond)
	connection, err := net.DialTimeout("unix", socket, time.Second)
	require.NoError(t, err)
	defer connection.Close()
	// A VM/sender pause is shorter than the caller's six-second transport
	// budget and must not be mistaken for an ambiguous script execution.
	require.NoError(t, connection.SetDeadline(time.Now().Add(6*time.Second)))
	_, err = fmt.Fprint(connection, "POST /execute-controlled HTTP/1.1\r\n")
	require.NoError(t, err)
	time.Sleep(3 * time.Second)
	request := *initial.ProgramRequest
	request.CheckOnly, request.ExpectedManifest, request.TimeoutMs = true, nil, 5000
	raw, err := json.Marshal(streamexec.Exchange{Kind: "program-execute", ProgramRequest: &request})
	require.NoError(t, err)
	raw = append(raw, '\n')
	_, err = fmt.Fprintf(connection, "Host: executor\r\nContent-Type: application/x-ndjson\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(raw))
	require.NoError(t, err)
	_, err = connection.Write(raw)
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: http.MethodPost})
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result streamexec.Exchange
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Equal(t, "program-result", result.Kind)
	require.NotNil(t, result.ProgramResult)
	require.Empty(t, result.ProgramResult.Error)
	require.NotEmpty(t, result.ProgramResult.Manifest.Entries)
}
