package openai

import (
	"strings"

	"github.com/tidwall/gjson"
)

var reasoningEffortSeparators = strings.NewReplacer("-", "", "_", "", " ", "")

// NormalizeReasoningEffort recognizes fixed effort names and Codex's persistent
// wire value. UI aliases such as ultra are resolved by the native client.
func NormalizeReasoningEffort(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "none" || value == "disabled" {
		return value
	}
	value = reasoningEffortSeparators.Replace(value)
	switch value {
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return value
	case "extrahigh":
		return "xhigh"
	default:
		return ""
	}
}

type ResponsesEffortUpdate struct {
	Index  int
	Effort string
}

// LatestResponsesEffortUpdate returns the last recognized update. Empty and
// unknown updates leave the preceding active value in force.
func LatestResponsesEffortUpdate(input gjson.Result) ResponsesEffortUpdate {
	latest := ResponsesEffortUpdate{Index: -1}
	if !input.IsArray() {
		return latest
	}
	index := 0
	input.ForEach(func(_, item gjson.Result) bool {
		currentIndex := index
		index++
		if item.Get("type").String() != "configuration_update" {
			return true
		}
		field := item.Get("reasoning.effort")
		if field.Type != gjson.String {
			return true
		}
		effort := strings.TrimSpace(field.String())
		if NormalizeReasoningEffort(effort) != "" {
			latest = ResponsesEffortUpdate{Index: currentIndex, Effort: effort}
		}
		return true
	})
	return latest
}
