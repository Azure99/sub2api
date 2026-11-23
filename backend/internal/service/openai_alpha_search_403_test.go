//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type alphaSearch403Repo struct {
	alphaSearchAccountStateRepo
	OpenAIResultRepository
	current             *Account
	sourceReadErr       error
	tempCalls           int
	resultErrorCalls    int
	resultCooldownCalls int
}

func (r *alphaSearch403Repo) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	r.tempCalls++
	return nil
}

func (r *alphaSearch403Repo) SetOpenAIResultError(_ context.Context, source *OpenAIResultSource, reason string, ownerFact bool) (OpenAIResultWrite, error) {
	r.resultErrorCalls++
	if r.sourceReadErr != nil {
		return OpenAIResultWrite{}, r.sourceReadErr
	}
	matched := MatchOpenAIResultSource(source, r.current, r.current, ownerFact)
	if matched {
		r.current.Status = StatusError
		r.current.ErrorMessage = reason
	}
	return OpenAIResultWrite{Matched: matched}, nil
}

func (r *alphaSearch403Repo) SetOpenAIResultPenaltyCooldown(_ context.Context, source *OpenAIResultSource, until time.Time, reason string) (OpenAIResultWrite, error) {
	r.resultCooldownCalls++
	if r.sourceReadErr != nil {
		return OpenAIResultWrite{}, r.sourceReadErr
	}
	matched := MatchOpenAIResultSource(source, r.current, r.current, true)
	if matched {
		r.current.TempUnschedulableUntil = &until
		r.current.TempUnschedulableReason = reason
	}
	return OpenAIResultWrite{Matched: matched}, nil
}

type alphaSearch403Counter struct {
	legacyCalls int
	scopedCalls int
	resetCalls  int
}

func (c *alphaSearch403Counter) IncrementOpenAI403Count(context.Context, int64, int) (int64, error) {
	c.legacyCalls++
	return int64(c.legacyCalls), nil
}

func (c *alphaSearch403Counter) IncrementOpenAI403CountForScope(context.Context, int64, string, int) (int64, error) {
	c.scopedCalls++
	return int64(c.scopedCalls), nil
}

func (c *alphaSearch403Counter) ResetOpenAI403Count(context.Context, int64) error {
	c.resetCalls++
	return nil
}

func (c *alphaSearch403Counter) ResetOpenAI403CountForScope(context.Context, int64, string) error {
	c.resetCalls++
	return nil
}

func TestForwardAlphaSearchTool403DoesNotPenalizeAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, device := range []bool{true, false} {
		for _, pat := range []bool{false, true} {
			name := "oauth"
			wantURL := chatgptCodexAlphaSearchURL
			if pat {
				name = "pat_responses"
				wantURL = chatgptCodexURL
			}
			if device {
				name += "/device"
			} else {
				name += "/legacy"
			}
			t.Run(name, func(t *testing.T) {
				account := deviceRefreshAccount()
				if !device {
					account.Extra = nil
				}
				if pat {
					account.Credentials["access_token"] = "at-test-token"
					account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
				}
				repo := &alphaSearch403Repo{current: snapshotOAuthRefreshAccount(account)}
				counter := &alphaSearch403Counter{}
				cfg := &config.Config{}
				limits := NewRateLimitService(repo, nil, cfg, nil, nil)
				limits.openAI403CounterCache = counter
				upstream := &httpUpstreamRecorder{}
				gateway := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, rateLimitService: limits, httpUpstream: upstream}
				limits.SetAccountRuntimeBlocker(gateway)
				body := []byte(`{"model":"gpt-6.2-astra","commands":{"literature_search_query":[{"q":"protein folding"}]}}`)
				responseBody := `{"detail":"Literature search is unavailable."}`

				// Three real forwards would previously escalate from cooldown to error.
				for range openAI403DisableThreshold {
					upstream.resp = encodingHTTP(http.StatusForbidden, responseBody)
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))
					result, source, err := gateway.ForwardAlphaSearch(context.Background(), c, account, body)
					require.Nil(t, result)
					var failoverErr *UpstreamFailoverError
					require.ErrorAs(t, err, &failoverErr)
					require.Equal(t, http.StatusForbidden, failoverErr.StatusCode)
					require.Equal(t, responseBody, string(failoverErr.ResponseBody))
					require.False(t, c.Writer.Written(), "the handler must be able to try another account")
					require.Equal(t, wantURL, upstream.lastReq.URL.String())
					require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
					if device {
						require.NotNil(t, source)
					} else {
						require.Nil(t, source)
					}
				}
				t.Logf("403 increments: legacy=%d scoped=%d; cooldown writes: legacy=%d scoped=%d; error writes: legacy=%d scoped=%d",
					counter.legacyCalls, counter.scopedCalls, repo.tempCalls, repo.resultCooldownCalls, repo.setErrorCalls, repo.resultErrorCalls)
				require.Zero(t, counter.legacyCalls, "tool refusals must not consume the 403 strike budget")
				require.Zero(t, counter.scopedCalls)
				require.Zero(t, counter.resetCalls)
				require.Zero(t, repo.tempCalls)
				require.Zero(t, repo.resultCooldownCalls)
				require.Zero(t, repo.setErrorCalls)
				require.Zero(t, repo.resultErrorCalls)
				require.Equal(t, StatusActive, repo.current.Status)
				require.Nil(t, repo.current.TempUnschedulableUntil)
				source := &OpenAIResultSource{Selected: account, Credential: account}
				if !device {
					source = nil
				}
				require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
			})
		}
	}
}

