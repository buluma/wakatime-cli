package ai_test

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
	"github.com/wakatime/wakatime-cli/pkg/ai"
)

func TestCodexParse_CountsLinesFromShellCommits(t *testing.T) {
	setupCodexTestHome(t)

	repo := codexTestGitRepo(t)
	codexTestWriteFile(t, repo, "notes.txt", "one\ntwo\nthree\n")
	codexTestWriteFile(t, repo, "base.txt", "base\nchanged\n")
	sha := codexTestCommit(t, repo, "shell edit")

	writeCodexTestTranscript(t, "session.jsonl",
		codexTestSessionMeta(t, "/elsewhere"),
		codexTestCommandLine(t, "2026-10-03T07:01:00Z", repo,
			"cat > notes.txt <<'EOF'\none\nEOF\ngit add -A && git commit -m 'shell edit'",
			"[main "+sha[:7]+"] shell edit\n 2 files changed, 4 insertions(+), 1 deletion(-)\n"),
	)

	got, err := (ai.Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Parse(context.Background())
	require.NoError(t, err)

	changes := codexTestLineChanges(got)
	assert.Equal(t, map[string]int{
		filepath.Join(repo, "base.txt"):  1,
		filepath.Join(repo, "notes.txt"): 3,
	}, changes)

	for _, h := range got {
		require.NotNil(t, h.IsWrite)
		assert.True(t, *h.IsWrite)
		assert.Equal(t, float64(time.Date(2026, 10, 3, 7, 1, 0, 0, time.UTC).Unix()), h.Time)
	}
}

func TestCodexParse_ShellCommitSkipsFilesCountedByApplyPatch(t *testing.T) {
	setupCodexTestHome(t)

	repo := codexTestGitRepo(t)
	codexTestWriteFile(t, repo, "patched.go", "package demo\n")
	codexTestWriteFile(t, repo, "shell.go", "package demo\n\nconst x = 1\n")
	sha := codexTestCommit(t, repo, "mixed edit")

	writeCodexTestTranscript(t, "session.jsonl",
		codexTestSessionMeta(t, repo),
		`{"timestamp":"2026-10-03T07:00:30Z","type":"response_item","payload":{"type":"custom_tool_call",`+
			`"name":"apply_patch","call_id":"patch-1",`+
			`"input":"*** Begin Patch\n*** Add File: patched.go\n+package demo\n*** End Patch"}}`,
		`{"timestamp":"2026-10-03T07:00:31Z","type":"response_item","payload":{"type":"custom_tool_call_output",`+
			`"call_id":"patch-1","output":"Done"}}`,
		codexTestCommandLine(t, "2026-10-03T07:01:00Z", repo, "git commit -am 'mixed edit'",
			"[main "+sha+"] mixed edit\n"),
	)

	got, err := (ai.Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Parse(context.Background())
	require.NoError(t, err)

	assert.Equal(t, map[string]int{
		filepath.Join(repo, "patched.go"): 1,
		filepath.Join(repo, "shell.go"):   3,
	}, codexTestLineChanges(got))
}

func TestCodexParse_ShellCommitIgnoresOutputWithoutCommitCommand(t *testing.T) {
	setupCodexTestHome(t)

	repo := codexTestGitRepo(t)
	codexTestWriteFile(t, repo, "notes.txt", "one\n")
	sha := codexTestCommit(t, repo, "someone else")

	writeCodexTestTranscript(t, "session.jsonl",
		codexTestSessionMeta(t, repo),
		codexTestCommandLine(t, "2026-10-03T07:01:00Z", repo, "git cherry-pick "+sha,
			"[main "+sha[:7]+"] someone else\n"),
		codexTestCommandLine(t, "2026-10-03T07:02:00Z", repo, "git commit --amend --no-edit",
			"[main "+sha[:7]+"] someone else\n"),
		codexTestCommandLine(t, "2026-10-03T07:03:00Z", repo, "git commit -m x",
			"[main 0000000] not a real commit\n"),
	)

	got, err := (ai.Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Parse(context.Background())
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestCodexParse_ShellCommitAmendCountsOnlyTheAmendment(t *testing.T) {
	setupCodexTestHome(t)

	repo := codexTestGitRepo(t)
	codexTestWriteFile(t, repo, "notes.txt", "one\n")
	first := codexTestCommit(t, repo, "first")
	codexTestWriteFile(t, repo, "notes.txt", "one\ntwo\nthree\n")
	codexTestGit(t, repo, "add", "-A")
	codexTestGit(t, repo, "commit", "-q", "--amend", "-m", "first")
	amended := strings.TrimSpace(codexTestGit(t, repo, "rev-parse", "HEAD"))

	writeCodexTestTranscript(t, "session.jsonl",
		codexTestSessionMeta(t, repo),
		codexTestCommandLine(t, "2026-10-03T07:01:00Z", repo, "git commit -m first", "[main "+first[:7]+"] first\n"),
		codexTestCommandLine(t, "2026-10-03T07:02:00Z", repo, "git commit --amend --no-edit",
			"[main "+amended[:7]+"] first\n"),
	)

	got, err := (ai.Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Parse(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, 1, *got[0].AILineChanges)
	assert.Equal(t, 2, *got[1].AILineChanges)
}

func TestCodexParse_CountsEachShellCommitOnABranch(t *testing.T) {
	setupCodexTestHome(t)

	repo := codexTestGitRepo(t)
	codexTestWriteFile(t, repo, "notes.txt", "one\n")
	first := codexTestCommit(t, repo, "first")
	codexTestWriteFile(t, repo, "notes.txt", "one\ntwo\nthree\n")
	second := codexTestCommit(t, repo, "second")

	writeCodexTestTranscript(t, "session.jsonl",
		codexTestSessionMeta(t, repo),
		codexTestCommandLine(t, "2026-10-03T07:01:00Z", repo, "git commit -m first", "[main "+first[:7]+"] first\n"),
		codexTestCommandLine(t, "2026-10-03T07:02:00Z", repo, "git commit -m second", "[main "+second[:7]+"] second\n"),
	)

	got, err := (ai.Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Parse(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, 1, *got[0].AILineChanges)
	assert.Equal(t, 2, *got[1].AILineChanges)
}

func TestCodexParse_ShellCommitFindsRepoFromCdInCommand(t *testing.T) {
	setupCodexTestHome(t)

	repo := codexTestGitRepo(t)
	codexTestWriteFile(t, repo, "notes.txt", "one\ntwo\n")
	sha := codexTestCommit(t, repo, "elsewhere")

	writeCodexTestTranscript(t, "session.jsonl",
		codexTestSessionMeta(t, "/elsewhere"),
		codexTestCommandLine(t, "2026-10-03T07:01:00Z", t.TempDir(), "cd "+repo+" && git commit -am elsewhere",
			"[main "+sha[:7]+"] elsewhere\n"),
	)

	got, err := (ai.Codex{After: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Parse(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]int{filepath.Join(repo, "notes.txt"): 2}, codexTestLineChanges(got))
}

func codexTestCommandLine(t *testing.T, timestamp string, cwd string, command string, output string) string {
	t.Helper()

	line, err := json.Marshal(map[string]any{
		"timestamp": timestamp,
		"type":      "event_msg",
		"payload": map[string]any{
			"type":    "item_completed",
			"turn_id": "turn",
			"item": map[string]any{
				"type":              "CommandExecution",
				"command":           []string{"/bin/zsh", "-lc", command},
				"cwd":               codexTestFileURI(cwd),
				"aggregated_output": output,
				"exit_code":         0,
				"status":            "completed",
			},
		},
	})
	require.NoError(t, err)

	return string(line)
}

func codexTestSessionMeta(t *testing.T, cwd string) string {
	t.Helper()

	line, err := json.Marshal(map[string]any{
		"timestamp": "2026-10-03T07:00:00Z",
		"type":      "session_meta",
		"payload":   map[string]any{"id": "session", "cwd": cwd},
	})
	require.NoError(t, err)

	return string(line)
}

// codexTestFileURI builds the file URI Codex records as a command's cwd,
// such as file:///Users/me/repo or file:///C:/Users/me/repo.
func codexTestFileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}).String()
}

func codexTestLineChanges(heartbeats ai.Heartbeats) map[string]int {
	changes := map[string]int{}

	for _, h := range heartbeats {
		if h.AILineChanges != nil {
			changes[h.Entity] += *h.AILineChanges
		}
	}

	return changes
}

func codexTestGitRepo(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	codexTestGit(t, repo, "init", "-q", "-b", "main")
	codexTestGit(t, repo, "config", "user.email", "test@example.com")
	codexTestGit(t, repo, "config", "user.name", "Test")
	codexTestGit(t, repo, "config", "commit.gpgsign", "false")
	codexTestWriteFile(t, repo, "base.txt", "base\n")
	codexTestCommit(t, repo, "base")

	return repo
}

func codexTestWriteFile(t *testing.T, repo string, name string, contents string) {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(contents), 0o600))
}

func codexTestCommit(t *testing.T, repo string, message string) string {
	t.Helper()

	codexTestGit(t, repo, "add", "-A")
	codexTestGit(t, repo, "commit", "-q", "-m", message)

	return strings.TrimSpace(codexTestGit(t, repo, "rev-parse", "HEAD"))
}

func codexTestGit(t *testing.T, repo string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	return string(out)
}
