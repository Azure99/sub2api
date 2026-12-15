//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCodexModelsNativeResidencyUsesExistingFreshAndStaleCacheBuckets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := openAITokenSourceAccount()
		incomingHeaders := make(http.Header)
		incomingHeaders.Set("User-Agent", "codex_cli_rs/0.177.4")
		incomingHeaders.Set("x-openai-internal-codex-residency", "us")
		incomingHeaders.Set("x-openai-unlisted-debug-id", "must-not-forward")
		incomingContext, cancelIncoming := context.WithCancel(context.Background())
		defer cancelIncoming()
		residencyContext := WithCodexModelsNativeResidency(incomingContext, incomingHeaders)
		incomingHeaders.Del("x-openai-internal-codex-residency")
		absentContext := WithCodexModelsNativeResidency(context.Background(), incomingHeaders)
		requests := make(chan *http.Request, 3)
		refreshStarted := make(chan struct{})
		releaseRefresh := make(chan struct{})
		var calls atomic.Int32
		gateway := &OpenAIGatewayService{
			httpUpstream: &codexModelsHTTPUpstreamStub{
				do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls.Add(1)
					requests <- request.Clone(request.Context())
					if request.Header.Get("If-None-Match") != "" {
						close(refreshStarted)
						<-releaseRefresh
						return nativeHTTPJSONResponse(http.StatusNotModified, ""), nil
					}
					manifest := `{"models":[{"slug":"default-catalog"}]}`
					etag := `"default-catalog"`
					if request.Header.Get("x-openai-internal-codex-residency") == "us" {
						manifest = `{"models":[{"slug":"us-catalog"}]}`
						etag = `"us-catalog"`
					}
					response := nativeHTTPJSONResponse(http.StatusOK, manifest)
					response.Header.Set("ETag", etag)
					return response, nil
				},
			},
		}

		first, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(residencyContext, account, "0.177.4", "")
		require.NoError(t, err)
		require.Contains(t, string(first.Body), "us-catalog")
		firstRequest := <-requests
		require.Equal(t, []string{"us"}, firstRequest.Header.Values("x-openai-internal-codex-residency"))
		require.Empty(t, firstRequest.Header.Values("x-openai-unlisted-debug-id"))
		absent, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(absentContext, account, "0.177.4", "")
		require.NoError(t, err)
		require.Contains(t, string(absent.Body), "default-catalog")
		absentRequest := <-requests
		require.Empty(t, absentRequest.Header.Values("x-openai-internal-codex-residency"))
		fresh, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(residencyContext, account, "0.177.4", "")
		require.NoError(t, err)
		require.Equal(t, first.Body, fresh.Body)
		require.EqualValues(t, 2, calls.Load())

		time.Sleep(openAIModelsCacheTTL + time.Second)
		stale, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(residencyContext, account, "0.177.4", "")
		require.NoError(t, err)
		require.Equal(t, first.Body, stale.Body)
		<-refreshStarted
		refreshRequest := <-requests
		require.Equal(t, []string{"us"}, refreshRequest.Header.Values("x-openai-internal-codex-residency"))
		require.Equal(t, `"us-catalog"`, refreshRequest.Header.Get("If-None-Match"))
		require.Empty(t, refreshRequest.Header.Values("x-openai-unlisted-debug-id"))
		sharedStale, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(residencyContext, account, "0.177.4", "")
		require.NoError(t, err)
		require.Equal(t, first.Body, sharedStale.Body)
		cancelIncoming()
		synctest.Wait()
		require.NoError(t, refreshRequest.Context().Err())
		require.EqualValues(t, 3, calls.Load())
		close(releaseRefresh)
		synctest.Wait()

		incomingHeaders.Set("x-openai-internal-codex-residency", "us")
		revalidatedContext := WithCodexModelsNativeResidency(context.Background(), incomingHeaders)
		revalidated, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(revalidatedContext, account, "0.177.4", "")
		require.NoError(t, err)
		require.Equal(t, first.Body, revalidated.Body)
		require.EqualValues(t, 3, calls.Load(), "the revalidated residency bucket must remain fresh")
	})
}

func TestCodexModelsNativeResidencyKeepsAgentAuthentication(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	account := openAITokenSourceAccount()
	account.Credentials = map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":   key.runtimeID,
		"agent_private_key":  privateKey,
		"task_id":            key.taskID,
		"chatgpt_account_id": "models-agent-workspace",
	}
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- request.Clone(context.Background())
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"models":[{"slug":"gpt-5.6-sol"}]}`))
	}))
	t.Cleanup(server.Close)
	previousModelsURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() { chatgptCodexModelsURL = previousModelsURL })
	incomingHeaders := make(http.Header)
	incomingHeaders.Set("User-Agent", "codex_cli_rs/0.177.4")
	incomingHeaders.Set("x-openai-internal-codex-residency", "us")
	incomingHeaders.Set("x-openai-unlisted-debug-id", "must-not-forward")
	requestContext := WithCodexModelsNativeResidency(context.Background(), incomingHeaders)
	gateway := &OpenAIGatewayService{}

	manifest, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(requestContext, account, "0.177.4", "")

	require.NoError(t, err)
	require.Contains(t, string(manifest.Body), "gpt-5.6-sol")
	sent := <-requests
	require.Equal(t, key.taskID, decodeAgentAssertionTask(t, sent.Header.Get("Authorization")))
	require.Equal(t, []string{"us"}, sent.Header.Values("x-openai-internal-codex-residency"))
	require.Empty(t, sent.Header.Values("x-openai-unlisted-debug-id"))
}
