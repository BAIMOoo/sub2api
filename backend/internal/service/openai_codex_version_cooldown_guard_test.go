//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRateLimitService_HandleUpstreamError_CodexClientVersionMismatchSkipsCooldownAndFailover(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "explicit client version too old",
			body: `{"detail":"Your Codex client version 0.158.0 is too old for this model. Please upgrade Codex to 0.166.0 or newer."}`,
		},
		{
			name: "plan-gated phrase combined with explicit version requirement",
			body: `{"detail":"The 'gpt-6.2-sol' model is not supported when using Codex with a ChatGPT account. Minimum client version 0.166.0 is required."}`,
		},
		{
			name: "structured unsupported client version error",
			body: `{"error":{"type":"invalid_request_error","message":"Unsupported client version; please update Codex client."}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			previous := slog.Default()
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			repo := &modelNotFoundAccountRepoStub{}
			svc := &RateLimitService{accountRepo: repo}
			account := openAICodexPlanGatedOAuthAccount()

			handled := svc.HandleUpstreamError(
				context.Background(),
				account,
				http.StatusBadRequest,
				http.Header{},
				[]byte(tc.body),
				"gpt-6.2-sol",
			)

			require.False(t, handled, "explicit client-version 400 must not trigger account failover")
			require.Empty(t, repo.modelRateLimitCalls, "explicit client-version 400 must not cool down the account")
			require.Zero(t, repo.tempCalls)
			require.Contains(t, logs.String(), "codex_client_version_mismatch_cooldown_skipped")
		})
	}
}

func TestRateLimitService_HandleUpstreamError_CodexFixedHTTPVersionLagFromAccountMetadataSkipsCooldown(t *testing.T) {
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	repo := &modelNotFoundAccountRepoStub{}
	svc := &RateLimitService{accountRepo: repo}
	account := openAICodexPlanGatedOAuthAccount()
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Source:   "upstream",
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
		Models: map[string]UpstreamModelMetadata{
			"gpt-6.9-future": {
				ID:                   "gpt-6.9-future",
				MinimalClientVersion: "0.999.0",
			},
		},
	})

	handled := svc.HandleUpstreamError(
		withCodexFixedHTTPEgress(context.Background()),
		account,
		http.StatusBadRequest,
		http.Header{},
		[]byte(`{"detail":"The 'gpt-6.9-future' model is not supported when using Codex with a ChatGPT account."}`),
		"gpt-6.9-future",
	)

	require.False(t, handled, "known fixed-HTTP version lag must not trigger pool failover")
	require.Empty(t, repo.modelRateLimitCalls, "known fixed-HTTP version lag must not cool down the account")
	require.Zero(t, repo.tempCalls)
	require.Contains(t, logs.String(), "codex_fixed_http_client_version_lag_cooldown_skipped")
	require.Contains(t, logs.String(), "minimal_client_version=0.999.0")
	require.Contains(t, logs.String(), "source=account_metadata")
}

func TestRateLimitService_HandleUpstreamError_CodexFixedHTTPVersionLagFromBundledManifestViaMapping(t *testing.T) {
	account := openAICodexPlanGatedOAuthAccount()
	account.Credentials["model_mapping"] = map[string]any{"sol-alias": "gpt-6.2-sol"}

	minVersion, source := codexModelMinimalClientVersion(account, "sol-alias", "gpt-6.2-sol")
	require.Equal(t, "0.166.0", minVersion)
	require.Equal(t, "bundled_manifest", source)
	require.True(t, codexVersionLagsRequirement("0.158.0", minVersion))
	require.False(t, codexVersionLagsRequirement("0.177.3", minVersion))

	// Simulate a pinned egress version below 0.166.0 so HandleUpstreamError
	// unconditionally exercises the bundled_manifest skip path without an account snapshot.
	previousPinned := codexPinnedEgressVersion
	codexPinnedEgressVersion = func() string { return "0.158.0" }
	t.Cleanup(func() { codexPinnedEgressVersion = previousPinned })

	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	repo := &modelNotFoundAccountRepoStub{}
	svc := &RateLimitService{accountRepo: repo}
	handled := svc.HandleUpstreamError(
		withCodexFixedHTTPEgress(context.Background()),
		account,
		http.StatusBadRequest,
		http.Header{},
		[]byte(`{"detail":"The 'gpt-6.2-sol' model is not supported when using Codex with a ChatGPT account."}`),
		"sol-alias",
	)
	require.False(t, handled)
	require.Empty(t, repo.modelRateLimitCalls)
	require.Contains(t, logs.String(), "source=bundled_manifest")
}

func TestIsOpenAICodexClientVersionMismatchError_StructuredJSONIgnoresNonErrorFields(t *testing.T) {
	body := []byte(`{"error":{"type":"invalid_request_error","message":"Invalid input field"},"echo":"please update codex"}`)
	require.False(t, isOpenAICodexClientVersionMismatchError(http.StatusBadRequest, body))

	plainText := []byte("Your Codex client version is too old; please upgrade Codex.")
	require.True(t, isOpenAICodexClientVersionMismatchError(http.StatusBadRequest, plainText))
}

func TestRateLimitService_HandleUpstreamError_CodexVersionLagSkipsTempUnschedulableRules(t *testing.T) {
	repo := &modelNotFoundAccountRepoStub{}
	svc := &RateLimitService{accountRepo: repo}
	account := openAICodexPlanGatedOAuthAccount()
	account.Credentials["temp_unschedulable_enabled"] = true
	account.Credentials["temp_unschedulable_rules"] = []any{
		map[string]any{
			"error_code":       http.StatusBadRequest,
			"keywords":         []any{"not supported", "upgrade codex"},
			"duration_minutes": 30,
		},
	}
	require.True(t, account.IsTempUnschedulableEnabled())
	require.Len(t, account.GetTempUnschedulableRules(), 1)
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Source:   "upstream",
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
		Models: map[string]UpstreamModelMetadata{
			"gpt-6.9-future": {
				ID:                   "gpt-6.9-future",
				MinimalClientVersion: "0.999.0",
			},
		},
	})

	// Explicit client-version 400 (Guard 1) must bypass 400 temp_unschedulable_rules
	// across HandleUpstreamError, HandleTempUnschedulable, and CheckErrorPolicy.
	explicitBody := []byte(`{"detail":"Please upgrade Codex to 0.166.0 or newer."}`)
	fixedCtx := withCodexFixedHTTPEgress(context.Background())
	handled := svc.HandleUpstreamError(fixedCtx, account, http.StatusBadRequest, http.Header{}, explicitBody, "gpt-6.2-sol")
	require.False(t, handled)
	require.False(t, svc.HandleTempUnschedulable(fixedCtx, account, http.StatusBadRequest, explicitBody, "gpt-6.2-sol"))
	require.Equal(t, ErrorPolicyNone, svc.CheckErrorPolicy(fixedCtx, account, http.StatusBadRequest, explicitBody, "gpt-6.2-sol"))
	require.Empty(t, repo.modelRateLimitCalls)
	require.Zero(t, repo.tempCalls)

	// Known version-lag 400 with effort/dated/prefixed alias (Guard 2) must also bypass temp_unschedulable_rules.
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Source:   "upstream",
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
		Models: map[string]UpstreamModelMetadata{
			"gpt-6.9-future": {
				ID:                   "gpt-6.9-future",
				MinimalClientVersion: "0.999.0",
			},
			"gpt-6.3-astra": {
				ID:                   "gpt-6.3-astra",
				MinimalClientVersion: "0.999.0",
			},
		},
	})
	lagBody := []byte(`{"detail":"The requested model is not supported when using Codex with a ChatGPT account."}`)
	for _, alias := range []string{
		"gpt-6.9-future-high",
		"openai/gpt-6.9-future",
		"gpt-6.3-astra",
		"gpt-6.3-astra-2026-12-11",
		"gpt-6.3-astra-2026-12-11-high",
		"gpt-6.3-astra-persistent",
		"openai/gpt-6.3-astra-2026-12-11-openai-compact",
	} {
		minVer, src := codexModelMinimalClientVersion(account, alias, "")
		require.Equal(t, "0.999.0", minVer, alias)
		require.Equal(t, "account_metadata", src, alias)
		handled = svc.HandleUpstreamError(fixedCtx, account, http.StatusBadRequest, http.Header{}, lagBody, alias)
		require.False(t, handled, alias)
		require.False(t, svc.HandleTempUnschedulable(fixedCtx, account, http.StatusBadRequest, lagBody, alias), alias)
		require.Equal(t, ErrorPolicyNone, svc.CheckErrorPolicy(fixedCtx, account, http.StatusBadRequest, lagBody, alias), alias)
		require.Empty(t, repo.modelRateLimitCalls, alias)
		require.Zero(t, repo.tempCalls, alias)
	}
}

func TestRateLimitService_HandleUpstreamError_CodexFixedHTTPGenuinePlanGatedKeepsCooldown(t *testing.T) {
	repo := &modelNotFoundAccountRepoStub{}
	svc := &RateLimitService{accountRepo: repo}
	account := openAICodexPlanGatedOAuthAccount()
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Source:   "upstream",
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
		Models: map[string]UpstreamModelMetadata{
			"gpt-6.1-sol": {
				ID:                   "gpt-6.1-sol",
				MinimalClientVersion: "0.153.0",
			},
		},
	})

	handled := svc.HandleUpstreamError(
		withCodexFixedHTTPEgress(context.Background()),
		account,
		http.StatusBadRequest,
		http.Header{},
		[]byte(`{"detail":"The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account."}`),
		"gpt-6.1-sol",
	)

	require.True(t, handled, "genuine plan-gated 400 when version satisfies Model Minimal Client Version must keep failover")
	require.Len(t, repo.modelRateLimitCalls, 1)
	require.Equal(t, "gpt-6.1-sol", repo.modelRateLimitCalls[0].scope)
	require.Equal(t, upstreamCodexPlanGatedModelReason, repo.modelRateLimitCalls[0].reason)
	require.WithinDuration(t, time.Now().Add(upstreamCodexPlanGatedModelCooldown), repo.modelRateLimitCalls[0].resetAt, 5*time.Second)
}

func TestRateLimitService_HandleUpstreamError_NonFixedHTTPKeepsPlanGatedCooldownDespiteHighMinimalVersion(t *testing.T) {
	repo := &modelNotFoundAccountRepoStub{}
	svc := &RateLimitService{accountRepo: repo}
	account := openAICodexPlanGatedOAuthAccount()
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Source:   "upstream",
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
		Models: map[string]UpstreamModelMetadata{
			"gpt-6.9-future": {
				ID:                   "gpt-6.9-future",
				MinimalClientVersion: "0.999.0",
			},
		},
	})

	// Without fixed-HTTP context marker (e.g. WebSocket / legacy transport),
	// Guard 2 does not apply because that transport does not use codexExecHTTPVersion.
	handled := svc.HandleUpstreamError(
		context.Background(),
		account,
		http.StatusBadRequest,
		http.Header{},
		[]byte(`{"detail":"The 'gpt-6.9-future' model is not supported when using Codex with a ChatGPT account."}`),
		"gpt-6.9-future",
	)

	require.True(t, handled)
	require.Len(t, repo.modelRateLimitCalls, 1)
	require.Equal(t, upstreamCodexPlanGatedModelReason, repo.modelRateLimitCalls[0].reason)
}

func TestExtractUpstreamModelCatalogCodexMinimalClientVersion(t *testing.T) {
	body := []byte(`{"models":[{"slug":"gpt-6.2-sol","display_name":"GPT-6.2-Sol","minimal_client_version":"0.166.0","context_window":500000,"input_modalities":["text"],"supported_reasoning_levels":[{"effort":"low"}]}]}`)
	models, metadata, err := extractUpstreamModelCatalog(body, false)
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-6.2-sol"}, models)
	require.Equal(t, "0.166.0", metadata["gpt-6.2-sol"].MinimalClientVersion)
}

func TestOpenAIGateway_FixedHTTP400VersionLagSurfaces400WithoutCooldownOrFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const upstream400 = `{"detail":"The 'gpt-6.9-future' model is not supported when using Codex with a ChatGPT account."}`

	for _, tc := range []struct {
		name        string
		path        string
		body        string
		passthrough bool
		call        func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error
	}{
		{
			name: "responses",
			path: "/v1/responses",
			body: `{"model":"gpt-6.9-future","input":"hi","stream":false}`,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.Forward(c.Request.Context(), c, account, body)
				return err
			},
		},
		{
			name:        "passthrough",
			path:        "/v1/responses",
			body:        `{"model":"gpt-6.9-future","input":"hi","stream":false}`,
			passthrough: true,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.Forward(c.Request.Context(), c, account, body)
				return err
			},
		},
		{
			name: "chat_completions",
			path: "/v1/chat/completions",
			body: `{"model":"gpt-6.9-future","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, body, "", "")
				return err
			},
		},
		{
			name: "chat_completions_effort_alias",
			path: "/v1/chat/completions",
			body: `{"model":"openai/gpt-6.9-future-high","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, body, "", "")
				return err
			},
		},
		{
			name: "messages",
			path: "/v1/messages",
			body: `{"model":"gpt-6.9-future","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.ForwardAsAnthropic(c.Request.Context(), c, account, body, "", "")
				return err
			},
		},
		{
			name: "messages_effort_alias",
			path: "/v1/messages",
			body: `{"model":"gpt-6.9-future-high","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.ForwardAsAnthropic(c.Request.Context(), c, account, body, "", "")
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &modelNotFoundAccountRepoStub{}
			rateLimit := &RateLimitService{accountRepo: repo}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(upstream400)),
			}}
			svc := &OpenAIGatewayService{
				cfg:              &config.Config{},
				accountRepo:      repo,
				httpUpstream:     upstream,
				rateLimitService: rateLimit,
			}
			account := codexBodyEncodingTestAccount(158)
			account.Extra = map[string]any{
				"openai_oauth_passthrough": tc.passthrough,
			}
			account.Credentials["temp_unschedulable_enabled"] = true
			account.Credentials["temp_unschedulable_rules"] = []any{
				map[string]any{
					"error_code":       http.StatusBadRequest,
					"keywords":         []any{"not supported"},
					"duration_minutes": 30,
				},
			}
			require.True(t, account.IsTempUnschedulableEnabled())
			require.Len(t, account.GetTempUnschedulableRules(), 1)
			account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
				Source:   "upstream",
				SyncedAt: time.Now().UTC().Format(time.RFC3339),
				Models: map[string]UpstreamModelMetadata{
					"gpt-6.9-future": {
						ID:                   "gpt-6.9-future",
						MinimalClientVersion: "0.999.0",
					},
				},
			})

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("User-Agent", "noncodex-harness/1")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			err := tc.call(svc, c, account, []byte(tc.body))
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.NotErrorAs(t, err, &failoverErr, "version-lag 400 must not trigger account failover")
			require.Equal(t, http.StatusBadRequest, rec.Code, "upstream 400 must surface directly to client")
			require.Empty(t, repo.modelRateLimitCalls, "account must not be cooled down for 30 minutes")
			require.Zero(t, repo.tempCalls, "account must not be temporarily unscheduled")
		})
	}

	t.Run("passthrough_preserves_explicit_client_version_rejection_message", func(t *testing.T) {
		const versionErr = `{"detail":"Your Codex client version 0.158.0 is too old for this model. Please upgrade Codex to 0.166.0 or newer."}`
		repo := &modelNotFoundAccountRepoStub{}
		rateLimit := &RateLimitService{accountRepo: repo}
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(versionErr)),
		}}
		svc := &OpenAIGatewayService{
			cfg:              &config.Config{},
			accountRepo:      repo,
			httpUpstream:     upstream,
			rateLimitService: rateLimit,
		}
		account := codexBodyEncodingTestAccount(159)
		account.Extra = map[string]any{"openai_oauth_passthrough": true}
		account.Credentials["temp_unschedulable_enabled"] = true
		account.Credentials["temp_unschedulable_rules"] = []any{
			map[string]any{
				"error_code":       http.StatusBadRequest,
				"keywords":         []any{"too old", "upgrade codex"},
				"duration_minutes": 30,
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-sol","input":"hi","stream":false}`))
		c.Request.Header.Set("Content-Type", "application/json")
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

		_, err := svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-6.2-sol","input":"hi","stream":false}`))
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.NotErrorAs(t, err, &failoverErr)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "upgrade Codex to 0.166.0")
		require.Empty(t, repo.modelRateLimitCalls)
		require.Zero(t, repo.tempCalls)
	})
}

