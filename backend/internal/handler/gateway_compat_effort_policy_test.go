//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type compatEffortPolicyUpstream struct {
	service.HTTPUpstream
	bodies [][]byte
}

func (u *compatEffortPolicyUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.bodies = append(u.bodies, body)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(compatStreamUsagePartialStream + compatStreamUsageCompletion)),
	}, nil
}

func TestGatewayCompatibilityHandlersReasoningEffortPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "claude-sonnet-4.5"
	for _, endpoint := range []string{"chat/completions", "responses"} {
		for _, platform := range []string{service.PlatformAnthropic, service.PlatformComposite} {
			for _, stream := range []bool{false, true} {
				for _, tc := range []struct {
					name      string
					effort    string
					ceiling   string
					overLimit string
					mappings  []service.ReasoningEffortMapping
					want      string
					denied    bool
				}{
					{name: "ceiling", effort: "high", ceiling: "medium", want: "medium"},
					{name: "mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "low"}}, want: "low"},
					{name: "mapping then ceiling", effort: "low", ceiling: "medium", mappings: []service.ReasoningEffortMapping{{From: "low", To: "high"}}, want: "medium"},
					{name: "model mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "low", MatchType: "exact", Model: model}}, want: "low"},
					{name: "other model mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "low", MatchType: "exact", Model: "other-model"}}, want: "high"},
					{name: "deny ceiling", effort: "high", ceiling: "medium", overLimit: service.ReasoningEffortOverLimitDeny, denied: true},
					{name: "deny mapping", effort: "high", mappings: []service.ReasoningEffortMapping{{From: "high", To: "deny"}}, denied: true},
					{name: "within ceiling", effort: "low", ceiling: "medium", want: "low"},
					{name: "no policy", effort: "high", want: "high"},
					{name: "omitted", ceiling: "medium"},
				} {
					t.Run(fmt.Sprintf("%s/%s/stream=%t/%s", endpoint, platform, stream, tc.name), func(t *testing.T) {
						cfg := &config.Config{}
						groupID := int64(9400)
						group := &service.Group{
							ID: groupID, Hydrated: true, Platform: platform, Status: service.StatusActive, RateMultiplier: 1,
							MaxReasoningEffort: tc.ceiling, MaxReasoningEffortOverLimit: tc.overLimit, ReasoningEffortMappings: tc.mappings,
						}
						account := &service.Account{
							ID: 9401, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
							Status: service.StatusActive, Schedulable: true, Concurrency: 1,
							Credentials:   map[string]any{"api_key": "test-key"},
							AccountGroups: []service.AccountGroup{{AccountID: 9401, GroupID: groupID}},
						}
						cache := &countingGatewaySchedulerCache{fakeSchedulerCache: &fakeSchedulerCache{accounts: []*service.Account{account}}}
						snapshot := service.NewSchedulerSnapshotService(cache, nil, nil, nil, nil)
						upstream := &compatEffortPolicyUpstream{}
						usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 1)}
						billingRepo := &compatStreamUsageBillingRepo{}
						billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
						t.Cleanup(billingCache.Stop)
						gateway := service.NewGatewayService(
							nil, &fakeGroupRepo{group: group}, usageRepo, billingRepo, nil, nil, nil, nil, cfg,
							snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
							&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
						)
						h := &GatewayHandler{
							gatewayService: gateway, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
							concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
						}

						request := map[string]any{"model": model, "stream": stream}
						if endpoint == "chat/completions" {
							request["messages"] = []map[string]string{{"role": "user", "content": "hello"}}
							if tc.effort != "" {
								request["reasoning_effort"] = tc.effort
							}
						} else {
							request["input"] = "hello"
							if tc.effort != "" {
								request["reasoning"] = map[string]string{"effort": tc.effort}
							}
						}
						body, err := json.Marshal(request)
						require.NoError(t, err)
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						ctx := context.WithValue(context.Background(), ctxkey.Group, group)
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, bytes.NewReader(body)).WithContext(ctx)
						c.Request.Header.Set("Content-Type", "application/json")
						apiKey := &service.APIKey{
							ID: 9402, UserID: 9403, GroupID: &groupID, Group: group,
							User: &service.User{ID: 9403, Balance: 100},
						}
						c.Set(string(middleware.ContextKeyAPIKey), apiKey)
						c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})
						if endpoint == "chat/completions" {
							h.ChatCompletions(c)
						} else {
							h.Responses(c)
						}

						if tc.denied {
							require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
							errorField := "error.type"
							if endpoint == "responses" {
								errorField = "error.code"
							}
							require.Equal(t, "permission_error", gjson.Get(recorder.Body.String(), errorField).String())
							require.Empty(t, upstream.bodies)
							require.Zero(t, cache.snapshotCalls.Load(), "local policy denial precedes account selection")
							require.Empty(t, usageRepo.created)
							require.Empty(t, billingRepo.commands)
							return
						}
						// Check the final Anthropic request, beyond handler parsing and both protocol conversions.
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						require.Len(t, upstream.bodies, 1)
						require.Equal(t, tc.want, gjson.GetBytes(upstream.bodies[0], "output_config.effort").String())
						require.Equal(t, model, gjson.GetBytes(upstream.bodies[0], "model").String())
						require.Contains(t, recorder.Body.String(), "partial")
						require.Len(t, usageRepo.created, 1)
						usage := <-usageRepo.created
						if tc.effort == "" {
							require.Nil(t, usage.RequestedReasoningEffort)
						} else {
							require.Equal(t, &tc.effort, usage.RequestedReasoningEffort)
							require.Equal(t, &tc.want, usage.ReasoningEffort)
						}
					})
				}
			}
		}
	}
}

