package service

import (
	"reflect"
	"strconv"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type AccountCredentialsUpdateMode string

var ErrOpenAIPartialCredentialOwnerUnconfirmed = infraerrors.Conflict(
	"OPENAI_PARTIAL_CREDENTIAL_OWNER_UNCONFIRMED",
	"cannot inherit previous authentication during a token replacement without this authorization's matching user, workspace and authentication mode; provide its authorization fields or use reauthorization",
)

const (
	AccountCredentialsAdminEdit            AccountCredentialsUpdateMode = "admin_edit"
	AccountCredentialsConfiguration        AccountCredentialsUpdateMode = "configuration"
	AccountCredentialsOAuthReauthorization AccountCredentialsUpdateMode = "oauth_reauthorization"
)

// Authentication metadata travels with the bearer. Configuration edits retain
// this entire set from the locked row; plan_type has an explicit admin override.
var openAIAuthenticationBindingKeys = []string{
	"access_token", "refresh_token", "id_token",
	"chatgpt_account_id", "chatgpt_user_id", "organization_id",
	"agent_private_key", "agent_runtime_id", "task_id",
}

var openAIAuthenticationCredentialKeys = append([]string{
	"expires_at", "expires_in", "token_type", "scope", "email",
	"client_id", "auth_mode", "openai_auth_mode",
	"workspace_id", "chatgpt_workspace_id", "org_id",
	"chatgpt_account_is_fedramp", "account_type", "plan_type", "subscription_expires_at", "_token_version",
}, openAIAuthenticationBindingKeys...)

// OpenAIOwnerFactExtraKeys names profile and eligibility facts that cannot be
// carried to an unconfirmed replacement authorization.
var OpenAIOwnerFactExtraKeys = []string{
	"email", "name", "privacy_mode",
	"email_address", "chatgpt_account_id", "account_id", "workspace_id", "chatgpt_workspace_id", "organization_id", "org_id",
	openAIReferralSnapshotKey,
}

// Configuration edits retain current quota and compact-probe observations.
// Row quota observations survive authorization changes; compact
// observations retain their existing lifecycle as well.
var openAIAccountObservationExtraKeys = []string{
	"codex_primary_used_percent", "codex_primary_reset_after_seconds", "codex_primary_window_minutes", "codex_primary_reset_at",
	"codex_secondary_used_percent", "codex_secondary_reset_after_seconds", "codex_secondary_window_minutes", "codex_secondary_reset_at",
	"codex_primary_over_secondary_percent", "codex_usage_updated_at",
	"codex_5h_used_percent", "codex_5h_reset_after_seconds", "codex_5h_window_minutes", "codex_5h_reset_at",
	"codex_7d_used_percent", "codex_7d_reset_after_seconds", "codex_7d_window_minutes", "codex_7d_reset_at",
	openaiQuotaCreditsKey, openaiQuotaResetCreditsKey,
	OpenAIAutoResetCreditStateExtraKey,
	"openai_compact_supported", "openai_compact_checked_at", "openai_compact_last_status", "openai_compact_last_error",
}

var accountLocalUsageExtraKeys = []string{
	"quota_used", "quota_daily_used", "quota_daily_start", "quota_weekly_used", "quota_weekly_start",
}

func confirmedSameOpenAIAdminOwner(before, after *Account) bool {
	if !before.IsOpenAIOAuth() || !after.IsOpenAIOAuth() {
		return false
	}
	user := confirmedOpenAIRefreshUser(before)
	workspace := strings.TrimSpace(before.GetChatGPTAccountID())
	if user == "" || workspace == "" {
		return false
	}
	if user != confirmedOpenAIRefreshUser(after) || workspace != strings.TrimSpace(after.GetChatGPTAccountID()) {
		return false
	}
	return before.IsOpenAIPersonalAccessToken() == after.IsOpenAIPersonalAccessToken() &&
		before.IsOpenAIAgentIdentity() == after.IsOpenAIAgentIdentity()
}

// OpenAIOwnerFactsInvalidated checks the actual input before callers merge in
// omitted old fields. A replacement bearer with unknown ownership cannot use
// inherited workspace/user metadata as evidence of the same owner.
func OpenAIOwnerFactsInvalidated(before, after *Account, incoming map[string]any) bool {
	if !before.IsOpenAIOAuth() {
		return false
	}
	if !after.IsOpenAIOAuth() {
		return true
	}
	authenticationChanged := !matchOpenAIResultTuple(before, after)
	for _, key := range []string{"agent_private_key", "agent_runtime_id"} {
		if !reflect.DeepEqual(before.Credentials[key], after.Credentials[key]) {
			authenticationChanged = true
		}
	}
	if authenticationChanged {
		if !confirmedSameOpenAIAdminOwner(before, after) {
			return true
		}
		for _, key := range []string{"access_token", "refresh_token", "id_token", "agent_private_key", "agent_runtime_id"} {
			value, supplied := incoming[key]
			if supplied && !reflect.DeepEqual(before.Credentials[key], value) {
				inputAccount := &Account{Platform: after.Platform, Type: after.Type, Credentials: incoming}
				return !confirmedSameOpenAIAdminOwner(before, inputAccount)
			}
		}
	}
	return before.IsOpenAIPersonalAccessToken() != after.IsOpenAIPersonalAccessToken() ||
		before.IsOpenAIAgentIdentity() != after.IsOpenAIAgentIdentity()
}

func DiscardOpenAIOwnerFacts(extra map[string]any) {
	for _, key := range OpenAIOwnerFactExtraKeys {
		delete(extra, key)
	}
}

// ValidateOpenAIPartialCredentialReplacement applies the partial-replacement
// policy to the actual locked-row merge. Only newly supplied token values can
// trigger it. Retaining old access or identity material then requires the raw
// input itself to confirm the same user, selected workspace and auth mode.
func ValidateOpenAIPartialCredentialReplacement(current, replacement *Account, incoming map[string]any) error {
	if current.IsCredentialShadow() || replacement.IsCredentialShadow() {
		return nil
	}
	currentBearer := current.IsOpenAIOAuth() && !current.IsOpenAIAgentIdentity() && current.GetOpenAIAccessToken() != ""
	replacementBearer := replacement.IsOpenAIOAuth() && !replacement.IsOpenAIAgentIdentity() && replacement.GetOpenAIAccessToken() != ""
	if !currentBearer && !replacementBearer {
		return nil
	}
	inputAccount := &Account{Platform: replacement.Platform, Type: replacement.Type, Credentials: incoming}
	replacedToken := false
	for _, key := range []string{"access_token", "refresh_token", "id_token"} {
		value := inputAccount.GetCredential(key)
		if strings.TrimSpace(value) != "" && value != current.GetCredential(key) {
			replacedToken = true
			break
		}
	}
	if !replacedToken {
		return nil
	}
	inheritsAuthentication := false
	for _, key := range openAIAuthenticationBindingKeys {
		if _, supplied := incoming[key]; supplied {
			continue
		}
		switch key {
		case "agent_private_key", "agent_runtime_id", "task_id":
			if !current.IsOpenAIAgentIdentity() && !replacement.IsOpenAIAgentIdentity() {
				continue
			}
		}
		oldValue := current.GetCredential(key)
		if strings.TrimSpace(oldValue) == "" || oldValue != replacement.GetCredential(key) {
			continue
		}
		inheritsAuthentication = true
		break
	}
	// Mode aliases are an OR for PAT. An explicitly sufficient raw mode does
	// not depend on a redundant old label; an inherited mode that changes the
	// effective authentication still belongs to the previous authorization.
	if inputAccount.IsOpenAIPersonalAccessToken() != replacement.IsOpenAIPersonalAccessToken() ||
		inputAccount.IsOpenAIAgentIdentity() != replacement.IsOpenAIAgentIdentity() {
		inheritsAuthentication = true
	}
	if _, supplied := incoming["chatgpt_account_is_fedramp"]; !supplied && replacement.IsChatGPTAccountFedRAMP() {
		inheritsAuthentication = true
	}
	if _, supplied := incoming["client_id"]; !supplied && !replacement.IsOpenAIPersonalAccessToken() &&
		strings.TrimSpace(replacement.GetOpenAIRefreshToken()) != "" {
		clientID := strings.TrimSpace(replacement.GetCredential("client_id"))
		if clientID != "" && clientID != openai.ClientID {
			inheritsAuthentication = true
		}
	}
	if !inheritsAuthentication || confirmedSameOpenAIAdminOwner(current, inputAccount) {
		return nil
	}
	return ErrOpenAIPartialCredentialOwnerUnconfirmed.WithMetadata(map[string]string{"account_id": strconv.FormatInt(current.ID, 10)})
}

func mergeAdminAccountCredentials(current *Account, input *UpdateAccountInput) map[string]any {
	if input.codexImport {
		credentials := mergeMap(current.Credentials, input.Credentials)
		incoming := &Account{Credentials: input.Credentials}
		if strings.TrimSpace(incoming.GetCredential("refresh_token")) == "" {
			if strings.TrimSpace(current.GetCredential("refresh_token")) == "" {
				delete(credentials, "refresh_token")
				delete(credentials, "client_id")
			} else {
				credentials["refresh_token"] = current.Credentials["refresh_token"]
				if clientID, exists := current.Credentials["client_id"]; exists {
					credentials["client_id"] = clientID
				}
			}
		}
		return SanitizeStoredCredentials(current.Platform, credentials)
	}
	if input.CredentialsUpdateMode == AccountCredentialsOAuthReauthorization {
		if current.Platform != PlatformOpenAI {
			return SanitizeStoredCredentials(current.Platform, MergeCredentials(current.Credentials, shallowCopyMap(input.Credentials)))
		}
		return MergeOpenAIAuthorizationCredentials(current, input.Type, input.Credentials)
	}
	if input.Credentials == nil {
		return shallowCopyMap(current.Credentials)
	}
	if len(input.Credentials) == 0 && input.CredentialsUpdateMode != AccountCredentialsConfiguration {
		return shallowCopyMap(current.Credentials)
	}
	credentials := MergePreservingSensitiveCreds(current.Credentials, input.Credentials)
	if input.CredentialsUpdateMode == AccountCredentialsConfiguration {
		for _, key := range openAIAuthenticationCredentialKeys {
			delete(credentials, key)
			if value, exists := current.Credentials[key]; exists {
				credentials[key] = value
			}
		}
		if plan, supplied := input.Credentials["plan_type"]; supplied {
			delete(credentials, "plan_type")
			if plan != nil {
				credentials["plan_type"] = plan
			}
		}
	}
	return SanitizeStoredCredentials(current.Platform, credentials)
}

// MergeOpenAIAuthorizationCredentials keeps local settings while replacing
// authentication. Only independently confirmed same-owner input can inherit
// omitted authentication fields from the previous authorization.
func MergeOpenAIAuthorizationCredentials(current *Account, nextType string, incoming map[string]any) map[string]any {
	incomingAccount := &Account{Platform: PlatformOpenAI, Type: nextType, Credentials: incoming}
	credentials := shallowCopyMap(current.Credentials)
	if !confirmedSameOpenAIAdminOwner(current, incomingAccount) {
		for _, key := range openAIAuthenticationCredentialKeys {
			delete(credentials, key)
		}
	}
	credentials = MergeCredentials(credentials, shallowCopyMap(incoming))
	// This remains the existing timestamp cache hint, not a new generation scheme.
	if version, exists := current.Credentials["_token_version"]; exists {
		credentials["_token_version"] = version
	}
	return SanitizeStoredCredentials(PlatformOpenAI, credentials)
}

// Neither ordinary account edits nor CRS input supplies these fields. Status
// and schedulable are handled separately because CRS explicitly supplies both.
func preserveAccountRuntimeAndParent(current, edited *Account) {
	edited.ErrorMessage = current.ErrorMessage
	edited.LastUsedAt = current.LastUsedAt
	edited.RateLimitedAt = current.RateLimitedAt
	edited.RateLimitResetAt = current.RateLimitResetAt
	edited.OverloadUntil = current.OverloadUntil
	edited.TempUnschedulableUntil = current.TempUnschedulableUntil
	edited.TempUnschedulableReason = current.TempUnschedulableReason
	edited.SessionWindowStart = current.SessionWindowStart
	edited.SessionWindowEnd = current.SessionWindowEnd
	edited.SessionWindowStatus = current.SessionWindowStatus
	edited.ParentAccountID = current.ParentAccountID
	edited.QuotaDimension = current.QuotaDimension
	edited.ProxyFallbackOriginID = current.ProxyFallbackOriginID
}

// ApplyOpenAIReauthorizationExtra merges only this authorization's fresh
// profile/privacy results after old-owner facts have been invalidated.
func ApplyOpenAIReauthorizationExtra(account *Account, input *UpdateAccountInput) {
	if input == nil || input.CredentialsUpdateMode != AccountCredentialsOAuthReauthorization {
		return
	}
	if account.Extra == nil {
		account.Extra = make(map[string]any)
	}
	for key, value := range input.OAuthExtra {
		account.Extra[key] = value
	}
	delete(account.Extra, "antigravity_quota_scopes")
	delete(account.Extra, modelRateLimitsKey)
	if account.Platform == PlatformGrok {
		account.Extra["grok_needs_reauth"] = false
		account.Extra["grok_needs_reauth_reason"] = ""
		account.Extra["grok_needs_reauth_at"] = ""
	}
	account.Extra = prepareCodexFingerprintExtraForUpdate(account, account.Extra)
}

func HasOpenAIOwnerCredentialInput(credentials map[string]any) bool {
	for _, key := range []string{
		"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id", "organization_id",
		"auth_mode", "openai_auth_mode", "agent_private_key", "agent_runtime_id",
	} {
		if _, supplied := credentials[key]; supplied {
			return true
		}
	}
	return false
}

func ValidateAccountCredentialsUpdateMode(account *Account, mode AccountCredentialsUpdateMode) error {
	if mode == AccountCredentialsConfiguration && !account.IsOpenAIOAuth() {
		return infraerrors.BadRequest("INVALID_CREDENTIALS_UPDATE_MODE", "configuration credential edits require an OpenAI OAuth account")
	}
	if mode == AccountCredentialsOAuthReauthorization && !account.IsOAuth() {
		return infraerrors.BadRequest("NOT_OAUTH", "cannot apply oauth credentials to non-OAuth account")
	}
	if mode == "" || mode == AccountCredentialsAdminEdit || mode == AccountCredentialsConfiguration || mode == AccountCredentialsOAuthReauthorization {
		return nil
	}
	return infraerrors.BadRequest("INVALID_CREDENTIALS_UPDATE_MODE", "unsupported credentials update mode")
}
