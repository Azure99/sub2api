package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func keepHiddenAutoModesGroup(groupID int64, keep bool) *Group {
	return &Group{
		ID:                        groupID,
		Platform:                  PlatformOpenAI,
		CodexModelsManifestConfig: GroupCodexModelsManifestConfig{KeepHiddenAutoModes: keep},
	}
}

// Scenario: with the group switch on, an upstream manifest whose automatic
// mode is hidden by upstream is forwarded byte-for-byte and keeps its ETag.
func TestMergeGroupConfiguredCodexModelsKeepsHiddenAutoModesWhenEnabled(t *testing.T) {
	t.Parallel()

	svc := &OpenAIGatewayService{accountRepo: codexModelsVisibilityAccountRepo{}}
	upstreamBody := []byte(`{"models":[{"slug":"gpt-5.6","visibility":"list"},{"slug":"codex-auto-review","visibility":"hide","model_messages":{"auto_review":{"enabled":true}}}]}`)
	manifest := &OpenAIModelsResponse{
		Body: append([]byte(nil), upstreamBody...),
		ETag: `W/"upstream-catalog"`,
	}

	require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), keepHiddenAutoModesGroup(81, true), manifest, ""))
	require.Equal(t, upstreamBody, manifest.Body)
	require.Equal(t, `W/"upstream-catalog"`, manifest.ETag)
}

// Scenario: the switch is off by default and hidden automatic modes are still
// removed, matching the existing opt-in behavior.
func TestMergeGroupConfiguredCodexModelsDropsHiddenAutoModesByDefault(t *testing.T) {
	t.Parallel()

	svc := &OpenAIGatewayService{accountRepo: codexModelsVisibilityAccountRepo{}}
	manifest := &OpenAIModelsResponse{
		Body: []byte(`{"models":[{"slug":"gpt-5.6","visibility":"list"},{"slug":"codex-auto-review","visibility":"hide"}]}`),
		ETag: `W/"upstream-catalog"`,
	}

	require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), keepHiddenAutoModesGroup(82, false), manifest, ""))
	require.Equal(t, []string{"gpt-5.6"}, codexManifestModelSlugs(t, manifest.Body))
	require.Equal(t, codexModelsManifestBodyETag(manifest.Body), manifest.ETag)
}

// Scenario: the switch never exposes automatic modes in the picker; entries
// that upstream marks as visible are still removed unless selected.
func TestMergeGroupConfiguredCodexModelsKeepHiddenAutoModesStillDropsVisibleOnes(t *testing.T) {
	t.Parallel()

	svc := &OpenAIGatewayService{accountRepo: codexModelsVisibilityAccountRepo{}}
	manifest := &OpenAIModelsResponse{
		Body: []byte(`{"models":[{"slug":"codex-auto-review","visibility":"list"},{"slug":"codex-auto-hidden","visibility":"hide"},{"slug":"gpt-5.6","visibility":"list"}]}`),
	}

	require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), keepHiddenAutoModesGroup(83, true), manifest, ""))
	require.Equal(t, []string{"codex-auto-hidden", "gpt-5.6"}, codexManifestModelSlugs(t, manifest.Body))
}

// Scenario: an explicit model-list selection still lists the automatic mode in
// the picker, with or without the switch.
func TestMergeGroupConfiguredCodexModelsKeepHiddenAutoModesHonorsExplicitSelection(t *testing.T) {
	t.Parallel()

	svc := &OpenAIGatewayService{accountRepo: codexModelsVisibilityAccountRepo{}}
	group := keepHiddenAutoModesGroup(84, true)
	group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"codex-auto-review", "gpt-5.6"}}
	manifest := &OpenAIModelsResponse{
		Body: []byte(`{"models":[{"slug":"codex-auto-review","visibility":"hide"},{"slug":"gpt-5.6","visibility":"list"}]}`),
	}

	require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), group, manifest, ""))
	models := decodeCodexManifestModels(t, manifest.Body)
	require.Equal(t, []string{"codex-auto-review", "gpt-5.6"}, codexManifestModelSlugs(t, manifest.Body))
	require.Equal(t, "list", models[0]["visibility"])
}

func TestApplyPinnedCodexModelsMappingKeepsHiddenAutoModesAndETag(t *testing.T) {
	t.Parallel()

	account := newCodexModelsTestAccount()
	account.Credentials["model_mapping"] = map[string]any{
		"gpt-5.6":           "gpt-5.6",
		"codex-auto-review": "codex-auto-review",
	}
	group := keepHiddenAutoModesGroup(81, true)
	group.CodexModelsManifestConfig.Enabled = true
	svc := &OpenAIGatewayService{accountRepo: codexModelsVisibilityAccountRepo{
		byGroup: map[int64][]Account{group.ID: {*account}},
	}}
	const upstreamBody = `{
  "unknown_top": {
    "keep": true
  },
  "models": [
    {
      "slug": "gpt-5.6",
      "visibility": "list"
    },
    {
      "slug": "codex-auto-review",
      "visibility": "hide",
      "supported_in_api": true,
      "model_messages": {
        "auto_review": {
          "enabled": true
        }
      },
      "unknown_model": [
        "preserved"
      ]
    }
  ]
}`
	const upstreamETag = `W/"upstream-catalog"`
	manifest := &OpenAIModelsResponse{Body: []byte(upstreamBody), ETag: upstreamETag}

	require.NoError(t, ApplyPinnedCodexModelsMapping(manifest, account, group))
	require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), group, manifest, ""))
	require.Equal(t, upstreamBody, string(manifest.Body))
	require.Equal(t, upstreamETag, manifest.ETag)

	conditional := &OpenAIModelsResponse{Body: []byte(upstreamBody), ETag: upstreamETag}
	require.NoError(t, ApplyPinnedCodexModelsMapping(conditional, account, group))
	require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), group, conditional, upstreamETag))
	require.True(t, conditional.NotModified)
	require.Empty(t, conditional.Body)
	require.Equal(t, upstreamETag, conditional.ETag)
}

