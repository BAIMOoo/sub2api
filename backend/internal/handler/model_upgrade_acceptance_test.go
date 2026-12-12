//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type modelUpgradeAcceptanceCooldown struct {
	accountID int64
	scope     string
	resetAt   time.Time
	reason    string
}

// modelUpgradeAcceptanceAccountRepo keeps the handler on its real selection and
// failover loop while making model cooldown writes observable. It intentionally
// records the cooldown boundary instead of reimplementing scheduler filtering:
// the failover loop also excludes the failed account explicitly.
type modelUpgradeAcceptanceAccountRepo struct {
	openAIImagesSizeRoutingAccountRepo
	mu        sync.Mutex
	cooldowns []modelUpgradeAcceptanceCooldown
}

func (r *modelUpgradeAcceptanceAccountRepo) SetModelRateLimit(_ context.Context, id int64, scope string, resetAt time.Time, reason ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	record := modelUpgradeAcceptanceCooldown{accountID: id, scope: scope, resetAt: resetAt}
	if len(reason) > 0 {
		record.reason = reason[0]
	}
	r.cooldowns = append(r.cooldowns, record)

	for i := range r.accounts {
		if r.accounts[i].ID != id {
			continue
		}
		extra := make(map[string]any, len(r.accounts[i].Extra)+1)
		for key, value := range r.accounts[i].Extra {
			extra[key] = value
		}
		limits := map[string]any{
			scope: map[string]any{
				"rate_limit_reset_at": resetAt.UTC().Format(time.RFC3339),
			},
		}
		if record.reason != "" {
			limits[scope].(map[string]any)["reason"] = record.reason
		}
		extra["model_rate_limits"] = limits
		r.accounts[i].Extra = extra
	}
	return nil
}

func (r *modelUpgradeAcceptanceAccountRepo) cooldownSnapshot() []modelUpgradeAcceptanceCooldown {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]modelUpgradeAcceptanceCooldown(nil), r.cooldowns...)
}

func newModelUpgradeAcceptanceHandler(
	t *testing.T,
	accounts []service.Account,
	upstream service.HTTPUpstream,
	channelService *service.ChannelService,
) (*OpenAIGatewayHandler, *modelUpgradeAcceptanceAccountRepo) {
	t.Helper()

	accountRepo := &modelUpgradeAcceptanceAccountRepo{
		openAIImagesSizeRoutingAccountRepo: openAIImagesSizeRoutingAccountRepo{
			openAIImagesFailoverAccountRepo: openAIImagesFailoverAccountRepo{accounts: accounts},
		},
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	rateLimitService := service.NewRateLimitService(accountRepo, nil, cfg, nil, nil)
	billingCacheService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCacheService.Stop)

	gatewayService := service.NewOpenAIGatewayService(
		accountRepo,
		nil, nil, nil, nil, nil, nil,
		cfg,
		nil, nil, nil,
		rateLimitService,
		billingCacheService,
		upstream,
		nil, nil, nil, nil,
		channelService,
		nil, nil, nil,
	)
	handler := NewOpenAIGatewayHandler(
		gatewayService,
		service.NewConcurrencyService(nil),
		billingCacheService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil,
		cfg,
	)
	handler.maxAccountSwitches = 10
	return handler, accountRepo
}

func newModelUpgradeAcceptanceResponseContext(t *testing.T, groupID int64, body string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "model-upgrade-acceptance/1.0")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      9001,
		GroupID: &groupID,
		Group: &service.Group{
			ID:       groupID,
			Platform: service.PlatformOpenAI,
		},
		User: &service.User{ID: 9101},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 9101, Concurrency: 0})
	return c, rec
}

func modelUpgradeJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func modelUpgradeSSEResponse(model string) *http.Response {
	body := fmt.Sprintf(
		"event: response.completed\n"+
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_upgrade\",\"model\":%q,\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
		model,
	)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func modelUpgradeOAuthAccount(id, groupID int64, minimumClientVersion string) service.Account {
	account := service.Account{
		ID:          id,
		Name:        fmt.Sprintf("upgrade-oauth-%d", id),
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Priority:    int(id),
		Concurrency: 1,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-account",
		},
		Extra: map[string]any{},
	}
	if strings.TrimSpace(minimumClientVersion) != "" {
		account.SetUpstreamModelMetadataSnapshot(service.UpstreamModelMetadataSnapshot{
			Source:   "upstream",
			SyncedAt: time.Now().UTC().Format(time.RFC3339),
			Models: map[string]service.UpstreamModelMetadata{
				"gpt-6.3-astra": {
					ID:                   "gpt-6.3-astra",
					MinimalClientVersion: minimumClientVersion,
				},
			},
		})
	}
	return account
}

