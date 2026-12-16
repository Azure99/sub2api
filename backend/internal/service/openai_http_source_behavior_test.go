//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAlphaSearchNonbillableResponseRetainsSourceForScheduling(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		personal   bool
		statusCode int
	}{
		{
			name:       "standalone not found",
			statusCode: http.StatusNotFound,
		},
		{
			name:       "PAT hosted deterministic rejection",
			personal:   true,
			statusCode: http.StatusBadRequest,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			if scenario.personal {
				account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			}
			upstream := &httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: scenario.statusCode,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"error":{"type":"invalid_request_error","message":"request rejected"}}`)),
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			original := &OpenAIResultSource{
				Selected:   snapshotOAuthRefreshAccount(account),
				Credential: snapshotOAuthRefreshAccount(account),
			}
			replacement := &OpenAIResultSource{
				Selected:   snapshotOAuthRefreshAccount(account),
				Credential: snapshotOAuthRefreshAccount(account),
			}
			replacement.Credential.Credentials["chatgpt_user_id"] = "replacement-owner"
			gateway.readOrStartOpenAIResultRetryWindow(original, account, openAIStartRetryWindowIfAbsent)
			gateway.readOrStartOpenAIResultRetryWindow(replacement, account, openAIStartRetryWindowIfAbsent)
			body := []byte(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"source contract"}]}}`)
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))

			result, source, err := gateway.ForwardAlphaSearch(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.Nil(t, result, "a written non-2xx response cannot become a billable search")
			require.NotNil(t, source)
			require.Equal(t, account.GetOpenAIAccessToken(), source.Credential.GetOpenAIAccessToken())
			require.Equal(t, "Bearer "+source.Credential.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, scenario.statusCode, recorder.Code)
			require.JSONEq(t, `{"error":{"type":"invalid_request_error","message":"request rejected"}}`, recorder.Body.String())
			gateway.ReportOpenAIAccountScheduleResultForSource(source, account, "gpt-5.4", OpenAIAccountScheduleSucceeded, nil)
			require.True(t, gateway.readOrStartOpenAIResultRetryWindow(original, account, openAIReadExistingRetryWindow).IsZero())
			require.True(t, gateway.readOrStartOpenAIResultRetryWindow(replacement, account, openAIReadExistingRetryWindow).After(time.Now()), "the late response cannot clear a replacement source's retry state")
		})
	}
}

func TestAlphaSearchDeviceShadowUsesActualPATParentForHostedSearch(t *testing.T) {
	parent := openAITokenSourceAccount()
	parent.Extra[codexFingerprintModeExtraKey] = "off"
	parent.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
	repository := &openAITokenSourceReadRepository{account: parent}
	parentID := parent.ID
	shadow := &Account{
		ID:              1201,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		ParentAccountID: &parentID,
		Credentials:     map[string]any{},
		Extra: map[string]any{
			codexFingerprintModeExtraKey: "device",
		},
	}
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(bytes.NewBufferString(alphaSearchResponsesSSE("parent PAT search"))),
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		accountRepo:  repository,
		httpUpstream: upstream,
	}
	body := []byte(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"parent PAT"}]}}`)
	requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))

	result, source, err := gateway.ForwardAlphaSearch(context.Background(), requestContext, shadow, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, source)
	require.NotNil(t, result.ResultSource)
	require.Equal(t, source.Selected, result.ResultSource.Selected)
	require.Equal(t, source.Credential, result.ResultSource.Credential)
	require.Equal(t, shadow.ID, source.Selected.ID)
	require.Equal(t, parent.ID, source.Credential.ID)
	require.True(t, source.Credential.IsOpenAIPersonalAccessToken())
	require.False(t, source.Selected.IsOpenAIPersonalAccessToken())
	require.Empty(t, shadow.Credentials, "the parent authentication tuple does not become shadow row metadata")
	require.Equal(t, chatgptCodexURL, upstream.lastReq.URL.String())
	require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
}

func TestOrdinaryHTTPTypedFailuresCarryTheActualShadowParent(t *testing.T) {
	for _, entry := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "responses",
			path: "/v1/responses",
			body: `{"model":"gpt-5.4","stream":false,"input":"hello"}`,
		},
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "messages",
			path: "/v1/messages",
			body: `{
			  "model": "gpt-5.4",
			  "max_tokens": 128,
			  "stream": false,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
		},
		{
			name: "alpha search",
			path: "/v1/alpha/search",
			body: `{"model":"gpt-5.4","commands":{"search_query":[{"q":"hello"}]}}`,
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			parent := openAITokenSourceAccount()
			parent.Extra[codexFingerprintModeExtraKey] = "off"
			parentID := parent.ID
			shadow := &Account{
				ID:              1201,
				Platform:        PlatformOpenAI,
				Type:            AccountTypeOAuth,
				ParentAccountID: &parentID,
				Credentials:     map[string]any{},
				Extra: map[string]any{
					codexFingerprintModeExtraKey: "device",
				},
			}
			upstream := &httpUpstreamRecorder{err: errors.New("synthetic upstream timeout")}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				accountRepo:  &openAITokenSourceReadRepository{account: parent},
				httpUpstream: upstream,
			}
			requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			requestContext.Request = httptest.NewRequest(http.MethodPost, entry.path, bytes.NewBufferString(entry.body))
			var err error
			switch entry.path {
			case "/v1/responses":
				_, err = gateway.Forward(context.Background(), requestContext, shadow, []byte(entry.body))
			case "/v1/chat/completions":
				_, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, shadow, []byte(entry.body), "", "")
			case "/v1/messages":
				_, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, shadow, []byte(entry.body), "", "")
			case "/v1/alpha/search":
				_, _, err = gateway.ForwardAlphaSearch(context.Background(), requestContext, shadow, []byte(entry.body))
			}

			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.NotNil(t, failure.ResultSource)
			require.Equal(t, shadow.ID, failure.ResultSource.Selected.ID)
			require.Equal(t, parent.ID, failure.ResultSource.Credential.ID)
			require.Equal(t, "Bearer "+failure.ResultSource.Credential.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, parent.GetChatGPTAccountID(), upstream.lastReq.Header.Get("ChatGPT-Account-ID"))
		})
	}
}

