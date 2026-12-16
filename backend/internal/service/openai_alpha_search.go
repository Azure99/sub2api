package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	chatgptCodexAlphaSearchURL   = "https://chatgpt.com/backend-api/codex/alpha/search"
	openAIPlatformAlphaSearchURL = "https://api.openai.com/v1/alpha/search"

	OpenAIAlphaSearchRejectedReason GatewayFailureReason = "openai_alpha_search_rejected"
)

// ForwardAlphaSearch proxies Codex standalone web search without binding the
// evolving alpha request or response schema.
//
// 返回值约定：仅当上游返回 2xx（一次真实成功的搜索）时返回非 nil 的
// *OpenAIForwardResult（WebSearchCalls=1，供按次计费）；上游错误被原样透传
// 给客户端时返回 nil result，不产生计费；实际来源单独供调度清理使用。
func (s *OpenAIGatewayService) ForwardAlphaSearch(ctx context.Context, c *gin.Context, account *Account, body []byte) (*OpenAIForwardResult, *OpenAIResultSource, error) {
	var source *OpenAIResultSource
	if s == nil || c == nil || account == nil {
		return nil, source, fmt.Errorf("service, context, and account are required")
	}
	if err := validateOpenAIHTTPRecoverySelectedAccount(ctx, account); err != nil {
		return nil, source, err
	}
	identitySource, err := s.prepareCodexAccountIdentitySource(ctx, c, account)
	if err != nil {
		return nil, source, err
	}
	if account.IsShadow() && account.GetCodexFingerprintMode() == codexFingerprintDevice && !account.IsOpenAIPassthroughEnabled() {
		identitySource = snapshotOAuthRefreshAccount(identitySource)
		c.Set(codexAccountIdentitySourceContextKey, identitySource)
		ctx = withOpenAIAttemptCredentials(ctx, account, identitySource)
	}
	modelResult := gjson.GetBytes(body, "model")
	requestedModel := strings.TrimSpace(modelResult.String())
	if modelResult.Type != gjson.String || requestedModel == "" {
		return nil, source, fmt.Errorf("model is required")
	}

	upstreamModel := normalizeOpenAIModelForUpstream(account, account.GetMappedModel(requestedModel))
	if upstreamModel != "" && upstreamModel != requestedModel {
		body = ReplaceModelInBody(body, upstreamModel)
	}
	sanitizedBody, err := sanitizeOpenAIAlphaSearchBody(body)
	if err != nil {
		return nil, source, fmt.Errorf("sanitize alpha search request body: %w", err)
	}
	body = sanitizedBody

	token, source, err := s.getOpenAIResultToken(ctx, account)
	if err != nil {
		return nil, source, err
	}
	if strictSource := OpenAIStrictResultSource(source); strictSource != nil {
		ctx = withOpenAIAttemptCredentials(ctx, account, strictSource.Credential)
		c.Set(codexAccountIdentitySourceContextKey, strictSource.Credential)
	}
	if err := s.validateOpenAIShadowAttemptCredentials(ctx, account); err != nil {
		return nil, source, err
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	source, err = s.ensureOpenAIAlphaSearchAuthMetadata(ctx, source, account, token, proxyURL)
	if err != nil {
		return nil, source, err
	}
	if strictSource := OpenAIStrictResultSource(source); strictSource != nil {
		ctx = withOpenAIAttemptCredentials(ctx, account, strictSource.Credential)
		c.Set(codexAccountIdentitySourceContextKey, strictSource.Credential)
	}
	SetOpsUpstreamModel(c, upstreamModel)

	// Codex Personal Access Token（at-...）目前可访问 ChatGPT Codex
	// /responses，但会被 standalone /alpha/search 的 access enforcement
	// 拒绝为 no_matching_rule。对 PAT 账号使用等价的 hosted web_search
	// Responses 路径兜底，避免把可用账号误判为搜索不可用。
	authenticationAccount := account
	if strictSource := OpenAIStrictResultSource(source); strictSource != nil {
		authenticationAccount = strictSource.Credential
	}
	if authenticationAccount.IsOpenAIPersonalAccessToken() {
		result, err := s.forwardAlphaSearchViaResponsesWebSearch(ctx, source, c, account, body, token, proxyURL, requestedModel, upstreamModel)
		return result, source, err
	}

	req, err := s.buildOpenAIAlphaSearchRequest(ctx, c, account, body, token)
	if err != nil {
		return nil, source, err
	}
	source = openAIResultSourceFromAuthenticationRequest(req, source)

	upstreamStart := time.Now()
	resp, err := s.doOpenAIUpstream(req, proxyURL, account)
	headerObservedAt := time.Now()
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
	if err != nil {
		return nil, source, s.handleOpenAIUpstreamTransportErrorForSource(ctx, source, c, account, err, openAIPassthroughUpstreamRequest)
	}
	defer func() { _ = resp.Body.Close() }()
	quotaSnapshot := parseCodexRateLimitHeadersAt(resp.Header, headerObservedAt)
	responseCtx := withOpenAIResponseHeadersObservedAt(ctx, headerObservedAt)

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, source, fmt.Errorf("read alpha search response: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		if account.IsOpenAI() {
			if rejection, rejected := parseOpenAIRequestRejection(respBody, "", resp.StatusCode); rejected {
				if !account.IsShadow() {
					s.updateCodexUsageSnapshotForSource(ctx, source, account.ID, quotaSnapshot)
				}
				s.recordOpenAIRequestRejection(
					ctx, source, resp, c, account, respBody, rejection, nil, "http_error",
				)
				publicBody := s.redactAgentIdentitySensitiveBody(ctx, account, respBody)
				s.writeAlphaSearchRequestRejection(c, rejection.StatusCode, resp.Header, publicBody)
				return nil, source, nil
			}
		}
		upstreamMessage := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
		shouldFailover := s.shouldFailoverOpenAIUpstreamResponseForSource(ctx, source, account, resp.StatusCode, resp.Header, upstreamMessage, respBody)
		if isOpenAIAlphaSearchEndpointUnsupported(account, resp.StatusCode) {
			shouldFailover = true
		}
		if shouldFailover {
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			// alpha/search 是独立的工具端点，单次 401 不能证明账号的模型调用
			// 凭据全局失效。若沿用通用 401 逻辑，PAT 会因没有 refresh_token
			// 被永久标记为 error；历史导入且缺少 auth_mode 标记的 at- token 也会
			// 漏过 PAT 类型判断。这里仍允许本次请求换号，但不修改任何账号状态；
			// 真正的凭据失效由普通 Responses 请求或 whoami 校验判定。
			shouldDisable := false
			if shouldApplyOpenAIAlphaSearchAccountErrorSideEffects(resp.StatusCode, upstreamMessage, respBody) {
				shouldDisable = s.handleFailoverSideEffectsForSource(responseCtx, source, resp, account, respBody, openAIAlphaSearchSchedulingModel(account, requestedModel))
			}
			retryableOnSameAccount := !shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode)
			if openAIHTTPRecoveryEnabled(ctx, source, account) || account.IsOpenAIOAuthLike() && resp.StatusCode == http.StatusTooManyRequests {
				return nil, source, s.newOpenAIAccountFailoverErrorForSource(
					ctx,
					source,
					account,
					resp.StatusCode,
					respBody,
					upstreamMessage,
					openAIAccountFailoverOptions{
						ResponseHeaders:        resp.Header,
						ClassificationHeaders:  resp.Header,
						AccountDisabled:        shouldDisable,
						RetryableOnSameAccount: retryableOnSameAccount,
					},
				)
			}
			if isOpenAIHTTPUpstreamAccessStateError(resp.StatusCode, upstreamMessage, respBody) {
				failoverErr := newOpenAIUpstreamFailoverError(resp.StatusCode, resp.Header, respBody, upstreamMessage, retryableOnSameAccount)
				failoverErr.ResultSource = source
				return nil, source, failoverErr
			}
			return nil, source, &UpstreamFailoverError{
				ResultSource:           source,
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: retryableOnSameAccount,
			}
		}
	}

	// API key 中转可能只拒绝独立搜索端点。上面的既有分类（访问状态、transient
	// 等）保持原有副作用；明确请求拒绝已在错误入口返回。其余会被直接透传的
	// 400 除上下文窗口超限外，直接换号，不重试同一账号，也不把这次 400
	// 计入账号健康；耗尽时仍透传最后一次上游响应。
	if account.Type == AccountTypeAPIKey && resp.StatusCode == http.StatusBadRequest &&
		!isOpenAIContextWindowError(sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody))), respBody) {
		return nil, source, &UpstreamFailoverError{
			ResultSource:    source,
			StatusCode:      resp.StatusCode,
			ResponseBody:    respBody,
			ResponseHeaders: resp.Header,
			Reason:          OpenAIAlphaSearchRejectedReason,
		}
	}

	if !account.IsShadow() {
		s.updateCodexUsageSnapshotForSource(ctx, source, account.ID, quotaSnapshot)
	}
	s.WriteAlphaSearchResponse(c, resp.StatusCode, resp.Header, respBody)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// 非 2xx（错误/重定向）已原样透传给客户端：不是一次成功的搜索，不计费。
		return nil, source, nil
	}
	return &OpenAIForwardResult{
		ResultSource:    source,
		RequestID:       strings.TrimSpace(resp.Header.Get("x-request-id")),
		UpstreamHeaders: resp.Header,
		Model:           requestedModel,
		UpstreamModel:   upstreamModel,
		Duration:        time.Since(upstreamStart),
		WebSearchCalls:  1,
	}, source, nil
}

