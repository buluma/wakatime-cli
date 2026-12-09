package offline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mitchellh/go-homedir"
	"github.com/spf13/viper"
	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/ini"
	"github.com/wakatime/wakatime-cli/pkg/log"
	"github.com/wakatime/wakatime-cli/pkg/vipertools"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

const (
	// dbFilename is the default bolt db filename.
	dbFilename = "offline_heartbeats.bdb"
	// dbBucket is the standard bolt db bucket name.
	dbBucket = "heartbeats"
	// maxRequeueAttempts defines the maximum number of attempts to requeue heartbeats,
	// which could not successfully be sent to the WakaTime API.
	maxRequeueAttempts = 3
	// maxOpenAttempts limits how often openDB reopens a queue file that a
	// compaction replaced while it waited for the lock. Each reopen means a
	// compaction finished, and a compacted file does not qualify again until
	// another backlog drains, so this only stops a runaway loop.
	maxOpenAttempts = 100
	// PrintMaxDefault is the default maximum number of heartbeats to print.
	PrintMaxDefault = 10
	// RateLimitDefaultSeconds is the default seconds between sending heartbeats
	// to the API. If not enough time has passed, heartbeats are saved to the offline queue.
	RateLimitDefaultSeconds = 120
	// SendLimit is the maximum number of heartbeats, which will be sent at once
	// to the WakaTime API.
	SendLimit = 10
	// SyncMaxDefault is the default maximum number of heartbeats from the
	// offline queue, which will be synced upon sending heartbeats to the API.
	SyncMaxDefault = 1000
	// readDedupeWindowSeconds defines the max distance between two heartbeats
	// for the same entity to be considered duplicates during read cleanup.
	readDedupeWindowSeconds = 1
)

// WithQueue initializes and returns a heartbeat handle option, which can be
// used in a heartbeat processing pipeline for automatic handling of failures
// of heartbeat sending to the API. Upon inability to send due to missing or
// failing connection to API, failed sending or errors returned by API, the
// heartbeats will be temporarily stored in a DB and sending will be retried
// at next usages of the wakatime cli.
func WithQueue(filepath string) heartbeat.HandleOption {
	return func(next heartbeat.Handle) heartbeat.Handle {
		return func(ctx context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
			logger := log.Extract(ctx)
			// logger.Debugf("execute offline queue with file %s", filepath)

			if len(hh) == 0 {
				logger.Debugln("abort execution, as there are no heartbeats ready for sending")

				return nil, nil
			}

			results, err := next(ctx, hh)
			if err != nil {
				logger.Debugf("pushing undelivered heartbeat(s) to queue after error: %s", err)

				requeueErr := requeueAfterError(ctx, filepath, results, hh)
				if requeueErr != nil {
					return nil, fmt.Errorf(
						"failed to push heartbeats to queue: %w",
						requeueErr,
					)
				}

				return nil, ErrQueued{Err: err}
			}

			_, err = handleResults(ctx, filepath, results, hh)
			if err != nil {
				return nil, fmt.Errorf("failed to handle results: %w", err)
			}

			return results, nil
		}
	}
}

// QueueOnly is a heartbeat sender that stores heartbeats in the offline queue
// without trying to send them to the API. Unlike WithQueue, which reports the
// API error after requeuing, it returns nil only once the heartbeats are
// stored, so callers can tell a failed save from a successful one.
type QueueOnly struct {
	Filepath string
}

// SendHeartbeats stores heartbeats in the offline queue.
func (q QueueOnly) SendHeartbeats(ctx context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
	if len(hh) == 0 {
		return nil, nil
	}

	if err := pushHeartbeatsWithRetry(ctx, q.Filepath, hh); err != nil {
		return nil, fmt.Errorf("failed to push heartbeats to queue: %w", err)
	}

	return nil, nil
}