type alphaSourceMetadataRepository struct {
	*openAITokenSourceReadRepository
	OpenAIResultRepository
	replacementBeforeMetadata *Account
	writtenCredentialID       int64
}

func (repository *alphaSourceMetadataRepository) MergeOpenAIResultPATMetadata(_ context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	if repository.replacementBeforeMetadata != nil {
		repository.account = snapshotOAuthRefreshAccount(repository.replacementBeforeMetadata)
	}
	if !MatchOpenAIResultSource(source, source.Selected, repository.account, OpenAIResultMatchAccessToken) {
		return OpenAIResultWrite{}, nil
	}
	repository.writtenCredentialID = source.Credential.ID
	for key, value := range updates {
		repository.account.Credentials[key] = value
	}
	return OpenAIResultWrite{Matched: true}, nil
}

func TestAlphaSearchPATMetadataKeepsCredentialAndSelectedRowsSeparate(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		shadow  bool
		replace bool
	}{
		{
			name: "direct PAT metadata",
		},
		{
			name:   "shadow PAT parent metadata",
			shadow: true,
		},
		{
			name:    "late direct PAT metadata",
			replace: true,
		},
		{
			name:    "late shadow PAT parent metadata",
			shadow:  true,
			replace: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			credential := openAITokenSourceAccount()
			credential.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			credential.Credentials["access_token"] = "at-synthetic-metadata-token"
			delete(credential.Credentials, "chatgpt_account_id")
			delete(credential.Credentials, "chatgpt_user_id")
			selected := snapshotOAuthRefreshAccount(credential)
			if scenario.shadow {
				credential.Extra[codexFingerprintModeExtraKey] = "off"
				parentID := credential.ID
				selected.ID = 1201
				selected.ParentAccountID = &parentID
				selected.Credentials = map[string]any{}
				selected.Extra = map[string]any{
					codexFingerprintModeExtraKey: "device",
				}
			}
			repository := &alphaSourceMetadataRepository{
				openAITokenSourceReadRepository: &openAITokenSourceReadRepository{
					account: snapshotOAuthRefreshAccount(credential),
				},
			}
			if scenario.replace {
				replacement := snapshotOAuthRefreshAccount(credential)
				replacement.Credentials["access_token"] = "at-replacement-PAT"
				repository.replacementBeforeMetadata = replacement
			}
			whoami := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				require.Equal(t, "Bearer "+credential.GetOpenAIAccessToken(), request.Header.Get("Authorization"))
				writer.Header().Set("Content-Type", "application/json")
				_, _ = writer.Write([]byte(`{"email":"fixture@example.test","chatgpt_account_id":"validated-workspace","chatgpt_user_id":"validated-user","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":false}`))
			}))
			t.Cleanup(whoami.Close)
			previousWhoamiURL := openAICodexPATWhoamiURL
			openAICodexPATWhoamiURL = whoami.URL
			t.Cleanup(func() {
				openAICodexPATWhoamiURL = previousWhoamiURL
			})
			oauth := NewOpenAIOAuthService(nil, nil)
			t.Cleanup(oauth.Stop)
			upstream := &httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(bytes.NewBufferString(alphaSearchResponsesSSE("metadata search"))),
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:                 &config.Config{},
				accountRepo:         repository,
				httpUpstream:        upstream,
				openAITokenProvider: NewOpenAITokenProvider(repository, nil, oauth),
			}
			body := []byte(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"metadata source"}]}}`)
			requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))

			result, source, err := gateway.ForwardAlphaSearch(context.Background(), requestContext, selected, body)

			if scenario.shadow {
				require.Empty(t, selected.Credentials)
			}
			if scenario.replace {
				require.ErrorContains(t, err, "credentials changed during alpha/search metadata validation")
				require.Nil(t, result)
				require.Empty(t, upstream.requests, "a late metadata response cannot send a request with replacement credentials")
				require.Zero(t, repository.writtenCredentialID)
				require.Equal(t, "at-replacement-PAT", repository.account.GetOpenAIAccessToken())
				return
			}
			require.NoError(t, err)
			require.NotNil(t, source)
			require.NotNil(t, result)
			require.Equal(t, credential.ID, repository.writtenCredentialID)
			require.Equal(t, selected.ID, source.Selected.ID)
			require.Equal(t, credential.ID, source.Credential.ID)
			require.Equal(t, "validated-workspace", source.Credential.GetChatGPTAccountID())
			require.Equal(t, "validated-workspace", upstream.lastReq.Header.Get("ChatGPT-Account-ID"))
			require.Equal(t, "Bearer "+source.Credential.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
		})
	}
}

func TestResponsesLiteKeepsCustomOutputIDsWithoutNativeDeviceScope(t *testing.T) {
	for _, scenario := range []struct {
		name string
		lite bool
	}{
		{
			name: "Lite preserves its independent custom-output allowance",
			lite: true,
		},
		{
			name: "ordinary compatibility removes the custom-output ID",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			upstream := &httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(alphaSearchResponsesSSE("done"))),
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-5.4",
			  "stream": true,
			  "instructions": "test",
			  "input": [
			    {
			      "type": "custom_tool_call",
			      "id": "ctc_example",
			      "call_id": "call_example",
			      "name": "apply_patch",
			      "input": "patch"
			    },
			    {
			      "type": "custom_tool_call_output",
			      "id": "ctco_example",
			      "call_id": "call_example",
			      "output": "done"
			    }
			  ]
			}`)
			requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			requestContext.Request.Header.Set("User-Agent", "unlisted-app-server/0.177.4")
			if scenario.lite {
				requestContext.Request.Header.Set(responsesLiteHeader, "true")
			}
			require.False(t, PreserveOpenAINativeDeviceInput(requestContext, account))

			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.NotNil(t, result)
			outputID := gjson.GetBytes(upstream.lastBody, `input.#(type=="custom_tool_call_output").id`)
			if scenario.lite {
				require.Equal(t, "ctco_example", outputID.String())
			} else {
				require.False(t, outputID.Exists())
			}
		})
	}
}

