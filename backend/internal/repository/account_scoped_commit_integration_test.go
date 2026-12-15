//go:build integration

package repository

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func scopedAccountCommitContext() context.Context {
	return adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{
		Policy: adminaccess.Policy{Rules: []adminaccess.Rule{{
			Permissions: []string{
				"accounts.create", "accounts.credentials", "accounts.update", "accounts.schedule",
				"accounts.network", "accounts.delete", "accounts.recover", "accounts.refresh", "accounts.status",
			},
			IncludeUngrouped: true,
			AccountTypes:     []string{service.AccountTypeAPIKey, service.AccountTypeOAuth},
			Platforms:        []string{service.PlatformOpenAI},
		}}},
	})
}
