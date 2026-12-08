package heartbeat

// Characterization tests for WAKA-32 (docs/config-precedence.md). They pin how the send and
// offline save paths resolve configuration today: CLI flags vs ~/.wakatime.cfg vs per-project
// .wakatime overlays vs environment, per-heartbeat overlay isolation inside one batch, and
// whether invalid API configuration blocks sending and saving. Cases that expose a defect
// assert the intended behaviour and are skipped with an explanation, so fixing the defect
// only needs the skip removed.

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/wakatime/wakatime-cli/cmd/handler"
	offlinecmd "github.com/wakatime/wakatime-cli/cmd/offline"
	"github.com/wakatime/wakatime-cli/cmd/offlinesync"
	"github.com/wakatime/wakatime-cli/pkg/api"
	"github.com/wakatime/wakatime-cli/pkg/exitcode"
	heartbeatpkg "github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/ini"
	"github.com/wakatime/wakatime-cli/pkg/log"
	offlinepkg "github.com/wakatime/wakatime-cli/pkg/offline"
	paramspkg "github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/vipertools"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	precedenceFlagKey    = "00000000-0000-4000-8000-000000000001"
	precedenceGlobalKey  = "00000000-0000-4000-8000-000000000002"
	precedenceProjectKey = "00000000-0000-4000-8000-000000000003"
	precedenceOtherKey   = "00000000-0000-4000-8000-000000000004"
	precedenceEnvKey     = "00000000-0000-4000-8000-000000000005"
)

func TestConfigPrecedence_APIKeyAndSanitize(t *testing.T) {
	tests := map[string]struct {
		Args        []string
		Env         string
		GlobalCfg   string
		ProjectCfg  string // empty means no .wakatime file next to the entity
		WantKey     string
		WantHidden  bool
		WantSkipped bool
		Bug         string
	}{
		"flag only": {
			Args:    []string{"--key", precedenceFlagKey},
			WantKey: precedenceFlagKey,
		},
		"global config only": {
			GlobalCfg: "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			WantKey:   precedenceGlobalKey,
		},
		"env only": {
			Env:     precedenceEnvKey,
			WantKey: precedenceEnvKey,
		},
		"global config beats env": {
			Env:       precedenceEnvKey,
			GlobalCfg: "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			WantKey:   precedenceGlobalKey,
		},
		"flag beats global config without project file": {
			Args:      []string{"--key", precedenceFlagKey},
			GlobalCfg: "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			WantKey:   precedenceFlagKey,
		},
		"project config beats flag and global config": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\n",
			WantKey:    precedenceProjectKey,
		},
		"project config beats global config": {
			GlobalCfg:  "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\n",
			WantKey:    precedenceProjectKey,
		},
		"project config beats flag": {
			Args:       []string{"--key", precedenceFlagKey},
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\n",
			WantKey:    precedenceProjectKey,
		},
		"project file without key keeps flag key when no global key": {
			Args:       []string{"--key", precedenceFlagKey},
			ProjectCfg: "[settings]\nhide_file_names = true\n",
			WantKey:    precedenceFlagKey,
			WantHidden: true,
		},
		"project file without key keeps env key": {
			Env:        precedenceEnvKey,
			ProjectCfg: "[settings]\nhide_file_names = true\n",
			WantKey:    precedenceEnvKey,
			WantHidden: true,
		},
		"global hide_file_names applies without project file": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[settings]\nhide_file_names = true\n",
			WantKey:    precedenceFlagKey,
			WantHidden: true,
		},
		"project hide_file_names beats global": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[settings]\nhide_file_names = true\n",
			ProjectCfg: "[settings]\nhide_file_names = false\n",
			WantKey:    precedenceFlagKey,
		},
		"project hide_file_names beats flag": {
			Args:       []string{"--key", precedenceFlagKey, "--hide-file-names", "true"},
			ProjectCfg: "[settings]\nhide_file_names = false\n",
			WantKey:    precedenceFlagKey,
		},
		"flag hide-file-names beats global without project file": {
			Args:      []string{"--key", precedenceFlagKey, "--hide-file-names", "false"},
			GlobalCfg: "[settings]\nhide_file_names = true\n",
			WantKey:   precedenceFlagKey,
		},
		"flag beats global config with unrelated project file": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			ProjectCfg: "[settings]\nhide_file_names = true\n",
			WantKey:    precedenceFlagKey,
			WantHidden: true,
		},
		"flag hide-file-names beats global with unrelated project file": {
			Args:       []string{"--key", precedenceFlagKey, "--hide-file-names", "false"},
			GlobalCfg:  "[settings]\nhide_file_names = true\n",
			ProjectCfg: "[projectmap]\nfoo = bar\n",
			WantKey:    precedenceFlagKey,
		},
		"legacy apikey alias survives unrelated project file": {
			GlobalCfg:  "[settings]\napikey = " + precedenceGlobalKey + "\n",
			ProjectCfg: "[settings]\nhide_file_names = true\n",
			WantKey:    precedenceGlobalKey,
			WantHidden: true,
		},
		"invalid project api key skips the heartbeat": {
			Args:        []string{"--key", precedenceFlagKey},
			ProjectCfg:  "[settings]\napi_key = invalid\n",
			WantSkipped: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if test.Bug != "" {
				t.Skip("WAKA-32 known bug: " + test.Bug)
			}

			t.Setenv("WAKATIME_API_KEY", test.Env)

			root := t.TempDir()
			entity := writePrecedenceProject(t, root, "project", test.ProjectCfg)

			v := newPrecedenceViper(t, append(test.Args, "--entity", entity, "--entity-type", "file")...)
			readPrecedenceGlobalConfig(t, v, root, test.GlobalCfg)

			results, err := processWithProjectConfig(t, v, entity)

			if test.WantSkipped {
				var skipped heartbeatpkg.ErrSkipped

				require.Error(t, err)
				assert.True(t, errors.As(err, &skipped), "expected heartbeat.ErrSkipped, got %v", err)
				assert.Empty(t, results)

				return
			}

			require.NoError(t, err)
			require.Len(t, results, 1)

			assert.Equal(t, test.WantKey, results[0].Heartbeat.APIKey)
			assert.Equal(t, test.WantHidden, results[0].Heartbeat.Entity == "HIDDEN.go", results[0].Heartbeat.Entity)
		})
	}
}

