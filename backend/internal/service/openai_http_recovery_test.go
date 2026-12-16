//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestDeviceHTTPRecoveryClassificationUsesActualSource(t *testing.T) {
	account := openAITokenSourceAccount()
	source := &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(account),
		Credential: snapshotOAuthRefreshAccount(account),
	}
	ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
	for _, scenario := range []struct {
		name         string
		status       int
		body         string
		headers      http.Header
		wantCapacity bool
		wantTimeout  bool
	}{
		{
			name:   "ordinary timeout",
			status: http.StatusRequestTimeout,
			body: `{
        "error": {
          "code": "request_timeout",
          "message": "timeout"
        }
      }`,
			wantTimeout: true,
		},
		{
			name:   "capacity takes precedence over timeout",
			status: http.StatusRequestTimeout,
			body: `{
        "error": {
          "message": "Model is overloaded"
        }
      }`,
			wantCapacity: true,
		},
		{
			name:   "model capacity in HTTP400",
			status: http.StatusBadRequest,
			body: `{
        "error": {
          "message": "Selected model is at capacity"
        }
      }`,
			wantCapacity: true,
		},
		{
			name:   "generic processing stays official",
			status: http.StatusBadRequest,
			body: `{
        "error": {
          "message": "An error occurred while processing your request"
        }
      }`,
		},
		{
			name:   "echoed input is not capacity",
			status: http.StatusBadRequest,
			body: `{
        "error": {
          "message": "bad request"
        },
        "input": "Selected model is at capacity"
      }`,
		},
		{
			name:   "access state overrides capacity and timeout",
			status: http.StatusRequestTimeout,
			body: `{
        "error": {
          "code": "deactivated_workspace",
          "message": "Server is overloaded"
        }
      }`,
		},
		{
			name:   "context window overrides capacity and timeout",
			status: http.StatusRequestTimeout,
			body: `{
        "error": {
          "code": "context_length_exceeded",
          "message": "Model is overloaded"
        }
      }`,
		},
		{
			name:   "quota overrides capacity",
			status: http.StatusTooManyRequests,
			body: `{
        "error": {
          "code": "server_is_overloaded",
          "message": "Server is overloaded"
        }
      }`,
			headers: http.Header{
				"X-Codex-Primary-Used-Percent":   []string{"100"},
				"X-Codex-Primary-Window-Minutes": []string{"300"},
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			failure := gateway.newOpenAIAccountFailoverErrorForSource(
				ctx,
				source,
				account,
				scenario.status,
				[]byte(scenario.body),
				"",
				openAIAccountFailoverOptions{
					ResponseHeaders:       scenario.headers,
					ClassificationHeaders: scenario.headers,
				},
			)
			require.Same(t, source, failure.ResultSource)
			require.Equal(t, scenario.wantCapacity, failure.DeviceHTTPCapacity)
			require.Equal(t, scenario.wantTimeout, failure.DeviceHTTPRequestTimeout)
		})
	}
}

func TestDeviceHTTPRecoveryCapacityPreservesSourceBound429Window(t *testing.T) {
	account := openAITokenSourceAccount()
	source := &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(account),
		Credential: snapshotOAuthRefreshAccount(account),
	}
	gateway := &OpenAIGatewayService{}
	ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
	capacity := []byte(`{
    "error": {
      "code": "server_is_overloaded",
      "message": "Server is overloaded"
    }
  }`)
	headers := http.Header{}
	headers.Set("Retry-After", "301")
	options := openAIAccountFailoverOptions{
		ResponseHeaders:       headers,
		ClassificationHeaders: headers,
	}
	failure := gateway.newOpenAIAccountFailoverErrorForSource(ctx, source, account, http.StatusTooManyRequests, capacity, "", options)
	require.True(t, failure.DeviceHTTPCapacity)
	require.Equal(t, 301*time.Second, failure.UpstreamRetryAfter)
	require.Zero(t, failure.SameAccountRetryDeadline)
	require.True(t, gateway.openAIOAuth429RetryDeadlineForSource(source, account).IsZero())

	ordinaryBody := []byte(`{
    "error": {
      "message": "rate limited"
    }
  }`)
	ordinary := gateway.newOpenAIAccountFailoverErrorForSource(ctx, source, account, http.StatusTooManyRequests, ordinaryBody, "", openAIAccountFailoverOptions{})
	require.False(t, ordinary.SameAccountRetryDeadline.IsZero())
	window := ordinary.SameAccountRetryDeadline
	gateway.handleOpenAIAccountUpstreamErrorForSource(ctx, source, account, http.StatusTooManyRequests, nil, capacity)
	failure = gateway.newOpenAIAccountFailoverErrorForSource(ctx, source, account, http.StatusTooManyRequests, capacity, "", options)
	require.True(t, failure.DeviceHTTPCapacity)
	require.Equal(t, window, gateway.openAIOAuth429RetryDeadlineForSource(source, account))
	require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
}

