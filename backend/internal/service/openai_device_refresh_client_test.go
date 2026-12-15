//go:build unit

package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestOpenAIDeviceRefreshComparisonsUseEffectiveClient(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		previousClient any
		currentClient  any
		wantMatch      bool
	}{
		{
			name:           "different client",
			previousClient: "client-a",
			currentClient:  "client-b",
		},
		{
			name:          "omitted and explicit default",
			currentClient: openai.ClientID,
			wantMatch:     true,
		},
		{
			name:           "blank and default",
			previousClient: "\u2003\t",
			currentClient:  openai.ClientID,
			wantMatch:      true,
		},
		{
			name:           "trimmed custom client",
			previousClient: "\u2003client-a\t",
			currentClient:  "client-a",
			wantMatch:      true,
		},
		{
			name:           "historical numeric client",
			previousClient: float64(101),
			currentClient:  "101",
			wantMatch:      true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			before := openAITokenSourceAccount()
			if scenario.previousClient == nil {
				delete(before.Credentials, "client_id")
			} else {
				before.Credentials["client_id"] = scenario.previousClient
			}
			current := snapshotOAuthRefreshAccount(before)
			current.Credentials["client_id"] = scenario.currentClient

			require.Equal(t, scenario.wantMatch, sameOpenAIDeviceRefreshContext(before, current))
			require.Equal(t, scenario.wantMatch, sameOpenAIDeviceAuthentication(before, current))
		})
	}
}

func TestOpenAIDeviceRefreshRuntimeBlockUsesEffectiveClient(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		currentClient string
		wantRetry     bool
	}{
		{
			name:          "same client remains blocked",
			currentClient: "client-a",
		},
		{
			name:          "equivalent client remains blocked",
			currentClient: "\u2003client-a\t",
		},
		{
			name:          "new client is independent",
			currentClient: "client-b",
			wantRetry:     true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			before := openAITokenSourceAccount()
			before.Credentials["client_id"] = "client-a"
			gateway.BlockOpenAIRefreshScheduling(before, time.Now().Add(time.Minute))
			current := snapshotOAuthRefreshAccount(before)
			current.Credentials["client_id"] = scenario.currentClient

			require.Equal(t, scenario.wantRetry, gateway.ShouldRetryOpenAIOAuth429(current, http.Header{}, nil))
		})
	}
}
