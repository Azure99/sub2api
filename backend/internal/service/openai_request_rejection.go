package service

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

type openAIRequestRejection struct {
	Error          gjson.Result
	ErrorType      string
	StatusCode     int
	ExplicitStatus openAIRequestErrorStatus
}

// OpenAIRequestRejectionError identifies an adopted explicit rejection on an
// ordinary OpenAI HTTP text response. Its result owns any reported usage.
type OpenAIRequestRejectionError struct {
	cause error
}

func (err *OpenAIRequestRejectionError) Error() string {
	return err.cause.Error()
}

func (err *OpenAIRequestRejectionError) Unwrap() error {
	return err.cause
}

type openAIRequestErrorStatus struct {
	Field string
	Value gjson.Result
}

func isOpenAIRequestRejectionCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_prompt", "misalignment_policy_violation", "content_policy_violation",
		"cyber_policy", "bio_policy", "inference_hook_denied",
		"invalid_access_program", "unsupported_access_program", "budget_reached", "access_program_not_enabled":
		return true
	default:
		return false
	}
}

// parseOpenAIRequestRejection is used only for an HTTP error, a failed response,
// or a parsed error event. A normal response's top-level code is not an error.
func parseOpenAIRequestRejection(payload []byte, eventType string, transportStatus int) (openAIRequestRejection, bool) {
	if !gjson.ValidBytes(payload) {
		return openAIRequestRejection{}, false
	}
	root := gjson.ParseBytes(payload)
	jsonType := strings.TrimSpace(root.Get("type").String())
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		eventType = jsonType
	}
	if transportStatus < http.StatusBadRequest {
		if strings.HasPrefix(eventType, "response.") && eventType != "response.failed" {
			return openAIRequestRejection{}, false
		}
	}
	var errorObject gjson.Result
	failedResponse := eventType == "response.failed" || root.Get("status").String() == "failed"
	if failedResponse {
		errorObject = root.Get("response.error")
	}
	if !errorObject.IsObject() {
		errorObject = root.Get("error")
	}
	if !errorObject.IsObject() {
		errorObject = root.Get("response.error")
	}
	flatError := false
	if !errorObject.IsObject() {
		if transportStatus >= http.StatusBadRequest || eventType == "error" || eventType == "response.failed" || jsonType == "error" {
			errorObject = root
			flatError = true
		}
	}
	if !errorObject.IsObject() || !isOpenAIRequestRejectionCode(errorObject.Get("code").String()) {
		return openAIRequestRejection{}, false
	}
	errorType := strings.TrimSpace(errorObject.Get("type").String())
	if flatError && (errorType == "error" || errorType == "response.failed") {
		errorType = ""
	}
	status := transportStatus
	explicitStatus := selectOpenAIRequestErrorStatus(errorObject, root)
	if status < http.StatusBadRequest {
		status = http.StatusBadRequest
		if strings.EqualFold(strings.TrimSpace(errorObject.Get("code").String()), "inference_hook_denied") {
			status = http.StatusForbidden
		}
		if explicitStatus.Field != "" {
			status = int(explicitStatus.Value.Int())
		}
	}
	return openAIRequestRejection{
		Error:          errorObject,
		ErrorType:      errorType,
		StatusCode:     status,
		ExplicitStatus: explicitStatus,
	}, true
}

func selectOpenAIRequestErrorStatus(errorObject, root gjson.Result) openAIRequestErrorStatus {
	for _, object := range []gjson.Result{errorObject, root} {
		for _, field := range []string{"status_code", "status"} {
			value := object.Get(field)
			if value.Type != gjson.Number {
				continue
			}
			if status := int(value.Int()); status >= http.StatusBadRequest && status <= 599 {
				return openAIRequestErrorStatus{Field: field, Value: value}
			}
		}
	}
	return openAIRequestErrorStatus{}
}

// The caller supplies a message that has passed its protocol's public cleansing.
func openAIRequestRejectionClientFields(rejection openAIRequestRejection, fallbackType, publicMessage string) map[string]string {
	errorType := rejection.ErrorType
	if errorType == "" {
		errorType = fallbackType
	}
	if errorType == "" {
		errorType = openAIUpstreamClientErrorFallbackType
	}
	if strings.TrimSpace(publicMessage) == "" {
		publicMessage = openAIUpstreamClientErrorFallbackMessage
	}
	fields := map[string]string{
		"type":    errorType,
		"code":    strings.TrimSpace(rejection.Error.Get("code").String()),
		"message": publicMessage,
	}
	if param := rejection.Error.Get("param"); param.Type == gjson.String {
		fields["param"] = param.String()
	}
	return fields
}