func TestForwardAlphaSearchAccessState403RetainsSourceProtection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range []struct {
		name string
		pat  bool
		body string
	}{
		{"oauth_workspace", false, `{"error":{"code":"deactivated_workspace","message":"Workspace is deactivated"}}`},
		{"pat_account", true, `{"error":{"code":"account_disabled","message":"Account is disabled"}}`},
	} {
		for _, state := range []string{"matching", "replacement", "source_read_failure"} {
			t.Run(entry.name+"/"+state, func(t *testing.T) {
				account := deviceRefreshAccount()
				if entry.pat {
					account.Credentials["access_token"] = "at-test-token"
					account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
				}
				repo := &alphaSearch403Repo{current: snapshotOAuthRefreshAccount(account)}
				if state != "matching" {
					// The request retains the old credentials while management replaces the row.
					repo.current.Credentials["access_token"] = "replacement-at"
					repo.current.Credentials["chatgpt_user_id"] = "replacement-user"
				}
				if state == "source_read_failure" {
					repo.sourceReadErr = errors.New("current result source read unavailable")
				}
				counter := &alphaSearch403Counter{}
				cfg := &config.Config{}
				limits := NewRateLimitService(repo, nil, cfg, nil, nil)
				limits.openAI403CounterCache = counter
				upstream := &httpUpstreamRecorder{resp: encodingHTTP(http.StatusForbidden, entry.body)}
				upstream.resp.Header.Set("x-request-id", "search-access-state")
				gateway := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, rateLimitService: limits, httpUpstream: upstream}
				limits.SetAccountRuntimeBlocker(gateway)
				body := []byte(`{"model":"gpt-6.2-astra","commands":{"search_query":[{"q":"news"}]}}`)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))

				result, source, err := gateway.ForwardAlphaSearch(context.Background(), c, account, body)

				require.Nil(t, result)
				require.NotNil(t, source)
				assertOpenAIAlphaSearchAccessStateFailover(t, err, "search-access-state")
				require.False(t, c.Writer.Written())
				require.Equal(t, 1, repo.resultErrorCalls, "the real source-aware side-effect path must attempt the guarded write")
				require.Zero(t, repo.setErrorCalls, "device results must not use the unguarded legacy write")
				require.Zero(t, counter.legacyCalls)
				require.Zero(t, counter.scopedCalls)
				require.Zero(t, repo.tempCalls)
				require.Zero(t, repo.resultCooldownCalls)
				require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account), "access-state failures retain the existing source-scoped runtime block")
				if state == "matching" {
					require.Equal(t, StatusError, repo.current.Status)
					if entry.pat {
						require.Contains(t, repo.current.ErrorMessage, "is disabled")
					} else {
						require.Contains(t, repo.current.ErrorMessage, "is deactivated")
					}
				} else {
					require.Equal(t, StatusActive, repo.current.Status)
					require.Empty(t, repo.current.ErrorMessage)
					require.Nil(t, repo.current.TempUnschedulableUntil)
					currentSource := &OpenAIResultSource{Selected: repo.current, Credential: repo.current}
					require.False(t, gateway.isOpenAIResultRuntimeBlocked(currentSource, repo.current), "a late result must not block the replacement credentials")
				}
			})
		}
	}
}
