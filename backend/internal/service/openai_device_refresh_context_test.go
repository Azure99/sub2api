//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeviceRefreshRereadDoesNotConsumeReplacementSourceRT(t *testing.T) {
	changes := []struct {
		name  string
		apply func(*Account)
	}{
		{
			name: "owner",
			apply: func(account *Account) {
				account.Credentials["chatgpt_account_id"] = "owner-B"
				account.Credentials["chatgpt_user_id"] = "user-B"
				account.Credentials["access_token"] = "owner-B-at"
				account.Credentials["refresh_token"] = "owner-B-rt"
			},
		},
		{
			name: "workspace",
			apply: func(account *Account) {
				account.Credentials["chatgpt_account_id"] = "workspace-B"
			},
		},
		{
			name: "proxy",
			apply: func(account *Account) {
				proxyID := int64(42)
				account.ProxyID = &proxyID
			},
		},
		{
			name: "non_device",
			apply: func(account *Account) {
				account.Extra = map[string]any{codexFingerprintModeExtraKey: "off"}
			},
		},
	}
	for _, entry := range []string{"coordinator", "manager", "getter"} {
		for _, change := range changes {
			t.Run(entry+"/"+change.name, func(t *testing.T) {
				before := deviceRefreshAccount()
				current := snapshotOAuthRefreshAccount(before)
				change.apply(current)
				expectedRT := current.GetOpenAIRefreshToken()
				repo := newDeviceRefreshRepo(current)
				oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
				oauth.proxyRepo = &mockProxyRepoForOAuth{getByIDFunc: func(_ context.Context, id int64) (*Proxy, error) {
					return &Proxy{ID: id, Protocol: "http", Host: "127.0.0.1", Port: 8080}, nil
				}}

				returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)

				require.Error(t, err, "a changed refresh source requires a fresh account selection")
				require.Nil(t, returned)
				require.Zero(t, client.calls.Load(), "the old selection must not consume the replacement source's RT")
				require.Zero(t, auxiliaryCalls.Load())
				require.Equal(t, expectedRT, repo.accountsByID[before.ID].GetOpenAIRefreshToken())
			})
		}
	}
}

func TestDeviceRefreshRereadAcceptsSameOwnerTokenRotation(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter"} {
		t.Run(entry, func(t *testing.T) {
			before := deviceRefreshAccount()
			current := snapshotOAuthRefreshAccount(before)
			current.Credentials["access_token"] = "rotated-owner-A-at"
			current.Credentials["refresh_token"] = "rotated-owner-A-rt"
			repo := newDeviceRefreshRepo(current)
			oauth, client, _ := deviceRefreshModeOAuth(t, repo)

			returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)

			require.NoError(t, err, "normal token rotation preserves the selected owner and refresh context")
			require.NotNil(t, returned)
			if entry == "manager" {
				require.Zero(t, client.calls.Load(), "an explicit refresh waiting on a changed RT must deduplicate")
				require.Equal(t, "rotated-owner-A-at", returned.GetOpenAIAccessToken())
				require.Equal(t, "rotated-owner-A-rt", returned.GetOpenAIRefreshToken())
			} else {
				require.EqualValues(t, 1, client.calls.Load(), "the expired replacement token remains eligible for automatic refresh")
				require.Equal(t, "mode-new-at", returned.GetOpenAIAccessToken())
				require.Equal(t, "mode-new-rt", returned.GetOpenAIRefreshToken())
			}
		})
	}
}
