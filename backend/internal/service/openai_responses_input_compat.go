package service

import (
	"strings"
)

func isOpenAIServerToolSearch(itemType, execution string) bool {
	return (itemType == "tool_search_call" || itemType == "tool_search_output") && execution == "server"
}

type openAIResponsesInputCompatibilityOptions struct {
	HasPreviousResponseID bool
	PreserveNativeInput   bool
}

// sanitizeOpenAIResponsesOrphanToolOutputs removes tool-output items that have
// no matching call or item reference anywhere in the current input. Named
// function outputs without a call ID are standalone inputs, not orphan results.
func sanitizeOpenAIResponsesOrphanToolOutputs(reqBody map[string]any, input []any, hasPreviousResponseID bool) bool {
	return sanitizeOpenAIResponsesOrphanToolOutputsWithOptions(reqBody, input, openAIResponsesInputCompatibilityOptions{
		HasPreviousResponseID: hasPreviousResponseID,
	})
}

func sanitizeOpenAIResponsesOrphanToolOutputsWithOptions(reqBody map[string]any, input []any, options openAIResponsesInputCompatibilityOptions) bool {
	if len(input) == 0 || options.HasPreviousResponseID {
		return false
	}

	toolCallIDs := make(map[string]struct{}, len(input))
	referenceIDs := make(map[string]struct{}, len(input))
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		itemType := strings.TrimSpace(firstNonEmptyString(item["type"]))
		execution, _ := item["execution"].(string)
		if options.PreserveNativeInput && isOpenAIServerToolSearch(itemType, execution) {
			continue
		}
		if itemType == "item_reference" {
			if id := strings.TrimSpace(firstNonEmptyString(item["id"])); id != "" {
				referenceIDs[id] = struct{}{}
			}
			continue
		}
		if !isCodexToolCallContextItemType(itemType) {
			continue
		}
		if id := strings.TrimSpace(firstNonEmptyString(item["call_id"], item["id"])); id != "" {
			toolCallIDs[id] = struct{}{}
		}
	}

	modified := false
	normalized := make([]any, 0, len(input))
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || !isCodexToolCallOutputItemType(strings.TrimSpace(firstNonEmptyString(item["type"]))) {
			normalized = append(normalized, rawItem)
			continue
		}

		callID := strings.TrimSpace(firstNonEmptyString(item["call_id"]))
		execution, _ := item["execution"].(string)
		if options.PreserveNativeInput && isOpenAIServerToolSearch(firstNonEmptyString(item["type"]), execution) {
			normalized = append(normalized, rawItem)
			continue
		}
		// Codex sends externally supplied inputs (such as task delegation) as
		// named function outputs without a preceding function call. Preserve
		// their native type, namespace and output instead of silently dropping
		// the request that started the turn.
		if isStandaloneNamedFunctionCallOutput(
			firstNonEmptyString(item["type"]),
			callID,
			firstNonEmptyString(item["name"]),
		) {
			normalized = append(normalized, rawItem)
			continue
		}
		_, hasToolCall := toolCallIDs[callID]
		_, hasReference := referenceIDs[callID]
		if callID != "" && (hasToolCall || hasReference) {
			normalized = append(normalized, rawItem)
			continue
		}

		modified = true
	}
	if !modified {
		return false
	}
	reqBody["input"] = normalized
	return true
}
