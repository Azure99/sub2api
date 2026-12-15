//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCodexModelsEmptyManifestRetainsCredentialModeOnFreshAndSharedResults(t *testing.T) {
	for _, sourceMode := range []string{"device", "off"} {
		t.Run(sourceMode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := openAITokenSourceAccount()
				parent.Extra = map[string]any{codexFingerprintModeExtraKey: sourceMode}
				parentID := parent.ID
				selected := snapshotOAuthRefreshAccount(parent)
				selected.ID = 1203
				selected.ParentAccountID = &parentID
				selected.Credentials = map[string]any{}
				selected.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
				started := make(chan struct{})
				releaseUpstream := make(chan struct{})
				type observedRequest struct {
					request   *http.Request
					accountID int64
				}
				receivedRequests := make(chan observedRequest, 3)
				var upstreamRequests atomic.Int32
				upstream := &codexModelsHTTPUpstreamStub{
					do: func(request *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
						attempt := upstreamRequests.Add(1)
						receivedRequests <- observedRequest{
							request:   request.Clone(context.Background()),
							accountID: accountID,
						}
						if attempt == 1 {
							close(started)
						}
						<-releaseUpstream
						return nativeHTTPJSONResponse(http.StatusOK, `{"models":[]}`), nil
					},
				}
				gateway := &OpenAIGatewayService{
					accountRepo:  stubOpenAIAccountRepo{accounts: []Account{*parent}},
					httpUpstream: upstream,
				}
				type fetchedManifest struct {
					manifest       *OpenAIModelsResponse
					credentialMode codexFingerprintMode
					err            error
				}
				results := make(chan fetchedManifest, 2)
				fetch := func() {
					manifest, credentialMode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.100.0", "")
					results <- fetchedManifest{
						manifest:       manifest,
						credentialMode: credentialMode,
						err:            err,
					}
				}
				go fetch()
				<-started
				go fetch()
				synctest.Wait()
				select {
				case result := <-results:
					t.Fatalf("a manifest returned before the held upstream response: %v", result.err)
				default:
				}
				close(releaseUpstream)
				for range 2 {
					result := <-results
					require.NoError(t, result.err)
					require.JSONEq(t, `{"models":[]}`, string(result.manifest.Body))
					require.Equal(t, parent.GetCodexFingerprintMode(), result.credentialMode)
				}
				manifest, credentialMode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.100.0", "")
				require.NoError(t, err)
				require.JSONEq(t, `{"models":[]}`, string(manifest.Body))
				require.Equal(t, parent.GetCodexFingerprintMode(), credentialMode)
				require.EqualValues(t, 1, upstreamRequests.Load(), "fresh empty manifests must not cause another upstream request")
				observed := <-receivedRequests
				require.Equal(t, selected.ID, observed.accountID)
				require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), observed.request.Header.Get("Authorization"))
				require.Equal(t, "0.177.4", observed.request.URL.Query().Get("client_version"))
				require.Equal(t, "zstd,gzip", observed.request.Header.Get("Accept-Encoding"))
			})
		})
	}
}

func TestCodexModelsSharedManifestRetainsFetchedCredentialMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := openAITokenSourceAccount()
		parentID := parent.ID
		selected := snapshotOAuthRefreshAccount(parent)
		selected.ID = parent.ID + 1
		selected.ParentAccountID = &parentID
		selected.Credentials = map[string]any{}
		selected.Extra = map[string]any{
			codexFingerprintModeExtraKey: "device",
		}
		repository := &codexModelsAgentRecoveryRepository{account: parent}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		gateway := &OpenAIGatewayService{
			accountRepo: repository,
			httpUpstream: &codexModelsHTTPUpstreamStub{
				do: func(*http.Request, string, int64, int) (*http.Response, error) {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
					return nativeHTTPJSONResponse(http.StatusOK, `{"models":[]}`), nil
				},
			},
		}
		type fetchedManifest struct {
			manifest *OpenAIModelsResponse
			mode     codexFingerprintMode
			err      error
		}
		results := make(chan fetchedManifest, 2)
		fetch := func() {
			manifest, mode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.177.4", "")
			results <- fetchedManifest{
				manifest: manifest,
				mode:     mode,
				err:      err,
			}
		}
		go fetch()
		<-started
		replacement := snapshotOAuthRefreshAccount(parent)
		replacement.Extra[codexFingerprintModeExtraKey] = "off"
		repository.replaceAccount(replacement)
		go fetch()
		synctest.Wait()
		close(release)
		for range 2 {
			result := <-results
			require.NoError(t, result.err)
			require.Equal(t, codexFingerprintDevice, result.mode)
			require.JSONEq(t, `{"models":[]}`, string(result.manifest.Body))
		}
		require.EqualValues(t, 1, calls.Load())
	})
}

