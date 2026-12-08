# Retiring the legacy offline queue

Since upstream commit `22d43b6` (July 2024) the CLI writes offline heartbeats only to `$WAKATIME_HOME/.wakatime/offline_heartbeats.bdb`. The old queue, `$WAKATIME_HOME/.wakatime.bdb` (`offline.QueueFilepathLegacy`, overridable with the hidden `--offline-queue-file-legacy`), is only read: every offline sync (`cmd/offlinesync`) first sends heartbeats from it (all of them, or at most the `--sync-offline-activity` count when that is set) and deletes it once a sync leaves it empty (WAKA-67). Nothing writes to it any more, so a legacy file only remains for a user who had heartbeats queued before upgrading and has not synced enough since.

## What removal means

Removing the legacy path deletes `pkg/offline/legacy.go`, `syncOfflineActivityLegacy` in `cmd/offlinesync`, the `offline-queue-file-legacy` flag, and the legacy fixtures and integration tests (`main_test.go` passes `--offline-queue-file-legacy`). It must not delete or rewrite a legacy file a user still has: the CLI simply stops reading it.

## Criteria

Remove the legacy path only when all of these hold:

1. **Compatibility window.** At least 24 months since the new queue shipped (met from July 2026). Every CLI release since then drains the legacy file on sync, so a user who has synced with an updated CLI no longer has it.
2. **One warning release.** A release has shipped that logs a warning (not a debug line) whenever a legacy file is found, naming the file and the recovery command below, and has been in use for at least one release cycle without anyone reporting the warning.
3. **No legacy file on our machines.** The machines that run this fork have no legacy file (checked on the Mac on 2026-12-08: `~/.wakatime.bdb` does not exist).
4. **Recovery documented.** The recovery below is in `USAGE.md` or the release notes of the removing release.
5. **Drain behaviour unchanged until then.** The limited-drain behaviour from WAKA-67 (send at most the `--sync-offline-activity` count per sync, keep the file until it is empty) stays covered by its tests until the code is removed.

## Recovery after removal

The legacy file uses the same bucket and record format as the current queue, and the legacy drain reuses the current queue reader (`offline.WithSync`). A user who still has a legacy file after removal can send it with the current CLI by pointing the queue at it for one sync, repeated until it is empty:

```sh
wakatime-cli --sync-offline-activity 1000 --offline-queue-file ~/.wakatime.bdb
```

When `wakatime-cli --offline-count --offline-queue-file ~/.wakatime.bdb` prints 0, delete the file. Checked on 2026-12-08 against a local test server: a queued heartbeat was sent and the file left empty.
