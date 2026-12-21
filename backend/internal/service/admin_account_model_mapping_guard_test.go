//go:build unit

package service

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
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

type rowLockingAccountRepoStub struct {
	mockAccountRepoForGemini
	mu         sync.Mutex
	accounts   map[int64]*Account
	onAfterGet func(id int64)
	updateCnt  int
}

func newRowLockingAccountRepoStub(accs ...*Account) *rowLockingAccountRepoStub {
	r := &rowLockingAccountRepoStub{
		accounts: make(map[int64]*Account, len(accs)),
	}
	for _, acc := range accs {
		r.accounts[acc.ID] = deepCloneTestAccount(acc)
	}
	return r
}

func deepCloneTestAccount(acc *Account) *Account {
	if acc == nil {
		return nil
	}
	raw, err := json.Marshal(acc)
	if err != nil {
		panic(err)
	}
	var cloned Account
	if err := json.Unmarshal(raw, &cloned); err != nil {
		panic(err)
	}
	return &cloned
}

func (r *rowLockingAccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	acc, ok := r.accounts[id]
	var cloned *Account
	if ok {
		cloned = deepCloneTestAccount(acc)
	}
	hook := r.onAfterGet
	r.mu.Unlock()
	if !ok {
		return nil, ErrAccountNotFound
	}
	if hook != nil {
		hook(id)
	}
	return cloned, nil
}

func (r *rowLockingAccountRepoStub) Update(ctx context.Context, account *Account) error {
	return r.UpdateWithAccountBillingSettings(ctx, account, nil, nil, account.RateMultiplier)
}

func (r *rowLockingAccountRepoStub) UpdateWithAccountBillingSettings(
	ctx context.Context,
	account *Account,
	_ *bool,
	_ *bool,
	_ *float64,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.accounts[account.ID]
	if !ok {
		return ErrAccountNotFound
	}
	next := deepCloneTestAccount(account)
	if policy, hasPolicy := AccountCredentialsUpdatePolicyFromContext(ctx); hasPolicy && policy.NeedsRowLockMerge() {
		merged, err := ApplyAccountCredentialsUpdatePolicyForAccount(next, next.Credentials, current.Credentials, policy)
		if err != nil {
			return err
		}
		next.Credentials = merged
		account.Credentials = cloneCredentialMapDeep(merged)
	}
	// Preserve server-managed upstream_model_metadata just like account_repo.go.
	if next.Extra == nil {
		next.Extra = map[string]any{}
	}
	delete(next.Extra, UpstreamModelMetadataExtraKey)
	if meta, exists := current.Extra[UpstreamModelMetadataExtraKey]; exists {
		next.Extra[UpstreamModelMetadataExtraKey] = deepCloneCredentialValue(meta)
	}
	r.accounts[account.ID] = deepCloneTestAccount(next)
	r.updateCnt++
	return nil
}

func (r *rowLockingAccountRepoStub) ListShadowsByParent(_ context.Context, _ int64) ([]*Account, error) {
	return nil, nil
}

func (r *rowLockingAccountRepoStub) stored(id int64) *Account {
	r.mu.Lock()
	defer r.mu.Unlock()
	return deepCloneTestAccount(r.accounts[id])
}

func TestAdminAccountUpdate_LegacyFullObjectPUTOmitsModelMappingDeletesIt(t *testing.T) {
	ctx := context.Background()

	t.Run("normal apikey full-object PUT without preserve flags deletes omitted mappings while keeping api_key", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       410,
			Name:     "legacy-apikey",
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Status:   StatusActive,
			Credentials: map[string]any{
				"api_key":               "sk-keep",
				"base_url":              "https://old.example.com",
				"model_mapping":         allSevenGPTImageMappingsWithAlias(),
				"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 410, &UpdateAccountInput{
			Credentials: map[string]any{
				"base_url": "https://new.example.com",
			},
		})
		require.NoError(t, err)
		require.Equal(t, "sk-keep", updated.Credentials["api_key"])
		require.Equal(t, "https://new.example.com", updated.Credentials["base_url"])
		require.NotContains(t, updated.Credentials, "model_mapping")
		require.NotContains(t, updated.Credentials, "compact_model_mapping")
	})

	t.Run("spark shadow full-object PUT without preserve flag deletes omitted model_mapping", func(t *testing.T) {
		repo := newSparkShadowRepoStub()
		svc := &adminServiceImpl{accountRepo: repo}
		parentID := int64(1)
		shadow := &Account{
			Name:            "spark-shadow-legacy",
			Platform:        PlatformOpenAI,
			Type:            AccountTypeOAuth,
			Status:          StatusActive,
			ParentAccountID: &parentID,
			QuotaDimension:  QuotaDimensionSpark,
			Credentials: map[string]any{
				"model_mapping":         map[string]any{"gpt-image-1": "gpt-image-1"},
				"compact_model_mapping": map[string]any{"gpt-5.3-codex-spark": "gpt-5.3-codex-spark-compact"},
			},
		}
		require.NoError(t, repo.Create(ctx, shadow))

		updated, err := svc.UpdateAccount(ctx, shadow.ID, &UpdateAccountInput{
			Credentials: map[string]any{
				"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
			},
		})
		require.NoError(t, err)
		require.NotContains(t, updated.Credentials, "model_mapping")
		require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, updated.Credentials["compact_model_mapping"])
	})

	t.Run("normal account empty credentials {} skips credential overwrite", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       411,
			Name:     "empty-creds-normal",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":  "at-keep",
				"plan_type":     "plus",
				"model_mapping": allSevenGPTImageMappingsWithAlias(),
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 411, &UpdateAccountInput{
			Name:        "renamed",
			Credentials: map[string]any{},
		})
		require.NoError(t, err)
		require.Equal(t, "renamed", updated.Name)
		require.Equal(t, "at-keep", updated.Credentials["access_token"])
		require.Equal(t, "plus", updated.Credentials["plan_type"])
		require.Equal(t, allSevenGPTImageMappingsWithAlias(), updated.Credentials["model_mapping"])
	})
}

