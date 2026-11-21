//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func deviceLearningProvider(t *testing.T, gateway *OpenAIGatewayService, missing string) (*Account, *deviceRefreshRepo) {
	t.Helper()
	selected := deviceRefreshAccount()
	switch missing {
	case "user":
		delete(selected.Credentials, "chatgpt_user_id")
	case "workspace":
		delete(selected.Credentials, "chatgpt_account_id")
	}
	repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(selected))
	oauth, client, _ := deviceRefreshModeOAuth(t, repo)
	client.refresh = func(context.Context) (*openai.TokenResponse, error) {
		return &openai.TokenResponse{AccessToken: "learned-at", RefreshToken: "learned-rt", IDToken: metadataRefreshJWT("owner-A", "user-A"), ExpiresIn: 3600}, nil
	}
	provider := NewOpenAITokenProvider(repo, nil, oauth)
	provider.SetRefreshAPI(oauth.deviceRefreshAPI, NewOpenAITokenRefresher(oauth, repo))
	gateway.accountRepo = repo
	gateway.openAITokenProvider = provider
	gateway.toolCorrector = NewCodexToolCorrector()
	return selected, repo
}

func TestDeviceDirectLearningKeepsDeliveredTurnStateOwner(t *testing.T) {
	for _, missing := range []string{"none", "user", "workspace"} {
		t.Run(missing, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-learned", "gpt-6-sol")
			response.Header.Set(openAICodexTurnStateHeader, "delivered-after-learning")
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			selected, repo := deviceLearningProvider(t, gateway, missing)
			body := `{"model":"gpt-6-sol","stream":false,"input":"hello"}`
			c, _ := newTurnStateTestContext(t, 7, "learned-session")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			// An earlier blob with an unknown owner cannot be adopted by the
			// identity learned during this request.
			if missing != "none" {
				gateway.noteOpenAICodexTurnStateProvenance(c, selected, "old-unknown-blob")
				c.Request.Header.Set(openAICodexTurnStateHeader, "old-unknown-blob")
			}
			result, err := gateway.Forward(context.Background(), c, selected, []byte(body))
			require.NoError(t, err)
			first := receiveDeviceHeaderRequest(t, received)
			require.Equal(t, "Bearer learned-at", first.headers.Get("Authorization"))
			require.Equal(t, "owner-A", first.headers.Get("ChatGPT-Account-ID"))
			require.Empty(t, first.headers.Get(openAICodexTurnStateHeader))
			require.Equal(t, selected.ID, result.ResultSource.Selected.ID)
			require.Equal(t, "user-A", result.ResultSource.Credential.GetChatGPTUserID())
			require.Equal(t, "delivered-after-learning", c.Writer.Header().Get(openAICodexTurnStateHeader))

			current, err := repo.GetByID(context.Background(), selected.ID)
			require.NoError(t, err)
			for _, replacement := range []bool{false, true} {
				if replacement {
					current.Credentials["chatgpt_user_id"] = "replacement-user-B"
				}
				// Reuse Gin keys as the handler does across account selection.
				c, _ = deviceHeaderContext(c, "/v1/responses", body, http.Header{
					"User-Agent": {"codex_cli_rs/0.170.0"}, "Session_id": {"learned-session"},
					"X-Codex-Turn-State": {"delivered-after-learning"},
				})
				_, err = gateway.Forward(context.Background(), c, current, []byte(body))
				require.NoError(t, err)
				wire := receiveDeviceHeaderRequest(t, received)
				if replacement {
					require.Empty(t, wire.headers.Get(openAICodexTurnStateHeader), "delivered state must not cross a new owner")
				} else {
					require.Equal(t, "delivered-after-learning", wire.headers.Get(openAICodexTurnStateHeader))
				}
			}
		})
	}
}

