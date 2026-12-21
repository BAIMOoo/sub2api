package repository

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBulkUpdate_DoesNotTouchModelMappingUnlessExplicitlyProvided(t *testing.T) {
	t.Run("priority and extra bulk update never updates credentials column", func(t *testing.T) {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(2)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)
		priority := 7

		rows, err := repo.BulkUpdate(context.Background(), []int64{10, 11}, service.AccountBulkUpdate{
			Priority: &priority,
			Extra:    map[string]any{"openai_passthrough": false},
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), rows)
		require.GreaterOrEqual(t, len(exec.execQueries), 1)
		query := normalizeSQLWhitespace(exec.execQueries[0])
		require.NotContains(t, query, "credentials =")
	})

	t.Run("non-mapping credential bulk update merges JSONB top-level keys without model_mapping", func(t *testing.T) {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(1)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)

		rows, err := repo.BulkUpdate(context.Background(), []int64{10}, service.AccountBulkUpdate{
			Credentials: map[string]any{"intercept_warmup_requests": true},
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), rows)
		require.GreaterOrEqual(t, len(exec.execQueries), 1)
		query := normalizeSQLWhitespace(exec.execQueries[0])
		require.Contains(t, query, "COALESCE(credentials, '{}'::jsonb) ||")
		payload, ok := exec.execArgs[0][0].([]byte)
		require.True(t, ok)
		require.Equal(t, `{"intercept_warmup_requests":true}`, string(payload))
		require.NotContains(t, string(payload), "model_mapping")
	})
}

