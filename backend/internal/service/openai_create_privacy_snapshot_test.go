//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type createPrivacySourceRepository struct {
	AccountRepository
	OpenAIResultRepository
	writes chan *OpenAIResultSource
}

func (repository *createPrivacySourceRepository) Create(_ context.Context, account *Account) error {
	account.ID = 703
	return nil
}

func (repository *createPrivacySourceRepository) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, _ map[string]any) (OpenAIResultWrite, error) {
	repository.writes <- source
	return OpenAIResultWrite{Matched: true}, nil
}

type createPrivacyProxyRepository struct {
	ProxyRepository
	firstLookupStarted chan struct{}
	releaseFirstLookup chan struct{}
	lookups            atomic.Int32
}

func (repository *createPrivacyProxyRepository) GetByID(_ context.Context, id int64) (*Proxy, error) {
	if repository.lookups.Add(1) == 1 {
		close(repository.firstLookupStarted)
		<-repository.releaseFirstLookup
	}
	return &Proxy{
		ID:       id,
		Protocol: "http",
		Host:     "synthetic-proxy.invalid",
		Port:     8111,
	}, nil
}

func TestCreateAccountPrivacyEnsureUsesIndependentScheduledAccount(t *testing.T) {
	const producerObservationTimeout = 5 * time.Second
	repository := &createPrivacySourceRepository{
		writes: make(chan *OpenAIResultSource, 2),
	}
	proxyRepository := &createPrivacyProxyRepository{
		firstLookupStarted: make(chan struct{}),
		releaseFirstLookup: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseEnsure := func() {
		releaseOnce.Do(func() { close(proxyRepository.releaseFirstLookup) })
	}
	t.Cleanup(releaseEnsure)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		upstreamCalls.Add(1)
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	admin := &adminServiceImpl{
		accountRepo:          repository,
		proxyRepo:            proxyRepository,
		privacyClientFactory: newQuotaRedirectingFactory(upstream),
	}
	proxyID := int64(704)
	account, err := admin.CreateAccount(t.Context(), &CreateAccountInput{
		Name:                 "synthetic-created-privacy-account",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Concurrency:          1,
		ProxyID:              &proxyID,
		SkipDefaultGroupBind: true,
		Credentials: map[string]any{
			"access_token":       "synthetic-created-privacy-at",
			"refresh_token":      "synthetic-created-privacy-rt",
			"chatgpt_account_id": "synthetic-created-privacy-workspace",
			"chatgpt_user_id":    "synthetic-created-privacy-owner",
		},
		Extra: map[string]any{
			"codex_fingerprint_mode": "device",
			"privacy_mode":           PrivacyModeCFBlocked,
		},
	})
	require.NoError(t, err)
	select {
	case <-proxyRepository.firstLookupStarted:
	case <-time.After(producerObservationTimeout):
		t.Fatal("the normal CreateAccount producer did not start Ensure")
	}
	require.Equal(t, PrivacyModeCFBlocked, account.GetExtraString("privacy_mode"))
	require.Equal(t, PrivacyModeTrainingOff, admin.ForceOpenAIPrivacy(t.Context(), account))
	require.Equal(t, PrivacyModeTrainingOff, account.GetExtraString("privacy_mode"))
	select {
	case forceSource := <-repository.writes:
		require.Equal(t, PrivacyModeCFBlocked, forceSource.Selected.GetExtraString("privacy_mode"))
	default:
		t.Fatal("synchronous Force returned without persisting its result")
	}
	releaseEnsure()
	select {
	case ensureSource := <-repository.writes:
		require.Equal(t, PrivacyModeCFBlocked, ensureSource.Selected.GetExtraString("privacy_mode"), "the scheduled producer must retain its own account snapshot while Force updates the returned account")
	case <-time.After(producerObservationTimeout):
		t.Fatal("the scheduled Ensure did not persist its result")
	}
	require.Equal(t, int32(2), upstreamCalls.Load())
	require.Equal(t, PrivacyModeTrainingOff, account.GetExtraString("privacy_mode"))
}
