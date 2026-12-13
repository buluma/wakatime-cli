package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/log"
)

// Codex often edits files through shell commands (heredocs, sed -i, scripts),
// which leave no diff in the transcript. The commits it makes do leave their
// summary line ("[branch sha] subject"), and the commit's own diff is a
// baseline that survives the worktree being removed, because worktrees share
// the repository's objects. So shell edits are counted when Codex commits them.

const codexGitTimeout = 5 * time.Second

var (
	// codexCommitSummary matches git commit's summary line, such as
	// "[feat/x 1a2b3c4] subject", "[main (root-commit) 1a2b3c4] subject" or
	// "[detached HEAD 1a2b3c4] subject".
	codexCommitSummary = regexp.MustCompile(`(?m)^\[([^\]\n]+?) ([0-9a-f]{7,40})\] `)
	// codexCommitCommand matches a git commit invocation, so output that only
	// looks like a commit summary (cherry-pick, rebase, printed logs) is ignored.
	codexCommitCommand = regexp.MustCompile(`\bgit\b[^\n;&|]*\bcommit\b`)
	// codexCommandDir matches directories a command switches to: cd DIR and git -C DIR.
	codexCommandDir = regexp.MustCompile(`(?:^|[\s;&|(])(?:cd|git\s+-C)\s+("[^"\n]+"|'[^'\n]+'|[^\s;&|()]+)`)
)

type (
	codexItem struct {
		Type             string          `json:"type"`
		Command          json.RawMessage `json:"command"`
		Cwd              string          `json:"cwd"`
		AggregatedOutput string          `json:"aggregated_output"`
	}

	codexCommit struct {
		branch string
		sha    string
		amend  bool
	}

	codexCommitRepo struct {
		dir       string
		sha       string
		commonDir string
		toplevel  string
	}

	codexNumstat struct {
		path      string
		additions int
		deletions int
	}
)

// handleShellCommits turns commits made by a completed Codex shell command
// into file heartbeats. It reports whether the line was a command execution.
func (g Codex) handleShellCommits(
	logger *log.Logger,
	transcript string,
	logLine codexLogLine,
	session codexSessionState,
	state *codexParseState,
) (Heartbeats, bool) {
	if logLine.Payload == nil || logLine.Payload.Item == nil || logLine.Payload.Item.Type != "CommandExecution" {
		return nil, false
	}

	if logLine.Timestamp.IsZero() || !timestampAtOrAfterCutoff(logLine.Timestamp, g.After) {
		return nil, true
	}

	item := logLine.Payload.Item
	command := codexItemCommand(item.Command)

	commits := codexCommits(command, item.AggregatedOutput)
	if len(commits) == 0 {
		return nil, true
	}

	cwd := codexItemCwd(item.Cwd)
	if cwd == "" {
		cwd = session.cwd
	}

	state.loadPatchedFilesBefore(logger, transcript)

	if state.lastCommits == nil {
		state.lastCommits = make(map[string]string)
	}

	var heartbeats Heartbeats

	for _, commit := range commits {
		repo, ok := codexResolveCommit(logger, codexCommandDirs(command, cwd), commit.sha)
		if !ok {
			continue
		}

		key := repo.commonDir + "\x00" + commit.branch
		previous := state.lastCommits[key]
		state.lastCommits[key] = repo.sha

		commitRange := []string{repo.sha}

		if commit.amend {
			if previous == "" {
				// Without the commit it replaced, the amended diff would count
				// the original commit's lines a second time.
				continue
			}

			commitRange = []string{previous, repo.sha}
		}

		changes, err := codexGitNumstat(repo.dir, commitRange...)
		if err != nil {
			logger.Debugf("failed reading codex commit %s in %q: %s", repo.sha, repo.dir, err)
			continue
		}

		root := codexBranchWorktree(repo.dir, commit.branch, repo.toplevel)

		for _, change := range changes {
			if state.patchedFile(change.path) {
				continue
			}

			file := filepath.Join(root, filepath.FromSlash(change.path))
			h := g.heartbeat(file, session.id, logLine.Timestamp, session.version,
				codexAgentVersion(state.model, state.reasoningEffort), session.source,
				g.UserAgents, g.FallbackUserAgent, change.additions, change.deletions, heartbeat.AITokens{})

			if _, err := os.Stat(file); err != nil {
				h.IsUnsavedEntity = true
			}

			heartbeats = append(heartbeats, h)
		}
	}

	return heartbeats, true
}

// codexCommits returns the commits a git commit command reported creating.
func codexCommits(command string, output string) []codexCommit {
	if !codexCommitCommand.MatchString(command) {
		return nil
	}

	var commits []codexCommit

	for _, match := range codexCommitSummary.FindAllStringSubmatch(output, -1) {
		commits = append(commits, codexCommit{
			branch: strings.TrimSuffix(match[1], " (root-commit)"),
			sha:    match[2],
			amend:  strings.Contains(command, "--amend"),
		})
	}

	return commits
}

func codexItemCommand(raw json.RawMessage) string {
	var parts []string
	if json.Unmarshal(raw, &parts) == nil {
		return strings.Join(parts, " ")
	}

	var command string

	_ = json.Unmarshal(raw, &command)

	return command
}

func codexItemCwd(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if !strings.HasPrefix(cwd, "file://") {
		return cwd
	}

	parsed, err := url.Parse(cwd)
	if err != nil {
		return ""
	}

	// Windows paths arrive as file:///C:/Users/me/repo.
	path := parsed.Path
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}

	return filepath.FromSlash(path)
}

