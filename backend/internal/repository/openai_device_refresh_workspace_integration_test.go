//go:build integration

package repository

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeviceRefreshPreservesSelectedQuotaWorkspace(t *testing.T) {
	for _, entry := range []string{"manager", "quota"} {
		for _, tc := range []struct {
			name, primary, organization, workspace string
		}{
			{"organization only", "", "org-A", "org-A"},
			{"blank primary", "\t\u00a0", "org-A", "org-A"},
			{"primary selected", "workspace-A", "org-A", "workspace-A"},
			{"workspace absent", "", "", "home-B"},
		} {
			// QueryUsage requires a workspace before asking the provider for a
			// token. The manager can learn it from a successful refresh first.
			if entry == "quota" && tc.organization == "" {
				continue
			}
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				repo := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
				admin := service.NewAdminService(nil, nil, nil, repo, nil, nil,
					nil, nil, nil, nil, nil, nil, nil, integrationEntClient, nil,
					nil, nil, nil, nil, nil, nil, nil, nil)
				credentials := map[string]any{
					"access_token": "original-at", "refresh_token": "original-rt",
					"chatgpt_user_id": "user-A", "plan_type": "team",
					"subscription_expires_at": "2098-01-02T03:04:05Z",
					"expires_at":              time.Now().Add(-time.Hour).Format(time.RFC3339),
				}
				if tc.primary != "" {
					credentials["chatgpt_account_id"] = tc.primary
				}
				if tc.organization != "" {
					credentials["organization_id"] = tc.organization
				}
				account, err := admin.CreateAccount(ctx, &service.CreateAccountInput{
					Name: "refresh-selected-quota-workspace", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: credentials, Extra: map[string]any{"codex_fingerprint_mode": "device", "privacy_mode": "training_on"},
					SkipDefaultGroupBind: true,
				})
				require.NoError(t, err)
				t.Cleanup(func() {
					_, err := integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
					assert.NoError(t, err)
					_, err = integrationDB.ExecContext(ctx, "DELETE FROM accounts WHERE id = $1", account.ID)
					assert.NoError(t, err)
				})
				account, err = repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, tc.primary, account.GetChatGPTAccountID())
				require.Equal(t, tc.organization, account.GetCredential("organization_id"))

				claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"home-B","chatgpt_user_id":"user-A","chatgpt_plan_type":"plus","organizations":[{"id":"home-org-B","is_default":true}]}}`
				idToken := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".synthetic"
				type observation struct {
					path, workspace, authorization string
				}
				observed := make(chan observation, 16)
				peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					observed <- observation{request.URL.Path, request.Header.Get("ChatGPT-Account-ID"), request.Header.Get("Authorization")}
					w.Header().Set("Content-Type", "application/json")
					if request.URL.Path == "/oauth/token" {
						var body map[string]string
						if assert.NoError(t, json.NewDecoder(request.Body).Decode(&body)) {
							assert.Equal(t, "original-rt", body["refresh_token"])
						}
						assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
							"access_token": "rotated-at", "refresh_token": "rotated-rt", "id_token": idToken, "expires_in": 3600,
						}))
						return
					}
					// Every real auxiliary request must follow the token CAS commit.
					durable, readErr := repo.GetByID(ctx, account.ID)
					if assert.NoError(t, readErr) {
						assert.Equal(t, "rotated-rt", durable.GetOpenAIRefreshToken())
					}
					switch request.URL.Path {
					case "/backend-api/accounts/check/v4-2023-04-27":
						_, _ = io.WriteString(w, `{"accounts":{"home-org-B":{"account":{"account_id":"home-B","plan_type":"plus","is_default":true},"entitlement":{"expires_at":"2099-01-02T03:04:05Z"}}}}`)
					case "/backend-api/subscriptions":
						_, _ = io.WriteString(w, `{"active_until":"2099-01-02T03:04:05Z","will_renew":true,"id":"home-subscription-B"}`)
					case "/backend-api/settings/account_user_setting", "/backend-api/wham/usage":
						_, _ = io.WriteString(w, `{}`)
					case "/backend-api/wham/rate-limit-reset-credits":
						_, _ = io.WriteString(w, `{"available_count":0,"credits":[]}`)
					default:
						t.Errorf("unexpected request: %s %s", request.Method, request.URL.Path)
						http.Error(w, "unexpected request", http.StatusBadRequest)
					}
				}))
				t.Cleanup(peer.Close)
				target, err := url.Parse(peer.URL)
				require.NoError(t, err)
				factory := func(string) (*req.Client, error) {
					client := req.C()
					client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
						request = request.Clone(request.Context())
						request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
						return peer.Client().Transport.RoundTrip(request)
					})
					return client, nil
				}
				tokenCache := NewGeminiTokenCache(testRedis(t))
				api := service.NewOAuthRefreshAPI(repo, tokenCache)
				oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
				t.Cleanup(oauth.Stop)
				provider := service.NewOpenAITokenProvider(repo, tokenCache, oauth)
				provider.SetRefreshAPI(api, service.NewOpenAITokenRefresher(oauth, repo))
				quota := service.NewOpenAIQuotaService(repo, nil, provider, factory, nil)
				if entry == "manager" {
					_, err = oauth.RefreshDeviceAccount(ctx, account)
					require.NoError(t, err)
				}
				_, err = quota.QueryUsage(ctx, account.ID)
				require.NoError(t, err)

				current, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				t.Logf("durable primary=%q organization=%q user=%q RT=%q plan=%q expiry=%q privacy=%q",
					current.GetChatGPTAccountID(), current.GetCredential("organization_id"), current.GetChatGPTUserID(),
					current.GetOpenAIRefreshToken(), current.GetCredential("plan_type"), current.GetCredential("subscription_expires_at"), current.GetExtraString("privacy_mode"))
				assert.Equal(t, "rotated-at", current.GetOpenAIAccessToken())
				assert.Equal(t, "rotated-rt", current.GetOpenAIRefreshToken())
				assert.Equal(t, "user-A", current.GetChatGPTUserID())
				assert.Equal(t, "training_off", current.GetExtraString("privacy_mode"), "finishDeviceRefresh must complete its existing privacy write")
				if tc.organization != "" {
					assert.Equal(t, tc.primary, current.GetChatGPTAccountID(), "refresh must preserve the primary representation used by Responses")
					assert.Equal(t, tc.organization, current.GetCredential("organization_id"))
					assert.Equal(t, "team", current.GetCredential("plan_type"))
					assert.Equal(t, "2098-01-02T03:04:05Z", current.GetCredential("subscription_expires_at"))
				} else {
					assert.Equal(t, "home-B", current.GetChatGPTAccountID(), "a genuinely absent workspace can still be learned")
					assert.Equal(t, "home-org-B", current.GetCredential("organization_id"))
					assert.Equal(t, "plus", current.GetCredential("plan_type"))
					assert.Equal(t, "2099-01-02T03:04:05Z", current.GetCredential("subscription_expires_at"))
				}
				close(observed)
				counts := make(map[string]int)
				for request := range observed {
					counts[request.path]++
					t.Logf("outbound path=%s workspace=%q authorization=%q", request.path, request.workspace, request.authorization)
					if strings.HasPrefix(request.path, "/backend-api/wham/") {
						assert.Equal(t, tc.workspace, request.workspace, "usage and credit-details must target the selected workspace")
						assert.Equal(t, "Bearer rotated-at", request.authorization)
					}
				}
				assert.Equal(t, 1, counts["/oauth/token"])
				assert.Equal(t, 1, counts["/backend-api/settings/account_user_setting"])
				assert.Equal(t, 1, counts["/backend-api/wham/usage"])
				assert.Equal(t, 1, counts["/backend-api/wham/rate-limit-reset-credits"])
			})
		}
	}
}

func TestOpenAIDeviceRefreshWritesCompareEffectiveWorkspace(t *testing.T) {
	for _, operation := range []string{"tokens", "error"} {
		for _, tc := range []struct {
			name, primary, organization string
			matches                     bool
		}{
			{"org-only changed", "", "org-B", false},
			{"blank primary changed", "\t\u00a0", "org-B", false},
			{"primary keeps unrelated org", "workspace", "org-B", true},
			{"same trimmed organization", "", "\torg-A\u00a0", true},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				tx := testEntTx(t)
				repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
				credentials := map[string]any{"access_token": "original-at", "refresh_token": "original-rt", "organization_id": "org-A"}
				if tc.primary != "" {
					credentials["chatgpt_account_id"] = tc.primary
				}
				account := mustCreateAccount(t, tx.Client(), &service.Account{
					Name: "device-effective-workspace", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: credentials, Extra: map[string]any{"codex_fingerprint_mode": "device"},
				})
				expected, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.NoError(t, repo.UpdateCredentials(ctx, account.ID, service.MergeCredentials(expected.Credentials, map[string]any{"organization_id": tc.organization})))
				var applied bool
				if operation == "tokens" {
					applied, err = repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID, map[string]any{"access_token": "rotated-at", "refresh_token": "rotated-rt"}, nil)
				} else {
					applied, err = repo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, expected, "old-source failure")
				}
				require.NoError(t, err)
				require.Equal(t, tc.matches, applied)
				current, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, tc.organization, current.GetCredential("organization_id"))
				if !tc.matches {
					require.Equal(t, "original-at", current.GetOpenAIAccessToken())
					require.Equal(t, service.StatusActive, current.Status)
				}
			})
		}
	}
}

func TestDeviceRefreshMetadataRejectsOrganizationChangeDuringPrivacy(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	account := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "device-organization-during-privacy", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "original-at", "organization_id": "org-A", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)},
		Extra:       map[string]any{"codex_fingerprint_mode": "device", "privacy_mode": "training_on"},
	})
	source, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	requests := make(chan string, 3)
	editResult := make(chan error, 1)
	var outboxAfterEdit int
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/accounts/check"):
			_, _ = io.WriteString(w, `{"accounts":{"org-A":{"account":{"account_id":"org-A","plan_type":"old-source-plan"}}}}`)
		case r.URL.Path == "/backend-api/subscriptions":
			_, _ = io.WriteString(w, `{"active_until":"2099-01-02T03:04:05Z","will_renew":true,"id":"subscription"}`)
		case r.URL.Path == "/backend-api/settings/account_user_setting":
			// The final auxiliary request is already in flight, so only the
			// repository's metadata CAS can protect the newly selected workspace.
			editErr := repo.UpdateCredentials(ctx, account.ID, service.MergeCredentials(source.Credentials, map[string]any{"organization_id": "org-B"}))
			if editErr == nil {
				editErr = scanSingleRow(ctx, tx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1", []any{account.ID}, &outboxAfterEdit)
			}
			editResult <- editErr
			_, _ = io.WriteString(w, `{}`)
		default:
			http.Error(w, "unexpected auxiliary request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(peer.Close)
	target, err := url.Parse(peer.URL)
	require.NoError(t, err)
	factory := func(string) (*req.Client, error) {
		client := req.C()
		client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			request = request.Clone(request.Context())
			request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
			return peer.Client().Transport.RoundTrip(request)
		})
		return client, nil
	}
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, service.NewOAuthRefreshAPI(repo, nil))
	t.Cleanup(oauth.Stop)
	_, err = oauth.RefreshDeviceAccount(ctx, source)
	require.Equal(t, "OPENAI_OAUTH_REFRESH_STATE_CHANGED", infraerrors.Reason(err))
	require.Len(t, requests, 3)
	require.NoError(t, <-editResult)
	current, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "org-B", current.GetCredential("organization_id"))
	require.Equal(t, "original-at", current.GetOpenAIAccessToken())
	require.Empty(t, current.GetCredential("plan_type"))
	require.Empty(t, current.GetCredential("subscription_expires_at"))
	require.Equal(t, "training_on", current.GetExtraString("privacy_mode"))
	var outboxAfterRefresh int
	require.NoError(t, scanSingleRow(ctx, tx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1", []any{account.ID}, &outboxAfterRefresh))
	require.Equal(t, outboxAfterEdit, outboxAfterRefresh, "rejected old metadata must not publish another scheduling change")
}
