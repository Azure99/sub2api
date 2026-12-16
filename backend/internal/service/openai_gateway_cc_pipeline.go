package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// 本文件收敛三个 CC（Chat Completions）forwarder 之间重复的 HTTP 管线与 SSE
// 循环骨架（PR #3802 遗留项）：
//
//   - forwardAsRawChatCompletions          （原生 CC 直转）
//   - forwardResponsesViaRawChatCompletions（/v1/responses → CC 回退）
//   - forwardAnthropicViaRawChatCompletions（/v1/messages → CC 回退）
//
// 以及 messages / chat_completions 两条 Responses 主路径中逐字相同的错误处理块。
// 所有 helper 都是对既有内联代码的等价提取，不改变任何行为；各路径的差异
// （GLM effort 归一化、fast policy、Grok 分支、ClientDisconnect 语义等）仍留在
// 调用方，属于有意保留的行为差异，不在此强行统一。

// flushBeforeUpstreamRead 在扫描器向上游读取新数据之前调用 flush。
//
// bufio.Scanner 只在缓冲里没有完整行时才调用 Read，所以 flush 恰好发生在
// "要等上游下一批数据"之前：已经到达的行不会被延后写给客户端，而同一次读取里
// 到达的多行（data 行与事件间空行、一次到达的多个事件）合并成一次 flush，
// 不再每行一次写系统调用。
type flushBeforeUpstreamRead struct {
	r     io.Reader
	flush func()
}

func (f *flushBeforeUpstreamRead) Read(p []byte) (int, error) {
	f.flush()
	return f.r.Read(p)
}

// newUpstreamSSEScanner 构造读取上游 SSE 流的行扫描器，按配置放大单行上限。
func (s *OpenAIGatewayService) newUpstreamSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))
	return scanner
}

// newStreamHeaderWriter 返回幂等的 SSE 响应头写入闭包：首次调用时透传过滤后的
// 上游响应头并写入标准 SSE 头 + 200 状态码，后续调用为 no-op。延迟到首个事件
// 写出前才提交响应头，使上游早期失败仍可改走 failover 或非流式错误响应。
func (s *OpenAIGatewayService) newStreamHeaderWriter(c *gin.Context, upstream http.Header) func() {
	headersWritten := false
	return func() {
		if headersWritten {
			return
		}
		headersWritten = true
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), upstream, s.responseHeaderFilter)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(http.StatusOK)
	}
}

// readOpenAIUpstreamError 读取上游错误体并把 resp.Body 回卷为可重读的副本
// （下游 handleXxxErrorResponse 需要再次读取），返回原始错误体与脱敏后的
// 上游错误消息。
func (s *OpenAIGatewayService) readOpenAIUpstreamError(resp *http.Response) ([]byte, string) {
	respBody, upstreamMsg, _ := s.readOpenAIUpstreamErrorWithCompleteness(resp)
	return respBody, upstreamMsg
}

