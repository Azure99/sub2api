package service

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if account.IsOpenAIOAuthLike() && account.GetCodexFingerprintMode() == codexFingerprintDevice && !s.isAgentIdentityAccount(request.Context(), account) {
		return doOpenAIDeviceUpstream(s.httpUpstream, request, proxyURL, account)
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run.
	if err := applyCodexRequestCompression(request, account); err != nil {
		return nil, err
	}
	recordOpenAIHTTPTransportAttempt(request, account)
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

func doOpenAIDeviceUpstream(upstream HTTPUpstream, request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if account.ProxyID != nil && proxyURL == "" {
		return nil, fmt.Errorf("OpenAI account %d has a bound proxy that was not resolved", account.ID)
	}
	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/responses") &&
		request.Body != nil && request.Header.Get("Content-Encoding") == "" {
		body, err := io.ReadAll(request.Body)
		_ = request.Body.Close()
		request.Body = nil
		if err != nil {
			return nil, fmt.Errorf("read Codex request for compression: %w", err)
		}
		if err := encodeAndReplaceCodexRequestBody(request, body); err != nil {
			return nil, err
		}
	}
	request.Header.Set("Accept-Encoding", "zstd,gzip")
	request = request.WithContext(WithHTTPUpstreamProfile(request.Context(), HTTPUpstreamProfileOpenAI))
	recordOpenAIHTTPTransportAttempt(request, account)
	return upstream.DoWithTLS(request, proxyURL, account.ID, account.Concurrency, tlsfingerprint.Codex0177)
}

// doOpenAIAccountTestUpstream sends ordinary device OAuth tests through the
// shared local device transport. Other accounts retain plugin routing and the
// existing HTTP or TLS fallback path.
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	credentialAccount *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if account.IsOpenAIOAuthLike() && account.GetCodexFingerprintMode() == codexFingerprintDevice && !credentialAccount.IsOpenAIAgentIdentity() {
		enforceCodexIdentityHeadersWithUA(request.Header, "")
		return doOpenAIDeviceUpstream(s.httpUpstream, request, proxyURL, account)
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
