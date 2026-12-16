package service

import (
	"math"
	"strconv"
	"strings"
	"time"
)

type openAIResultRuntimeEntry struct {
	until          time.Time
	generation     uint64
	retryStartedAt time.Time
}

// Each account retains independent entries so a late result cannot overwrite
// a replacement source's block or retry window. The existing account mutex owns
// all access to the map and its entries.
type openAIResultRuntimeEntries map[string]openAIResultRuntimeEntry

// Block generations and retry starts change independently. Clear only the
// observed fields so a delayed callback preserves either newer value.
func (entries openAIResultRuntimeEntries) clearObservedFields(observed openAIResultRuntimeEntries) {
	for scope, snapshot := range observed {
		current, exists := entries[scope]
		if !exists {
			continue
		}
		if current.generation == snapshot.generation && current.until.Equal(snapshot.until) {
			current.until = time.Time{}
		}
		if current.retryStartedAt.Equal(snapshot.retryStartedAt) {
			current.retryStartedAt = time.Time{}
		}
		if current.until.IsZero() && current.retryStartedAt.IsZero() {
			delete(entries, scope)
		} else {
			entries[scope] = current
		}
	}
}

func openAIResultSchedulingScopes(source *OpenAIResultSource, target *Account) []string {
	return []string{
		"fact:" + OpenAIResultScope(source),
		"fact:" + openAIResultAccessTokenScope(source),
		"auth:" + OpenAIResultCredentialScope(source),
		openAIRefreshRuntimeScope(source.Credential),
		openAITeamWorkspaceRuntimeScope(target),
	}
}

func mustOpenAIResultRuntimeEntries(value any) openAIResultRuntimeEntries {
	entries, hasExpectedType := value.(openAIResultRuntimeEntries)
	if !hasExpectedType {
		panic("openaiResultRuntime contains a value of the wrong type")
	}
	return entries
}

type openAIResultExpiredBlockPolicy uint8

const (
	openAIResultBridgeExpiredBlock openAIResultExpiredBlockPolicy = iota
	openAIResultIgnoreExpiredBlock
)

type openAIResultRetryWindowAction uint8

const (
	openAIReadExistingRetryWindow openAIResultRetryWindowAction = iota
	openAIStartRetryWindowIfAbsent
)

func openAIRefreshRuntimeScope(account *Account) string {
	source := &OpenAIResultSource{
		Selected:   account,
		Credential: account,
	}
	credentialScope := openAIResultAuthenticationTupleScope(account)
	credentialScope = append(credentialScope, OpenAIRefreshClientID(account))
	if !account.IsOpenAIDeviceRefresh() {
		credentialScope = append(credentialScope, strconv.FormatInt(account.GetCredentialAsInt64("_token_version"), 10))
	}
	return "refresh:" + openAIResultScope(source, credentialScope)
}

// Workspace fanout has a different identity from account/token facts. The
// existing per-account container supplies the target ID; the original getter
// determines which current roles still belong to a ChatGPT workspace.
func openAITeamWorkspaceRuntimeScope(account *Account) string {
	if account.Platform != PlatformOpenAI || account.IsShadow() {
		return ""
	}
	workspace := strings.TrimSpace(account.GetChatGPTAccountID())
	if workspace == "" {
		return ""
	}
	return "workspace:" + workspace
}

func (s *OpenAIGatewayService) openAIResultRuntimeEntriesLocked(id int64) openAIResultRuntimeEntries {
	value, _ := s.openaiResultRuntime.LoadOrStore(id, openAIResultRuntimeEntries{})
	entries := mustOpenAIResultRuntimeEntries(value)
	now := time.Now()
	for scope, entry := range entries {
		// An expired retry window is a pending close signal, not expired cache
		// data. Keep it until its own mark429 or success consumes it.
		if !entry.until.After(now) && entry.retryStartedAt.IsZero() {
			delete(entries, scope)
		}
	}
	return entries
}

func (s *OpenAIGatewayService) blockOpenAIResultScope(account *Account, scope string, until time.Time, expiredBlockPolicy openAIResultExpiredBlockPolicy) {
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	if !until.After(now) {
		if expiredBlockPolicy == openAIResultIgnoreExpiredBlock {
			return
		}
		until = now.Add(openAIStopSchedulingBridgeCooldown)
	}
	entries := s.openAIResultRuntimeEntriesLocked(account.ID)
	entry := entries[scope]
	if until.After(entry.until) {
		entry.until = until
	}
	entry.generation = s.openaiAccountRuntimeBlockSequence.Add(1)
	entries[scope] = entry
}

func (s *OpenAIGatewayService) BlockOpenAIResultScheduling(source *OpenAIResultSource, account *Account, until time.Time, reason string, policy OpenAIResultMatchPolicy) {
	source = OpenAIStrictResultSource(source)
	if source == nil {
		s.BlockAccountScheduling(account, until, reason)
		return
	}
	scope := "fact:" + OpenAIResultScope(source)
	if policy == OpenAIResultMatchAccessToken {
		scope = "auth:" + OpenAIResultCredentialScope(source)
	}
	expiredBlockPolicy := openAIResultBridgeExpiredBlock
	if reason == AccountSchedulingThresholdReasonSource {
		expiredBlockPolicy = openAIResultIgnoreExpiredBlock
	}
	if reason == "429" && !until.IsZero() {
		expiredBlockPolicy = openAIResultIgnoreExpiredBlock
	}
	s.blockOpenAIResultScope(account, scope, until, expiredBlockPolicy)
}