// QueueFilepath returns the path for offline queue db file. If
// the resource directory cannot be detected, it defaults to the
// current directory.
func QueueFilepath(ctx context.Context, v *viper.Viper) (string, error) {
	paramFile := vipertools.GetString(v, "offline-queue-file")
	if paramFile != "" {
		p, err := homedir.Expand(paramFile)
		if err != nil {
			return "", fmt.Errorf("failed expanding offline-queue-file param: %s", err)
		}

		return p, nil
	}

	folder, err := ini.WakaResourcesDir(ctx)
	if err != nil {
		return dbFilename, fmt.Errorf("failed getting resource directory, defaulting to current directory: %s", err)
	}

	return filepath.Join(folder, dbFilename), nil
}

// WithSync initializes and returns a heartbeat handle option, which
// can be used in a heartbeat processing pipeline to pop heartbeats
// from offline queue and send the heartbeats to WakaTime API.
func WithSync(filepath string, syncLimit int) heartbeat.HandleOption {
	return func(next heartbeat.Handle) heartbeat.Handle {
		return func(ctx context.Context, _ []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
			// logger.Debugf("execute offline sync with file %s", filepath)
			err := Sync(ctx, filepath, syncLimit)(next)
			if err != nil {
				return nil, fmt.Errorf("failed to sync offline heartbeats: %w", err)
			}

			return nil, nil
		}
	}
}

// Sync returns a function to send queued heartbeats to the WakaTime API.
func Sync(ctx context.Context, filepath string, syncLimit int) func(next heartbeat.Handle) error {
	return func(next heartbeat.Handle) error {
		var (
			alreadySent int
			run         int
		)

		logger := log.Extract(ctx)

		for {
			run++

			if alreadySent >= syncLimit {
				break
			}

			var num = SendLimit

			if alreadySent+SendLimit > syncLimit {
				num = syncLimit - alreadySent
				alreadySent += num
			}

			// Duplicates are removed once per sync. Later batches only pop what
			// the first cleanup already left.
			hh, err := popHeartbeats(ctx, filepath, num, run == 1)
			if err != nil {
				return fmt.Errorf("failed to fetch heartbeat from offline queue: %w", err)
			}

			if len(hh) == 0 {
				logger.Debugln("no queued heartbeats ready for sending")

				break
			}

			logger.Debugf("send %d heartbeats on sync run %d", len(hh), run)

			results, err := next(ctx, hh)
			if err != nil {
				requeueErr := requeueAfterError(ctx, filepath, results, hh)
				if requeueErr != nil {
					logger.Warnf("failed to push heartbeats to queue after api error: %s", requeueErr)
				}

				return err
			}

			stopSending, err := handleResults(ctx, filepath, results, hh)
			if err != nil {
				return fmt.Errorf("failed to handle heartbeats api results: %w", err)
			}

			if stopSending {
				break
			}

			alreadySent += len(hh)
		}

		// Compaction failure leaves a working, just larger, queue file.
		if err := compactIfMostlyFree(ctx, filepath); err != nil {
			logger.Warnf("failed to compact offline queue: %s", err)
		}

		return nil
	}
}

// requeueAfterError stores the heartbeats a failed send did not deliver. When
// the sender reported results for some destinations, only the heartbeats and
// destinations that did not accept them are stored.
func requeueAfterError(
	ctx context.Context,
	filepath string,
	results []heartbeat.Result,
	hh []heartbeat.Heartbeat,
) error {
	if len(results) == 0 {
		return pushHeartbeatsWithRetry(ctx, filepath, hh)
	}

	_, err := handleResults(ctx, filepath, results, hh)

	return err
}

