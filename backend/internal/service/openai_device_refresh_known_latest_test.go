//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type metadataKnownLatestRepo struct {
	*deviceRefreshRepo
	persisted                 bool
	changeOwnerBeforeNextRead bool
	readsAfterPersist         int
	failAtRead                int
	observed                  []string
}

func (r *metadataKnownLatestRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.persisted {
		r.readsAfterPersist++
		if r.changeOwnerBeforeNextRead && r.readsAfterPersist == 2 {
			r.mu.Lock()
			changed := snapshotOAuthRefreshAccount(r.accountsByID[id])
			changed.Credentials["access_token"] = "observed-owner-C-access"
			changed.Credentials["refresh_token"] = "observed-owner-C-refresh"
			changed.Credentials["chatgpt_account_id"] = "owner-C"
			changed.Credentials["chatgpt_user_id"] = "user-C"
			r.accountsByID[id] = changed
			r.mu.Unlock()
		}
		if r.readsAfterPersist == r.failAtRead {
			r.observed = append(r.observed, "final-reread-error")
			return nil, errors.New("synthetic final durable reread failure")
		}
	}
	a, err := r.deviceRefreshRepo.GetByID(ctx, id)
	if r.persisted && a != nil {
		r.observed = append(r.observed, a.GetOpenAIAccessToken())
	}
	return a, err
}

func TestDeviceRefreshMetadataPreservesKnownLatestOnFinalReadFailure(t *testing.T) {
	for _, crossOwner := range []bool{false, true} {
		for _, caller := range []string{"manager", "provider"} {
			label := caller + "/known-same-owner-B"
			if crossOwner {
				label = caller + "/guard-observes-owner-C"
			}
			t.Run(label, func(t *testing.T) {
				ctx := context.Background()
				original := deviceRefreshAccount()
				repo := &metadataKnownLatestRepo{deviceRefreshRepo: newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original)), failAtRead: 3, changeOwnerBeforeNextRead: crossOwner}
				repo.afterTokenPersist = func() {
					current := snapshotOAuthRefreshAccount(repo.accountsByID[original.ID])
					current.Credentials["access_token"] = "known-latest-B-access"
					current.Credentials["refresh_token"] = "known-latest-B-refresh"
					current.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
					repo.accountsByID[original.ID] = current
					repo.persisted = true
				}
				client := &deviceRefreshOAuthClient{refresh: func(context.Context) (*openai.TokenResponse, error) {
					return &openai.TokenResponse{AccessToken: "this-rotation-A-access", RefreshToken: "this-rotation-A-refresh", ExpiresIn: 3600}, nil
				}}
				oauth := NewOpenAIOAuthService(nil, client)
				defer oauth.Stop()
				oauth.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
				oauth.SetPrivacyClientFactory(func(string) (*req.Client, error) { return nil, errors.New("synthetic best-effort auxiliary failure") })
				var returned string
				var err error
				if caller == "manager" {
					var current *Account
					current, err = oauth.RefreshDeviceAccount(ctx, original)
					if current != nil {
						returned = current.GetOpenAIAccessToken()
					}
				} else {
					provider := NewOpenAITokenProvider(repo, nil, oauth)
					provider.SetRefreshAPI(oauth.deviceRefreshAPI, NewOpenAITokenRefresher(oauth, repo))
					returned, err = provider.GetAccessToken(ctx, original)
				}
				require.Equal(t, repo.failAtRead, repo.readsAfterPersist, "the injected failure must hit the final durable reread")
				require.Equal(t, "known-latest-B-access", repo.observed[0], "API already read the replacement token before auxiliary work")
				if crossOwner {
					require.Equal(t, "observed-owner-C-access", repo.accountsByID[original.ID].GetOpenAIAccessToken())
				} else {
					require.Equal(t, "known-latest-B-access", repo.accountsByID[original.ID].GetOpenAIAccessToken())
				}
				if crossOwner {
					require.Equal(t, "observed-owner-C-access", repo.observed[1], "the guard actually observed the replacement owner")
					require.Equal(t, "OPENAI_OAUTH_REFRESH_STATE_CHANGED", infraerrors.Reason(err), "the existing caller owner check must use the newer observed row")
					require.Empty(t, returned)
				} else {
					require.NoError(t, err)
					require.Equal(t, "known-latest-B-access", returned, "a failed auxiliary reread must not replace an already-known newer snapshot with this call's older CAS source")
				}
				require.EqualValues(t, 1, client.calls.Load())
			})
		}
	}
}
