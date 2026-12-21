package streamexecutor

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func deadlineProgramClient(t *testing.T, delay time.Duration, terminalError string) (*Client, *atomic.Int32) {
	t.Helper()
	return deadlineProgramClientFinalization(t, delay, terminalError, 0)
}

func deadlineProgramClientFinalization(t *testing.T, delay time.Duration, terminalError string, finalization time.Duration) (*Client, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		if controller.EnableFullDuplex() != nil {
			http.Error(w, "duplex unavailable", http.StatusInternalServerError)
			return
		}
		if _, err := streamexec.NewExchangeReader(r.Body).Read(); err != nil {
			return
		}
		calls.Add(1)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
		if streamexec.WriteExchange(w, streamexec.Exchange{Kind: "program-result", ProgramResult: &streamexec.ProgramResult{Error: terminalError}}) != nil || controller.Flush() != nil {
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(finalization)
	})
	return client, calls
}

func deadlineProgramRequest() streamexec.ProgramRequest {
	return streamexec.ProgramRequest{Code: "module.exports=()=>{};", TimeoutMs: 100, ExpectedManifest: &streamexec.ProgramManifest{}}
}

func TestProgramQueueWaitDoesNotConsumeExecutionBudget(t *testing.T) {
	client, calls := deadlineProgramClient(t, 0, "")
	_, release, err := client.acquire(context.Background())
	require.NoError(t, err)
	defer release()
	result := make(chan error, 1)
	go func() {
		_, err := client.ExecuteProgram(context.Background(), deadlineProgramRequest(), nil)
		result <- err
	}()
	require.Eventually(t, func() bool { return len(client.admission) == 2 }, time.Second, time.Millisecond)
	// A preceding job holds the slot longer than this job's script budget.
	// No request or user code from the waiting job has run yet.
	time.Sleep(200 * time.Millisecond)
	require.Zero(t, calls.Load())
	release()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("queued program did not finish after its slot was released")
	}
	require.EqualValues(t, 1, calls.Load())
	require.Empty(t, client.admission)
}

func TestProgramQueueStillHonorsCallerCancellation(t *testing.T) {
	client, calls := deadlineProgramClient(t, 0, "")
	_, release, err := client.acquire(context.Background())
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := client.ExecuteProgram(ctx, deadlineProgramRequest(), nil); result <- err }()
	require.Eventually(t, func() bool { return len(client.admission) == 2 }, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("caller cancellation did not interrupt slot admission")
	}
	require.Zero(t, calls.Load())
	release()
	require.Empty(t, client.admission)
}

func TestProgramTransportAllowsExecutorFinalization(t *testing.T) {
	// The server has one second beyond the script budget to stop/reap a child.
	// Its terminal timeout must still fit inside the caller's transport budget.
	client, calls := deadlineProgramClient(t, 1250*time.Millisecond, streamexec.ErrTimeout.Error())
	_, err := client.ExecuteProgram(context.Background(), deadlineProgramRequest(), nil)
	require.ErrorIs(t, err, streamexec.ErrTimeout)
	require.NotErrorIs(t, err, sourcestream.ErrUnknownResult, "the child explicitly reported its script timeout")
	require.EqualValues(t, 1, calls.Load())
}

func TestProgramLateSuccessStillExceedsExecutionBudget(t *testing.T) {
	client, _ := deadlineProgramClient(t, 200*time.Millisecond, "")
	_, err := client.ExecuteProgram(context.Background(), deadlineProgramRequest(), nil)
	require.ErrorIs(t, err, streamexec.ErrTimeout)
	require.ErrorIs(t, err, sourcestream.ErrUnknownResult, "transport lateness cannot establish a definitive script failure")
}

func TestProgramSuccessfulResultDoesNotSpendBudgetOnDuplexFinalization(t *testing.T) {
	// Releasing the response/slot after a successful result still has its
	// bounded transport grace and cannot turn that result into a timeout.
	client, calls := deadlineProgramClientFinalization(t, 0, "", 250*time.Millisecond)
	_, err := client.ExecuteProgram(context.Background(), deadlineProgramRequest(), nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	require.Empty(t, client.admission)
}
