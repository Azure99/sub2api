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
	usageRequest := "/backend-api/wham/usage Bearer access-A"
	completeRequests := []string{
		usageRequest,
		"/backend-api/wham/rate-limit-reset-credits Bearer access-A",
	}
	tests := []struct {
		Name             string
		ConfigureAccount func(*Account)
		ChangeAfterUsage func(*autoResetQueryAccountRepo)
		UseOrdinaryQuery bool
		ExpectError      bool
		ExpectedRequests []string
	}{
		{
			Name:             "unchanged",
			ExpectedRequests: completeRequests,
		},
		{
			Name: "access_token",
			ChangeAfterUsage: func(repo *autoResetQueryAccountRepo) {
				repo.account.Credentials["access_token"] = "access-B"
			},
			ExpectError:      true,
			ExpectedRequests: []string{usageRequest},
		},
		{
			Name: "owner",
			ChangeAfterUsage: func(repo *autoResetQueryAccountRepo) {
				repo.account.Credentials["chatgpt_user_id"] = "owner-B"
			},
			ExpectError:      true,
			ExpectedRequests: []string{usageRequest},
		},
		{
			Name: "read_failure",
			ChangeAfterUsage: func(repo *autoResetQueryAccountRepo) {
				repo.readErr = errors.New("account read unavailable")
			},
			ExpectError:      true,
			ExpectedRequests: []string{usageRequest},
		},
		{
			Name: "manual_query",
			ChangeAfterUsage: func(repo *autoResetQueryAccountRepo) {
				repo.account.Credentials["access_token"] = "access-B"
			},
			UseOrdinaryQuery: true,
			ExpectedRequests: completeRequests,
		},
		{
			Name: "organization_only",
			ConfigureAccount: func(account *Account) {
				delete(account.Credentials, "chatgpt_account_id")
			},
			ChangeAfterUsage: func(repo *autoResetQueryAccountRepo) {
				repo.account.Credentials["organization_id"] = "organization-B"
			},
			ExpectError:      true,
			ExpectedRequests: []string{usageRequest},
		},
		{
			Name: "irrelevant_organization",
			ChangeAfterUsage: func(repo *autoResetQueryAccountRepo) {
				repo.account.Credentials["organization_id"] = "organization-B"
			},
			ExpectedRequests: completeRequests,
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			account := &Account{
				ID:       100,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Credentials: map[string]any{
					"access_token":       "access-A",
					"refresh_token":      "refresh-A",
					"chatgpt_account_id": "workspace",
					"chatgpt_user_id":    "owner",
					"organization_id":    "organization-A",
					"expires_at":         time.Now().Add(time.Hour).Format(time.RFC3339),
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			if test.ConfigureAccount != nil {
				test.ConfigureAccount(account)
			}
			expectedScope := openAIAutoResetSourceScope(openAIAuxResultSource(account, account))
			repo := &autoResetQueryAccountRepo{account: account}
			var requests []string
			var requestsMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				requestsMu.Lock()
				requests = append(requests, request.URL.Path+" "+request.Header.Get("Authorization"))
				requestsMu.Unlock()
				response.Header().Set("Content-Type", "application/json")
				if request.URL.Path == "/backend-api/wham/usage" {
					repo.mu.Lock()
					if test.ChangeAfterUsage != nil {
						test.ChangeAfterUsage(repo)
					}
					repo.mu.Unlock()
					_, _ = response.Write([]byte(`{"rate_limit_reset_credits":{"available_count":0}}`))
					return
				}
				_, _ = response.Write([]byte(`{
					"available_count": 0,
					"credits": []
				}`))
			}))
			t.Cleanup(server.Close)
			quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, nil, nil), newQuotaRedirectingFactory(server), nil)
			var usage *OpenAIQuotaUsage
			var err error
			if test.UseOrdinaryQuery {
				usage, err = quota.QueryUsage(context.Background(), account.ID)
			} else {
				usage, err = quota.QueryUsageForAutoReset(context.Background(), account.ID, expectedScope)
			}
			if test.ExpectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, usage.RateLimitResetCredits)
			}
			requestsMu.Lock()
			defer requestsMu.Unlock()
			require.Equal(t, test.ExpectedRequests, requests)
		})
	}
}
