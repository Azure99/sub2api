//go:build integration

package repository

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

type openAIRefreshAuxHTTPUpstream struct {
	accountCheckCalls     int
	privacyCalls          int
	privacyAuthorization  string
	unexpectedRequests    []string
	beforePrivacyResponse func() error
}

func (upstream *openAIRefreshAuxHTTPUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	requestDescription := request.Method + " " + request.URL.String()
	if request.URL.Host != "chatgpt.com" {
		upstream.unexpectedRequests = append(upstream.unexpectedRequests, requestDescription)
		return nil, fmt.Errorf("unexpected synthetic upstream request: %s", requestDescription)
	}

	switch {
	case request.Method == http.MethodGet && request.URL.Path == "/backend-api/accounts/check/v4-2023-04-27":
		upstream.accountCheckCalls++
	case request.Method == http.MethodPatch && request.URL.Path == "/backend-api/settings/account_user_setting":
		upstream.privacyCalls++
		upstream.privacyAuthorization = request.Header.Get("Authorization")
		if upstream.beforePrivacyResponse != nil {
			if err := upstream.beforePrivacyResponse(); err != nil {
				return nil, err
			}
		}
	default:
		upstream.unexpectedRequests = append(upstream.unexpectedRequests, requestDescription)
		return nil, fmt.Errorf("unexpected synthetic upstream request: %s", requestDescription)
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Request:    request,
	}, nil
}

func (upstream *openAIRefreshAuxHTTPUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func createOpenAIRefreshAuxATOnlyAccount(t *testing.T, repo *accountRepository) *service.Account {
	t.Helper()
	idToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "original-owner-user",
			"chatgpt_account_id": "original-owner-workspace",
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	account := &service.Account{
		Name:        "refresh-aux-at-only",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":            "synthetic-at-only-access",
			"id_token":                idToken,
			"client_id":               "synthetic-at-only-client",
			"expires_at":              "2099-01-01T00:00:00Z",
			"email":                   "original-owner@example.invalid",
			"chatgpt_user_id":         "original-owner-user",
			"chatgpt_account_id":      "original-owner-workspace",
			"organization_id":         "original-owner-workspace",
			"plan_type":               "plus",
			"subscription_expires_at": "2099-02-01T00:00:00Z",
		},
		Extra: map[string]any{
			"codex_fingerprint_mode": "off",
			"privacy_mode":           service.PrivacyModeTrainingOff,
			"email":                  "original-owner@example.invalid",
			"base_rpm":               40,
		},
	}
	ctx := context.Background()
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	return stored
}

func newOpenAIRefreshAuxAdminService(repo *accountRepository, factory service.PrivacyClientFactory) service.AdminService {
	return service.NewAdminService(
		nil, // configuration
		nil, // users
		nil, // groups
		repo,
		nil, // proxies
		nil, // API keys
		nil, // redeem codes
		nil, // user group rates
		nil, // RPM cache
		nil, // billing cache
		nil, // proxy prober
		nil, // proxy latency cache
		nil, // auth cache invalidator
		repo.client,
		nil, // settings
		nil, // default subscriptions
		nil, // user subscriptions
		factory,
		nil, // runtime blocker
		nil, // affiliates
		nil, // composite routes
		nil, // composite resolver
		nil, // channel cache
		nil, // billing
		nil, // platform quota
	)
}

