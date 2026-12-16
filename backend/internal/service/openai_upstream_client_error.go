package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func projectOpenAIResponsesRequestRejection(payload []byte, eventType string, rejection openAIRequestRejection, publicMessage string) ([]byte, error) {
	fields := openAIRequestRejectionClientFields(rejection, openAIUpstreamClientErrorFallbackType, publicMessage)
	errorPath := ""
	if eventType == "response.failed" && gjson.GetBytes(payload, "response").IsObject() {
		errorPath = "response.error"
	} else if gjson.GetBytes(payload, "error").IsObject() {
		errorPath = "error"
	}
	if errorPath == "" {
		errorFields := gin.H{}
		for field, value := range fields {
			errorFields[field] = value
		}
		if explicit := rejection.ExplicitStatus; explicit.Field != "" {
			errorFields[explicit.Field] = json.RawMessage(explicit.Value.Raw)
		}
		return marshalOpenAIUpstreamJSON(gin.H{"type": eventType, "error": errorFields})
	}
	// Native failed frames already carry their public error fields, including
	// numeric status. Clean the selected object without narrowing that terminal.
	errorBody := []byte(rejection.Error.Raw)
	var err error
	if explicit := rejection.ExplicitStatus; explicit.Field != "" {
		errorBody, err = sjson.SetRawBytes(errorBody, explicit.Field, []byte(explicit.Value.Raw))
		if err != nil {
			return nil, err
		}
	}
	for _, field := range []string{"type", "message"} {
		errorBody, err = sjson.SetBytes(errorBody, field, fields[field])
		if err != nil {
			return nil, err
		}
	}
	if rejection.Error.Get("param").Type != gjson.String {
		errorBody, err = sjson.DeleteBytes(errorBody, "param")
		if err != nil {
			return nil, err
		}
	}
	errorBody, err = sjson.DeleteBytes(errorBody, "misalignment")
	if err != nil {
		return nil, err
	}
	updated, err := sjson.SetRawBytes(payload, errorPath, errorBody)
	if err != nil {
		return nil, err
	}
	updated, err = sjson.SetBytes(updated, "type", eventType)
	if err != nil {
		return nil, err
	}
	if eventType == "response.failed" {
		return stripOpenAIResponseFailedShellForClient(updated)
	}
	return updated, nil
}

func (s *OpenAIGatewayService) recordOpenAIRequestRejection(
	ctx context.Context,
	source *OpenAIResultSource,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	payload []byte,
	rejection openAIRequestRejection,
	usage *OpenAIUsage,
	kind string,
) (openAIRequestRejection, string) {
	diagnosticBody := s.redactAgentIdentitySensitiveBody(ctx, account, payload)
	publicError := rejection
	publicError.Error = gjson.ParseBytes(s.redactAgentIdentitySensitiveBody(ctx, account, []byte(rejection.Error.Raw)))
	if publicError.ErrorType != "" {
		publicError.ErrorType = strings.TrimSpace(publicError.Error.Get("type").String())
	}
	upstreamMessage := sanitizeUpstreamErrorMessage(strings.TrimSpace(publicError.Error.Get("message").String()))
	message := upstreamMessage
	if message == "" {
		message = openAIUpstreamClientErrorFallbackMessage
	}
	cyber := strings.EqualFold(strings.TrimSpace(rejection.Error.Get("code").String()), "cyber_policy")
	detail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		detail = truncateString(string(diagnosticBody), maxBytes)
		logger.LegacyPrintf("service.openai_gateway",
			"OpenAI upstream error %d (account=%d platform=%s type=%s): %s",
			resp.StatusCode, account.ID, account.Platform, account.Type,
			truncateForLog(diagnosticBody, maxBytes),
		)
	}
	if cyber {
		detail = truncateString(string(diagnosticBody), 2048)
	}
	setOpsUpstreamError(c, resp.StatusCode, message, detail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               kind,
		Message:            message,
		Detail:             detail,
	})
	if cyber {
		if usage == nil {
			usage = &OpenAIUsage{}
			if parsed, ok := extractOpenAIUsageFromJSONBytes(payload); ok {
				*usage = parsed
			}
		}
		MarkOpsCyberPolicy(c, CyberPolicyMark{
			ResultSource:   source,
			Code:           "cyber_policy",
			Message:        upstreamMessage,
			Body:           truncateString(string(diagnosticBody), 4096),
			UpstreamStatus: resp.StatusCode,
			UpstreamInTok:  usage.InputTokens,
			UpstreamOutTok: usage.OutputTokens,
		})
	}
	return publicError, message
}

