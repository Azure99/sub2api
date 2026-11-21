//go:build integration

package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIDeviceRefreshWritesCompareAuthenticationAndProxy(t *testing.T) {
	ctx := context.Background()
	for _, operation := range []string{"tokens", "error", "cooldown", "clear"} {
		for _, change := range []string{"unchanged", "credentials", "proxy"} {
			t.Run(operation+"/"+change, func(t *testing.T) {
				tx := testEntTx(t)
				repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
				account := mustCreateAccount(t, tx.Client(), &service.Account{
					Name: "device-refresh-cas", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "old-access", "refresh_token": "old-refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
					Extra:       map[string]any{"codex_fingerprint_mode": "device"},
				})
				if operation == "clear" {
					require.NoError(t, repo.SetTempUnschedulable(ctx, account.ID, time.Now().Add(time.Hour), "token refresh retry exhausted: synthetic"))
				}
				expected, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				switch change {
				case "credentials":
					replacement := map[string]any{"access_token": "new-owner-access", "refresh_token": "new-owner-refresh", "chatgpt_account_id": "replacement", "chatgpt_user_id": "replacement"}
					require.NoError(t, repo.UpdateCredentials(ctx, account.ID, replacement))
				case "proxy":
					// A changed observed proxy must fail even while credentials match.
					missingProxy := int64(999)
					expected.ProxyID = &missingProxy
				}
				var applied bool
				switch operation {
				case "tokens":
					applied, err = repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID, map[string]any{"access_token": "rotated-access", "refresh_token": "rotated-refresh"}, map[string]any{"privacy_mode": service.PrivacyModeTrainingOff})
				case "error":
					applied, err = repo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, expected, "synthetic refresh failure")
				case "cooldown":
					applied, err = repo.SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx, expected, time.Now().Add(time.Hour), "synthetic retry exhaustion")
				case "clear":
					applied, err = repo.ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx, expected)
				}
				require.NoError(t, err)
				require.Equal(t, change == "unchanged", applied)
				current, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				if change == "credentials" {
					require.Equal(t, "replacement", current.GetChatGPTAccountID())
					require.Equal(t, "new-owner-refresh", current.GetOpenAIRefreshToken())
				}
				if change != "unchanged" {
					require.Equal(t, service.StatusActive, current.Status)
					return
				}
				switch operation {
				case "tokens":
					require.Equal(t, "rotated-refresh", current.GetOpenAIRefreshToken())
					require.Equal(t, "workspace", current.GetChatGPTAccountID())
				case "error":
					require.Equal(t, service.StatusError, current.Status)
					require.False(t, current.Schedulable)
				case "cooldown":
					require.NotNil(t, current.TempUnschedulableUntil)
				case "clear":
					require.Nil(t, current.TempUnschedulableUntil)
				}
			})
		}
	}
}

func TestOpenAIDeviceRefreshWritesRespectCurrentAuthenticationMode(t *testing.T) {
	for _, operation := range []string{"metadata", "error", "cooldown", "clear"} {
		for _, mode := range []struct {
			name        string
			credentials map[string]any
			pat         bool
			allWrites   bool
		}{
			{name: "missing"},
			{name: "null", credentials: map[string]any{"auth_mode": nil, "openai_auth_mode": nil}},
			{name: "OAuth", credentials: map[string]any{"auth_mode": "oauth", "openai_auth_mode": "oauth"}},
			{name: "PAT", credentials: map[string]any{"auth_mode": "personalAccessToken", "openai_auth_mode": "oauth"}, pat: true, allWrites: true},
			{name: "legacy PAT alias with whitespace", credentials: map[string]any{"auth_mode": "oauth", "openai_auth_mode": "\tPeRsOnAl_AcCeSs_ToKeN\r\n"}, pat: true, allWrites: true},
			{name: "PAT with nonbreaking space", credentials: map[string]any{"auth_mode": "\u00a0personalAccessToken\u00a0"}, pat: true},
		} {
			if operation != "metadata" && !mode.allWrites {
				continue
			}
			t.Run(operation+"/"+mode.name, func(t *testing.T) {
				ctx := context.Background()
				tx := testEntTx(t)
				repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
				account := mustCreateAccount(t, tx.Client(), &service.Account{
					Name: "device-refresh-auth-mode", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "old-access", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
					Extra:       map[string]any{"codex_fingerprint_mode": "device"},
				})
				if operation == "clear" {
					require.NoError(t, repo.SetTempUnschedulable(ctx, account.ID, time.Now().Add(time.Hour), "original refresh cooldown"))
				}
				expected, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.True(t, expected.IsOpenAIDeviceRefresh())
				require.NoError(t, repo.UpdateCredentials(ctx, account.ID, service.MergeCredentials(expected.Credentials, mode.credentials)))
				before, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, mode.pat, before.IsOpenAIPersonalAccessToken())
				var outboxBefore int
				require.NoError(t, scanSingleRow(ctx, tx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1", []any{account.ID}, &outboxBefore))

				var applied bool
				switch operation {
				case "metadata":
					applied, err = repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID, map[string]any{"plan_type": "refreshed-plan"}, map[string]any{"privacy_mode": service.PrivacyModeTrainingOff})
				case "error":
					applied, err = repo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, expected, "old OAuth failure")
				case "cooldown":
					applied, err = repo.SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx, expected, time.Now().Add(time.Hour), "old OAuth failure")
				case "clear":
					applied, err = repo.ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx, expected)
				}
				require.NoError(t, err)
				require.Equal(t, !mode.pat, applied)
				current, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				var outboxAfter int
				require.NoError(t, scanSingleRow(ctx, tx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1", []any{account.ID}, &outboxAfter))
				if mode.pat {
					require.Equal(t, before.Credentials, current.Credentials)
					require.Equal(t, before.Extra, current.Extra)
					require.Equal(t, before.Status, current.Status)
					require.Equal(t, before.Schedulable, current.Schedulable)
					require.Equal(t, before.TempUnschedulableUntil, current.TempUnschedulableUntil)
					require.Equal(t, before.TempUnschedulableReason, current.TempUnschedulableReason)
					require.Equal(t, outboxBefore, outboxAfter, "a rejected refresh result must not publish an account change")
					return
				}
				require.Equal(t, outboxBefore+1, outboxAfter)
				require.Equal(t, "refreshed-plan", current.GetCredential("plan_type"))
				require.Equal(t, service.PrivacyModeTrainingOff, current.Extra["privacy_mode"])
			})
		}
	}
}

