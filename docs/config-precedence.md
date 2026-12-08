# Configuration precedence for heartbeat send and offline save

Status: proposal (WAKA-32). Describes behaviour as of `develop` at `fd86c53`. No production code was changed; the behaviour described here is pinned by `cmd/heartbeat/config_precedence_internal_test.go`.

## Sources of configuration

All configuration ends up in one `*viper.Viper` per command invocation:

| Source | How it reaches viper | Viper layer |
| --- | --- | --- |
| CLI flags | `v.BindPFlags(flags)` (`cmd/root.go:327`) | pflag layer; `IsSet` is true only when the flag was passed |
| `~/.wakatime.cfg` (or `$WAKATIME_HOME`/XDG path), `import_cfg`, internal cfg | `parseConfigFiles` → `ini.ReadInConfig` → `v.MergeInConfig` (`cmd/run.go:193-231`, `pkg/ini/ini.go:163-174`) | config layer, keys like `settings.api_key` |
| Environment | only `WAKATIME_API_KEY` (`pkg/params/params.go:590`) and proxy env vars (`pkg/params/params.go:536-557`); read directly, never via viper | n/a |
| API key vault | `settings.api_key_vault_cmd` (`pkg/params/params.go:573`) | n/a |
| Project `.wakatime` | per heartbeat in `handler.findProjectConfigFile` (`cmd/handler/handler.go:81-118`) | see below |

Flags and config-file keys have different names (`key` vs `settings.api_key`), so precedence is never decided by viper itself. It is decided by the order in which `pkg/params` reads keys, via `vipertools.FirstNonEmpty*` (first key with `IsSet` wins).

`FlagReadOrder` (`pkg/params/params.go:58-66`) has two values:

- `FlagReadOrderFlagPrecedence`: flag key first, then config keys. Used for the command-level load.
- `FlagReadOrderProjectConfigPrecedence`: config keys first, then the flag key. Used only when a `.wakatime` project file is found (`cmd/handler/handler.go:112`).

Only the keys listed in the order maps at `pkg/params/params.go:72-174` honour `FlagReadOrder`: api key, api url, guess_language, exclude_unknown_project, include_only_with_project_file, hide_branch_names, hide_dependencies, hide_project_names, hide_file_names, hide_project_folder, offline, heartbeat_rate_limit_seconds, and status bar settings. Everything else ignores it (see "Inconsistencies").

## Project overlays

`handler.New` (`cmd/handler/handler.go:29-79`) is the only place overlays are applied. For each heartbeat in the batch:

1. Start from a shallow copy of the command-level params (`handler.go:41`).
2. If the entity is a saved file, walk up from its directory looking for `.wakatime` (`handler.go:89-96`).
3. If found, build a fresh viper, copy `v.AllSettings()` into it with `MergeConfigMap`, merge the project file on top with `ini.ReadInConfig`, and call the path's `ParamsLoader` with `FlagReadOrderProjectConfigPrecedence` (`handler.go:98-117`). The command-level viper is never mutated.
4. The returned params replace the command-level params wholesale for this heartbeat only (`handler.go:53`), and the preprocessor chain is rebuilt with them (`handler.go:56-60`).
5. An error from steps 3-4 skips only that heartbeat, which is dropped and logged; the rest of the batch is processed and sent. The batch then returns `heartbeat.ErrSkipped` (exit code `ErrConfigFileParse`), joined with any send error. Falling back to command-level params is deliberately avoided, because the project file may set routing or privacy settings.

Important detail of step 3: `v.AllSettings()` flattens every layer (flags, including unset flag defaults, and config files) into the copy's config layer. Inside the copy, `IsSet("key")` is true even if `--key` was not passed, and a flag value and a `~/.wakatime.cfg` value are indistinguishable by layer. Precedence inside the overlay is therefore decided purely by the `FlagReadOrder` key order.

## Loading policy per path

### Send (`wakatime-cli --entity ...`, `cmd/heartbeat`)