func (s *OpenAIGatewayService) readOpenAIUpstreamErrorWithCompleteness(resp *http.Response) ([]byte, string, bool) {
	limit := openAIUpstreamErrorBodyReadLimitForConfig(nil)
	if s != nil {
		limit = openAIUpstreamErrorBodyReadLimitForConfig(s.cfg)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	complete := readErr == nil && int64(len(respBody)) <= limit
	if int64(len(respBody)) > limit {
		respBody = respBody[:limit]
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	return respBody, upstreamMsg, complete
}

// failoverOpenAIUpstreamHTTPError 对 >=400 的上游响应做 failover 判定：命中时
// 记录 ops 事件、执行账号级错误处置并返回 *UpstreamFailoverError；未命中返回
// nil，调用方继续走各自端点格式的非 failover 错误处理链。
func (s *OpenAIGatewayService) failoverOpenAIUpstreamHTTPError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	respBody []byte,
	upstreamMsg string,
	upstreamModel string,
) *UpstreamFailoverError {
	return s.failoverOpenAIUpstreamHTTPErrorForSource(ctx, nil, c, account, resp, respBody, upstreamMsg, upstreamModel)
}

func (s *OpenAIGatewayService) failoverOpenAIUpstreamHTTPErrorForSource(
	ctx context.Context,
	source *OpenAIResultSource,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	respBody []byte,
	upstreamMsg string,
	upstreamModel string,
) *UpstreamFailoverError {
	shouldFailover := s.shouldFailoverOpenAIUpstreamResponseForSource(ctx, source, account, resp.StatusCode, resp.Header, upstreamMsg, respBody)
	tempUnscheduled := false
	if c != nil && account != nil && account.Platform != PlatformGrok && !shouldFailover && !IsResponseCommitted(c) && s.rateLimitService != nil {
		tempUnscheduled = s.rateLimitService.checkErrorPolicyForSource(ctx, source, account, resp.StatusCode, respBody, upstreamModel) == ErrorPolicyTempUnscheduled
		shouldFailover = tempUnscheduled
	}
	if account != nil && account.Platform == PlatformGrok {
		shouldFailover = s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
	}
	if account != nil && account.Platform == PlatformGrok {
		s.handleGrokAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
	}
	if !shouldFailover {
		return nil
	}
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "failover",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	shouldDisable := tempUnscheduled
	if account.Platform != PlatformGrok && !tempUnscheduled {
		shouldDisable = s.handleOpenAIAccountUpstreamErrorForSource(ctx, source, account, resp.StatusCode, resp.Header, respBody, upstreamModel)
	}
	retryableOnSameAccount := !shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody))
	return s.newOpenAIAccountFailoverErrorForSource(
		ctx,
		source,
		account,
		resp.StatusCode,
		respBody,
		upstreamMsg,
		openAIAccountFailoverOptions{
			ResponseHeaders:        resp.Header,
			ClassificationHeaders:  resp.Header,
			AccountDisabled:        shouldDisable,
			RetryableOnSameAccount: retryableOnSameAccount,
		},
	)
}

// openAIChatCompletionsTargetURL 解析账号的（非 Grok）Chat Completions 上游端点。
func (s *OpenAIGatewayService) openAIChatCompletionsTargetURL(account *Account) (string, error) {
	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		if account.IsMultiProtocolAPIKey() {
			// 多协议网关缺 base 时必须显式失败：回落官方域名会把第三方 key
			// 明文发到 api.openai.com。
			return "", fmt.Errorf("account %d has no openai base url", account.ID)
		}
		baseURL = "https://api.openai.com"
	}
	validatedURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return buildOpenAIChatCompletionsURL(validatedURL), nil
}

// resolveCCFallbackTarget 解析两条 CC 回退路径共用的账号凭证与上游端点
// （回退路径仅面向 APIKey 账号，凭证恒为 openai api_key）。
func (s *OpenAIGatewayService) resolveCCFallbackTarget(account *Account) (apiKey string, targetURL string, err error) {
	apiKey = strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return "", "", fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err = s.openAIChatCompletionsTargetURL(account)
	if err != nil {
		return "", "", err
	}
	return apiKey, targetURL, nil
}

