package offline

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wakatime/wakatime-cli/pkg/heartbeat"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestCompactIfMostlyFree_GrewAndDrainedQueueShrinks(t *testing.T) {
	skipCompactOnWindows(t)

	ctx := t.Context()
	fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

	hh := compactTestHeartbeats(12000)
	require.NoError(t, pushHeartbeats(ctx, fp, hh))
	drainQueue(t, fp, len(hh)-3)

	before := statFile(t, fp)
	require.Greater(t, before.Size(), int64(compactMinFileSize))

	require.NoError(t, compactIfMostlyFree(ctx, fp))

	after := statFile(t, fp)
	assert.Less(t, after.Size(), before.Size()/4)
	assert.Equal(t, os.FileMode(0600), after.Mode().Perm())

	remaining, err := ReadHeartbeats(ctx, fp, 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, hh[:3], remaining)

	assertNoCompactTempFiles(t, fp)
}

func TestSync_CompactsDrainedQueue(t *testing.T) {
	skipCompactOnWindows(t)

	ctx := t.Context()
	fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

	hh := compactTestHeartbeats(12000)
	require.NoError(t, pushHeartbeats(ctx, fp, hh))
	drainQueue(t, fp, len(hh)-20)

	before := statFile(t, fp)

	err := Sync(ctx, fp, 1000)(func(_ context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
		results := make([]heartbeat.Result, len(hh))
		for i := range hh {
			results[i] = heartbeat.Result{Status: http.StatusCreated}
		}

		return results, nil
	})
	require.NoError(t, err)

	count, err := CountHeartbeats(ctx, fp)
	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Less(t, statFile(t, fp).Size(), before.Size()/4)
}

func TestCompactIfMostlyFree_LeavesQueueAlone(t *testing.T) {
	skipCompactOnWindows(t)

	tests := map[string]struct {
		Push    int
		Drained int
	}{
		"full queue": {Push: 12000, Drained: 0},
		"small file": {Push: 300, Drained: 297},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

			require.NoError(t, pushHeartbeats(ctx, fp, compactTestHeartbeats(test.Push)))
			drainQueue(t, fp, test.Drained)

			before := statFile(t, fp)

			require.NoError(t, compactIfMostlyFree(ctx, fp))

			after := statFile(t, fp)
			assert.True(t, os.SameFile(before, after), "queue file was replaced")
			assert.Equal(t, before.Size(), after.Size())

			count, err := CountHeartbeats(ctx, fp)
			require.NoError(t, err)
			assert.Equal(t, test.Push-test.Drained, count)
		})
	}
}

