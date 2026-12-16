//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	httppool "github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func putLegacyAuxTargetMode(repository *accountRepository, account *service.Account, mode string) error {
	input := adminhandler.UpdateAccountRequest{Extra: map[string]any{"codex_fingerprint_mode": mode}}
	if account.Type == service.AccountTypeAPIKey && mode == "device" {
		input.Type = service.AccountTypeOAuth
		input.Credentials = map[string]any{"access_token": "new-device-model-access"}
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(input); err != nil {
		return err
	}
	handler := adminhandler.NewAccountHandler(newAdminAccountWriteTestService(repository, repository.client), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.PUT("/accounts/:id", handler.Update)
	request := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/accounts/%d", account.ID), &body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		return fmt.Errorf("configuration PUT returned %d: %s", response.Code, response.Body.String())
	}
	return nil
}

func TestOpenAILegacyPrivacyResultUsesSentSource(t *testing.T) {
	for _, entry := range []string{"ensure", "force"} {
		for _, targetMode := range []string{"off", "device"} {
			t.Run(entry+"/"+targetMode, func(t *testing.T) {
				ctx := context.Background()
				repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				account := createPartialCredentialAccount(t, repository, "off")
				delete(account.Extra, "privacy_mode")
				require.NoError(t, repository.client.Account.UpdateOneID(account.ID).SetExtra(account.Extra).Exec(ctx))
				calls := 0
				upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
					calls++
					if request.Method != http.MethodPatch || request.Header.Get("Authorization") != "Bearer "+account.GetOpenAIAccessToken() {
						return nil, fmt.Errorf("unexpected privacy attempt: %s %s", request.Method, request.URL.Path)
					}
					if err := putLegacyAuxTargetMode(repository, account, targetMode); err != nil {
						return nil, err
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{}`)),
						Request:    request,
					}, nil
				}}
				admin := service.NewAdminService(
					nil, // config
					nil, // users
					nil, // groups
					repository,
					nil, // proxies
					nil, // API keys
					nil, // redeem codes
					nil, // user group rates
					nil, // RPM cache
					nil, // billing cache
					nil, // proxy prober
					nil, // proxy latency cache
					nil, // auth cache invalidator
					repository.client,
					nil, // settings
					nil, // default subscriptions
					nil, // user subscriptions
					NewOpenAIPrivacyClientFactory(upstream),
					nil, // runtime blocker
					nil, // affiliates
					nil, // composite routes
					nil, // composite resolver
					nil, // channel cache
					nil, // billing
					nil, // platform quota
				)
				var mode string
				if entry == "ensure" {
					mode = admin.EnsureOpenAIPrivacy(ctx, account)
				} else {
					mode = admin.ForceOpenAIPrivacy(ctx, account)
				}
				require.Equal(t, 1, calls)
				stored, err := repository.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, targetMode, stored.Extra["codex_fingerprint_mode"])
				require.Equal(t, account.GetOpenAIAccessToken(), stored.GetOpenAIAccessToken(), "the mode change deliberately keeps the same bearer")
				if targetMode == "device" {
					require.Equal(t, service.PrivacyModeFailed, mode)
					require.NotContains(t, stored.Extra, "privacy_mode")
				} else {
					require.Equal(t, service.PrivacyModeTrainingOff, mode)
					require.Equal(t, service.PrivacyModeTrainingOff, stored.Extra["privacy_mode"])
				}
			})
		}
	}
}

type legacyAuxProbeRepository struct {
	*accountRepository
	completed chan error
}

func (repository *legacyAuxProbeRepository) UpdateExtra(ctx context.Context, accountID int64, updates map[string]any) error {
	err := repository.accountRepository.UpdateExtra(ctx, accountID, updates)
	repository.completed <- err
	return err
}

func (repository *legacyAuxProbeRepository) UpdateOpenAIResultUsage(ctx context.Context, source *service.OpenAIResultSource, updates map[string]any) (service.OpenAIResultWrite, error) {
	write, err := repository.accountRepository.UpdateOpenAIResultUsage(ctx, source, updates)
	repository.completed <- err
	return write, err
}

func TestOpenAILegacyUsageProbeResultUsesSentSource(t *testing.T) {
	for _, targetMode := range []string{"off", "device"} {
		t.Run(targetMode, func(t *testing.T) {
			ctx := context.Background()
			baseRepository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, baseRepository, "off")
			repository := &legacyAuxProbeRepository{accountRepository: baseRepository, completed: make(chan error, 1)}
			client, err := httppool.GetClient(httppool.Options{Timeout: 15 * time.Second, ResponseHeaderTimeout: 10 * time.Second})
			require.NoError(t, err)
			previousTransport := client.Transport
			t.Cleanup(func() { client.Transport = previousTransport })
			calls := 0
			client.Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Method != http.MethodPost || request.Header.Get("Authorization") != "Bearer "+account.GetOpenAIAccessToken() {
					return nil, fmt.Errorf("unexpected usage probe: %s %s", request.Method, request.URL.Path)
				}
				if err := putLegacyAuxTargetMode(baseRepository, account, targetMode); err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"X-Codex-Primary-Used-Percent":   []string{"12.5"},
						"X-Codex-Primary-Window-Minutes": []string{"300"},
					},
					Body:    io.NopCloser(strings.NewReader("")),
					Request: request,
				}, nil
			})
			usageService := service.NewAccountUsageService(repository, nil, nil, nil, nil, nil, nil, nil, service.NewUsageCache(), nil, nil)
			usage, err := usageService.GetUsage(ctx, account.ID, true)
			require.NoError(t, err)
			require.Equal(t, "active", usage.Source)
			require.Equal(t, 1, calls)
			const snapshotWriteTimeout = 5 * time.Second
			select {
			case writeError := <-repository.completed:
				require.NoError(t, writeError)
			case <-time.After(snapshotWriteTimeout):
				t.Fatal("the usage observation write did not complete")
			}
			stored, err := baseRepository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, targetMode, stored.Extra["codex_fingerprint_mode"])
			if targetMode == "device" {
				require.NotContains(t, stored.Extra, "codex_5h_used_percent")
			} else {
				require.EqualValues(t, 12.5, stored.Extra["codex_5h_used_percent"])
			}
		})
	}
}

func TestOpenAILegacyModelMetadataResultUsesSentSource(t *testing.T) {
	for _, scenario := range []struct {
		accountType string
		targetMode  string
	}{
		{accountType: service.AccountTypeOAuth, targetMode: "off"},
		{accountType: service.AccountTypeOAuth, targetMode: "device"},
		{accountType: service.AccountTypeAPIKey, targetMode: "off"},
		{accountType: service.AccountTypeAPIKey, targetMode: "device"},
	} {
		t.Run(scenario.accountType+"/"+scenario.targetMode, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repository, "off")
			expectedBearer := account.GetOpenAIAccessToken()
			if scenario.accountType == service.AccountTypeAPIKey {
				account.Type = service.AccountTypeAPIKey
				account.Credentials = map[string]any{"api_key": "legacy-model-key"}
				require.NoError(t, repository.Update(ctx, account))
				expectedBearer = "legacy-model-key"
			}
			calls := 0
			upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer "+expectedBearer {
					return nil, fmt.Errorf("unexpected model catalog attempt: %s %s", request.Method, request.URL.Path)
				}
				if err := putLegacyAuxTargetMode(repository, account, scenario.targetMode); err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"models":[{
						"slug":"local-complete-model","display_name":"Local Model",
						"description":"Local model metadata","default_reasoning_level":"high",
						"supported_reasoning_levels":[{"effort":"high"}],
						"input_modalities":["text"],"context_window":128000
					}]}`)),
					Request: request,
				}, nil
			}}
			tests := service.NewAccountTestService(repository, nil, nil, nil, nil, upstream, &config.Config{}, nil)
			_, err := tests.SyncUpstreamModelCatalog(ctx, account)
			require.Equal(t, 1, calls, "complete direct metadata does not require a registry request")
			if scenario.targetMode == "device" {
				require.ErrorContains(t, err, "authentication source changed")
			} else {
				require.NoError(t, err)
			}
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.targetMode, stored.Extra["codex_fingerprint_mode"])
			if scenario.targetMode == "device" {
				require.True(t, stored.IsOpenAIOAuth())
				require.NotContains(t, stored.Extra, service.UpstreamModelMetadataExtraKey)
			} else {
				require.Contains(t, stored.Extra, service.UpstreamModelMetadataExtraKey)
			}
		})
	}
}

