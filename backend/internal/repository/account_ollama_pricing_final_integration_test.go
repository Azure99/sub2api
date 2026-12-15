//go:build integration

package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type beforeOllamaFinalWriteRepository struct {
	*accountRepository
	beforeUpdate func() error
	beforeBulk   func() error
	beforeExtra  func() error
}

func (r *beforeOllamaFinalWriteRepository) UpdateExtra(ctx context.Context, id int64, updates map[string]any) error {
	if err := r.beforeExtra(); err != nil {
		return err
	}
	return r.accountRepository.UpdateExtra(ctx, id, updates)
}

func (r *beforeOllamaFinalWriteRepository) UpdateWithAccountBillingSettings(ctx context.Context, account *service.Account, settings service.AccountBillingSettingsUpdate) error {
	if err := r.beforeUpdate(); err != nil {
		return err
	}
	return r.accountRepository.UpdateWithAccountBillingSettings(ctx, account, settings)
}

func (r *beforeOllamaFinalWriteRepository) BulkUpdate(ctx context.Context, ids []int64, updates service.AccountBulkUpdate) (int64, error) {
	if err := r.beforeBulk(); err != nil {
		return 0, err
	}
	return r.accountRepository.BulkUpdate(ctx, ids, updates)
}

func createOllamaPricingAccount(t *testing.T, repo *accountRepository, mapping map[string]any, allowed []any) *service.Account {
	t.Helper()
	account := &service.Account{
		Name:        "ollama-final-pricing",
		Platform:    service.PlatformOllamaCloud,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"api_key":       "synthetic-ollama-key",
			"model_mapping": mapping,
		},
		Extra: map[string]any{service.OllamaCloudAllowedModelsExtraKey: allowed},
	}
	require.NoError(t, repo.Create(context.Background(), account))
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	return account
}

func TestOllamaFinalPricingChecksLatestFallbackForSingleAndBulk(t *testing.T) {
	const pricedModel = "gpt-oss:120b"
	const unpricedModel = "synthetic-unpriced-ollama-model"
	billing := service.NewBillingService(nil, nil)
	_, err := billing.GetModelPricing(pricedModel)
	require.NoError(t, err)
	_, err = billing.GetModelPricing(unpricedModel)
	require.Error(t, err)
	for _, operation := range []string{"single", "bulk"} {
		for _, fallback := range []string{unpricedModel, ""} {
			t.Run(operation+"/fallback="+fallback, func(t *testing.T) {
				ctx := context.Background()
				client := testEntClient(t)
				repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
				account := createOllamaPricingAccount(t, repo, map[string]any{"client-model": pricedModel}, []any{pricedModel})
				baseAdmin := newAdminAccountWriteTestServiceWithBilling(repo, client, billing)
				updateFallback := func() error {
					allowed := []any{}
					if fallback != "" {
						allowed = append(allowed, fallback)
					}
					_, err := baseAdmin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
						Extra: map[string]any{service.OllamaCloudAllowedModelsExtraKey: allowed},
					})
					return err
				}
				interleaved := &beforeOllamaFinalWriteRepository{
					accountRepository: repo,
					beforeUpdate:      updateFallback,
					beforeBulk:        updateFallback,
				}
				admin := newAdminAccountWriteTestServiceWithBilling(interleaved, client, billing)
				var updateErr error
				switch operation {
				case "single":
					_, updateErr = admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
						Credentials: map[string]any{
							"api_key":       "synthetic-ollama-key",
							"model_mapping": map[string]any{},
						},
					})
				case "bulk":
					_, updateErr = admin.BulkUpdateAccounts(ctx, &service.BulkUpdateAccountsInput{
						AccountIDs:  []int64{account.ID},
						Credentials: map[string]any{"model_mapping": map[string]any{}},
					})
				}
				require.ErrorContains(t, updateErr, "MODEL_PRICING_MISSING")
				stored, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, pricedModel, stored.GetModelMapping()["client-model"])
			})
		}
	}
}

