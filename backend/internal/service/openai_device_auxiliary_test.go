package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestDeviceCatalogUsesCanonicalVersionAndFreshCache(t *testing.T) {
	account := newCodexModelsTestAccount()
	account.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{do: func(request *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		calls++
		require.Equal(t, account.ID, id)
		require.Equal(t, CodexCanonicalClientVersion(), request.URL.Query().Get("client_version"))
		require.Equal(t, CodexCanonicalClientVersion(), request.Header.Get("Version"))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}, "Etag": {"catalog-v1"}}, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-6-sol"}]}`))}, nil
	}}
	svc := &OpenAIGatewayService{httpUpstream: upstream}
	first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.999.0", "")
	require.NoError(t, err)
	require.JSONEq(t, `{"models":[{"slug":"gpt-6-sol"}]}`, string(first.Body))
	second, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.170.0", first.ETag)
	require.NoError(t, err)
	require.True(t, second.NotModified)
	require.Equal(t, 1, calls, "canonical negotiation shares the existing fresh cache")
}

func TestDeviceQuotaQueriesUseRowContextAndNativeReadHeaders(t *testing.T) {
	account := newCodexModelsTestAccount()
	account.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
	account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	repository := &codexAccountIdentityRepoStub{account: account}
	calls := 0
	factory := func(string) (*req.Client, error) {
		client := req.C()
		client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			require.Equal(t, account.ID, OpenAIHTTPAccountID(request.Context()))
			require.Equal(t, "Bearer test-access-token", request.Header.Get("Authorization"))
			require.Equal(t, "acc-123", request.Header.Get("Chatgpt-Account-Id"))
			require.Equal(t, "*/*", request.Header.Get("Accept"))
			for _, name := range []string{"Originator", "Openai-Beta", "Oai-Language", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Priority"} {
				require.Empty(t, request.Header.Get(name), name)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: request}, nil
		})
		return client, nil
	}
	svc := NewOpenAIQuotaService(repository, nil, NewOpenAITokenProvider(repository, nil, nil), factory, nil)
	_, err := svc.QueryUsage(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, 2, calls, "usage and reset-credit details retain the existing management calls")
}