func (s *OpenAIGatewayService) BlockOpenAIRefreshScheduling(account *Account, until time.Time) {
	s.blockOpenAIResultScope(account, openAIRefreshRuntimeScope(account), until, openAIResultBridgeExpiredBlock)
}

func (s *OpenAIGatewayService) PrepareOpenAIRefreshSchedulingClear(account *Account) func() {
	source := &OpenAIResultSource{
		Selected:   account,
		Credential: account,
	}
	var legacyObservation openAIAccountRuntimeBlockSnapshot
	matchesObservedCooldown := func(until time.Time) bool {
		if account.TempUnschedulableUntil == nil {
			return false
		}
		// lib/pq sends nanosecond text. PostgreSQL parses fractional seconds
		// as a double before rounding their product with microseconds per second.
		fractionalSeconds := float64(until.Nanosecond()) / float64(time.Second)
		microseconds := math.RoundToEven(fractionalSeconds * float64(time.Second/time.Microsecond))
		persistedUntil := until.Truncate(time.Second).Add(time.Duration(microseconds) * time.Microsecond)
		return persistedUntil.Equal(*account.TempUnschedulableUntil)
	}
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	if !account.IsOpenAIDeviceRefresh() {
		value, _ := s.openaiAccountRuntimeBlockUntil.Load(account.ID)
		until, isTime := value.(time.Time)
		if isTime && until.After(time.Now()) && matchesObservedCooldown(until) {
			value, _ = s.openaiAccountRuntimeBlockGeneration.Load(account.ID)
			generation, _ := value.(uint64)
			legacyObservation = openAIAccountRuntimeBlockSnapshot{until: until, generation: generation, blocked: true}
		}
	}
	entries := s.openAIResultRuntimeEntriesLocked(account.ID)
	observed := make(openAIResultRuntimeEntries)
	for _, scope := range []string{
		"fact:" + OpenAIResultScope(source),
		"fact:" + openAIResultAccessTokenScope(source),
		"auth:" + OpenAIResultCredentialScope(source),
		openAIRefreshRuntimeScope(account),
	} {
		entry, exists := entries[scope]
		if exists && matchesObservedCooldown(entry.until) {
			observed[scope] = entry
		}
	}
	mu.Unlock()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if legacyObservation.blocked {
			generation, _ := s.openaiAccountRuntimeBlockGeneration.Load(account.ID)
			if generation == legacyObservation.generation {
				value, _ := s.openaiAccountRuntimeBlockUntil.Load(account.ID)
				deadline, hasDeadline := value.(time.Time)
				if hasDeadline && deadline.Equal(legacyObservation.until) {
					// The ordinary 429 retry window is independent and may have
					// started after this refresh observed the old account block.
					s.openaiAccountRuntimeBlockUntil.Delete(account.ID)
					s.openaiAccountRuntimeBlockGeneration.Store(account.ID, s.openaiAccountRuntimeBlockSequence.Add(1))
				}
			}
		}
		entries := s.openAIResultRuntimeEntriesLocked(account.ID)
		entries.clearObservedFields(observed)
	}
}

func (s *OpenAIGatewayService) isOpenAIResultRuntimeBlocked(source *OpenAIResultSource, account *Account) bool {
	source = OpenAIStrictResultSource(source)
	if source == nil {
		if s.isOpenAIAccountRuntimeBlocked(account) {
			return true
		}
		// Legacy requests can also share a device-shadow AT error or a
		// workspace notification, while retaining their original retry state.
		if account == nil || !isOpenAIOAuthAccount(account) {
			return false
		}
		mu := s.openAIAccountRuntimeBlockLock(account.ID)
		mu.Lock()
		defer mu.Unlock()
		value, exists := s.openaiResultRuntime.Load(account.ID)
		if !exists {
			return false
		}
		credentialSource := &OpenAIResultSource{
			Selected:   account,
			Credential: account,
		}
		entries := mustOpenAIResultRuntimeEntries(value)
		now := time.Now()
		return entries["auth:"+OpenAIResultCredentialScope(credentialSource)].until.After(now) ||
			entries[openAIRefreshRuntimeScope(account)].until.After(now) ||
			entries[openAITeamWorkspaceRuntimeScope(account)].until.After(now)
	}
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	value, exists := s.openaiResultRuntime.Load(account.ID)
	if !exists {
		return false
	}
	entries := mustOpenAIResultRuntimeEntries(value)
	for _, scope := range openAIResultSchedulingScopes(source, account) {
		if entries[scope].until.After(time.Now()) {
			return true
		}
	}
	return false
}