// codexCommandDirs lists the directories a commit could have run in, the most
// recently entered first and the command's working directory last.
func codexCommandDirs(command string, cwd string) []string {
	matches := codexCommandDir.FindAllStringSubmatch(command, -1)
	dirs := make([]string, 0, len(matches)+1)

	for i := len(matches) - 1; i >= 0; i-- {
		dir := strings.Trim(matches[i][1], `"'`)

		if rest, ok := strings.CutPrefix(dir, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				continue
			}

			dir = filepath.Join(home, rest)
		}

		if !filepath.IsAbs(dir) {
			if cwd == "" {
				continue
			}

			dir = filepath.Join(cwd, dir)
		}

		dirs = append(dirs, dir)
	}

	if cwd != "" {
		dirs = append(dirs, cwd)
	}

	return dirs
}

func codexResolveCommit(logger *log.Logger, dirs []string, sha string) (codexCommitRepo, bool) {
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}

		out, err := codexGit(dir, "rev-parse", "--git-common-dir", "--show-toplevel", sha+"^{commit}")
		if err != nil {
			continue
		}

		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) != 3 {
			continue
		}

		commonDir := lines[0]
		if !filepath.IsAbs(commonDir) {
			commonDir = filepath.Join(dir, commonDir)
		}

		return codexCommitRepo{dir: dir, commonDir: filepath.Clean(commonDir), toplevel: lines[1], sha: lines[2]}, true
	}

	logger.Debugf("codex commit %s not found in %q", sha, dirs)

	return codexCommitRepo{}, false
}

// codexGitNumstat lists line counts per file of one commit, or between two
// commits. Merge commits list nothing, as their changes came from elsewhere.
func codexGitNumstat(dir string, commits ...string) ([]codexNumstat, error) {
	args := append([]string{"diff-tree", "--no-commit-id", "--numstat", "-r", "-z", "--root"}, commits...)

	out, err := codexGit(dir, args...)
	if err != nil {
		return nil, err
	}

	var changes []codexNumstat

	for record := range strings.SplitSeq(string(out), "\x00") {
		fields := strings.SplitN(record, "\t", 3)
		if len(fields) != 3 || fields[2] == "" {
			continue
		}

		additions, addErr := strconv.Atoi(fields[0])
		deletions, delErr := strconv.Atoi(fields[1])

		if addErr != nil || delErr != nil {
			// Binary files report "-" counts.
			continue
		}

		changes = append(changes, codexNumstat{path: fields[2], additions: additions, deletions: deletions})
	}

	return changes, nil
}

// codexBranchWorktree returns the checkout of branch when it still exists,
// so the heartbeat's file has that worktree's branch, else the toplevel.
func codexBranchWorktree(dir string, branch string, toplevel string) string {
	out, err := codexGit(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return toplevel
	}

	var worktree string

	for line := range strings.SplitSeq(string(out), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			worktree = path
		} else if line == "branch refs/heads/"+branch && worktree != "" {
			if info, err := os.Stat(worktree); err == nil && info.IsDir() {
				return worktree
			}
		}
	}

	return toplevel
}

func codexGit(dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), codexGitTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) // nolint:gosec
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")

	return cmd.Output()
}

// trackPatchedFiles records files Codex edited through apply_patch, whose
// lines are already counted, so their commits are not counted again.
func (s *codexParseState) trackPatchedFiles(payload *codexPayload, cwd string) {
	if payload == nil {
		return
	}

	for _, input := range codexPatchInputs(*payload) {
		if s.patchedFiles == nil {
			s.patchedFiles = make(map[string]bool)
		}

		for _, file := range codexPatchFiles(input, cwd) {
			s.patchedFiles[filepath.Clean(file)] = true
		}
	}
}

func codexPatchFiles(input string, cwd string) []string {
	var files []string

	for line := range strings.SplitSeq(input, "\n") {
		if file := codexFilePath(cwd, line); file != "" {
			files = append(files, file)
		} else if file := codexMoveFilePath(cwd, line); file != "" {
			files = append(files, file)
		}
	}

	return files
}

// patchedFile reports whether the repository-relative path was edited through
// apply_patch in this session. Paths are matched by suffix, because patches
// may name the file in another worktree of the same repository.
func (s *codexParseState) patchedFile(path string) bool {
	path = filepath.FromSlash(path)

	for file := range s.patchedFiles {
		if file == path || strings.HasSuffix(file, string(filepath.Separator)+path) {
			return true
		}
	}

	return false
}

// loadPatchedFilesBefore reads the patches in the part of the transcript an
// incremental parse skipped, once per parse, so an apply_patch counted by an
// earlier sync is not counted again when it is committed.
func (s *codexParseState) loadPatchedFilesBefore(logger *log.Logger, transcript string) {
	if s.patchedFilesLoaded || s.start <= 0 {
		return
	}

	s.patchedFilesLoaded = true

	fh, err := os.Open(filepath.Clean(transcript)) // nolint:gosec
	if err != nil {
		logger.Debugf("failed reopening codex transcript %q: %s", transcript, err)
		return
	}
	defer fh.Close() // nolint:errcheck,gosec

	reader := bufio.NewReaderSize(io.LimitReader(fh, s.start), 64*1024)

	for {
		line, readErr := grokBuildReadJSONLLine(reader, maxTranscriptLineSize)

		// Patches are only in tool calls, which name the tool; skip the rest unparsed.
		if readErr == nil || errors.Is(readErr, io.EOF) {
			if bytes.Contains(line, []byte(`apply_patch`)) {
				var logLine codexLogLine
				if json.Unmarshal(line, &logLine) == nil {
					s.trackPatchedFiles(logLine.Payload, "")
				}
			}
		}

		if readErr != nil && !errors.Is(readErr, errGrokBuildLineTooLong) {
			return
		}
	}
}
