//go:build integration

package repository

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type openAIRefreshPrivacyRetryHTTPUpstream struct {
	*openAIRefreshAuxHTTPUpstream
	privacyResponseStatuses []int
}

func (upstream *openAIRefreshPrivacyRetryHTTPUpstream) Do(request *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	response, err := upstream.openAIRefreshAuxHTTPUpstream.Do(request, proxy, accountID, concurrency)
	if err != nil {
		return nil, err
	}
	if request.Method == http.MethodPatch {
		responseIndex := upstream.privacyCalls - 1
		if responseIndex >= len(upstream.privacyResponseStatuses) {
			return nil, fmt.Errorf("unexpected privacy request %d", upstream.privacyCalls)
		}
		response.StatusCode = upstream.privacyResponseStatuses[responseIndex]
	}
	return response, nil
}

func (upstream *openAIRefreshPrivacyRetryHTTPUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func TestOpenAIManagementRefreshKeepsTheExistingPrivacyRetryOpportunity(t *testing.T) {
	for _, scenario := range []struct {
		name                    string
		initialPrivacyMode      string
		privacyResponseStatuses []int
		expectedPrivacyCalls    int
	}{
		{
			name:               "eligible failed privacy can succeed on its original next opportunity",
			initialPrivacyMode: service.PrivacyModeFailed,
			privacyResponseStatuses: []int{
				http.StatusServiceUnavailable,
				http.StatusOK,
			},
			expectedPrivacyCalls: 2,
		},
		{
			name:               "successful enrichment does not repeat privacy",
			initialPrivacyMode: service.PrivacyModeCFBlocked,
			privacyResponseStatuses: []int{
				http.StatusOK,
			},
			expectedPrivacyCalls: 1,
		},
		{
			name:               "a transient failure cannot replace a confirmed training-off fact",
			initialPrivacyMode: service.PrivacyModeTrainingOff,
			privacyResponseStatuses: []int{
				http.StatusServiceUnavailable,
			},
			expectedPrivacyCalls: 1,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createOpenAIRefreshAuxATOnlyAccount(t, repo)
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{
				"privacy_mode": scenario.initialPrivacyMode,
			}))
			upstream := &openAIRefreshPrivacyRetryHTTPUpstream{
				openAIRefreshAuxHTTPUpstream: &openAIRefreshAuxHTTPUpstream{},
				privacyResponseStatuses:      scenario.privacyResponseStatuses,
			}
			factory := NewOpenAIPrivacyClientFactory(upstream)
			admin := newOpenAIRefreshAuxAdminService(repo, factory)
			response := serveOpenAIRefreshAuxRequest(t, repo, admin, factory, account.ID)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, service.PrivacyModeTrainingOff, stored.Extra["privacy_mode"])
			require.Equal(t, account.Credentials, stored.Credentials)
			require.Equal(t, scenario.expectedPrivacyCalls, upstream.privacyCalls)
			require.Equal(t, 1, upstream.accountCheckCalls)
			require.Empty(t, upstream.unexpectedRequests)
		})
	}
}