- `Run` loads params with `loadParams(..., FlagReadOrderFlagPrecedence)` (`cmd/heartbeat/heartbeat.go:37`).
- `loadParams` (`heartbeat.go:104-131`): heartbeat param errors are fatal and return empty params; API param errors are returned *together with* otherwise filled params (API zero value).
- On any `loadParams` error, `Run` saves the CLI heartbeats offline through `offlinecmd.SaveHeartbeats` (which reloads params with the tolerant offline loader) and exits with `exitcode.ErrAuth` when the error wraps `api.ErrAuth`, otherwise with `ErrGeneric`. If that save fails, the exit code still reflects the cause and the save error is appended to the returned error.
- `SendHeartbeats` → `sendPreparedHeartbeats(..., withProjectConfig=true, loadParams)` (`heartbeat.go:101`). Overlays are always resolved through `handler.New` with the strict send loader, so an invalid API config in a project file skips that project's heartbeats with `heartbeat.ErrSkipped`, which does not unwrap to `api.ErrAuth`.
- If `SendHeartbeats` returns an error that wraps `api.ErrAuth`, `Run` saves all CLI heartbeats offline and returns the auth exit code (`heartbeat.go:52-63`). Other errors are not saved by `Run` (the `offline.WithQueue` handle option saves on API send failures, `heartbeat.go:143-145`).
- Rate limited, overflow (> `offline.SendLimit`, offline storage enabled; with it disabled the overflow is sent in further batches of `offline.SendLimit`) and `buildHandle` failure paths save with the already loaded command-level params via `SaveHeartbeatsWithParams` (`heartbeat.go:277-330`); those saves still resolve overlays per heartbeat, using the offline loader.
- Preprocessors: `heartbeat.go:206-223`, including `WithAPIKeyReplacing`.

### AI activity sync (`--sync-ai-activity`, `cmd/heartbeat/ai_sync.go`)

- `loadAISyncParams` (`ai_sync.go:70-96`) treats API errors as fatal, uses `LoadHeartbeatProcessingParams` (no entity required).
- Overlays are applied only if at least one heartbeat is a saved file (`shouldUseProjectConfig`, `heartbeat.go:387-395`, `ai_sync.go:47`); otherwise the preprocessors run once with command-level params (`heartbeat.go:341-345`).

### Offline save (`cmd/offline`)

- `SaveHeartbeats` loads with the offline `loadParams` (`cmd/offline/offline.go:21-33`); `SaveHeartbeatsWithParams` reuses caller params (`offline.go:36-44`).
- Offline `loadParams` (`offline.go:106-134`) ignores API param errors (`offline.go:116`); AI and heartbeat param errors are fatal.
- Overlays are resolved per heartbeat with the same tolerant loader (`offline.go:68-72`), so an invalid `api_key` in a project file does not block saving.
- Preprocessors (`offline.go:87-104`) are the same list as the send path, including `WithAPIKeyReplacing`, so destinations are resolved before queueing; only a destination pinned by a project file is stored with the heartbeat (risk 3).
- The sender is `offline.QueueOnly`, and handler errors are returned (`offline.go:74-82`): a failed queue write or preprocessing error is wrapped as `failed to save heartbeats to offline queue`, and a skip from a broken project file (`heartbeat.ErrSkipped`) is returned unwrapped because the other heartbeats were queued.

### Fallback save on config parse failure (`cmd/run.go:57-66`, `332-356`)

If `~/.wakatime.cfg` cannot be parsed and `--entity` is set, `fallbackSaveHeartbeats` ignores API errors and saves via `offlinecmd.SaveHeartbeats`.

### Offline sync (`cmd/offlinesync`)

`SyncOfflineActivity` (`cmd/offlinesync/offlinesync.go:138-170`) treats API errors as fatal and re-derives each queued heartbeat's destination with `apikey.WithReplacing` from command-level params only. Project overlays are not consulted.

## Precedence table (current behaviour)

"Overlay present" means a `.wakatime` file exists in the entity's directory or an ancestor, regardless of what it contains.

