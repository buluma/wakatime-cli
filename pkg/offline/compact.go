package offline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/wakatime/wakatime-cli/pkg/log"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

const (
	// compactMinFileSize is the queue file size below which compaction is not
	// worth the rewrite.
	compactMinFileSize = 4 * 1024 * 1024
	// compactLockTimeout is how long compaction waits for the queue lock. Another
	// process using the queue means compaction can wait for a later sync.
	compactLockTimeout = 100 * time.Millisecond
	// compactTxMaxSize limits how much data one compaction transaction copies.
	compactTxMaxSize = 1024 * 1024
	// compactTempSuffix marks the temporary file a compaction writes into.
	compactTempSuffix = ".compact-"
)

// compactIfMostlyFree rewrites the queue file when more than half of a file of
// at least compactMinFileSize is free pages. bbolt reuses freed pages but never
// shrinks its file, so a queue that once held a large backlog keeps its peak
// size after sync drains it.
func compactIfMostlyFree(ctx context.Context, fp string) error {
	_, err := compactQueue(ctx, fp, func(size, free int64) bool {
		return size >= compactMinFileSize && free*2 > size
	})

	return err
}

// compactQueue copies the queue into a new file and renames it over the old
// one while holding the old file's lock, so no other process writes to the old
// file after the copy. Processes that opened the old file before the rename
// notice the swap in openDB and open the new file instead. It returns whether
// the file was replaced; a queue in use by another process is left alone.
func compactQueue(ctx context.Context, fp string, shouldCompact func(size, free int64) bool) (bool, error) {
	// Windows does not allow renaming over a file that is open, and the swap
	// is only safe while the old file is open and locked.
	if runtime.GOOS == "windows" {
		return false, nil
	}

	info, err := os.Stat(fp)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to stat db file: %w", err)
	}

	// Skip opening the db when even an all-free file would not qualify.
	if !shouldCompact(info.Size(), info.Size()) {
		return false, nil
	}

	var opened *os.File

	src, err := bolt.Open(fp, 0600, &bolt.Options{
		Timeout: compactLockTimeout,
		OpenFile: func(name string, flag int, perm os.FileMode) (*os.File, error) {
			f, err := os.OpenFile(name, flag, perm) // nolint:gosec
			opened = f

			return f, err
		},
	})
	if errors.Is(err, bolterrors.ErrTimeout) {
		log.Extract(ctx).Debugf("skip offline queue compaction, db is in use: %s", fp)

		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to open db file: %w", err)
	}

	defer func() {
		if err := src.Close(); err != nil {
			log.Extract(ctx).Debugf("failed to close db file: %s", err)
		}
	}()

	// Another process may have compacted the queue while this one waited for
	// the lock; the file it holds is then no longer the queue.
	if !openedFileIsPath(opened, fp) {
		return false, nil
	}

	info, err = opened.Stat()
	if err != nil {
		return false, fmt.Errorf("failed to stat db file: %w", err)
	}

	free := int64(src.Stats().FreePageN) * int64(src.Info().PageSize)
	if !shouldCompact(info.Size(), free) {
		return false, nil
	}

	// Only the process holding the lock compacts, so any temporary file left
	// now was abandoned by a process that stopped partway.
	removeCompactTempFiles(ctx, fp)

	if err := compactInto(ctx, src, fp); err != nil {
		return false, err
	}

	log.Extract(ctx).Debugf("compacted offline queue %s from %d bytes", fp, info.Size())

	return true, nil
}

func compactInto(ctx context.Context, src *bolt.DB, fp string) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(fp), filepath.Base(fp)+compactTempSuffix+"*")
	if err != nil {
		return fmt.Errorf("failed to create compaction file: %w", err)
	}

	tmpPath := tmp.Name()

	defer func() {
		if err == nil {
			return
		}

		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			log.Extract(ctx).Debugf("failed to remove compaction file: %s", rmErr)
		}
	}()

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close compaction file: %w", err)
	}

	dst, err := bolt.Open(tmpPath, 0600, &bolt.Options{Timeout: compactLockTimeout})
	if err != nil {
		return fmt.Errorf("failed to open compaction file: %w", err)
	}

	if err := bolt.Compact(dst, src, compactTxMaxSize); err != nil {
		_ = dst.Close()

		return fmt.Errorf("failed to compact db: %w", err)
	}

	if err := sameQueueCount(src, dst); err != nil {
		_ = dst.Close()

		return err
	}

	if err := dst.Close(); err != nil {
		return fmt.Errorf("failed to close compaction file: %w", err)
	}

	// The queue can hold API keys pinned by project-level .wakatime files.
	if err := os.Chmod(tmpPath, 0600); err != nil {
		return fmt.Errorf("failed to restrict compaction file permissions: %w", err)
	}

	if err := os.Rename(tmpPath, fp); err != nil {
		return fmt.Errorf("failed to replace db file: %w", err)
	}

	syncDir(ctx, filepath.Dir(fp))

	return nil
}

func sameQueueCount(src, dst *bolt.DB) error {
	count := func(db *bolt.DB) (int, error) {
		n := 0
		err := db.View(func(tx *bolt.Tx) error {
			if b := tx.Bucket([]byte(dbBucket)); b != nil {
				n = b.Stats().KeyN
			}

			return nil
		})

		return n, err
	}

	want, err := count(src)
	if err != nil {
		return fmt.Errorf("failed to count queued heartbeats: %w", err)
	}

	got, err := count(dst)
	if err != nil {
		return fmt.Errorf("failed to count compacted heartbeats: %w", err)
	}

	if got != want {
		return fmt.Errorf("compacted db holds %d heartbeats, want %d", got, want)
	}

	return nil
}

// openedFileIsPath reports whether f is still the file at fp, and not one
// that a compaction has since replaced.
func openedFileIsPath(f *os.File, fp string) bool {
	if f == nil {
		return true
	}

	openedInfo, err := f.Stat()
	if err != nil {
		return true
	}

	pathInfo, err := os.Stat(fp)
	if err != nil {
		return true
	}

	return os.SameFile(openedInfo, pathInfo)
}

func removeCompactTempFiles(ctx context.Context, fp string) {
	matches, err := filepath.Glob(fp + compactTempSuffix + "*")
	if err != nil {
		return
	}

	for _, match := range matches {
		if err := os.Remove(match); err != nil {
			log.Extract(ctx).Debugf("failed to remove stale compaction file: %s", err)
		}
	}
}

// syncDir makes the rename durable; failure only risks the old file coming
// back after a crash, which still holds every heartbeat.
func syncDir(ctx context.Context, dir string) {
	d, err := os.Open(dir) // nolint:gosec
	if err != nil {
		return
	}

	defer d.Close() // nolint:errcheck,gosec

	if err := d.Sync(); err != nil {
		log.Extract(ctx).Debugf("failed to sync db directory: %s", err)
	}
}
