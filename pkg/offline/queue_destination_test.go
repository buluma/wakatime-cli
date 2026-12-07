package offline_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"

	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/offline"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func destinationHeartbeat(url string, key string, pinned bool) heartbeat.Heartbeat {
	return heartbeat.Heartbeat{
		APIDestinationPinned: pinned,
		APIKey:               key,
		APIURL:               url,
		Entity:               "/tmp/project/main.go",
		EntityType:           heartbeat.FileType,
		Time:                 1592868367.219124,
	}
}

func TestQueue_PinnedDestinationRoundTrip(t *testing.T) {
	db, cleanup := initDB(t)
	defer cleanup()

	pinnedA := destinationHeartbeat("https://a.example/api/v1", "00000000-0000-4000-8000-00000000000a", true)
	pinnedB := destinationHeartbeat("https://b.example/api/v1", "00000000-0000-4000-8000-00000000000b", true)
	global := destinationHeartbeat("https://api.wakatime.com/api/v1", "00000000-0000-4000-8000-000000000000", false)
	global.Entity = "/tmp/other/main.go"

	err := db.Update(func(tx *bolt.Tx) error {
		return offline.NewQueue(tx).PushMany([]heartbeat.Heartbeat{pinnedA, pinnedB, global})
	})
	require.NoError(t, err)

	var popped []heartbeat.Heartbeat

	err = db.Update(func(tx *bolt.Tx) error {
		var popErr error

		popped, popErr = offline.NewQueue(tx).PopMany(10)

		return popErr
	})
	require.NoError(t, err)
	require.Len(t, popped, 3)

	byKey := map[string]heartbeat.Heartbeat{}
	for _, h := range popped {
		byKey[h.Entity+"|"+h.APIKey] = h
	}

	// Pinned copies for two destinations of the same heartbeat are both kept,
	// with their destination.
	assert.Equal(t, pinnedA, byKey[pinnedA.Entity+"|"+pinnedA.APIKey])
	assert.Equal(t, pinnedB, byKey[pinnedB.Entity+"|"+pinnedB.APIKey])

	// A globally routed heartbeat keeps today's behaviour: its destination is
	// derived again from the global configuration when it is synced.
	legacy := global
	legacy.APIKey = ""
	legacy.APIURL = ""
	assert.Equal(t, legacy, byKey[global.Entity+"|"])
}

func TestQueue_PinnedDestinationNotInRecordKey(t *testing.T) {
	db, cleanup := initDB(t)
	defer cleanup()

	pinned := destinationHeartbeat("https://a.example/api/v1", "00000000-0000-4000-8000-00000000000a", true)

	err := db.Update(func(tx *bolt.Tx) error {
		return offline.NewQueue(tx).PushMany([]heartbeat.Heartbeat{pinned})
	})
	require.NoError(t, err)

	err = db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("heartbeats")).ForEach(func(k, _ []byte) error {
			assert.NotContains(t, string(k), pinned.APIKey)
			assert.Contains(t, string(k), pinned.ID())

			return nil
		})
	})
	require.NoError(t, err)
}

func TestQueue_DeleteDuplicatesKeepsEachPinnedDestination(t *testing.T) {
	db, cleanup := initDB(t)
	defer cleanup()

	pinnedA := destinationHeartbeat("https://a.example/api/v1", "00000000-0000-4000-8000-00000000000a", true)
	pinnedB := destinationHeartbeat("https://b.example/api/v1", "00000000-0000-4000-8000-00000000000b", true)
	nearbyA := pinnedA
	nearbyA.Time++

	var deleted int

	err := db.Update(func(tx *bolt.Tx) error {
		q := offline.NewQueue(tx)
		if err := q.PushMany([]heartbeat.Heartbeat{pinnedA, pinnedB, nearbyA}); err != nil {
			return err
		}

		var dedupeErr error

		deleted, dedupeErr = q.DeleteDuplicates()

		return dedupeErr
	})
	require.NoError(t, err)

	assert.Equal(t, 1, deleted)
}

func TestQueue_ReadsRecordsWithoutDestination(t *testing.T) {
	db, cleanup := initDB(t)
	defer cleanup()

	insertHeartbeatRecord(t, db, "heartbeats", heartbeatRecord{
		ID:        "1592868367.219124-nil-file-undefined-unset-unset-/tmp/main.go-false",
		Heartbeat: `{"entity":"/tmp/main.go","type":"file","time":1592868367.219124,"user_agent":""}`,
	})

	var popped []heartbeat.Heartbeat

	err := db.Update(func(tx *bolt.Tx) error {
		var popErr error

		popped, popErr = offline.NewQueue(tx).PopMany(10)

		return popErr
	})
	require.NoError(t, err)
	require.Len(t, popped, 1)

	assert.False(t, popped[0].APIDestinationPinned)
	assert.Empty(t, popped[0].APIKey)
	assert.Empty(t, popped[0].APIURL)
}

func TestWithQueue_RequeuesOnlyFailedDestination(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// The heartbeat command splits a heartbeat into one copy per destination
	// before it reaches the queue.
	accepted := destinationHeartbeat("https://a.example/api/v1", "00000000-0000-4000-8000-00000000000a", false)
	rejected := destinationHeartbeat("https://b.example/api/v1", "00000000-0000-4000-8000-00000000000b", false)
	sendErr := errors.New("authentication failed")

	handle := offline.WithQueue(f.Name())(func(_ context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
		require.Len(t, hh, 2)

		return []heartbeat.Result{
			{Status: http.StatusCreated, Heartbeat: hh[0]},
			{Errors: []string{sendErr.Error()}, Heartbeat: hh[1]},
		}, sendErr
	})

	_, err = handle(t.Context(), []heartbeat.Heartbeat{accepted, rejected})
	require.ErrorIs(t, err, sendErr)

	stored, err := offline.ReadHeartbeats(t.Context(), f.Name(), 10)
	require.NoError(t, err)
	require.Len(t, stored, 1)

	// Routing is derived again when syncing, skipping the destination that
	// already accepted the heartbeat. The digest never exposes the API key.
	assert.Empty(t, stored[0].APIKey)
	assert.Equal(t,
		[]string{heartbeat.DestinationDigest(accepted.APIURL, accepted.APIKey)},
		stored[0].DeliveredDestinations,
	)
}

func TestQueue_DeliveredDestinationsStayOutOfRequestBody(t *testing.T) {
	h := destinationHeartbeat("https://a.example/api/v1", "00000000-0000-4000-8000-00000000000a", false)
	h.DeliveredDestinations = []string{"0123456789abcdef"}

	body, err := json.Marshal(h)
	require.NoError(t, err)

	assert.NotContains(t, string(body), "0123456789abcdef")
}
