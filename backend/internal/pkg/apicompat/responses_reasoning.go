package apicompat

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
)

func responsesRequestReasoningEffort(request *ResponsesRequest) string {
	update := openai.LatestResponsesEffortUpdate(gjson.ParseBytes(request.Input))
	if update.Index >= 0 {
		return update.Effort
	}
	if request.Reasoning != nil {
		return request.Reasoning.Effort
	}
	return ""
}

// responsesReasoningText prefers the visible summary, falling back to raw
// reasoning text from compatible upstreams that leave the summary empty.
func responsesReasoningText(item ResponsesOutput) string {
	var text strings.Builder
	for _, part := range item.Summary {
		if part.Type == "summary_text" {
			_, _ = text.WriteString(part.Text)
		}
	}
	if text.Len() == 0 {
		for _, part := range item.Content {
			if part.Type == "reasoning_text" {
				_, _ = text.WriteString(part.Text)
			}
		}
	}
	return text.String()
}
