package service

import (
	"math"
	"strconv"
	"time"
)

type openAIResultRuntimeEntry struct {
	until      time.Time
	generation uint64
}

type openAIResultRuntimeEntries map[string]openAIResultRuntimeEntry

func (entries openAIResultRuntimeEntries) clearObservedFields(observed openAIResultRuntimeEntries) {
	for scope, snapshot := range observed {
		current, exists := entries[scope]
		if !exists {
			continue
		}
		if current.generation == snapshot.generation && current.until.Equal(snapshot.until) {
			current.until = time.Time{}
		}
		if current.until.IsZero() {
			delete(entries, scope)
		} else {
			entries[scope] = current
		}
	}
}

func openAIResultSchedulingScopes(source *OpenAIResultSource) []string {
	return []string{
		openAIRefreshRuntimeScope(source.Credential),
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

func (s *OpenAIGatewayService) openAIResultRuntimeEntriesLocked(id int64) openAIResultRuntimeEntries {
	value, _ := s.openaiResultRuntime.LoadOrStore(id, openAIResultRuntimeEntries{})
	entries := mustOpenAIResultRuntimeEntries(value)
	now := time.Now()
	for scope, entry := range entries {
		if !entry.until.After(now) {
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

func (s *OpenAIGatewayService) BlockOpenAIRefreshScheduling(account *Account, until time.Time) {
	s.blockOpenAIResultScope(account, openAIRefreshRuntimeScope(account), until, openAIResultBridgeExpiredBlock)
}

func (s *OpenAIGatewayService) PrepareOpenAIRefreshSchedulingClear(account *Account) func() {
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

func (s *OpenAIGatewayService) isOpenAIResultRuntimeBlocked(account *Account) bool {
	if s.isOpenAIAccountRuntimeBlocked(account) {
		return true
	}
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
	entries := mustOpenAIResultRuntimeEntries(value)
	now := time.Now()
	return entries[openAIRefreshRuntimeScope(account)].until.After(now)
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
	for _, scope := range openAIResultSchedulingScopes(source) {
		entry := entries[scope]
		if entry.until.IsZero() {
			continue
		}
		if !entry.until.After(now) {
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
