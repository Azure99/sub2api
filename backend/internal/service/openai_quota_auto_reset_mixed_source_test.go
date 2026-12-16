package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type observedAutoResetQuota struct {
	*OpenAIQuotaService
	usage                   *OpenAIQuotaUsage
	consumePreparationCalls int
	expectedSource          *OpenAIResultSource
}

func (quota *observedAutoResetQuota) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	usage, err := quota.OpenAIQuotaService.QueryUsage(ctx, accountID)
	quota.usage = usage
	return usage, err
}

func (quota *observedAutoResetQuota) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string, expectedSource *OpenAIResultSource) (*OpenAIQuotaResetResult, error) {
	quota.consumePreparationCalls++
	quota.expectedSource = expectedSource
	return quota.OpenAIQuotaService.ResetCreditTargeted(ctx, accountID, creditID, redeemRequestID, expectedSource)
}

func TestOpenAIAutoResetChecksDeviceCredentialSourceOfSelectedCard(t *testing.T) {
	ctx := context.Background()
	_, repository, seedQuota := newResetThresholdTestFixture(t, nil, 1)
	accountID := repository.account.ID
	account := quotaSourceTestAccount()
	repository.account.Credentials = account.Credentials
	repository.account.Extra["codex_fingerprint_mode"] = "off"
	initialVersion := time.Now().UnixMilli()
	repository.account.Credentials["_token_version"] = initialVersion
	key, privateKey := newTestAgentIdentityKey(t)
	ordinaryCredential := make(chan *Account, 1)
	cacheReads := 0
	cache := &quotaVersionReadTokenCache{
		stubQuotaTokenCache: &stubQuotaTokenCache{tokens: map[string]string{}},
		beforeCacheMiss: func() {
			cacheReads++
			if cacheReads != 1 {
				return
			}
			current, err := repository.GetByID(ctx, accountID)
			require.NoError(t, err)
			current.Extra["codex_fingerprint_mode"] = "device"
			current.Credentials = shallowCopyMap(current.Credentials)
			current.Credentials["access_token"] = "selected-card-device-bearer"
			current.Credentials["_token_version"] = initialVersion + 1
			require.NoError(t, repository.Update(ctx, current))
			ordinaryCredential <- snapshotOAuthRefreshAccount(current)
		},
	}
	wireHeaders := make(chan http.Header, 2)
	var consumeCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/backend-api/wham/usage":
			wireHeaders <- request.Header.Clone()
			require.NoError(t, repository.Update(ctx, <-ordinaryCredential))
			_ = json.NewEncoder(response).Encode(seedQuota.usage)
		case manualResetCreditsPath:
			wireHeaders <- request.Header.Clone()
			current, err := repository.GetByID(ctx, accountID)
			require.NoError(t, err)
			current.Extra["codex_fingerprint_mode"] = "off"
			require.NoError(t, repository.Update(ctx, current))
			_ = json.NewEncoder(response).Encode(map[string]any{
				"available_count": 1,
				"credits": []map[string]any{
					{"id": "selected-mixed-source-card", "expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)},
				},
			})
		case manualResetConsumePath:
			consumeCalls.Add(1)
			_, _ = response.Write([]byte(`{"code":"no_credit","windows_reset":0}`))
		default:
			http.NotFound(response, request)
		}
	}))
	defer upstream.Close()
	redirect := newQuotaRedirectingFactory(upstream)
	factoryCalls := 0
	factory := func(proxyURL string) (*req.Client, error) {
		factoryCalls++
		if factoryCalls == 1 {
			current, err := repository.GetByID(ctx, accountID)
			require.NoError(t, err)
			current.Credentials = map[string]any{
				"auth_mode":          OpenAIAuthModeAgentIdentity,
				"agent_runtime_id":   key.runtimeID,
				"agent_private_key":  privateKey,
				"task_id":            "selected-card-main-agent-task",
				"chatgpt_account_id": account.GetChatGPTAccountID(),
			}
			require.NoError(t, repository.Update(ctx, current))
		}
		return redirect(proxyURL)
	}
	quota := &observedAutoResetQuota{OpenAIQuotaService: NewOpenAIQuotaService(repository, nil, NewOpenAITokenProvider(repository, cache, nil), factory, nil)}
	idempotencyConfig := DefaultIdempotencyConfig()
	idempotencyConfig.ObserveOnly = false
	coordinator := NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig)
	consumer := NewOpenAIQuotaAutoResetService(repository, quota, autoResetTestRecoverer{}, coordinator, nil, nil, nil)

	err := consumer.evaluateAccount(ctx, accountID)

	require.Equal(t, "OPENAI_AUTO_RESET_QUERY_SOURCE_CHANGED", infraerrors.Reason(err))
	require.Equal(t, 1, quota.consumePreparationCalls)
	require.Zero(t, consumeCalls.Load())
	require.Equal(t, 1, factoryCalls, "the changed card source is rejected before preparing a consume client")
	require.Len(t, wireHeaders, 2)
	mainHeaders := <-wireHeaders
	cardHeaders := <-wireHeaders
	require.Equal(t, "selected-card-main-agent-task", decodeAgentAssertionTask(t, mainHeaders.Get("Authorization")))
	require.Equal(t, "Bearer selected-card-device-bearer", cardHeaders.Get("Authorization"))
	require.NotNil(t, quota.usage)
	require.True(t, quota.usage.resultSource.Credential.IsOpenAIAgentIdentity())
	cardSource := quota.usage.RateLimitResetCredits.resultSource
	require.Equal(t, cardSource, quota.expectedSource)
	require.True(t, openAIResultUsesDeviceCredentialAfterLegacySelection(cardSource))
	require.Equal(t, "selected-card-device-bearer", cardSource.SentBearer)
	current, err := repository.GetByID(ctx, accountID)
	require.NoError(t, err)
	require.Equal(t, codexFingerprintOff, current.GetCodexFingerprintMode())
}