// sendCCUpstreamRequest 构建并发送 CC 上游请求：分离的上游 context、OpenAI HTTP
// profile、标准头（含流式 Accept 切换）、客户端 header 白名单透传、自定义 UA 与
// 账号级 header 覆写，最后经代理发出。传输层失败（DNS/TCP/TLS，无 HTTP 响应）
// 统一由 handleOpenAIUpstreamTransportError 归一为 failover。
//
// userAgent 为空时保留默认 UA；Grok 的默认 UA 兜底由调用方解析后传入。
func (s *OpenAIGatewayService) sendCCUpstreamRequest(
	ctx context.Context,
	source *OpenAIResultSource,
	c *gin.Context,
	account *Account,
	targetURL string,
	body []byte,
	stream bool,
	bearerToken string,
	userAgent string,
	grokCacheIdentity string,
) (*http.Response, context.Context, error) {
	// DeepSeek thinking mode 要求历史 assistant 回传 reasoning_content。
	// Responses→CC 回退在加密-only / 缺 reasoning item 且缓存未命中时会漏掉该
	// 字段，上游 400 "The `reasoning_content` in the thinking mode must be
	// passed back to the API"。在共用出站点补空格占位，真实明文不覆盖。
	body = ensureDeepSeekChatReasoningPlaceholders(account, body)
	// AI Studio rejects replayed tool calls without a Gemini thought signature.
	body = ensureGeminiChatThoughtSignatures(account, body)
	// Ollama Cloud 请求期定价预检（raw CC 出站）：未定价模型在任何上游 I/O 之前
	// 显式 400，且 400 已由 helper 写出。非 failover 错误 ⇒ 不换号、不写账号处置。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, ctx, err
	}
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	releaseUpstreamCtx()
	if err != nil {
		return nil, ctx, fmt.Errorf("build upstream request: %w", err)
	}
	// 记录本次实际选择的协议端点，供错误日志和用量日志在没有
	// OpenAIForwardResult（例如 503/传输失败）时使用。每次发送都覆盖，
	// 避免 Gin context 在账号 failover 尝试之间残留旧端点。
	SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+bearerToken)
	if stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	} else {
		upstreamReq.Header.Set("Accept", "application/json")
	}

	// 透传白名单中的客户端 header。详见 openaiCCRawAllowedHeaders 的设计说明。
	for key, values := range c.Request.Header {
		lowerKey := strings.ToLower(key)
		if openaiCCRawAllowedHeaders[lowerKey] {
			for _, v := range values {
				upstreamReq.Header.Add(key, v)
			}
		}
	}
	if userAgent != "" {
		upstreamReq.Header.Set("user-agent", userAgent)
	}

	if account.Platform == PlatformGrok {
		if account.IsGrokOAuth() {
			applyGrokCLIHeaders(upstreamReq.Header)
		}
		applyGrokCacheHeaders(upstreamReq.Header, grokCacheIdentity)
	}
	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, upstreamReq.Header)
	applyOpenAIChatSessionIDHeader(c, account, upstreamReq.Header, body)

	// 账号级请求头覆写：放在所有内置默认头（含 Grok CLI 身份头）之后应用，
	// 使配置值获得除共享传输层强制头之外的最高优先级。
	account.ApplyHeaderOverrides(upstreamReq.Context(), upstreamReq.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, upstreamReq.Header, body)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	if err != nil {
		return nil, ctx, s.handleOpenAIUpstreamTransportErrorForSource(ctx, source, c, account, err, openAIStandardUpstreamRequest)
	}
	responseCtx := ctx
	if account.IsOpenAI() {
		responseCtx = withOpenAIResponseHeadersObservedAt(ctx, time.Now())
	}
	return resp, responseCtx, nil
}

// ccStreamScanState 是 scanCCStream 返回的读取状态快照。
type ccStreamScanState struct {
	// Usage 为 include_usage chunk 中最近一次出现的用量（上游可能重复发送，
	// 总是保留最新值）；终态事件中的用量由调用方在 finalize 阶段自行覆盖。
	Usage OpenAIUsage
	// UsageObserved records an actual root usage object, including an empty one.
	UsageObserved bool
	// FirstTokenMs 为首个实际输出 chunk（排除 usage-only chunk）的到达时延。
	FirstTokenMs *int
	// SawDone 表示上游发出了 [DONE] 哨兵。
	SawDone bool
	// Err 为 scanner 读错误（客户端 context 取消不属于此类，会原样带出）。
	// 非 nil 时调用方必须跳过 finalize 并返回 usage-incomplete 错误，避免
	// 把上游截断伪装成正常收尾。
	Err error
	// RequestRejection and TerminalPayload describe the complete failed frame
	// that ended this scan, before conversion could synthesize a success.
	RequestRejection *openAIRequestRejection
	TerminalPayload  []byte
}