// Version/plan regressions must be decided before the handler switches accounts:
// a known stale direct-HTTP client sends once and surfaces a deterministic 400,
// while a genuine plan-gated 400 records the model cooldown and tries account 2.
func TestModelUpgradeAcceptanceAccountSwitchBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		groupID     = int64(9201)
		errorDetail = "The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account."
		successBody = `{"id":"resp_upgrade_ok","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5}}`
		requestBody = `{"model":"gpt-6.3-astra","stream":false,"reasoning":{"effort":"high"},"input":"upgrade acceptance"}`
	)
	errorBody := fmt.Sprintf(`{"detail":%q}`, errorDetail)

	for _, tc := range []struct {
		name                 string
		minimumClientVersion string
		responses            []*http.Response
		wantStatus           int
		wantAccountIDs       []int64
		wantCooldowns        int
	}{
		{
			name:                 "known_version_lag_sends_once_without_switch",
			minimumClientVersion: "0.999.0",
			responses:            []*http.Response{modelUpgradeJSONResponse(http.StatusBadRequest, errorBody)},
			wantStatus:           http.StatusBadRequest,
			wantAccountIDs:       []int64{1},
			wantCooldowns:        0,
		},
		{
			name:                 "genuine_plan_limit_still_switches_accounts",
			minimumClientVersion: "0.177.0",
			responses: []*http.Response{
				modelUpgradeJSONResponse(http.StatusBadRequest, errorBody),
				modelUpgradeJSONResponse(http.StatusOK, successBody),
			},
			wantStatus:     http.StatusOK,
			wantAccountIDs: []int64{1, 2},
			wantCooldowns:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := []service.Account{
				modelUpgradeOAuthAccount(1, groupID, tc.minimumClientVersion),
				modelUpgradeOAuthAccount(2, groupID, tc.minimumClientVersion),
			}
			upstream := newAstraProCapturedUpstream(tc.responses...)
			handler, accountRepo := newModelUpgradeAcceptanceHandler(t, accounts, upstream, nil)
			c, rec := newModelUpgradeAcceptanceResponseContext(t, groupID, requestBody)

			handler.Responses(c)

			urls, accountIDs, bodies := upstream.snapshot()
			require.Len(t, urls, len(tc.wantAccountIDs))
			require.Equal(t, tc.wantAccountIDs, accountIDs)
			require.Len(t, bodies, len(tc.wantAccountIDs))
			for i, body := range bodies {
				require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(body, "model").String(), "attempt %d", i)
				require.Equal(t, "high", gjson.GetBytes(body, "reasoning.effort").String(), "attempt %d", i)
				require.True(t, gjson.GetBytes(body, "stream").Bool(), "fixed Codex HTTP attempt %d must stream upstream", i)
			}
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			if tc.wantStatus == http.StatusBadRequest {
				require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
				require.Equal(t, errorDetail, gjson.Get(rec.Body.String(), "error.message").String())
			} else {
				require.Equal(t, "resp_upgrade_ok", gjson.Get(rec.Body.String(), "id").String())
				require.Equal(t, "completed", gjson.Get(rec.Body.String(), "status").String())
			}

			cooldowns := accountRepo.cooldownSnapshot()
			require.Len(t, cooldowns, tc.wantCooldowns)
			if tc.wantCooldowns > 0 {
				require.Equal(t, int64(1), cooldowns[0].accountID)
				require.Equal(t, "gpt-6.3-astra", cooldowns[0].scope)
			}
		})
	}
}