type autoResetReplaceBeforeLocalWriteRepository struct {
	*autoResetTestAccountRepo
	replacement *Account
	source      *OpenAIResultSource
}

func (repository *autoResetReplaceBeforeLocalWriteRepository) UpdateOpenAIResultUsage(ctx context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	repository.source = source
	if repository.replacement != nil {
		if err := repository.Update(ctx, repository.replacement); err != nil {
			return OpenAIResultWrite{}, err
		}
		repository.replacement = nil
	}
	return repository.autoResetTestAccountRepo.UpdateOpenAIResultUsage(ctx, source, updates)
}

func TestOpenAIAutoResetLocalObservationCannotOverwriteNewDeviceState(t *testing.T) {
	for _, replaceBeforeWrite := range []bool{false, true} {
		name := "unchanged legacy account clears the completed trigger"
		if replaceBeforeWrite {
			name = "new device state survives the prior local observation"
		}
		t.Run(name, func(t *testing.T) {
			state := &OpenAIAutoResetCreditState{Status: OpenAIAutoResetStatusAvailable, TriggerWindow: "7d", AvailableCount: 1}
			_, baseRepository, quota := newResetThresholdTestFixture(t, state, 1)
			baseRepository.account.Extra["codex_7d_used_percent"] = 20.0
			repository := &autoResetReplaceBeforeLocalWriteRepository{autoResetTestAccountRepo: baseRepository}
			if replaceBeforeWrite {
				replacement := snapshotOAuthRefreshAccount(baseRepository.account)
				replacement.Extra["codex_fingerprint_mode"] = "device"
				replacement.Extra[OpenAIAutoResetCreditStateExtraKey] = &OpenAIAutoResetCreditState{Status: OpenAIAutoResetStatusFailed, ErrorCode: "NEW_DEVICE_OBSERVATION"}
				repository.replacement = replacement
			}
			consumer := NewOpenAIQuotaAutoResetService(repository, quota, autoResetTestRecoverer{}, nil, nil, nil, nil)

			err := consumer.evaluateAccount(context.Background(), baseRepository.account.ID)

			if replaceBeforeWrite {
				require.Error(t, err)
				require.Equal(t, "NEW_DEVICE_OBSERVATION", baseRepository.stateForTest().ErrorCode)
			} else {
				require.NoError(t, err)
				require.Empty(t, baseRepository.stateForTest().TriggerWindow)
			}
			require.Zero(t, quota.queryCalls.Load())
			require.NotNil(t, repository.source)
			require.Empty(t, repository.source.SentBearer)
			require.Nil(t, OpenAIStrictResultSource(repository.source))
			require.Empty(t, openAIAutoResetSourceScope(repository.source))
		})
	}
}