func TestDeviceHTTPRecoveryStateProcessorRetainsQuotaAndAccessEffects(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		status          int
		body            string
		persistedStatus string
	}{
		{
			name:   "quota with overload code",
			status: http.StatusTooManyRequests,
			body: `{
        "error": {
          "code": "server_is_overloaded",
          "message": "Server is overloaded"
        }
      }`,
			persistedStatus: StatusActive,
		},
		{
			name:   "access state with overload message",
			status: http.StatusServiceUnavailable,
			body: `{
        "error": {
          "code": "deactivated_workspace",
          "message": "Server is overloaded"
        }
      }`,
			persistedStatus: StatusError,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			source := &OpenAIResultSource{
				Selected:   snapshotOAuthRefreshAccount(account),
				Credential: snapshotOAuthRefreshAccount(account),
			}
			repository := &bridgeTerminalAccountRepository{current: snapshotOAuthRefreshAccount(account)}
			gateway := &OpenAIGatewayService{accountRepo: repository}
			ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
			headers := http.Header{
				"X-Codex-Primary-Used-Percent":        []string{"100"},
				"X-Codex-Primary-Window-Minutes":      []string{"300"},
				"X-Codex-Primary-Reset-After-Seconds": []string{"60"},
			}
			gateway.handleOpenAIAccountUpstreamErrorForSource(ctx, source, account, scenario.status, headers, []byte(scenario.body))
			require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
			require.Equal(t, scenario.persistedStatus, repository.current.Status)
			replacement := snapshotOAuthRefreshAccount(account)
			replacement.Credentials["chatgpt_user_id"] = "replacement-owner"
			replacementSource := &OpenAIResultSource{
				Selected:   replacement,
				Credential: replacement,
			}
			require.False(t, gateway.isOpenAIResultRuntimeBlocked(replacementSource, replacement))
		})
	}
}

