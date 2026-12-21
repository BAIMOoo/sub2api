package service

import (
	"context"
	"encoding/json"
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

func TestAdminAccountUpdate_BaselineMappingPreservationAndExplicitDeletion(t *testing.T) {
	ctx := context.Background()
	initialMeta := map[string]any{
		"source": "upstream",
		"models": map[string]any{
			"gpt-5.4": map[string]any{"id": "gpt-5.4", "context_window": float64(200000)},
		},
	}
	repo := &upstreamBillingProbeAccountRepo{
		accounts: map[int64]*Account{
			401: {
				ID:       401,
				Name:     "oauth-images",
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
				Extra: map[string]any{UpstreamModelMetadataExtraKey: initialMeta},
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
	expectedInitialMeta := map[string]any{
		"source": "upstream",
		"models": map[string]any{
			"gpt-5.4": map[string]any{"id": "gpt-5.4", "context_window": float64(200000)},
		},
	}
	require.NoError(t, err)
	require.Equal(t, "renamed-account", updated.Name)
	require.Equal(t, allSevenGPTImageMappingsWithAlias(), updated.Credentials["model_mapping"])
	require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, updated.Credentials["compact_model_mapping"])
	require.Equal(t, expectedInitialMeta, updated.Extra[UpstreamModelMetadataExtraKey])

	reduced := allSevenGPTImageMappingsWithAlias()
	delete(reduced, "gpt-image-1")
	expectedReduced := allSevenGPTImageMappingsWithAlias()
	delete(expectedReduced, "gpt-image-1")
	afterDelete, err := svc.UpdateAccount(ctx, 401, &UpdateAccountInput{
		Credentials: map[string]any{
			"plan_type":             "plus",
			"model_mapping":         reduced,
			"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "at-secret", afterDelete.Credentials["access_token"])
	require.Equal(t, expectedReduced, afterDelete.Credentials["model_mapping"])
	require.NotContains(t, afterDelete.Credentials["model_mapping"], "gpt-image-1")
}

func TestAdminAccountBulkUpdate_WithoutModelMappingNeverTouchesCredentials(t *testing.T) {
	ctx := context.Background()
	repo := &upstreamBillingProbeAccountRepo{
		accounts: map[int64]*Account{
			501: {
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
	require.Len(t, repo.bulkUpdates, 1)
	raw, err := json.Marshal(repo.bulkUpdates[0].Credentials)
	require.NoError(t, err)
	require.Equal(t, `{"intercept_warmup_requests":true}`, string(raw))
	require.NotContains(t, repo.bulkUpdates[0].Credentials, "model_mapping")
}
