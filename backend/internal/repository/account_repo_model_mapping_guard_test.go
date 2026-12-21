package repository

import (
	"context"
	"encoding/json"
	"testing"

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

	t.Run("explicit model_mapping bulk update preserves all 7 gpt-image-* keys", func(t *testing.T) {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(1)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)
		mappings := map[string]any{
			"gpt-image-1":            "gpt-image-1",
			"gpt-image-1.5":          "gpt-image-1.5",
			"gpt-image-2":            "gpt-image-2",
			"gpt-image-2.5-flare":    "gpt-image-2.5-flare",
			"gpt-image-2.5-sunburst": "gpt-image-2.5-sunburst",
			"gpt-image-2.6-flare":    "gpt-image-2.6-flare",
			"gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst",
		}

		rows, err := repo.BulkUpdate(context.Background(), []int64{10}, service.AccountBulkUpdate{
			Credentials: map[string]any{"model_mapping": mappings},
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), rows)
		query := normalizeSQLWhitespace(exec.execQueries[0])
		require.Contains(t, query, "COALESCE(credentials, '{}'::jsonb) ||")
		payload, ok := exec.execArgs[0][0].([]byte)
		require.True(t, ok)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(payload, &decoded))
		require.Equal(t, mappings, decoded["model_mapping"])
	})
}
