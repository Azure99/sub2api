package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// On explicit ciphertext rejection, device recovery drops context_compaction
// checkpoints and removes top-level replay ciphertext when plaintext is present.
// Nested task/tool ciphertext and encrypted_function_args are never projected.
func openAIDeviceReplayCanStrip(item gjson.Result) bool {
	switch item.Get("type").String() {
	case "context_compaction":
		return true
	case "message":
		for _, part := range item.Get("content").Array() {
			if (part.Get("type").String() == "input_text" || part.Get("type").String() == "output_text") && part.Get("text").String() != "" {
				return true
			}
		}
	case "function_call":
		return item.Get("arguments").Type == gjson.String && item.Get("arguments").String() != ""
	case "custom_tool_call":
		return item.Get("input").Type == gjson.String && item.Get("input").String() != ""
	}
	return false
}

func collectOpenAIDeviceReplayDigests(body []byte) []string {
	var digests []string
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if encrypted := item.Get("encrypted_content"); openAIDeviceReplayCanStrip(item) && encrypted.Type == gjson.String && encrypted.String() != "" {
			digests = append(digests, openAIEncryptedContentDigest(encrypted.String()))
		}
	}
	return digests
}

type openAIDeviceReasoningIDPolicy uint8

const (
	openAIDeviceKeepBareReasoningIDs openAIDeviceReasoningIDPolicy = iota
	openAIDeviceStripBareReasoningIDs
)

type openAIEncryptedContentRecoveryAction uint8

const (
	openAIEncryptedContentRecordOnly openAIEncryptedContentRecoveryAction = iota
	openAIEncryptedContentRetryBeforeOutput
)

func stripOpenAIDeviceReplayItems(body map[string]any, invalid map[string]struct{}, reasoningIDPolicy openAIDeviceReasoningIDPolicy) (int, error) {
	input, ok := body["input"].([]any)
	if !ok {
		return 0, nil
	}
	changed := 0
	retained := make([]any, 0, len(input))
	for _, value := range input {
		item, ok := value.(map[string]any)
		if !ok {
			retained = append(retained, value)
			continue
		}
		encrypted, _ := item["encrypted_content"].(string)
		if reasoningIDPolicy == openAIDeviceStripBareReasoningIDs && item["type"] == "reasoning" && strings.TrimSpace(encrypted) == "" {
			if _, hasID := item["id"]; hasID {
				delete(item, "id")
				changed++
			}
		}
		_, matched := invalid[openAIEncryptedContentDigest(encrypted)]
		if encrypted == "" || (invalid != nil && !matched) {
			retained = append(retained, item)
			continue
		}
		raw, err := marshalOpenAIUpstreamJSON(item)
		if err != nil {
			return 0, err
		}
		if !openAIDeviceReplayCanStrip(gjson.ParseBytes(raw)) {
			retained = append(retained, item)
			continue
		}
		changed++
		if item["type"] != "context_compaction" {
			delete(item, "encrypted_content")
			retained = append(retained, item)
		}
	}
	if changed > 0 {
		body["input"] = retained
	}
	return changed, nil
}
