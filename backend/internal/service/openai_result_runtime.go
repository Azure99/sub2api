package service

import (
	"encoding/json"
	"math"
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

func openAIRefreshRuntimeScope(account *Account) string {
	source := &OpenAIResultSource{Selected: account, Credential: account}
	fields := make([]string, 0, 6)
	for _, key := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		value, _ := json.Marshal(account.Credentials[key])
		fields = append(fields, string(value))
	}
	fields = append(fields, openAIQuotaWorkspaceID(account))
	return "refresh:" + openAIResultScope(source, fields)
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
	entries := value.(openAIResultRuntimeEntries)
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

func (s *OpenAIGatewayService) blockOpenAIResultScope(account *Account, scope string, until time.Time, reason string) {
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	if !until.After(now) {
		if reason == AccountSchedulingThresholdReasonSource {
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

func (s *OpenAIGatewayService) BlockOpenAIResultScheduling(source *OpenAIResultSource, account *Account, until time.Time, reason string, authentication bool) {
	if source == nil {
		s.BlockAccountScheduling(account, until, reason)
		return
	}
	scope := "fact:" + OpenAIResultScope(source)
	if authentication {
		scope = "auth:" + OpenAIResultCredentialScope(source)
	}
	s.blockOpenAIResultScope(account, scope, until, reason)
}

func (s *OpenAIGatewayService) BlockOpenAIRefreshScheduling(account *Account, until time.Time, reason string) {
	s.blockOpenAIResultScope(account, openAIRefreshRuntimeScope(account), until, reason)
}

func (s *OpenAIGatewayService) PrepareOpenAIRefreshSchedulingClear(account *Account) func() {
	source := &OpenAIResultSource{Selected: account, Credential: account}
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	entries := s.openAIResultRuntimeEntriesLocked(account.ID)
	observed := make(openAIResultRuntimeEntries)
	for _, scope := range []string{"fact:" + OpenAIResultScope(source), "fact:" + openAIResultAccessTokenScope(source), "auth:" + OpenAIResultCredentialScope(source), openAIRefreshRuntimeScope(account)} {
		entry, exists := entries[scope]
		if exists && account.TempUnschedulableUntil != nil {
			// lib/pq sends text timestamps; PostgreSQL rounds their fractional seconds
			// to microseconds, with ties to even.
			microseconds := math.RoundToEven(float64(entry.until.Nanosecond()) / 1000)
			persistedUntil := entry.until.Truncate(time.Second).Add(time.Duration(microseconds) * time.Microsecond)
			if persistedUntil.Equal(*account.TempUnschedulableUntil) {
				observed[scope] = entry
			}
		}
	}
	mu.Unlock()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		entries := s.openAIResultRuntimeEntriesLocked(account.ID)
		for scope, snapshot := range observed {
			current := entries[scope]
			if current.generation == snapshot.generation && current.until.Equal(snapshot.until) {
				delete(entries, scope)
			}
		}
	}
}

func (s *OpenAIGatewayService) isOpenAIResultRuntimeBlocked(source *OpenAIResultSource, account *Account) bool {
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
		credentialSource := &OpenAIResultSource{Selected: account, Credential: account}
		entries := value.(openAIResultRuntimeEntries)
		now := time.Now()
		return entries["auth:"+OpenAIResultCredentialScope(credentialSource)].until.After(now) ||
			entries[openAITeamWorkspaceRuntimeScope(account)].until.After(now)
	}
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	value, exists := s.openaiResultRuntime.Load(account.ID)
	if !exists {
		return false
	}
	entries := value.(openAIResultRuntimeEntries)
	for _, scope := range []string{"fact:" + OpenAIResultScope(source), "fact:" + openAIResultAccessTokenScope(source), "auth:" + OpenAIResultCredentialScope(source), openAIRefreshRuntimeScope(source.Credential), openAITeamWorkspaceRuntimeScope(account)} {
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
	entries := value.(openAIResultRuntimeEntries)
	source := &OpenAIResultSource{Selected: account, Credential: account}
	var observed openAIResultRuntimeEntries
	now := time.Now()
	for _, scope := range []string{"fact:" + OpenAIResultScope(source), "fact:" + openAIResultAccessTokenScope(source), "auth:" + OpenAIResultCredentialScope(source), openAIRefreshRuntimeScope(account), openAITeamWorkspaceRuntimeScope(account)} {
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
	entries := value.(openAIResultRuntimeEntries)
	for scope, snapshot := range observed {
		current := entries[scope]
		if current.generation == snapshot.generation && current.until.Equal(snapshot.until) {
			delete(entries, scope)
		}
	}
}

func (s *OpenAIGatewayService) clearOpenAIResultRetryWindow(source *OpenAIResultSource, accountID int64) {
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

func (s *OpenAIGatewayService) openAIResultRetryWindow(source *OpenAIResultSource, account *Account, create bool) time.Time {
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	defer mu.Unlock()
	scope := "fact:" + OpenAIResultScope(source)
	if value, exists := s.openaiResultRuntime.Load(account.ID); exists {
		entry := value.(openAIResultRuntimeEntries)[scope]
		if !entry.retryStartedAt.IsZero() {
			return entry.retryStartedAt.Add(openAIOAuth429RetryWindow)
		}
	}
	if !create {
		return time.Time{}
	}
	entries := s.openAIResultRuntimeEntriesLocked(account.ID)
	entry := entries[scope]
	entry.retryStartedAt = time.Now()
	entries[scope] = entry
	return entry.retryStartedAt.Add(openAIOAuth429RetryWindow)
}

func notifyOpenAIResultSchedulingBlocked(blocker AccountRuntimeBlocker, source *OpenAIResultSource, account *Account, until time.Time, reason string, authentication bool) {
	if blocker == nil {
		return
	}
	if source != nil {
		if scoped, ok := blocker.(interface {
			BlockOpenAIResultScheduling(*OpenAIResultSource, *Account, time.Time, string, bool)
		}); ok {
			scoped.BlockOpenAIResultScheduling(source, account, until, reason, authentication)
			return
		}
	}
	blocker.BlockAccountScheduling(account, until, reason)
}

func notifyOpenAIRefreshSchedulingBlocked(blocker AccountRuntimeBlocker, account *Account, until time.Time, reason string) {
	if account.IsOpenAIDeviceRefresh() {
		if scoped, ok := blocker.(interface {
			BlockOpenAIRefreshScheduling(*Account, time.Time, string)
		}); ok {
			scoped.BlockOpenAIRefreshScheduling(account, until, reason)
			return
		}
	}
	blocker.BlockAccountScheduling(account, until, reason)
}

// BlockOpenAITeamTargetScheduling uses the listed target only to locate its
// workspace cache entry. It is not an outbound request source or a substitute
// for the repository's current workspace check.
func (s *OpenAIGatewayService) BlockOpenAITeamTargetScheduling(targetSnapshot *Account, until time.Time, reason string) {
	scope := openAITeamWorkspaceRuntimeScope(targetSnapshot)
	if scope != "" {
		s.blockOpenAIResultScope(targetSnapshot, scope, until, reason)
	}
}

func notifyOpenAITeamTargetSchedulingBlocked(blocker AccountRuntimeBlocker, targetSnapshot *Account, until time.Time, reason string) {
	if blocker == nil {
		return
	}
	if scoped, ok := blocker.(interface {
		BlockOpenAITeamTargetScheduling(*Account, time.Time, string)
	}); ok {
		scoped.BlockOpenAITeamTargetScheduling(targetSnapshot, until, reason)
		return
	}
	blocker.BlockAccountScheduling(targetSnapshot, until, reason)
}