func TestSharedResponsesCompatibilityPreservesTheLiteCustomOutputAllowance(t *testing.T) {
	body := []byte(`{
	  "model": "gpt-5.4",
	  "input": [
	    {
	      "type": "custom_tool_call",
	      "id": "ctc_shared",
	      "call_id": "call_shared",
	      "name": "apply_patch",
	      "input": "patch"
	    },
	    {
	      "type": "custom_tool_call_output",
	      "id": "ctco_shared",
	      "call_id": "call_shared",
	      "output": "done"
	    }
	  ]
	}`)
	account := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
	}
	for _, scenario := range []struct {
		name string
		lite bool
	}{
		{
			name: "Lite shared compatibility",
			lite: true,
		},
		{
			name: "ordinary shared compatibility",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			normalized, _, err := normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, account, openAIResponsesCompatibilityOptions{
				ResponsesLite: scenario.lite,
			})
			require.NoError(t, err)
			output := gjson.GetBytes(normalized, `input.#(type=="custom_tool_call_output")`)
			require.Equal(t, "call_shared", output.Get("call_id").String())
			require.Equal(t, "done", output.Get("output").String())
			if scenario.lite {
				require.Equal(t, "ctco_shared", output.Get("id").String())
			} else {
				require.False(t, output.Get("id").Exists())
			}
		})
	}
}
