package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// openAICodexTurnStateHeader 是 Codex 的回合状态头。上游在响应头中铸造该
// 不透明 blob，客户端在同一回合的后续请求中原样回带（codex-rs 侧从
// /responses SSE、/responses/compact JSON 与 WS 握手三种响应中捕获，见
// codex-api/src/sse/responses.rs 与 endpoint/compact.rs）。
const openAICodexTurnStateHeader = "x-codex-turn-state"

func (s *OpenAIGatewayService) usesOpenAIHTTPDeviceTurnState(ctx context.Context, c *gin.Context, account *Account) bool {
	if account == nil || !account.IsOpenAIOAuth() ||
		account.GetCodexFingerprintMode() != codexFingerprintDevice ||
		account.IsOpenAIPassthroughEnabled() || GetOpenAIClientTransport(c) == OpenAIClientTransportWS {
		return false
	}
	credential := openAIAttemptCredentials(ctx, account)
	if credential == nil {
		credential = openAICodexTurnStateCredential(c, account)
	}
	return !credential.IsOpenAIAgentIdentity()
}

// HTTP sessions retain the official latest-row record. Device blobs additionally
// retain their delivered row and OAuth owner across ordinary token refresh.
type openAICodexTurnStateOrigin struct {
	accountID int64
	authOwner string
	expiresAt time.Time
}

// Use the already captured identity source, including at response commitment
// where c.Request.Context may not carry the forwarding attempt's credentials.
func openAICodexTurnStateCredential(c *gin.Context, account *Account) *Account {
	if c != nil {
		credentialID := account.ID
		if account.IsShadow() {
			credentialID = *account.ParentAccountID
		}
		if value, ok := c.Get(codexAccountIdentitySourceContextKey); ok {
			if source, ok := value.(*Account); ok && source != nil && source.ID == credentialID {
				account = source
			}
		}
	}
	return account
}

// Authentication ownership follows the actual credential used by this attempt;
// provenance and device routing still retain the selected local row boundary.
func openAICodexTurnStateAuthOwner(c *gin.Context, account *Account) string {
	account = openAICodexTurnStateCredential(c, account)
	workspace, user := account.GetChatGPTAccountID(), account.GetChatGPTUserID()
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(user) == "" {
		return ""
	}
	return workspace + "\x00" + user
}

// The official session identity uses the downstream API key and original
// client session. Its key domain is separate from device blob provenance.
func openAICodexTurnStateSeed(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	sessionID := extractClientSessionID(c.Request.Header)
	if sessionID == "" {
		return ""
	}
	return "session:" + strconv.FormatInt(getAPIKeyIDFromContext(c), 10) + "\x00" + sessionID
}

// relayOpenAICodexTurnState 将上游响应中的 turn-state 显式写入下游响应头，
// 并记录铸造账号。必须在响应头提交点调用（WriteHeader 之前、且确认本次
// 上游响应就是将要写回客户端的响应之后）。上游无该头时主动清除 writer 上
// 可能残留的上一 failover attempt 的值——否则换号后旧账号的 blob 会粘到
// 新账号的响应上，这正是本文件要防止的跨账号矛盾。
func (s *OpenAIGatewayService) relayOpenAICodexTurnState(c *gin.Context, account *Account, upstream http.Header) {
	if c == nil || c.Writer == nil {
		return
	}
	// Header access stops the compact heartbeat before checking commitment.
	// Once a heartbeat has committed headers, this response cannot deliver state.
	headers := c.Writer.Header()
	if c.Writer.Written() {
		return
	}
	canonical := http.CanonicalHeaderKey(openAICodexTurnStateHeader)
	state := extractOpenAICodexTurnState(upstream)
	if state == "" {
		headers.Del(canonical)
		return
	}
	headers.Set(canonical, state)
	s.noteOpenAICodexTurnStateProvenance(c, account, state)
}

// stageOpenAICodexTurnState 将上游 turn-state 暂存到延迟提交的响应头集合
// （首输出守卫路径先缓存头、见到首个输出事件才提交）。此处**不**记录铸造
// 账号：该 attempt 仍可能在首输出超时后 failover，暂存头会被整体丢弃，
// 客户端从未收到该 blob。溯源必须在真正提交时记录，见
// noteStagedOpenAICodexTurnStateCommitted。
func stageOpenAICodexTurnState(dst *http.Header, upstream http.Header) {
	if dst == nil {
		return
	}
	canonical := http.CanonicalHeaderKey(openAICodexTurnStateHeader)
	state := extractOpenAICodexTurnState(upstream)
	if state == "" {
		if *dst != nil {
			dst.Del(canonical)
		}
		return
	}
	if *dst == nil {
		*dst = http.Header{}
	}
	dst.Set(canonical, state)
}

// noteStagedOpenAICodexTurnStateCommitted 在选择提交暂存响应头时登记来源，
// 避免被 failover 丢弃的 attempt 污染溯源；本地登记不确认网络送达。
func (s *OpenAIGatewayService) noteStagedOpenAICodexTurnStateCommitted(c *gin.Context, account *Account, staged http.Header) {
	if staged == nil || strings.TrimSpace(staged.Get(openAICodexTurnStateHeader)) == "" {
		return
	}
	s.noteOpenAICodexTurnStateProvenance(c, account, extractOpenAICodexTurnState(staged))
}