func TestDeviceHTTPRecoveryRecognizedCapacityReachesRealForward(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		bareSSE bool
	}{
		{name: "HTTP400"},
		{
			name:    "bare SSE error",
			bareSSE: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			var attempt OpenAIHTTPAttempt
			ctx := WithOpenAIHTTPAttempt(context.Background(), &attempt, nil)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if scenario.bareSSE {
						event := map[string]any{
							"type": "error",
							"error": map[string]any{
								"type":    "invalid_request_error",
								"message": "Model is overloaded",
							},
						}
						payload, err := json.Marshal(event)
						require.NoError(t, err)
						return nativeHTTPSSEReply("event: error\ndata: " + string(payload) + "\n\n")
					}
					return nativeHTTPJSONResponse(http.StatusBadRequest, `{
            "error": {
              "message": "Model is overloaded"
            }
          }`)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
        "model": "gpt-5.4",
        "stream": true,
        "input": "hello"
      }`)
			requestContext, recorder := nativeHTTPContext(body)
			_, err := gateway.Forward(ctx, requestContext, account, body)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.DeviceHTTPCapacity)
			require.NotNil(t, failure.ResultSource)
			require.Equal(t, account.GetOpenAIAccessToken(), failure.ResultSource.Credential.GetOpenAIAccessToken())
			require.Len(t, upstream.requests, 1)
			require.Equal(t, account.ID, attempt.FirstAccountID)
			require.Zero(t, recorder.Body.Len())
		})
	}
}

func TestDeviceHTTPRecoveryActualAgentParentRemainsOutsideBudget(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	parent := openAITokenSourceAccount()
	parent.Extra[codexFingerprintModeExtraKey] = "off"
	parent.Credentials = map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":   key.runtimeID,
		"agent_private_key":  privateKey,
		"task_id":            key.taskID,
		"chatgpt_account_id": "agent-workspace",
	}
	selected := openAITokenSourceAccount()
	selected.ID++
	selected.ParentAccountID = &parent.ID
	selected.Credentials = map[string]any{}
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusRequestTimeout, `{
        "error": {
          "message": "timeout"
        }
      }`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		accountRepo:  stubOpenAIAccountRepo{accounts: []Account{*parent}},
		httpUpstream: upstream,
	}
	body := []byte(`{
    "model": "gpt-5.4",
    "stream": false,
    "input": "hello"
  }`)
	requestContext, _ := nativeHTTPContext(body)
	ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
	_, err := gateway.Forward(ctx, requestContext, selected, body)
	var failure *UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	require.NotNil(t, failure.ResultSource)
	require.Nil(t, OpenAIStrictResultSource(failure.ResultSource))
	require.Empty(t, failure.ResultSource.SentBearer)
	require.Equal(t, key.taskID, failure.ResultSource.Credential.GetCredential("task_id"))
	require.False(t, failure.DeviceHTTPRequestTimeout)
	require.False(t, failure.DeviceHTTPCapacity)
	require.Len(t, upstream.requests, 1)
	require.Nil(t, upstream.requests[0].profile)
	require.True(t, strings.HasPrefix(upstream.requests[0].headers.Get("Authorization"), "AgentAssertion "))
}

func TestDeviceHTTPRecoveryExpectedSourceCannotBecomeAgentNilSource(t *testing.T) {
	parent := openAITokenSourceAccount()
	selected := snapshotOAuthRefreshAccount(parent)
	selected.ID++
	selected.ParentAccountID = &parent.ID
	selected.Credentials = map[string]any{}
	expected := &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(selected),
		Credential: snapshotOAuthRefreshAccount(parent),
	}
	parent.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
	upstream := &nativeHTTPRecordingUpstream{t: t}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		accountRepo:  stubOpenAIAccountRepo{accounts: []Account{*parent}},
		httpUpstream: upstream,
	}
	body := []byte(`{
    "model": "gpt-5.4",
    "stream": false,
    "input": "hello"
  }`)
	requestContext, recorder := nativeHTTPContext(body)
	ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, expected)
	_, err := gateway.Forward(ctx, requestContext, selected, body)
	require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Empty(t, upstream.requests)
	require.Zero(t, recorder.Body.Len())
}

type httpRecoveryReadRepository struct {
	AccountRepository
	accounts map[int64]*Account
	failures map[int64]error
}

func (repository *httpRecoveryReadRepository) GetByID(_ context.Context, id int64) (*Account, error) {
	if err := repository.failures[id]; err != nil {
		return nil, err
	}
	account := repository.accounts[id]
	if account == nil {
		return nil, ErrAccountNotFound
	}
	return snapshotOAuthRefreshAccount(account), nil
}

func TestDeviceHTTPRecoveryParentReadFailuresRemainDistinctFromMissingParents(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		parentErr error
		wantErr   bool
	}{
		{
			name:      "parent absent",
			parentErr: ErrAccountNotFound,
		},
		{
			name:      "parent database failure",
			parentErr: errors.New("controlled parent database read failure"),
			wantErr:   true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			parent := openAITokenSourceAccount()
			parent.Schedulable = true
			selected := snapshotOAuthRefreshAccount(parent)
			selected.ID++
			selected.ParentAccountID = &parent.ID
			selected.QuotaDimension = "spark"
			selected.Credentials = map[string]any{}
			repository := &httpRecoveryReadRepository{
				accounts: map[int64]*Account{
					selected.ID: selected,
					parent.ID:   parent,
				},
				failures: map[int64]error{parent.ID: scenario.parentErr},
			}
			gateway := &OpenAIGatewayService{
				cfg:         &config.Config{RunMode: config.RunModeSimple},
				accountRepo: repository,
			}
			request := OpenAIAccountScheduleRequest{
				HTTPRecovery:    true,
				StickyAccountID: selected.ID,
				RequestedModel:  "gpt-5.3-codex-spark",
			}
			scheduler := &defaultOpenAIAccountScheduler{service: gateway}
			compatible, _, admissionErr := scheduler.isAccountRequestCompatibleReasonWithError(context.Background(), selected, request)
			require.False(t, compatible)
			latest, freshErr := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(context.Background(), selected, request)
			require.Nil(t, latest)
			if scenario.wantErr {
				require.ErrorIs(t, admissionErr, scenario.parentErr)
				require.ErrorIs(t, freshErr, scenario.parentErr)
			} else {
				require.NoError(t, admissionErr)
				require.NoError(t, freshErr)
			}
		})
	}
}

func TestDeviceHTTPRecoveryFreshRecheckReadsRepositoryWithoutSchedulerSnapshot(t *testing.T) {
	account := openAITokenSourceAccount()
	account.Schedulable = true
	current := snapshotOAuthRefreshAccount(account)
	current.Credentials["access_token"] = "fresh-account-access-token"
	repository := &httpRecoveryReadRepository{accounts: map[int64]*Account{current.ID: current}}
	gateway := &OpenAIGatewayService{
		cfg:         &config.Config{RunMode: config.RunModeSimple},
		accountRepo: repository,
	}
	request := OpenAIAccountScheduleRequest{RequestedModel: "gpt-5.4"}
	latest, err := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(context.Background(), account, request)
	require.NoError(t, err)
	require.NotNil(t, latest)
	require.Equal(t, current.GetOpenAIAccessToken(), latest.GetOpenAIAccessToken())
	current.Schedulable = false
	latest, err = gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(context.Background(), account, request)
	require.NoError(t, err)
	require.Nil(t, latest)
}

func TestDeviceHTTPRecoveryDispatchStartsOnlyAfterDevicePreparation(t *testing.T) {
	var attempt OpenAIHTTPAttempt
	ctx := WithOpenAIHTTPAttempt(context.Background(), &attempt, nil)
	account := openAITokenSourceAccount()
	proxyID := int64(17)
	account.ProxyID = &proxyID
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, `{}`)
		},
	}
	gateway := &OpenAIGatewayService{httpUpstream: upstream}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexURL, strings.NewReader(`{}`))
	require.NoError(t, err)
	_, err = gateway.doOpenAIUpstream(request, "", account)
	require.ErrorContains(t, err, "bound proxy that was not resolved")
	require.Empty(t, upstream.requests)
	require.Zero(t, attempt.FirstAccountID)

	offAccount := snapshotOAuthRefreshAccount(account)
	offAccount.ID++
	offAccount.ProxyID = nil
	offAccount.Extra[codexFingerprintModeExtraKey] = "off"
	request, err = http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexURL, strings.NewReader(`{}`))
	require.NoError(t, err)
	_, err = gateway.doOpenAIUpstream(request, "", offAccount)
	require.NoError(t, err)
	require.Equal(t, offAccount.ID, attempt.FirstAccountID)
	account.ProxyID = nil
	request, err = http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexURL, strings.NewReader(`{}`))
	require.NoError(t, err)
	_, err = gateway.doOpenAIUpstream(request, "", account)
	require.NoError(t, err)
	require.Equal(t, offAccount.ID, attempt.FirstAccountID)
}

func TestDeviceHTTPRecoveryObservedRouteChangePrecedesOldParentReadFailure(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		replaceParent bool
	}{
		{
			name:          "observed new parent ends the target",
			replaceParent: true,
		},
		{name: "unchanged selected row retains real parent read failure"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			parent := openAITokenSourceAccount()
			selected := snapshotOAuthRefreshAccount(parent)
			selected.ID++
			selected.ParentAccountID = &parent.ID
			selected.QuotaDimension = "spark"
			selected.Credentials = map[string]any{}
			expected := &OpenAIResultSource{
				Selected:   snapshotOAuthRefreshAccount(selected),
				Credential: snapshotOAuthRefreshAccount(parent),
			}
			latest := snapshotOAuthRefreshAccount(selected)
			if scenario.replaceParent {
				newParentID := selected.ID + 1
				latest.ParentAccountID = &newParentID
			}
			parentReadFailure := errors.New("controlled old parent database read failure")
			repository := &httpRecoveryReadRepository{
				accounts: map[int64]*Account{selected.ID: latest},
				failures: map[int64]error{parent.ID: parentReadFailure},
			}
			gateway := &OpenAIGatewayService{accountRepo: repository}
			ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, expected)
			ctx = withOpenAIAttemptCredentials(ctx, selected, parent)
			token, actual, err := gateway.getOpenAIResultToken(ctx, selected)
			require.Empty(t, token)
			require.Nil(t, actual)
			if scenario.replaceParent {
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.NotErrorIs(t, err, parentReadFailure)
			} else {
				var readFailure *OpenAIHTTPRecoveryReadError
				require.ErrorAs(t, err, &readFailure)
				require.ErrorIs(t, err, parentReadFailure)
			}
		})
	}
}

func TestDeviceHTTPRecoveryPATBufferedFailureKeepsRequestErrorsTerminal(t *testing.T) {
	for _, scenario := range []struct {
		name                 string
		eventType            string
		errorCode            string
		message              string
		incompleteReason     string
		wantCapacity         bool
		expectedClientStatus int
	}{
		{
			name:      "context window",
			eventType: "error",
			errorCode: "context_length_exceeded",
			message:   "context window exceeded",
		},
		{
			name:                 "policy rejection",
			eventType:            "response.failed",
			errorCode:            "content_policy_violation",
			message:              "request blocked by safety policy",
			expectedClientStatus: http.StatusBadRequest,
		},
		{
			name:             "legal output limit incomplete",
			eventType:        "response.incomplete",
			incompleteReason: "max_output_tokens",
		},
		{
			name:      "unknown failed",
			eventType: "response.failed",
			errorCode: "unknown_search_failure",
			message:   "request rejected",
		},
		{
			name:         "explicit capacity",
			eventType:    "error",
			message:      "Model is overloaded",
			wantCapacity: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			event := map[string]any{"type": scenario.eventType}
			if scenario.incompleteReason != "" {
				event["response"] = map[string]any{
					"status": "incomplete",
					"incomplete_details": map[string]any{
						"reason": scenario.incompleteReason,
					},
				}
			} else {
				event["error"] = map[string]any{
					"code":    scenario.errorCode,
					"message": scenario.message,
				}
			}
			payload, err := json.Marshal(event)
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply("event: " + scenario.eventType + "\ndata: " + string(payload) + "\n\n")
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
        "model": "gpt-5.4",
        "commands": {
          "search_query": [
            {
              "q": "search recovery"
            }
          ]
        }
      }`)
			requestContext, recorder := nativeHTTPContext(body)
			ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
			result, _, err := gateway.ForwardAlphaSearch(ctx, requestContext, account, body)
			require.Nil(t, result)
			require.Len(t, upstream.requests, 1)
			if scenario.expectedClientStatus != 0 {
				require.NoError(t, err)
				require.Equal(t, scenario.expectedClientStatus, recorder.Code)
				require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
				require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"content_policy_violation","message":"request blocked by safety policy"}}`, recorder.Body.String())
				return
			}
			require.Error(t, err)
			require.Zero(t, recorder.Body.Len())
			var failure *UpstreamFailoverError
			if scenario.wantCapacity {
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.DeviceHTTPCapacity)
			} else {
				require.False(t, errors.As(err, &failure), "request errors must remain terminal")
			}
		})
	}
}

type httpRecoveryProviderRepository struct {
	bridgeTerminalAccountRepository
	openAIDeviceRefreshStateRepository
	deviceErrorWrites int
}

func (repository *httpRecoveryProviderRepository) SetOpenAIDeviceRefreshErrorIfUnchanged(ctx context.Context, account *Account, reason string) (bool, error) {
	repository.deviceErrorWrites++
	if !matchOpenAIResultTuple(account, repository.current) {
		return false, nil
	}
	return true, repository.SetError(ctx, account.ID, reason)
}

func TestDeviceHTTPRecoveryRejectsObservedOwnerBeforeTokenSideEffects(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		refreshToken string
	}{
		{
			name: "expired replacement without refresh token",
		},
		{
			name:         "replacement that would refresh",
			refreshToken: "replacement-refresh-token",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			original := openAITokenSourceAccount()
			expected := &OpenAIResultSource{
				Selected:   snapshotOAuthRefreshAccount(original),
				Credential: snapshotOAuthRefreshAccount(original),
			}
			replacement := snapshotOAuthRefreshAccount(original)
			replacement.Credentials["chatgpt_user_id"] = "replacement-owner"
			replacement.Credentials["access_token"] = "replacement-access-token"
			replacement.Credentials["refresh_token"] = scenario.refreshToken
			replacement.Credentials["expires_at"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
			repository := &httpRecoveryProviderRepository{
				bridgeTerminalAccountRepository: bridgeTerminalAccountRepository{current: replacement},
			}
			executor := &refreshAPIExecutorStub{
				needsRefresh: true,
				err:          errors.New("controlled replacement refresh attempt"),
			}
			provider := NewOpenAITokenProvider(repository, newOpenAITokenCacheStub(), nil)
			provider.SetRefreshAPI(NewOAuthRefreshAPI(repository, nil), executor)
			gateway := &OpenAIGatewayService{
				accountRepo:         repository,
				openAITokenProvider: provider,
			}
			ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, expected)
			token, source, err := gateway.getOpenAIResultToken(ctx, replacement)
			require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
			require.Empty(t, token)
			require.Nil(t, source)
			require.Zero(t, executor.refreshCalls)
			require.Zero(t, repository.deviceErrorWrites)
			require.Equal(t, StatusActive, repository.current.Status)
			require.Empty(t, repository.current.ErrorMessage)
		})
	}
}

func TestDeviceHTTPRecoveryStateAndConstructorAgreeOnTrustedOverloadMessages(t *testing.T) {
	for _, body := range []string{
		`{
      "detail": "Model is overloaded"
    }`,
		`{
      "message": "Model is overloaded"
    }`,
	} {
		account := openAITokenSourceAccount()
		source := &OpenAIResultSource{
			Selected:   snapshotOAuthRefreshAccount(account),
			Credential: snapshotOAuthRefreshAccount(account),
		}
		gateway := &OpenAIGatewayService{}
		ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
		gateway.handleOpenAIAccountUpstreamErrorForSource(ctx, source, account, http.StatusTooManyRequests, nil, []byte(body))
		failure := gateway.newOpenAIAccountFailoverErrorForSource(ctx, source, account, http.StatusTooManyRequests, []byte(body), "", openAIAccountFailoverOptions{})
		require.True(t, failure.DeviceHTTPCapacity)
		require.True(t, gateway.openAIOAuth429RetryDeadlineForSource(source, account).IsZero())
		require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
	}
}

func TestDeviceHTTPRecoveryBufferedBridgesRetainSemanticStatusAndBodyHint(t *testing.T) {
	for _, bridge := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: `{
        "model": "gpt-5.3-codex-spark",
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
			name: "messages",
			path: "/v1/messages",
			body: `{
        "model": "gpt-5.3-codex-spark",
        "stream": false,
        "max_tokens": 64,
        "messages": [
          {
            "role": "user",
            "content": "hello"
          }
        ]
      }`,
		},
	} {
		for _, scenario := range []struct {
			name           string
			quotaExhausted bool
			errorCode      string
			message        string
			upstreamDelay  time.Duration
			hintMillis     string
			downstreamWait int
			wantCapacity   bool
		}{
			{
				name:          "capacity body hint",
				errorCode:     "server_is_overloaded",
				message:       "Model is overloaded",
				upstreamDelay: 17001 * time.Millisecond,
				hintMillis:    "17001",
				wantCapacity:  true,
			},
			{
				name:           "Spark quota overrides overload code",
				quotaExhausted: true,
				errorCode:      "server_is_overloaded",
				message:        "Model is overloaded",
				upstreamDelay:  1501 * time.Millisecond,
				hintMillis:     "1501",
				downstreamWait: 2,
			},
			{
				name:           "ordinary semantic 429 retains nested body hint",
				errorCode:      "rate_limit_exceeded",
				message:        "Too many requests",
				hintMillis:     "1501",
				downstreamWait: 2,
			},
		} {
			t.Run(bridge.name+"/"+scenario.name, func(t *testing.T) {
				account := openAITokenSourceAccount()
				payload := map[string]any{
					"type": "response.failed",
					"response": map[string]any{
						"id":     "resp_buffered_recovery",
						"status": "failed",
						"error": map[string]any{
							"status_code": http.StatusTooManyRequests,
							"code":        scenario.errorCode,
							"message":     scenario.message,
							"headers": map[string]any{
								"retry-after-ms": scenario.hintMillis,
							},
						},
					},
				}
				frame, marshalErr := json.Marshal(payload)
				require.NoError(t, marshalErr)
				upstream := &nativeHTTPRecordingUpstream{
					t: t,
					reply: func(int) *http.Response {
						response := nativeHTTPSSEReply("data: " + string(frame) + "\n\n")
						if scenario.quotaExhausted {
							response.Header.Set("X-Codex-Primary-Used-Percent", "100")
							response.Header.Set("X-Codex-Primary-Window-Minutes", "300")
						}
						return response
					},
				}
				gateway := &OpenAIGatewayService{
					cfg:          &config.Config{},
					httpUpstream: upstream,
				}
				requestContext, recorder := nativeHTTPContext([]byte(bridge.body))
				ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
				var err error
				if bridge.path == "/v1/chat/completions" {
					_, err = gateway.ForwardAsChatCompletions(ctx, requestContext, account, []byte(bridge.body), "", "")
				} else {
					_, err = gateway.ForwardAsAnthropic(ctx, requestContext, account, []byte(bridge.body), "", "")
				}
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
				require.Equal(t, scenario.wantCapacity, failure.DeviceHTTPCapacity)
				require.Equal(t, scenario.upstreamDelay, failure.UpstreamRetryAfter)
				require.Zero(t, recorder.Body.Len())
				require.Len(t, upstream.requests, 1)
				if !scenario.wantCapacity {
					seconds, present := OpenAIFailoverRateLimitRetryAfterSeconds(failure, defaultRetryAfterMaxSeconds)
					require.True(t, present)
					require.Equal(t, scenario.downstreamWait, seconds)
				}
			})
		}
	}
}

