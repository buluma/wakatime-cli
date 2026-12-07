package handler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	paramspkg "github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/vipertools"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoopSendHeartbeats(t *testing.T) {
	noop := noop{}

	res, err := noop.SendHeartbeats(t.Context(), []heartbeat.Heartbeat{
		{APIKey: "test-api-key", Entity: "test-entity", EntityType: heartbeat.FileType, IsUnsavedEntity: false},
		{APIKey: "test-api-key-2", Entity: "test-entity-2", EntityType: heartbeat.AppType, IsUnsavedEntity: true},
	})
	require.NoError(t, err)

	require.Len(t, res, 2)
	assert.EqualValues(
		t,
		heartbeat.Heartbeat{
			APIKey:          "test-api-key",
			Entity:          "test-entity",
			EntityType:      heartbeat.FileType,
			IsUnsavedEntity: false,
		},
		res[0].Heartbeat,
	)
	assert.EqualValues(
		t,
		heartbeat.Heartbeat{
			APIKey:          "test-api-key-2",
			Entity:          "test-entity-2",
			EntityType:      heartbeat.AppType,
			IsUnsavedEntity: true,
		},
		res[1].Heartbeat,
	)
}

func TestFindProjectConfigFile(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "src", "folder-1", "folder-2", "folder-3")

	err := os.MkdirAll(dir, os.FileMode(int(0700)))
	require.NoError(t, err)

	tmpFile, err := os.OpenFile(filepath.Join(dir, "some-entity.go"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	tmpProjectFile, err := os.OpenFile(filepath.Join(tmpDir, "src", ".wakatime"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	defer func() {
		tmpFile.Close()
		tmpProjectFile.Close()
	}()

	v := vipertools.MustNew()

	params, ok, err := findProjectConfigFile(
		t.Context(), v, dir, heartbeat.FileType, false,
		func(_ context.Context, _ *viper.Viper, _ paramspkg.FlagReadOrder) (paramspkg.Params, error) {
			return paramspkg.Params{}, nil
		},
	)
	require.NoError(t, err)

	assert.True(t, ok)
	assert.Equal(t, paramspkg.Params{}, params)
}

func TestFindProjectConfigFile_NotFound(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "src", "folder-1", "folder-2", "folder-3")

	err := os.MkdirAll(dir, os.FileMode(int(0700)))
	require.NoError(t, err)

	tmpFile, err := os.OpenFile(filepath.Join(dir, "some-entity.go"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	defer tmpFile.Close()

	v := vipertools.MustNew()

	params, ok, err := findProjectConfigFile(
		t.Context(), v, dir, heartbeat.FileType, false,
		func(_ context.Context, _ *viper.Viper, _ paramspkg.FlagReadOrder) (paramspkg.Params, error) {
			return paramspkg.Params{}, nil
		},
	)
	require.NoError(t, err)

	assert.False(t, ok)
	assert.Equal(t, paramspkg.Params{}, params)
}

func TestFindProjectConfigFile_NotFileType(t *testing.T) {
	params, ok, err := findProjectConfigFile(t.Context(), nil, "", heartbeat.AppType, false, nil)
	require.NoError(t, err)

	assert.False(t, ok)
	assert.Equal(t, paramspkg.Params{}, params)
}

func TestFindProjectConfigFile_IsUnsavedEntity(t *testing.T) {
	params, ok, err := findProjectConfigFile(t.Context(), nil, "", heartbeat.FileType, true, nil)
	require.NoError(t, err)

	assert.False(t, ok)
	assert.Equal(t, paramspkg.Params{}, params)
}

func TestFindProjectConfigFile_ParamsLoader_Err(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "src", "folder-1", "folder-2", "folder-3")

	err := os.MkdirAll(dir, os.FileMode(int(0700)))
	require.NoError(t, err)

	tmpFile, err := os.OpenFile(filepath.Join(dir, "some-entity.go"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	tmpProjectFile, err := os.OpenFile(filepath.Join(tmpDir, "src", ".wakatime"), os.O_RDONLY|os.O_CREATE, 0700)
	require.NoError(t, err)

	defer func() {
		tmpFile.Close()
		tmpProjectFile.Close()
	}()

	v := vipertools.MustNew()

	params, ok, err := findProjectConfigFile(
		t.Context(), v, dir, heartbeat.FileType, false,
		func(_ context.Context, _ *viper.Viper, _ paramspkg.FlagReadOrder) (paramspkg.Params, error) {
			return paramspkg.Params{}, errors.New("fail")
		},
	)
	require.EqualError(t, err, "failed to load project-level parameters from "+tmpProjectFile.Name()+": fail")

	assert.False(t, ok)
	assert.Equal(t, paramspkg.Params{}, params)
}

func TestProjectViper(t *testing.T) {
	dir := t.TempDir()

	global := filepath.Join(dir, ".wakatime.cfg")
	require.NoError(t, os.WriteFile(global,
		[]byte("[settings]\napi_key = global-key\ntimeout = 30\nhide_file_names = true\n"), 0o600))

	project := filepath.Join(dir, ".wakatime")
	require.NoError(t, os.WriteFile(project, []byte("[settings]\nhide_branch_names = true\n"), 0o600))

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String("key", "", "")
	flags.Int("timeout", 120, "")
	flags.Bool("hide-file-names", false, "")
	require.NoError(t, flags.Parse([]string{"--key", "flag-key"}))

	v := vipertools.MustNew()
	require.NoError(t, v.BindPFlags(flags))
	v.SetConfigType("ini")
	v.SetConfigFile(global)
	require.NoError(t, v.MergeInConfig())

	projectV, err := projectViper(v, project)
	require.NoError(t, err)

	// the explicit flag still beats the global config the project file leaves alone
	assert.Equal(t, "flag-key", projectV.GetString("key"))
	assert.False(t, projectV.IsSet("settings.api_key"))

	// unset flags are left out, so their defaults cannot hide global config
	assert.False(t, projectV.IsSet("hide-file-names"))
	assert.True(t, projectV.GetBool("settings.hide_file_names"))
	assert.False(t, projectV.IsSet("timeout"))
	assert.Equal(t, 30, projectV.GetInt("settings.timeout"))

	// the project file is layered on top
	assert.True(t, projectV.GetBool("settings.hide_branch_names"))

	// the command-level viper is not modified
	assert.Equal(t, "global-key", v.GetString("settings.api_key"))
	assert.False(t, v.IsSet("settings.hide_branch_names"))
}