// A channel using upstream billing/restriction must admit the same effective
// model that account mapping writes to the wire. The table covers an official
// OAuth non-streaming request whose fixed upstream reply is SSE, a third-party
// API-key SSE path, and an alias-only allowlist negative that must be rejected
// before any upstream call.
func TestModelUpgradeAcceptanceChannelAdmissionMatchesMappedWire(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		groupID        = int64(9202)
		requestedModel = "upgrade-public"
		channelModel   = "upgrade-astra"
	)

	officialOAuth := service.Account{
		ID: 11, Name: "official-gpt63", Platform: service.PlatformOpenAI,
		Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
		Priority: 1, Concurrency: 1, GroupIDs: []int64{groupID},
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-account",
			"model_mapping":      map[string]any{channelModel: "gpt-6.3-astra"},
		},
		Extra: map[string]any{},
	}
	thirdPartyAPIKey := service.Account{
		ID: 12, Name: "relay-gpt63", Platform: service.PlatformOpenAI,
		Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		Priority: 1, Concurrency: 1, GroupIDs: []int64{groupID},
		Credentials: map[string]any{
			"api_key":       "sk-relay",
			"base_url":      "https://relay.example/v1",
			"model_mapping": map[string]any{channelModel: "openai/gpt-6.3-astra"},
		},
		Extra: map[string]any{},
	}

	for _, tc := range []struct {
		name               string
		account            service.Account
		allowedModel       string
		upstreamBody       *http.Response
		stream             bool
		wantModel          string
		wantStatus         int
		wantCalls          int
		wantUpstreamStream bool
		wantJSONID         string
		wantJSONModel      string
		wantSSECompleted   bool
	}{
		{
			name:               "official_oauth_non_streaming",
			account:            officialOAuth,
			allowedModel:       "gpt-6.3-astra",
			upstreamBody:       modelUpgradeSSEResponse("gpt-6.3-astra"),
			stream:             false,
			wantModel:          "gpt-6.3-astra",
			wantStatus:         http.StatusOK,
			wantCalls:          1,
			wantUpstreamStream: true,
			wantJSONID:         "resp_upgrade",
			wantJSONModel:      channelModel,
		},
		{
			name:               "third_party_api_key_streaming",
			account:            thirdPartyAPIKey,
			allowedModel:       "openai/gpt-6.3-astra",
			upstreamBody:       modelUpgradeSSEResponse("openai/gpt-6.3-astra"),
			stream:             true,
			wantModel:          "openai/gpt-6.3-astra",
			wantStatus:         http.StatusOK,
			wantCalls:          1,
			wantUpstreamStream: true,
			wantSSECompleted:   true,
		},
		{
			name:         "alias_only_allowlist_rejects_before_upstream",
			account:      officialOAuth,
			allowedModel: channelModel,
			wantModel:    "gpt-6.3-astra",
			wantStatus:   http.StatusNotFound,
			wantCalls:    0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channelService := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{
				channels: []service.Channel{{
					ID:                 9301,
					Name:               "model-upgrade-acceptance",
					Status:             service.StatusActive,
					GroupIDs:           []int64{groupID},
					RestrictModels:     true,
					BillingModelSource: service.BillingModelSourceUpstream,
					ModelMapping: map[string]map[string]string{
						service.PlatformOpenAI: {requestedModel: channelModel},
					},
					ModelPricing: []service.ChannelModelPricing{{
						Platform: service.PlatformOpenAI,
						Models:   []string{tc.allowedModel},
					}},
				}},
				groupPlatforms: map[int64]string{groupID: service.PlatformOpenAI},
			}, nil, nil, nil, nil)
			answers := []*http.Response(nil)
			if tc.upstreamBody != nil {
				answers = append(answers, tc.upstreamBody)
			}
			upstream := newAstraProCapturedUpstream(answers...)
			handler, _ := newModelUpgradeAcceptanceHandler(t, []service.Account{tc.account}, upstream, channelService)
			body := fmt.Sprintf(`{"model":%q,"stream":%t,"reasoning":{"effort":"high"},"input":"upgrade acceptance"}`, requestedModel, tc.stream)
			c, rec := newModelUpgradeAcceptanceResponseContext(t, groupID, body)

			handler.Responses(c)

			_, accountIDs, bodies := upstream.snapshot()
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			contentType := rec.Header().Get("Content-Type")
			if tc.stream {
				require.Contains(t, contentType, "text/event-stream")
			} else {
				require.Contains(t, contentType, "application/json")
			}
			if tc.wantCalls == 0 {
				require.Empty(t, accountIDs)
				require.Empty(t, bodies)
				require.Equal(t, "model_not_found", gjson.Get(rec.Body.String(), "error.type").String())
				return
			}
			require.Equal(t, []int64{tc.account.ID}, accountIDs)
			require.Len(t, bodies, 1)
			require.Equal(t, tc.wantModel, gjson.GetBytes(bodies[0], "model").String())
			require.Equal(t, "high", gjson.GetBytes(bodies[0], "reasoning.effort").String())
			require.Equal(t, tc.wantUpstreamStream, gjson.GetBytes(bodies[0], "stream").Bool())
			if tc.wantJSONID != "" {
				require.NotContains(t, rec.Body.String(), "event:")
				require.NotContains(t, rec.Body.String(), "data:")
				require.Equal(t, tc.wantJSONID, gjson.Get(rec.Body.String(), "id").String())
				require.Equal(t, tc.wantJSONModel, gjson.Get(rec.Body.String(), "model").String())
				require.Equal(t, "completed", gjson.Get(rec.Body.String(), "status").String())
			}
			if tc.wantSSECompleted {
				require.Contains(t, rec.Body.String(), "event: response.completed")
				require.Contains(t, rec.Body.String(), `"type":"response.completed"`)
			}
		})
	}
}