func (s *OpenAIGatewayService) peekOpenAIResultSchedulingBlocks(account *Account) openAIResultRuntimeEntries {
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	value, exists := s.openaiResultRuntime.Load(account.ID)
	if !exists {
		return nil
	}
	entries := mustOpenAIResultRuntimeEntries(value)
	source := &OpenAIResultSource{
		Selected:   account,
		Credential: account,
	}
	var observed openAIResultRuntimeEntries
	now := time.Now()
	for _, scope := range openAIResultSchedulingScopes(source, account) {
		entry := entries[scope]
		if entry.until.IsZero() {
			// A retry window alone has no corresponding legacy account block.
			continue
		}
		if !entry.until.After(now) {
			// The existing scheduler peek retires an expired block and its retry
			// start together. Pure 429 readers keep pending close signals.
			delete(entries, scope)
			continue
		}
		if observed == nil {
			observed = make(openAIResultRuntimeEntries)
		}
		observed[scope] = entry
	}
	return observed
}

func (s *OpenAIGatewayService) clearOpenAIResultSchedulingBlocksIfUnchanged(accountID int64, observed openAIResultRuntimeEntries) {
	mu := s.openAIAccountRuntimeBlockLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	value, exists := s.openaiResultRuntime.Load(accountID)
	if !exists {
		return
	}
	entries := mustOpenAIResultRuntimeEntries(value)
	entries.clearObservedFields(observed)
}

func (s *OpenAIGatewayService) clearOpenAIResultRetryWindow(source *OpenAIResultSource, accountID int64) {
	source = OpenAIStrictResultSource(source)
	if source == nil {
		s.openaiOAuth429RetryStartedAt.Delete(accountID)
		return
	}
	mu := s.openAIAccountRuntimeBlockLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	scope := "fact:" + OpenAIResultScope(source)
	entries := s.openAIResultRuntimeEntriesLocked(accountID)
	entry := entries[scope]
	entry.retryStartedAt = time.Time{}
	if entry.until.After(time.Now()) {
		entries[scope] = entry
	} else {
		delete(entries, scope)
	}
}

func (s *OpenAIGatewayService) readOrStartOpenAIResultRetryWindow(source *OpenAIResultSource, account *Account, action openAIResultRetryWindowAction) time.Time {
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	scope := "fact:" + OpenAIResultScope(source)
	if value, exists := s.openaiResultRuntime.Load(account.ID); exists {
		entry := mustOpenAIResultRuntimeEntries(value)[scope]
		if !entry.retryStartedAt.IsZero() {
			return entry.retryStartedAt.Add(openAIOAuth429RetryWindow)
		}
	}
	if action == openAIReadExistingRetryWindow {
		return time.Time{}
	}
	entries := s.openAIResultRuntimeEntriesLocked(account.ID)
	entry := entries[scope]
	entry.retryStartedAt = time.Now()
	entries[scope] = entry
	return entry.retryStartedAt.Add(openAIOAuth429RetryWindow)
}

func notifyOpenAIResultSchedulingBlocked(blocker AccountRuntimeBlocker, source *OpenAIResultSource, account *Account, until time.Time, reason string, policy OpenAIResultMatchPolicy) {
	source = OpenAIStrictResultSource(source)
	if blocker == nil {
		return
	}
	if source != nil {
		if scoped, ok := blocker.(interface {
			BlockOpenAIResultScheduling(*OpenAIResultSource, *Account, time.Time, string, OpenAIResultMatchPolicy)
		}); ok {
			scoped.BlockOpenAIResultScheduling(source, account, until, reason, policy)
			return
		}
	}
	blocker.BlockAccountScheduling(account, until, reason)
}

func notifyOpenAIRefreshSchedulingBlocked(blocker AccountRuntimeBlocker, account *Account, until time.Time, reason string) {
	if account.IsOpenAIOAuth() {
		if scoped, ok := blocker.(interface {
			BlockOpenAIRefreshScheduling(*Account, time.Time)
		}); ok {
			scoped.BlockOpenAIRefreshScheduling(account, until)
			return
		}
	}
	blocker.BlockAccountScheduling(account, until, reason)
}

// BlockOpenAITeamTargetScheduling uses the listed target only to locate its
// workspace cache entry. It is not an outbound request source or a substitute
// for the repository's current workspace check.
func (s *OpenAIGatewayService) BlockOpenAITeamTargetScheduling(targetSnapshot *Account, until time.Time) {
	scope := openAITeamWorkspaceRuntimeScope(targetSnapshot)
	if scope != "" {
		s.blockOpenAIResultScope(targetSnapshot, scope, until, openAIResultBridgeExpiredBlock)
	}
}

func notifyOpenAITeamTargetSchedulingBlocked(blocker AccountRuntimeBlocker, targetSnapshot *Account, until time.Time, reason string) {
	if blocker == nil {
		return
	}
	if scoped, ok := blocker.(interface {
		BlockOpenAITeamTargetScheduling(*Account, time.Time)
	}); ok {
		scoped.BlockOpenAITeamTargetScheduling(targetSnapshot, until)
		return
	}
	blocker.BlockAccountScheduling(targetSnapshot, until, reason)
}