// api_url follows FlagReadOrder like api_key: a project file beats --api-url, and without a
// project api_url the flag still beats the global config. A project file can only change the
// destination when it also sets its own api_key, so a cloned repository cannot send the user's
// key to a server of its choosing.
func TestConfigPrecedence_APIURL(t *testing.T) {
	const (
		flagURL    = "https://flag.example.com/api"
		globalURL  = "https://global.example.com/api"
		projectURL = "https://project.example.com/api"
	)

	tests := map[string]struct {
		Args       []string
		GlobalCfg  string
		ProjectCfg string
		WantURL    string
		WantKey    string
		// WantExtra means an api_urls pattern matched: the heartbeat is also sent to the
		// default destination, and WantURL/WantKey describe one of the two copies.
		WantExtra bool
	}{
		"project url and key beat flags": {
			Args:       []string{"--key", precedenceFlagKey, "--api-url", flagURL},
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\napi_url = " + projectURL + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceProjectKey,
		},
		"project url and key beat global config": {
			GlobalCfg: "[settings]\napi_key = " + precedenceGlobalKey + "\napi_url = " + globalURL + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\napi_url = " + projectURL +
				"\n",
			WantURL: projectURL,
			WantKey: precedenceProjectKey,
		},
		"legacy project apikey beats global api_key with project url": {
			GlobalCfg:  "[settings]\napi_key = " + precedenceGlobalKey + "\n",
			ProjectCfg: "[settings]\napikey = " + precedenceProjectKey + "\napi_url = " + projectURL + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceProjectKey,
		},
		"legacy project apikey beats flag key with project url": {
			Args:       []string{"--key", precedenceFlagKey},
			ProjectCfg: "[settings]\napikey = " + precedenceProjectKey + "\napi_url = " + projectURL + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceProjectKey,
		},
		"global project_api_key does not apply to project url": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[project_api_key]\n.* = " + precedenceOtherKey + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\napi_url = " + projectURL + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceProjectKey,
		},
		"global api_urls entry without url does not apply to project url": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[api_urls]\n.* = |" + precedenceOtherKey + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\napi_url = " + projectURL + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceProjectKey,
		},
		"project url without project key is ignored over flag": {
			Args:       []string{"--key", precedenceFlagKey, "--api-url", flagURL},
			ProjectCfg: "[settings]\napi_url = " + projectURL + "\n",
			WantURL:    flagURL,
			WantKey:    precedenceFlagKey,
		},
		"project url without project key is ignored over global": {
			GlobalCfg:  "[settings]\napi_key = " + precedenceGlobalKey + "\napi_url = " + globalURL + "\n",
			ProjectCfg: "[settings]\napi_url = " + projectURL + "\n",
			WantURL:    globalURL,
			WantKey:    precedenceGlobalKey,
		},
		"project api_urls entry without key is ignored": {
			Args:       []string{"--key", precedenceFlagKey},
			ProjectCfg: "[api_urls]\n.* = " + projectURL + "\n",
			WantURL:    "https://api.wakatime.com/api/v1",
			WantKey:    precedenceFlagKey,
		},
		"project api_urls entry with its own key is used": {
			Args:       []string{"--key", precedenceFlagKey},
			ProjectCfg: "[api_urls]\n.* = " + projectURL + "|" + precedenceOtherKey + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceOtherKey,
			WantExtra:  true,
		},
		"project api_urls entry without key uses the project key": {
			Args:       []string{"--key", precedenceFlagKey},
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\n[api_urls]\n.* = " + projectURL + "\n",
			WantURL:    projectURL,
			WantKey:    precedenceProjectKey,
			WantExtra:  true,
		},
		"global api_urls entry without key still applies with project key": {
			Args:       []string{"--key", precedenceFlagKey},
			GlobalCfg:  "[api_urls]\n.* = " + globalURL + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\n",
			WantURL:    globalURL,
			WantKey:    precedenceProjectKey,
			WantExtra:  true,
		},
		"flag url beats global url with unrelated project file": {
			Args:       []string{"--key", precedenceFlagKey, "--api-url", flagURL},
			GlobalCfg:  "[settings]\napi_url = " + globalURL + "\n",
			ProjectCfg: "[settings]\napi_key = " + precedenceProjectKey + "\n",
			WantURL:    flagURL,
			WantKey:    precedenceProjectKey,
		},
		"flag url beats global url without project file": {
			Args:      []string{"--key", precedenceFlagKey, "--api-url", flagURL},
			GlobalCfg: "[settings]\napi_url = " + globalURL + "\n",
			WantURL:   flagURL,
			WantKey:   precedenceFlagKey,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("WAKATIME_API_KEY", "")

			root := t.TempDir()
			entity := writePrecedenceProject(t, root, "project", test.ProjectCfg)

			v := newPrecedenceViper(t, append(test.Args, "--entity", entity, "--entity-type", "file")...)
			readPrecedenceGlobalConfig(t, v, root, test.GlobalCfg)

			results, err := processWithProjectConfig(t, v, entity)
			require.NoError(t, err)

			if test.WantExtra {
				require.Len(t, results, 2)

				// api_urls copies are not ordered relative to the default destination.
				destinations := []string{
					results[0].Heartbeat.APIURL + "|" + results[0].Heartbeat.APIKey,
					results[1].Heartbeat.APIURL + "|" + results[1].Heartbeat.APIKey,
				}
				assert.Contains(t, destinations, test.WantURL+"|"+test.WantKey)

				return
			}

			require.Len(t, results, 1)

			assert.Equal(t, test.WantURL, results[0].Heartbeat.APIURL)
			assert.Equal(t, test.WantKey, results[0].Heartbeat.APIKey)
		})
	}
}

