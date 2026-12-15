package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

const modelsSourceManifest = `{"models":[{
	"slug":"source-model",
	"display_name":"Source Model",
	"reasoning":false,
	"input_modalities":["text","audio"],
	"context_window":128000,
	"max_context_window":256000
}]}`

type modelsSourceRepository struct {
	AccountRepository
	OpenAIResultRepository
	selected       *Account
	credential     *Account
	sentSource     *OpenAIResultSource
	updates        map[string]any
	sourceWrites   int
	unscopedWrites int
}

func (r *modelsSourceRepository) GetByID(_ context.Context, id int64) (*Account, error) {
	if r.selected.ID == id {
		return r.selected, nil
	}
	if r.credential.ID == id {
		return r.credential, nil
	}
	return nil, ErrAccountNotFound
}

func (r *modelsSourceRepository) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.unscopedWrites++
	r.updates = updates
	return nil
}

func (r *modelsSourceRepository) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	r.sourceWrites++
	r.sentSource = source
	if !MatchOpenAIResultSource(source, r.selected, r.credential, OpenAIResultMatchOwnerFact) {
		return OpenAIResultWrite{}, nil
	}
	r.updates = updates
	return OpenAIResultWrite{Matched: true}, nil
}

type modelsSourceUpstream struct {
	roundTrip func(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error)
}

func (u *modelsSourceUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	return nil, fmt.Errorf("models request unexpectedly bypassed DoWithTLS")
}

func (u *modelsSourceUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.roundTrip(request, proxyURL, accountID, concurrency, profile)
}

func modelsSourceResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func modelsSourceAccount(id int64) *Account {
	return &Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 2,
		Credentials: map[string]any{
			"access_token":       "sent-models-token",
			"refresh_token":      "sent-models-refresh",
			"chatgpt_account_id": "models-workspace",
			"chatgpt_user_id":    "models-user",
		},
		Extra: map[string]any{"codex_fingerprint_mode": "device"},
	}
}

func TestSyncDeviceModelsKeepsActualParentSourceAcrossChanges(t *testing.T) {
	for _, test := range []struct {
		name          string
		changeCurrent func(*modelsSourceRepository)
		wantSaved     bool
	}{
		{name: "unchanged source", wantSaved: true},
		{
			name: "confirmed owner rotates tokens",
			changeCurrent: func(repo *modelsSourceRepository) {
				repo.credential.Credentials["access_token"] = "rotated-models-token"
				repo.credential.Credentials["refresh_token"] = "rotated-models-refresh"
			},
			wantSaved: true,
		},
		{
			name: "replacement owner",
			changeCurrent: func(repo *modelsSourceRepository) {
				repo.credential.Credentials["chatgpt_user_id"] = "replacement-user"
			},
		},
		{
			name: "replacement proxy",
			changeCurrent: func(repo *modelsSourceRepository) {
				proxyID := int64(90)
				repo.credential.ProxyID = &proxyID
			},
		},
		{
			name: "replacement fingerprint mode",
			changeCurrent: func(repo *modelsSourceRepository) {
				repo.selected.Extra["codex_fingerprint_mode"] = "off"
			},
		},
		{
			name: "replacement parent binding",
			changeCurrent: func(repo *modelsSourceRepository) {
				parentID := int64(91)
				repo.selected.ParentAccountID = &parentID
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := modelsSourceAccount(82)
			// The selected row enables device transport; an ordinary OAuth parent
			// with fingerprint mode off still supplies its actual credentials.
			parent.Extra["codex_fingerprint_mode"] = "off"
			selected := modelsSourceAccount(81)
			selected.ParentAccountID = &parent.ID
			selected.Credentials = map[string]any{}
			repo := &modelsSourceRepository{selected: selected, credential: parent}
			upstream := &modelsSourceUpstream{roundTrip: func(request *http.Request, proxyURL string, accountID int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
				require.Equal(t, selected.ID, accountID)
				require.Equal(t, selected.Concurrency, concurrency)
				require.Empty(t, proxyURL)
				require.NotNil(t, profile)
				require.Equal(t, tlsfingerprint.Codex0177, profile)
				require.Equal(t, "Bearer sent-models-token", request.Header.Get("Authorization"))
				require.Equal(t, "models-workspace", request.Header.Get("Chatgpt-Account-Id"))
				require.Equal(t, "zstd,gzip", request.Header.Get("Accept-Encoding"))
				require.Equal(t, HTTPUpstreamProfileOpenAI, HTTPUpstreamProfileFromContext(request.Context()))
				if test.changeCurrent != nil {
					test.changeCurrent(repo)
				}
				return modelsSourceResponse(http.StatusOK, modelsSourceManifest), nil
			}}
			service := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

			catalog, err := service.SyncUpstreamModelCatalog(context.Background(), selected)

			require.Equal(t, 1, repo.sourceWrites)
			require.Zero(t, repo.unscopedWrites)
			require.NotNil(t, repo.sentSource)
			require.Equal(t, int64(81), repo.sentSource.Selected.ID)
			require.Equal(t, int64(82), repo.sentSource.Credential.ID)
			require.Equal(t, "sent-models-token", repo.sentSource.Credential.GetOpenAIAccessToken())
			if !test.wantSaved {
				require.ErrorContains(t, err, "authentication source changed")
				require.Nil(t, catalog)
				require.Nil(t, repo.updates)
				require.Nil(t, selected.GetUpstreamModelMetadataSnapshot())
				return
			}
			require.NoError(t, err)
			require.NotNil(t, repo.updates)
			metadata := catalog.Metadata["source-model"]
			require.Equal(t, []string{"text", "audio"}, metadata.InputModalities)
			require.EqualValues(t, 128000, metadata.ContextWindow)
			require.EqualValues(t, 256000, metadata.MaxContextWindow)
			snapshot := selected.GetUpstreamModelMetadataSnapshot()
			require.NotNil(t, snapshot)
			savedMetadata, exists := snapshot.Models["source-model"]
			require.True(t, exists)
			catalogJSON, err := json.Marshal(metadata)
			require.NoError(t, err)
			savedJSON, err := json.Marshal(savedMetadata)
			require.NoError(t, err)
			require.JSONEq(t, string(catalogJSON), string(savedJSON))
		})
	}
}

