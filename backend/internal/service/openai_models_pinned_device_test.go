package service

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPinnedDeviceModelsInactiveParentKeepsCachedCatalog(t *testing.T) {
	for _, codex := range []bool{false, true} {
		name := "ordinary"
		if codex {
			name = "codex"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			s := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				calls.Add(1)
				assert.Equal(t, "Bearer test-access-token", req.Header.Get("Authorization"))
				return ordinaryModelsUpstreamResponse(`{"models":[{"slug":"cached-parent-model"}]}`), nil
			}})
			parent := newCodexModelsTestAccount()
			parent.Status = StatusActive
			parent.Extra = map[string]any{"codex_fingerprint_mode": "device"}
			shadow := Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
				ParentAccountID: &parent.ID, Extra: map[string]any{"codex_fingerprint_mode": "device"}}
			group := &Group{ID: 97, Platform: PlatformOpenAI,
				CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{2}}}
			s.accountRepo = splitCodexModelsAccountRepo{AccountRepository: newStubCredRepo(parent), all: map[int64][]Account{group.ID: {shadow}}}
			fetch := func() (*OpenAIModelsResponse, *Account, error) {
				if codex {
					return s.FetchPinnedCodexModelsManifest(context.Background(), group, CodexCanonicalClientVersion())
				}
				return s.FetchPinnedOpenAIModelsList(context.Background(), group, 3, "")
			}
			first, _, err := fetch()
			require.NoError(t, err)
			require.Contains(t, string(first.Body), "cached-parent-model")
			parent.Status = StatusError
			fresh, _, err := fetch()
			require.NoError(t, err)
			require.Equal(t, string(first.Body), string(fresh.Body))
			require.EqualValues(t, 1, calls.Load())

			expireCodexModelsManifestCache(s, 2*time.Minute)
			stale, _, err := fetch()
			require.NoError(t, err)
			require.Equal(t, string(first.Body), string(stale.Body))
			// An overdue request waits for the shared refresh, including any stale
			// refresh still running, before the parent is restored below.
			expireCodexModelsManifestCache(s, 6*time.Minute)
			missing, _, err := fetch()
			require.Nil(t, missing)
			require.Equal(t, http.StatusServiceUnavailable, infraerrors.Code(err))
			require.Equal(t, "OPENAI_PINNED_MODELS_CREDENTIAL_UNAVAILABLE", infraerrors.Reason(err))
			require.EqualValues(t, 1, calls.Load(), "stale and overdue refreshes must reject the inactive parent before upstream")

			parent.Status = StatusActive
			restored, _, err := fetch()
			require.NoError(t, err)
			require.Equal(t, string(first.Body), string(restored.Body))
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestPinnedDeviceModelsCredentialGuardScope(t *testing.T) {
	for _, scope := range []string{"management", "non-device", "agent identity"} {
		for _, codex := range []bool{false, true} {
			name := scope + "/ordinary"
			if codex {
				name = scope + "/codex"
			}
			t.Run(name, func(t *testing.T) {
				_, calls := newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"existing-scope-model"}]}`)
				parent := newCodexModelsTestAccount()
				parent.Status = StatusError
				parent.Extra = map[string]any{"codex_fingerprint_mode": "device"}
				shadow := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
					ParentAccountID: &parent.ID, Extra: map[string]any{"codex_fingerprint_mode": "device"}}
				s := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					// Device management uses the existing TLS upstream interface.
					return http.DefaultClient.Do(req)
				}})
				if scope == "non-device" {
					shadow.Extra = nil
				}
				if scope == "agent identity" {
					key, privateKey := newTestAgentIdentityKey(t)
					parent.Credentials = map[string]any{"auth_mode": OpenAIAuthModeAgentIdentity,
						"agent_runtime_id": key.runtimeID, "agent_private_key": privateKey,
						"task_id": key.taskID, "chatgpt_account_id": "test-agent-workspace"}
				}
				s.accountRepo = splitCodexModelsAccountRepo{AccountRepository: newStubCredRepo(parent), all: map[int64][]Account{97: {*shadow}}}
				var response *OpenAIModelsResponse
				var err error
				if scope == "management" {
					if codex {
						response, err = s.FetchCodexModelsManifest(context.Background(), shadow, CodexCanonicalClientVersion(), "")
					} else {
						response, err = s.FetchOpenAIModelsList(context.Background(), shadow)
					}
				} else {
					group := &Group{ID: 97, Platform: PlatformOpenAI,
						CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{2}}}
					if codex {
						response, _, err = s.FetchPinnedCodexModelsManifest(context.Background(), group, CodexCanonicalClientVersion())
					} else {
						response, _, err = s.FetchPinnedOpenAIModelsList(context.Background(), group, 3, "")
					}
				}
				require.NoError(t, err)
				require.Contains(t, string(response.Body), "existing-scope-model")
				require.EqualValues(t, 1, calls.Load())
			})
		}
	}
}