func TestConfigPrecedence_CrossProjectIsolation(t *testing.T) {
	t.Setenv("WAKATIME_API_KEY", "")

	root := t.TempDir()
	entityA := writePrecedenceProject(t, root, "project-a",
		"[settings]\napi_key = "+precedenceProjectKey+"\nhide_file_names = true\n")
	entityB := writePrecedenceProject(t, root, "project-b", "")
	entityC := writePrecedenceProject(t, root, "project-c", "[settings]\napi_key = "+precedenceOtherKey+"\n")

	v := newPrecedenceViper(t, "--key", precedenceFlagKey, "--entity", entityB, "--entity-type", "file")

	results, err := processWithProjectConfig(t, v, entityA, entityB, entityC, entityB, entityA)
	require.NoError(t, err)
	require.Len(t, results, 5)

	type outcome struct {
		Key    string
		Entity string
	}

	got := make([]outcome, 0, len(results))
	for _, r := range results {
		got = append(got, outcome{Key: r.Heartbeat.APIKey, Entity: r.Heartbeat.Entity})
	}

	assert.Equal(t, []outcome{
		{Key: precedenceProjectKey, Entity: "HIDDEN.go"},
		{Key: precedenceFlagKey, Entity: entityB},
		{Key: precedenceOtherKey, Entity: entityC},
		{Key: precedenceFlagKey, Entity: entityB},
		{Key: precedenceProjectKey, Entity: "HIDDEN.go"},
	}, got)

	// overlays are applied to a copy, the command-level viper must stay untouched
	assert.False(t, v.IsSet("settings.api_key"))
	assert.False(t, v.IsSet("settings.hide_file_names"))
}

