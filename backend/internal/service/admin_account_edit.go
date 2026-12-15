package service

import (
	"errors"
	"net/http"
	"reflect"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// MergeAdminAccountEditWithCurrent rebuilds the edit from the original request
// and the row locked by the repository, then validates credential inheritance.
func MergeAdminAccountEditWithCurrent(current, edited *Account, input *UpdateAccountInput) error {
	groupIDs := edited.GroupIDs
	if _, err := prepareAdminAccountEdit(current, edited, input); err != nil {
		return err
	}
	edited.GroupIDs = groupIDs
	if input.CredentialsUpdateMode == AccountCredentialsAdminEdit || input.codexImport {
		if err := ValidateOpenAIPartialCredentialReplacement(current, edited, input.Credentials); err != nil {
			return err
		}
	}
	if input.CredentialsUpdateMode == AccountCredentialsOAuthReauthorization {
		edited.Status = StatusActive
		edited.ErrorMessage = ""
		edited.RateLimitedAt = nil
		edited.RateLimitResetAt = nil
		edited.OverloadUntil = nil
		edited.TempUnschedulableUntil = nil
		edited.TempUnschedulableReason = ""
	}
	return nil
}

func copyAdminAccountJSONMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	copied := make(map[string]any, len(values))
	for key, value := range values {
		copied[key] = copyAdminAccountJSONValue(value)
	}
	return copied
}

func copyAdminAccountJSONValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return copyAdminAccountJSONMap(value)
	case []any:
		copied := make([]any, len(value))
		for index, item := range value {
			copied[index] = copyAdminAccountJSONValue(item)
		}
		return copied
	default:
		return value
	}
}

