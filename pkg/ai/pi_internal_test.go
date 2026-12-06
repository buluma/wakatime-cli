package ai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Pi writes system messages with plain-string content, which used to fail the whole line and log a
// warning for it on every run.
func TestPiLogLine_StringContent(t *testing.T) {
	var line piLogLine

	err := json.Unmarshal([]byte(`{"type":"message","message":{"role":"system","content":"You are pi."}}`), &line)
	require.NoError(t, err)

	require.NotNil(t, line.Message)
	assert.Equal(t, "system", line.Message.Role)
	assert.Equal(t, piContent{{Type: "text", Text: "You are pi."}}, line.Message.Content)
}

func TestPiLogLine_BlockContent(t *testing.T) {
	var line piLogLine

	err := json.Unmarshal([]byte(
		`{"type":"message","message":{"role":"assistant","content":[`+
			`{"type":"text","text":"done"},`+
			`{"type":"toolCall","id":"t1","name":"edit","arguments":{"path":"main.go"}}]}}`,
	), &line)
	require.NoError(t, err)

	require.NotNil(t, line.Message)
	assert.Equal(t, piContent{
		{Type: "text", Text: "done"},
		{Type: "toolCall", ID: "t1", Name: "edit", Arguments: map[string]interface{}{"path": "main.go"}},
	}, line.Message.Content)
}

func TestPiLogLine_NullOrMissingContent(t *testing.T) {
	for _, raw := range []string{
		`{"type":"message","message":{"role":"user","content":null}}`,
		`{"type":"message","message":{"role":"user"}}`,
	} {
		var line piLogLine

		require.NoError(t, json.Unmarshal([]byte(raw), &line), raw)
		require.NotNil(t, line.Message, raw)
		assert.Empty(t, line.Message.Content, raw)
	}
}

func TestPiLogLine_InvalidContentStillFails(t *testing.T) {
	var line piLogLine

	err := json.Unmarshal([]byte(`{"type":"message","message":{"role":"user","content":42}}`), &line)
	assert.Error(t, err)
}