// A bad overlay in one project aborts the whole send batch (including heartbeats of other
// projects), while the offline save path tolerates the same overlay and queues everything.
func TestConfigPrecedence_InvalidProjectOverlay_SkipsAffectedHeartbeats(t *testing.T) {
	t.Setenv("WAKATIME_API_KEY", "")

	root := t.TempDir()
	entityBad := writePrecedenceProject(t, root, "project-bad", "[settings]\napi_key = invalid\n")
	entityGood := writePrecedenceProject(t, root, "project-good", "")

	v := newPrecedenceViper(t, "--key", precedenceFlagKey, "--entity", entityGood, "--entity-type", "file")

	results, err := processWithProjectConfig(t, v, entityGood, entityBad)

	var (
		errauth api.ErrAuth
		skipped heartbeatpkg.ErrSkipped
	)

	require.Error(t, err)
	assert.True(t, errors.As(err, &skipped), "expected heartbeat.ErrSkipped, got %v", err)
	assert.Equal(t, 1, skipped.Count)
	assert.False(t, errors.As(err, &errauth), "the skip must not look like an auth error, got %v", err)

	require.Len(t, results, 1)
	assert.Equal(t, entityGood, results[0].Heartbeat.Entity)

	params, err := loadParams(t.Context(), v, paramspkg.FlagReadOrderFlagPrecedence)
	require.NoError(t, err)

	queueFile := filepath.Join(t.TempDir(), "offline.bdb")

	err = offlinecmd.SaveHeartbeatsWithParams(t.Context(), v, queueFile, []heartbeatpkg.Heartbeat{
		precedenceFileHeartbeat(entityGood),
		precedenceFileHeartbeat(entityBad),
	}, params)
	require.NoError(t, err)

	count, err := offlinepkg.CountHeartbeats(t.Context(), queueFile)
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	// end to end: Run reports the skipped heartbeat as a config error and does not queue it
	runQueue := filepath.Join(t.TempDir(), "run.bdb")
	vRun := newPrecedenceViper(t,
		"--key", precedenceFlagKey,
		"--entity", entityBad,
		"--entity-type", "file",
		"--offline-queue-file", runQueue,
	)

	code, err := Run(log.ToContext(t.Context(), log.New(io.Discard)), vRun)
	require.Error(t, err)
	assert.Equal(t, exitcode.ErrConfigFileParse, code)

	count, err = offlinepkg.CountHeartbeats(t.Context(), runQueue)
	require.NoError(t, err)
	assert.Zero(t, count)
}

