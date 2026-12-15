//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

const pinnedScopeManifest = `{
  "models": [
    {
      "slug": "gpt-5.3-codex-spark"
    }
  ]
}`

func TestPinnedModelCatalogKeepsCachedDeviceParentUntilRefresh(t *testing.T) {
	for _, catalog := range []struct {
		name  string
		fetch func(context.Context, *OpenAIGatewayService, *Group) (*OpenAIModelsResponse, *Account, error)
	}{
		{
			name: "Codex manifest",
			fetch: func(ctx context.Context, gateway *OpenAIGatewayService, group *Group) (*OpenAIModelsResponse, *Account, error) {
				return gateway.FetchPinnedCodexModelsManifest(ctx, group, "0.177.4")
			},
		},
		{
			name: "standard model list",
			fetch: func(ctx context.Context, gateway *OpenAIGatewayService, group *Group) (*OpenAIModelsResponse, *Account, error) {
				const maxAccountSwitches = 1
				return gateway.FetchPinnedOpenAIModelsList(ctx, group, maxAccountSwitches, "")
			},
		},
	} {
		t.Run(catalog.name, func(t *testing.T) {
			_, legacyHTTPCalls := newCodexModelsOAuthCacheServer(t, pinnedScopeManifest)
			synctest.Test(t, func(t *testing.T) {
				parent := newCodexModelsTestAccount()
				parent.Status = StatusActive
				parent.Extra = map[string]any{codexFingerprintModeExtraKey: string(codexFingerprintDevice)}
				shadow := Account{
					ID:              parent.ID + 1,
					Platform:        PlatformOpenAI,
					Type:            AccountTypeOAuth,
					Status:          StatusActive,
					Schedulable:     true,
					ParentAccountID: &parent.ID,
					QuotaDimension:  QuotaDimensionSpark,
					Extra:           map[string]any{codexFingerprintModeExtraKey: string(codexFingerprintDevice)},
				}
				group := &Group{
					ID:       1,
					Platform: PlatformOpenAI,
					CodexModelsManifestConfig: GroupCodexModelsManifestConfig{
						Enabled:    true,
						AccountIDs: []int64{shadow.ID},
					},
				}
				repository := splitCodexModelsAccountRepo{
					AccountRepository: newStubCredRepo(parent),
					all: map[int64][]Account{
						group.ID: {shadow},
					},
				}
				var upstreamCalls atomic.Int32
				var authorization atomic.Value
				upstream := &codexModelsHTTPUpstreamStub{
					do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
						authorization.Store(request.Header.Get("Authorization"))
						upstreamCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(pinnedScopeManifest)),
						}, nil
					},
				}
				gateway := &OpenAIGatewayService{
					accountRepo:  repository,
					httpUpstream: upstream,
				}
				require.Equal(t, codexFingerprintDevice, shadow.GetCodexFingerprintMode())
				require.Equal(t, codexFingerprintDevice, parent.GetCodexFingerprintMode())
				ctx := context.Background()
				initial, selected, err := catalog.fetch(ctx, gateway, group)
				require.NoError(t, err)
				require.Equal(t, shadow.ID, selected.ID)
				require.Contains(t, string(initial.Body), "gpt-5.3-codex-spark")
				require.EqualValues(t, 1, upstreamCalls.Load())
				require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), authorization.Load())
				require.Zero(t, legacyHTTPCalls.Load(), "device discovery uses the in-memory HTTP upstream")
				synctest.Wait()

				parent.Status = StatusError
				const freshAge = 30 * time.Second
				time.Sleep(freshAge)
				fresh, _, err := catalog.fetch(ctx, gateway, group)
				require.NoError(t, err)
				require.Equal(t, initial.Body, fresh.Body)
				synctest.Wait()
				require.EqualValues(t, 1, upstreamCalls.Load(), "fresh cache precedes the pinned credential active check")

				const staleAge = 2 * time.Minute
				time.Sleep(staleAge - freshAge)
				stale, _, err := catalog.fetch(ctx, gateway, group)
				require.NoError(t, err)
				require.Equal(t, initial.Body, stale.Body)
				synctest.Wait()
				require.EqualValues(t, 1, upstreamCalls.Load(), "stale body survives while the background refresh rejects the parent")

				const overdueAge = 5*time.Minute + time.Second
				time.Sleep(overdueAge - staleAge)
				overdue, _, err := catalog.fetch(ctx, gateway, group)
				require.Nil(t, overdue)
				require.Equal(t, http.StatusServiceUnavailable, infraerrors.Code(err))
				require.Equal(t, "OPENAI_PINNED_MODELS_CREDENTIAL_UNAVAILABLE", infraerrors.Reason(err))
				require.EqualValues(t, 1, upstreamCalls.Load())

				parent.Status = StatusActive
				recovered, _, err := catalog.fetch(ctx, gateway, group)
				require.NoError(t, err)
				require.Equal(t, initial.Body, recovered.Body)
				require.EqualValues(t, 2, upstreamCalls.Load(), "expired body must be fetched again after parent recovery")
				require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), authorization.Load())
				require.Zero(t, legacyHTTPCalls.Load())
			})
		})
	}
}