func TestDeviceDirectLearningRecordsRejectedReplayForNextRequest(t *testing.T) {
	for _, missing := range []string{"none", "user", "workspace"} {
		t.Run(missing, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t}
			upstream.reply = func(call int) (*http.Response, error) {
				if call == 1 {
					return encodingHTTP(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`), nil
				}
				return encodingHTTP(http.StatusOK, `{"id":"response","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`), nil
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			t.Cleanup(gateway.CloseOpenAIWSPool)
			selected, repo := deviceLearningProvider(t, gateway, missing)
			body := []byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"message","role":"assistant","encrypted_content":"rejected-replay","content":[{"type":"output_text","text":"keep plaintext"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)
			forward := func(account *Account) {
				c, _ := newTurnStateTestContext(t, 7, "learned-lineage")
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				_, err := gateway.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
			}
			forward(selected)
			require.Len(t, upstream.raw, 2)
			require.Equal(t, "rejected-replay", gjson.GetBytes(upstream.raw[0], "input.0.encrypted_content").String())
			require.False(t, gjson.GetBytes(upstream.raw[1], "input.0.encrypted_content").Exists())
			current, err := repo.GetByID(context.Background(), selected.ID)
			require.NoError(t, err)
			forward(current)
			require.Len(t, upstream.raw, 3)
			require.False(t, gjson.GetBytes(upstream.raw[2], "input.0.encrypted_content").Exists(), "the actual refreshed owner must retain the explicit upstream rejection")
		})
	}
}

func TestDeviceMessagesLearningKeepsInternalTurnStateOwner(t *testing.T) {
	for _, missing := range []string{"none", "user", "workspace"} {
		t.Run(missing, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-bridge-learned", "gpt-6-sol")
			response.Header.Set(openAICodexTurnStateHeader, "bridge-learned-state")
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			selected, repo := deviceLearningProvider(t, gateway, missing)
			body := `{"model":"gpt-6-sol","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
			forward := func(account *Account) deviceHeaderWireRequest {
				c, _ := deviceHeaderContext(nil, "/v1/messages", body, http.Header{})
				result, err := gateway.ForwardAsAnthropic(context.Background(), c, account, []byte(body), "learning-bridge-cache", "")
				require.NoError(t, err)
				require.NotNil(t, result)
				return receiveDeviceHeaderRequest(t, received)
			}
			first := forward(selected)
			require.Equal(t, "owner-A", first.headers.Get("ChatGPT-Account-ID"))
			require.Empty(t, first.headers.Get(openAICodexTurnStateHeader))
			current, err := repo.GetByID(context.Background(), selected.ID)
			require.NoError(t, err)
			require.Equal(t, "bridge-learned-state", forward(current).headers.Get(openAICodexTurnStateHeader))
			current.Credentials["chatgpt_user_id"] = "replacement-user-B"
			require.Empty(t, forward(current).headers.Get(openAICodexTurnStateHeader))
		})
	}
}

func TestDeviceHTTPBridgesUseLearnedWorkspace(t *testing.T) {
	for _, entry := range []struct{ name, path, body string }{
		{"alpha", "/v1/alpha/search", `{"model":"gpt-6-sol","commands":{"search_query":[{"q":"test"}]}}`},
		{"chat", "/v1/chat/completions", `{"model":"gpt-6-sol","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"draw a dot","size":"1024x1024","n":1}`},
	} {
		t.Run(entry.name, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-learned", "gpt-6-sol")
			if entry.name == "alpha" {
				response = encodingHTTP(http.StatusOK, `{"output":"search result","results":[]}`)
			} else if entry.name == "images" {
				response = encodingHTTP(http.StatusOK, "data: "+`{"type":"response.completed","response":{"id":"resp-image","status":"completed","created_at":1710000000,"usage":{"input_tokens":1,"output_tokens":1},"output":[{"type":"image_generation_call","status":"completed","result":"aW1hZ2U=","output_format":"png","size":"1024x1024"}]}}`+"\n\ndata: [DONE]\n\n")
				response.Header.Set("Content-Type", "text/event-stream")
			}
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			selected, _ := deviceLearningProvider(t, gateway, "workspace")
			c, _ := deviceHeaderContext(nil, entry.path, entry.body, http.Header{"User-Agent": {"codex_cli_rs/0.170.0"}})
			if entry.name == "alpha" {
				_, _, err := gateway.ForwardAlphaSearch(context.Background(), c, selected, []byte(entry.body))
				require.NoError(t, err)
			} else {
				forwardDeviceHeaderEntry(t, gateway, c, selected, entry.name, entry.body)
			}
			wire := receiveDeviceHeaderRequest(t, received)
			require.Equal(t, "Bearer learned-at", wire.headers.Get("Authorization"))
			require.Equal(t, "owner-A", wire.headers.Get("ChatGPT-Account-ID"))
		})
	}
}

type deviceLearningPATRepository struct {
	AccountRepository
	OpenAIResultRepository
	current *Account
	writes  int
}

func (r *deviceLearningPATRepository) GetByID(context.Context, int64) (*Account, error) {
	return snapshotOAuthRefreshAccount(r.current), nil
}

func (r *deviceLearningPATRepository) MergeOpenAIResultPATMetadata(_ context.Context, _ *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	for key, value := range updates {
		r.current.Credentials[key] = value
	}
	r.writes++
	return OpenAIResultWrite{Matched: true}, nil
}

func TestDeviceAlphaSearchStagesMetadataAfterPATWhoami(t *testing.T) {
	var whoamiCalls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		whoamiCalls.Add(1)
		require.Equal(t, "Bearer at-learning-token", request.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"email":"pat@example.test","chatgpt_user_id":"pat-user","chatgpt_account_id":"pat-workspace","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":true}`))
	}))
	t.Cleanup(peer.Close)
	previousURL := openAICodexPATWhoamiURL
	openAICodexPATWhoamiURL = peer.URL
	t.Cleanup(func() { openAICodexPATWhoamiURL = previousURL })
	selected := deviceRefreshAccount()
	selected.Credentials = map[string]any{"access_token": "at-learning-token", "auth_mode": OpenAIAuthModePersonalAccessToken}
	repo := &deviceLearningPATRepository{current: snapshotOAuthRefreshAccount(selected)}
	response := encodingHTTP(http.StatusOK, alphaSearchResponsesSSE("search result"))
	response.Header.Set("Content-Type", "text/event-stream")
	gateway, _, received := newDeviceHeaderSocketGateway(t, response)
	oauth := NewOpenAIOAuthService(nil, nil)
	t.Cleanup(oauth.Stop)
	gateway.accountRepo = repo
	gateway.openAITokenProvider = NewOpenAITokenProvider(repo, nil, oauth)
	body := `{"model":"gpt-6-sol","commands":{"search_query":[{"q":"test"}]}}`
	c, _ := deviceHeaderContext(nil, "/v1/alpha/search", body, http.Header{})

	_, source, err := gateway.ForwardAlphaSearch(context.Background(), c, selected, []byte(body))

	require.NoError(t, err)
	require.EqualValues(t, 1, whoamiCalls.Load())
	require.Equal(t, 1, repo.writes)
	require.Equal(t, "pat-workspace", source.Credential.GetChatGPTAccountID())
	wire := receiveDeviceHeaderRequest(t, received)
	require.Equal(t, "pat-workspace", wire.headers.Get("ChatGPT-Account-ID"))
	require.Equal(t, "true", wire.headers.Get("X-OpenAI-Fedramp"))
}

func TestDeviceAttemptCredentialDoesNotCrossSelection(t *testing.T) {
	first := deviceRefreshAccount()
	actual := snapshotOAuthRefreshAccount(first)
	actual.Credentials["chatgpt_account_id"] = "learned-workspace"
	ctx := withOpenAIAttemptCredentials(context.Background(), first, actual)
	second := snapshotOAuthRefreshAccount(first)
	second.ID++
	second.Credentials["chatgpt_account_id"] = "second-workspace"
	second.Credentials["chatgpt_user_id"] = "second-user"
	c, _ := newTurnStateTestContext(t, 7, "failover-session")
	c.Set(codexAccountIdentitySourceContextKey, actual)
	gateway := &OpenAIGatewayService{cfg: &config.Config{}}
	_, err := gateway.prepareCodexAccountIdentitySource(ctx, c, second)
	require.NoError(t, err)
	req, err := gateway.buildUpstreamRequest(ctx, c, second, []byte(`{"model":"gpt-6-sol","input":"hello"}`), "second-at", false, "", false)
	require.NoError(t, err)
	require.Equal(t, "second-workspace", req.Header.Get("ChatGPT-Account-ID"))
	require.Equal(t, "second-workspace\x00second-user", openAICodexTurnStateAuthOwner(c, second))
	// A direct attempt must not acquire the shadow validator's repository read.
	require.NoError(t, gateway.validateOpenAIShadowAttemptCredentials(ctx, first))

	shadow := snapshotOAuthRefreshAccount(first)
	shadow.ID += 2
	shadow.ParentAccountID = &first.ID
	ctx = withOpenAIAttemptCredentials(context.Background(), shadow, actual)
	shadow.ParentAccountID = &second.ID
	gateway.accountRepo = &codexAccountIdentityRepoStub{account: second}
	_, err = gateway.prepareCodexAccountIdentitySource(ctx, c, shadow)
	require.NoError(t, err)
	req, err = gateway.buildUpstreamRequest(ctx, c, shadow, []byte(`{"model":"gpt-6-sol","input":"hello"}`), "second-at", false, "", false)
	require.NoError(t, err)
	require.Equal(t, "second-workspace", req.Header.Get("ChatGPT-Account-ID"))
	require.Equal(t, "second-workspace\x00second-user", openAICodexTurnStateAuthOwner(c, shadow))
}