| Setting | No overlay | Overlay present | Pinned by |
| --- | --- | --- | --- |
| api key | `--key` > `settings.api_key` > `api_key` > `settings.apikey` > `apikey` > vault cmd > `WAKATIME_API_KEY` | project `settings.api_key` > `api_key` > `--key` > `settings.apikey` > `apikey` > vault > env; if the project file sets no key, same as without it | `TestConfigPrecedence_APIKeyAndSanitize` |
| hide_file_names (and other `FlagReadOrder` keys) | flag > global config | project > flag > global config | same |
| api_url | `--api-url` > `apiurl` > `api_url` > `settings.api_url` (`apiURLOrder`) | project `settings.api_url` > `api_url` > flag, only when the project file sets its own api key; otherwise the project `api_url` is ignored and the command-level winner is kept | `TestConfigPrecedence_APIURL`, `TestConfigPrecedence_OfflineQueueKeepsProjectAPIURL` |
| proxy, timeout, ssl, hostname, no_ssl_verify | flag > config, order ignored (`params.go:536`, `339`) | same | inspection |
| exclude / include | union of flag + `settings.exclude` + `settings.ignore` (`params.go:749-793`) | union, project `settings.exclude` replaces global (viper merge per key) | inspection |
| project map, submodules, project_api_key, api_urls | config only (`params.go:855-873`, `364`, `405`) | project section keys merged over global | inspection |
| AI exclude / sync disabled | union / OR of flag and config (`params.go:904-930`), order ignored | same | inspection |
| offline disabled | `--disable-offline` > `settings.offline` (negated) | project `settings.offline` (negated) > flag > global; not consumed per heartbeat | `TestConfigPrecedence_ProjectOfflineSetting` |

Validity rules:

| Path | Invalid/missing API config at command level | Invalid API config in one project overlay |
| --- | --- | --- |
| Send (`Run`) | `ErrAuth` exit, heartbeats saved offline | that project's heartbeats skipped, the rest sent; `ErrConfigFileParse` exit |
| Offline save | saves | saves |
| AI sync | fails, nothing saved | that project's heartbeats skipped, the rest sent; checkpoints still commit |
| Offline sync | fails | n/a |

Pinned by `TestConfigPrecedence_InvalidAPIConfig_SendFailsOfflineSaves` and `TestConfigPrecedence_InvalidProjectOverlay_SkipsAffectedHeartbeats`.

Cross-project isolation: overlays from project A do not leak into heartbeats from project B in the same batch, in either direction or order, and the command-level viper is not modified. Pinned by `TestConfigPrecedence_CrossProjectIsolation`.

## Inconsistencies and risks

