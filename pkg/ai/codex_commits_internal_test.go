package ai

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexParseTranscriptFrom_ShellCommitSkipsFilesPatchedBeforeStart(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))

		return strings.TrimSpace(string(out))
	}

	git("init", "-q", "-b", "main")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test")
	git("config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "patched.go"), []byte("package demo\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "shell.go"), []byte("package demo\n\nvar x = 1\n"), 0o600))
	git("add", "-A")
	git("commit", "-q", "-m", "work")
	sha := git("rev-parse", "HEAD")

	cwd := &url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(repo), "/")}

	command, err := json.Marshal(map[string]any{
		"timestamp": "2026-10-03T07:05:00Z",
		"type":      "event_msg",
		"payload": map[string]any{"type": "item_completed", "item": map[string]any{
			"type":              "CommandExecution",
			"command":           []string{"/bin/zsh", "-lc", "git commit -am work"},
			"cwd":               cwd.String(),
			"aggregated_output": "[main " + sha[:7] + "] work\n",
		}},
	})
	require.NoError(t, err)

	meta, err := json.Marshal(map[string]any{
		"timestamp": "2026-10-03T07:00:00Z",
		"type":      "session_meta",
		"payload":   map[string]any{"id": "session", "cwd": repo},
	})
	require.NoError(t, err)

	earlier := strings.Join([]string{
		string(meta),
		`{"timestamp":"2026-10-03T07:01:00Z","type":"response_item","payload":{"type":"custom_tool_call",` +
			`"name":"apply_patch","call_id":"patch-1",` +
			`"input":"*** Begin Patch\n*** Add File: patched.go\n+package demo\n*** End Patch"}}`,
		`{"timestamp":"2026-10-03T07:01:01Z","type":"response_item","payload":{"type":"custom_tool_call_output",` +
			`"call_id":"patch-1","output":"Done"}}`,
	}, "\n") + "\n"

	transcript := filepath.Join(t.TempDir(), "rollout-2026-10-03T07-00-00-session.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte(earlier+string(command)+"\n"), 0o600))

	got, err := (Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).
		parseTranscriptFrom(context.Background(), transcript, int64(len(earlier)))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, filepath.Join(repo, "shell.go"), got[0].Entity)
	assert.Equal(t, 3, *got[0].AILineChanges)
}
