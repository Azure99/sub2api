package service

import "context"

func openAIAuxResultSource(selected, credential *Account) *OpenAIResultSource {
	if selected == nil || credential == nil {
		return nil
	}
	if !selected.IsOpenAIOAuth() || selected.GetCodexFingerprintMode() != codexFingerprintDevice {
		return nil
	}
	if credential.IsOpenAIAgentIdentity() {
		return nil
	}
	return &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(selected),
		Credential: snapshotOAuthRefreshAccount(credential),
	}
}

func updateOpenAIAuxResultExtra(ctx context.Context, repo AccountRepository, source *OpenAIResultSource, accountID int64, updates map[string]any) (bool, error) {
	if source == nil {
		err := repo.UpdateExtra(ctx, accountID, updates)
		return err == nil, err
	}
	write, err := mustOpenAIResultRepository(repo).UpdateOpenAIResultUsage(ctx, source, updates)
	return write.Matched, err
}