// Heartbeat.APIKey and APIURL are tagged json:"-", so the offline queue does not persist the
// destination resolved from a project overlay. offlinesync re-derives it from the global config only.
func TestConfigPrecedence_OfflineQueueKeepsProjectAPIKey(t *testing.T) {
	t.Setenv("WAKATIME_API_KEY", "")

	var authHeaders []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		authHeaders = append(authHeaders, req.Header.Get("Authorization"))

		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"responses":[[null,201]]}`))
	}))
	defer srv.Close()

	root := t.TempDir()
	entity := writePrecedenceProject(t, root, "project", "[settings]\napi_key = "+precedenceProjectKey+"\n")
	queueFile := filepath.Join(t.TempDir(), "offline.bdb")

	v := newPrecedenceViper(t,
		"--key", precedenceFlagKey,
		"--api-url", srv.URL,
		"--entity", entity,
		"--entity-type", "file",
	)

	params, err := loadParams(t.Context(), v, paramspkg.FlagReadOrderFlagPrecedence)
	require.NoError(t, err)

	err = offlinecmd.SaveHeartbeatsWithParams(t.Context(), v, queueFile, []heartbeatpkg.Heartbeat{
		precedenceFileHeartbeat(entity),
	}, params)
	require.NoError(t, err)

	err = offlinesync.SyncOfflineActivity(t.Context(), v, queueFile)
	require.NoError(t, err)

	require.Len(t, authHeaders, 1)
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte(precedenceProjectKey)), authHeaders[0])
}

func TestConfigPrecedence_OfflineQueueKeepsProjectAPIURL(t *testing.T) {
	t.Setenv("WAKATIME_API_KEY", "")

	var projectCalls, flagCalls int

	projectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		projectCalls++

		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"responses":[[null,201]]}`))
	}))
	defer projectSrv.Close()

	flagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flagCalls++

		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"responses":[[null,201]]}`))
	}))
	defer flagSrv.Close()

	root := t.TempDir()
	entity := writePrecedenceProject(t, root, "project",
		"[settings]\napi_key = "+precedenceProjectKey+"\napi_url = "+projectSrv.URL+"\n")
	queueFile := filepath.Join(t.TempDir(), "offline.bdb")

	v := newPrecedenceViper(t,
		"--key", precedenceFlagKey,
		"--api-url", flagSrv.URL,
		"--entity", entity,
		"--entity-type", "file",
	)

	params, err := loadParams(t.Context(), v, paramspkg.FlagReadOrderFlagPrecedence)
	require.NoError(t, err)

	err = offlinecmd.SaveHeartbeatsWithParams(t.Context(), v, queueFile, []heartbeatpkg.Heartbeat{
		precedenceFileHeartbeat(entity),
	}, params)
	require.NoError(t, err)

	err = offlinesync.SyncOfflineActivity(t.Context(), v, queueFile)
	require.NoError(t, err)

	assert.Equal(t, 1, projectCalls)
	assert.Zero(t, flagCalls)
}

func TestConfigPrecedence_InvalidAPIConfig_SendFailsOfflineSaves(t *testing.T) {
	tests := map[string]struct {
		Args      []string
		GlobalCfg string
	}{
		"missing api key": {},
		"malformed api key flag": {
			Args: []string{"--key", "invalid"},
		},
		"malformed api key in global config": {
			GlobalCfg: "[settings]\napi_key = invalid\n",
		},
		"unparsable api url": {
			Args: []string{"--key", precedenceFlagKey, "--api-url", "://invalid"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			paramspkg.Once = sync.Once{}

			t.Setenv("WAKATIME_API_KEY", "")

			root := t.TempDir()
			entity := writePrecedenceProject(t, root, "project", "")
			queueFile := filepath.Join(t.TempDir(), "offline.bdb")

			v := newPrecedenceViper(t, append(test.Args,
				"--entity", entity,
				"--entity-type", "file",
				"--offline-queue-file", queueFile,
			)...)
			readPrecedenceGlobalConfig(t, v, root, test.GlobalCfg)

			// sending: loading params fails with api.ErrAuth
			_, err := loadParams(t.Context(), v, paramspkg.FlagReadOrderFlagPrecedence)

			var errauth api.ErrAuth

			require.Error(t, err)
			assert.True(t, errors.As(err, &errauth), "expected api.ErrAuth, got %v", err)

			// offline save on its own tolerates the same configuration
			directQueue := filepath.Join(t.TempDir(), "direct.bdb")

			err = offlinecmd.SaveHeartbeats(t.Context(), v, directQueue, []heartbeatpkg.Heartbeat{
				precedenceFileHeartbeat(entity),
			})
			require.NoError(t, err)

			count, err := offlinepkg.CountHeartbeats(t.Context(), directQueue)
			require.NoError(t, err)
			assert.Equal(t, 1, count)

			// the heartbeat command reports an auth error but still queues the heartbeat
			// (Run logs the load error at error level; discard it to keep test output clean)
			ctx := log.ToContext(t.Context(), log.New(io.Discard))

			code, err := Run(ctx, v)
			require.Error(t, err)
			assert.Equal(t, exitcode.ErrAuth, code)

			count, err = offlinepkg.CountHeartbeats(t.Context(), queueFile)
			require.NoError(t, err)
			assert.Equal(t, 1, count)
		})
	}
}

// newPrecedenceViper mirrors how cmd/root.go binds cobra flags to viper, so that unset flags
// keep viper's "flag default" semantics (IsSet false) instead of the override layer used by v.Set.
// A project file's settings.offline uses the same meaning as the global one:
// true keeps offline saving enabled. Unset flag defaults must not count as set.
func TestConfigPrecedence_ProjectOfflineSetting(t *testing.T) {
	tests := map[string]struct {
		ProjectCfg  string
		Args        []string
		WantDisable bool
	}{
		"project offline true keeps offline enabled": {
			ProjectCfg: "[settings]\noffline = true\n",
		},
		"project offline false disables offline": {
			ProjectCfg:  "[settings]\noffline = false\n",
			WantDisable: true,
		},
		"disable-offline flag still applies with unrelated project file": {
			ProjectCfg:  "[settings]\nhide_file_names = true\n",
			Args:        []string{"--disable-offline"},
			WantDisable: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("WAKATIME_API_KEY", "")

			entity := writePrecedenceProject(t, t.TempDir(), "project", test.ProjectCfg)
			v := newPrecedenceViper(t, append(test.Args, "--key", precedenceFlagKey, "--entity", entity)...)

			params, err := loadParams(t.Context(), v, paramspkg.FlagReadOrderFlagPrecedence)
			require.NoError(t, err)

			var projectParams paramspkg.Params

			handle := handler.New(v, handler.Config{
				Params: params,
				ParamsLoader: func(
					ctx context.Context, pv *viper.Viper, order paramspkg.FlagReadOrder,
				) (paramspkg.Params, error) {
					p, err := loadParams(ctx, pv, order)
					projectParams = p

					return p, err
				},
			})(func(_ context.Context, _ []heartbeatpkg.Heartbeat) ([]heartbeatpkg.Result, error) {
				return nil, nil
			})

			_, err = handle(t.Context(), []heartbeatpkg.Heartbeat{precedenceFileHeartbeat(entity)})
			require.NoError(t, err)

			assert.Equal(t, test.WantDisable, projectParams.Offline.Disabled)
		})
	}
}

func newPrecedenceViper(t *testing.T, args ...string) *viper.Viper {
	t.Helper()

	cmd := &cobra.Command{}
	flags := cmd.Flags()
	flags.String("api-url", "", "")
	flags.Bool("disable-offline", false, "")
	flags.String("entity", "", "")
	flags.String("entity-type", "", "")
	flags.String("hide-file-names", "", "")
	flags.String("key", "", "")
	flags.String("offline-queue-file", "", "")
	flags.String("plugin", "", "")
	flags.String("proxy", "", "")

	require.NoError(t, flags.Parse(args))

	v := vipertools.MustNew()
	require.NoError(t, v.BindPFlags(flags))

	return v
}

func readPrecedenceGlobalConfig(t *testing.T, v *viper.Viper, dir, content string) {
	t.Helper()

	if content == "" {
		return
	}

	fp := filepath.Join(dir, ".wakatime.cfg")
	require.NoError(t, os.WriteFile(fp, []byte(content), 0600))
	require.NoError(t, ini.ReadInConfig(v, fp))
}

// writePrecedenceProject creates root/name/main.go and, when projectCfg is not empty, root/name/.wakatime.
func writePrecedenceProject(t *testing.T, root, name, projectCfg string) string {
	t.Helper()

	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(dir, 0700))

	entity := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(entity, []byte("package main\n"), 0600))

	if projectCfg != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".wakatime"), []byte(projectCfg), 0600))
	}

	return entity
}

// processWithProjectConfig runs entities through the send path's handler (per-heartbeat project
// overlays resolved with this package's loadParams) using only the preprocessors whose output
// reveals the effective params: API key/URL replacement and sanitization.
func processWithProjectConfig(t *testing.T, v *viper.Viper, entities ...string) ([]heartbeatpkg.Result, error) {
	t.Helper()

	params, err := loadParams(t.Context(), v, paramspkg.FlagReadOrderFlagPrecedence)
	require.NoError(t, err)

	hh := make([]heartbeatpkg.Heartbeat, 0, len(entities))
	for _, e := range entities {
		hh = append(hh, precedenceFileHeartbeat(e))
	}

	handle := handler.New(v, handler.Config{
		Params:       params,
		ParamsLoader: loadParams,
		Opts: []handler.Preprocessor{
			handler.WithAPIKeyReplacing(),
			handler.WithHeartbeatSanitization(),
		},
	})(func(_ context.Context, hh []heartbeatpkg.Heartbeat) ([]heartbeatpkg.Result, error) {
		results := make([]heartbeatpkg.Result, len(hh))
		for i := range hh {
			results[i] = heartbeatpkg.Result{Heartbeat: hh[i]}
		}

		return results, nil
	})

	return handle(t.Context(), hh)
}

func precedenceFileHeartbeat(entity string) heartbeatpkg.Heartbeat {
	return heartbeatpkg.Heartbeat{
		Entity:     entity,
		EntityType: heartbeatpkg.FileType,
		Time:       1,
		UserAgent:  "plugin/0.0.1",
	}
}