func TestOllamaLegacyNotesRemainEditableWithoutModelPricing(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := createOllamaPricingAccount(t, repo, nil, nil)
	admin := newAdminAccountWriteTestServiceWithBilling(repo, client, service.NewBillingService(nil, nil))
	notes := "maintenance only"
	updated, err := admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{Notes: &notes})
	require.NoError(t, err)
	require.Equal(t, &notes, updated.Notes)
}

func TestOllamaAllowedModelsWriteSerializesMappingRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	const pricedModel = "gpt-oss:120b"
	account := createOllamaPricingAccount(t, repo, map[string]any{"client-model": pricedModel}, []any{pricedModel})
	ready := make(chan struct{})
	resume := make(chan struct{})
	interleaved := &beforeOllamaFinalWriteRepository{
		accountRepository: repo,
		beforeExtra: func() error {
			close(ready)
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	billing := service.NewBillingService(nil, nil)
	admin := newAdminAccountWriteTestServiceWithBilling(interleaved, client, billing)
	extraWritten := make(chan error, 1)
	go func() {
		extraWritten <- admin.UpdateAccountExtra(ctx, account.ID, map[string]any{
			service.OllamaCloudAllowedModelsExtraKey: []any{"synthetic-unpriced-ollama-model"},
		})
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	mappingRemoved := make(chan error, 1)
	go func() {
		_, err := newAdminAccountWriteTestServiceWithBilling(repo, client, billing).UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			Credentials: map[string]any{
				"api_key":       "synthetic-ollama-key",
				"model_mapping": map[string]any{},
			},
		})
		mappingRemoved <- err
	}()
	finished, mappingErr := waitForAccountWriteToBlockOrComplete(t, mappingRemoved)
	close(resume)
	require.NoError(t, <-extraWritten)
	if !finished {
		mappingErr = <-mappingRemoved
	}
	require.ErrorContains(t, mappingErr, "MODEL_PRICING_MISSING")
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, pricedModel, stored.GetModelMapping()["client-model"])
}

type pausedSchedulingReadRepository struct {
	*accountRepository
	pauseOnce  sync.Once
	readReady  chan struct{}
	resumeRead chan struct{}
}

func (r *pausedSchedulingReadRepository) GetByID(ctx context.Context, id int64) (*service.Account, error) {
	account, err := r.accountRepository.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	var pauseErr error
	r.pauseOnce.Do(func() {
		close(r.readReady)
		select {
		case <-r.resumeRead:
		case <-ctx.Done():
			pauseErr = ctx.Err()
		}
	})
	if pauseErr != nil {
		return nil, pauseErr
	}
	return account, nil
}

func TestOllamaEnableSerializesAConcurrentDisable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := createOllamaPricingAccount(t, repo, nil, nil)
	paused := &pausedSchedulingReadRepository{
		accountRepository: repo,
		readReady:         make(chan struct{}),
		resumeRead:        make(chan struct{}),
	}
	billing := service.NewBillingService(nil, nil)
	enabled := make(chan error, 1)
	go func() {
		_, err := newAdminAccountWriteTestServiceWithBilling(paused, client, billing).SetAccountSchedulable(ctx, account.ID, true)
		enabled <- err
	}()
	select {
	case <-paused.readReady:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	disabled := make(chan error, 1)
	go func() {
		_, err := newAdminAccountWriteTestServiceWithBilling(repo, client, billing).SetAccountSchedulable(ctx, account.ID, false)
		disabled <- err
	}()
	finished, disableErr := waitForAccountWriteToBlockOrComplete(t, disabled)
	close(paused.resumeRead)
	require.NoError(t, <-enabled)
	if !finished {
		disableErr = <-disabled
	}
	require.NoError(t, disableErr)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.False(t, stored.Schedulable)
	_, err = newAdminAccountWriteTestServiceWithBilling(repo, client, billing).SetAccountSchedulable(ctx, account.ID, true)
	require.ErrorContains(t, err, "MODEL_PRICING_MISSING")
}
