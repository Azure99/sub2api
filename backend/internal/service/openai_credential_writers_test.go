//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// This repository models concurrent account edits; PostgreSQL tests cover the
// actual conditional write and metadata merge transactions.
type credentialWriterRepository struct {
	AccountRepository
	OpenAIOAuthRefreshSuccessRepository
	mu       sync.Mutex
	current  *Account
	readErr  error
	writeErr error
}

func (repository *credentialWriterRepository) GetByID(context.Context, int64) (*Account, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return snapshotOAuthRefreshAccount(repository.current), repository.readErr
}

func (repository *credentialWriterRepository) replace(account *Account) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.current = snapshotOAuthRefreshAccount(account)
}

func (repository *credentialWriterRepository) UpdateCredentials(_ context.Context, _ int64, credentials map[string]any) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.writeErr != nil {
		return repository.writeErr
	}
	repository.current.Credentials = shallowCopyMap(credentials)
	return nil
}

func (repository *credentialWriterRepository) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, expected *Account, credentials map[string]any) (bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.writeErr != nil {
		return false, repository.writeErr
	}
	if !reflect.DeepEqual(repository.current.Credentials, expected.Credentials) {
		return false, nil
	}
	if !matchOpenAIResultRoute(expected, repository.current) {
		return false, nil
	}
	repository.current.Credentials = shallowCopyMap(credentials)
	return true, nil
}

func TestAgentTaskRegistrationKeepsConcurrentAuthorization(t *testing.T) {
	for _, scenario := range []string{"stable", "reauthorized during registration", "fingerprint mode changed during registration", "mode changed before registration", "reread failed", "save failed"} {
		t.Run(scenario, func(t *testing.T) {
			key, privateKey := newTestAgentIdentityKey(t)
			account := &Account{ID: 9013, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
				"auth_mode":         OpenAIAuthModeAgentIdentity,
				"agent_runtime_id":  key.runtimeID,
				"agent_private_key": privateKey,
			}}
			originalCredentials := shallowCopyMap(account.Credentials)
			repository := &credentialWriterRepository{current: snapshotOAuthRefreshAccount(account)}
			replacement := snapshotOAuthRefreshAccount(account)
			replacement.Credentials = map[string]any{"access_token": "replacement-access", "refresh_token": "replacement-refresh"}
			if scenario == "fingerprint mode changed during registration" {
				replacement.Credentials = shallowCopyMap(account.Credentials)
				replacement.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
			}
			if scenario == "mode changed before registration" {
				repository.replace(replacement)
			}
			if scenario == "reread failed" {
				repository.readErr = errors.New("account read failed")
			}
			if scenario == "save failed" {
				repository.writeErr = errors.New("credential write failed")
			}
			registerCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				registerCalls++
				if scenario == "reauthorized during registration" || scenario == "fingerprint mode changed during registration" {
					repository.replace(replacement)
				}
				_, _ = io.WriteString(writer, `{"task_id":"registered-task"}`)
			}))
			t.Cleanup(server.Close)
			previousURL := openAIAgentIdentityAuthAPIBaseURL
			openAIAgentIdentityAuthAPIBaseURL = server.URL
			t.Cleanup(func() { openAIAgentIdentityAuthAPIBaseURL = previousURL })
			invalidator := &agentIdentityWSInvalidationRecorder{}

			headers, err := buildAgentIdentityAuthenticationHeaders(context.Background(), repository, invalidator, &sync.Mutex{}, account)

			if scenario == "stable" {
				require.NoError(t, err)
				require.Equal(t, "registered-task", decodeAgentAssertionTask(t, headers.Get("Authorization")))
				require.Equal(t, "registered-task", account.GetCredential("task_id"))
				require.Equal(t, "registered-task", repository.current.GetCredential("task_id"))
				require.Equal(t, []int64{account.ID}, invalidator.accountIDs)
				return
			}
			require.Error(t, err)
			require.Nil(t, headers, "failed registration cannot construct an old assertion")
			require.Equal(t, originalCredentials, account.Credentials)
			require.Empty(t, invalidator.accountIDs)
			if scenario == "mode changed before registration" || scenario == "reread failed" {
				require.Zero(t, registerCalls)
			} else {
				require.Equal(t, 1, registerCalls)
			}
			if scenario == "reauthorized during registration" || scenario == "mode changed before registration" || scenario == "fingerprint mode changed during registration" {
				require.Equal(t, replacement.Credentials, repository.current.Credentials)
			} else {
				require.Equal(t, originalCredentials, repository.current.Credentials)
			}
		})
	}
}