// WriteAlphaSearchResponse forwards the selected standalone search response, including an exhausted upstream 400.
func (s *OpenAIGatewayService) WriteAlphaSearchResponse(c *gin.Context, status int, headers http.Header, body []byte) {
	writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), headers, s.responseHeaderFilter)
	contentType := headers.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(status, contentType, body)
}

func (s *OpenAIGatewayService) writeAlphaSearchRequestRejection(c *gin.Context, status int, headers http.Header, body []byte) {
	filtered, ok := stripOpenAISafetyReviewDetailsForClientEvent(body, "error")
	if !ok {
		writeOpenAIClientErrorResponse(c, http.StatusBadGateway, map[string]string{
			"type":    "upstream_error",
			"message": "Failed to remove upstream safety review details",
		})
		return
	}
	s.WriteAlphaSearchResponse(c, status, headers, filtered)
}

func (s *OpenAIGatewayService) forwardAlphaSearchViaResponsesWebSearch(
	ctx context.Context,
	source *OpenAIResultSource,
	c *gin.Context,
	account *Account,
	alphaBody []byte,
	token string,
	proxyURL string,
	requestedModel string,
	upstreamModel string,
) (*OpenAIForwardResult, error) {
	if upstreamModel == "" {
		upstreamModel = requestedModel
	}
	responsesBody, err := buildOpenAIAlphaSearchResponsesWebSearchBody(alphaBody, upstreamModel)
	if err != nil {
		return nil, err
	}
	req, err := s.buildOpenAIAlphaSearchResponsesWebSearchRequest(ctx, c, account, alphaBody, responsesBody, token)
	if err != nil {
		return nil, err
	}
	source = openAIResultSourceFromAuthenticationRequest(req, source)
	SetActualOpenAIUpstreamEndpoint(c, "/v1/responses")

	upstreamStart := time.Now()
	resp, err := s.doOpenAIUpstream(req, proxyURL, account)
	headerObservedAt := time.Now()
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportErrorForSource(ctx, source, c, account, err, openAIPassthroughUpstreamRequest)
	}
	defer func() { _ = resp.Body.Close() }()
	quotaSnapshot := parseCodexRateLimitHeadersAt(resp.Header, headerObservedAt)
	responseCtx := withOpenAIResponseHeadersObservedAt(ctx, headerObservedAt)

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, fmt.Errorf("read alpha search responses fallback response: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		if account.IsOpenAI() {
			if rejection, rejected := parseOpenAIRequestRejection(respBody, "", resp.StatusCode); rejected {
				s.recordOpenAIRequestRejection(
					ctx, source, resp, c, account, respBody, rejection, nil, "http_error",
				)
				publicBody := s.redactAgentIdentitySensitiveBody(ctx, account, respBody)
				s.writeAlphaSearchRequestRejection(c, rejection.StatusCode, resp.Header, publicBody)
				return nil, nil
			}
		}
		upstreamMessage := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
		if s.shouldFailoverOpenAIUpstreamResponseForSource(ctx, source, account, resp.StatusCode, resp.Header, upstreamMessage, respBody) {
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			// 仍按 alpha/search 工具请求处理：PAT 的工具链路失败不能直接永久置错。
			shouldDisable := false
			if shouldApplyOpenAIAlphaSearchAccountErrorSideEffects(resp.StatusCode, upstreamMessage, respBody) {
				shouldDisable = s.handleFailoverSideEffectsForSource(responseCtx, source, resp, account, respBody, openAIAlphaSearchSchedulingModel(account, requestedModel))
			}
			retryableOnSameAccount := !shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode)
			if openAIHTTPRecoveryEnabled(ctx, source, account) || account.IsOpenAIOAuthLike() && resp.StatusCode == http.StatusTooManyRequests {
				return nil, s.newOpenAIAccountFailoverErrorForSource(
					ctx,
					source,
					account,
					resp.StatusCode,
					respBody,
					upstreamMessage,
					openAIAccountFailoverOptions{
						ResponseHeaders:        resp.Header,
						ClassificationHeaders:  resp.Header,
						AccountDisabled:        shouldDisable,
						RetryableOnSameAccount: retryableOnSameAccount,
					},
				)
			}
			if isOpenAIHTTPUpstreamAccessStateError(resp.StatusCode, upstreamMessage, respBody) {
				failoverErr := newOpenAIUpstreamFailoverError(resp.StatusCode, resp.Header, respBody, upstreamMessage, retryableOnSameAccount)
				failoverErr.ResultSource = source
				return nil, failoverErr
			}
			return nil, &UpstreamFailoverError{
				ResultSource:           source,
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: retryableOnSameAccount,
			}
		}
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		s.WriteAlphaSearchResponse(c, resp.StatusCode, resp.Header, respBody)
		return nil, nil
	}

	if !account.IsShadow() {
		s.updateCodexUsageSnapshotForSource(ctx, source, account.ID, quotaSnapshot)
	}
	alphaRespBody, err := openAIAlphaSearchResponseFromResponsesSSE(respBody)
	if err != nil {
		var terminal *openAIAlphaSearchTerminalFailure
		if errors.As(err, &terminal) && account.IsOpenAI() {
			if rejection, rejected := parseOpenAIRequestRejection(terminal.payload, terminal.eventType, resp.StatusCode); rejected {
				usage := s.parseSSEUsageFromBody(string(respBody))
				publicError, message := s.recordOpenAIRequestRejection(
					ctx, source, resp, c, account, terminal.payload, rejection, usage, "http_error",
				)
				clientError := openAIRequestRejectionClientFields(publicError, "invalid_request_error", message)
				clientBody, marshalErr := json.Marshal(map[string]any{"error": clientError})
				if marshalErr != nil {
					return nil, fmt.Errorf("marshal alpha search request rejection: %w", marshalErr)
				}
				headers := resp.Header.Clone()
				headers.Set("Content-Type", "application/json")
				s.WriteAlphaSearchResponse(c, rejection.StatusCode, headers, clientBody)
				return nil, nil
			}
		}
		if openAIHTTPRecoveryEnabled(ctx, source, account) && terminal != nil {
			message := extractOpenAISSEErrorMessage(terminal.payload)
			status := openAIStreamFailedEventSemanticStatus(terminal.payload, message)
			model := openAIAlphaSearchSchedulingModel(account, requestedModel)
			classificationHeaders := resp.Header
			if status == http.StatusTooManyRequests {
				classificationHeaders = openAIWSSemantic429Headers(account, model, resp.Header)
			}
			if !deviceHTTPCapacity(status, classificationHeaders, terminal.payload, message) {
				return nil, err
			}
			shouldDisable := false
			if shouldApplyOpenAIAlphaSearchAccountErrorSideEffects(status, message, terminal.payload) {
				shouldDisable = s.handleOpenAIAccountUpstreamErrorForSource(ctx, source, account, status, classificationHeaders, terminal.payload, model)
			}
			return nil, s.newOpenAIAccountFailoverErrorForSource(
				ctx,
				source,
				account,
				status,
				terminal.payload,
				message,
				openAIAccountFailoverOptions{
					ResponseHeaders:       resp.Header,
					ClassificationHeaders: classificationHeaders,
					AccountDisabled:       shouldDisable,
				},
			)
		}
		return nil, err
	}
	c.Data(http.StatusOK, "application/json", alphaRespBody)
	return &OpenAIForwardResult{
		ResultSource:     source,
		RequestID:        strings.TrimSpace(resp.Header.Get("x-request-id")),
		UpstreamHeaders:  resp.Header,
		Model:            requestedModel,
		UpstreamModel:    upstreamModel,
		UpstreamEndpoint: "/v1/responses",
		ResponseHeaders:  resp.Header.Clone(),
		HeaderObservedAt: headerObservedAt,
		Duration:         time.Since(upstreamStart),
		WebSearchCalls:   1,
	}, nil
}