func TestPinnedModelCredentialActiveCheckPreservesExcludedScopes(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		wantSelectedMode  codexFingerprintMode
		wantAgentIdentity bool
		prepare           func(*testing.T, *Account, *Account)
	}{
		{
			name:             "nondevice shadow",
			wantSelectedMode: codexFingerprintOff,
			prepare: func(_ *testing.T, _ *Account, shadow *Account) {
				shadow.Extra[codexFingerprintModeExtraKey] = "off"
			},
		},
		{
			name:              "actual Agent Identity parent",
			wantSelectedMode:  codexFingerprintDevice,
			wantAgentIdentity: true,
			prepare: func(t *testing.T, parent *Account, _ *Account) {
				key, privateKey := newTestAgentIdentityKey(t)
				parent.Credentials = map[string]any{
					"auth_mode":          OpenAIAuthModeAgentIdentity,
					"agent_runtime_id":   key.runtimeID,
					"agent_private_key":  privateKey,
					"task_id":            key.taskID,
					"chatgpt_account_id": "scope-agent-workspace",
				}
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			_, calls := newCodexModelsOAuthCacheServer(t, pinnedScopeManifest)
			parent := newCodexModelsTestAccount()
			parent.Status = StatusError
			parent.Extra = map[string]any{codexFingerprintModeExtraKey: string(codexFingerprintDevice)}
			shadow := Account{
				ID:              parent.ID + 1,
				Platform:        PlatformOpenAI,
				Type:            AccountTypeOAuth,
				Status:          StatusActive,
				Schedulable:     true,
				ParentAccountID: &parent.ID,
				QuotaDimension:  QuotaDimensionSpark,
				Extra:           map[string]any{codexFingerprintModeExtraKey: string(codexFingerprintDevice)},
			}
			scenario.prepare(t, parent, &shadow)
			require.Equal(t, codexFingerprintDevice, parent.GetCodexFingerprintMode())
			require.Equal(t, scenario.wantSelectedMode, shadow.GetCodexFingerprintMode())
			require.Equal(t, scenario.wantAgentIdentity, parent.IsOpenAIAgentIdentity())
			group := &Group{
				ID:       1,
				Platform: PlatformOpenAI,
				CodexModelsManifestConfig: GroupCodexModelsManifestConfig{
					Enabled:    true,
					AccountIDs: []int64{shadow.ID},
				},
			}
			repository := splitCodexModelsAccountRepo{
				AccountRepository: newStubCredRepo(parent),
				all: map[int64][]Account{
					group.ID: {shadow},
				},
			}
			gateway := &OpenAIGatewayService{
				accountRepo: repository,
			}

			manifest, _, err := gateway.FetchPinnedCodexModelsManifest(context.Background(), group, "0.177.4")

			require.NoError(t, err)
			require.Contains(t, string(manifest.Body), "gpt-5.3-codex-spark")
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestUnpinnedModelDiscoveryKeepsInactiveParentOutsidePinnedGate(t *testing.T) {
	for _, catalog := range []struct {
		name  string
		fetch func(context.Context, *OpenAIGatewayService, *Account) (*OpenAIModelsResponse, error)
	}{
		{
			name: "Codex manifest",
			fetch: func(ctx context.Context, gateway *OpenAIGatewayService, account *Account) (*OpenAIModelsResponse, error) {
				manifest, _, err := gateway.FetchCodexModelsManifestWithCredentialMode(ctx, account, "0.177.4", "")
				return manifest, err
			},
		},
		{
			name: "standard model list",
			fetch: func(ctx context.Context, gateway *OpenAIGatewayService, account *Account) (*OpenAIModelsResponse, error) {
				return gateway.FetchOpenAIModelsList(ctx, account)
			},
		},
	} {
		t.Run(catalog.name, func(t *testing.T) {
			_, legacyHTTPCalls := newCodexModelsOAuthCacheServer(t, pinnedScopeManifest)
			parent := newCodexModelsTestAccount()
			parent.Status = StatusError
			parent.Extra = map[string]any{codexFingerprintModeExtraKey: string(codexFingerprintDevice)}
			shadow := &Account{
				ID:              parent.ID + 1,
				Platform:        PlatformOpenAI,
				Type:            AccountTypeOAuth,
				ParentAccountID: &parent.ID,
				QuotaDimension:  QuotaDimensionSpark,
				Extra:           map[string]any{codexFingerprintModeExtraKey: string(codexFingerprintDevice)},
			}
			var calls atomic.Int32
			var authorization atomic.Value
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls.Add(1)
					authorization.Store(request.Header.Get("Authorization"))
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(pinnedScopeManifest)),
					}, nil
				},
			}
			gateway := &OpenAIGatewayService{
				accountRepo:  newStubCredRepo(parent),
				httpUpstream: upstream,
			}
			require.Equal(t, codexFingerprintDevice, shadow.GetCodexFingerprintMode())
			require.Equal(t, codexFingerprintDevice, parent.GetCodexFingerprintMode())

			response, err := catalog.fetch(context.Background(), gateway, shadow)

			require.NoError(t, err)
			require.Contains(t, string(response.Body), "gpt-5.3-codex-spark")
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), authorization.Load())
			require.Zero(t, legacyHTTPCalls.Load(), "scheduled device discovery uses the in-memory HTTP upstream")
		})
	}
}