func TestOpenAILegacyManifest401UsesSentSource(t *testing.T) {
	for _, targetMode := range []string{"off", "device"} {
		t.Run(targetMode, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repository, "off")
			client, err := httppool.GetClient(httppool.Options{Timeout: 15 * time.Second, ResponseHeaderTimeout: 10 * time.Second})
			require.NoError(t, err)
			previousTransport := client.Transport
			t.Cleanup(func() { client.Transport = previousTransport })
			calls := 0
			client.Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer "+account.GetOpenAIAccessToken() {
					return nil, fmt.Errorf("unexpected manifest attempt: %s %s", request.Method, request.URL.Path)
				}
				if err := putLegacyAuxTargetMode(repository, account, targetMode); err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"token_revoked","message":"old manifest bearer revoked"}}`)),
					Request:    request,
				}, nil
			})
			rates := service.NewRateLimitService(repository, nil, &config.Config{}, nil, nil)
			gateway := service.NewOpenAIGatewayService(
				repository,
				nil, // usage logs
				nil, // usage billing
				nil, // users
				nil, // subscriptions
				nil, // group rates
				nil, // gateway cache
				&config.Config{},
				nil, // scheduler snapshots
				nil, // concurrency
				nil, // billing
				rates,
				nil, // billing cache
				nil, // HTTP upstream (legacy fetch uses the existing HTTP client)
				nil, // deferred work
				nil, // OpenAI token provider
				nil, // Grok token provider
				nil, // pricing resolver
				nil, // channels
				nil, // balance notifications
				nil, // settings
				nil, // platform quota
			)
			_, _, err = gateway.FetchCodexModelsManifestWithCredentialMode(ctx, account, service.CodexCanonicalClientVersion(), "")
			require.Error(t, err)
			require.Equal(t, 1, calls)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, targetMode, stored.Extra["codex_fingerprint_mode"])
			if targetMode == "device" {
				require.Equal(t, service.StatusActive, stored.Status)
				require.Empty(t, stored.ErrorMessage)
			} else {
				require.Equal(t, service.StatusError, stored.Status)
				require.Contains(t, stored.ErrorMessage, "Token revoked")
			}
		})
	}
}

func TestOpenAILegacyResponsesCapabilityProbeUsesSentSource(t *testing.T) {
	for _, verdict := range []struct {
		name       string
		statusCode int
		body       string
		wantMarker any
	}{
		{
			name:       "completed function call",
			statusCode: http.StatusOK,
			body:       `{"status":"completed","output":[{"type":"function_call","name":"probe_ping"}]}`,
			wantMarker: true,
		},
		{
			name:       "missing endpoint",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"message":"Not Found"}}`,
			wantMarker: false,
		},
		{
			name:       "probe output budget exhausted",
			statusCode: http.StatusOK,
			body:       `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`,
		},
	} {
		for _, targetMode := range []string{"off", "device"} {
			t.Run(verdict.name+"/"+targetMode, func(t *testing.T) {
				ctx := context.Background()
				repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				account := createPartialCredentialAccount(t, repository, "off")
				account.Type = service.AccountTypeAPIKey
				account.Credentials = map[string]any{"api_key": "legacy-capability-key"}
				require.NoError(t, repository.Update(ctx, account))
				calls := 0
				upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
					calls++
					if request.Method != http.MethodPost || request.Header.Get("Authorization") != "Bearer legacy-capability-key" {
						return nil, fmt.Errorf("unexpected Responses capability attempt: %s %s", request.Method, request.URL.Path)
					}
					if err := putLegacyAuxTargetMode(repository, account, targetMode); err != nil {
						return nil, err
					}
					return &http.Response{
						StatusCode: verdict.statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(verdict.body)),
						Request:    request,
					}, nil
				}}
				tests := service.NewAccountTestService(repository, nil, nil, nil, nil, upstream, &config.Config{}, nil)
				tests.ProbeOpenAIAPIKeyResponsesSupport(ctx, account.ID)
				require.Equal(t, 1, calls)
				stored, err := repository.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, targetMode, stored.Extra["codex_fingerprint_mode"])
				if targetMode == "device" || verdict.wantMarker == nil {
					require.NotContains(t, stored.Extra, openai_compat.ExtraKeyResponsesSupported)
				} else {
					require.Equal(t, verdict.wantMarker, stored.Extra[openai_compat.ExtraKeyResponsesSupported])
				}
			})
		}
	}
}