1. **Any overlay flips flag-vs-global precedence (bug).** Because `findProjectConfigFile` flattens flags and global config into one layer (`handler.go:99-104`) and then reads config keys first (`handler.go:112`), a `.wakatime` file that only sets, say, `hide_file_names` causes `settings.api_key` from `~/.wakatime.cfg` to beat `--key`, and global `settings.hide_file_names` to beat `--hide-file-names`. The intent of `FlagReadOrderProjectConfigPrecedence` is "project beats flag", not "global beats flag". Fixed (WAKA-55): `handler.projectViper` keeps, for each `FlagReadOrder` setting the project file leaves alone, only the key that wins without a project file (`params.FlagReadOrderGroups`). Tests: `flag beats global config with unrelated project file`, `flag hide-file-names beats global with unrelated project file`.
2. **Unset flag defaults shadow legacy config aliases inside overlays (bug).** `v.AllSettings()` copies the unset `--key` default `""` into the overlay viper, where `IsSet("key")` is then true. `FirstNonEmptyString` stops at the empty `key` before reaching `settings.apikey`/`apikey`, so a user whose global config uses the legacy `apikey` spelling gets `api key not found or empty` for every file under a `.wakatime` project, and the send batch fails. Fixed (WAKA-56): the overlay copies only keys that are set, as the command-level viper reads them, so unset flag defaults (including `timeout = 120` hiding a global `settings.timeout`) no longer count. Test: `legacy apikey alias survives unrelated project file`.
3. **Project `api_key` is lost through the offline queue (bug).** `Heartbeat.APIKey`/`APIURL` are `json:"-"` (`pkg/heartbeat/heartbeat.go:30-31`), the offline path does not run `WithAPIKeyReplacing`, and offline sync derives destinations from command-level params only. Heartbeats for a project with its own `api_key` that are queued (rate limiting, overflow, auth error, network error) are later sent with the global/flag key, i.e. to the wrong account. Fixed (WAKA-54): the handler marks a destination chosen by a `.wakatime` file as pinned (`Heartbeat.APIDestinationPinned`), offline save resolves destinations like sending does, the queue stores a pinned key and URL alongside the heartbeat, and key replacing at sync leaves pinned heartbeats alone. Globally routed heartbeats are still re-derived at sync. Test: `TestConfigPrecedence_OfflineQueueKeepsProjectAPIKey`.
4. **Inverted `offline` inside overlays (latent).** In the overlay viper `IsSet("disable-offline")` is true (copied flag default), so the negation at `params.go:935` is skipped and `settings.offline = true` is read as `Disabled = true` via `disableOfflineOrder[FlagReadOrderProjectConfigPrecedence]`. Was harmless because no preprocessor reads `params.Offline`. Fixed with risk 2. Test: `TestConfigPrecedence_ProjectOfflineSetting`.
5. **`FlagReadOrder` covers only some keys.** Proxy, timeout, SSL settings, `project`, `alternate-project`, filters and AI params ignore it. `api_url` did too, so a project file could override `api_key` but not `api_url` when `--api-url` was passed, sending the project's key to the flag's server. Fixed (WAKA-96): `api_url` follows `FlagReadOrder` like `api_key` (`apiURLOrder`), and a project `api_url` is pinned through the offline queue. Proxy, timeout and SSL settings stay flag-first on purpose: they describe the machine and network, not the project. A project file can change the destination only when it also sets its own api key: otherwise its `api_url` and its `[api_urls]` entries without a `|key` are ignored with a warning (`handler.untrustedDestinationKeys`), so a cloned repository cannot send the user's key to a server of its choosing. A project api key replaces the user's key under every alias (`handler.userDestinationKeys`), and when the project file also sets `api_url`, global `[project_api_key]` entries and global `[api_urls]` entries without a URL no longer apply to it, since they would pair a user key with the project URL. Project proxy and SSL settings are not a route for this: the send path builds its API client from the command-level params only. Tests: `TestConfigPrecedence_APIURL`, `TestConfigPrecedence_OfflineQueueKeepsProjectAPIURL`.
6. **One bad overlay fails the whole send batch.** `handler.go:44-46` returns on the first overlay error, so heartbeats for unrelated projects in the same batch are not sent; they are rescued only because the error wraps `api.ErrAuth` and `Run` saves offline. Non-auth overlay errors (e.g. unreadable `.wakatime`) are not rescued by `Run`. In AI sync nothing is rescued. Fixed (WAKA-90): only the affected heartbeats are skipped and the rest are sent; the skip is reported as `heartbeat.ErrSkipped`, and AI checkpoints commit since the skipped activity is dropped on purpose. Tests: `TestConfigPrecedence_InvalidProjectOverlay_SkipsAffectedHeartbeats`, `TestRun_BrokenProjectConfigSkipsOnlyAffectedHeartbeats`.
7. **Offline save swallows handler errors.** The handler error was discarded, so an overlay or preprocessing error dropped the batch while `SaveHeartbeats` returned `nil`. Fixed (WAKA-65): `saveHeartbeats` returns handler and queue write errors (`offline.go:74-82`).
8. **Exit code conflation.** `Run` returns `ErrAuth` for any `loadParams` error (`heartbeat.go:48`) and `ErrConfigFileParse` when the subsequent save fails (`heartbeat.go:45`). Fixed (WAKA-92): only an `api.ErrAuth` cause exits `ErrAuth`, other parameter errors exit `ErrGeneric`, and a failed save no longer changes the code. Test: `TestRun_LoadParamsExitCodes`. `RunAISyncActivity` still maps every parameter error to `ErrAuth`.
9. **Duplicated loaders.** Three near-identical loaders (`heartbeat.loadParams`, `loadAISyncParams`, `offline.loadParams`) differed only in API error policy and whether an entity is required. Fixed (WAKA-98): they are one-line wrappers around `params.Load` with a `params.LoadPolicy` (`RequireEntity`, `IgnoreAPIErrors`), which also drops the offline loader's fixed `FlagReadOrderFlagPrecedence` for AI params. The duplicate `params.Offline.Disabled` check in `offline.saveHeartbeats` was removed (WAKA-106). Test: `TestLoad_Policy`.
10. **Environment API key is lowest priority.** `WAKATIME_API_KEY` only applies when no flag, config or vault key exists (`params.go:590`), which matches `USAGE.md` but differs from the common "env overrides file" convention.