func openAIAlphaSearchSchedulingModel(account *Account, requestedModel string) string {
	return canonicalOpenAIAccountSchedulingModel(account, requestedModel)
}

func (s *OpenAIGatewayService) buildOpenAIAlphaSearchResponsesWebSearchRequest(ctx context.Context, c *gin.Context, account *Account, alphaBody []byte, body []byte, token string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))

	authHeaders, authenticationCredential, err := s.buildOpenAIAuthenticationHeadersWithCredential(ctx, account, token)
	if err != nil {
		return nil, fmt.Errorf("build openai authentication headers: %w", err)
	}
	req = withOpenAIAuthenticationRequestResultSource(req, account, authenticationCredential)
	for key, values := range authHeaders {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	req.Host = "chatgpt.com"
	if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, req.Header, account); err != nil {
		return nil, fmt.Errorf("resolve chatgpt account headers: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	if turnMetadata := openAIAlphaSearchInboundHeader(c, "X-Codex-Turn-Metadata"); turnMetadata != "" {
		req.Header.Set("X-Codex-Turn-Metadata", turnMetadata)
	}
	canonical := resolveCodexOutboundIdentity("")
	if version := openAIAlphaSearchInboundHeader(c, "Version"); version != "" {
		req.Header.Set("Version", version)
	} else {
		req.Header.Set("Version", canonical.version)
	}
	if originator := openAIAlphaSearchInboundHeader(c, "Originator"); originator != "" {
		req.Header.Set("Originator", originator)
	} else {
		req.Header.Set("Originator", canonical.originator)
	}
	if customUA := account.GetOpenAIUserAgent(); customUA != "" {
		req.Header.Set("User-Agent", customUA)
	} else if userAgent := openAIAlphaSearchInboundHeader(c, "User-Agent"); userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	} else {
		req.Header.Set("User-Agent", canonical.userAgent)
	}
	if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		req.Header.Set("User-Agent", canonical.userAgent)
	}
	apiKeyID := getAPIKeyIDFromContext(c)
	if sessionID := strings.TrimSpace(gjson.GetBytes(alphaBody, "id").String()); sessionID != "" {
		isolated := isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), sessionID)
		req.Header.Set("Session_ID", isolated)
		req.Header.Set("Conversation_ID", isolated)
	}
	applyCodexAccountIdentityHeaders(req.Header, codexAccountIdentitySource(c, account), apiKeyID)
	enforceCodexIdentityHeadersWithUA(req.Header, s.codexIdentityOverrideUA(account))
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	preserveOpenAIAlphaSearchNativeResidencyHeader(c, account, req.Header)
	return req, nil
}

