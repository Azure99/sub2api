//go:build integration

package repository

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type deviceIdentityLearningOAuthClient struct {
	service.OpenAIOAuthClient
	calls int
}

func (c *deviceIdentityLearningOAuthClient) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	c.calls++
	claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"workspace","chatgpt_user_id":"learned-user"}}`
	idToken := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".synthetic"
	return &openai.TokenResponse{AccessToken: "learned-at", RefreshToken: "learned-rt", IDToken: idToken, ExpiresIn: 3600}, nil
}

func TestDeviceRefreshLearnsIdentityBeforeScopedCommit(t *testing.T) {
	for _, missing := range []string{"none", "user", "workspace"} {
		t.Run(missing, func(t *testing.T) {
			ctx := context.Background()
			credentials := map[string]any{
				"access_token": "original-at", "refresh_token": "original-rt",
				"chatgpt_account_id": "workspace", "chatgpt_user_id": "learned-user",
				"expires_at": time.Now().Add(-time.Hour).Format(time.RFC3339),
			}
			switch missing {
			case "user":
				delete(credentials, "chatgpt_user_id")
			case "workspace":
				delete(credentials, "chatgpt_account_id")
			}
			account := mustCreateAccount(t, integrationEntClient, &service.Account{
				Name: "device-learned-identity", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: credentials, Extra: map[string]any{"codex_fingerprint_mode": "device"},
			})
			repo := NewAccountRepository(integrationEntClient, integrationDB, nil)
			api := service.NewOAuthRefreshAPI(repo, nil)
			endpoint := &deviceIdentityLearningOAuthClient{}
			var auxiliaryCalls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				auxiliaryCalls.Add(1)
				durable, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, "learned-rt", durable.GetOpenAIRefreshToken(), "auxiliary requests must observe the committed replacement RT")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(peer.Close)
			target, err := url.Parse(peer.URL)
			require.NoError(t, err)
			factory := func(string) (*req.Client, error) {
				client := req.C()
				client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					request = request.Clone(request.Context())
					request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
					return peer.Client().Transport.RoundTrip(request)
				})
				return client, nil
			}
			oauth := service.ProvideOpenAIOAuthService(nil, endpoint, factory, api)
			t.Cleanup(oauth.Stop)

			err = oauth.WithDeviceRefreshLock(ctx, account, func(lockContext context.Context) error {
				tx, err := integrationEntClient.Tx(lockContext)
				require.NoError(t, err)
				txContext := dbent.NewTxContext(lockContext, tx)
				_, err = tx.Client().ExecContext(txContext, "SELECT id FROM accounts WHERE id=$1 FOR UPDATE", account.ID)
				require.NoError(t, err)
				selected, err := repo.GetByID(txContext, account.ID)
				require.NoError(t, err)
				_, err = oauth.RefreshDeviceAccount(txContext, selected)
				if err != nil {
					require.NoError(t, tx.Rollback())
					return err
				}
				require.Zero(t, auxiliaryCalls.Load(), "metadata and privacy must wait for the scoped transaction to commit")
				return tx.Commit()
			})

			require.NoError(t, err, "this refresh's learned identity must not roll back its consumed replacement RT")
			require.Equal(t, 1, endpoint.calls)
			require.Positive(t, auxiliaryCalls.Load(), "the commit callback must continue existing metadata and privacy business with its learned identity")
			durable, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "learned-at", durable.GetOpenAIAccessToken())
			require.Equal(t, "learned-rt", durable.GetOpenAIRefreshToken())
			require.Equal(t, "workspace", durable.GetChatGPTAccountID())
			require.Equal(t, "learned-user", durable.GetChatGPTUserID())
		})
	}
}
