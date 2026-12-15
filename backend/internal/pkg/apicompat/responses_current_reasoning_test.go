package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesProtocolConversionsUseTheCurrentEffort(t *testing.T) {
	request := &ResponsesRequest{
		Model:     "claude-sonnet-5-5",
		Reasoning: &ResponsesReasoning{Effort: "max"},
		Input: json.RawMessage(`[
			{"type":"configuration_update","reasoning":{"effort":"max"}},
			{"type":"configuration\u005fupdate","reasoning":{"effort":"low"}},
			{"type":"configuration_update","reasoning":{"effort":"unknown"}},
			{"role":"user","content":"continue"}
		]`),
	}
	chat, err := ResponsesToChatCompletionsRequest(request)
	require.NoError(t, err)
	require.Equal(t, "low", chat.ReasoningEffort)
	anthropic, err := ResponsesToAnthropicRequest(request)
	require.NoError(t, err)
	require.NotNil(t, anthropic.OutputConfig)
	require.Equal(t, "low", anthropic.OutputConfig.Effort)
	require.Equal(t, "max", request.Reasoning.Effort)
}