func handleResults(
	ctx context.Context,
	filepath string,
	results []heartbeat.Result,
	hh []heartbeat.Heartbeat,
) (bool, error) {
	var (
		err         error
		stopSending bool
	)

	logger := log.Extract(ctx)

	if len(results) < len(hh) {
		logger.Warnf("expected %d results from api but received %d", len(hh), len(results))
	}

	// outcomes maps a heartbeat ID to whether each destination it was sent to
	// accepted it. One heartbeat can be sent to several destinations.
	outcomes := make(map[string]map[string]bool, len(results))

	for n, result := range results {
		h, ok := resultHeartbeat(result, hh, n)
		if !ok {
			stopSending = true

			break
		}

		accepted := true

		switch {
		case result.Status == http.StatusBadRequest:
			// The API will not take it, so it is not retried.
			serialized, jsonErr := json.Marshal(h)
			if jsonErr != nil {
				logger.Warnf(
					"failed to json marshal heartbeat: %s. heartbeat: %#v",
					jsonErr,
					h,
				)
			}

			logger.Debugf("heartbeat result status bad request: %s", string(serialized))
		case result.Status < http.StatusOK || result.Status > 299:
			accepted = false
			stopSending = true

			logger.Debugf("heartbeat %d has invalid status code %d: %s", n, result.Status, strings.Join(result.Errors, ", "))
		}

		id := h.ID()
		if outcomes[id] == nil {
			outcomes[id] = make(map[string]bool)
		}

		destination := heartbeat.DestinationDigest(h.APIURL, h.APIKey)

		// a failure for a destination outweighs an acceptance by the same one
		if previous, seen := outcomes[id][destination]; !seen || previous {
			outcomes[id][destination] = accepted
		}
	}

	requeue, missing := undeliveredHeartbeats(hh, outcomes)

	if missing > 0 {
		logger.Warnf("missing %d results from api.", missing)
	}

	if len(requeue) > 0 {
		logger.Debugf("pushing %d undelivered heartbeat(s) to queue", len(requeue))

		err = pushHeartbeatsWithRetry(ctx, filepath, requeue)
		if err != nil {
			logger.Warnf("failed to push undelivered heartbeats to queue: %s", err)
		}
	}

	return stopSending, err
}

func resultHeartbeat(result heartbeat.Result, hh []heartbeat.Heartbeat, n int) (heartbeat.Heartbeat, bool) {
	if result.Heartbeat.Entity != "" || result.Heartbeat.Time != 0 {
		return result.Heartbeat, true
	}

	if n >= len(hh) {
		return heartbeat.Heartbeat{}, false
	}

	return hh[n], true
}

// undeliveredHeartbeats returns the heartbeats that still have a destination
// to reach, and how many had no result at all. A heartbeat carrying its
// destination is undelivered unless that destination accepted it. A heartbeat
// whose destinations are derived later is undelivered unless every destination
// accepted it, and records the ones that did so a retry skips them.
func undeliveredHeartbeats(
	hh []heartbeat.Heartbeat,
	outcomes map[string]map[string]bool,
) ([]heartbeat.Heartbeat, int) {
	var (
		undelivered []heartbeat.Heartbeat
		missing     int
	)

	for _, h := range hh {
		byDestination := outcomes[h.ID()]

		if len(byDestination) == 0 {
			missing++

			undelivered = append(undelivered, h)

			continue
		}

		if h.APIURL != "" || h.APIKey != "" {
			if byDestination[heartbeat.DestinationDigest(h.APIURL, h.APIKey)] {
				continue
			}
		} else if allAccepted(byDestination) {
			continue
		}

		if !h.APIDestinationPinned {
			h.DeliveredDestinations = deliveredDestinations(h.DeliveredDestinations, byDestination)
		}

		undelivered = append(undelivered, h)
	}

	return undelivered, missing
}

func allAccepted(byDestination map[string]bool) bool {
	for _, accepted := range byDestination {
		if !accepted {
			return false
		}
	}

	return true
}

func deliveredDestinations(delivered []string, byDestination map[string]bool) []string {
	merged := slices.Clone(delivered)

	for destination, accepted := range byDestination {
		if accepted && !slices.Contains(merged, destination) {
			merged = append(merged, destination)
		}
	}

	slices.Sort(merged)

	return merged
}

func popHeartbeats(
	ctx context.Context,
	filepath string,
	limit int,
	deleteDuplicates bool,
) (queued []heartbeat.Heartbeat, err error) {
	defer func() {
		recoverDBPanic(filepath, &err, recover())
	}()

	db, close, err := openDB(ctx, filepath)
	if err != nil {
		return nil, err
	}

	defer close()

	logger := log.Extract(ctx)

	tx, err := db.Begin(true)
	if err != nil {
		return nil, fmt.Errorf("failed to start db transaction: %w", err)
	}

	defer func() {
		if tx == nil {
			return
		}

		if err := tx.Rollback(); err != nil {
			logger.Errorf("failed to rollback transaction: %s", err)
		}
	}()

	queue := NewQueue(tx)

	if deleteDuplicates {
		_, err = queue.DeleteDuplicates()
		if err != nil {
			logger.Errorf("failed to delete duplicate offline heartbeats: %s", err)

			return nil, err
		}
	}

	queued, err = queue.PopMany(limit)
	if err != nil {
		return nil, fmt.Errorf("failed to pop heartbeat(s) from queue: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit db transaction: %w", err)
	}

	tx = nil

	return queued, nil
}