func buildOpenAIAlphaSearchResponsesWebSearchBody(alphaBody []byte, model string) ([]byte, error) {
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("model is required")
	}
	tool := map[string]any{"type": "web_search"}
	if contextSize := strings.TrimSpace(gjson.GetBytes(alphaBody, "settings.search_context_size").String()); contextSize != "" {
		tool["search_context_size"] = contextSize
	}
	if userLocation := gjson.GetBytes(alphaBody, "settings.user_location"); userLocation.IsObject() {
		var loc map[string]any
		if err := json.Unmarshal([]byte(userLocation.Raw), &loc); err == nil && len(loc) > 0 {
			tool["user_location"] = loc
		}
	}
	payload := map[string]any{
		"model":  model,
		"stream": true,
		"store":  false,
		"input": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "input_text",
						"text": openAIAlphaSearchResponsesWebSearchPrompt(alphaBody),
					},
				},
			},
		},
		"tools": []any{tool},
	}
	return json.Marshal(payload)
}

func openAIAlphaSearchResponsesWebSearchPrompt(alphaBody []byte) string {
	var b strings.Builder
	_, _ = b.WriteString("Execute this Codex standalone web.run request for another model.\n")
	_, _ = b.WriteString("Use the hosted web_search tool when web/current information is needed.\n")
	_, _ = b.WriteString("Return concise source-backed results. Include titles, URLs, dates, and direct answers when available.\n")
	if commands := strings.TrimSpace(gjson.GetBytes(alphaBody, "commands").Raw); commands != "" {
		_, _ = b.WriteString("\nCommands JSON:\n")
		_, _ = b.WriteString(truncateOpenAIAlphaSearchPromptJSON(commands, 12000))
	}
	if settings := strings.TrimSpace(gjson.GetBytes(alphaBody, "settings").Raw); settings != "" {
		_, _ = b.WriteString("\n\nSearch settings JSON:\n")
		_, _ = b.WriteString(truncateOpenAIAlphaSearchPromptJSON(settings, 4000))
	}
	if input := strings.TrimSpace(gjson.GetBytes(alphaBody, "input").Raw); input != "" {
		_, _ = b.WriteString("\n\nRecent conversation/input JSON:\n")
		_, _ = b.WriteString(truncateOpenAIAlphaSearchPromptJSON(input, 8000))
	}
	if b.Len() == 0 {
		return "Execute the requested web search and return concise source-backed results."
	}
	return b.String()
}

