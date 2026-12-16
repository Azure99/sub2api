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

	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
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
