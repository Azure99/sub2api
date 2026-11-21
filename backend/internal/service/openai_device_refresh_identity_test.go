//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestDeviceRefreshReturnsIdentityLearnedByItsTokenCAS(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter"} {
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
	for _, entry := range []string{"manager", "getter"} {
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
