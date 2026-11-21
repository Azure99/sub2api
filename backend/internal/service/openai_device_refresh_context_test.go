//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestDeviceRefreshRereadDoesNotConsumeReplacementSourceRT(t *testing.T) {
	changes := []struct {
		name         string
		unknownOwner bool
		apply        func(*Account)
	}{
		{
			name: "unknown_owner", unknownOwner: true,
			apply: func(account *Account) {
				account.Credentials["access_token"] = "replacement-at"
				account.Credentials["refresh_token"] = "replacement-rt"
			},
		},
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
	for _, entry := range []string{"coordinator", "manager", "getter", "source_getter"} {
		for _, change := range changes {
			t.Run(entry+"/"+change.name, func(t *testing.T) {
				before := deviceRefreshAccount()
				if change.unknownOwner {
					// Admin/CRS imports permit credentials without a user or ID token.
					delete(before.Credentials, "chatgpt_user_id")
				}
				current := snapshotOAuthRefreshAccount(before)
				change.apply(current)
				if change.unknownOwner {
					current = adminUpdatedOpenAITestCredentials(t, before, current.Credentials)
					require.Empty(t, current.GetChatGPTUserID())
					require.Empty(t, current.GetCredential("id_token"))
				}
				expectedRT := current.GetOpenAIRefreshToken()
				repo := newDeviceRefreshRepo(current)
				oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
				oauth.proxyRepo = &mockProxyRepoForOAuth{getByIDFunc: func(_ context.Context, id int64) (*Proxy, error) {
					return &Proxy{ID: id, Protocol: "http", Host: "127.0.0.1", Port: 8080}, nil
				}}

				returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)

				t.Logf("token_calls=%d auxiliary_calls=%d returned=%v error=%v", client.calls.Load(), auxiliaryCalls.Load(), returned != nil, err)
				require.Error(t, err, "a changed refresh source requires a fresh account selection")
				require.Nil(t, returned)
				require.Zero(t, client.calls.Load(), "the old selection must not consume the replacement source's RT")
				require.Zero(t, auxiliaryCalls.Load())
				require.Equal(t, expectedRT, repo.accountsByID[before.ID].GetOpenAIRefreshToken())
			})
		}
	}
}

func TestDeviceRefreshRaceRecoveryRequiresSameSource(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		unknownOwner bool
		changeOwner  bool
	}{
		{name: "confirmed owner rotation"},
		{name: "unknown owner replacement", unknownOwner: true},
		{name: "different confirmed owner", changeOwner: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			before := deviceRefreshAccount()
			if scenario.unknownOwner {
				delete(before.Credentials, "chatgpt_user_id")
			}
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))
			oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				current := snapshotOAuthRefreshAccount(before)
				current.Credentials["access_token"] = "replacement-at"
				current.Credentials["refresh_token"] = "replacement-rt"
				current.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				if scenario.changeOwner {
					current.Credentials["chatgpt_user_id"] = "replacement-user"
				}
				current = adminUpdatedOpenAITestCredentials(t, before, current.Credentials)
				repo.mu.Lock()
				repo.accountsByID[before.ID] = current
				repo.mu.Unlock()
				return nil, errors.New("invalid_grant: old RT was already consumed")
			}

			result, err := oauth.deviceRefreshAPI.RefreshIfNeeded(context.Background(), before, NewOpenAITokenRefresher(oauth, repo), time.Hour)

			require.EqualValues(t, 1, client.calls.Load())
			require.Zero(t, auxiliaryCalls.Load())
			if scenario.unknownOwner || scenario.changeOwner {
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged, "a changed RT alone cannot prove same-owner race recovery")
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, "replacement-at", result.Account.GetOpenAIAccessToken())
			}
		})
	}
}

func TestDeviceRefreshRereadAcceptsSameOwnerTokenRotation(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter", "source_getter"} {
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
