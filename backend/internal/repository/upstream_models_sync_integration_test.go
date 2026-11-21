//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type modelSyncLoopbackUpstream struct {
	target *url.URL
	client *http.Client
}

func (u *modelSyncLoopbackUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.URL.Scheme, request.URL.Host = u.target.Scheme, u.target.Host
	return u.client.Do(request)
}

func (u *modelSyncLoopbackUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(request, proxyURL, accountID, concurrency)
}

func TestSyncUpstreamModelCatalogReportsUnsavedSourceChange(t *testing.T) {
	for _, tc := range []struct {
		name, entry, change string
	}{
		{"unchanged source", "service", ""},
		{"same owner token rotation", "service", "tokens"},
		{"replacement owner", "service", "owner"},
		{"replacement owner HTTP response", "handler", "owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			repo, account := newOpenAIResultTestAccount(t)
			previous := service.UpstreamModelMetadataSnapshot{
				Source: "previous", SyncedAt: "2026-01-01T00:00:00Z",
				Models: map[string]service.UpstreamModelMetadata{"previous-model": {ID: "previous-model", ContextWindow: 64000}},
			}
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{service.UpstreamModelMetadataExtraKey: previous}))
			account, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			admin := service.NewAdminService(nil, nil, nil, repo, nil, nil,
				nil, nil, nil, nil, nil, nil, nil, integrationEntClient, nil,
				nil, nil, nil, nil, nil, nil, nil, nil)

			type outbound struct{ path, authorization, workspace string }
			started := make(chan outbound, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var requests atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if requests.Add(1) != 1 {
					http.Error(w, "unexpected additional model request", http.StatusBadRequest)
					return
				}
				started <- outbound{request.URL.Path, request.Header.Get("Authorization"), request.Header.Get("ChatGPT-Account-ID")}
				select {
				case <-release:
				case <-request.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"models":[{"slug":"complete-model","display_name":"Complete model","default_reasoning_level":"high","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}],"input_modalities":["text","image"],"context_window":256000}]}`))
			}))
			t.Cleanup(peer.Close)
			// Release the held response before closing the server on any failed assertion.
			t.Cleanup(unblock)
			target, err := url.Parse(peer.URL)
			require.NoError(t, err)
			tester := service.NewAccountTestService(repo, nil, nil, nil, nil,
				&modelSyncLoopbackUpstream{target: target, client: peer.Client()}, &config.Config{}, nil)

			type syncResult struct {
				catalog *service.UpstreamModelCatalog
				err     error
			}
			done := make(chan syncResult, 1)
			recorder := httptest.NewRecorder()
			go func() {
				if tc.entry == "handler" {
					handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, tester, nil, nil, nil, nil, nil)
					c, _ := gin.CreateTestContext(recorder)
					c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(account.ID)}}
					c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/admin/accounts/%d/models/sync-upstream", account.ID), nil).WithContext(ctx)
					handler.SyncUpstreamModels(c)
					done <- syncResult{}
					return
				}
				catalog, err := tester.SyncUpstreamModelCatalog(ctx, account)
				done <- syncResult{catalog: catalog, err: err}
			}()
			select {
			case sent := <-started:
				require.Equal(t, "/backend-api/codex/models", sent.path)
				require.Equal(t, "Bearer access-A", sent.authorization)
				require.Equal(t, "workspace", sent.workspace)
			case <-ctx.Done():
				t.Fatal("model request did not reach the local upstream: ", ctx.Err())
			}

			// Apply a supported management edit only after the original request is in flight.
			if tc.change != "" {
				credentials := service.MergeCredentials(account.Credentials, map[string]any{
					"access_token": "access-B", "refresh_token": "refresh-B",
				})
				if tc.change == "owner" {
					credentials["chatgpt_user_id"] = "replacement-owner"
				}
				_, err := admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{Credentials: credentials})
				require.NoError(t, err)
			}
			unblock()
			var result syncResult
			select {
			case result = <-done:
			case <-ctx.Done():
				t.Fatal("model synchronization did not finish: ", ctx.Err())
			}
			require.EqualValues(t, 1, requests.Load(), "complete capabilities must not trigger registry enrichment or retry")
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if tc.change == "owner" {
				require.Equal(t, "replacement-owner", current.GetChatGPTUserID())
				require.Equal(t, &previous, current.GetUpstreamModelMetadataSnapshot(), "a late result must not replace the current source's snapshot")
				const message = "Account authentication source changed; model capabilities were not saved. Retry the sync."
				if tc.entry == "handler" {
					require.Equal(t, http.StatusInternalServerError, recorder.Code)
					var response struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					}
					require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
					require.Equal(t, http.StatusInternalServerError, response.Code)
					require.Equal(t, message, response.Message)
					return
				}
				var syncErr *service.UpstreamModelSyncError
				require.ErrorAs(t, result.err, &syncErr, "the caller must learn that capability persistence was rejected")
				require.Equal(t, service.UpstreamModelSyncErrorInternal, syncErr.Kind)
				require.Equal(t, message, syncErr.SafeMessage())
				require.Nil(t, result.catalog)
				require.Equal(t, &previous, account.GetUpstreamModelMetadataSnapshot())
				return
			}
			require.NoError(t, result.err)
			require.NotNil(t, result.catalog)
			require.Equal(t, []string{"complete-model"}, result.catalog.Models)
			require.Empty(t, result.catalog.Warnings)
			snapshot := current.GetUpstreamModelMetadataSnapshot()
			require.NotNil(t, snapshot)
			require.Equal(t, int64(256000), snapshot.Models["complete-model"].ContextWindow)
			require.NotContains(t, snapshot.Models, "previous-model")
			require.Equal(t, snapshot, account.GetUpstreamModelMetadataSnapshot())
			if tc.change == "tokens" {
				require.Equal(t, "access-B", current.GetOpenAIAccessToken())
				require.Equal(t, "refresh-B", current.GetOpenAIRefreshToken())
			}
		})
	}
}