func TestOpenAIGateway_FixedHTTP400ExplicitCompactVersionLagSkipsFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		initialModel  = "gpt-6.3-astra"
		fallbackModel = "gpt-6.1-sol"
		planGated400  = `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account."}`
		context400    = `{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`
		completedSSE  = "event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_compact","status":"completed","model":"gpt-6.1-sol","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
		versionLagSSE = "event: response.failed\n" +
			`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_request_error","message":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account."}}}` + "\n\n"
	)

	cases := []struct {
		name           string
		passthrough    bool
		streamSignal   bool
		minimalVersion string
		upstreamError  string
		wantFallback   bool
	}{
		{
			name:           "forward_http_version_lag",
			minimalVersion: "0.178.0",
			upstreamError:  planGated400,
		},
		{
			name:           "passthrough_http_version_lag",
			passthrough:    true,
			minimalVersion: "0.178.0",
			upstreamError:  planGated400,
		},
		{
			name:           "stream_signal_version_lag",
			streamSignal:   true,
			minimalVersion: "0.178.0",
		},
		{
			name:           "genuine_plan_gated_still_uses_compact_fallback",
			minimalVersion: "0.177.3",
			upstreamError:  planGated400,
			wantFallback:   true,
		},
		{
			name:           "context_length_still_uses_compact_fallback",
			minimalVersion: "0.178.0",
			upstreamError:  context400,
			wantFallback:   true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &modelNotFoundAccountRepoStub{}
			rateLimit := &RateLimitService{accountRepo: repo}
			success := func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(completedSSE)),
				}
			}
			responses := make([]*http.Response, 0, 2)
			if tc.streamSignal {
				responses = append(responses, &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(versionLagSSE)),
				})
			} else {
				responses = append(responses, &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.upstreamError)),
				})
			}
			responses = append(responses, success())
			upstream := &httpUpstreamRecorder{responses: responses}
			svc := &OpenAIGatewayService{
				cfg: &config.Config{Gateway: config.GatewayConfig{
					OpenAICompactModel: fallbackModel,
				}},
				accountRepo:      repo,
				httpUpstream:     upstream,
				rateLimitService: rateLimit,
			}
			account := codexBodyEncodingTestAccount(int64(170 + i))
			account.Extra = map[string]any{"openai_oauth_passthrough": tc.passthrough}
			account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
				Source:   "upstream",
				SyncedAt: time.Now().UTC().Format(time.RFC3339),
				Models: map[string]UpstreamModelMetadata{
					initialModel: {
						ID:                   initialModel,
						MinimalClientVersion: tc.minimalVersion,
					},
				},
			})
			body := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[{"type":"message","role":"user","content":"compact this"},{"type":"compaction_trigger"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("User-Agent", "noncodex-harness/1")
			MarkOpenAINativeCompactionV2(c)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			result, err := svc.Forward(c.Request.Context(), c, account, body)

			wantRequests := 1
			if tc.wantFallback {
				wantRequests = 2
			}
			require.Len(t, upstream.bodies, wantRequests)
			require.Equal(t, initialModel, gjson.GetBytes(upstream.bodies[0], "model").String())
			if tc.wantFallback {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, fallbackModel, gjson.GetBytes(upstream.bodies[1], "model").String())
				require.True(t, HasCompactionTriggerInInput(upstream.bodies[1]))
				require.Empty(t, repo.modelRateLimitCalls)
				require.Zero(t, repo.tempCalls)
				return
			}

			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			var failoverErr *UpstreamFailoverError
			require.NotErrorAs(t, err, &failoverErr)
			require.Empty(t, repo.modelRateLimitCalls, "version-lag 400 must not cool down the compact fallback")
			require.Zero(t, repo.tempCalls, "version-lag 400 must not temporarily unschedule the account")
		})
	}
}