func truncateOpenAIAlphaSearchPromptJSON(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return value[:limit] + "\n...<truncated>"
}

func (s *OpenAIGatewayService) buildOpenAIAlphaSearchRequest(ctx context.Context, c *gin.Context, account *Account, body []byte, token string) (*http.Request, error) {
	targetURL, err := s.openAIAlphaSearchURL(account)
	if err != nil {
		return nil, err
	}
	parsedURL, err := url.Parse(targetURL)
	if err != nil {
		return nil, fmt.Errorf("parse alpha search URL: %w", err)
	}
	if c != nil && c.Request != nil && c.Request.URL != nil {
		query := parsedURL.Query()
		for key, values := range c.Request.URL.Query() {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		parsedURL.RawQuery = query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, parsedURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))

	authHeaders, authenticationCredential, err := s.buildOpenAIAuthenticationHeadersWithCredential(ctx, account, token)
	if err != nil {
		return nil, fmt.Errorf("build openai authentication headers: %w", err)
	}
	req = withOpenAIAuthenticationRequestResultSource(req, account, authenticationCredential)
	for key, values := range authHeaders {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	if account.Type == AccountTypeOAuth {
		req.Host = "chatgpt.com"
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, req.Header, account); err != nil {
			return nil, fmt.Errorf("resolve chatgpt account headers: %w", err)
		}

		if turnMetadata := openAIAlphaSearchInboundHeader(c, "X-Codex-Turn-Metadata"); turnMetadata != "" {
			req.Header.Set("X-Codex-Turn-Metadata", turnMetadata)
		}
		applyCodexAccountIdentityHeaders(req.Header, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c))
		canonical := resolveCodexOutboundIdentity("")
		if version := openAIAlphaSearchInboundHeader(c, "Version"); version != "" {
			req.Header.Set("Version", version)
		} else {
			req.Header.Set("Version", canonical.version)
		}
		if originator := openAIAlphaSearchInboundHeader(c, "Originator"); originator != "" {
			req.Header.Set("Originator", originator)
		} else {
			req.Header.Set("Originator", canonical.originator)
		}
		if customUA := account.GetOpenAIUserAgent(); customUA != "" {
			req.Header.Set("User-Agent", customUA)
		} else if userAgent := openAIAlphaSearchInboundHeader(c, "User-Agent"); userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		} else {
			req.Header.Set("User-Agent", canonical.userAgent)
		}
		if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
			req.Header.Set("User-Agent", canonical.userAgent)
		}
		enforceCodexIdentityHeadersWithUA(req.Header, s.codexIdentityOverrideUA(account))
	}

	account.ApplyHeaderOverrides(req.Context(), req.Header)
	stripOpenAIAlphaSearchResponsesHeaders(req.Header)
	if isOpenAINativeDeviceClient(c, account) {
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Version", CodexCanonicalClientVersion())
	}
	preserveOpenAIAlphaSearchNativeResidencyHeader(c, account, req.Header)
	return req, nil
}

