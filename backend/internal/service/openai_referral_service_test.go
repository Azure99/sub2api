package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/imroc/req/v3"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

type referralClientStub struct {
	eligibility       *OpenAIReferralEligibility
	queryErr, sendErr error
	calls             []OpenAIReferralCall
	emails            []string
	onQuery           func()
}

func (s *referralClientStub) QueryEligibility(_ context.Context, call OpenAIReferralCall) (*OpenAIReferralEligibility, error) {
	s.calls = append(s.calls, call)
	if s.onQuery != nil {
		s.onQuery()
	}
	return s.eligibility, s.queryErr
}
func (s *referralClientStub) SendInvite(_ context.Context, call OpenAIReferralCall, email string) error {
	s.calls = append(s.calls, call)
	s.emails = append(s.emails, email)
	return s.sendErr
}

func referralTestService(t *testing.T, plan string, client OpenAIReferralClient) (*OpenAIQuotaService, *stubQuotaAccountRepo) {
	t.Helper()
	a := &Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{"chatgpt_account_id": "workspace-test", "plan_type": plan}}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{100: a}}
	tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(a): "test-token"}}
	factory := func(string) (*req.Client, error) {
		t.Fatal("referral service must use the business interface, not the HTTP factory")
		return nil, nil
	}
	return NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokens, nil), factory, client), repo
}

func TestOpenAIReferralSend(t *testing.T) {
	for _, tc := range []struct{ plan, program string }{
		{"plus", openAIReferralConsumer}, {"team", openAIReferralWorkspace},
		{"self_serve_business_usage_based", openAIReferralWorkspace},
	} {
		t.Run(tc.plan, func(t *testing.T) {
			send, reward := 8, 3
			client := &referralClientStub{eligibility: &OpenAIReferralEligibility{
				ShouldShow: true, RemainingSendCapacity: &send, RemainingRewardCapacity: &reward,
				Grants: []OpenAIReferralGrant{{GrantType: "rate_limit_reset_credit", Amount: 1, Recipient: "referrer"}},
				Rules:  []string{"Offer rule"},
			}}
			svc, repo := referralTestService(t, tc.plan, client)
			eligibility, err := svc.QueryReferralEligibility(context.Background(), 100)
			require.NoError(t, err)
			require.Equal(t, 3, *eligibility.AvailableInvites)
			require.Equal(t, []string{"Offer rule"}, eligibility.Rules)
			require.Positive(t, eligibility.FetchedAt)
			require.NoError(t, svc.CacheReferralSnapshot(context.Background(), 100, eligibility))
			require.Equal(t, eligibility, repo.extraUpdates[100][openAIReferralSnapshotKey])
			result, err := svc.SendReferralInvite(context.Background(), 100, OpenAIReferralSendRequest{
				Email: " friend@example.com ", ProgramID: tc.program, Confirmed: true,
			})
			require.NoError(t, err)
			require.True(t, result.Sent)
			require.Equal(t, "friend@example.com", result.Email)
			require.Equal(t, []string{"friend@example.com"}, client.emails)
			require.Len(t, client.calls, 3, "send must recheck eligibility")
			for _, call := range client.calls {
				require.Equal(t, tc.program, call.ProgramID)
				headers := make(http.Header)
				for key, value := range call.Headers {
					headers.Set(key, value)
				}
				require.Equal(t, "Bearer test-token", headers.Get("Authorization"))
				require.Equal(t, "workspace-test", headers.Get("ChatGPT-Account-ID"))
			}
		})
	}
}