func TestCodexModelsStaleRevalidationPublishesTheCurrentCredentialMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := openAITokenSourceAccount()
		parentID := parent.ID
		selected := snapshotOAuthRefreshAccount(parent)
		selected.ID = parent.ID + 1
		selected.ParentAccountID = &parentID
		selected.Credentials = map[string]any{}
		selected.Extra = map[string]any{
			codexFingerprintModeExtraKey: "device",
		}
		repository := &codexModelsAgentRecoveryRepository{account: parent}
		started := make(chan struct{})
		release := make(chan struct{})
		conditionalTags := make(chan string, 1)
		var calls atomic.Int32
		const upstreamETag = `"unchanged-catalog"`
		gateway := &OpenAIGatewayService{
			accountRepo: repository,
			httpUpstream: &codexModelsHTTPUpstreamStub{
				do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					status := http.StatusOK
					if calls.Add(1) == 2 {
						conditionalTags <- request.Header.Get("If-None-Match")
						close(started)
						<-release
						status = http.StatusNotModified
					}
					response := nativeHTTPJSONResponse(status, `{"models":[]}`)
					response.Header.Set("ETag", upstreamETag)
					return response, nil
				},
			},
		}
		first, firstMode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.177.4", "")
		require.NoError(t, err)
		require.Equal(t, codexFingerprintDevice, firstMode)
		replacement := snapshotOAuthRefreshAccount(parent)
		replacement.Extra[codexFingerprintModeExtraKey] = "off"
		repository.replaceAccount(replacement)
		time.Sleep(openAIModelsCacheTTL + time.Second)

		stale, staleMode, staleErr := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.177.4", "")
		<-started
		close(release)
		synctest.Wait()

		require.NoError(t, staleErr)
		require.Equal(t, codexFingerprintDevice, staleMode)
		require.Equal(t, codexFingerprintDevice, stale.credentialMode)
		require.Equal(t, codexFingerprintDevice, first.credentialMode)
		require.Equal(t, upstreamETag, <-conditionalTags)
		revalidated, mode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.177.4", "")
		require.NoError(t, err)
		require.Equal(t, codexFingerprintOff, mode)
		require.Equal(t, first.ETag, revalidated.ETag)
		require.Equal(t, first.Body, revalidated.Body)
		notModified, mode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), selected, "0.177.4", upstreamETag)
		require.NoError(t, err)
		require.True(t, notModified.NotModified)
		require.Equal(t, codexFingerprintOff, mode)
		require.Empty(t, notModified.Body)
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestCodexModelsReturnsNoCredentialModeForPreparationErrors(t *testing.T) {
	parent := openAITokenSourceAccount()
	parentID := parent.ID
	selected := snapshotOAuthRefreshAccount(parent)
	selected.ID = 1204
	selected.ParentAccountID = &parentID
	selected.Credentials = map[string]any{}
	for _, scenario := range []struct {
		name    string
		repo    AccountRepository
		account *Account
	}{
		{
			name: "parent lookup failed",
			repo: &openAITokenSourceReadRepository{
				account: parent,
				failAt:  1,
			},
			account: selected,
		},
		{
			name: "missing usable access token",
			account: &Account{
				ID:          selected.ID,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Credentials: map[string]any{},
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{accountRepo: scenario.repo}
			manifest, credentialMode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), scenario.account, "0.177.4", "")
			require.Error(t, err)
			require.Nil(t, manifest)
			require.Empty(t, credentialMode)
		})
	}
}

