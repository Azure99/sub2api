//go:build unit

package service

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type teamLinkedRefreshLearningRepo struct {
	*deviceRefreshRepo
	OpenAIResultRepository
	teamWrites     map[int64]string
	teamWriteDelay time.Duration
}

func (r *teamLinkedRefreshLearningRepo) ListByPlatform(ctx context.Context, platform string) ([]Account, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var accounts []Account
	for _, account := range r.accountsByID {
		if account.Platform == platform && account.Status == StatusActive {
			accounts = append(accounts, *snapshotOAuthRefreshAccount(account))
		}
	}
	return accounts, nil
}

func (r *teamLinkedRefreshLearningRepo) SetOpenAITeamLinkedError(ctx context.Context, id int64, workspace, reason string) (bool, error) {
	if r.teamWriteDelay > 0 {
		timer := time.NewTimer(r.teamWriteDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
		}
	}
	current := r.accountsByID[id]
	if current.Platform != PlatformOpenAI || current.IsShadow() || strings.TrimSpace(current.GetChatGPTAccountID()) != workspace {
		return false, nil
	}
	r.teamWrites[id] = workspace
	current.Status = StatusError
	current.Schedulable = false
	current.ErrorMessage = reason
	return true, nil
}

func (r *teamLinkedRefreshLearningRepo) SetOpenAIResultError(ctx context.Context, source *OpenAIResultSource, reason string, ownerFact bool) (OpenAIResultWrite, error) {
	if err := ctx.Err(); err != nil {
		return OpenAIResultWrite{}, err
	}
	selected := r.accountsByID[source.Selected.ID]
	credential := r.accountsByID[source.Credential.ID]
	matched := MatchOpenAIResultSource(source, selected, credential, ownerFact)
	if matched {
		selected.Status = StatusError
		selected.Schedulable = false
		selected.ErrorMessage = reason
	}
	return OpenAIResultWrite{Matched: matched}, nil
}

func TestTeamLinkedErrorForwardUsesActualWorkspace(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		missing        string
		shadow         bool
		teamWriteDelay time.Duration
	}{
		{name: "direct_learned_workspace", missing: "workspace"},
		{name: "direct_known_workspace", missing: "none"},
		{name: "shadow_without_local_workspace", missing: "none", shadow: true},
		{name: "slow_team_fanout_keeps_trigger_budget", missing: "none", teamWriteDelay: 5200 * time.Millisecond},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway, _, received := newDeviceHeaderSocketGateway(t, encodingHTTP(http.StatusPaymentRequired, teamLinkedDeactivatedBody))
			parent, base := deviceLearningProvider(t, gateway, scenario.missing)
			parent.Schedulable = true
			base.accountsByID[parent.ID].Schedulable = true
			repo := &teamLinkedRefreshLearningRepo{deviceRefreshRepo: base, teamWrites: map[int64]string{}, teamWriteDelay: scenario.teamWriteDelay}
			gateway.accountRepo = repo
			limits := NewRateLimitService(repo, nil, gateway.cfg, nil, nil)
			limits.SetAccountRuntimeBlocker(gateway)
			gateway.rateLimitService = limits
			sibling := deviceRefreshAccount()
			sibling.ID = parent.ID + 1
			sibling.Schedulable = true
			otherWorkspace := snapshotOAuthRefreshAccount(sibling)
			otherWorkspace.ID++
			otherWorkspace.Credentials["chatgpt_account_id"] = "workspace-B"
			repo.accountsByID[sibling.ID] = snapshotOAuthRefreshAccount(sibling)
			repo.accountsByID[otherWorkspace.ID] = snapshotOAuthRefreshAccount(otherWorkspace)
			selected := parent
			if scenario.shadow {
				selected = snapshotOAuthRefreshAccount(parent)
				selected.ID += 3
				selected.ParentAccountID = &parent.ID
				selected.Credentials = nil
				repo.accountsByID[selected.ID] = snapshotOAuthRefreshAccount(selected)
			}
			c, _ := newTurnStateTestContext(t, 7, "team-refresh-learning")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			_, err := gateway.Forward(context.Background(), c, selected, []byte(`{"model":"gpt-6-sol","stream":false,"input":"hello"}`))

			require.Error(t, err)
			wire := receiveDeviceHeaderRequest(t, received)
			require.Equal(t, "owner-A", wire.headers.Get("ChatGPT-Account-ID"))
			require.Equal(t, "Bearer learned-at", wire.headers.Get("Authorization"))
			require.Equal(t, StatusError, repo.accountsByID[selected.ID].Status)
			if scenario.shadow {
				require.Empty(t, repo.teamWrites, "a shadow without a local workspace retains its existing no-fanout boundary")
				require.Equal(t, StatusActive, repo.accountsByID[sibling.ID].Status)
			} else {
				require.Equal(t, map[int64]string{sibling.ID: "owner-A"}, repo.teamWrites)
				require.Equal(t, StatusError, repo.accountsByID[sibling.ID].Status)
				require.False(t, repo.accountsByID[sibling.ID].Schedulable)
				require.Contains(t, repo.accountsByID[sibling.ID].ErrorMessage, "team-linked error")
			}
			require.Equal(t, !scenario.shadow, gateway.isOpenAIResultRuntimeBlocked(&OpenAIResultSource{Selected: sibling, Credential: sibling}, sibling))
			require.Equal(t, StatusActive, repo.accountsByID[otherWorkspace.ID].Status)
			require.True(t, repo.accountsByID[otherWorkspace.ID].Schedulable)
			require.Empty(t, repo.accountsByID[otherWorkspace.ID].ErrorMessage)
			require.False(t, gateway.isOpenAIResultRuntimeBlocked(&OpenAIResultSource{Selected: otherWorkspace, Credential: otherWorkspace}, otherWorkspace))
		})
	}
}
