//go:build integration

package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func newOpenAIResultTestAccount(t *testing.T) (*accountRepository, *service.Account) {
	t.Helper()
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, NewSchedulerCache(testRedis(t)))
	account := &service.Account{
		Name: "result-ownership", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"access_token": "access-A", "refresh_token": "refresh-A",
			"chatgpt_account_id": "workspace", "chatgpt_user_id": "owner",
		},
		Extra: map[string]any{"codex_fingerprint_mode": "device", "codex_5h_used_percent": 10.0},
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(), "DELETE FROM accounts WHERE id = $1", account.ID)
		require.NoError(t, err)
	})
	return repo, account
}

func TestOpenAIResultOwnerFactsSurviveTokenRotation(t *testing.T) {
	for _, change := range []string{"token_rotation", "owner_change", "unconfirmed_owner"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			repo, account := newOpenAIResultTestAccount(t)
			if change == "unconfirmed_owner" {
				delete(account.Credentials, "chatgpt_user_id")
				require.NoError(t, repo.UpdateCredentials(ctx, account.ID, account.Credentials))
			}
			before, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			source := &service.OpenAIResultSource{Selected: before, Credential: before}
			account.Credentials["access_token"] = "access-B"
			account.Credentials["refresh_token"] = "refresh-B"
			if change == "owner_change" {
				account.Credentials["chatgpt_user_id"] = "replacement-owner"
			}
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, account.Credentials))

			write, err := repo.UpdateOpenAIResultUsage(ctx, source, map[string]any{"codex_5h_used_percent": 77.0})
			require.NoError(t, err)
			require.Equal(t, change == "token_rotation", write.Matched)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			want := 10.0
			if write.Matched {
				want = 77
			}
			require.Equal(t, want, current.Extra["codex_5h_used_percent"])
		})
	}
}

func TestOpenAIAuthenticationResultsRequireActualAccessToken(t *testing.T) {
	for _, scenario := range []struct {
		name, change string
		unknownOwner bool
	}{
		{name: "known owner AT", change: "access_token"},
		{name: "known owner RT", change: "refresh_token"},
		{name: "unknown owner AT", change: "access_token", unknownOwner: true},
		{name: "unknown owner RT", change: "refresh_token", unknownOwner: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo, account := newOpenAIResultTestAccount(t)
			if scenario.unknownOwner {
				delete(account.Credentials, "chatgpt_user_id")
				require.NoError(t, repo.UpdateCredentials(ctx, account.ID, account.Credentials))
			}
			before, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			source := &service.OpenAIResultSource{Selected: before, Credential: before}
			account.Credentials[scenario.change] = "rotated"
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, account.Credentials))

			diagnosis := service.OpenAI401Diagnosis{
				MissingRefreshReason: "missing refresh token", CooldownReason: "expired access token",
				Until: time.Now().Add(time.Hour),
			}
			effect, err := repo.SetOpenAIResult401(ctx, source, diagnosis)
			require.NoError(t, err)
			require.Equal(t, scenario.change == "refresh_token", effect.Matched)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, effect.Matched, current.TempUnschedulableUntil != nil)

			// Install a current failure, then deliver the earlier success.
			currentSource := &service.OpenAIResultSource{Selected: current, Credential: current}
			_, err = repo.SetOpenAIResult401(ctx, currentSource, diagnosis)
			require.NoError(t, err)
			recovered, err := repo.RecoverOpenAIResultState(ctx, source)
			require.NoError(t, err)
			require.Equal(t, scenario.change == "refresh_token", recovered.Matched)
			current, err = repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.change == "access_token", current.TempUnschedulableUntil != nil)
		})
	}
}

type accountTest429Repository struct {
	*accountRepository
	testedAccount *service.Account
}

func (r *accountTest429Repository) GetByID(ctx context.Context, id int64) (*service.Account, error) {
	account, err := r.accountRepository.GetByID(ctx, id)
	if err == nil {
		r.testedAccount = account
	}
	return account, err
}

type accountTest429Upstream struct {
	service.HTTPUpstream
	t       *testing.T
	repo    *accountRepository
	account *service.Account
	change  string
}

