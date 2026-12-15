package service

// PrepareAccountReauthorizationSchedulingClear captures existing blocks before
// credentials change. Independently updated block generations and retry starts
// survive its post-commit callback, including new-credential results.
func (s *OpenAIGatewayService) PrepareAccountReauthorizationSchedulingClear(account *Account) func() {
	mu := s.openAIAccountRuntimeBlockLock(account.ID)
	mu.Lock()
	legacyUntil, legacyExists := s.openaiAccountRuntimeBlockUntil.Load(account.ID)
	legacyGeneration, _ := s.openaiAccountRuntimeBlockGeneration.Load(account.ID)
	legacyRetry, legacyRetryExists := s.openaiOAuth429RetryStartedAt.Load(account.ID)
	observedEntries := make(openAIResultRuntimeEntries)
	if value, exists := s.openaiResultRuntime.Load(account.ID); exists {
		for scope, entry := range mustOpenAIResultRuntimeEntries(value) {
			observedEntries[scope] = entry
		}
	}
	mu.Unlock()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		currentGeneration, _ := s.openaiAccountRuntimeBlockGeneration.Load(account.ID)
		if legacyExists && currentGeneration == legacyGeneration {
			if s.openaiAccountRuntimeBlockUntil.CompareAndDelete(account.ID, legacyUntil) {
				s.openaiAccountRuntimeBlockGeneration.Store(account.ID, s.openaiAccountRuntimeBlockSequence.Add(1))
			}
		}
		// Retry starts do not advance the block generation. Compare their own
		// observed value, including when no scheduling block was present.
		if legacyRetryExists {
			s.openaiOAuth429RetryStartedAt.CompareAndDelete(account.ID, legacyRetry)
		}
		value, exists := s.openaiResultRuntime.Load(account.ID)
		if !exists {
			return
		}
		entries := mustOpenAIResultRuntimeEntries(value)
		entries.clearObservedFields(observedEntries)
	}
}