// scanCCStream 驱动两条 CC 回退路径共享的 SSE 读循环：提取 data 行、在 [DONE]
// 哨兵处停止、保留最新 usage、记录首 token 时延，并把每个解析成功的 chunk 交给
// emit 回调做各自的协议转换与写出。读错误按既有约定过滤 context 取消类噪声后
// 记入 Warn 日志。account 与 upstreamModel 用于在解析成 chunk 之前对原始 SSE 行
// 做 Ollama Cloud DeepSeek reasoning 归一化（未命中时字节级透传，语义等同不挂）。
func (s *OpenAIGatewayService) scanCCStream(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	logPrefix string,
	requestID string,
	startTime time.Time,
	emit func(*apicompat.ChatCompletionsChunk),
) ccStreamScanState {
	var st ccStreamScanState

	processPayload := func(payload []byte, eventType string) bool {
		if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
			observer.ObserveOpenAI(payload, "")
		}
		if usage := extractCCStreamUsage(string(payload)); usage != nil {
			st.Usage = *usage
			st.UsageObserved = true
		}
		if account.Platform == PlatformOpenAI {
			eventType = resolveOpenAIHTTPEventType(payload, eventType)
			if rejection, rejected := parseOpenAIRequestRejection(payload, eventType, resp.StatusCode); rejected {
				st.RequestRejection = &rejection
				st.TerminalPayload = payload
				return true
			}
		}
		var chunk apicompat.ChatCompletionsChunk
		if err := json.Unmarshal(payload, &chunk); err != nil {
			logger.L().Warn(logPrefix+": failed to parse chat stream chunk", zap.Error(err), zap.String("request_id", requestID))
			return false
		}
		if st.FirstTokenMs == nil && !isOpenAIChatUsageOnlyStreamChunk(string(payload)) && chatChunkStartsResponsesOutput(&chunk) {
			milliseconds := int(time.Since(startTime).Milliseconds())
			st.FirstTokenMs = &milliseconds
		}
		emit(&chunk)
		return false
	}
	processFrame := func(frame openAICompatSSEFrame) bool {
		stopped := false
		emitOpenAISSEDataPayloads(strings.Split(frame.Data, "\n"), func(payload []byte) {
			if !stopped {
				stopped = processPayload(payload, frame.EventType)
			}
		})
		return stopped
	}
	var parser openAICompatSSEFrameParser
	scanner := s.newUpstreamSSEScanner(resp.Body)
	for scanner.Scan() {
		line := applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, scanner.Text())
		if isOpenAICompatDoneSentinelLine(line) {
			if frame, complete := parser.Finish(); complete && processFrame(frame) {
				return st
			}
			st.SawDone = true
			break
		}
		assemblingErrorFrame := parser.eventType != "" || len(parser.dataLines) > 0
		if account.Platform == PlatformOpenAI && !assemblingErrorFrame {
			if eventType, named := extractOpenAISSEEventLine(line); named {
				assemblingErrorFrame = eventType == "error" || eventType == "response.failed"
			}
		}
		if assemblingErrorFrame {
			if frame, complete := parser.AddLine(line); complete && processFrame(frame) {
				return st
			}
			continue
		}
		payload, dataLine := extractOpenAISSEDataLine(line)
		if !dataLine || strings.TrimSpace(payload) == "" {
			continue
		}
		if account.Platform == PlatformOpenAI {
			errorEnvelope := gjson.Get(payload, "error").IsObject() || gjson.Get(payload, "response.error").IsObject()
			if errorEnvelope || isOpenAISSERequestRejectionCandidate([]byte(payload)) || !gjson.Valid(payload) {
				parser.AddLine(line)
				continue
			}
		}
		if processPayload([]byte(payload), "") {
			return st
		}
	}
	if err := scanner.Err(); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn(logPrefix+": stream read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
		st.Err = err
		return st
	}
	if frame, complete := parser.Finish(); complete && processFrame(frame) {
		return st
	}

	return st
}

// logCCStreamMissingDoneSentinel 记录"上游未发 [DONE] 哨兵即结束"的 debug 日志。
func logCCStreamMissingDoneSentinel(logPrefix, requestID string) {
	logger.L().Debug(logPrefix+": upstream stream ended without done sentinel",
		zap.String("request_id", requestID),
	)
}

type ccBufferedResponseReadResult struct {
	Response         *apicompat.ChatCompletionsResponse
	Usage            OpenAIUsage
	UsageObserved    bool
	RequestRejection *openAIRequestRejection
	TerminalPayload  []byte
}