func testSevenGPTImageMappings() map[string]any {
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

func TestAccountRepoUpdate_ConcurrentModelMappingPreservation(t *testing.T) {
	probeColumns := []string{
		"identity_unchanged", "ollama_group_unchanged", "ollama_proxy_unchanged",
		"enabled", "rate_sync_enabled", "snapshot",
		"ollama_session", "ollama_auto", "ollama_snapshot",
		"opencode_group_unchanged", "opencode_auto", "opencode_snapshot",
		"grok_observed_models", "upstream_model_metadata",
	}

	t.Run("unrelated name edit with KeepExistingCredentials reads concurrent M1 under FOR NO KEY UPDATE", func(t *testing.T) {
		var stateMu sync.Mutex
		dbCredentials := map[string]any{
			"access_token":  "tok-v1",
			"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
		}
		aLoadedStale := make(chan struct{})
		bCommittedM1 := make(chan struct{})

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
		t.Cleanup(func() { _ = client.Close() })
		repo := newAccountRepositoryWithSQL(client, db, nil)

		// Goroutine B commits M1 with 7 gpt-image-* keys + alias after A loaded stale M0.
		doneB := make(chan struct{})
		go func() {
			defer close(doneB)
			<-aLoadedStale
			stateMu.Lock()
			dbCredentials = map[string]any{
				"access_token":  "tok-v2-refreshed",
				"model_mapping": testSevenGPTImageMappings(),
			}
			stateMu.Unlock()
			close(bCommittedM1)
		}()

		// Request A reads stale M0 before the lock, then waits for B to commit M1.
		staleAccount := &service.Account{
			ID:       701,
			Name:     "renamed-by-A",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":  "tok-v1",
				"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
			},
			Extra:       map[string]any{},
			Concurrency: 1,
			Priority:    1,
			Status:      service.StatusActive,
			Schedulable: true,
		}
		close(aLoadedStale)
		<-bCommittedM1
		<-doneB

		stateMu.Lock()
		committedM1JSON, err := json.Marshal(dbCredentials)
		stateMu.Unlock()
		require.NoError(t, err)

		mock.ExpectBegin()
		mock.ExpectQuery(`(?s)SELECT\s+credentials\s+FROM\s+accounts\s+WHERE\s+id\s*=\s*\$1\s+AND\s+deleted_at\s+IS\s+NULL\s+FOR\s+NO\s+KEY\s+UPDATE`).
			WithArgs(int64(701)).
			WillReturnRows(sqlmock.NewRows([]string{"credentials"}).AddRow(committedM1JSON))
		mock.ExpectQuery(`(?s)`+regexp.QuoteMeta("SELECT")+`.*`+regexp.QuoteMeta("FOR NO KEY UPDATE")).
			WithArgs(int64(701), service.PlatformOpenAI, service.AccountTypeOAuth, string(committedM1JSON), nil).
			WillReturnRows(sqlmock.NewRows(probeColumns).AddRow(true, false, true, nil, nil, nil, nil, nil, nil, false, nil, nil, nil, nil))
		mock.ExpectExec(`(?s)UPDATE .*accounts.*SET.*WHERE .*id.*`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`(?s)SELECT .* FROM "accounts" WHERE "id" = \$1`).
			WithArgs(int64(701)).
			WillReturnRows(updatedAccountRows(701, `{}`))
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO scheduler_outbox")).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		writeCtx := service.WithAccountCredentialsUpdatePolicy(context.Background(), service.AccountCredentialsUpdatePolicy{
			KeepExistingCredentials: true,
		})
		require.NoError(t, repo.UpdateWithAccountBillingSettings(writeCtx, staleAccount, nil, nil, nil))
		require.Equal(t, "tok-v2-refreshed", staleAccount.Credentials["access_token"])
		require.Equal(t, testSevenGPTImageMappings(), staleAccount.Credentials["model_mapping"])
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("partial cred edit with PreserveModelMapping keeps concurrent M1, rotated token, and does not resurrect deleted compact mapping", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
		t.Cleanup(func() { _ = client.Close() })
		repo := newAccountRepositoryWithSQL(client, db, nil)

		lockedDBJSON, err := json.Marshal(map[string]any{
			"access_token":  "tok-rotated-by-B",
			"plan_type":     "plus",
			"model_mapping": testSevenGPTImageMappings(),
			// compact_model_mapping was concurrently deleted by B
		})
		require.NoError(t, err)

		expectedMergedJSON, err := json.Marshal(map[string]any{
			"access_token":  "tok-rotated-by-B",
			"plan_type":     "pro",
			"model_mapping": testSevenGPTImageMappings(),
		})
		require.NoError(t, err)

		mock.ExpectBegin()
		mock.ExpectQuery(`(?s)SELECT\s+credentials\s+FROM\s+accounts\s+WHERE\s+id\s*=\s*\$1\s+AND\s+deleted_at\s+IS\s+NULL\s+FOR\s+NO\s+KEY\s+UPDATE`).
			WithArgs(int64(702)).
			WillReturnRows(sqlmock.NewRows([]string{"credentials"}).AddRow(lockedDBJSON))
		mock.ExpectQuery(`(?s)`+regexp.QuoteMeta("SELECT")+`.*`+regexp.QuoteMeta("FOR NO KEY UPDATE")).
			WithArgs(int64(702), service.PlatformOpenAI, service.AccountTypeOAuth, string(expectedMergedJSON), nil).
			WillReturnRows(sqlmock.NewRows(probeColumns).AddRow(false, false, true, nil, nil, nil, nil, nil, nil, false, nil, nil, nil, nil))
		mock.ExpectExec(`(?s)UPDATE .*accounts.*SET.*WHERE .*id.*`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`(?s)SELECT .* FROM "accounts" WHERE "id" = \$1`).
			WithArgs(int64(702)).
			WillReturnRows(updatedAccountRows(702, `{}`))
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO scheduler_outbox")).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		account := &service.Account{
			ID:       702,
			Name:     "plan-edit",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":          "tok-stale",
				"plan_type":             "pro",
				"model_mapping":         map[string]any{"gpt-5.4": "gpt-5.4"},
				"compact_model_mapping": map[string]any{"gpt-5.4": "stale-compact"},
			},
			Extra:       map[string]any{},
			Concurrency: 1,
			Priority:    1,
			Status:      service.StatusActive,
			Schedulable: true,
		}
		writeCtx := service.WithAccountCredentialsUpdatePolicy(context.Background(), service.AccountCredentialsUpdatePolicy{
			PreserveModelMapping:        true,
			PreserveCompactModelMapping: true,
		})
		require.NoError(t, repo.UpdateWithAccountBillingSettings(writeCtx, account, nil, nil, nil))
		require.Equal(t, "pro", account.Credentials["plan_type"])
		require.Equal(t, "tok-rotated-by-B", account.Credentials["access_token"])
		require.Equal(t, testSevenGPTImageMappings(), account.Credentials["model_mapping"])
		require.NotContains(t, account.Credentials, "compact_model_mapping")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("AppendModelMappings and DeleteCredentialKeys execute atomically against locked DB credentials", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
		t.Cleanup(func() { _ = client.Close() })
		repo := newAccountRepositoryWithSQL(client, db, nil)

		lockedDBJSON, err := json.Marshal(map[string]any{
			"access_token":           "ag-fresh",
			"antigravity_project_id": "configured-project",
			"model_mapping": map[string]any{
				"img-custom":  "gpt-image-2.6-sunburst",
				"gpt-image-1": "gpt-image-1",
			},
		})
		require.NoError(t, err)

		expectedMergedJSON, err := json.Marshal(map[string]any{
			"access_token": "ag-fresh",
			"model_mapping": map[string]any{
				"gpt-6-astra": "gpt-6-astra",
				"gpt-image-1": "gpt-image-1",
				"img-custom":  "gpt-image-2.6-sunburst",
			},
		})
		require.NoError(t, err)

		mock.ExpectBegin()
		mock.ExpectQuery(`(?s)SELECT\s+credentials\s+FROM\s+accounts\s+WHERE\s+id\s*=\s*\$1\s+AND\s+deleted_at\s+IS\s+NULL\s+FOR\s+NO\s+KEY\s+UPDATE`).
			WithArgs(int64(703)).
			WillReturnRows(sqlmock.NewRows([]string{"credentials"}).AddRow(lockedDBJSON))
		mock.ExpectQuery(`(?s)`+regexp.QuoteMeta("SELECT")+`.*`+regexp.QuoteMeta("FOR NO KEY UPDATE")).
			WithArgs(int64(703), service.PlatformAntigravity, service.AccountTypeOAuth, string(expectedMergedJSON), nil).
			WillReturnRows(sqlmock.NewRows(probeColumns).AddRow(false, false, true, nil, nil, nil, nil, nil, nil, false, nil, nil, nil, nil))
		mock.ExpectExec(`(?s)UPDATE .*accounts.*SET.*WHERE .*id.*`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`(?s)SELECT .* FROM "accounts" WHERE "id" = \$1`).
			WithArgs(int64(703)).
			WillReturnRows(updatedAccountRows(703, `{}`))
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO scheduler_outbox")).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		account := &service.Account{
			ID:          703,
			Name:        "ag-clear-and-sync",
			Platform:    service.PlatformAntigravity,
			Type:        service.AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "ag-stale"},
			Extra:       map[string]any{},
			Concurrency: 1,
			Priority:    1,
			Status:      service.StatusActive,
			Schedulable: true,
		}
		writeCtx := service.WithAccountCredentialsUpdatePolicy(context.Background(), service.AccountCredentialsUpdatePolicy{
			KeepExistingCredentials: true,
			DeleteCredentialKeys:    []string{"antigravity_project_id"},
			AppendModelMappings: map[string]string{
				"gpt-6-astra": "gpt-6-astra",
				"img-custom":  "img-custom",
			},
		})
		require.NoError(t, repo.UpdateWithAccountBillingSettings(writeCtx, account, nil, nil, nil))
		require.NotContains(t, account.Credentials, "antigravity_project_id")
		require.Equal(t, "ag-fresh", account.Credentials["access_token"])
		require.Equal(t, map[string]any{
			"gpt-6-astra": "gpt-6-astra",
			"gpt-image-1": "gpt-image-1",
			"img-custom":  "gpt-image-2.6-sunburst",
		}, account.Credentials["model_mapping"])
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("legacy full-object PUT without policy does not restore omitted model_mapping", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
		t.Cleanup(func() { _ = client.Close() })
		repo := newAccountRepositoryWithSQL(client, db, nil)

		legacyCreds := `{"api_key":"sk-keep","base_url":"https://legacy.example.com"}`
		mock.ExpectBegin()
		// Notice: NO SELECT credentials FOR NO KEY UPDATE query is issued when policy is absent.
		mock.ExpectQuery(`(?s)`+regexp.QuoteMeta("SELECT")+`.*`+regexp.QuoteMeta("FOR NO KEY UPDATE")).
			WithArgs(int64(704), service.PlatformOpenAI, service.AccountTypeAPIKey, legacyCreds, nil).
			WillReturnRows(sqlmock.NewRows(probeColumns).AddRow(false, false, true, nil, nil, nil, nil, nil, nil, false, nil, nil, nil, nil))
		mock.ExpectExec(`(?s)UPDATE .*accounts.*SET.*WHERE .*id.*`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`(?s)SELECT .* FROM "accounts" WHERE "id" = \$1`).
			WithArgs(int64(704)).
			WillReturnRows(updatedAccountRows(704, `{}`))
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO scheduler_outbox")).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		account := &service.Account{
			ID:       704,
			Name:     "legacy-put",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "sk-keep",
				"base_url": "https://legacy.example.com",
			},
			Extra:       map[string]any{},
			Concurrency: 1,
			Priority:    1,
			Status:      service.StatusActive,
			Schedulable: true,
		}
		require.NoError(t, repo.UpdateWithAccountBillingSettings(context.Background(), account, nil, nil, nil))
		require.NotContains(t, account.Credentials, "model_mapping")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
