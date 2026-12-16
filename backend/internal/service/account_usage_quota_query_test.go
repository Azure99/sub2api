//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	httppool "github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/stretchr/testify/require"
)

const (
	accountUsageQuotaRequestsPerRead = 2
	accountUsageQuotaWriteTimeout    = 2 * time.Second
)

const accountUsageQuotaResponse = `{
	"rate_limit": {
		"allowed": true,
		"primary_window": {
			"used_percent": 12.5,
			"limit_window_seconds": 18000,
			"reset_after_seconds": 3600
		},
		"secondary_window": {
			"used_percent": 37.5,
			"limit_window_seconds": 604800,
			"reset_after_seconds": 86400
		}
	},
	"rate_limit_reset_credits": {"available_count": 0},
	"credits": {"has_credits": true, "balance": "27.5"}
}`

type accountUsageQuotaSnapshotWrite struct {
	Source  *OpenAIResultSource
	Updates map[string]any
}

type accountUsageQuotaQueryRepository struct {
	*stubQuotaAccountRepo
	OpenAIResultRepository
	SnapshotWrites chan accountUsageQuotaSnapshotWrite
}

func (repository *accountUsageQuotaQueryRepository) GetByIDs(ctx context.Context, accountIDs []int64) ([]*Account, error) {
	accounts := make([]*Account, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		account, err := repository.GetByID(ctx, accountID)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
	}
	return accounts, nil
}

func (repository *accountUsageQuotaQueryRepository) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	copiedUpdates := make(map[string]any, len(updates))
	for key, value := range updates {
		copiedUpdates[key] = value
	}
	repository.SnapshotWrites <- accountUsageQuotaSnapshotWrite{Source: source, Updates: copiedUpdates}
	return OpenAIResultWrite{Matched: true}, nil
}

type accountUsageQuotaQueryFixture struct {
	Service    *AccountUsageService
	Repository *accountUsageQuotaQueryRepository
	Requests   chan string
}

func newAccountUsageQuotaQueryFixture(t *testing.T, account *Account, reply http.HandlerFunc) accountUsageQuotaQueryFixture {
	t.Helper()
	requests := make(chan string, accountUsageQuotaRequestsPerRead)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- request.Method + " " + request.URL.Path
		reply(writer, request)
	}))
	t.Cleanup(server.Close)
	repository := &accountUsageQuotaQueryRepository{
		stubQuotaAccountRepo: &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}},
		SnapshotWrites:       make(chan accountUsageQuotaSnapshotWrite, 1),
	}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{
		OpenAITokenCacheKey(account): account.GetOpenAIAccessToken(),
	}}
	quota := NewOpenAIQuotaService(repository, nil, NewOpenAITokenProvider(repository, tokenCache, nil), newQuotaRedirectingFactory(server), nil)
	service := &AccountUsageService{
		accountRepo:        repository,
		openAIQuotaService: quota,
		cache:              NewUsageCache(),
	}
	return accountUsageQuotaQueryFixture{Service: service, Repository: repository, Requests: requests}
}

func writeAccountUsageQuotaResponse(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "application/json")
	if request.URL.Path == "/backend-api/wham/usage" {
		_, _ = io.WriteString(writer, accountUsageQuotaResponse)
		return
	}
	_, _ = io.WriteString(writer, `{"available_count":0,"credits":[]}`)
}

func receiveAccountUsageQuotaSnapshot(t *testing.T, fixture accountUsageQuotaQueryFixture) accountUsageQuotaSnapshotWrite {
	t.Helper()
	select {
	case write := <-fixture.Repository.SnapshotWrites:
		return write
	case <-time.After(accountUsageQuotaWriteTimeout):
		t.Fatal("quota observation was not written")
		return accountUsageQuotaSnapshotWrite{}
	}
}

func requireAccountUsageQuotaRequests(t *testing.T, fixture accountUsageQuotaQueryFixture) {
	t.Helper()
	require.Len(t, fixture.Requests, accountUsageQuotaRequestsPerRead)
	require.Equal(t, "GET /backend-api/wham/usage", <-fixture.Requests)
	require.Equal(t, "GET /backend-api/wham/rate-limit-reset-credits", <-fixture.Requests)
}