func TestCodexModelsReturnsTheCredentialModeAfterAnActualTransportFailure(t *testing.T) {
	account := openAITokenSourceAccount()
	gateway := &OpenAIGatewayService{
		httpUpstream: &codexModelsHTTPUpstreamStub{
			do: func(*http.Request, string, int64, int) (*http.Response, error) {
				return nil, errors.New("synthetic connection reset")
			},
		},
	}
	manifest, credentialMode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), account, "0.177.4", "")
	require.Error(t, err)
	require.Nil(t, manifest)
	require.Equal(t, account.GetCodexFingerprintMode(), credentialMode)
}

type codexModelsAgentRecoveryRepository struct {
	AccountRepository
	mu      sync.Mutex
	account *Account
}

func (repository *codexModelsAgentRecoveryRepository) GetByID(context.Context, int64) (*Account, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return snapshotOAuthRefreshAccount(repository.account), nil
}

func (repository *codexModelsAgentRecoveryRepository) replaceAccount(account *Account) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.account = snapshotOAuthRefreshAccount(account)
}

func TestCodexModelsAgentRecoveryFailureReturnsTheLastSentCredentialMode(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	account := openAITokenSourceAccount()
	account.Credentials = map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":   key.runtimeID,
		"agent_private_key":  privateKey,
		"task_id":            "task-sent-to-models",
		"chatgpt_account_id": "agent-workspace",
	}
	replacement := snapshotOAuthRefreshAccount(account)
	replacement.Credentials["task_id"] = "task-never-sent-to-models"
	replacement.Credentials["agent_private_key"] = "invalid-private-key"
	repository := &codexModelsAgentRecoveryRepository{account: snapshotOAuthRefreshAccount(account)}
	var modelRequests atomic.Int32
	var lastAuthorization atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		modelRequests.Add(1)
		lastAuthorization.Store(request.Header.Get("Authorization"))
		repository.replaceAccount(replacement)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusUnauthorized)
		_, _ = writer.Write([]byte(`{"error":{"code":"invalid_task_id"}}`))
	}))
	t.Cleanup(server.Close)
	previousModelsURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() {
		chatgptCodexModelsURL = previousModelsURL
	})
	gateway := &OpenAIGatewayService{accountRepo: repository}
	manifest, credentialMode, err := gateway.FetchCodexModelsManifestWithCredentialMode(context.Background(), account, "0.177.4", "")
	require.Error(t, err)
	require.Nil(t, manifest)
	require.Equal(t, codexFingerprintDevice, credentialMode)
	require.EqualValues(t, 1, modelRequests.Load(), "the invalid replacement cannot make a second authenticated models request")
	require.Equal(t, "task-sent-to-models", decodeAgentAssertionTask(t, lastAuthorization.Load().(string)))
}

func TestCodexModelsAgentRecoveryDoesNotMutateTheResolvedCredential(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	resolved := openAITokenSourceAccount()
	resolved.Credentials = map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":   key.runtimeID,
		"agent_private_key":  privateKey,
		"task_id":            "task-resolved-before-cache",
		"chatgpt_account_id": "agent-workspace",
	}
	replacement := snapshotOAuthRefreshAccount(resolved)
	replacement.Credentials["task_id"] = "task-rotated-in-repository"
	repository := &codexModelsAgentRecoveryRepository{account: replacement}
	var modelRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if modelRequests.Add(1) == 1 {
			writer.WriteHeader(http.StatusUnauthorized)
			_, _ = writer.Write([]byte(`{"error":{"code":"invalid_task_id"}}`))
			return
		}
		_, _ = writer.Write([]byte(`{"models":[]}`))
	}))
	t.Cleanup(server.Close)
	previousModelsURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() {
		chatgptCodexModelsURL = previousModelsURL
	})
	gateway := &OpenAIGatewayService{accountRepo: repository}
	manifest, err := gateway.fetchCodexModelsManifestForCredential(context.Background(), resolved, resolved, "0.177.4", "", codexModelsScheduledDiscovery)
	require.NoError(t, err)
	require.JSONEq(t, `{"models":[]}`, string(manifest.Body))
	require.Equal(t, "task-resolved-before-cache", resolved.GetCredential("task_id"))
	require.EqualValues(t, 2, modelRequests.Load())
}
