package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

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


// openAIUpstreamClientErrorFallbackType 是上游没给 error.type 时的兜底值。
// 与 handleCompatErrorResponse 对 400 的取值保持一致。
const openAIUpstreamClientErrorFallbackType = "invalid_request_error"

// openAIUpstreamClientErrorFallbackMessage 是上游连 message 都没给时的兜底文案。
// 仍然比 "Upstream request failed" 明确：它说明拒绝来自请求本身，而不是链路故障。
const openAIUpstreamClientErrorFallbackMessage = "Upstream rejected the request"

// isOpenAIDeterministicClientError 判断上游状态码是否表示「请求本身非法」。
//
// 只认 400：同一份请求体换任何账号、重试多少次都会得到同样的结果。
//   - 401/402/403 是网关运营方的凭据/账单问题，继续包成 502，不向客户端暴露上游账号状态。
//   - 404/405 既可能是模型不存在，也可能是上游 base_url 配错，同属运营方问题，保持现状。
//   - 429 已有独立分支映射成 429。
//   - 413 在更上面就按 request-body-too-large 走 failover 了。
func isOpenAIDeterministicClientError(statusCode int) bool {
	return statusCode == http.StatusBadRequest
}

// writeOpenAIUpstreamClientError 以 OpenAI 错误体形状回写确定性客户端错误。
//
// 保留上游的 type/code/param：客户端靠 param 定位是哪个字段非法（上游会给出形如
// input[8].tools[1].tools[2].parameters 的路径），靠 code 判断是否值得重试。归一成
// {type:"upstream_error", message:"Upstream request failed"} 会把这些信息全部抹掉。
//
// upstreamMsg 由调用方传入，调用方已做过 sanitizeUpstreamErrorMessage 与
// redactAgentIdentitySensitiveBody；这里不重复清洗，也不回落读取原始 body 的
// message，避免绕开那两道脱敏。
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