func TestOpenAITokenProviderKeepsPATActiveAfterStaleOAuthFailure(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	account := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "device-stale-OAuth-to-PAT", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "at-synthetic", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user", "expires_at": time.Now().Add(-time.Hour).Format(time.RFC3339)},
		Extra:       map[string]any{"codex_fingerprint_mode": "device"},
	})
	expected, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, service.MergeCredentials(expected.Credentials, map[string]any{"auth_mode": service.OpenAIAuthModePersonalAccessToken})))

	_, _, err = service.NewOpenAITokenProvider(repo, nil, nil).GetAccessTokenWithSource(ctx, expected)
	require.EqualError(t, err, "openai access_token expired and refresh_token is missing")
	current, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.True(t, current.IsOpenAIPersonalAccessToken())
	require.Equal(t, service.StatusActive, current.Status, "the stale OAuth failure must not disable the current PAT account")
	require.True(t, current.Schedulable)
	require.Empty(t, current.ErrorMessage)
}

// This endpoint consumes the real Forward request after persistence, without
// involving external credentials or an outbox worker.
type deviceRotationUpstream struct {
	service.HTTPUpstream
	authorization string
}

func (u *deviceRotationUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.authorization = req.Header.Get("Authorization")
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"response","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`))}, nil
}

func (u *deviceRotationUpstream) DoWithTLS(req *http.Request, proxy string, id int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, id, concurrency)
}

type deviceRotationExecutor struct{}

func (deviceRotationExecutor) CanRefresh(*service.Account) bool                  { return true }
func (deviceRotationExecutor) NeedsRefresh(*service.Account, time.Duration) bool { return true }
func (deviceRotationExecutor) CacheKey(account *service.Account) string {
	return service.OpenAITokenCacheKey(account)
}
func (deviceRotationExecutor) Refresh(context.Context, *service.Account) (map[string]any, error) {
	return map[string]any{"access_token": "rotated-access", "refresh_token": "rotated-refresh", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}, nil
}

func TestDeviceRotationForwardsNewTokenBeforeOutboxConsumption(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	cache := NewSchedulerCache(rdb)
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, cache)
	account := &service.Account{Name: "device-rotation-before-outbox", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"access_token": "old-access", "refresh_token": "old-refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)},
		Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		// This test needs committed writes; testRedis cleans its isolated cache.
		cleanupCtx := context.Background()
		if _, err := integrationDB.ExecContext(cleanupCtx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID); err != nil {
			t.Errorf("delete device rotation outbox for account %d: %v", account.ID, err)
		}
		if _, err := integrationDB.ExecContext(cleanupCtx, "DELETE FROM accounts WHERE id = $1", account.ID); err != nil {
			t.Errorf("delete device rotation account %d: %v", account.ID, err)
		}
	})
	require.NoError(t, cache.SetAccount(ctx, account))
	tokenCache := NewGeminiTokenCache(rdb)
	require.NoError(t, tokenCache.SetAccessToken(ctx, service.OpenAITokenCacheKey(account), "old-access", time.Hour))

	result, err := service.NewOAuthRefreshAPI(repo, tokenCache).RefreshIfNeeded(ctx, account, deviceRotationExecutor{}, time.Hour)
	require.NoError(t, err)
	require.True(t, result.Refreshed)
	require.Equal(t, "rotated-access", result.Account.GetOpenAIAccessToken())
	stale, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "old-access", stale.GetOpenAIAccessToken(), "no worker has consumed the atomic outbox event")
	var pending int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1", account.ID).Scan(&pending))
	require.Positive(t, pending)

	upstream := &deviceRotationUpstream{}
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, &config.Config{}, nil, nil, nil, nil, nil,
		upstream, nil, service.NewOpenAITokenProvider(repo, tokenCache, nil), nil, nil, nil, nil, nil, nil)
	defer gateway.CloseOpenAIWSPool()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
	service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
	_, err = gateway.Forward(ctx, c, stale, []byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`))
	require.NoError(t, err)
	require.Equal(t, "Bearer rotated-access", upstream.authorization, "a stale scheduler snapshot must not send the pre-rotation token")
}