func TestOpenAIGateway_FixedHTTP400GenuinePlanGatedKeepsCooldownAndFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const upstream400 = `{"detail":"The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account."}`

	for _, tc := range []struct {
		name           string
		path           string
		body           string
		passthrough    bool
		expectFailover bool
		call           func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error
	}{
		{
			name:           "responses",
			path:           "/v1/responses",
			body:           `{"model":"gpt-6.1-sol","input":"hi","stream":false}`,
			expectFailover: true,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.Forward(c.Request.Context(), c, account, body)
				return err
			},
		},
		{
			name:           "chat_completions",
			path:           "/v1/chat/completions",
			body:           `{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			expectFailover: true,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, body, "", "")
				return err
			},
		},
		{
			name:           "messages",
			path:           "/v1/messages",
			body:           `{"model":"gpt-6.1-sol","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			expectFailover: true,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.ForwardAsAnthropic(c.Request.Context(), c, account, body, "", "")
				return err
			},
		},
		{
			name:           "passthrough",
			path:           "/v1/responses",
			body:           `{"model":"gpt-6.1-sol","input":"hi","stream":false}`,
			passthrough:    true,
			expectFailover: false,
			call: func(svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) error {
				_, err := svc.Forward(c.Request.Context(), c, account, body)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &modelNotFoundAccountRepoStub{}
			rateLimit := &RateLimitService{accountRepo: repo}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(upstream400)),
			}}
			svc := &OpenAIGatewayService{
				cfg:              &config.Config{},
				accountRepo:      repo,
				httpUpstream:     upstream,
				rateLimitService: rateLimit,
			}
			account := codexBodyEncodingTestAccount(160)
			account.Extra = map[string]any{
				"openai_oauth_passthrough": tc.passthrough,
			}
			account.Credentials["temp_unschedulable_enabled"] = true
			account.Credentials["temp_unschedulable_rules"] = []any{
				map[string]any{
					"error_code":       http.StatusBadRequest,
					"keywords":         []any{"not supported"},
					"duration_minutes": 30,
				},
			}
			account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
				Source:   "upstream",
				SyncedAt: time.Now().UTC().Format(time.RFC3339),
				Models: map[string]UpstreamModelMetadata{
					"gpt-6.1-sol": {
						ID:                   "gpt-6.1-sol",
						MinimalClientVersion: "0.153.0",
					},
				},
			})

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("User-Agent", "noncodex-harness/1")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			err := tc.call(svc, c, account, []byte(tc.body))
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			if tc.expectFailover {
				require.ErrorAs(t, err, &failoverErr, "genuine plan-gated 400 must keep account failover")
				require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
				require.False(t, IsResponseCommitted(c))
			} else {
				require.NotErrorAs(t, err, &failoverErr)
				require.Equal(t, http.StatusBadRequest, rec.Code)
			}
			require.Len(t, repo.modelRateLimitCalls, 1, "genuine plan-gated 400 must keep 30-minute per-model cooldown")
			require.Equal(t, "gpt-6.1-sol", repo.modelRateLimitCalls[0].scope)
			require.Equal(t, upstreamCodexPlanGatedModelReason, repo.modelRateLimitCalls[0].reason)
			require.WithinDuration(t, time.Now().Add(upstreamCodexPlanGatedModelCooldown), repo.modelRateLimitCalls[0].resetAt, 5*time.Second)
			require.Zero(t, repo.tempCalls)
		})
	}
}

