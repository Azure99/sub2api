//go:build unit

package service

import "context"

type accountUsageQuotaSnapshotWrite struct {
	Source  *OpenAIResultSource
	Updates map[string]any
}

type accountUsageQuotaQueryRepository struct {
	*stubQuotaAccountRepo
	OpenAIResultRepository
	SnapshotWrites chan accountUsageQuotaSnapshotWrite
}

func (repository *accountUsageQuotaQueryRepository) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	copiedUpdates := make(map[string]any, len(updates))
	for key, value := range updates {
		copiedUpdates[key] = value
	}
	repository.SnapshotWrites <- accountUsageQuotaSnapshotWrite{Source: source, Updates: copiedUpdates}
	return OpenAIResultWrite{Matched: true}, nil
}