func TestResponsesMappedPersistentUsage(t *testing.T) {
	const groupID int64 = 3132
	const astra = "gpt-6.3-astra"
	const codex = `{"effort":"disabled","context":"all_turns"}`
	const public = `{"experimental":{"persistent":{}}}`
	for _, tc := range []struct{ name, channel, reasoning, ceiling, want string }{
		{"account alias", "alias", codex, "xhigh", "xhigh"},
		{"channel and account", "routed", codex, "xhigh", "xhigh"},
		{"channel allowed", astra, codex, "", "persistent"},
		{"public allowed", "alias", public, "", "persistent"},
		{"public capped", "routed", public, "xhigh", "xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newAstraProCapturedUpstream(&http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"id":"resp_effort","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			})
			account := service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "test", "model_mapping": map[string]any{tc.channel: astra}},
				Extra:       map[string]any{"openai_responses_supported": true},
			}
			var channel *service.ChannelService
			if tc.channel != "alias" {
				channel = service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{
					channels:       []service.Channel{{ID: 906, Name: "effort", Status: service.StatusActive, GroupIDs: []int64{groupID}, ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {"alias": tc.channel}}}},
					groupPlatforms: map[int64]string{groupID: service.PlatformOpenAI},
				}, nil, nil, nil, nil)
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 1)}
			repo := openAIImagesSizeRoutingAccountRepo{openAIImagesFailoverAccountRepo{accounts: []service.Account{account}}}
			gateway := service.NewOpenAIGatewayService(repo, usage, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, channel, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			body := fmt.Sprintf(`{"model":"alias","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":%s}]}`, tc.reasoning)
			c, rec := newAstraProFailoverContext(t, body)
			key := c.MustGet(string(middleware.ContextKeyAPIKey)).(*service.APIKey)
			key.Group.MaxReasoningEffort = tc.ceiling
			key.Group.Hydrated = true
			key.Group.Status = service.StatusActive
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Group, key.Group))
			h.Responses(c)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			_, _, bodies := upstream.snapshot()
			require.Len(t, bodies, 1)
			require.Equal(t, astra, gjson.GetBytes(bodies[0], "model").String())
			require.Equal(t, "low", gjson.GetBytes(bodies[0], "reasoning.effort").String())
			active := gjson.GetBytes(bodies[0], "input.1.reasoning")
			if tc.ceiling == "" {
				require.JSONEq(t, tc.reasoning, active.Raw)
			} else {
				require.Equal(t, tc.ceiling, active.Get("effort").String())
				require.False(t, active.Get("experimental.persistent").Exists())
			}
			require.Len(t, usage.created, 1)
			log := <-usage.created
			require.NotNil(t, log.ReasoningEffort)
			require.Equal(t, tc.want, *log.ReasoningEffort)
			require.NotNil(t, log.RequestedReasoningEffort)
			require.Equal(t, "persistent", *log.RequestedReasoningEffort)
		})
	}
}