func TestOpenAIReferralSendGuards(t *testing.T) {
	for _, tc := range []struct {
		name, email, body, reason string
		confirmed, shadow         bool
	}{
		{"invalid email", "bad-email", `{}`, "OPENAI_REFERRAL_INVALID_EMAIL", true, false},
		{"multiple emails", "a@example.com,b@example.com", `{}`, "OPENAI_REFERRAL_INVALID_EMAIL", true, false},
		{"display name", "User <a@example.com>", `{}`, "OPENAI_REFERRAL_INVALID_EMAIL", true, false},
		{"header injection", "a@example.com\r\nBcc: b@example.com", `{}`, "OPENAI_REFERRAL_INVALID_EMAIL", true, false},
		{"no consent", "a@example.com", `{"should_show":true,"remaining_send_capacity":2}`, "OPENAI_REFERRAL_CONFIRMATION_REQUIRED", false, false},
		{"ineligible", "a@example.com", `{"should_show":false,"remaining_send_capacity":2}`, "OPENAI_REFERRAL_UNAVAILABLE", true, false},
		{"exhausted", "a@example.com", `{"should_show":true,"remaining_send_capacity":0}`, "OPENAI_REFERRAL_UNAVAILABLE", true, false},
		{"unknown capacity", "a@example.com", `{"should_show":true}`, "OPENAI_REFERRAL_UNAVAILABLE", true, false},
		{"reward exhausted", "a@example.com", `{"should_show":true,"remaining_send_capacity":3,"offer_id":"credits_250","remaining_reward_capacity":0}`, "OPENAI_REFERRAL_UNAVAILABLE", true, false},
		{"unknown reward capacity", "a@example.com", `{"should_show":true,"remaining_send_capacity":3,"grants":[{}]}`, "OPENAI_REFERRAL_UNAVAILABLE", true, false},
		{"shadow", "a@example.com", `{}`, "OPENAI_REFERRAL_SHADOW_ACCOUNT", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &referralClientStub{}
			require.NoError(t, json.Unmarshal([]byte(tc.body), &client.eligibility))
			svc, repo := referralTestService(t, "plus", client)
			if tc.shadow {
				parentID := int64(200)
				repo.accounts[100].ParentAccountID = &parentID
			}
			_, err := svc.SendReferralInvite(context.Background(), 100, OpenAIReferralSendRequest{Email: tc.email, ProgramID: openAIReferralConsumer, Confirmed: tc.confirmed})
			require.Equal(t, tc.reason, infraerrors.Reason(err))
			require.Empty(t, client.emails)
		})
	}
}

func TestOpenAIReferralSendStopsOnQueryError(t *testing.T) {
	client := &referralClientStub{queryErr: errors.New("eligibility unavailable")}
	svc, _ := referralTestService(t, "plus", client)
	_, err := svc.SendReferralInvite(context.Background(), 100, OpenAIReferralSendRequest{
		Email:     "friend@example.com",
		ProgramID: openAIReferralConsumer,
		Confirmed: true,
	})
	require.ErrorIs(t, err, client.queryErr)
	require.Empty(t, client.emails)
}

func TestOpenAIReferralSendPreservesUnknownOutcomeWithoutRetry(t *testing.T) {
	count := 2
	client := &referralClientStub{
		eligibility: &OpenAIReferralEligibility{ShouldShow: true, RemainingSendCapacity: &count},
		sendErr:     infraerrors.New(502, "OPENAI_REFERRAL_SEND_UNKNOWN", "outcome unknown"),
	}
	svc, _ := referralTestService(t, "plus", client)
	_, err := svc.SendReferralInvite(context.Background(), 100, OpenAIReferralSendRequest{
		Email:     "friend@example.com",
		ProgramID: openAIReferralConsumer,
		Confirmed: true,
	})
	require.ErrorIs(t, err, client.sendErr)
	require.Len(t, client.emails, 1)
}

type referralAccountAfterFirstRead struct {
	AccountRepository
	firstReadAccount *Account
	currentAccount   *Account
}

func (repository *referralAccountAfterFirstRead) GetByID(context.Context, int64) (*Account, error) {
	if repository.firstReadAccount != nil {
		account := repository.firstReadAccount
		repository.firstReadAccount = nil
		return snapshotOAuthRefreshAccount(account), nil
	}
	return snapshotOAuthRefreshAccount(repository.currentAccount), nil
}

