package handler_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wakatime/wakatime-cli/cmd/handler"
	"github.com/wakatime/wakatime-cli/pkg/api"
	"github.com/wakatime/wakatime-cli/pkg/exitcode"
	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/vipertools"
	"github.com/wakatime/wakatime-cli/pkg/wakaerror"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlerNew(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "src", "folder-1", "folder-2", "folder-3")

	err := os.MkdirAll(dir, os.FileMode(int(0700)))
	require.NoError(t, err)

	tmpEntity, err := os.OpenFile(filepath.Join(dir, "some-entity.go"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	err = tmpEntity.Close()
	require.NoError(t, err)

	wakatimeProjectFile, err := os.OpenFile(filepath.Join(tmpDir, "src", ".wakatime"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	err = wakatimeProjectFile.Close()
	require.NoError(t, err)

	v := vipertools.MustNew()

	sender := newHandle(noopMock{})
	hdl := handler.New(v, handler.Config{
		Params: params.Params{},
		ParamsLoader: func(_ context.Context, _ *viper.Viper, _ params.FlagReadOrder) (params.Params, error) {
			return params.Params{
				// this simulates the project-level parameters loaded from the .wakatime file.
				API: params.API{Key: "00000000-0000-4000-8000-000000000002"},
			}, nil
		},
		Opts: []handler.Preprocessor{
			// we're only testing the API key replacement, so we need to add this option.
			handler.WithAPIKeyReplacing(),
		},
	})(sender)

	res, err := hdl(t.Context(), []heartbeat.Heartbeat{
		{
			APIKey:          "00000000-0000-4000-8000-000000000001",
			Entity:          filepath.Join(dir, "some-entity.go"),
			EntityType:      heartbeat.FileType,
			IsUnsavedEntity: false,
		},
	})
	require.NoError(t, err)

	require.Len(t, res, 1)
	assert.Equal(t, res[0].Heartbeat.APIKey, "00000000-0000-4000-8000-000000000002")
}

func TestHandlerNew_PinsProjectAPIDestination(t *testing.T) {
	global := params.API{Key: "00000000-0000-4000-8000-000000000001", URL: "https://api.wakatime.com/api/v1"}

	tests := map[string]struct {
		ProjectFile bool
		ProjectAPI  params.API
		Pinned      bool
	}{
		"project file changes api key": {
			ProjectFile: true,
			ProjectAPI:  params.API{Key: "00000000-0000-4000-8000-000000000002", URL: global.URL},
			Pinned:      true,
		},
		"project file changes api url": {
			ProjectFile: true,
			ProjectAPI:  params.API{Key: global.Key, URL: "https://wakapi.example/api"},
			Pinned:      true,
		},
		"project file leaves api unchanged": {
			ProjectFile: true,
			ProjectAPI:  global,
		},
		"no project file": {},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			entity := filepath.Join(dir, "main.go")

			require.NoError(t, os.WriteFile(entity, nil, 0o600))

			if test.ProjectFile {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".wakatime"), nil, 0o600))
			}

			hdl := handler.New(vipertools.MustNew(), handler.Config{
				Params: params.Params{API: global},
				ParamsLoader: func(_ context.Context, _ *viper.Viper, _ params.FlagReadOrder) (params.Params, error) {
					return params.Params{API: test.ProjectAPI}, nil
				},
				Opts: []handler.Preprocessor{handler.WithAPIKeyReplacing()},
			})(newHandle(noopMock{}))

			res, err := hdl(t.Context(), []heartbeat.Heartbeat{{Entity: entity, EntityType: heartbeat.FileType}})
			require.NoError(t, err)

			require.Len(t, res, 1)
			assert.Equal(t, test.Pinned, res[0].Heartbeat.APIDestinationPinned)
		})
	}
}

func newHandle(sender heartbeat.Sender) heartbeat.Handle {
	return func(ctx context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
		var handle heartbeat.Handle = sender.SendHeartbeats
		return handle(ctx, hh)
	}
}