func (u *accountTest429Upstream) DoWithTLS(request *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	require.Equal(u.t, "Bearer access-A", request.Header.Get("Authorization"))
	require.NoError(u.t, request.Body.Close())
	if u.change != "" {
		current, err := u.repo.GetByID(request.Context(), u.account.ID)
		require.NoError(u.t, err)
		current.Credentials["access_token"] = "access-B"
		current.Credentials["refresh_token"] = "refresh-B"
		if u.change == "owner" {
			current.Credentials["chatgpt_user_id"] = "replacement-owner"
		}
		require.NoError(u.t, u.repo.UpdateCredentials(request.Context(), current.ID, current.Credentials))
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests,
		Header: http.Header{"Content-Type": {"application/json"}, "X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Reset-After-Seconds": {"60"}},
		Body:   io.NopCloser(strings.NewReader(`{"error":{"message":"usage limit reached"}}`))}, nil
}

func TestAccountConnection429SeparatesQuotaFactsFromRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name, status, change, wantStatus string
		wantQuota                        bool
	}{
		{"active with rotation", service.StatusActive, "token", service.StatusActive, true},
		{"error without rotation", service.StatusError, "", service.StatusActive, true},
		{"error with rotation", service.StatusError, "token", service.StatusError, true},
		{"replacement owner", service.StatusError, "owner", service.StatusError, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo, account := newOpenAIResultTestAccount(t)
			if scenario.status == service.StatusError {
				require.NoError(t, repo.SetError(ctx, account.ID, "earlier failure"))
			}
			observedRepo := &accountTest429Repository{accountRepository: repo}
			tester := service.NewAccountTestService(observedRepo, nil, nil, nil, nil, &accountTest429Upstream{t: t, repo: repo, account: account, change: scenario.change}, &config.Config{}, nil)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/admin/test", nil)
			source, err := tester.TestAccountConnection(c, account.ID, "gpt-6-sol", "test", service.AccountTestModeDefault)
			require.Error(t, err, "the upstream returned 429")
			require.NotNil(t, source)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.wantStatus, current.Status)
			require.Equal(t, current.Status, observedRepo.testedAccount.Status, "the service must mirror only recovery actually committed by the repository")
			require.Equal(t, current.ErrorMessage, observedRepo.testedAccount.ErrorMessage)
			require.Equal(t, scenario.wantQuota, current.RateLimitResetAt != nil)
			wantUsage := 10.0
			if scenario.wantQuota {
				wantUsage = 100
			}
			require.Equal(t, wantUsage, current.Extra["codex_5h_used_percent"])
		})
	}
}

func TestQuotaSnapshotRejectsReplacementFallbackWorkspace(t *testing.T) {
	for _, primaryWorkspace := range []bool{false, true} {
		name := "organization-only replacement"
		if primaryWorkspace {
			name = "irrelevant organization with primary workspace"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo, account := newOpenAIResultTestAccount(t)
			account.Credentials["organization_id"] = "organization-A"
			workspace := account.GetChatGPTAccountID()
			if !primaryWorkspace {
				delete(account.Credentials, "chatgpt_account_id")
				workspace = "organization-A"
			}
			account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, account.Credentials))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if request.URL.Path == "/backend-api/wham/usage" {
					if sent := request.Header.Get("ChatGPT-Account-ID"); sent != workspace {
						t.Errorf("quota workspace = %q, want %q", sent, workspace)
					}
					account.Credentials["organization_id"] = "organization-B"
					if err := repo.UpdateCredentials(ctx, account.ID, account.Credentials); err != nil {
						t.Errorf("replace quota workspace: %v", err)
					}
					_, _ = io.WriteString(w, `{"credits":{"has_credits":true,"unlimited":false,"balance":"99"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"available_count":0,"credits":[]}`)
			}))
			t.Cleanup(server.Close)
			target, err := url.Parse(server.URL)
			require.NoError(t, err)
			factory := func(string) (*req.Client, error) {
				return req.C().WrapRoundTripFunc(func(rt req.RoundTripper) req.RoundTripFunc {
					return func(request *req.Request) (*req.Response, error) {
						request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
						return rt.RoundTrip(request)
					}
				}), nil
			}
			quota := service.NewOpenAIQuotaService(repo, nil, service.NewOpenAITokenProvider(repo, nil, nil), factory, nil)
			usage, err := quota.QueryUsage(ctx, account.ID)
			require.NoError(t, err)
			cacheErr := quota.CacheCreditsSnapshot(ctx, account.ID, usage)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if primaryWorkspace {
				require.NoError(t, cacheErr)
				require.Contains(t, current.Extra, "codex_credits_snapshot")
			} else {
				require.Error(t, cacheErr)
				require.NotContains(t, current.Extra, "codex_credits_snapshot", "the replacement workspace must not acquire the earlier quota result")
			}
		})
	}
}