func TestCompactIfMostlyFree_MissingQueue(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

	require.NoError(t, compactIfMostlyFree(t.Context(), fp))

	_, err := os.Stat(fp)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCompactIfMostlyFree_SkipsQueueInUse(t *testing.T) {
	skipCompactOnWindows(t)

	ctx := t.Context()
	fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

	hh := compactTestHeartbeats(12000)
	require.NoError(t, pushHeartbeats(ctx, fp, hh))
	drainQueue(t, fp, len(hh)-3)

	before := statFile(t, fp)

	db, err := bolt.Open(fp, 0600, nil)
	require.NoError(t, err)

	defer db.Close()

	start := time.Now()

	require.NoError(t, compactIfMostlyFree(ctx, fp))

	assert.Less(t, time.Since(start), 5*time.Second)
	assert.True(t, os.SameFile(before, statFile(t, fp)), "queue file was replaced while in use")
	assertNoCompactTempFiles(t, fp)
}

func TestCompactIfMostlyFree_RemovesStaleTempFiles(t *testing.T) {
	skipCompactOnWindows(t)

	ctx := t.Context()
	fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

	hh := compactTestHeartbeats(12000)
	require.NoError(t, pushHeartbeats(ctx, fp, hh))
	drainQueue(t, fp, len(hh)-3)

	// Left behind by a process that stopped partway through compacting.
	require.NoError(t, os.WriteFile(fp+".compact-123", []byte("partial"), 0600))

	require.NoError(t, compactIfMostlyFree(ctx, fp))

	assertNoCompactTempFiles(t, fp)

	count, err := CountHeartbeats(ctx, fp)
	require.NoError(t, err)
	assert.Equal(t, 3, count)
}

// A writer that opened the queue before a compaction swapped the file must not
// write into the replaced file, or its heartbeats are lost.
func TestCompactQueue_ConcurrentWritersLoseNothing(t *testing.T) {
	skipCompactOnWindows(t)

	ctx := t.Context()
	fp := filepath.Join(t.TempDir(), "offline_heartbeats.bdb")

	require.NoError(t, pushHeartbeats(ctx, fp, compactTestHeartbeats(1)))

	const writers, pushes = 4, 50

	var wg sync.WaitGroup

	for w := range writers {
		wg.Go(func() {
			for i := range pushes {
				h := heartbeat.Heartbeat{
					Entity:     fmt.Sprintf("/tmp/writer-%d-%d.go", w, i),
					EntityType: heartbeat.FileType,
					Time:       float64(1_700_000_000 + w*pushes + i),
				}

				assert.NoError(t, pushHeartbeats(ctx, fp, []heartbeat.Heartbeat{h}))
			}
		})
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	compactions := 0

	for {
		select {
		case <-done:
			count, err := CountHeartbeats(ctx, fp)
			require.NoError(t, err)
			assert.Equal(t, 1+writers*pushes, count, "after %d compactions", compactions)
			assert.Positive(t, compactions)

			return
		default:
			compacted, err := compactQueue(ctx, fp, func(int64, int64) bool { return true })
			require.NoError(t, err)

			if compacted {
				compactions++
			}

			// Real compactions happen at most once per sync. Back-to-back swaps
			// would starve writers, which poll a held lock every 50 ms in bbolt.
			time.Sleep(60 * time.Millisecond)
		}
	}
}

func TestOpenedFileIsPath(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "offline_heartbeats.bdb")

	require.NoError(t, os.WriteFile(fp, []byte("old"), 0600))

	f, err := os.Open(fp) // nolint:gosec
	require.NoError(t, err)

	defer f.Close()

	assert.True(t, openedFileIsPath(f, fp))

	if runtime.GOOS == "windows" {
		return
	}

	replacement := filepath.Join(dir, "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte("new"), 0600))
	require.NoError(t, os.Rename(replacement, fp))

	assert.False(t, openedFileIsPath(f, fp))
}

func skipCompactOnWindows(t *testing.T) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("queue compaction is disabled on Windows")
	}
}

func compactTestHeartbeats(n int) []heartbeat.Heartbeat {
	padding := strings.Repeat("x", 600)
	hh := make([]heartbeat.Heartbeat, n)

	for i := range hh {
		hh[i] = heartbeat.Heartbeat{
			Category:   heartbeat.CodingCategory.String(),
			Entity:     fmt.Sprintf("/tmp/%s/%06d.go", padding, i),
			EntityType: heartbeat.FileType,
			Time:       float64(1_600_000_000 + i),
			UserAgent:  "wakatime/13.0.6",
		}
	}

	return hh
}

// drainQueue deletes the n newest heartbeats, as sync does when it sends them.
func drainQueue(t *testing.T, fp string, n int) {
	t.Helper()

	if n == 0 {
		return
	}

	db, closeDB, err := openDB(context.Background(), fp)
	require.NoError(t, err)

	defer closeDB()

	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		hh, err := NewQueue(tx).PopMany(n)
		require.Len(t, hh, n)

		return err
	}))
}

func statFile(t *testing.T, fp string) os.FileInfo {
	t.Helper()

	info, err := os.Stat(fp)
	require.NoError(t, err)

	return info
}

func assertNoCompactTempFiles(t *testing.T, fp string) {
	t.Helper()

	matches, err := filepath.Glob(fp + ".compact-*")
	require.NoError(t, err)
	assert.Empty(t, matches)
}