// prepareAdminAccountEdit applies request fields and normalizes their final
// values. Preview and locked persistence use the same rules on independent maps.
func prepareAdminAccountEdit(current, account *Account, rawInput *UpdateAccountInput) (AccountBillingSettingsUpdate, error) {
	if err := ValidateAccountCredentialsUpdateMode(current, rawInput.CredentialsUpdateMode); err != nil {
		return AccountBillingSettingsUpdate{}, err
	}
	if rawInput.CredentialsUpdateMode == AccountCredentialsConfiguration && rawInput.Type != "" && rawInput.Type != current.Type {
		return AccountBillingSettingsUpdate{}, infraerrors.BadRequest("INVALID_CREDENTIALS_UPDATE_MODE", "configuration credential edits cannot change account type")
	}
	inputCopy := *rawInput
	input := &inputCopy
	var err error
	input.Credentials = copyAdminAccountJSONMap(rawInput.Credentials)
	input.Extra = copyAdminAccountJSONMap(rawInput.Extra)
	if input.codexImport && input.Extra != nil {
		input.Extra = mergeMap(copyAdminAccountJSONMap(current.Extra), input.Extra)
	}
	*account = *current
	account.Credentials = copyAdminAccountJSONMap(current.Credentials)
	account.Extra = copyAdminAccountJSONMap(current.Extra)
	if account.Platform == PlatformTypeSafe && input.Type != "" && input.Type != AccountTypeAPIKey {
		return AccountBillingSettingsUpdate{}, errors.New("typesafe accounts only support apikey credentials")
	}
	if account.Platform == PlatformOllamaCloud && input.Type != "" && input.Type != AccountTypeAPIKey {
		return AccountBillingSettingsUpdate{}, errors.New("ollama_cloud accounts only support apikey credentials")
	}
	var normalizedExtra map[string]any
	if input.Extra != nil {
		normalizedExtra, err = normalizeOpenAILongContextBillingUpdateExtra(account, input)
		if err != nil {
			return AccountBillingSettingsUpdate{}, err
		}
		normalizedExtra, err = normalizeGrokMediaEligibilityUpdateExtra(account, input, normalizedExtra)
		if err != nil {
			return AccountBillingSettingsUpdate{}, err
		}
		effectiveType := account.Type
		if input.Type != "" {
			effectiveType = input.Type
		}
		normalizedExtra, err = normalizeOpenAIIgnoreDefaultServiceTierDowngradeExtra(account.Platform, effectiveType, normalizedExtra)
		if err != nil {
			return AccountBillingSettingsUpdate{}, err
		}
		normalizedExtra, err = normalizeOpenAIAutoResetCreditExtra(account.Platform, effectiveType, account.IsShadow(), normalizedExtra)
		if err != nil {
			return AccountBillingSettingsUpdate{}, err
		}
		if err := ValidateUpstreamRequestIDHeaderExtra(normalizedExtra); err != nil {
			return AccountBillingSettingsUpdate{}, err
		}
	}
	previousTierEndpoint := account.GetCredential("base_url")
	previousProbeIdentity := upstreamBillingProbeIdentity(account)
	previousOllamaUsageIdentity := ollamaCloudUsageIdentity(account)
	previousOpenCodeUsageIdentity := openCodeGoUsageIdentity(account)
	// 安全/身份不变量(影子账号):通用更新路径被 edit/re-auth/refresh/batch 共用,
	// 必须在此守住,否则仅在创建时的保证可被这些路径绕过。
	if account.IsCredentialShadow() {
		// 影子绝不持有凭据(凭据只在母账号)——外审 F5。
		if !isAllowedSparkShadowCredentialsUpdate(input.Credentials) {
			return AccountBillingSettingsUpdate{}, infraerrors.Newf(http.StatusBadRequest, "SPARK_SHADOW_NO_CREDENTIALS",
				"spark shadow accounts do not hold auth credentials; only model mapping can be configured on the shadow account")
		}
		// 影子 type 不可变——很多上游逻辑按 account.Type 分支(OAuth transform / ChatGPT
		// header 注入 / WS OAuth 决策),改成 apikey 会让 spark 影子被选中后按错误协议转发(外审 G7)。
		if input.Type != "" && input.Type != account.Type {
			return AccountBillingSettingsUpdate{}, infraerrors.Newf(http.StatusBadRequest, "SPARK_SHADOW_IMMUTABLE_TYPE",
				"spark shadow account type cannot be changed; it must remain an OpenAI OAuth shadow")
		}
	}
	wasOveragesEnabled := account.IsOveragesEnabled()

	if input.Name != "" {
		account.Name = input.Name
	}
	if input.Type != "" {
		account.Type = input.Type
	}
	if input.Notes != nil {
		account.Notes = normalizeAccountNotes(input.Notes)
	}
	if account.IsCredentialShadow() {
		if input.Credentials != nil {
			account.Credentials = sanitizeSparkShadowCredentials(input.Credentials)
		}
	} else {
		account.Credentials = mergeAdminAccountCredentials(account, input)
	}
	if err := NormalizeHeaderOverrideCredentials(account.Credentials); err != nil {
		return AccountBillingSettingsUpdate{}, err
	}
	if err := NormalizeProtocolRulesCredentials(account.Credentials); err != nil {
		return AccountBillingSettingsUpdate{}, err
	}
	// 放在 credentials 分支之外：只改账号类型（不带 credentials）的更新同样要拦，
	// 否则 api_key 账号改成 OAuth 后会把带变量的覆写值留在 OAuth 账号上。
	if err := ValidateHeaderOverrideVariableUsage(account.Type, account.Credentials); err != nil {
		return AccountBillingSettingsUpdate{}, err
	}
	// Extra 使用 map：需要区分“未提供(nil)”与“显式清空({})”。
	// 关闭配额限制时前端会删除 quota_* 键并提交 extra:{}，此时也必须落库。
	requestedProbeEnabledUpdate := input.ProbeEnabled
	requestedRateSyncEnabledUpdate := input.RateSyncEnabled
	groupSyncUpdate := input.GroupSyncEnabled
	if input.Extra != nil {
		requestedProbeEnabled, hasRequestedProbeEnabled := normalizedExtra[UpstreamBillingProbeEnabledExtraKey]
		if hasRequestedProbeEnabled {
			enabled, ok := requestedProbeEnabled.(bool)
			if !ok {
				return AccountBillingSettingsUpdate{}, infraerrors.BadRequest("INVALID_UPSTREAM_BILLING_PROBE_ENABLED", "upstream_billing_probe_enabled must be a boolean")
			}
			if requestedProbeEnabledUpdate != nil && *requestedProbeEnabledUpdate != enabled {
				return AccountBillingSettingsUpdate{}, infraerrors.BadRequest("CONFLICTING_UPSTREAM_BILLING_PROBE_ENABLED", "conflicting upstream_billing_probe_enabled values")
			}
			requestedProbeEnabledUpdate = &enabled
		}
		delete(normalizedExtra, UpstreamBillingProbeEnabledExtraKey)
		delete(normalizedExtra, UpstreamBillingRateSyncEnabledExtraKey)
		delete(normalizedExtra, UpstreamBillingGroupSyncEnabledExtraKey)
		delete(normalizedExtra, UpstreamBillingProbeExtraKey)
		delete(normalizedExtra, OllamaCloudUsageSessionExtraKey)
		delete(normalizedExtra, OllamaCloudUsageAutoRefreshExtraKey)
		delete(normalizedExtra, OllamaCloudUsageSnapshotExtraKey)
		delete(normalizedExtra, OpenCodeGoUsageAutoRefreshExtraKey)
		delete(normalizedExtra, OpenCodeGoUsageSnapshotExtraKey)
		// 目录观察和能力 metadata 只由同步写入。表单里的旧值或注入值不能进入本次更新。
		delete(normalizedExtra, grokObservedModelsExtraKey)
		delete(normalizedExtra, UpstreamModelMetadataExtraKey)
		// 保留配额用量和专用服务受管字段，防止普通账号编辑意外覆盖。
		for _, key := range accountLocalUsageExtraKeys {
			delete(normalizedExtra, key)
			if value, exists := account.Extra[key]; exists {
				normalizedExtra[key] = value
			}
		}
		for _, key := range []string{
			grokBillingExtraKey,
			grokObservedModelsExtraKey,
			UpstreamModelMetadataExtraKey,
			UpstreamBillingProbeEnabledExtraKey,
			UpstreamBillingRateSyncEnabledExtraKey,
			UpstreamBillingGroupSyncEnabledExtraKey,
			UpstreamBillingProbeExtraKey,
			OllamaCloudUsageSessionExtraKey,
			OllamaCloudUsageAutoRefreshExtraKey,
			OllamaCloudUsageSnapshotExtraKey,
			OpenAIAutoResetCreditStateExtraKey,
			OpenCodeGoUsageAutoRefreshExtraKey,
			OpenCodeGoUsageSnapshotExtraKey,
		} {
			if v, ok := account.Extra[key]; ok {
				normalizedExtra[key] = v
			}
		}
		if current.IsOpenAIOAuth() && (input.CredentialsUpdateMode == AccountCredentialsConfiguration || input.CredentialsUpdateMode == AccountCredentialsOAuthReauthorization) {
			managedKeys := append([]string{modelRateLimitsKey}, OpenAIOwnerFactExtraKeys...)
			managedKeys = append(managedKeys, openAIAccountObservationExtraKeys...)
			for _, key := range managedKeys {
				delete(normalizedExtra, key)
				if value, exists := current.Extra[key]; exists {
					normalizedExtra[key] = value
				}
			}
		}
		normalizedExtra = prepareCodexFingerprintExtraForUpdate(account, normalizedExtra)
		account.Extra = normalizedExtra
		if account.Platform == PlatformAntigravity && wasOveragesEnabled && !account.IsOveragesEnabled() {
			delete(account.Extra, "antigravity_credits_overages") // 清理旧版 overages 运行态
			// 清除 AICredits 限流 key
			if rawLimits, ok := account.Extra[modelRateLimitsKey].(map[string]any); ok {
				delete(rawLimits, creditsExhaustedKey)
			}
		}
		if account.Platform == PlatformAntigravity && !wasOveragesEnabled && account.IsOveragesEnabled() {
			delete(account.Extra, modelRateLimitsKey)
			delete(account.Extra, "antigravity_credits_overages") // 清理旧版 overages 运行态
		}
		// 校验并预计算固定时间重置的下次重置时间
		if err := ValidateQuotaResetConfig(account.Extra); err != nil {
			return AccountBillingSettingsUpdate{}, err
		}
		ComputeQuotaResetAt(account.Extra)
		NormalizeFixedQuotaWindows(account.Extra)
	}
	if input.Extra == nil {
		account.Extra = prepareCodexFingerprintExtraForUpdate(account, account.Extra)
	}
	if groupSyncUpdate != nil && *groupSyncUpdate {
		if requestedProbeEnabledUpdate != nil && !*requestedProbeEnabledUpdate {
			return AccountBillingSettingsUpdate{}, ErrUpstreamBillingGroupSyncRequiresProbe
		}
		requestedProbeEnabledUpdate = groupSyncUpdate
	}
	if requestedRateSyncEnabledUpdate != nil && *requestedRateSyncEnabledUpdate {
		if requestedProbeEnabledUpdate != nil && !*requestedProbeEnabledUpdate {
			return AccountBillingSettingsUpdate{}, infraerrors.BadRequest(
				"UPSTREAM_BILLING_RATE_SYNC_REQUIRES_PROBE",
				"upstream billing rate sync requires upstream billing probe",
			)
		}
		enabled := true
		requestedProbeEnabledUpdate = &enabled
	}
	if requestedProbeEnabledUpdate != nil && !*requestedProbeEnabledUpdate {
		disabled := false
		requestedRateSyncEnabledUpdate = &disabled
		groupSyncUpdate = &disabled
	}
	if (requestedProbeEnabledUpdate != nil && *requestedProbeEnabledUpdate) ||
		(requestedRateSyncEnabledUpdate != nil && *requestedRateSyncEnabledUpdate) {
		if !isUpstreamBillingProbeAccount(account) {
			return AccountBillingSettingsUpdate{}, ErrUpstreamBillingProbeAccountInvalid
		}
	}
	if account.Extra == nil && (requestedProbeEnabledUpdate != nil || requestedRateSyncEnabledUpdate != nil || groupSyncUpdate != nil) {
		account.Extra = make(map[string]any)
	}
	if requestedProbeEnabledUpdate != nil {
		account.Extra[UpstreamBillingProbeEnabledExtraKey] = *requestedProbeEnabledUpdate
	}
	if requestedRateSyncEnabledUpdate != nil {
		account.Extra[UpstreamBillingRateSyncEnabledExtraKey] = *requestedRateSyncEnabledUpdate
	}
	if groupSyncUpdate != nil {
		account.Extra[UpstreamBillingGroupSyncEnabledExtraKey] = *groupSyncUpdate
	}
	// 影子代理恒继承母账号(由 propagateProxyToShadows 同步),不接受独立编辑——外审 B/P1;
	// 否则要等母账号下次改 proxy 才被覆盖,期间影子会出现"有时继承、有时独立"的漂移。
	if input.ProxyID != nil && !account.IsCredentialShadow() {
		// 0 表示清除代理（前端发送 0 而不是 null 来表达清除意图）
		if *input.ProxyID == 0 {
			account.ProxyID = nil
		} else {
			account.ProxyID = input.ProxyID
		}
		account.Proxy = nil // 清除关联对象，防止 GORM Save 时根据 Proxy.ID 覆盖 ProxyID
	}
	if !reflect.DeepEqual(previousProbeIdentity, upstreamBillingProbeIdentity(account)) && account.Extra != nil {
		delete(account.Extra, UpstreamBillingProbeExtraKey)
		if !isUpstreamBillingProbeAccount(account) {
			delete(account.Extra, UpstreamBillingProbeEnabledExtraKey)
			delete(account.Extra, UpstreamBillingRateSyncEnabledExtraKey)
			delete(account.Extra, UpstreamBillingGroupSyncEnabledExtraKey)
		}
	}
	if account.Extra != nil {
		if !IsOllamaCloudUsageAccount(account) {
			delete(account.Extra, OllamaCloudUsageSessionExtraKey)
			delete(account.Extra, OllamaCloudUsageAutoRefreshExtraKey)
			delete(account.Extra, OllamaCloudUsageSnapshotExtraKey)
		} else if !reflect.DeepEqual(previousOllamaUsageIdentity, ollamaCloudUsageIdentity(account)) {
			delete(account.Extra, OllamaCloudUsageSessionExtraKey)
			delete(account.Extra, OllamaCloudUsageAutoRefreshExtraKey)
			delete(account.Extra, OllamaCloudUsageSnapshotExtraKey)
		}
	}
	// OpenCode Go 受管键：身份改变或不再 eligible 时随本次写入清除，防止跨组污染。
	// （代理变化只失效快照而保留开关，由 repository 合并层在锁定的 DB 行上裁决。）
	if account.Extra != nil {
		if !IsOpenCodeGoUsageAccount(account) {
			delete(account.Extra, OpenCodeGoUsageAutoRefreshExtraKey)
			delete(account.Extra, OpenCodeGoUsageSnapshotExtraKey)
		} else if !reflect.DeepEqual(previousOpenCodeUsageIdentity, openCodeGoUsageIdentity(account)) {
			delete(account.Extra, OpenCodeGoUsageAutoRefreshExtraKey)
			delete(account.Extra, OpenCodeGoUsageSnapshotExtraKey)
		}
	}
	if account.Extra != nil && !isOpenAIAutoResetCreditAccount(account) {
		stripOpenAIAutoResetCreditManagedExtra(account.Extra, true)
	}
	if account.Platform == PlatformOpenAI && account.Extra[OpenAIIgnoreDefaultServiceTierDowngradeExtraKey] == true {
		if account.Type != AccountTypeAPIKey || (input.Extra == nil && previousTierEndpoint != account.GetCredential("base_url")) {
			delete(account.Extra, OpenAIIgnoreDefaultServiceTierDowngradeExtraKey)
		} else if err := validateOpenAITierEndpoint(account.Credentials); err != nil {
			if input.Extra != nil {
				return AccountBillingSettingsUpdate{}, err
			}
			delete(account.Extra, OpenAIIgnoreDefaultServiceTierDowngradeExtraKey)
		}
	}
	// 只在指针非 nil 时更新 Concurrency（支持设置为 0）
	if input.Concurrency != nil {
		account.Concurrency = normalizeAccountConcurrency(account.Platform, account.Type, *input.Concurrency)
	}
	// 只在指针非 nil 时更新 Priority（支持设置为 0）
	if input.Priority != nil {
		account.Priority = *input.Priority
	}
	if input.RateMultiplier != nil {
		if *input.RateMultiplier < 0 {
			return AccountBillingSettingsUpdate{}, errors.New("rate_multiplier must be >= 0")
		}
		// 同步开启时倍率归上游所有，手工值活不过下一次成功探测（表现为"改了又自己
		// 变回去"），与批量路径一样直接拒绝。判断的是本次请求生效后的状态：上面
		// 已把请求携带的两个开关落进 account.Extra，所以"同一请求关闭同步 + 改倍率"
		// （用户显式收回所有权）会走到这里时读到 false，正常放行。
		if upstreamBillingRateSyncEnabled(account) {
			return AccountBillingSettingsUpdate{}, ErrUpstreamBillingRateSyncConflict
		}
		account.RateMultiplier = input.RateMultiplier
	}
	if input.LoadFactor != nil {
		if *input.LoadFactor <= 0 {
			account.LoadFactor = nil // 0 或负数表示清除
		} else if *input.LoadFactor > 10000 {
			return AccountBillingSettingsUpdate{}, errors.New("load_factor must be <= 10000")
		} else {
			account.LoadFactor = input.LoadFactor
		}
	}
	if input.Status != "" {
		account.Status = input.Status
	}
	if input.ExpiresAt != nil {
		if *input.ExpiresAt <= 0 {
			account.ExpiresAt = nil
		} else {
			expiresAt := time.Unix(*input.ExpiresAt, 0)
			account.ExpiresAt = &expiresAt
		}
	}
	if input.AutoPauseOnExpired != nil {
		account.AutoPauseOnExpired = *input.AutoPauseOnExpired
	}

	return AccountBillingSettingsUpdate{
		AdminInput:       rawInput,
		ProbeEnabled:     requestedProbeEnabledUpdate,
		RateSyncEnabled:  requestedRateSyncEnabledUpdate,
		GroupSyncEnabled: groupSyncUpdate,
		RateMultiplier:   input.RateMultiplier,
		SetName:          input.Name != "",
		SetNotes:         input.Notes != nil,
	}, nil
}