func TestApplyPinnedCodexModelsMappingHiddenAutoModesHonorsEligibility(t *testing.T) {
	t.Parallel()

	const hiddenBody = `{"models":[{"slug":"gpt-5.6","visibility":"list"},{"slug":"codex-auto-review","visibility":"hide"}]}`
	const visibleBody = `{"models":[{"slug":"gpt-5.6","visibility":"list"},{"slug":"codex-auto-review","visibility":"list"}]}`
	const missingBody = `{"models":[{"slug":"gpt-5.6","visibility":"list"}]}`
	for _, testCase := range []struct {
		name               string
		keepHidden         bool
		body               string
		allowlist          GroupModelAllowlist
		unsupportedMapping bool
		wantSlugs          []string
		wantAutoVisibility string
	}{
		{
			name:      "switch disabled",
			body:      hiddenBody,
			wantSlugs: []string{"gpt-5.6"},
		},
		{
			name:       "visible auto mode",
			keepHidden: true,
			body:       visibleBody,
			wantSlugs:  []string{"gpt-5.6"},
		},
		{
			name:       "group excludes auto mode",
			keepHidden: true,
			body:       hiddenBody,
			allowlist:  GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5.6"}},
			wantSlugs:  []string{"gpt-5.6"},
		},
		{
			name:               "explicit selection with switch enabled",
			keepHidden:         true,
			body:               hiddenBody,
			allowlist:          GroupModelAllowlist{Enabled: true, Models: []string{"codex-auto-review", "gpt-5.6"}},
			wantSlugs:          []string{"codex-auto-review", "gpt-5.6"},
			wantAutoVisibility: "list",
		},
		{
			name:               "explicit selection with switch disabled",
			body:               hiddenBody,
			allowlist:          GroupModelAllowlist{Enabled: true, Models: []string{"codex-auto-review", "gpt-5.6"}},
			wantSlugs:          []string{"codex-auto-review", "gpt-5.6"},
			wantAutoVisibility: "list",
		},
		{
			name:               "account mapping excludes auto mode",
			keepHidden:         true,
			body:               hiddenBody,
			unsupportedMapping: true,
			wantSlugs:          []string{"gpt-5.6"},
		},
		{
			name:       "upstream auto mode absent",
			keepHidden: true,
			body:       missingBody,
			wantSlugs:  []string{"gpt-5.6"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			account := newCodexModelsTestAccount()
			mapping := map[string]any{"gpt-5.6": "gpt-5.6"}
			if !testCase.unsupportedMapping {
				mapping["codex-auto-review"] = "codex-auto-review"
			}
			account.Credentials["model_mapping"] = mapping
			group := keepHiddenAutoModesGroup(81, testCase.keepHidden)
			group.CodexModelsManifestConfig.Enabled = true
			group.ModelAllowlist = testCase.allowlist
			svc := &OpenAIGatewayService{accountRepo: codexModelsVisibilityAccountRepo{
				byGroup: map[int64][]Account{group.ID: {*account}},
			}}
			upstreamBody := []byte(testCase.body)
			manifest := &OpenAIModelsResponse{Body: upstreamBody, ETag: `W/"upstream-catalog"`}

			require.NoError(t, ApplyPinnedCodexModelsMapping(manifest, account, group))
			require.NoError(t, svc.MergeGroupConfiguredCodexModels(context.Background(), group, manifest, ""))
			require.Equal(t, testCase.wantSlugs, codexManifestModelSlugs(t, manifest.Body))
			if testCase.wantAutoVisibility != "" {
				models := decodeCodexManifestModels(t, manifest.Body)
				require.Equal(t, testCase.wantAutoVisibility, models[0]["visibility"])
			}
			if string(manifest.Body) == testCase.body {
				require.Equal(t, `W/"upstream-catalog"`, manifest.ETag)
			} else {
				require.Equal(t, codexModelsManifestBodyETag(manifest.Body), manifest.ETag)
			}
			require.Equal(t, testCase.body, string(upstreamBody), "shared upstream body must remain unchanged")
		})
	}
}

func TestNormalizeCodexModelsManifestConfigKeepsHiddenAutoModesSwitch(t *testing.T) {
	t.Parallel()

	got := normalizeCodexModelsManifestConfig(PlatformOpenAI, GroupCodexModelsManifestConfig{KeepHiddenAutoModes: true})
	require.True(t, got.KeepHiddenAutoModes)

	got = normalizeCodexModelsManifestConfig(PlatformAnthropic, GroupCodexModelsManifestConfig{KeepHiddenAutoModes: true})
	require.False(t, got.KeepHiddenAutoModes, "non-OpenAI groups persist a zero config")
}