func pushHeartbeatsWithRetry(ctx context.Context, filepath string, hh []heartbeat.Heartbeat) error {
	var (
		count int
		err   error
	)

	logger := log.Extract(ctx)

	for {
		if count >= maxRequeueAttempts {
			serialized, jsonErr := json.Marshal(hh)
			if jsonErr != nil {
				logger.Warnf("failed to json marshal heartbeats: %s. heartbeats: %#v", jsonErr, hh)
			}

			return fmt.Errorf(
				"abort requeuing after %d unsuccessful attempts: %s. heartbeats: %s",
				count,
				err,
				string(serialized),
			)
		}

		err = pushHeartbeats(ctx, filepath, hh)
		if err != nil {
			count++

			var erropen ErrOpenDB
			if errors.As(err, &erropen) && erropen.Reset {
				logger.Warnf("offline db was reset after corruption: %s", erropen)

				continue
			}

			sleepSeconds := math.Pow(2, float64(count))

			time.Sleep(time.Duration(sleepSeconds) * time.Second)

			continue
		}

		break
	}

	return nil
}

func pushHeartbeats(ctx context.Context, filepath string, hh []heartbeat.Heartbeat) (err error) {
	defer func() {
		recoverDBPanic(filepath, &err, recover())
	}()

	db, close, err := openDB(ctx, filepath)
	if err != nil {
		return err
	}

	defer close()

	logger := log.Extract(ctx)

	tx, err := db.Begin(true)
	if err != nil {
		return fmt.Errorf("failed to start db transaction: %w", err)
	}

	defer func() {
		if tx == nil {
			return
		}

		if err := tx.Rollback(); err != nil {
			logger.Errorf("failed to rollback transaction: %s", err)
		}
	}()

	queue := NewQueue(tx)

	err = queue.PushMany(hh)
	if err != nil {
		return fmt.Errorf("failed to push heartbeat(s) to queue: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit db transaction: %w", err)
	}

	tx = nil

	return nil
}

// CountHeartbeats returns the total number of heartbeats in the offline db.
func CountHeartbeats(ctx context.Context, filepath string) (count int, err error) {
	defer func() {
		recoverDBPanic(filepath, &err, recover())
	}()

	db, close, err := openDB(ctx, filepath)
	if err != nil {
		return 0, err
	}

	defer close()

	tx, err := db.Begin(true)
	if err != nil {
		return 0, fmt.Errorf("failed to start db transaction: %w", err)
	}

	logger := log.Extract(ctx)

	defer func() {
		err := tx.Rollback()
		if err != nil {
			logger.Errorf("failed to rollback transaction: %s", err)
		}
	}()

	queue := NewQueue(tx)

	count, err = queue.Count()
	if err != nil {
		return 0, fmt.Errorf("failed to count heartbeats: %w", err)
	}

	return count, nil
}

// ReadHeartbeats reads the informed heartbeats in the offline db.
func ReadHeartbeats(ctx context.Context, filepath string, limit int) (hh []heartbeat.Heartbeat, err error) {
	defer func() {
		recoverDBPanic(filepath, &err, recover())
	}()

	db, close, err := openDB(ctx, filepath)
	if err != nil {
		return nil, err
	}

	defer close()

	tx, err := db.Begin(true)
	if err != nil {
		return nil, fmt.Errorf("failed to start db transaction: %w", err)
	}

	queue := NewQueue(tx)
	logger := log.Extract(ctx)

	defer func() {
		if tx == nil {
			return
		}

		if err := tx.Rollback(); err != nil {
			logger.Warnf("failed to rollback transaction: %s", err)
		}
	}()

	hh, err = queue.ReadMany(limit)
	if err != nil {
		logger.Errorf("failed to read offline heartbeats: %s", err)

		return nil, err
	}

	return hh, nil
}