func TestAdminAccountUpdate_UnrelatedAndPartialCredsPreservesGPTImageMappings(t *testing.T) {
	ctx := context.Background()
	initialMeta := map[string]any{
		"source": "upstream",
		"models": map[string]any{
			"gpt-5.4": map[string]any{"id": "gpt-5.4", "context_window": float64(200000)},
		},
	}

	t.Run("unrelated field + stale extra snapshot preserves model_mapping and upstream_model_metadata", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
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
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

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

	t.Run("updating non-mapping credential fields with preserve flags keeps existing mappings", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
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
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 402, &UpdateAccountInput{
			Credentials: map[string]any{
				"plan_type": "pro",
			},
			PreserveModelMapping:        true,
			PreserveCompactModelMapping: true,
		})
		require.NoError(t, err)
		require.Equal(t, "pro", updated.Credentials["plan_type"])
		require.Equal(t, "at-secret", updated.Credentials["access_token"])
		require.Equal(t, "rt-secret", updated.Credentials["refresh_token"])
		require.Equal(t, allSevenGPTImageMappingsWithAlias(), updated.Credentials["model_mapping"])
		require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, updated.Credentials["compact_model_mapping"])
	})

	t.Run("conflicting preserve flag with explicit credentials.model_mapping fails closed with 400", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:          405,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Credentials: map[string]any{"access_token": "at-secret"},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		_, err := svc.UpdateAccount(ctx, 405, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
			},
			PreserveModelMapping: true,
		})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
	})
}