func TestAccountUsageService_DeviceOAuthQueriesFullQuota(t *testing.T) {
	for _, scenario := range []struct {
		Name               string
		AuthenticationMode string
		Entry              string
	}{
		{Name: "OAuth single account", Entry: "single"},
		{Name: "OAuth-type PAT", AuthenticationMode: OpenAIAuthModePersonalAccessToken, Entry: "single"},
		{Name: "OAuth batch", Entry: "batch"},
	} {
		t.Run(scenario.Name, func(t *testing.T) {
			account := quotaSourceTestAccount()
			if scenario.AuthenticationMode != "" {
				account.Credentials[openAIAuthModeCredentialKey] = scenario.AuthenticationMode
				delete(account.Credentials, "refresh_token")
			}
			fixture := newAccountUsageQuotaQueryFixture(t, account, writeAccountUsageQuotaResponse)
			var usage *UsageInfo
			if scenario.Entry == "batch" {
				usageByAccount, errorsByAccount, err := fixture.Service.GetUsageBatch(context.Background(), []int64{account.ID}, true)
				require.NoError(t, err)
				require.Empty(t, errorsByAccount)
				usage = usageByAccount[account.ID]
			} else {
				var err error
				usage, err = fixture.Service.GetUsage(context.Background(), account.ID, true)
				require.NoError(t, err)
			}
			require.NotNil(t, usage)
			require.Equal(t, "active", usage.Source)
			require.Empty(t, usage.ErrorCode)
			require.NotNil(t, usage.FiveHour)
			require.NotNil(t, usage.SevenDay)
			require.Equal(t, 12.5, usage.FiveHour.Utilization)
			require.Equal(t, 37.5, usage.SevenDay.Utilization)
			requireAccountUsageQuotaRequests(t, fixture)

			write := receiveAccountUsageQuotaSnapshot(t, fixture)
			require.NotNil(t, write.Source)
			require.Equal(t, account.ID, write.Source.Selected.ID)
			require.Equal(t, account.GetOpenAIAccessToken(), write.Source.Credential.GetOpenAIAccessToken())
			require.Equal(t, 12.5, write.Updates["codex_5h_used_percent"])
			require.Equal(t, 37.5, write.Updates["codex_7d_used_percent"])
			require.NotContains(t, write.Updates, openaiQuotaCreditsKey)
			require.NotContains(t, write.Updates, openaiQuotaResetCreditsKey)
			require.Nil(t, account.RateLimitResetAt)
		})
	}
}

func TestAccountUsageService_DeviceOAuthQuotaFailureKeepsObservation(t *testing.T) {
	for _, scenario := range []struct {
		Name          string
		StatusCode    int
		Body          string
		ExpectedReads int
	}{
		{Name: "upstream failure", StatusCode: http.StatusBadGateway, Body: `{"error":"unavailable"}`, ExpectedReads: 1},
		{Name: "malformed success", StatusCode: http.StatusOK, Body: `{"rate_limit":`, ExpectedReads: 1},
		{Name: "no quota windows", StatusCode: http.StatusOK, Body: `{}`, ExpectedReads: 2},
	} {
		t.Run(scenario.Name, func(t *testing.T) {
			account := quotaSourceTestAccount()
			observedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
			account.Extra["codex_5h_used_percent"] = 62.5
			account.Extra["codex_usage_updated_at"] = observedAt.Format(time.RFC3339)
			fixture := newAccountUsageQuotaQueryFixture(t, account, func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/backend-api/wham/usage" {
					writeAccountUsageQuotaResponse(writer, request)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(scenario.StatusCode)
				_, _ = io.WriteString(writer, scenario.Body)
			})
			usage, err := fixture.Service.GetUsage(context.Background(), account.ID, true)
			require.NoError(t, err)
			require.Equal(t, "passive", usage.Source)
			require.Equal(t, errorCodeQuotaRefreshFailed, usage.ErrorCode)
			require.Equal(t, 62.5, usage.FiveHour.Utilization)
			require.NotNil(t, usage.UpdatedAt)
			require.True(t, usage.UpdatedAt.Equal(observedAt))
			require.Len(t, fixture.Requests, scenario.ExpectedReads)
			require.Empty(t, fixture.Repository.SnapshotWrites)
		})
	}
}