func TestSyncDeviceModelsRegistryDoesNotInheritCredentialTransport(t *testing.T) {
	account := modelsSourceAccount(83)
	repo := &modelsSourceRepository{selected: account, credential: account}
	requests := 0
	upstream := &modelsSourceUpstream{roundTrip: func(request *http.Request, _ string, accountID int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
		requests++
		require.Equal(t, account.ID, accountID)
		if request.URL.Host == "chatgpt.com" {
			require.NotNil(t, profile)
			require.Equal(t, tlsfingerprint.Codex0177, profile)
			require.Equal(t, "Bearer sent-models-token", request.Header.Get("Authorization"))
			return modelsSourceResponse(http.StatusOK, `{"models":[{"slug":"source-model"}]}`), nil
		}
		require.Equal(t, modelsDevRegistryURL, request.URL.String())
		require.Nil(t, profile)
		require.Empty(t, request.Header.Get("Authorization"))
		require.Empty(t, request.Header.Get("Cookie"))
		require.Empty(t, request.Header.Get("Accept-Encoding"))
		return modelsSourceResponse(http.StatusOK, `{
			"openai": {
				"models": {
					"source-model": {
						"reasoning": false,
						"modalities": {"input": ["text", "audio"]},
						"limit": {"context": 128000}
					}
				}
			}
		}`), nil
	}}
	service := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	catalog, err := service.SyncUpstreamModelCatalog(context.Background(), account)

	require.NoError(t, err)
	require.Equal(t, 2, requests)
	require.Equal(t, 1, repo.sourceWrites)
	require.Zero(t, repo.unscopedWrites)
	require.Equal(t, "sent-models-token", repo.sentSource.Credential.GetOpenAIAccessToken())
	require.Equal(t, []string{"text", "audio"}, catalog.Metadata["source-model"].InputModalities)
	require.Equal(t, "models.dev", account.GetUpstreamModelMetadataSnapshot().Source)
}

func TestSyncOpenAIModelsOutsideDeviceKeepsUnscopedMetadataWrite(t *testing.T) {
	account := modelsSourceAccount(84)
	account.Extra["codex_fingerprint_mode"] = "off"
	repo := &modelsSourceRepository{selected: account, credential: account}
	upstream := &modelsSourceUpstream{roundTrip: func(request *http.Request, _ string, _ int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
		require.Nil(t, profile)
		require.Equal(t, "Bearer sent-models-token", request.Header.Get("Authorization"))
		require.Empty(t, request.Header.Get("Accept-Encoding"))
		return modelsSourceResponse(http.StatusOK, modelsSourceManifest), nil
	}}
	service := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	_, err := service.SyncUpstreamModelCatalog(context.Background(), account)

	require.NoError(t, err)
	require.Zero(t, repo.sourceWrites)
	require.Equal(t, 1, repo.unscopedWrites)
	require.NotNil(t, account.GetUpstreamModelMetadataSnapshot())
}

func TestFetchDeviceModelsFailureKeepsAttemptSource(t *testing.T) {
	account := modelsSourceAccount(85)
	upstream := &modelsSourceUpstream{roundTrip: func(request *http.Request, _ string, _ int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
		require.NotNil(t, profile)
		require.Equal(t, tlsfingerprint.Codex0177, profile)
		require.Equal(t, "Bearer sent-models-token", request.Header.Get("Authorization"))
		return modelsSourceResponse(http.StatusServiceUnavailable, `{"error":{"message":"unavailable"}}`), nil
	}}
	service := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	result, err := service.fetchUpstreamModelListWithObservation(context.Background(), account)

	require.Error(t, err)
	require.NotNil(t, result)
	require.Empty(t, result.Models)
	require.NotNil(t, result.ResultSource)
	require.Equal(t, account.ID, result.ResultSource.Selected.ID)
	require.Equal(t, "sent-models-token", result.ResultSource.Credential.GetOpenAIAccessToken())
}
