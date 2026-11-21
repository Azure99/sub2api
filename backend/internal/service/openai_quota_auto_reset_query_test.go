package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type autoResetQueryAccountRepo struct {
	AccountRepository
	mu      sync.Mutex
	account *Account
	readErr error
}

func (r *autoResetQueryAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return snapshotOAuthRefreshAccount(r.account), r.readErr
}

func TestOpenAIAutoResetQueryChecksSourceBeforeCreditDetails(t *testing.T) {
	for _, scenario := range []string{"unchanged", "access_token", "owner", "read_failure", "manual_query", "organization_only", "irrelevant_organization"} {
		t.Run(scenario, func(t *testing.T) {
			account := &Account{
				ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Credentials: map[string]any{
					"access_token": "access-A", "refresh_token": "refresh-A",
					"chatgpt_account_id": "workspace", "chatgpt_user_id": "owner",
					"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			account.Credentials["organization_id"] = "organization-A"
			if scenario == "organization_only" {
				delete(account.Credentials, "chatgpt_account_id")
			}
			expectedScope := openAIAutoResetSourceScope(openAIAuxResultSource(account, account))
			repo := &autoResetQueryAccountRepo{account: account}
			var requests []string
			var requestsMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestsMu.Lock()
				requests = append(requests, r.URL.Path+" "+r.Header.Get("Authorization"))
				requestsMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/backend-api/wham/usage" {
					repo.mu.Lock()
					switch scenario {
					case "access_token", "manual_query":
						repo.account.Credentials["access_token"] = "access-B"
					case "owner":
						repo.account.Credentials["chatgpt_user_id"] = "owner-B"
					case "read_failure":
						repo.readErr = errors.New("account read unavailable")
					case "organization_only", "irrelevant_organization":
						repo.account.Credentials["organization_id"] = "organization-B"
					}
					repo.mu.Unlock()
					_, _ = w.Write([]byte(`{"rate_limit_reset_credits":{"available_count":0}}`))
					return
				}
				_, _ = w.Write([]byte(`{"available_count":0,"credits":[]}`))
			}))
			t.Cleanup(server.Close)
			quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, nil, nil), newQuotaRedirectingFactory(server), nil)
			var usage *OpenAIQuotaUsage
			var err error
			if scenario == "manual_query" {
				usage, err = quota.QueryUsage(context.Background(), account.ID)
			} else {
				usage, err = quota.QueryUsageForAutoReset(context.Background(), account.ID, expectedScope)
			}
			requestsMu.Lock()
			defer requestsMu.Unlock()
			if scenario == "unchanged" || scenario == "manual_query" || scenario == "irrelevant_organization" {
				require.NoError(t, err)
				require.NotNil(t, usage.RateLimitResetCredits)
				require.Equal(t, []string{
					"/backend-api/wham/usage Bearer access-A",
					"/backend-api/wham/rate-limit-reset-credits Bearer access-A",
				}, requests)
			} else {
				require.Error(t, err)
				require.Equal(t, []string{"/backend-api/wham/usage Bearer access-A"}, requests)
			}
		})
	}
}