func recoverDBPanic(dbFilepath string, err *error, recovered any) {
	if recovered != nil {
		*err = resetCorruptDBError(dbFilepath, fmt.Errorf("panicked: %v", recovered))
	}
}

// openDB opens a connection to the offline db.
// It returns the pointer to bolt.DB, a function to close the connection and an error.
// Although named parameters should be avoided, this func uses them to access inside the deferred function and set an error.
func openDB(ctx context.Context, filepath string) (db *bolt.DB, _ func(), err error) {
	defer func() {
		if r := recover(); r != nil {
			err = resetCorruptDBError(filepath, fmt.Errorf("panicked: %v", r))
		}
	}()

	logger := log.Extract(ctx)

	for attempt := 1; ; attempt++ {
		var opened *os.File

		// The queue can hold API keys pinned by project-level .wakatime files, so
		// like the config file it is readable by its owner only.
		db, err = bolt.Open(filepath, 0600, &bolt.Options{
			Timeout: 30 * time.Second,
			OpenFile: func(name string, flag int, perm os.FileMode) (*os.File, error) {
				f, err := os.OpenFile(name, flag, perm) // nolint:gosec
				opened = f

				return f, err
			},
		})
		if err != nil {
			if isCorruptDBError(err) {
				return nil, nil, resetCorruptDBError(filepath, fmt.Errorf("failed to open db file: %w", err))
			}

			return nil, nil, fmt.Errorf("failed to open db file: %w", err)
		}

		// A compaction may have replaced the file while this process waited for
		// its lock; writes to the old file would be lost.
		if openedFileIsPath(opened, filepath) {
			break
		}

		if err := db.Close(); err != nil {
			logger.Debugf("failed to close replaced db file: %s", err)
		}

		if attempt == maxOpenAttempts {
			return nil, nil, fmt.Errorf("failed to open db file: replaced %d times while waiting for its lock", attempt)
		}
	}

	// bolt.Open only applies the mode to a new file; tighten older queues too.
	if err := os.Chmod(filepath, 0600); err != nil {
		logger.Debugf("failed to restrict db file permissions: %s", err)
	}

	return db, func() {
		// recover from panic when closing db
		defer func() {
			if r := recover(); r != nil {
				logger.Warnf("panicked: failed to close db file: %v", r)
			}
		}()

		if err := db.Close(); err != nil {
			logger.Debugf("failed to close db file: %s", err)
		}
	}, err
}

func isCorruptDBError(err error) bool {
	return errors.Is(err, bolterrors.ErrInvalid) ||
		errors.Is(err, bolterrors.ErrVersionMismatch) ||
		errors.Is(err, bolterrors.ErrChecksum)
}

func resetCorruptDBError(dbFilepath string, cause error) ErrOpenDB {
	backupFilepath, err := resetCorruptDB(dbFilepath)
	if err != nil {
		return ErrOpenDB{Err: fmt.Errorf("%w; failed to move corrupt db file: %v", cause, err)}
	}

	if backupFilepath == "" {
		return ErrOpenDB{Err: fmt.Errorf("%w; corrupt db file already removed", cause), Reset: true}
	}

	return ErrOpenDB{
		Err:            fmt.Errorf("%w; moved corrupt db file to %q", cause, backupFilepath),
		BackupFilepath: backupFilepath,
		Reset:          true,
	}
}

func resetCorruptDB(dbFilepath string) (string, error) {
	backupFilepath := fmt.Sprintf(
		"%s.corrupt.%s",
		dbFilepath,
		time.Now().UTC().Format("20060102T150405.000000000Z"),
	)

	err := os.Rename(dbFilepath, backupFilepath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", err
	}

	return backupFilepath, nil
}

// Queue is a db client to temporarily store heartbeats in bolt db, in case heartbeat
// sending to wakatime api is not possible. Transaction handling is left to the user
// via the passed in transaction.
type Queue struct {
	Bucket string
	tx     *bolt.Tx
}