func TestOpenAIGateway_FixedHTTP400GenuinePlanGatedFailoverWithErrorPassthroughRule(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const upstream400 = `{"detail":"The gpt-6.1-sol model is not supported when using Codex with a ChatGPT account."}`

	repo := &modelNotFoundAccountRepoStub{}
	rateLimit := &RateLimitService{accountRepo: repo}
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(upstream400)),
	}}
	svc := &OpenAIGatewayService{
		cfg:              &config.Config{},
		accountRepo:      repo,
		httpUpstream:     upstream,
		rateLimitService: rateLimit,
	}
	account := codexBodyEncodingTestAccount(161)

	ruleSvc := &ErrorPassthroughService{}
	ruleSvc.setLocalCache([]*model.ErrorPassthroughRule{
		newNonFailoverPassthroughRule(http.StatusBadRequest, "not supported", http.StatusBadRequest, "custom passthrough 400"),
	})

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"gpt-6.1-sol","input":"hi","stream":false}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("User-Agent", "noncodex-harness/1")
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	BindErrorPassthroughService(c, ruleSvc)

	_, err := svc.Forward(c.Request.Context(), c, account, []byte(reqBody))
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr, "genuine plan-gated 400 must fail over before error passthrough rules")
	require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
	require.False(t, IsResponseCommitted(c), "response must remain uncommitted for failover")
	require.Len(t, repo.modelRateLimitCalls, 1)
	require.Equal(t, "gpt-6.1-sol", repo.modelRateLimitCalls[0].scope)
	require.Equal(t, upstreamCodexPlanGatedModelReason, repo.modelRateLimitCalls[0].reason)
	require.WithinDuration(t, time.Now().Add(upstreamCodexPlanGatedModelCooldown), repo.modelRateLimitCalls[0].resetAt, 5*time.Second)
	require.Zero(t, repo.tempCalls)

	// Lagging model with generic plan-gated 400 (no model slug echoed in body)
	// must still bypass failover, cooldown, and temp-unschedulable rules.
	t.Run("lagging_generic_body_still_surfaces_400_without_failover", func(t *testing.T) {
		lagRepo := &modelNotFoundAccountRepoStub{}
		lagRateLimit := &RateLimitService{accountRepo: lagRepo}
		lagUpstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"detail":"The requested model is not supported when using Codex with a ChatGPT account."}`)),
		}}
		lagSvc := &OpenAIGatewayService{
			cfg:              &config.Config{},
			accountRepo:      lagRepo,
			httpUpstream:     lagUpstream,
			rateLimitService: lagRateLimit,
		}
		lagAccount := codexBodyEncodingTestAccount(162)
		lagAccount.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
			Source:   "upstream",
			SyncedAt: time.Now().UTC().Format(time.RFC3339),
			Models: map[string]UpstreamModelMetadata{
				"gpt-6.9-future": {
					ID:                   "gpt-6.9-future",
					MinimalClientVersion: "0.999.0",
				},
			},
		})
		lagRec := httptest.NewRecorder()
		lagCtx, _ := gin.CreateTestContext(lagRec)
		lagReqBody := `{"model":"gpt-6.9-future","input":"hi","stream":false}`
		lagCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(lagReqBody))
		lagCtx.Request.Header.Set("Content-Type", "application/json")
		SetOpenAIClientTransport(lagCtx, OpenAIClientTransportHTTP)

		_, lagErr := lagSvc.Forward(lagCtx.Request.Context(), lagCtx, lagAccount, []byte(lagReqBody))
		require.Error(t, lagErr)
		var lagFailoverErr *UpstreamFailoverError
		require.NotErrorAs(t, lagErr, &lagFailoverErr)
		require.Equal(t, http.StatusBadRequest, lagRec.Code)
		require.Empty(t, lagRepo.modelRateLimitCalls)
		require.Zero(t, lagRepo.tempCalls)
	})
}

func TestOpenAIGateway_FixedHTTP400WSHTTPBridgePreservesGenuinePlanGatedFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name              string
		model             string
		minVersion        string
		upstreamBody      string
		wantFailover      bool
		wantCooldownCount int
		wantWrites        int
	}{
		{
			name:              "first_turn_genuine_plan_gated_gpt_6_1_sol",
			model:             "gpt-6.1-sol",
			minVersion:        "0.153.0",
			upstreamBody:      `{"detail":"The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account."}`,
			wantFailover:      true,
			wantCooldownCount: 1,
			wantWrites:        0,
		},
		{
			name:              "first_turn_non_fixed_http_ignores_high_minimal_version",
			model:             "gpt-6.9-future",
			minVersion:        "0.999.0",
			upstreamBody:      `{"detail":"The 'gpt-6.9-future' model is not supported when using Codex with a ChatGPT account."}`,
			wantFailover:      true,
			wantCooldownCount: 1,
			wantWrites:        0,
		},
		{
			name:              "first_turn_explicit_client_version_mismatch_skips_failover_and_cooldown",
			model:             "gpt-6.2-sol",
			minVersion:        "0.166.0",
			upstreamBody:      `{"detail":"Your Codex client version 0.146.0 is too old for this model. Please upgrade Codex to 0.166.0 or newer."}`,
			wantFailover:      false,
			wantCooldownCount: 0,
			wantWrites:        1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &modelNotFoundAccountRepoStub{}
			rateLimit := &RateLimitService{accountRepo: repo}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tc.upstreamBody)),
			}}
			svc := &OpenAIGatewayService{
				cfg:              &config.Config{},
				accountRepo:      repo,
				httpUpstream:     upstream,
				rateLimitService: rateLimit,
			}
			account := openAICodexPlanGatedOAuthAccount()
			account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
				Source:   "upstream",
				SyncedAt: time.Now().UTC().Format(time.RFC3339),
				Models: map[string]UpstreamModelMetadata{
					tc.model: {
						ID:                   tc.model,
						MinimalClientVersion: tc.minVersion,
					},
				},
			})

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			SetOpenAIClientTransport(c, OpenAIClientTransportWS)
			payload := []byte(`{"type":"response.create","model":"` + tc.model + `","input":"hi"}`)
			var writes [][]byte

			result, err := svc.proxyOpenAIWSHTTPBridgeTurn(
				context.Background(), c, account, "oauth-token", payload, len(payload),
				tc.model, "", "", "", "", 1,
				func(message []byte) error {
					writes = append(writes, append([]byte(nil), message...))
					return nil
				},
			)

			require.Nil(t, result)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			if tc.wantFailover {
				require.ErrorAs(t, err, &failoverErr, "WS->HTTP first turn must preserve plan-gated failover")
				require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
			} else {
				require.NotErrorAs(t, err, &failoverErr)
			}
			require.Len(t, writes, tc.wantWrites)
			require.Len(t, repo.modelRateLimitCalls, tc.wantCooldownCount)
			if tc.wantCooldownCount > 0 {
				require.Equal(t, tc.model, repo.modelRateLimitCalls[0].scope)
				require.Equal(t, upstreamCodexPlanGatedModelReason, repo.modelRateLimitCalls[0].reason)
				require.WithinDuration(t, time.Now().Add(upstreamCodexPlanGatedModelCooldown), repo.modelRateLimitCalls[0].resetAt, 5*time.Second)
			}
		})
	}
}