func (s *OpenAIGatewayService) writeOpenAIResponsesRequestRejection(
	ctx context.Context,
	source *OpenAIResultSource,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	payload []byte,
	eventType string,
	rejection openAIRequestRejection,
) error {
	publicError, message := s.recordOpenAIRequestRejection(
		ctx, source, resp, c, account, payload, rejection, nil, "http_error",
	)
	cyber := strings.EqualFold(strings.TrimSpace(rejection.Error.Get("code").String()), "cyber_policy")
	if !cyber {
		ruleBody := s.redactAgentIdentitySensitiveBody(ctx, account, payload)
		if eventType != "" || resp.StatusCode < http.StatusBadRequest {
			var err error
			ruleBody, err = marshalOpenAIUpstreamJSON(gin.H{"error": json.RawMessage(publicError.Error.Raw)})
			if err != nil {
				return &OpenAIRequestRejectionError{cause: fmt.Errorf("encode upstream request rejection: %w", err)}
			}
		}
		if status, errorType, errorMessage, matched := applyErrorPassthroughRuleWithMessage(
			c, account.Platform, rejection.StatusCode, ruleBody,
			rejection.StatusCode, openAIUpstreamClientErrorFallbackType, message,
			func([]byte) string { return message },
		); matched {
			writeOpenAIClientErrorResponse(c, status, map[string]string{"type": errorType, "message": errorMessage})
			return &OpenAIRequestRejectionError{cause: fmt.Errorf("upstream response failed (passthrough): %s", errorMessage)}
		}
	}
	if cyber && resp.StatusCode >= http.StatusBadRequest {
		publicBody := s.redactAgentIdentitySensitiveBody(ctx, account, payload)
		filtered, ok := stripOpenAISafetyReviewDetailsForClientEvent(publicBody, "error")
		if !ok {
			return &OpenAIRequestRejectionError{cause: fmt.Errorf("remove upstream safety review details")}
		}
		headers := c.Writer.Header()
		sseStarted := gatewaySSEStarted(c)
		if !sseStarted {
			writeOpenAIPassthroughResponseHeaders(headers, resp.Header, s.responseHeaderFilter)
		}
		if sseStarted {
			writeOpenAIClientErrorResponse(c, rejection.StatusCode, openAIRequestRejectionClientFields(publicError, openAIUpstreamClientErrorFallbackType, message))
		} else {
			contentType := resp.Header.Get("Content-Type")
			if contentType == "" {
				contentType = "application/json"
			}
			c.Data(rejection.StatusCode, contentType, filtered)
			MarkResponseCommitted(c)
		}
		return &OpenAIRequestRejectionError{cause: fmt.Errorf("openai cyber_policy: %s", message)}
	}
	writeOpenAIClientErrorResponse(c, rejection.StatusCode, openAIRequestRejectionClientFields(publicError, openAIUpstreamClientErrorFallbackType, message))
	return &OpenAIRequestRejectionError{cause: fmt.Errorf("upstream response rejected: %s", message)}
}

// openAIUpstreamClientErrorFallbackType 是上游没给 error.type 时的兜底值。
// 与 handleCompatErrorResponse 对 400 的取值保持一致。
const openAIUpstreamClientErrorFallbackType = "invalid_request_error"

// openAIUpstreamClientErrorFallbackMessage 是上游连 message 都没给时的兜底文案。
// 仍然比 "Upstream request failed" 明确：它说明拒绝来自请求本身，而不是链路故障。
const openAIUpstreamClientErrorFallbackMessage = "Upstream rejected the request"

// isOpenAIDeterministicClientError identifies ordinary HTTP 400 request errors.
// Explicit structured request/policy refusals are classified separately and
// preserve their upstream status even when it is not 400.
func isOpenAIDeterministicClientError(statusCode int) bool {
	return statusCode == http.StatusBadRequest
}

// writeOpenAIContextLengthExceededError writes the OpenAI Responses shape for a
// prompt that does not fit the model's context window, so clients can tell it
// apart from other rejected requests (for example to compact and resend).
func writeOpenAIContextLengthExceededError(c *gin.Context, statusCode int, message string) {
	writeOpenAIClientErrorResponse(c, statusCode, map[string]string{
		"type":    "invalid_request_error",
		"code":    "context_length_exceeded",
		"message": message,
	})
}

// writeOpenAIUpstreamClientError preserves type/code/param for deterministic
// request errors and explicit policy refusals. upstreamMsg has already passed
// message and AgentIdentity cleansing; do not read the original message here.
func writeOpenAIUpstreamClientError(c *gin.Context, statusCode int, body []byte, upstreamMsg string) {
	errorPayload := map[string]string{"type": openAIUpstreamClientErrorFallbackType}
	if errType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String()); errType != "" {
		errorPayload["type"] = errType
	}
	if code := strings.TrimSpace(extractUpstreamErrorCode(body)); code != "" {
		errorPayload["code"] = code
	}
	if param := strings.TrimSpace(gjson.GetBytes(body, "error.param").String()); param != "" {
		errorPayload["param"] = param
	}
	message := strings.TrimSpace(upstreamMsg)
	if message == "" {
		message = openAIUpstreamClientErrorFallbackMessage
	}
	errorPayload["message"] = message

	writeOpenAIClientErrorResponse(c, statusCode, errorPayload)
}

func writeOpenAIClientErrorResponse(c *gin.Context, statusCode int, errorPayload map[string]string) {
	// Header access stops an active compact heartbeat before commitment is read.
	headers := c.Writer.Header()
	response := gin.H{"error": errorPayload}
	if gatewaySSEStarted(c) {
		message := errorPayload["message"]
		MarkOpsStreamError(c, errorPayload["type"], message, statusCode)
		payload, _ := marshalOpenAIUpstreamJSON(response)
		_, _ = c.Writer.WriteString(buildOpenAIResponseFailedSSE("", "", 0, payload, message))
		c.Writer.Flush()
		MarkResponseCommitted(c)
		return
	}
	headers.Set("Content-Type", "application/json; charset=utf-8")
	c.JSON(statusCode, response)
	MarkResponseCommitted(c)
}

// WriteOpenAIUpstreamClientError preserves a structured deterministic upstream
// client error when the handler has exhausted all eligible accounts.
func WriteOpenAIUpstreamClientError(c *gin.Context, statusCode int, body []byte, upstreamMsg string) {
	writeOpenAIUpstreamClientError(c, statusCode, body, upstreamMsg)
}