// readCCUpstreamJSONResponse 读取 CC JSON 及 usage，将已解析拒绝交给调用方的
// 协议 writer；读取和解码失败仍通过 writeError 回写。account 与 upstreamModel
// 用于在解码前应用既有的 Ollama Cloud DeepSeek reasoning 归一化。
func (s *OpenAIGatewayService) readCCUpstreamJSONResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	writeError compatErrorWriter,
) (ccBufferedResponseReadResult, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return ccBufferedResponseReadResult{}, fmt.Errorf("read upstream body: %w", err)
	}

	usage, usageObserved := extractOpenAIUsageFromJSONBytes(respBody)
	if account.Platform == PlatformOpenAI {
		if rejection, rejected := parseOpenAIRequestRejection(respBody, "", resp.StatusCode); rejected {
			if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
				observer.ObserveOpenAI(respBody, "")
			}
			return ccBufferedResponseReadResult{
				Usage:            usage,
				UsageObserved:    usageObserved,
				RequestRejection: &rejection,
				TerminalPayload:  respBody,
			}, nil
		}
	}

	// Ollama Cloud DeepSeek 出站：在解析成结构体之前把 message/delta 里的
	// reasoning/thinking 归一化成 reasoning_content，让协议转换器看到与官方
	// DeepSeek 完全一致的形态。
	respBody = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, respBody)

	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return ccBufferedResponseReadResult{}, fmt.Errorf("parse chat completions response: %w", err)
	}
	// 观察上游 CC JSON 回显的 model / service_tier（计费以回显为准）。
	// CC JSON 无 type 字段，按 untyped payload 观察（上游约束）。
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.ObserveOpenAI(respBody, "")
	}

	return ccBufferedResponseReadResult{
		Response:      &ccResp,
		Usage:         usage,
		UsageObserved: usageObserved,
	}, nil
}

// writeOpenAIResponsesFallbackError uses the existing Responses error writer
// so a failure after a queue heartbeat has committed the Responses stream
// remains a valid SSE terminal.
func writeOpenAIResponsesFallbackError(c *gin.Context, statusCode int, errType, message string) {
	writeOpenAIClientErrorResponse(c, statusCode, map[string]string{
		"type":    errType,
		"message": message,
	})
}

// writeOpenAICompatRequestRejection keeps the upstream failure facts separate
// from the status and message selected for the current downstream protocol.
func (s *OpenAIGatewayService) writeOpenAICompatRequestRejection(
	c *gin.Context,
	source *OpenAIResultSource,
	account *Account,
	resp *http.Response,
	payload []byte,
	rejection openAIRequestRejection,
	usage *OpenAIUsage,
	writeError compatErrorWriter,
) error {
	publicError, message := s.recordOpenAIRequestRejection(
		c.Request.Context(), source, resp, c, account, payload, rejection, usage, "http_error",
	)
	errorType := publicError.ErrorType
	if errorType == "" {
		errorType = openAIUpstreamClientErrorFallbackType
	}
	cyber := strings.EqualFold(strings.TrimSpace(rejection.Error.Get("code").String()), "cyber_policy")
	if cyber {
		errorType = "invalid_request_error"
		if strings.TrimSpace(publicError.Error.Get("message").String()) == "" {
			message = "Request blocked by upstream cyber-security policy"
		}
	}
	MarkResponseCommitted(c)
	writeError(c, rejection.StatusCode, errorType, message)
	if cyber {
		return &OpenAIRequestRejectionError{cause: fmt.Errorf("openai cyber_policy: %s", message)}
	}
	return &OpenAIRequestRejectionError{cause: fmt.Errorf("upstream request rejected: %s", message)}
}

// Compatibility exits already apply display rules to HTTP errors and to
// Responses stream failures. Raw and CC conversion HTTP 200 exits do not.
func (s *OpenAIGatewayService) writeOpenAICompatRequestRejectionWithRule(
	c *gin.Context,
	source *OpenAIResultSource,
	account *Account,
	resp *http.Response,
	payload []byte,
	rejection openAIRequestRejection,
	usage *OpenAIUsage,
	writeError compatErrorWriter,
) error {
	if strings.EqualFold(strings.TrimSpace(rejection.Error.Get("code").String()), "cyber_policy") {
		return s.writeOpenAICompatRequestRejection(c, source, account, resp, payload, rejection, usage, writeError)
	}
	ruleBody := s.redactAgentIdentitySensitiveBody(c.Request.Context(), account, payload)
	writeMappedError := func(c *gin.Context, status int, errType, message string) {
		if mappedStatus, mappedType, mappedMessage, matched := applyErrorPassthroughRuleWithMessage(
			c, account.Platform, rejection.StatusCode, ruleBody, status, errType, message,
			func([]byte) string { return message },
		); matched {
			status, errType, message = mappedStatus, mappedType, mappedMessage
		}
		writeError(c, status, errType, message)
	}
	return s.writeOpenAICompatRequestRejection(c, source, account, resp, payload, rejection, usage, writeMappedError)
}