func TestAccountUsageService_DeviceOAuthCardFailureKeepsQuota(t *testing.T) {
	account := quotaSourceTestAccount()
	fixture := newAccountUsageQuotaQueryFixture(t, account, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/backend-api/wham/rate-limit-reset-credits" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeAccountUsageQuotaResponse(writer, request)
	})
	usage, err := fixture.Service.GetUsage(context.Background(), account.ID, true)
	require.NoError(t, err)
	require.Equal(t, "active", usage.Source)
	require.Empty(t, usage.ErrorCode)
	require.Equal(t, 12.5, usage.FiveHour.Utilization)
	requireAccountUsageQuotaRequests(t, fixture)
	receiveAccountUsageQuotaSnapshot(t, fixture)
}

func TestAccountUsageService_DeviceOAuthQuotaKeepsThrottleAndForce(t *testing.T) {
	account := quotaSourceTestAccount()
	rateLimitResetAt := time.Now().Add(time.Hour)
	account.RateLimitResetAt = &rateLimitResetAt
	fixture := newAccountUsageQuotaQueryFixture(t, account, writeAccountUsageQuotaResponse)

	usage, err := fixture.Service.GetUsage(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, "active", usage.Source)
	requireAccountUsageQuotaRequests(t, fixture)
	receiveAccountUsageQuotaSnapshot(t, fixture)

	usage, err = fixture.Service.GetUsage(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, "passive", usage.Source)
	require.Empty(t, usage.ErrorCode)
	require.Empty(t, fixture.Requests)

	usage, err = fixture.Service.GetUsage(context.Background(), account.ID, true)
	require.NoError(t, err)
	require.Equal(t, "active", usage.Source)
	requireAccountUsageQuotaRequests(t, fixture)
	receiveAccountUsageQuotaSnapshot(t, fixture)
	require.Equal(t, &rateLimitResetAt, account.RateLimitResetAt)
}

func TestAccountUsageService_QuotaQueryKeepsNonDeviceAndAgentIdentityProbe(t *testing.T) {
	for _, scenario := range []struct {
		Name               string
		FingerprintMode    string
		AuthenticationMode string
	}{
		{Name: "non-device OAuth", FingerprintMode: "off"},
		{Name: "device Agent Identity", FingerprintMode: "device", AuthenticationMode: OpenAIAuthModeAgentIdentity},
	} {
		t.Run(scenario.Name, func(t *testing.T) {
			account := quotaSourceTestAccount()
			account.Extra["codex_fingerprint_mode"] = scenario.FingerprintMode
			account.Credentials[openAIAuthModeCredentialKey] = scenario.AuthenticationMode
			if scenario.AuthenticationMode == OpenAIAuthModeAgentIdentity {
				key, privateKey := newTestAgentIdentityKey(t)
				account.Credentials["agent_runtime_id"] = key.runtimeID
				account.Credentials["agent_private_key"] = privateKey
				account.Credentials["task_id"] = key.taskID
			}
			fixture := newAccountUsageQuotaQueryFixture(t, account, writeAccountUsageQuotaResponse)
			client, err := httppool.GetClient(httppool.Options{
				Timeout:               15 * time.Second,
				ResponseHeaderTimeout: 10 * time.Second,
			})
			require.NoError(t, err)
			originalTransport := client.Transport
			t.Cleanup(func() { client.Transport = originalTransport })
			probeRequests := make(chan string, 1)
			client.Transport = scopedUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				probeRequests <- request.Method + " " + request.URL.Path
				headers := make(http.Header)
				headers.Set("x-codex-primary-used-percent", "12.5")
				headers.Set("x-codex-primary-window-minutes", "300")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     headers,
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			})
			usage, err := fixture.Service.GetUsage(context.Background(), account.ID, true)
			require.NoError(t, err)
			require.Equal(t, "active", usage.Source)
			require.Empty(t, usage.ErrorCode)
			require.Len(t, probeRequests, 1)
			require.Equal(t, "POST /backend-api/codex/responses", <-probeRequests)
			require.Empty(t, fixture.Requests)
			write := receiveAccountUsageQuotaSnapshot(t, fixture)
			require.NotNil(t, write.Source)
			require.Nil(t, OpenAIStrictResultSource(write.Source))
			require.Equal(t, account.ID, write.Source.Selected.ID)
			if account.IsOpenAIAgentIdentity() {
				require.Empty(t, write.Source.SentBearer)
				require.Equal(t, account.GetCredential("task_id"), write.Source.Credential.GetCredential("task_id"))
			} else {
				require.Equal(t, account.GetOpenAIAccessToken(), write.Source.SentBearer)
			}
		})
	}
}
