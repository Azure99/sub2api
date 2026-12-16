//go:build integration

package repository

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newLegacyShadowResultGateway(repository *accountRepository, rates *service.RateLimitService, upstream service.HTTPUpstream) *service.OpenAIGatewayService {
	return service.NewOpenAIGatewayService(
		repository,
		nil, // usage logs
		nil, // usage billing
		nil, // users
		nil, // subscriptions
		nil, // user group rates
		nil, // gateway cache
		&config.Config{},
		nil, // scheduler snapshots
		nil, // concurrency
		nil, // billing
		rates,
		nil, // billing cache
		upstream,
		nil, // deferred work
		nil, // OpenAI token provider
		nil, // Grok token provider
		nil, // pricing resolver
		nil, // channels
		nil, // balance notifications
		nil, // settings
		nil, // platform quota
	)
}

func forwardLegacyShadowResult(t *testing.T, gateway *service.OpenAIGatewayService, account *service.Account) *service.UpstreamFailoverError {
	t.Helper()
	body := []byte(`{"model":"gpt-5.4","stream":false,"input":"local shadow result"}`)
	requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	requestContext.Request.Header.Set("User-Agent", "codex_vscode/0.177.4")
	service.SetOpenAIClientTransport(requestContext, service.OpenAIClientTransportHTTP)
	_, err := gateway.Forward(context.Background(), requestContext, account, body)
	var failure *service.UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	return failure
}

func TestOpenAILegacyDeletedShadow401StillUsesProtectedCredentialTarget(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		parentMode   string
		shadowMode   string
		reauthorize  bool
		expectError  bool
		expectStrict bool
	}{
		{name: "off parent remains", parentMode: "off", shadowMode: "off", expectError: true},
		{name: "off parent becomes new device", parentMode: "off", shadowMode: "off", reauthorize: true},
		{name: "device parent remains with legacy child", parentMode: "device", shadowMode: "off", expectError: true},
		{name: "strict source still requires child", parentMode: "device", shadowMode: "device", expectStrict: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			parent := createPartialCredentialAccount(t, repository, scenario.parentMode)
			admin := newAdminAccountWriteTestService(repository, repository.client)
			shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
				require.NoError(t, err)
			})
			require.NoError(t, repository.UpdateExtra(ctx, shadow.ID, map[string]any{"codex_fingerprint_mode": scenario.shadowMode}))
			selected, err := repository.GetByID(ctx, shadow.ID)
			require.NoError(t, err)
			calls := 0
			upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), request.Header.Get("Authorization"))
				handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
				router := gin.New()
				router.DELETE("/accounts/:id", handler.Delete)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/accounts/"+strconv.FormatInt(selected.ID, 10), nil))
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				_, err := repository.GetByID(ctx, selected.ID)
				require.Error(t, err)
				_, err = repository.GetByID(ctx, parent.ID)
				require.NoError(t, err, "deleting only the child retains its actual credential parent")
				if scenario.reauthorize {
					replaceLegacyManagementAuthorizationThroughHandler(t, repository, parent)
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"token_revoked","message":"deleted shadow credential revoked"}}`)),
				}, nil
			}}
			rates := service.NewRateLimitService(repository, nil, &config.Config{}, nil, nil)
			gateway := newLegacyShadowResultGateway(repository, rates, upstream)
			rates.SetAccountRuntimeBlocker(gateway)
			failure := forwardLegacyShadowResult(t, gateway, selected)
			require.Equal(t, 1, calls)
			require.NotNil(t, failure.ResultSource)
			require.Equal(t, scenario.expectStrict, service.OpenAIStrictResultSource(failure.ResultSource) != nil)
			stored, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			if scenario.expectError {
				require.Equal(t, service.StatusError, stored.Status)
				require.Contains(t, stored.ErrorMessage, "deleted shadow credential revoked")
			} else {
				require.Equal(t, service.StatusActive, stored.Status)
				require.Empty(t, stored.ErrorMessage)
			}
		})
	}
}

func TestOpenAILegacyManagementSuccessClearsObservedParentAuthScope(t *testing.T) {
	for _, addNewAuthenticationFailure := range []bool{false, true} {
		t.Run("new authentication="+strconv.FormatBool(addNewAuthenticationFailure), func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			parent := createPartialCredentialAccount(t, repository, "off")
			admin := newAdminAccountWriteTestService(repository, repository.client)
			shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
				require.NoError(t, err)
			})
			require.NoError(t, repository.UpdateExtra(ctx, shadow.ID, map[string]any{"codex_fingerprint_mode": "device"}))
			selected, err := repository.GetByID(ctx, shadow.ID)
			require.NoError(t, err)
			require.EqualValues(t, "device", selected.GetCodexFingerprintMode())
			var duringParentRequest func()
			upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
				if request.Header.Get("ChatGPT-Account-ID") == "" {
					t.Fatal("the actual credential workspace must be sent")
				}
				if duringParentRequest != nil {
					callback := duringParentRequest
					duringParentRequest = nil
					require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), request.Header.Get("Authorization"))
					callback()
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary upstream limit"}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary credential failure"}}`)),
				}, nil
			}}
			rates := service.NewRateLimitService(repository, nil, &config.Config{}, nil, nil)
			gateway := newLegacyShadowResultGateway(repository, rates, upstream)
			rates.SetAccountRuntimeBlocker(gateway)
			firstFailure := forwardLegacyShadowResult(t, gateway, selected)
			require.NotNil(t, service.OpenAIStrictResultSource(firstFailure.ResultSource))
			stored, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.TempUnschedulableUntil)
			require.False(t, gateway.ShouldRetryOpenAIOAuth429(parent, nil, nil))
			duringParentRequest = func() {
				observer := &managementRecoverySnapshotObserver{afterPublication: func(published *service.Account) {
					require.Equal(t, parent.ID, published.ID)
					require.Nil(t, published.TempUnschedulableUntil)
					if addNewAuthenticationFailure {
						credentials := copyJSONMap(parent.Credentials)
						credentials["access_token"] = "new-parent-authentication-token"
						require.NoError(t, repository.UpdateCredentials(ctx, parent.ID, credentials))
						failure := forwardLegacyShadowResult(t, gateway, selected)
						require.Equal(t, "new-parent-authentication-token", failure.ResultSource.Credential.GetOpenAIAccessToken())
					}
				}}
				recoveryRepository := newAccountRepositoryWithSQL(repository.client, integrationDB, observer)
				recoveryRates := service.NewRateLimitService(recoveryRepository, nil, &config.Config{}, nil, nil)
				recoveryRates.SetAccountRuntimeBlocker(gateway)
				management := &managementAccountResultUpstream{t: t, account: parent, responseStatus: http.StatusOK}
				runOpenAIManagementConnectionTest(t, recoveryRepository, recoveryRates, management)
			}
			parentFailure := forwardLegacyShadowResult(t, gateway, parent)
			require.True(t, parentFailure.RetryableOnSameAccount)
			require.False(t, parentFailure.SameAccountRetryDeadline.IsZero())
			stored, err = repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			if addNewAuthenticationFailure {
				require.False(t, gateway.ShouldRetryOpenAIOAuth429(stored, nil, nil), "management recovery preserves the later actual authentication scope")
				require.NotNil(t, stored.TempUnschedulableUntil)
			} else {
				require.Nil(t, stored.TempUnschedulableUntil)
				require.True(t, gateway.ShouldRetryOpenAIOAuth429(parent, nil, nil))
			}
		})
	}
}
