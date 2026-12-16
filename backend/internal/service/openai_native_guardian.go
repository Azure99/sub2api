package service

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const codexGuardianReviewerModel = "codex-auto-review"
const codexGuardianReviewerEvidenceKey = "openai_codex_guardian_reviewer_evidence"

// CaptureOpenAICodexGuardianReviewerEvidence must run before request-body
// rewriting. Mapping or JSON normalization can erase conflicting native input.
func CaptureOpenAICodexGuardianReviewerEvidence(c *gin.Context, body []byte) {
	c.Set(codexGuardianReviewerEvidenceKey, false)
	if c.Request == nil || c.Request.URL == nil || c.Request.Method != http.MethodPost {
		return
	}
	switch strings.TrimRight(c.Request.URL.Path, "/") {
	case "/v1/responses", "/responses", "/backend-api/codex/responses":
	default:
		return
	}
	reviewer := hasCodexGuardianReviewerEvidence(c.Request.Header, body) && !isExplicitOpenAICompactRequest(c, body)
	c.Set(codexGuardianReviewerEvidenceKey, reviewer)
}

// hasCodexGuardianReviewerEvidence recognizes the reviewer role from metadata
// supplied by the same native request. It does not establish access eligibility.
func hasCodexGuardianReviewerEvidence(headers http.Header, body []byte) bool {
	subagent := headers.Values("x-openai-subagent")
	if len(subagent) != 1 || subagent[0] != "guardian" {
		return false
	}
	if !utf8.Valid(body) {
		return false
	}
	if gjson.GetBytes(body, "model").String() != codexGuardianReviewerModel {
		return false
	}
	request, valid := parseCodexGuardianObject(string(body))
	if !valid {
		return false
	}
	if request.Get("stream").Type != gjson.True || request.Get("store").Type != gjson.False {
		return false
	}
	if request.Get("tool_choice").String() != "auto" || !request.Get("input").IsArray() {
		return false
	}
	if request.Get("previous_response_id").Exists() || len(headers.Values("x-openai-memgen-request")) > 0 {
		return false
	}
	guardian := headers.Values("x-codex-guardian")
	if len(guardian) > 0 && (len(guardian) != 1 || guardian[0] != "reviewer") {
		return false
	}
	metadata, valid := parseCodexGuardianObject(request.Get("client_metadata").Raw)
	if !valid || metadata.Get("x-openai-subagent").String() != "guardian" {
		return false
	}
	if metadata.Get("guardian_credits_requested").Exists() {
		return false
	}
	headerMetadata := headers.Values("x-codex-turn-metadata")
	if len(headerMetadata) != 1 {
		return false
	}
	headerTurn, validHeader := parseCodexGuardianObject(headerMetadata[0])
	bodyMetadata := metadata.Get("x-codex-turn-metadata")
	if bodyMetadata.Type != gjson.String {
		return false
	}
	bodyTurn, validBody := parseCodexGuardianObject(bodyMetadata.String())
	if !validHeader || !validBody {
		return false
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"request_kind", "turn"},
		{"thread_source", "guardian_review"},
		{"turn_trigger", "guardian_review"},
		{"subagent_kind", "guardian"},
		{"model", codexGuardianReviewerModel},
	} {
		headerValue := headerTurn.Get(field.name)
		bodyValue := bodyTurn.Get(field.name)
		if headerValue.Type != gjson.String || bodyValue.Type != gjson.String {
			return false
		}
		if headerValue.String() != field.value || bodyValue.String() != field.value {
			return false
		}
	}
	for _, field := range []struct {
		name         string
		metadataName string
		headerNames  []string
		required     bool
	}{
		{name: "installation_id", metadataName: "x-codex-installation-id", required: true},
		{name: "session_id", metadataName: "session_id", headerNames: []string{"session-id"}, required: true},
		{name: "thread_id", metadataName: "thread_id", headerNames: []string{"thread-id", "x-client-request-id"}, required: true},
		{name: "turn_id", metadataName: "turn_id", required: true},
		{name: "window_id", metadataName: "x-codex-window-id", headerNames: []string{"x-codex-window-id"}, required: true},
		{name: "parent_thread_id", metadataName: "x-codex-parent-thread-id", headerNames: []string{"x-codex-parent-thread-id"}},
		{name: "parent_turn_id", metadataName: "parent_turn_id"},
		{name: "root_turn_id", metadataName: "root_turn_id"},
	} {
		headerValue := headerTurn.Get(field.name)
		bodyValue := bodyTurn.Get(field.name)
		flat := metadata.Get(field.metadataName)
		if headerValue.Exists() != bodyValue.Exists() || flat.Exists() != bodyValue.Exists() {
			return false
		}
		if field.required && !bodyValue.Exists() {
			return false
		}
		if headerValue.Exists() {
			if headerValue.Type != gjson.String || bodyValue.Type != gjson.String || flat.Type != gjson.String {
				return false
			}
			if strings.TrimSpace(bodyValue.String()) == "" || headerValue.String() != bodyValue.String() || flat.String() != bodyValue.String() {
				return false
			}
		}
		for _, headerName := range field.headerNames {
			values := headers.Values(headerName)
			if !bodyValue.Exists() && len(values) == 0 {
				continue
			}
			if len(values) != 1 || bodyValue.Type != gjson.String || values[0] != bodyValue.String() {
				return false
			}
		}
	}
	// Custom providers can omit this header; compare it before device projection
	// whenever the client did send it.
	if values := headers.Values("x-codex-installation-id"); len(values) > 0 {
		if len(values) != 1 || values[0] != bodyTurn.Get("installation_id").String() {
			return false
		}
	}
	for _, name := range []string{"context_window_id", "forked_from_thread_id"} {
		headerValue := headerTurn.Get(name)
		bodyValue := bodyTurn.Get(name)
		if !headerValue.Exists() && !bodyValue.Exists() {
			continue
		}
		if headerValue.Type != gjson.String || bodyValue.Type != gjson.String {
			return false
		}
		if strings.TrimSpace(bodyValue.String()) == "" || headerValue.String() != bodyValue.String() {
			return false
		}
	}
	for _, name := range []string{"window_number", "forked_from_ordinal_exclusive"} {
		headerValue := headerTurn.Get(name)
		bodyValue := bodyTurn.Get(name)
		if !headerValue.Exists() && !bodyValue.Exists() {
			continue
		}
		if headerValue.Type != gjson.Number || bodyValue.Type != gjson.Number {
			return false
		}
		headerNumber, headerErr := strconv.ParseUint(headerValue.Raw, 10, 64)
		bodyNumber, bodyErr := strconv.ParseUint(bodyValue.Raw, 10, 64)
		if headerErr != nil || bodyErr != nil || headerNumber != bodyNumber {
			return false
		}
	}
	if bodyTurn.Get("forked_from_thread_id").Exists() {
		if bodyTurn.Get("parent_thread_id").Exists() {
			return false
		}
	} else if bodyTurn.Get("forked_from_ordinal_exclusive").Exists() {
		return false
	}
	return true
}

func parseCodexGuardianObject(raw string) (gjson.Result, bool) {
	metadata := gjson.Parse(raw)
	if !gjson.Valid(raw) || !metadata.IsObject() {
		return gjson.Result{}, false
	}
	seen := make(map[string]struct{})
	unique := true
	metadata.ForEach(func(key, _ gjson.Result) bool {
		if _, exists := seen[key.String()]; exists {
			unique = false
			return false
		}
		seen[key.String()] = struct{}{}
		return true
	})
	return metadata, unique
}