func TestOpenAIReferralQueryUsesPreparedCredentialProgram(t *testing.T) {
	for _, mode := range []string{"off", "device"} {
		t.Run(mode, func(t *testing.T) {
			capacity := 2
			client := &referralClientStub{eligibility: &OpenAIReferralEligibility{
				ShouldShow: true, RemainingSendCapacity: &capacity,
			}}
			quota, repository := referralTestService(t, "plus", client)
			account := repository.accounts[100]
			account.Extra = map[string]any{"codex_fingerprint_mode": mode}
			account.Credentials["access_token"] = "test-token"
			account.Credentials["refresh_token"] = "refresh-owner"
			account.Credentials["chatgpt_user_id"] = "owner"
			account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			latest := snapshotOAuthRefreshAccount(account)
			latest.Credentials["plan_type"] = "team"
			changingRepository := &referralAccountAfterFirstRead{
				AccountRepository: repository,
				firstReadAccount:  snapshotOAuthRefreshAccount(account),
				currentAccount:    latest,
			}
			quota.accountRepo = changingRepository
			quota.tokenProvider = NewOpenAITokenProvider(changingRepository,
				&stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(latest): "test-token"}}, nil)

			eligibility, err := quota.QueryReferralEligibility(context.Background(), account.ID)

			require.NoError(t, err)
			require.Len(t, client.calls, 1)
			require.Equal(t, openAIReferralWorkspace, client.calls[0].ProgramID)
			require.Equal(t, openAIReferralWorkspace, eligibility.ProgramID)
		})
	}
}

func TestOpenAIReferralSendRejectsChangedEligibilityProgram(t *testing.T) {
	capacity := 2
	client := &referralClientStub{eligibility: &OpenAIReferralEligibility{
		ShouldShow: true, RemainingSendCapacity: &capacity,
	}}
	quota, repository := referralTestService(t, "plus", client)
	initial := snapshotOAuthRefreshAccount(repository.accounts[100])
	latest := snapshotOAuthRefreshAccount(initial)
	latest.Credentials["plan_type"] = "team"
	quota.accountRepo = &referralAccountAfterFirstRead{
		AccountRepository: repository,
		firstReadAccount:  initial,
		currentAccount:    latest,
	}

	result, err := quota.SendReferralInvite(context.Background(), initial.ID, OpenAIReferralSendRequest{
		Email:     "friend@example.com",
		ProgramID: openAIReferralConsumer,
		Confirmed: true,
	})

	require.Equal(t, "OPENAI_REFERRAL_PROGRAM_CHANGED", infraerrors.Reason(err))
	require.Nil(t, result)
	require.Len(t, client.calls, 1)
	require.Equal(t, openAIReferralWorkspace, client.calls[0].ProgramID)
	require.Empty(t, client.emails)
}

func TestOpenAIReferralSendKeepsConfirmedProgramAfterEligibility(t *testing.T) {
	for _, mode := range []string{"off", "device"} {
		for _, change := range []struct {
			name           string
			field          string
			value          string
			changesProgram bool
		}{
			{
				name:           "plan changes program",
				field:          "plan_type",
				value:          "team",
				changesProgram: true,
			},
			{
				name:           "account type changes program",
				field:          "account_type",
				value:          "workspace",
				changesProgram: true,
			},
			{
				name:  "plan keeps program",
				field: "plan_type",
				value: "pro",
			},
		} {
			t.Run(mode+"/"+change.name, func(t *testing.T) {
				capacity := 2
				client := &referralClientStub{eligibility: &OpenAIReferralEligibility{
					ShouldShow:            true,
					RemainingSendCapacity: &capacity,
				}}
				quota, repository := referralTestService(t, "plus", client)
				account := repository.accounts[100]
				account.Extra = map[string]any{"codex_fingerprint_mode": mode}
				account.Credentials["access_token"] = "test-token"
				account.Credentials["refresh_token"] = "refresh-owner"
				account.Credentials["chatgpt_user_id"] = "owner"
				account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				client.onQuery = func() { account.Credentials[change.field] = change.value }

				result, err := quota.SendReferralInvite(context.Background(), account.ID, OpenAIReferralSendRequest{
					Email:     "friend@example.com",
					ProgramID: openAIReferralConsumer,
					Confirmed: true,
				})

				if change.changesProgram {
					require.Equal(t, "OPENAI_REFERRAL_PROGRAM_CHANGED", infraerrors.Reason(err))
					require.Nil(t, result)
					require.Len(t, client.calls, 1, "only the existing eligibility call may run")
					require.Empty(t, client.emails)
					return
				}
				require.NoError(t, err)
				require.True(t, result.Sent)
				require.Len(t, client.calls, 2)
				require.Equal(t, []string{"friend@example.com"}, client.emails)
			})
		}
	}
}