// NewQueue creates a new instance of Queue.
func NewQueue(tx *bolt.Tx) *Queue {
	return &Queue{
		Bucket: dbBucket,
		tx:     tx,
	}
}

// Count returns the total number of heartbeats in the offline db.
func (q *Queue) Count() (int, error) {
	b, err := q.tx.CreateBucketIfNotExists([]byte(q.Bucket))
	if err != nil {
		return 0, fmt.Errorf("failed to create/load bucket: %w", err)
	}

	return b.Stats().KeyN, nil
}

// PopMany retrieves and deletes up to limit heartbeats from db, newest first.
func (q *Queue) PopMany(limit int) ([]heartbeat.Heartbeat, error) {
	b, err := q.tx.CreateBucketIfNotExists([]byte(q.Bucket))
	if err != nil {
		return nil, fmt.Errorf("failed to create/load bucket: %w", err)
	}

	var (
		heartbeats []heartbeat.Heartbeat
		ids        []string
	)

	// load values
	c := b.Cursor()

	// Heartbeat ids are prefixed with their timestamp, so reverse key order is
	// descending heartbeat timestamp order.
	for key, value := c.Last(); key != nil; key, value = c.Prev() {
		if len(heartbeats) >= limit {
			break
		}

		h, err := decodeQueuedHeartbeat(value)
		if err != nil {
			return nil, fmt.Errorf("failed to json unmarshal heartbeat data: %w", err)
		}

		heartbeats = append(heartbeats, h)
		ids = append(ids, string(key))
	}

	for _, id := range ids {
		if err := b.Delete([]byte(id)); err != nil {
			return nil, fmt.Errorf("failed to delete key %q: %w", id, err)
		}
	}

	return heartbeats, nil
}

// PushMany stores the provided heartbeats in the db.
func (q *Queue) PushMany(hh []heartbeat.Heartbeat) error {
	b, err := q.tx.CreateBucketIfNotExists([]byte(q.Bucket))
	if err != nil {
		return fmt.Errorf("failed to create/load bucket: %w", err)
	}

	for _, h := range hh {
		data, err := encodeQueuedHeartbeat(h)
		if err != nil {
			return fmt.Errorf("failed to json marshal heartbeat: %w", err)
		}

		id := h.ID() + queuedDestinationSuffix(h)

		err = b.Put([]byte(id), data)
		if err != nil {
			return fmt.Errorf("failed to store heartbeat with id %q: %w", id, err)
		}
	}

	return nil
}

// ReadMany reads heartbeats from db without deleting them.
func (q *Queue) ReadMany(limit int) ([]heartbeat.Heartbeat, error) {
	b, err := q.tx.CreateBucketIfNotExists([]byte(q.Bucket))
	if err != nil {
		return nil, fmt.Errorf("failed to create/load bucket: %w", err)
	}

	var heartbeats = make([]heartbeat.Heartbeat, 0)

	// load values
	c := b.Cursor()

	for key, value := c.First(); key != nil; key, value = c.Next() {
		if len(heartbeats) >= limit {
			break
		}

		h, err := decodeQueuedHeartbeat(value)
		if err != nil {
			return nil, fmt.Errorf("failed to json unmarshal heartbeat data: %w", err)
		}

		heartbeats = append(heartbeats, h)
	}

	return heartbeats, nil
}