type noopMock struct{}

// SendHeartbeats always returns results containing formatted heartbeats and no error.
func (noopMock) SendHeartbeats(_ context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
	res := make([]heartbeat.Result, len(hh))
	for i, h := range hh {
		res[i] = heartbeat.Result{
			Heartbeat: h,
		}
	}

	return res, nil
}

func TestHandlerNew_SkipsHeartbeatsWithBrokenProjectConfig(t *testing.T) {
	tests := map[string]struct {
		ProjectFile string
		LoaderErr   error
	}{
		"invalid heartbeat setting in project file": {
			ProjectFile: "[settings]\nexclude = (\n",
			LoaderErr:   errors.New("failed to load heartbeat params: invalid exclude pattern"),
		},
		"invalid api key in project file": {
			ProjectFile: "[settings]\napi_key = invalid\n",
			LoaderErr:   api.ErrAuth{Err: errors.New("invalid api key format")},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			tmpDir := t.TempDir()
			brokenDir := filepath.Join(tmpDir, "broken")
			healthyDir := filepath.Join(tmpDir, "healthy")

			require.NoError(t, os.MkdirAll(brokenDir, 0o700))
			require.NoError(t, os.MkdirAll(healthyDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(brokenDir, ".wakatime"), []byte(test.ProjectFile), 0o600))

			brokenEntity := filepath.Join(brokenDir, "main.go")
			healthyEntity := filepath.Join(healthyDir, "main.go")

			require.NoError(t, os.WriteFile(brokenEntity, nil, 0o600))
			require.NoError(t, os.WriteFile(healthyEntity, nil, 0o600))

			var sent []heartbeat.Heartbeat

			hdl := handler.New(vipertools.MustNew(), handler.Config{
				ParamsLoader: func(_ context.Context, _ *viper.Viper, _ params.FlagReadOrder) (params.Params, error) {
					return params.Params{}, test.LoaderErr
				},
			})(func(_ context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
				sent = append(sent, hh...)

				return newHandle(noopMock{})(t.Context(), hh)
			})

			res, err := hdl(t.Context(), []heartbeat.Heartbeat{
				{Entity: brokenEntity, EntityType: heartbeat.FileType},
				{Entity: healthyEntity, EntityType: heartbeat.FileType},
			})

			require.Len(t, sent, 1)
			assert.Equal(t, healthyEntity, sent[0].Entity)
			require.Len(t, res, 1)
			assert.Equal(t, healthyEntity, res[0].Heartbeat.Entity)

			var errwaka wakaerror.Error
			require.ErrorAs(t, err, &errwaka)
			assert.Equal(t, exitcode.ErrConfigFileParse, errwaka.ExitCode())
			assert.Contains(t, err.Error(), filepath.Join(brokenDir, ".wakatime"))

			// An auth error here must not make the caller queue the whole batch,
			// which would duplicate the heartbeats already delivered.
			var errauth api.ErrAuth
			assert.NotErrorAs(t, err, &errauth)
		})
	}
}

func TestHandlerNew_AllProjectConfigsBroken(t *testing.T) {
	dir := t.TempDir()
	entity := filepath.Join(dir, "main.go")

	require.NoError(t, os.WriteFile(entity, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".wakatime"), []byte("[settings]\nexclude = (\n"), 0o600))

	called := false

	hdl := handler.New(vipertools.MustNew(), handler.Config{
		ParamsLoader: func(_ context.Context, _ *viper.Viper, _ params.FlagReadOrder) (params.Params, error) {
			return params.Params{}, errors.New("invalid exclude pattern")
		},
	})(func(_ context.Context, _ []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
		called = true

		return nil, nil
	})

	res, err := hdl(t.Context(), []heartbeat.Heartbeat{{Entity: entity, EntityType: heartbeat.FileType}})
	require.Error(t, err)

	assert.False(t, called)
	assert.Empty(t, res)
}