func preserveOpenAIAlphaSearchNativeResidencyHeader(c *gin.Context, account *Account, headers http.Header) {
	if !isOpenAINativeDeviceClient(c, account) || account.IsOpenAIPassthroughEnabled() {
		return
	}
	if values := c.Request.Header.Values("x-openai-internal-codex-residency"); values != nil {
		headers[http.CanonicalHeaderKey("x-openai-internal-codex-residency")] = append([]string(nil), values...)
	}
}

// stripOpenAIAlphaSearchResponsesHeaders 让独立搜索请求与官方 Codex
// SearchClient 的线协议保持一致。alpha/search 不是 /responses 的子请求：官方
// 客户端仅在 Provider/Auth 基础头之外附加 x-codex-turn-metadata，不发送
// OpenAI-Beta、会话隔离或 Responses Lite 状态头。originator 与 User-Agent
// 属于官方默认客户端头，必须保留。
//
// alpha/search 使用专用构造器生成官方 SearchClient 的最小线协议形态；
// 该函数作为最后一道防线，避免账号 header 覆写或后续改动重新带入
// Responses 专用头，使 PAT 的 alpha/search 被上游按错误认证路径处理。
func stripOpenAIAlphaSearchResponsesHeaders(headers http.Header) {
	if headers == nil {
		return
	}
	for _, key := range []string{
		"OpenAI-Beta",
		"Session_ID",
		"Conversation_ID",
		"X-Codex-Beta-Features",
		"X-Codex-Turn-State",
		responsesLiteHeaderKey,
	} {
		headers.Del(key)
	}
}

func openAIAlphaSearchInboundHeader(c *gin.Context, key string) string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.GetHeader(key))
}

var openAIAlphaSearchUnsupportedBodyFields = [...]string{
	// Codex alpha/search 是 SearchRequest 独立协议，不是 /responses 子请求。
	// 新版 Codex/第三方代理可能把 Responses 公共字段误带到搜索请求里；ChatGPT
	// alpha/search 会对这些字段返回 Unknown parameter（例如 prompt_cache_key）。
	"prompt_cache_key",
	"prompt_cache_retention",
	"store",
}

