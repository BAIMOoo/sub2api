//go:build unit

package service

import (
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
)

func allSevenGPTImageMappingsWithAlias() map[string]any {
	return map[string]any{
		"gpt-5.4":                "gpt-5.4",
		"img-custom":             "gpt-image-2",
		"gpt-image-1":            "gpt-image-1",
		"gpt-image-1.5":          "gpt-image-1.5",
		"gpt-image-2":            "gpt-image-2",
		"gpt-image-2.5-flare":    "gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst": "gpt-image-2.5-sunburst",
		"gpt-image-2.6-flare":    "gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst",
	}
}

func TestAdminAccountUpdate_UnrelatedAndPartialCredsPreservesGPTImageMappings(t *testing.T) {
	ctx := context.Background()
	initialMeta := map[string]any{
		"source": "upstream",
		"models": map[string]any{
			"gpt-5.4": map[string]any{"id": "gpt-5.4", "context_window": 200000},
		},
	}

	t.Run("unrelated field + stale extra snapshot preserves model_mapping and upstream_model_metadata", func(t *testing.T) {
		repo := &updateAccountCredsRepoStub{
			account: &Account{
				ID:       401,
				Name:     "before",
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Status:   StatusActive,
				Credentials: map[string]any{
					"access_token":          "at-secret",
					"refresh_token":         "rt-secret",
					"model_mapping":         allSevenGPTImageMappingsWithAlias(),
					"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
				},
				Extra: map[string]any{
					UpstreamModelMetadataExtraKey: initialMeta,
				},
			},
		}
		svc := &adminServiceImpl{accountRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 401, &UpdateAccountInput{
			Name: "renamed-account",
			Extra: map[string]any{
				"openai_passthrough": false,
				UpstreamModelMetadataExtraKey: map[string]any{
					"source": "stale-form",
					"models": map[string]any{},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, "renamed-account", updated.Name)
		require.Equal(t, allSevenGPTImageMappingsWithAlias(), updated.Credentials["model_mapping"])
		require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, updated.Credentials["compact_model_mapping"])
		require.Equal(t, initialMeta, updated.Extra[UpstreamModelMetadataExtraKey])
	})

	t.Run("updating non-mapping credential fields without model_mapping preserves existing model_mapping", func(t *testing.T) {
		repo := &updateAccountCredsRepoStub{
			account: &Account{
				ID:       402,
				Name:     "oauth-concurrent",
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Status:   StatusActive,
				Credentials: map[string]any{
					"access_token":          "at-secret",
					"refresh_token":         "rt-secret",
					"plan_type":             "plus",
					"model_mapping":         allSevenGPTImageMappingsWithAlias(),
					"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
				},
			},
		}
		svc := &adminServiceImpl{accountRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 402, &UpdateAccountInput{
			Credentials: map[string]any{
				"plan_type": "pro",
			},
		})
		require.NoError(t, err)
		require.Equal(t, "pro", updated.Credentials["plan_type"])
		require.Equal(t, "at-secret", updated.Credentials["access_token"])
		require.Equal(t, "rt-secret", updated.Credentials["refresh_token"])
		require.Equal(t, allSevenGPTImageMappingsWithAlias(), updated.Credentials["model_mapping"])
		require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, updated.Credentials["compact_model_mapping"])
	})
}

func TestAdminAccountUpdate_ExplicitDeleteAndClearGPTImageMappings(t *testing.T) {
	ctx := context.Background()

	t.Run("deleting one gpt-image-* model persists cleanly without resurrection", func(t *testing.T) {
		repo := &updateAccountCredsRepoStub{
			account: &Account{
				ID:       403,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Status:   StatusActive,
				Credentials: map[string]any{
					"access_token":  "at-secret",
					"refresh_token": "rt-secret",
					"model_mapping": allSevenGPTImageMappingsWithAlias(),
				},
			},
		}
		svc := &adminServiceImpl{accountRepo: repo}

		reduced := allSevenGPTImageMappingsWithAlias()
		delete(reduced, "gpt-image-1")

		updated, err := svc.UpdateAccount(ctx, 403, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": reduced,
			},
		})
		require.NoError(t, err)
		require.Equal(t, "at-secret", updated.Credentials["access_token"])
		mapping, _ := updated.Credentials["model_mapping"].(map[string]any)
		require.NotContains(t, mapping, "gpt-image-1")
		require.Equal(t, "gpt-image-2", mapping["img-custom"])
		require.Len(t, mapping, len(reduced))
	})

	t.Run("explicit empty model_mapping {} clears restriction even on OAuth account without other keys", func(t *testing.T) {
		repo := &updateAccountCredsRepoStub{
			account: &Account{
				ID:       404,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Status:   StatusActive,
				Credentials: map[string]any{
					"access_token":  "at-secret",
					"refresh_token": "rt-secret",
					"model_mapping": allSevenGPTImageMappingsWithAlias(),
				},
			},
		}
		svc := &adminServiceImpl{accountRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 404, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": map[string]any{},
			},
		})
		require.NoError(t, err)
		require.Equal(t, "at-secret", updated.Credentials["access_token"])
		require.Equal(t, "rt-secret", updated.Credentials["refresh_token"])
		_, hasMapping := updated.Credentials["model_mapping"]
		require.False(t, hasMapping, "explicit empty model_mapping should clear restriction")
	})

	t.Run("spark shadow preserves omitted model_mapping when updating compact_model_mapping and clears on {}", func(t *testing.T) {
		repo := newSparkShadowRepoStub()
		svc := &adminServiceImpl{accountRepo: repo}
		parentID := int64(1)
		shadow := &Account{
			Name:            "spark-shadow",
			Platform:        PlatformOpenAI,
			Type:            AccountTypeOAuth,
			Status:          StatusActive,
			ParentAccountID: &parentID,
			QuotaDimension:  QuotaDimensionSpark,
			Credentials: map[string]any{
				"model_mapping": map[string]any{"gpt-image-1": "gpt-image-1"},
			},
		}
		require.NoError(t, repo.Create(ctx, shadow))

		updatedCompact, err := svc.UpdateAccount(ctx, shadow.ID, &UpdateAccountInput{
			Credentials: map[string]any{
				"compact_model_mapping": map[string]any{"gpt-5.3-codex-spark": "gpt-5.3-codex-spark-compact"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, map[string]any{"gpt-image-1": "gpt-image-1"}, updatedCompact.Credentials["model_mapping"])
		require.Equal(t, map[string]any{"gpt-5.3-codex-spark": "gpt-5.3-codex-spark-compact"}, updatedCompact.Credentials["compact_model_mapping"])

		cleared, err := svc.UpdateAccount(ctx, shadow.ID, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": map[string]any{},
			},
		})
		require.NoError(t, err)
		_, hasMapping := cleared.Credentials["model_mapping"]
		require.False(t, hasMapping)
		require.Equal(t, map[string]any{"gpt-5.3-codex-spark": "gpt-5.3-codex-spark-compact"}, cleared.Credentials["compact_model_mapping"])
	})
}

func TestAdminAccountBulkUpdate_WithoutModelMappingNeverTouchesCredentials(t *testing.T) {
	ctx := context.Background()
	repo := &accountRepoStubForBulkUpdate{
		getByIDsAccounts: []*Account{
			{
				ID:       501,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Credentials: map[string]any{
					"model_mapping": allSevenGPTImageMappingsWithAlias(),
				},
			},
		},
	}
	svc := &adminServiceImpl{accountRepo: repo}

	priority := 9
	result, err := svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{501},
		Priority:   &priority,
		Credentials: map[string]any{
			"intercept_warmup_requests": true,
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.Success)
	require.Equal(t, 1, repo.bulkUpdateCalls)
	require.NotNil(t, repo.lastBulkUpdate.Priority)
	require.Equal(t, 9, *repo.lastBulkUpdate.Priority)
	require.False(t, maps.Equal(repo.lastBulkUpdate.Credentials, map[string]any{}))
	_, hasModelMapping := repo.lastBulkUpdate.Credentials["model_mapping"]
	require.False(t, hasModelMapping, "bulk update without model restriction must not carry model_mapping")
}