func serveOpenAIRefreshAuxRequest(t *testing.T, repo *accountRepository, admin service.AdminService, factory service.PrivacyClientFactory, accountID int64) *httptest.ResponseRecorder {
	t.Helper()
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, service.NewOAuthRefreshAPI(repo, nil))
	t.Cleanup(oauth.Stop)
	handler := adminhandler.NewAccountHandler(admin, nil, oauth, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/accounts/:id/refresh", handler.Refresh)
	request := httptest.NewRequest(http.MethodPost, "/accounts/"+strconv.FormatInt(accountID, 10)+"/refresh", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestOpenAIManagementATOnlyRefreshPreservesStoredMetadata(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshAuxATOnlyAccount(t, repo)
	upstream := &openAIRefreshAuxHTTPUpstream{}
	factory := NewOpenAIPrivacyClientFactory(upstream)
	admin := newOpenAIRefreshAuxAdminService(repo, factory)

	response := serveOpenAIRefreshAuxRequest(t, repo, admin, factory, account.ID)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	for key, value := range account.Credentials {
		require.Equal(t, value, stored.Credentials[key], "AT-only refresh changed %s", key)
	}
	require.Empty(t, stored.GetCredential("refresh_token"))
	require.Equal(t, account.Extra, stored.Extra)
	require.Equal(t, 1, upstream.accountCheckCalls)
	require.Equal(t, 1, upstream.privacyCalls)
	require.Equal(t, "Bearer "+account.GetCredential("access_token"), upstream.privacyAuthorization)
	require.Empty(t, upstream.unexpectedRequests, "AT-only refresh must not exchange tokens or add subscription requests")
}

func TestOpenAIManagementATOnlyRefreshDiscardsInFlightPrivacyAfterReauthorization(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshAuxATOnlyAccount(t, repo)
	upstream := &openAIRefreshAuxHTTPUpstream{}
	factory := NewOpenAIPrivacyClientFactory(upstream)
	admin := newOpenAIRefreshAuxAdminService(repo, factory)
	replacementIDToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "replacement-owner-user",
			"chatgpt_account_id": "replacement-owner-workspace",
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	replacementInput := &service.UpdateAccountInput{
		Type:                  service.AccountTypeOAuth,
		CredentialsUpdateMode: service.AccountCredentialsOAuthReauthorization,
		Credentials: map[string]any{
			"access_token":            "synthetic-replacement-access",
			"id_token":                replacementIDToken,
			"client_id":               "synthetic-replacement-client",
			"expires_at":              "2099-03-01T00:00:00Z",
			"email":                   "replacement-owner@example.invalid",
			"chatgpt_user_id":         "replacement-owner-user",
			"chatgpt_account_id":      "replacement-owner-workspace",
			"organization_id":         "replacement-owner-workspace",
			"plan_type":               "pro",
			"subscription_expires_at": "2099-04-01T00:00:00Z",
		},
		OAuthExtra: map[string]any{
			"privacy_mode": service.PrivacyModeCFBlocked,
			"email":        "replacement-owner@example.invalid",
			"name":         "Replacement owner",
		},
	}
	var committedReplacement *service.Account
	var replacementError error
	upstream.beforePrivacyResponse = func() error {
		if committedReplacement != nil {
			return fmt.Errorf("unexpected repeated privacy request after reauthorization")
		}
		// The synthetic upstream has received the old PATCH. Commit another
		// authorization through the real service before returning that PATCH.
		_, replacementError = admin.UpdateAccount(ctx, account.ID, replacementInput)
		if replacementError != nil {
			return replacementError
		}
		committedReplacement, replacementError = repo.GetByID(ctx, account.ID)
		return replacementError
	}

	response := serveOpenAIRefreshAuxRequest(t, repo, admin, factory, account.ID)

	require.NoError(t, replacementError)
	require.NotNil(t, committedReplacement, "the old privacy request must reach the upstream before reauthorization")
	require.Equal(t, "synthetic-replacement-access", committedReplacement.GetCredential("access_token"))
	require.Equal(t, service.PrivacyModeCFBlocked, committedReplacement.Extra["privacy_mode"])
	require.Equal(t, "replacement-owner@example.invalid", committedReplacement.Extra["email"])
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, committedReplacement.Credentials, stored.Credentials, "the late refresh must preserve the committed authorization")
	require.Equal(t, committedReplacement.Extra, stored.Extra, "the late privacy success must preserve the new owner's facts")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, 1, upstream.accountCheckCalls)
	require.Equal(t, 1, upstream.privacyCalls)
	require.Equal(t, "Bearer "+account.GetCredential("access_token"), upstream.privacyAuthorization)
	require.Empty(t, upstream.unexpectedRequests)
}