func sanitizeOpenAIAlphaSearchBody(body []byte) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return body, nil
	}
	changed := false
	for _, field := range openAIAlphaSearchUnsupportedBodyFields {
		if _, ok := obj[field]; ok {
			delete(obj, field)
			changed = true
		}
	}
	if !changed {
		return body, nil
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *OpenAIGatewayService) ensureOpenAIAlphaSearchAuthMetadata(ctx context.Context, source *OpenAIResultSource, account *Account, token string, proxyURL string) (*OpenAIResultSource, error) {
	if s == nil || account == nil {
		return source, nil
	}
	authenticationAccount := account
	strictSource := OpenAIStrictResultSource(source)
	if strictSource != nil {
		authenticationAccount = strictSource.Credential
	}
	if !authenticationAccount.IsOpenAIPersonalAccessToken() {
		return source, nil
	}
	if strings.TrimSpace(authenticationAccount.GetChatGPTAccountID()) != "" {
		return source, nil
	}
	var oauthService *OpenAIOAuthService
	if s.openAITokenProvider != nil {
		oauthService = s.openAITokenProvider.openAIOAuthService
	}
	if oauthService == nil {
		return source, nil
	}
	metadataSource := strictSource
	if metadataSource == nil {
		credential := snapshotOAuthRefreshAccount(account)
		if strings.TrimSpace(token) != strings.TrimSpace(credential.GetOpenAIAccessToken()) {
			return nil, fmt.Errorf("codex PAT access token differs from alpha/search metadata credentials")
		}
		metadataSource = &OpenAIResultSource{
			Selected:   snapshotOAuthRefreshAccount(account),
			Credential: credential,
			SentBearer: token,
		}
	}
	tokenInfo, err := oauthService.ValidateCodexPersonalAccessToken(ctx, token, proxyURL)
	if err != nil {
		return nil, fmt.Errorf("validate Codex PAT metadata for alpha/search: %w", err)
	}
	updates := oauthService.BuildAccountCredentials(tokenInfo)
	if strictSource != nil || s.accountRepo != nil {
		write, err := mustOpenAIResultRepository(s.accountRepo).MergeOpenAIResultPATMetadata(ctx, metadataSource, updates)
		if err != nil {
			return nil, fmt.Errorf("persist Codex PAT metadata for alpha/search: %w", err)
		}
		if !write.Matched {
			return nil, fmt.Errorf("codex PAT credentials changed during alpha/search metadata validation")
		}
	}
	if source != nil {
		credential := snapshotOAuthRefreshAccount(metadataSource.Credential)
		credentials := shallowCopyMap(credential.Credentials)
		for key, value := range updates {
			credentials[key] = value
		}
		credential.Credentials = NormalizeOpenAIPersonalAccessTokenCredentials(credential, tokenInfo, credentials)
		selected := source.Selected
		if !account.IsShadow() {
			account.Credentials = shallowCopyMap(credential.Credentials)
			selected = snapshotOAuthRefreshAccount(account)
		}
		updatedSource := *source
		updatedSource.Selected = selected
		updatedSource.Credential = credential
		return &updatedSource, nil
	}
	credentials := shallowCopyMap(metadataSource.Credential.Credentials)
	for key, value := range updates {
		credentials[key] = value
	}
	account.Credentials = NormalizeOpenAIPersonalAccessTokenCredentials(account, tokenInfo, credentials)
	return source, nil
}

// isOpenAIAlphaSearchEndpointUnsupported 识别「API key 上游没有实现
// /v1/alpha/search 端点」的响应。404/405 不在通用 failover 状态集里（模型
// 调用中的 404 通常是用户请求问题），但对这个独立工具端点而言，它几乎只
// 意味着所选上游（官方平台或第三方中转）不提供该端点——应换号重试，而
// 不是把 404 透传给客户端，否则混合分组里 OAuth 账号明明可以承接搜索，
// 请求却可能死在先被选中的 API key 账号上。
func isOpenAIAlphaSearchEndpointUnsupported(account *Account, statusCode int) bool {
	if account == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	return statusCode == http.StatusNotFound || statusCode == http.StatusMethodNotAllowed
}

func shouldApplyOpenAIAlphaSearchAccountErrorSideEffects(statusCode int, upstreamMessage string, responseBody []byte) bool {
	switch statusCode {
	case http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed:
		// 401：工具端点的 access enforcement 不代表凭据全局失效；
		// 404/405：端点不存在只说明该上游不支持独立搜索，账号本身健康。
		// 两类都只换号，不写账号错误状态。
		return false
	case http.StatusForbidden:
		// 403 只有在明确是账号/工作区访问状态错误（停用、禁用等）时才是账号级
		// 证据。其余 403 是搜索工具本身的拒绝，例如套餐不含文献检索时的
		// {"detail":"Literature search is unavailable."}：同一请求会在 failover
		// 中逐号重放，若按通用 403 处理（首次冷却 10 分钟、3 次永久置错），
		// 一条请求就能停掉整个号池。这类 403 只换号，不写账号状态。
		return isOpenAIHTTPUpstreamAccessStateError(statusCode, upstreamMessage, responseBody)
	default:
		return true
	}
}

func openAIAlphaSearchResponseFromResponsesSSE(body []byte) ([]byte, error) {
	output, results, err := parseOpenAIResponsesSSEForAlphaSearch(body)
	if err != nil {
		return nil, err
	}
	resp := map[string]any{
		"output": output,
	}
	if len(results) > 0 {
		resp["results"] = results
	}
	return json.Marshal(resp)
}

