package unsmeta

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 覆盖启动时追补最后一个时段、固定站点时区与夏令时边界。
func TestEdgeSampleRetentionSchedule(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, now, due, next, date string
	}{
		{"startup before window", "2026-11-27T00:30:00Z", "2026-11-26T01:00:00Z", "2026-11-27T01:00:00Z", "2026-11-26"},
		{"startup after window", "2026-11-27T09:00:00Z", "2026-11-27T01:00:00Z", "2026-11-28T01:00:00Z", "2026-11-27"},
		{"spring gap", "2026-03-29T01:00:00Z", "2026-03-29T01:00:00Z", "2026-03-30T00:00:00Z", "2026-03-29"},
		{"first fall 02:00", "2026-10-25T00:00:00Z", "2026-10-25T00:00:00Z", "2026-10-26T01:00:00Z", "2026-10-25"},
		{"second fall 02:00", "2026-10-25T01:00:00Z", "2026-10-25T00:00:00Z", "2026-10-26T01:00:00Z", "2026-10-25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			require.NoError(t, err)
			slot, next := edgeSampleRetentionSchedule(now.In(berlin))
			require.Equal(t, tc.date, slot.Date)
			require.Equal(t, tc.due, slot.ScheduledAt.UTC().Format(time.RFC3339))
			require.Equal(t, tc.next, next.UTC().Format(time.RFC3339))
		})
	}
}
