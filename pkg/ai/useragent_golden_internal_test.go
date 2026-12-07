package ai

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUserAgentComposition_Golden pins every outgoing AI user agent produced
// by the attribution helpers across a matrix of plugin chains, fallbacks,
// models and agents, including a second composition over each result. Set
// WAKATIME_UPDATE_GOLDEN=1 to regenerate testdata/useragent_composition.golden
// after an intended change, and review the diff.
func TestUserAgentComposition_Golden(t *testing.T) {
	got := userAgentCompositionCorpus()
	golden := filepath.Join("testdata", "useragent_composition.golden")

	if os.Getenv("WAKATIME_UPDATE_GOLDEN") == "1" {
		require.NoError(t, os.WriteFile(golden, []byte(got), 0o600))
	}

	expected, err := os.ReadFile(golden)
	require.NoError(t, err)

	assert.Equal(t, string(expected), got)
}

func userAgentCompositionCorpus() string {
	const (
		entity = "/repo/main.go"
		other  = "/repo/other.go"
	)

	chains := []string{
		"",
		"wakatime/v1.0.0 (darwin-24.0.0-arm64) go1.22.0 vscode/1.90.0 vscode-wakatime/24.0.0",
		"claude/4.1 cursor/1.2.0 vscode-wakatime/24.0.0",
		"claude-code/2.0.0",
		"gpt/5 claude-code/2.0.0",
		"macos-wakatime/5.0.0 Xcode/16.0",
		"vscode/1.90.0 codex-vscode/0.162.0 vscode-wakatime/24.0.0",
		"github-copilot-cli/1.0.0 copilot/1.0.0",
		"sonnet/4.5 vscode/1.90.0 vscode-wakatime/24.0.0",
	}

	fallbacks := []string{
		"",
		"vscode/1.90.0 vscode-wakatime/24.0.0",
		"claude-code/2.0.0",
	}

	models := []struct{ model, complexity string }{
		{"", ""},
		{"claude-opus-4-1", ""},
		{"claude-sonnet-4-5", "high"},
		{"openai/gpt-5", ""},
	}

	agents := []string{
		"",
		"Claude Code",
		"Cursor",
		"Grok Build/1.2.3",
		"github-copilot-cli/1.0.0 copilot/1.0.0",
		"Antigravity CLI",
	}

	cursorModels := []string{"", "claude-4.5-sonnet", "gpt-5", "default"}

	var b strings.Builder

	line := func(format string, args ...any) {
		fmt.Fprintf(&b, format+"\n", args...)
	}

	for _, chain := range chains {
		for _, fallback := range fallbacks {
			for _, mapped := range []bool{true, false} {
				userAgents := map[string]string{}
				if mapped && chain != "" {
					userAgents[entity] = chain
				}

				if fallback != "" && !mapped {
					userAgents[other] = fallback
				}

				line("## chain=%q fallback=%q mapped=%t", chain, fallback, mapped)

				for _, agent := range agents {
					first := aiUserAgent(entity, userAgents, fallback, agent)
					second := aiUserAgent(entity, map[string]string{entity: first}, fallback, agent)
					line("aiUserAgent agent=%q -> %q -> %q", agent, first, second)
				}

				for _, m := range models {
					for _, agent := range agents {
						first := aiUserAgentWithModelAndEditor(entity, userAgents, fallback, m.model, m.complexity, agent)
						second := aiUserAgentWithModelAndEditor(
							entity, map[string]string{entity: first}, fallback, m.model, m.complexity, agent)
						switched := aiUserAgentWithModelAndEditor(
							entity, map[string]string{entity: first}, fallback, "gpt-5", "", agent)
						line("withModel model=%q/%q agent=%q -> %q -> %q switch %q",
							m.model, m.complexity, agent, first, second, switched)
					}
				}

				for _, model := range cursorModels {
					cursor := Cursor{}
					cursor.UserAgents = userAgents
					cursor.FallbackUserAgent = fallback
					first := cursor.userAgent(entity, model)
					line("cursor model=%q -> %q merged %q first %q",
						model, first, cursorUserAgentWithModel(chain, cursorModelUserAgentToken(model)),
						firstUserAgentToken(first))
				}

				for _, m := range models {
					for _, ide := range []bool{true, false} {
						claude := Claude{}
						claude.UserAgents = userAgents
						claude.FallbackUserAgent = fallback
						line("claude model=%q/%q ide=%t -> %q",
							m.model, m.complexity, ide, claude.userAgent(entity, "2.0.0", m.model, m.complexity, ide))
					}
				}
			}
		}
	}

	return b.String()
}