func extractOpenAICodexTurnState(upstream http.Header) string {
	if upstream == nil {
		return ""
	}
	return strings.TrimSpace(upstream.Get(openAICodexTurnStateHeader))
}

// Register local response state against the session's latest row. Ordinary
// device HTTP also records the blob and OAuth owner, unless the original
// downstream request is already canceled or expired at this check.
func (s *OpenAIGatewayService) noteOpenAICodexTurnStateProvenance(c *gin.Context, account *Account, state string) {
	if s == nil || account == nil || account.ID <= 0 {
		return
	}
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	usesDeviceTurnState := s.usesOpenAIHTTPDeviceTurnState(ctx, c, account)
	if usesDeviceTurnState && ctx.Err() != nil {
		// A canceled or expired downstream cannot establish new device provenance.
		// Keep earlier session and blob records unchanged.
		return
	}
	origin := openAICodexTurnStateOrigin{
		accountID: account.ID,
		expiresAt: time.Now().Add(s.openAIWSSessionStickyTTL()),
	}
	if seed := openAICodexTurnStateSeed(c); seed != "" {
		s.openaiCodexTurnStateOrigins.Store(seed, origin)
	}
	if usesDeviceTurnState {
		if owner := openAICodexTurnStateAuthOwner(c, account); owner != "" {
			origin.authOwner = owner
			s.openaiCodexTurnStateOrigins.Store(openAICodexTurnStateBlobKey(state), origin)
		}
	}
	s.sweepOpenAICodexTurnStateOrigins()
}

// Outside ordinary device HTTP, preserve the official soft guard: unknown,
// expired and sessionless state passes; a known session crossing rows does not.
func (s *OpenAIGatewayService) guardOpenAICodexTurnStateSessionEcho(c *gin.Context, account *Account, h http.Header) {
	if s == nil || h == nil || account == nil || strings.TrimSpace(h.Get(openAICodexTurnStateHeader)) == "" {
		return
	}
	seed := openAICodexTurnStateSeed(c)
	if seed == "" {
		return
	}
	raw, ok := s.openaiCodexTurnStateOrigins.Load(seed)
	if !ok {
		return
	}
	origin, ok := raw.(openAICodexTurnStateOrigin)
	if !ok || (!origin.expiresAt.IsZero() && time.Now().After(origin.expiresAt)) {
		s.openaiCodexTurnStateOrigins.Delete(seed)
		return
	}
	if origin.accountID != account.ID {
		h.Del(openAICodexTurnStateHeader)
	}
}

// Echo only a known blob from the same local row and auth owner. Never inject
// replacement state into the native client's turn-level state lifecycle.
func (s *OpenAIGatewayService) guardOpenAICodexTurnStateEcho(c *gin.Context, account *Account, h http.Header) {
	if s == nil || h == nil || account == nil {
		return
	}
	if strings.TrimSpace(h.Get(openAICodexTurnStateHeader)) == "" {
		return
	}
	seed := openAICodexTurnStateBlobKey(h.Get(openAICodexTurnStateHeader))
	raw, ok := s.openaiCodexTurnStateOrigins.Load(seed)
	if !ok {
		h.Del(openAICodexTurnStateHeader)
		return
	}
	origin, ok := raw.(openAICodexTurnStateOrigin)
	if !ok {
		s.openaiCodexTurnStateOrigins.Delete(seed)
		h.Del(openAICodexTurnStateHeader)
		return
	}
	if !origin.expiresAt.IsZero() && time.Now().After(origin.expiresAt) {
		s.openaiCodexTurnStateOrigins.Delete(seed)
		h.Del(openAICodexTurnStateHeader)
		return
	}
	if origin.accountID != account.ID || origin.authOwner == "" || origin.authOwner != openAICodexTurnStateAuthOwner(c, account) {
		h.Del(openAICodexTurnStateHeader)
	}
}

func openAICodexTurnStateBlobKey(state string) string {
	return fmt.Sprintf("blob:%x", sha256.Sum256([]byte(strings.TrimSpace(state))))
}

// sweepOpenAICodexTurnStateOrigins 机会式清扫过期溯源记录：每 256 次写入
// 全量遍历一轮，防止仅靠读侧惰性删除导致的慢泄漏（会话键无上界）。
func (s *OpenAIGatewayService) sweepOpenAICodexTurnStateOrigins() {
	if s.openaiCodexTurnStateWrites.Add(1)%256 != 0 {
		return
	}
	now := time.Now()
	s.openaiCodexTurnStateOrigins.Range(func(key, value any) bool {
		origin, ok := value.(openAICodexTurnStateOrigin)
		if !ok || (!origin.expiresAt.IsZero() && now.After(origin.expiresAt)) {
			s.openaiCodexTurnStateOrigins.Delete(key)
		}
		return true
	})
}
