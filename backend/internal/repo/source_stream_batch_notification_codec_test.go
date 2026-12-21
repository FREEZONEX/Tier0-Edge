package repo

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCollectorBatchNotificationCodecPreservesWireAndBounds(t *testing.T) {
	messages := []ResourceEventNotification{{Subject: "first", ID: "a", Data: []byte{0, 255, 10, 45}},
		{Subject: "second", ID: "b", Data: bytes.Repeat([]byte("registered sensor "), 1000)}}
	legacy, err := json.Marshal(messages)
	require.NoError(t, err)
	packed, err := encodeBatchNotifications(messages)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(packed, []byte(batchNotificationZstd)))
	require.Less(t, len(packed), len(legacy))
	for _, data := range [][]byte{legacy, packed} {
		decoded, err := decodeBatchNotifications(data)
		require.NoError(t, err)
		require.Equal(t, messages, decoded)
	}
	small, err := encodeBatchNotifications(messages[:1])
	require.NoError(t, err)
	require.EqualValues(t, '[', small[0])
	_, err = decodeBatchNotifications(packed[:len(packed)-3])
	require.Error(t, err)
	encoder, err := batchNotificationEncoder()
	require.NoError(t, err)
	tooLarge := encoder.EncodeAll(bytes.Repeat([]byte{1}, maxBatchNotificationJSON+1), []byte(batchNotificationZstd))
	_, err = decodeBatchNotifications(tooLarge)
	require.Error(t, err)
}
