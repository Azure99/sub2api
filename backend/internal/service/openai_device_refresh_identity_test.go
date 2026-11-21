//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestDeviceRefreshReturnsIdentityLearnedByItsTokenCAS(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter", "source_getter"} {
		t.Run(entry, func(t *testing.T) {
			before := deviceRefreshAccount()
			delete(before.Credentials, "chatgpt_user_id")
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))
			oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				return &openai.TokenResponse{AccessToken: "learned-at", RefreshToken: "learned-rt", IDToken: metadataRefreshJWT("owner-A", "user-A"), ExpiresIn: 3600}, nil
			}

			returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)

			require.NoError(t, err, "identity learned by this token CAS must not be mistaken for external reauthorization")
			require.NotNil(t, returned)
			require.EqualValues(t, 1, client.calls.Load())
			require.Equal(t, "learned-at", returned.GetOpenAIAccessToken())
			require.Equal(t, "learned-rt", returned.GetOpenAIRefreshToken())
			require.Equal(t, "user-A", returned.GetChatGPTUserID())
			require.Equal(t, "learned-rt", repo.accountsByID[before.ID].GetOpenAIRefreshToken())
			if entry != "coordinator" {
				require.Positive(t, auxiliaryCalls.Load(), "existing metadata and privacy work must follow the durable identity")
			}
		})
	}
}

func TestDeviceRefreshLearnedIdentityDoesNotAcceptLaterOwner(t *testing.T) {
	for _, entry := range []string{"manager", "getter", "source_getter"} {
		t.Run(entry, func(t *testing.T) {
			before := deviceRefreshAccount()
			delete(before.Credentials, "chatgpt_user_id")
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))
			repo.afterTokenPersist = func() {
				repo.accountsByID[before.ID].Credentials["chatgpt_user_id"] = "replacement-user-B"
				repo.accountsByID[before.ID].Credentials["access_token"] = "replacement-at-B"
				repo.accountsByID[before.ID].Credentials["refresh_token"] = "replacement-rt-B"
			}
			oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				return &openai.TokenResponse{AccessToken: "learned-at", RefreshToken: "learned-rt", IDToken: metadataRefreshJWT("owner-A", "user-A"), ExpiresIn: 3600}, nil
			}

			returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)

			require.Error(t, err)
			require.Nil(t, returned)
			require.EqualValues(t, 1, client.calls.Load())
			require.Zero(t, auxiliaryCalls.Load(), "a later owner must not receive metadata or privacy work from the old refresh")
			require.Equal(t, "replacement-rt-B", repo.accountsByID[before.ID].GetOpenAIRefreshToken())
		})
	}
}

func TestDeviceShadowForwardsIdentityLearnedByParentRefresh(t *testing.T) {
	for _, missing := range []string{"none", "user", "workspace"} {
		t.Run(missing, func(t *testing.T) {
			parent := deviceRefreshAccount()
			switch missing {
			case "user":
				delete(parent.Credentials, "chatgpt_user_id")
			case "workspace":
				delete(parent.Credentials, "chatgpt_account_id")
			}
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(parent))
			oauth, client, _ := deviceRefreshModeOAuth(t, repo)
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				return &openai.TokenResponse{AccessToken: "learned-at", RefreshToken: "learned-rt", IDToken: metadataRefreshJWT("owner-A", "user-A"), ExpiresIn: 3600}, nil
			}
			provider := NewOpenAITokenProvider(repo, nil, oauth)
			provider.SetRefreshAPI(oauth.deviceRefreshAPI, NewOpenAITokenRefresher(oauth, repo))
			shadow := &Account{ID: 932, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Extra: map[string]any{codexFingerprintModeExtraKey: "device"}}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"application/json"}},
				Body:   io.NopCloser(strings.NewReader(`{"id":"response","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`))}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream,
				toolCorrector: NewCodexToolCorrector(), openAITokenProvider: provider}
			t.Cleanup(gateway.CloseOpenAIWSPool)
			c, _ := newTurnStateTestContext(t, 7, "session")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			c.Set(codexAccountIdentitySourceContextKey, parent)

			result, err := gateway.Forward(context.Background(), c, shadow,
				[]byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`))

			t.Logf("missing=%s refresh_calls=%d upstream_sent=%v error=%v", missing, client.calls.Load(), upstream.lastReq != nil, err)
			require.NoError(t, err)
			require.EqualValues(t, 1, client.calls.Load())
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, "Bearer learned-at", upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, "owner-A", upstream.lastReq.Header.Get("chatgpt-account-id"))
			require.Equal(t, "user-A", result.ResultSource.Credential.GetChatGPTUserID())
		})
	}
}
