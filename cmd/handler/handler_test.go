package handler_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/wakatime/wakatime-cli/cmd/handler"
	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/vipertools"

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