func TestDeviceHTTPRecoveryClientTerminalKeepsPolicyAndQuotaDistinctFromCapacity(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		code          string
		message       string
		status        int
		priorOutput   bool
		quota         bool
		preserveHints bool
	}{
		{
			name:        "committed message capacity strips upstream retry hint",
			code:        "invalid_request_error",
			message:     "Model is overloaded",
			status:      http.StatusBadRequest,
			priorOutput: true,
		},
		{
			name:    "explicit policy remains terminal before output",
			code:    "content_policy_violation",
			message: "Model is overloaded",
			status:  http.StatusBadRequest,
		},
		{
			name:          "committed Spark quota retains its actual retry hint",
			code:          "server_is_overloaded",
			message:       "Model is overloaded",
			status:        http.StatusTooManyRequests,
			priorOutput:   true,
			quota:         true,
			preserveHints: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			const partialOutput = "partial recovery output"
			account := openAITokenSourceAccount()
			terminal := map[string]any{
				"type": "response.failed",
				"response": map[string]any{
					"id":     "resp_client_terminal",
					"status": "failed",
					"error": map[string]any{
						"status_code":    scenario.status,
						"code":           scenario.code,
						"message":        scenario.message,
						"retry_after_ms": 17001,
					},
				},
			}
			frame, err := json.Marshal(terminal)
			require.NoError(t, err)
			sse := "data: " + string(frame) + "\n\n"
			if scenario.priorOutput {
				delta := map[string]any{
					"type":         "response.output_text.delta",
					"output_index": 0,
					"delta":        partialOutput,
				}
				outputFrame, marshalErr := json.Marshal(delta)
				require.NoError(t, marshalErr)
				sse = "data: " + string(outputFrame) + "\n\n" + sse
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					response := nativeHTTPSSEReply(sse)
					if scenario.quota {
						response.Header.Set("X-Codex-Primary-Used-Percent", "100")
						response.Header.Set("X-Codex-Primary-Window-Minutes", "300")
					}
					return response
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-5.3-codex-spark",
			  "stream": true,
			  "input": "hello"
			}`)
			requestContext, recorder := nativeHTTPContext(body)
			ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
			_, err = gateway.Forward(ctx, requestContext, account, body)
			var failure *UpstreamFailoverError
			require.False(t, errors.As(err, &failure))
			require.Len(t, upstream.requests, 1)
			if scenario.priorOutput {
				require.Contains(t, recorder.Body.String(), partialOutput)
			}
			if scenario.preserveHints {
				require.Contains(t, recorder.Body.String(), "retry_after_ms")
				require.Contains(t, recorder.Body.String(), scenario.code)
			} else if scenario.priorOutput {
				require.NotContains(t, recorder.Body.String(), "retry_after_ms")
			} else {
				require.Contains(t, recorder.Body.String(), scenario.code)
			}
		})
	}
}

func TestDeviceHTTPRecoveryFreshChannelChecksActualPlatformAndPreparedModel(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		billingSource string
		requested     string
		prepared      string
		channel       Channel
		scheduleModel string
		wantAccount   bool
	}{
		{
			name:          "another pool platform cannot satisfy the selected platform pricing gate",
			billingSource: BillingModelSourceRequested,
			requested:     "gpt-5.4",
			prepared:      "gpt-5.4",
			channel: Channel{
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformDeepseek,
						Models:   []string{"gpt-5.4"},
					},
				},
			},
		},
		{
			name:          "fresh channel mapping cannot replace the body already prepared before waiting",
			billingSource: BillingModelSourceUpstream,
			requested:     "public-alias",
			prepared:      "gpt-5.4",
			channel: Channel{
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformOpenAI,
						Models:   []string{"gpt-5.4-mini"},
					},
				},
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {
						"public-alias": "gpt-5.4-mini",
					},
				},
			},
		},
		{
			name:          "prepared body remains the dispatch pricing model for BillingModelSourceChannelMapped",
			billingSource: BillingModelSourceChannelMapped,
			requested:     "public-alias",
			prepared:      "gpt-5.4",
			channel: Channel{
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformOpenAI,
						Models:   []string{"gpt-5.4-mini"},
					},
				},
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {
						"public-alias": "gpt-5.4-mini",
					},
				},
			},
		},
		{
			name:          "prepared body remains the dispatch pricing model for BillingModelSourceResponse",
			billingSource: BillingModelSourceResponse,
			requested:     "public-alias",
			prepared:      "gpt-5.4",
			channel: Channel{
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformOpenAI,
						Models:   []string{"gpt-5.4-mini"},
					},
				},
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {
						"public-alias": "gpt-5.4-mini",
					},
				},
			},
		},
		{
			name:          "requested pricing remains on the original client alias",
			billingSource: BillingModelSourceRequested,
			requested:     "public-alias",
			scheduleModel: "gpt-5.4",
			prepared:      "gpt-5.4",
			wantAccount:   true,
			channel: Channel{
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformOpenAI,
						Models:   []string{"public-alias"},
					},
				},
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Schedulable = true
			channel := scenario.channel
			channel.ID = 1
			channel.Status = StatusActive
			channel.GroupIDs = []int64{poolAttemptGroupID}
			channel.RestrictModels = true
			channel.BillingModelSource = scenario.billingSource
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{RunMode: config.RunModeSimple},
				accountRepo: &httpRecoveryReadRepository{
					accounts: map[int64]*Account{account.ID: account},
				},
				channelService: newPoolAttemptChannelService(t, channel),
			}
			ctx := WithCompositeCandidatePlatforms(context.Background(), []string{PlatformOpenAI, PlatformDeepseek})
			groupID := poolAttemptGroupID
			request := OpenAIAccountScheduleRequest{
				GroupID:        &groupID,
				RequestedModel: scenario.requested,
				HTTPRecoveryModel: OpenAIHTTPRecoveryModel{
					ClientRequestedModel: scenario.requested,
					ChannelInputModel:    scenario.requested,
					BodyModel:            scenario.prepared,
					Endpoint:             OpenAIHTTPRecoveryResponses,
				},
			}
			if scenario.scheduleModel != "" {
				request.RequestedModel = scenario.scheduleModel
			}
			latest, err := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(ctx, account, request)
			require.NoError(t, err)
			if scenario.wantAccount {
				require.NotNil(t, latest)
			} else {
				require.Nil(t, latest)
			}
		})
	}
}

func TestDeviceHTTPRecoverySelectionKeepsPreparedAndCandidateChannelModelsDistinct(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		pool          bool
		billingSource string
		requestModel  string
		preparedModel string
		mappedModel   string
		allowedModel  string
	}{
		{
			name:          "pool candidate uses the OpenAI mapping before its body is prepared",
			pool:          true,
			billingSource: BillingModelSourceUpstream,
			requestModel:  "gpt-5.4",
			preparedModel: "gpt-5.4",
			mappedModel:   "gpt-5.4-mini",
			allowedModel:  "gpt-5.4-mini",
		},
		{
			name:          "channel mapped pricing keeps the already prepared body",
			billingSource: BillingModelSourceChannelMapped,
			requestModel:  "gpt-5.4",
			preparedModel: "gpt-5.4",
			mappedModel:   "gpt-5.4-mini",
			allowedModel:  "gpt-5.4",
		},
		{
			name:          "response pricing dispatch precheck keeps the already prepared body",
			billingSource: BillingModelSourceResponse,
			requestModel:  "gpt-5.4",
			preparedModel: "gpt-5.4",
			mappedModel:   "gpt-5.4-mini",
			allowedModel:  "gpt-5.4",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Schedulable = true
			channel := Channel{
				ID:                 1,
				Status:             StatusActive,
				GroupIDs:           []int64{poolAttemptGroupID},
				RestrictModels:     true,
				BillingModelSource: scenario.billingSource,
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformOpenAI,
						Models:   []string{scenario.allowedModel},
					},
				},
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {
						scenario.requestModel: scenario.mappedModel,
					},
				},
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{RunMode: config.RunModeSimple},
				accountRepo: &httpRecoveryReadRepository{
					accounts: map[int64]*Account{account.ID: account},
				},
				channelService: newPoolAttemptChannelService(t, channel),
			}
			ctx := context.Background()
			if scenario.pool {
				ctx = WithCompositeCandidatePlatforms(ctx, []string{PlatformOpenAI, PlatformDeepseek})
			}
			groupID := poolAttemptGroupID
			model := OpenAIHTTPRecoveryModel{
				ClientRequestedModel: scenario.requestModel,
				ChannelInputModel:    scenario.requestModel,
				BodyModel:            scenario.preparedModel,
				Endpoint:             OpenAIHTTPRecoveryResponses,
			}
			if scenario.pool {
				model.BodyModel = ""
			}
			selection, _, err := gateway.SelectOpenAIHTTPRecoveryAccount(ctx, OpenAIAccountScheduleRequest{
				GroupID:           &groupID,
				StickyAccountID:   account.ID,
				RequestedModel:    scenario.requestModel,
				HTTPRecoveryModel: model,
			})
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.Equal(t, account.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
		})
	}
}

func TestDeviceHTTPRecoveryFreshEligibilityRetainsPoolClaimTier(t *testing.T) {
	const publicModel = "gpt-5.4"
	account := openAITokenSourceAccount()
	account.Schedulable = true
	account.Credentials["model_mapping"] = map[string]any{publicModel: publicModel}
	repository := &httpRecoveryReadRepository{
		accounts: map[int64]*Account{account.ID: account},
	}
	gateway := &OpenAIGatewayService{
		cfg:         &config.Config{RunMode: config.RunModeSimple},
		accountRepo: repository,
	}
	ctx := WithCompositeRouteDecision(context.Background(), CompositeRouteDecision{
		Matched:               true,
		Source:                CompositeRouteSourceAccountPool,
		PublicModel:           publicModel,
		CandidatePlatforms:    []string{PlatformOpenAI, PlatformDeepseek},
		RequiredClaimStrength: CompositeClaimExplicit,
	})
	request := OpenAIAccountScheduleRequest{RequestedModel: publicModel}
	latest, err := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(ctx, account, request)
	require.NoError(t, err)
	require.NotNil(t, latest)
	account.Credentials["model_mapping"] = map[string]any{"*": publicModel}
	latest, err = gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(ctx, account, request)
	require.NoError(t, err)
	require.Nil(t, latest)
}

func TestDeviceHTTPRecoveryMessagesRestrictionUsesItsExistingDefaultModel(t *testing.T) {
	const requestModel = "claude-sonnet-4-5"
	const defaultModel = "gpt-5.4-mini"
	const explicitModel = "gpt-5.4"
	for _, scenario := range []struct {
		name           string
		accountMapping map[string]any
		allowedModel   string
		wantAccount    bool
	}{
		{
			name:         "unmapped Messages request uses the endpoint default",
			allowedModel: defaultModel,
			wantAccount:  true,
		},
		{
			name:         "raw request model cannot authorize a forbidden default model",
			allowedModel: requestModel,
		},
		{
			name: "explicit account mapping takes precedence over the endpoint default",
			accountMapping: map[string]any{
				requestModel: explicitModel,
				defaultModel: defaultModel,
			},
			allowedModel: explicitModel,
			wantAccount:  true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Schedulable = true
			if scenario.accountMapping != nil {
				account.Credentials["model_mapping"] = scenario.accountMapping
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{RunMode: config.RunModeSimple},
				accountRepo: &httpRecoveryReadRepository{
					accounts: map[int64]*Account{account.ID: account},
				},
				channelService: newPoolAttemptChannelService(t, Channel{
					ID:                 1,
					Status:             StatusActive,
					GroupIDs:           []int64{poolAttemptGroupID},
					RestrictModels:     true,
					BillingModelSource: BillingModelSourceUpstream,
					ModelPricing: []ChannelModelPricing{
						{
							Platform: PlatformOpenAI,
							Models:   []string{scenario.allowedModel},
						},
					},
				}),
			}
			ctx := context.Background()
			groupID := poolAttemptGroupID
			request := OpenAIAccountScheduleRequest{
				GroupID:        &groupID,
				RequestedModel: defaultModel,
				HTTPRecoveryModel: OpenAIHTTPRecoveryModel{
					ClientRequestedModel: requestModel,
					ChannelInputModel:    requestModel,
					BodyModel:            requestModel,
					Endpoint:             OpenAIHTTPRecoveryMessages,
					MessagesDefaultModel: defaultModel,
				},
			}
			latest, err := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(ctx, account, request)
			require.NoError(t, err)
			if scenario.wantAccount {
				require.NotNil(t, latest)
			} else {
				require.Nil(t, latest)
			}
		})
	}
}

func TestDeviceHTTPRecoveryMessagesPoolSelectionUsesPublicBodyBeforeDefault(t *testing.T) {
	const publicModel = "claude-sonnet-4-5"
	const defaultModel = "gpt-5.4-mini"
	const explicitlyMappedModel = "gpt-5.4"
	for _, scenario := range []struct {
		name          string
		billingSource string
		allowedModel  string
	}{
		{
			name:          "upstream pricing follows the public model explicit account mapping",
			billingSource: BillingModelSourceUpstream,
			allowedModel:  explicitlyMappedModel,
		},
		{
			name:          "channel mapped pricing without channel mapping follows the actual public body",
			billingSource: BillingModelSourceChannelMapped,
			allowedModel:  publicModel,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Schedulable = true
			account.Credentials["model_mapping"] = map[string]any{
				publicModel:  explicitlyMappedModel,
				defaultModel: defaultModel,
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{RunMode: config.RunModeSimple},
				accountRepo: &httpRecoveryReadRepository{
					accounts: map[int64]*Account{account.ID: account},
				},
				channelService: newPoolAttemptChannelService(t, Channel{
					ID:                 1,
					Status:             StatusActive,
					GroupIDs:           []int64{poolAttemptGroupID},
					RestrictModels:     true,
					BillingModelSource: scenario.billingSource,
					ModelPricing: []ChannelModelPricing{
						{
							Platform: PlatformOpenAI,
							Models:   []string{scenario.allowedModel},
						},
					},
				}),
			}
			ctx := WithCompositeRouteDecision(context.Background(), CompositeRouteDecision{
				Matched:               true,
				Source:                CompositeRouteSourceAccountPool,
				PublicModel:           publicModel,
				CandidatePlatforms:    []string{PlatformOpenAI},
				RequiredClaimStrength: CompositeClaimExplicit,
			})
			groupID := poolAttemptGroupID
			selection, _, err := gateway.SelectOpenAIHTTPRecoveryAccount(ctx, OpenAIAccountScheduleRequest{
				GroupID:         &groupID,
				StickyAccountID: account.ID,
				RequestedModel:  defaultModel,
				HTTPRecoveryModel: OpenAIHTTPRecoveryModel{
					ClientRequestedModel: publicModel,
					ChannelInputModel:    publicModel,
					BodyModel:            "",
					Endpoint:             OpenAIHTTPRecoveryMessages,
					MessagesDefaultModel: defaultModel,
				},
			})
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.Equal(t, account.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
		})
	}
}

func TestDeviceHTTPRecoveryMessagesDefaultRestrictionUsesFinalUpstreamNormalization(t *testing.T) {
	const publicModel = "claude-sonnet-4-5"
	const configuredDefault = "gpt-5.3"
	const actualUpstreamModel = "gpt-5.3-codex"
	for _, scenario := range []struct {
		name         string
		allowedModel string
		wantAccount  bool
	}{
		{
			name:         "actual normalized upstream model is allowed",
			allowedModel: actualUpstreamModel,
			wantAccount:  true,
		},
		{
			name:         "a price for only the configured spelling cannot permit the actual normalized model",
			allowedModel: configuredDefault,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Schedulable = true
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{RunMode: config.RunModeSimple},
				accountRepo: &httpRecoveryReadRepository{
					accounts: map[int64]*Account{account.ID: account},
				},
				channelService: newPoolAttemptChannelService(t, Channel{
					ID:                 1,
					Status:             StatusActive,
					GroupIDs:           []int64{poolAttemptGroupID},
					RestrictModels:     true,
					BillingModelSource: BillingModelSourceUpstream,
					ModelPricing: []ChannelModelPricing{
						{
							Platform: PlatformOpenAI,
							Models:   []string{scenario.allowedModel},
						},
					},
				}),
			}
			ctx := context.Background()
			groupID := poolAttemptGroupID
			latest, err := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(ctx, account, OpenAIAccountScheduleRequest{
				GroupID:        &groupID,
				RequestedModel: configuredDefault,
				HTTPRecoveryModel: OpenAIHTTPRecoveryModel{
					ClientRequestedModel: publicModel,
					ChannelInputModel:    publicModel,
					BodyModel:            publicModel,
					Endpoint:             OpenAIHTTPRecoveryMessages,
					MessagesDefaultModel: configuredDefault,
				},
			})
			require.NoError(t, err)
			if scenario.wantAccount {
				require.NotNil(t, latest)
			} else {
				require.Nil(t, latest)
			}
		})
	}
}
