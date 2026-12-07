package ai

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAIAttribution_RoundTripKeepsHeaderAndProducts(t *testing.T) {
	userAgent := "wakatime/v1.0.0 (linux (x86 64)) go1.22.0 neovim/0.10.0 vim-wakatime/11.0.0"

	assert.Equal(t, userAgent, parseAIAttribution(userAgent).String())
}

func TestAIAttribution_CustomEditorKeepsHostSlot(t *testing.T) {
	userAgent := "zed-preview/0.200.0 zed-wakatime/1.0.0"

	attribution := parseAIAttribution(userAgent)
	attribution.separateModel(userAgent, "claude/4.1")
	attribution.addAgent("Claude Code", true)

	assert.Equal(t, "claude/4.1 zed-preview/0.200.0 claude-code zed-wakatime/1.0.0", attribution.String())
}

func TestAIAttribution_StandaloneAgentLeads(t *testing.T) {
	attribution := parseAIAttribution("")
	attribution.separateModel("", "gpt/5")
	attribution.addAgent("Grok Build/1.2.3", false)

	assert.Equal(t, "gpt/5 grok-build/1.2.3", attribution.String())
}

func TestAIAttribution_ModelSwitchReplacesPreviousModel(t *testing.T) {
	fallback := "vscode/1.90.0 vscode-wakatime/24.0.0"

	attribution := parseAIAttribution("claude/4.1 " + fallback)
	attribution.separateModel(fallback, "gpt/5")
	attribution.addAgent("Codex", true)

	assert.Equal(t, "gpt/5 vscode/1.90.0 Codex vscode-wakatime/24.0.0", attribution.String())
}

func TestAIAttribution_WithoutNewModelKeepsPreviousModel(t *testing.T) {
	fallback := "vscode/1.90.0 vscode-wakatime/24.0.0"

	attribution := parseAIAttribution("claude/4.1 " + fallback)
	attribution.separateModel(fallback, "")

	assert.Equal(t, "claude/4.1", attribution.model)
	assert.Equal(t, "claude/4.1 "+fallback, attribution.String())
}

func TestAIAttribution_RepeatedCompositionIsStable(t *testing.T) {
	fallback := "wakatime/v1.0.0 (darwin-24.0.0-arm64) go1.22.0 vscode/1.90.0 vscode-wakatime/24.0.0"
	userAgents := map[string]string{"/repo/main.go": fallback}

	first := aiUserAgentWithModelAndEditor("/repo/main.go", userAgents, fallback, "claude-opus-4-1", "", "Claude Code")
	second := aiUserAgentWithModelAndEditor(
		"/repo/main.go", map[string]string{"/repo/main.go": first}, fallback, "claude-opus-4-1", "", "Claude Code",
	)

	assert.Equal(t,
		"wakatime/v1.0.0 (darwin-24.0.0-arm64) go1.22.0 opus/4-1 vscode/1.90.0 claude-code vscode-wakatime/24.0.0",
		first,
	)
	assert.Equal(t, first, second)
}

func TestAIAttribution_StringDropsDuplicateModel(t *testing.T) {
	attribution := aiAttribution{model: "gpt/5.6", products: []string{"cursor/2", "GPT/5.6", "plugin/3"}}

	assert.Equal(t, "gpt/5.6 cursor/2 plugin/3", attribution.String())
}

func TestAIAttribution_LeadingProductSeparatesModelsForMerging(t *testing.T) {
	assert.Equal(t, "gpt/5", parseAIAttribution("wakatime/v1 (darwin) go1.22 GPT/5 cursor/2").leadingProduct())
	assert.Equal(t, "gpt/5", aiAttribution{model: "GPT/5", products: []string{"cursor/2"}}.leadingProduct())
	assert.Equal(t, "cursor/2", aiAttribution{products: []string{"Cursor/2"}}.leadingProduct())
	assert.Empty(t, aiAttribution{header: "wakatime/v1 (darwin) go1.22"}.leadingProduct())
}