type openAIAlphaSearchTerminalFailure struct {
	eventType string
	payload   []byte
}

func (failure *openAIAlphaSearchTerminalFailure) Error() string {
	return fmt.Sprintf("alpha search responses stream ended with %s", failure.eventType)
}

func parseOpenAIResponsesSSEForAlphaSearch(body []byte) (string, []any, error) {
	var output strings.Builder
	var completedResponse any
	var terminalError error
	results := make([]any, 0)
	seenURLs := make(map[string]struct{})

	forEachOpenAISSEFrame(string(body), func(eventType string, data []byte) {
		if terminalError != nil {
			return
		}
		var event map[string]any
		if err := json.Unmarshal(data, &event); err != nil {
			return
		}
		switch eventType {
		case "error", "response.failed", "response.incomplete":
			terminalError = &openAIAlphaSearchTerminalFailure{
				eventType: eventType,
				payload:   data,
			}
			return
		case "response.completed":
			response, ok := event["response"].(map[string]any)
			if !ok || response == nil {
				terminalError = fmt.Errorf("alpha search responses completion is missing its response")
				return
			}
			if status, present := response["status"]; present && status != "completed" {
				terminalError = fmt.Errorf("alpha search responses completion has a non-success status")
				return
			}
			completedResponse = response
		}
		if delta, _ := event["delta"].(string); delta != "" && eventType == "response.output_text.delta" {
			_, _ = output.WriteString(delta)
		}
		collectOpenAIAlphaSearchURLCitations(event, &results, seenURLs)
	})
	if terminalError != nil {
		return "", nil, terminalError
	}
	// A transport-level 200, deltas or [DONE] alone are not a successful
	// search. Do not return partial content or a billable result on EOF.
	if completedResponse == nil {
		return "", nil, fmt.Errorf("alpha search responses stream ended before completion")
	}

	out := output.String()
	if strings.TrimSpace(out) == "" && completedResponse != nil {
		out = extractOpenAIResponsesCompletedText(completedResponse)
		collectOpenAIAlphaSearchURLCitations(completedResponse, &results, seenURLs)
	}
	return out, results, nil
}

func extractOpenAIResponsesCompletedText(response any) string {
	resp, ok := response.(map[string]any)
	if !ok {
		return ""
	}
	outputItems, _ := resp["output"].([]any)
	var b strings.Builder
	for _, item := range outputItems {
		itemMap, ok := item.(map[string]any)
		if !ok || itemMap["type"] != "message" {
			continue
		}
		contentItems, _ := itemMap["content"].([]any)
		for _, content := range contentItems {
			contentMap, ok := content.(map[string]any)
			if !ok {
				continue
			}
			if contentMap["type"] == "output_text" {
				if text, _ := contentMap["text"].(string); text != "" {
					_, _ = b.WriteString(text)
				}
			}
		}
	}
	return b.String()
}

func collectOpenAIAlphaSearchURLCitations(value any, results *[]any, seen map[string]struct{}) {
	switch typed := value.(type) {
	case map[string]any:
		if typed["type"] == "url_citation" {
			if urlValue, _ := typed["url"].(string); strings.TrimSpace(urlValue) != "" {
				urlValue = strings.TrimSpace(urlValue)
				if _, exists := seen[urlValue]; !exists {
					seen[urlValue] = struct{}{}
					result := map[string]any{
						"type":   "text_result",
						"ref_id": fmt.Sprintf("turn0search%d", len(*results)),
						"url":    urlValue,
					}
					if title, _ := typed["title"].(string); strings.TrimSpace(title) != "" {
						result["title"] = strings.TrimSpace(title)
					}
					*results = append(*results, result)
				}
			}
		}
		for _, child := range typed {
			collectOpenAIAlphaSearchURLCitations(child, results, seen)
		}
	case []any:
		for _, child := range typed {
			collectOpenAIAlphaSearchURLCitations(child, results, seen)
		}
	}
}

func (s *OpenAIGatewayService) openAIAlphaSearchURL(account *Account) (string, error) {
	if account == nil {
		return "", fmt.Errorf("account is required")
	}
	switch account.Type {
	case AccountTypeOAuth, AccountTypeSetupToken:
		return chatgptCodexAlphaSearchURL, nil
	case AccountTypeAPIKey:
		baseURL := account.GetOpenAIBaseURL()
		if baseURL == "" {
			return openAIPlatformAlphaSearchURL, nil
		}
		validatedURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return "", err
		}
		return buildOpenAIEndpointURL(validatedURL, "/v1/alpha/search"), nil
	default:
		return "", fmt.Errorf("unsupported OpenAI account type: %s", account.Type)
	}
}