func TestAdminAccountUpdate_DeleteLastNonMappingCredentialKey(t *testing.T) {
	ctx := context.Background()

	t.Run("antigravity oauth clears antigravity_project_id via DeleteCredentialKeys while preserving model_mapping and tokens", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       420,
			Name:     "ag-oauth",
			Platform: PlatformAntigravity,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":           "ag-at",
				"refresh_token":          "ag-rt",
				"antigravity_project_id": "configured-project",
				"model_mapping": map[string]any{
					"gemini-2.5-flash": "gemini-2.5-flash",
				},
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 420, &UpdateAccountInput{
			DeleteCredentialKeys: []string{"antigravity_project_id"},
		})
		require.NoError(t, err)
		require.NotContains(t, updated.Credentials, "antigravity_project_id")
		require.Equal(t, "ag-at", updated.Credentials["access_token"])
		require.Equal(t, "ag-rt", updated.Credentials["refresh_token"])
		require.Equal(t, map[string]any{"gemini-2.5-flash": "gemini-2.5-flash"}, updated.Credentials["model_mapping"])

		persisted := repo.stored(420)
		require.NotContains(t, persisted.Credentials, "antigravity_project_id")
		require.Equal(t, map[string]any{"gemini-2.5-flash": "gemini-2.5-flash"}, persisted.Credentials["model_mapping"])
	})

	t.Run("openai oauth clears plan_type and grok oauth clears base_url/header_overrides cleanly", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(
			&Account{
				ID:       421,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Status:   StatusActive,
				Credentials: map[string]any{
					"access_token":  "oa-at",
					"plan_type":     "plus",
					"model_mapping": allSevenGPTImageMappingsWithAlias(),
				},
			},
			&Account{
				ID:       422,
				Platform: PlatformGrok,
				Type:     AccountTypeOAuth,
				Status:   StatusActive,
				Credentials: map[string]any{
					"access_token":            "gk-at",
					"base_url":                "https://custom-grok.example.com",
					"header_override_enabled": true,
					"header_overrides":        map[string]any{"x-custom": "1"},
					"model_mapping":           map[string]any{"friendly": "grok-4.7"},
				},
			},
		)
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		oaUpdated, err := svc.UpdateAccount(ctx, 421, &UpdateAccountInput{
			DeleteCredentialKeys: []string{"plan_type"},
		})
		require.NoError(t, err)
		require.NotContains(t, oaUpdated.Credentials, "plan_type")
		require.Equal(t, "oa-at", oaUpdated.Credentials["access_token"])
		require.Equal(t, allSevenGPTImageMappingsWithAlias(), oaUpdated.Credentials["model_mapping"])

		gkUpdated, err := svc.UpdateAccount(ctx, 422, &UpdateAccountInput{
			DeleteCredentialKeys: []string{"base_url", "header_override_enabled", "header_overrides"},
		})
		require.NoError(t, err)
		require.NotContains(t, gkUpdated.Credentials, "base_url")
		require.NotContains(t, gkUpdated.Credentials, "header_override_enabled")
		require.NotContains(t, gkUpdated.Credentials, "header_overrides")
		require.Equal(t, "gk-at", gkUpdated.Credentials["access_token"])
		require.Equal(t, map[string]any{"friendly": "grok-4.7"}, gkUpdated.Credentials["model_mapping"])
	})

	t.Run("rejects deleting sensitive credential keys and non-mapping keys on spark shadow", func(t *testing.T) {
		parentID := int64(1)
		repo := newRowLockingAccountRepoStub(
			&Account{
				ID:          423,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Credentials: map[string]any{"access_token": "tok"},
			},
			&Account{
				ID:              424,
				Platform:        PlatformOpenAI,
				Type:            AccountTypeOAuth,
				Status:          StatusActive,
				ParentAccountID: &parentID,
				QuotaDimension:  QuotaDimensionSpark,
				Credentials:     map[string]any{"model_mapping": map[string]any{"gpt-image-1": "gpt-image-1"}},
			},
		)
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		_, err := svc.UpdateAccount(ctx, 423, &UpdateAccountInput{
			DeleteCredentialKeys: []string{"access_token"},
		})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))

		_, err = svc.UpdateAccount(ctx, 424, &UpdateAccountInput{
			DeleteCredentialKeys: []string{"base_url"},
		})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
	})
}

func TestAdminAccountUpdate_ConcurrentBarrierPreservesLatestMappings(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent B adds 7 gpt-image-* keys between A GetByID and row-locked Update", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       430,
			Name:     "initial",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":  "tok-v1",
				"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		aRead := make(chan struct{})
		bCommitted := make(chan struct{})
		var tripped atomic.Bool
		repo.onAfterGet = func(id int64) {
			if id == 430 && tripped.CompareAndSwap(false, true) {
				close(aRead)
				<-bCommitted
			}
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.UpdateAccount(ctx, 430, &UpdateAccountInput{
				Name: "renamed-by-A",
			})
			errCh <- err
		}()

		<-aRead
		_, err := svc.UpdateAccount(ctx, 430, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": allSevenGPTImageMappingsWithAlias(),
			},
		})
		require.NoError(t, err)
		close(bCommitted)

		require.NoError(t, <-errCh)
		persisted := repo.stored(430)
		require.Equal(t, "renamed-by-A", persisted.Name)
		require.Equal(t, allSevenGPTImageMappingsWithAlias(), persisted.Credentials["model_mapping"])
	})

	t.Run("preserve flag does not resurrect mapping concurrently deleted by B", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       431,
			Name:     "initial",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":  "tok-v1",
				"plan_type":     "plus",
				"model_mapping": allSevenGPTImageMappingsWithAlias(),
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		aRead := make(chan struct{})
		bCommitted := make(chan struct{})
		var tripped atomic.Bool
		repo.onAfterGet = func(id int64) {
			if id == 431 && tripped.CompareAndSwap(false, true) {
				close(aRead)
				<-bCommitted
			}
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.UpdateAccount(ctx, 431, &UpdateAccountInput{
				Credentials:                 map[string]any{"plan_type": "pro"},
				PreserveModelMapping:        true,
				PreserveCompactModelMapping: true,
			})
			errCh <- err
		}()

		<-aRead
		_, err := svc.UpdateAccount(ctx, 431, &UpdateAccountInput{
			Credentials: map[string]any{
				"plan_type":     "plus",
				"model_mapping": map[string]any{},
			},
		})
		require.NoError(t, err)
		close(bCommitted)

		require.NoError(t, <-errCh)
		persisted := repo.stored(431)
		require.Equal(t, "pro", persisted.Credentials["plan_type"])
		require.NotContains(t, persisted.Credentials, "model_mapping", "deleted mapping must not be resurrected from stale A snapshot")
	})
}

