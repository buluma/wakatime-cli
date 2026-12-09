package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures below mirror the structure of real Claude Code transcripts
// (streamed assistant content blocks repeating one message id and usage,
// Bash results with empty output, agent results, sub-agent transcripts that
// share the parent session id) with synthetic content.

type claudeTestUsage struct {
	input, cacheWrite, cacheRead, output int64
}

func (u *claudeTestUsage) add(o claudeTestUsage) {
	u.input += o.input
	u.cacheWrite += o.cacheWrite
	u.cacheRead += o.cacheRead
	u.output += o.output
}

type claudeTestTranscript struct {
	t       *testing.T
	session string
	clock   *time.Time
	lines   []string
	total   claudeTestUsage
	nextID  int
}

// Transcripts written concurrently (a session and its sub-agents) share one
// clock, as lines are stamped when they are logged.
func newClaudeTestTranscript(t *testing.T, session string, clock *time.Time) *claudeTestTranscript {
	return &claudeTestTranscript{t: t, session: session, clock: clock}
}

func (c *claudeTestTranscript) line(fields map[string]any) {
	c.t.Helper()

	*c.clock = c.clock.Add(time.Second)
	fields["timestamp"] = c.clock.Format(time.RFC3339Nano)
	fields["sessionId"] = c.session
	fields["version"] = "2.1.90"
	fields["cwd"] = "/workspace/project"

	raw, err := json.Marshal(fields)
	require.NoError(c.t, err)

	c.lines = append(c.lines, string(raw))
}

func (c *claudeTestTranscript) prompt(text string) {
	c.line(map[string]any{"type": "user", "isSidechain": false,
		"message": map[string]any{"role": "user", "content": text}})
}

// assistant logs one API response as Claude Code does: one line per content
// block, every line repeating the message id and the final usage.
func (c *claudeTestTranscript) assistant(usage claudeTestUsage, blocks ...string) {
	c.nextID++
	id := fmt.Sprintf("msg_%s_%d", c.session, c.nextID)

	for _, block := range blocks {
		c.line(map[string]any{"type": "assistant", "message": map[string]any{
			"id": id, "role": "assistant", "model": "claude-opus-5-5",
			"content": []map[string]any{{"type": block}},
			"usage": map[string]any{
				"input_tokens":                usage.input,
				"cache_creation_input_tokens": usage.cacheWrite,
				"cache_read_input_tokens":     usage.cacheRead,
				"output_tokens":               usage.output,
			},
		}})
	}

	c.total.add(usage)
}

func (c *claudeTestTranscript) toolResult(result map[string]any) {
	c.line(map[string]any{"type": "user", "toolUseResult": result,
		"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result"}}}})
}

func (c *claudeTestTranscript) bashNoOutput() {
	c.toolResult(map[string]any{"stdout": "", "stderr": "", "interrupted": false,
		"isImage": false, "noOutputExpected": true})
}

func (c *claudeTestTranscript) edit(path string) {
	c.toolResult(map[string]any{"filePath": path, "oldString": "a", "newString": "a\nb",
		"originalFile": "a", "structuredPatch": []map[string]any{{"oldLines": 1, "newLines": 2}}})
}

func (c *claudeTestTranscript) agentResult() {
	c.toolResult(map[string]any{"agentId": "a1", "agentType": "general-purpose",
		"content": []map[string]any{{"type": "text", "text": "done"}}})
}

// turn appends a realistic prompt → tool loop → final answer exchange.
func (c *claudeTestTranscript) turn(n int) {
	base := int64(n) * 1000
	c.prompt(fmt.Sprintf("do step %d", n))
	c.assistant(claudeTestUsage{3, 900 + base, 20000 + base, 40}, "thinking", "text", "tool_use")
	c.bashNoOutput()
	c.assistant(claudeTestUsage{1, 300, 21000 + base, 30}, "tool_use", "tool_use")
	c.edit("/workspace/project/main.go")
	c.agentResult()
	c.assistant(claudeTestUsage{1, 200, 22000 + base, 120}, "text")
}

func (c *claudeTestTranscript) write(path string) {
	c.t.Helper()

	require.NoError(c.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(c.t, os.WriteFile(path, []byte(strings.Join(c.lines, "\n")+"\n"), 0o600))
}

func claudeTestClock() *time.Time {
	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	return &start
}

type claudeTestSync struct {
	t      *testing.T
	v      *viper.Viper
	global time.Time
}

func newClaudeTestSync(t *testing.T) *claudeTestSync {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))

	v := viper.New()
	v.Set("internal-config", filepath.Join(t.TempDir(), "wakatime-internal.cfg"))

	return &claudeTestSync{t: t, v: v, global: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
}