func TestOpenAIReferralSendRequiresStableEligibilitySource(t *testing.T) {
	tests := []struct {
		Name             string
		InitialMode      string
		InitialOwner     string
		ChangeAfterQuery string
		ExpectError      bool
	}{
		{
			Name:         "unchanged",
			InitialMode:  "device",
			InitialOwner: "owner-A",
		},
		{
			Name:             "token_rotation",
			InitialMode:      "device",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "token_rotation",
		},
		{
			Name:             "owner_change",
			InitialMode:      "device",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "owner_change",
			ExpectError:      true,
		},
		{
			Name:             "workspace_change",
			InitialMode:      "device",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "workspace_change",
			ExpectError:      true,
		},
		{
			Name:             "proxy_change",
			InitialMode:      "device",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "proxy_change",
			ExpectError:      true,
		},
		{
			Name:             "unknown_owner_rotation",
			InitialMode:      "device",
			ChangeAfterQuery: "token_rotation",
			ExpectError:      true,
		},
		{
			Name:             "device_to_legacy",
			InitialMode:      "device",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "device_to_legacy",
			ExpectError:      true,
		},
		{
			Name:             "legacy_to_device",
			InitialMode:      "off",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "legacy_to_device",
			ExpectError:      true,
		},
		{
			Name:             "both_legacy",
			InitialMode:      "off",
			InitialOwner:     "owner-A",
			ChangeAfterQuery: "owner_change",
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			capacity := 2
			client := &referralClientStub{
				eligibility: &OpenAIReferralEligibility{
					ShouldShow:            true,
					RemainingSendCapacity: &capacity,
				},
			}
			svc, repo := referralTestService(t, "plus", client)
			account := repo.accounts[100]
			account.Extra = map[string]any{"codex_fingerprint_mode": test.InitialMode}
			account.Credentials["access_token"] = "test-token"
			account.Credentials["refresh_token"] = "refresh-A"
			account.Credentials["chatgpt_user_id"] = test.InitialOwner
			account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			client.onQuery = func() {
				switch test.ChangeAfterQuery {
				case "token_rotation":
					account.Credentials["access_token"] = "access-B"
					account.Credentials["refresh_token"] = "refresh-B"
				case "owner_change":
					account.Credentials["chatgpt_user_id"] = "owner-B"
				case "workspace_change":
					account.Credentials["chatgpt_account_id"] = "workspace-B"
				case "proxy_change":
					proxyID := int64(9)
					account.ProxyID = &proxyID
					account.Proxy = &Proxy{
						ID:       proxyID,
						Protocol: "http",
						Host:     "127.0.0.1",
						Port:     8888,
					}
				case "device_to_legacy":
					account.Extra["codex_fingerprint_mode"] = "off"
				case "legacy_to_device":
					account.Extra["codex_fingerprint_mode"] = "device"
				}
			}
			result, err := svc.SendReferralInvite(context.Background(), account.ID, OpenAIReferralSendRequest{
				Email:     "friend@example.com",
				ProgramID: openAIReferralConsumer,
				Confirmed: true,
			})
			if test.ExpectError {
				require.Equal(t, "OPENAI_REFERRAL_SOURCE_CHANGED", infraerrors.Reason(err))
				require.Nil(t, result)
				require.Empty(t, client.emails, "changed credentials must stop before sending")
				return
			}
			require.NoError(t, err)
			require.True(t, result.Sent)
			require.Equal(t, []string{"friend@example.com"}, client.emails)
			require.NotNil(t, result.resultSource)
			if test.InitialMode == "off" {
				require.Nil(t, OpenAIStrictResultSource(result.resultSource))
			}
		})
	}
}