func TestAdminAccountUpdate_AppendModelMappingsPreservesConcurrentAliases(t *testing.T) {
	ctx := context.Background()

	t.Run("sync-only append merges into latest DB mapping without overwriting concurrent alias or resurrecting deleted key", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       440,
			Name:     "sync-oauth",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token": "tok",
				"model_mapping": map[string]any{
					"gpt-5.4":    "gpt-5.4",
					"stale-old":  "stale-old",
					"img-custom": "gpt-image-1",
				},
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		aRead := make(chan struct{})
		bCommitted := make(chan struct{})
		var tripped atomic.Bool
		repo.onAfterGet = func(id int64) {
			if id == 440 && tripped.CompareAndSwap(false, true) {
				close(aRead)
				<-bCommitted
			}
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.UpdateAccount(ctx, 440, &UpdateAccountInput{
				Name: "after-sync",
				AppendModelMappings: map[string]string{
					"gpt-6-astra": "gpt-6-astra",
					"img-custom":  "img-custom", // existing concurrent alias must win
				},
			})
			errCh <- err
		}()

		<-aRead
		// Concurrent B removes stale-old, updates img-custom alias, and adds all 7 gpt-image-* keys.
		_, err := svc.UpdateAccount(ctx, 440, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": allSevenGPTImageMappingsWithAlias(),
			},
		})
		require.NoError(t, err)
		close(bCommitted)

		require.NoError(t, <-errCh)
		persisted := repo.stored(440)
		require.Equal(t, "after-sync", persisted.Name)
		gotMapping, ok := persisted.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		expected := allSevenGPTImageMappingsWithAlias()
		expected["gpt-6-astra"] = "gpt-6-astra"
		require.Equal(t, expected, gotMapping)
		require.NotContains(t, gotMapping, "stale-old")
	})

	t.Run("rejects invalid append_model_mappings and conflict with credentials.model_mapping", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:          441,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Credentials: map[string]any{"access_token": "tok"},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		_, err := svc.UpdateAccount(ctx, 441, &UpdateAccountInput{
			AppendModelMappings: map[string]string{"gpt-6-astra": "gpt-*"},
		})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))

		_, err = svc.UpdateAccount(ctx, 441, &UpdateAccountInput{
			Credentials:         map[string]any{"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"}},
			AppendModelMappings: map[string]string{"gpt-6-astra": "gpt-6-astra"},
		})
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
	})
}

func TestAdminAccountUpdate_ExplicitDeleteAndClearGPTImageMappings(t *testing.T) {
	ctx := context.Background()

	t.Run("deleting one gpt-image-* model persists cleanly without resurrection", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       403,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":  "at-secret",
				"refresh_token": "rt-secret",
				"model_mapping": allSevenGPTImageMappingsWithAlias(),
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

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

	t.Run("explicit empty model_mapping {} clears restriction while PreserveCompactModelMapping keeps compact mapping", func(t *testing.T) {
		repo := newRowLockingAccountRepoStub(&Account{
			ID:       404,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":          "at-secret",
				"refresh_token":         "rt-secret",
				"model_mapping":         allSevenGPTImageMappingsWithAlias(),
				"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
			},
		})
		svc := &adminServiceImpl{accountRepo: repo, accountBillingRepo: repo}

		updated, err := svc.UpdateAccount(ctx, 404, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": map[string]any{},
			},
			PreserveCompactModelMapping: true,
		})
		require.NoError(t, err)
		require.Equal(t, "at-secret", updated.Credentials["access_token"])
		require.Equal(t, "rt-secret", updated.Credentials["refresh_token"])
		require.NotContains(t, updated.Credentials, "model_mapping")
		require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, updated.Credentials["compact_model_mapping"])
	})

	t.Run("spark shadow preserves model_mapping with PreserveModelMapping and clears on explicit empty {}", func(t *testing.T) {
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
			PreserveModelMapping: true,
		})
		require.NoError(t, err)
		require.Equal(t, map[string]any{"gpt-image-1": "gpt-image-1"}, updatedCompact.Credentials["model_mapping"])
		require.Equal(t, map[string]any{"gpt-5.3-codex-spark": "gpt-5.3-codex-spark-compact"}, updatedCompact.Credentials["compact_model_mapping"])

		cleared, err := svc.UpdateAccount(ctx, shadow.ID, &UpdateAccountInput{
			Credentials: map[string]any{
				"model_mapping": map[string]any{},
			},
			PreserveCompactModelMapping: true,
		})
		require.NoError(t, err)
		require.NotContains(t, cleared.Credentials, "model_mapping")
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
