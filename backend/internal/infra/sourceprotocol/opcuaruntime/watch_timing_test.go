package opcuaruntime

import (
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func TestWatchRevisedTimingSummary(t *testing.T) {
	var timing watchRevisedTiming
	timing.observe(nil)
	timing.observe(&ua.MonitoredItemCreateResult{RevisedSamplingInterval: 25000, RevisedQueueSize: 100})
	timing.observe(&ua.MonitoredItemCreateResult{RevisedSamplingInterval: 20000, RevisedQueueSize: 200})
	timing.observe(&ua.MonitoredItemCreateResult{})
	timing.observe(&ua.MonitoredItemCreateResult{RevisedSamplingInterval: 30000})

	require.Equal(t, 3, timing.sampled)
	require.Equal(t, 20000.0, timing.samplingMin)
	require.Equal(t, 30000.0, timing.samplingMax)
	require.Equal(t, uint32(100), timing.queueMin)
	require.Equal(t, uint32(200), timing.queueMax)
}