// DeleteDuplicates cleanups and deletes duplicate heartbeats from the offline db.
func (q *Queue) DeleteDuplicates() (int, error) {
	b, err := q.tx.CreateBucketIfNotExists([]byte(q.Bucket))
	if err != nil {
		return 0, fmt.Errorf("failed to create/load bucket: %w", err)
	}

	// kept holds the times kept so far for each dedupe identity, sorted, so a
	// heartbeat is compared only with its nearest kept neighbours instead of
	// every kept time. Record keys start with the time, so times usually
	// arrive in order and are appended.
	kept := make(map[string][]float64)
	deleted := 0

	c := b.Cursor()
	for key, value := c.First(); key != nil; key, value = c.Next() {
		h, err := decodeQueuedHeartbeat(value)
		if err != nil {
			return 0, fmt.Errorf("failed to json unmarshal heartbeat data: %w", err)
		}

		dedupeKey, window := dedupeIdentity(h)
		times := kept[dedupeKey]

		// times[i] is the nearest kept time at or after h.Time, and
		// times[i-1] the nearest before it.
		i, _ := slices.BinarySearch(times, h.Time)

		isDuplicate := (i < len(times) && times[i]-h.Time <= window) ||
			(i > 0 && h.Time-times[i-1] <= window)

		if isDuplicate {
			if err := c.Delete(); err != nil {
				return 0, fmt.Errorf("failed to delete duplicate heartbeat with key %q: %w", string(key), err)
			}

			deleted++

			continue
		}

		kept[dedupeKey] = slices.Insert(times, i, h.Time)
	}

	return deleted, nil
}

// dedupeIdentity returns the key heartbeats are compared under when deleting
// duplicates, and how far apart in seconds two of them may be to count as one.
// Nearby heartbeats for an entity are duplicates, but AI events each carry a
// usage delta for their session, so only the same event queued twice is.
func dedupeIdentity(h heartbeat.Heartbeat) (string, float64) {
	key := h.Entity + queuedDestinationSuffix(h)

	if h.AISession == "" {
		return key, readDedupeWindowSeconds
	}

	lines := "nil"
	if h.AILineChanges != nil {
		lines = strconv.Itoa(*h.AILineChanges)
	}

	return strings.Join([]string{
		key,
		"ai",
		h.AISession,
		h.EntityType.String(),
		h.Category,
		strconv.FormatInt(h.AIInputTokens, 10),
		strconv.FormatInt(h.AICachedInputTokens, 10),
		strconv.FormatInt(h.AICacheWriteTokens, 10),
		strconv.FormatInt(h.AIOutputTokens, 10),
		strconv.Itoa(h.AIPromptLength),
		lines,
	}, "\x00"), 0
}

// queuedHeartbeat is the stored form of a queued heartbeat. Heartbeat leaves
// its API key and URL out of JSON so they are never sent in a request body;
// the queue keeps them only for a destination pinned by a project-level
// .wakatime file, which the global configuration used when syncing cannot
// derive again. Records without them are routed as before, from the global
// configuration at sync time.
type queuedHeartbeat struct {
	heartbeat.Heartbeat

	QueuedAPIKey string `json:"wakatime_cli_queued_api_key,omitempty"`
	QueuedAPIURL string `json:"wakatime_cli_queued_api_url,omitempty"`
	// QueuedDelivered lists digests of destinations that accepted the
	// heartbeat before it was queued again, so syncing skips them.
	QueuedDelivered []string `json:"wakatime_cli_delivered_destinations,omitempty"`
}

func encodeQueuedHeartbeat(h heartbeat.Heartbeat) ([]byte, error) {
	queued := queuedHeartbeat{Heartbeat: h, QueuedDelivered: h.DeliveredDestinations}

	if h.APIDestinationPinned {
		queued.QueuedAPIKey = h.APIKey
		queued.QueuedAPIURL = h.APIURL
	}

	return json.Marshal(queued)
}

func decodeQueuedHeartbeat(data []byte) (heartbeat.Heartbeat, error) {
	var queued queuedHeartbeat

	if err := json.Unmarshal(data, &queued); err != nil {
		return heartbeat.Heartbeat{}, err
	}

	h := queued.Heartbeat
	h.DeliveredDestinations = queued.QueuedDelivered

	if queued.QueuedAPIKey != "" {
		h.APIKey = queued.QueuedAPIKey
		h.APIURL = queued.QueuedAPIURL
		h.APIDestinationPinned = true
	}

	return h, nil
}

// queuedDestinationSuffix keeps copies of one heartbeat for different pinned
// destinations apart in the queue. It is a digest so the API key never
// appears in record keys or logs.
func queuedDestinationSuffix(h heartbeat.Heartbeat) string {
	if !h.APIDestinationPinned {
		return ""
	}

	return "-" + heartbeat.DestinationDigest(h.APIURL, h.APIKey)
}