## Shared loader assessment

Recommendation: **yes, but narrowly** — introduce one loader parameterised by policy, not a new configuration subsystem. Done in WAKA-98 as `params.Load(ctx, v, order, params.LoadPolicy)`; the proposal below is kept for context.

Proposed shape (in `cmd/handler` or `pkg/params`):

```go
type LoadPolicy struct {
    RequireEntity   bool // false for AI sync
    TolerateAPIErr  bool // true for offline save
}

func LoadParams(ctx context.Context, v *viper.Viper, order params.FlagReadOrder, p LoadPolicy) (params.Params, error)
```

`heartbeat.loadParams`, `loadAISyncParams` and `offline.loadParams` become one-line wrappers, keeping their `ParamsLoader` signatures so `handler.Config` does not change.

Reasons for:

- The three loaders already diverge in small, unintentional ways (risk 9). A single implementation makes the only intentional differences (API error policy, entity requirement) explicit and testable.
- Overlay construction (risks 1, 2, 4) is shared by every path through `handler.New`, so it should be fixed once. The right fix is to build the overlay viper so that only explicitly passed flags are treated as flags, e.g. copy config-layer values from the global viper and re-apply only flags where `cmd.Flags().Changed(name)`, or replace `MergeConfigMap(v.AllSettings())` with reading the global config files plus the project file into a fresh viper that keeps the original pflag bindings. That is a change to `handler.findProjectConfigFile`, not to the loaders.
- A single loader gives one place to decide whether non-`FlagReadOrder` keys (risk 5) should honour project precedence.

Reasons for keeping it narrow:

- Send and offline save genuinely need different API error policies; merging them into one implicit behaviour would either block offline saves or hide auth errors from sends.
- Risk 3 is not a loader problem: it needs the destination (or the project path to re-resolve it) persisted with queued heartbeats, or offline sync to resolve overlays per heartbeat. That is a queue format/sync change and should be its own task.
- A broader rewrite (e.g. moving all precedence into viper layers) would change user-visible behaviour documented in `USAGE.md` and is not justified by the current defects.

Suggested sequencing: (1) overlay viper construction (risks 1, 2, 4) is fixed (WAKA-55, WAKA-56); (2) the policy-based loader is in place (WAKA-98); (3) project-aware offline sync (risk 3) is done (WAKA-54); (4) `api_url` follows `FlagReadOrder` (risk 5, WAKA-96); proxy, timeout and SSL stay flag-first.

## Checks to keep before implementing

The characterization tests in `cmd/heartbeat/config_precedence_internal_test.go` cover:

- flag vs global config vs project config vs env precedence for the api key and `hide_file_names`, with and without an overlay;
- `api_url` following project precedence, including through the offline queue;
- cross-project isolation within one batch (A, B, C, B, A ordering) and no mutation of the command viper;
- send failing while offline save succeeds for missing key, malformed key (flag and config) and unparsable api url, including the `Run` end-to-end exit code and queue count;
- an invalid project overlay failing the send batch while offline save queues everything.

Skipped cases assert the intended behaviour and document the defect; removing the `t.Skip` is the acceptance check for each fix.