func (*claudeTestSync) path(parts ...string) string {
	return filepath.Join(append([]string{os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-workspace-project"}, parts...)...)
}

// run mirrors one parseAIHeartbeats pass for the Claude parser.
func (s *claudeTestSync) run() claudeTestUsage {
	s.t.Helper()

	ctx := context.Background()

	checkpoints, err := loadSyncCheckpoints(ctx, s.v, s.global)
	require.NoError(s.t, err)

	state := checkpoints.parser("Claude", s.global)
	parser := Claude{After: state.discoveryAfter(), checkpoint: state}

	heartbeats, err := parser.Parse(ctx)
	require.NoError(s.t, err)

	heartbeats = state.filter(heartbeats)
	checkpoints.PreviousGlobal = s.global

	var got claudeTestUsage

	for _, h := range heartbeats {
		got.add(claudeTestUsage{h.AIInputTokens, h.AICacheWriteTokens, h.AICachedInputTokens, h.AIOutputTokens})

		if stamp := heartbeatTime(h.Time); stamp.After(checkpoints.Global) {
			checkpoints.Global = stamp
		}
	}

	require.NoError(s.t, checkpoints.save())

	s.global = checkpoints.Global

	return got
}

func TestClaudeParse_TokenTotalsMatchTranscript(t *testing.T) {
	sync := newClaudeTestSync(t)

	main := newClaudeTestTranscript(t, "s1", claudeTestClock())
	for n := range 5 {
		main.turn(n)
	}

	main.write(sync.path("s1.jsonl"))

	assert.Equal(t, main.total, sync.run())
	assert.Equal(t, claudeTestUsage{}, sync.run(), "an unchanged transcript adds nothing")
}

func TestClaudeParse_TokenTotalsMatchTranscriptAcrossIncrementalSyncs(t *testing.T) {
	sync := newClaudeTestSync(t)
	path := sync.path("s1.jsonl")

	main := newClaudeTestTranscript(t, "s1", claudeTestClock())

	var got claudeTestUsage

	for n := range 6 {
		main.turn(n)

		if n%2 == 1 {
			// Sync mid-turn too: usage logged after the last heartbeat-producing line.
			main.assistant(claudeTestUsage{2, 50, 5000, 10}, "thinking", "text")
		}

		main.write(path)
		got.add(sync.run())
		assert.Equal(t, main.total, got, "after sync %d", n)
	}
}

func TestClaudeParse_TokenTotalsIncludeSubagentTranscripts(t *testing.T) {
	sync := newClaudeTestSync(t)
	clock := claudeTestClock()
	main := newClaudeTestTranscript(t, "s1", clock)
	sub := newClaudeTestTranscript(t, "s1", clock)

	var got claudeTestUsage

	for n := range 3 {
		main.turn(n)
		main.assistant(claudeTestUsage{1, 100, 23000, 20}, "tool_use")
		sub.prompt("sub-agent task")
		sub.assistant(claudeTestUsage{5, 1000, 3000, 70}, "thinking", "tool_use")
		sub.bashNoOutput()
		sub.assistant(claudeTestUsage{1, 100, 4000, 90}, "text")
		main.write(sync.path("s1.jsonl"))
		sub.write(sync.path("s1", "subagents", "agent-a1.jsonl"))
		got.add(sync.run())
		main.agentResult()
		main.write(sync.path("s1.jsonl"))
		sub.write(sync.path("s1", "subagents", "agent-a1.jsonl"))
		got.add(sync.run())
	}

	want := main.total
	want.add(sub.total)
	assert.Equal(t, want, got)
}

func TestClaudeParse_TokenTotalsForTranscriptLargerThanLineBudget(t *testing.T) {
	sync := newClaudeTestSync(t)
	path := sync.path("s1.jsonl")

	main := newClaudeTestTranscript(t, "s1", claudeTestClock())
	main.turn(0)

	padding := strings.Repeat("x", 1024*1024)
	for range 12 {
		main.line(map[string]any{"type": "attachment", "attachment": padding})
	}

	main.turn(1)
	main.write(path)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Greater(t, info.Size(), int64(maxTranscriptLineSize))

	got := sync.run()
	assert.Equal(t, main.total, got, "first sync reads the whole transcript")

	// Grow by more than the line budget between syncs.
	for range 12 {
		main.line(map[string]any{"type": "attachment", "attachment": padding})
	}

	main.turn(2)
	main.write(path)

	got.add(sync.run())
	assert.Equal(t, main.total, got, "every appended byte is read")
}
