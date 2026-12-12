//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestGPT63PublicPersistentReasoning(t *testing.T) {
	const model = "gpt-6.3-astra"
	body := []byte(`{"model":"gpt-6.3-astra","tools":[{"type":"clock"}],"reasoning":{"summary":"auto","experimental":{"persistent":{"deadline":"24h"}}}}`)
	const capped = `{"model":"gpt-6.3-astra","tools":[{"type":"clock"}],"reasoning":{"summary":"auto","effort":"high"}}`
	unbounded, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "", nil, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, body, unbounded)

	denied, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "max", nil, ReasoningEffortOverLimitDeny)
	require.True(t, IsReasoningEffortPolicyDenied(err))
	require.False(t, changed)
	require.Equal(t, body, denied)

	result, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, capped, string(result))
	again, changed, err := ApplyOpenAIReasoningEffortPolicy(result, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, result, again)

	frame := []byte(`{"type":"response.create","reasoning":{"experimental":{"persistent":{"deadline":"24h"},"other":true}}}`)
	hooks := &OpenAIWSIngressHooks{MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade}
	got, err := enforceOpenAIWSGPT63PersistentCeiling(frame, model, hooks)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"response.create","reasoning":{"effort":"high","experimental":{"other":true}}}`, string(got))
	unchanged, err := enforceOpenAIWSGPT63PersistentCeiling(frame, "gpt-6.2-astra", hooks)
	require.NoError(t, err)
	require.Equal(t, frame, unchanged)
}

func TestGPT63IdentityEffortSamplingAndNoUltrafast(t *testing.T) {
	const base = "gpt-6.3-astra"
	require.Contains(t, openai.DefaultModelIDs(), base)
	require.NotEmpty(t, openai.CodexBaseInstructionsForModel(base))
	require.Equal(t, openai.CodexBaseInstructionsForModel(base), openai.CodexBaseInstructionsForModel("openai/GPT-6.3-ASTRA-max"))

	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "openai-compact"} {
		model := "openai/" + strings.ToUpper(base) + "-" + effort
		require.Equal(t, base, normalizeKnownOpenAICodexModel(model))
		require.Equal(t, base, normalizeCodexModel(model))
		require.Equal(t, base, NormalizeOpenAICompatRequestedModel(model))
		require.True(t, shouldAutoInjectPromptCacheKeyForCompat(model))
		require.True(t, openai.RequiresResponsesForToolCalls(model))
		require.False(t, openai.IsGPT61SolModelSpelling(model))
		require.False(t, isOpenAIGPT6AstraModel(model))
		require.True(t, configuredCodexSupportsPriorityServiceTier(model))
		require.False(t, openAIModelSupportsUltrafast(model))
	}

	for _, effort := range []string{"none", "minimal"} {
		for _, body := range []string{
			`{"reasoning":{"effort":"` + effort + `"}}`,
			`{"reasoning_effort":"` + effort + `"}`,
			`{"output_config":{"effort":"` + effort + `"}}`,
			`{"model":"` + base + `-` + effort + `"}`,
		} {
			err := validateGPT61CompatRequest([]byte(body), base)
			require.ErrorContains(t, err, "does not support reasoning effort")
			require.ErrorContains(t, err, "use low, medium, high, xhigh or max")
		}
		_, err := apicompat.ChatCompletionsToResponses(&apicompat.ChatCompletionsRequest{Model: base, ReasoningEffort: effort})
		require.Error(t, err)
		_, err = apicompat.AnthropicToResponses(&apicompat.AnthropicRequest{Model: base, OutputConfig: &apicompat.AnthropicOutputConfig{Effort: effort}})
		require.Error(t, err)
	}

	sampling := 0.7
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		req := &apicompat.AnthropicRequest{Model: base + "-" + effort, Temperature: &sampling, TopP: &sampling}
		applyOpenAICompatModelNormalization(req)
		converted, err := apicompat.AnthropicToResponses(req)
		require.NoError(t, err)
		require.Equal(t, effort, converted.Reasoning.Effort)
		require.Nil(t, converted.Temperature)
		require.Nil(t, converted.TopP)
		require.NoError(t, validateGPT61CompatRequest([]byte(`{"reasoning":{"effort":"`+effort+`"}}`), base))
		require.Equal(t, effort, normalizeOpenAIReasoningEffortForModel(effort, base))
	}

	// Codex CLI UI aliases ("ultra", "persistent") are resolved client-side and
	// must not be accepted as raw API effort spellings or bypass group policy.
	for _, alias := range []string{"ultra", "persistent"} {
		require.Empty(t, openai.GPT63ModelID(base+"-"+alias))
		require.Empty(t, normalizeOpenAIReasoningEffortForModel(alias, base))
	}
	capped, changed, err := ApplyOpenAIReasoningEffortPolicy(
		[]byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`),
		"high",
		nil,
		ReasoningEffortOverLimitDowngrade,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"model":"gpt-6.3-astra","reasoning":{"effort":"high"}}`, string(capped))

	// Codex CLI sends reasoning.effort="disabled" for GPT-6.3 Persistent mode:
	// allowed when no ceiling is set, downgraded or denied when max_reasoning_effort is configured.
	persistentBody := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`)
	require.NoError(t, validateGPT61CompatRequest(persistentBody, base))
	unbounded, changed, err := ApplyOpenAIReasoningEffortPolicy(persistentBody, "", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(persistentBody), string(unbounded))

	downgradedPersistent, changed, err := ApplyOpenAIReasoningEffortPolicy(persistentBody, "max", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`, string(downgradedPersistent))

	_, _, err = ApplyOpenAIReasoningEffortPolicy(persistentBody, "high", nil, ReasoningEffortOverLimitDeny)
	require.Error(t, err)
	require.True(t, IsReasoningEffortPolicyDenied(err))

	// Codex CLI mid-session Persistent mode sends input[] configuration_update
	// with reasoning.effort="disabled" while keeping top-level effort pinned.
	configUpdatePersistent := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"continue"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`)
	unboundedCfg, changed, err := ApplyOpenAIReasoningEffortPolicy(configUpdatePersistent, "", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(configUpdatePersistent), string(unboundedCfg))

	downgradedCfg, changed, err := ApplyOpenAIReasoningEffortPolicy(configUpdatePersistent, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"continue"},{"type":"configuration_update","reasoning":{"effort":"high"}}]}`, string(downgradedCfg))

	_, _, err = ApplyOpenAIReasoningEffortPolicy(configUpdatePersistent, "high", nil, ReasoningEffortOverLimitDeny)
	require.Error(t, err)
	require.True(t, IsReasoningEffortPolicyDenied(err))

	// Superseded historical configuration_update entries must neither brick a
	// compliant turn under deny nor mutate prompt-cache prefixes under downgrade.
	supersededPersistent := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{"effort":"low"}}]}`)
	outSuperseded, changed, err := ApplyOpenAIReasoningEffortPolicy(supersededPersistent, "high", nil, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(supersededPersistent), string(outSuperseded))

	outSupersededDowngrade, changed, err := ApplyOpenAIReasoningEffortPolicy(supersededPersistent, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(supersededPersistent), string(outSupersededDowngrade))

	supersededMax := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":{"effort":"low"}}]}`)
	_, changed, err = ApplyOpenAIReasoningEffortPolicy(supersededMax, "high", []ReasoningEffortMapping{{From: "max", To: ReasoningEffortMappingDeny}}, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
	require.False(t, changed)

	// Trailing empty or unrecognized configuration_update values must NOT shadow
	// an active earlier "disabled" update.
	shadowedPersistent := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{}},{"type":"configuration_update","reasoning":{"effort":"bogus"}}]}`)
	_, _, err = ApplyOpenAIReasoningEffortPolicy(shadowedPersistent, "high", nil, ReasoningEffortOverLimitDeny)
	require.Error(t, err)
	require.True(t, IsReasoningEffortPolicyDenied(err))

	shadowedDowngraded, changed, err := ApplyOpenAIReasoningEffortPolicy(shadowedPersistent, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{}},{"type":"configuration_update","reasoning":{"effort":"bogus"}}]}`, string(shadowedDowngraded))

	// Post-resolution WS enforcement covers omitted "model" on follow-up turns
	// and mapped aliases without double-applying mappings.
	wsOmittedModel := []byte(`{"type":"response.create","previous_response_id":"resp_1","reasoning":{"effort":"disabled"},"input":"keep going"}`)
	wsHooksDowngrade := &OpenAIWSIngressHooks{
		MaxReasoningEffort:          "high",
		MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
		ReasoningEffortMappings:     []ReasoningEffortMapping{{From: "low", To: "medium"}},
	}
	wsDowngraded, err := enforceOpenAIWSGPT63PersistentCeiling(wsOmittedModel, base, wsHooksDowngrade)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"response.create","previous_response_id":"resp_1","reasoning":{"effort":"high"},"input":"keep going"}`, string(wsDowngraded))

	wsHooksDeny := &OpenAIWSIngressHooks{
		MaxReasoningEffort:          "high",
		MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
	}
	_, err = enforceOpenAIWSGPT63PersistentCeiling(wsOmittedModel, base, wsHooksDeny)
	require.Error(t, err)
	require.True(t, IsReasoningEffortPolicyDenied(err))

	wsNoDoubleMap := []byte(`{"type":"response.create","model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":"hi"}`)
	wsUnchanged, err := enforceOpenAIWSGPT63PersistentCeiling(wsNoDoubleMap, base, wsHooksDowngrade)
	require.NoError(t, err)
	require.JSONEq(t, string(wsNoDoubleMap), string(wsUnchanged))

	// Post-mapping HTTP enforcement via ctxkey.Group catches mapped aliases
	// (public -> gpt-6.3-astra) for both top-level and configuration_update items.
	groupDowngradeCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
	})
	groupDenyCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
	})
	openAIAcct := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	mappedAliasBody := []byte(`{"model":"public","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`)
	cappedMapped, changed, err := enforceOpenAIGPT63PersistentCeilingFromContext(groupDowngradeCtx, openAIAcct, base, mappedAliasBody)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"model":"public","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]}`, string(cappedMapped))

	_, _, err = enforceOpenAIGPT63PersistentCeilingFromContext(groupDenyCtx, openAIAcct, base, mappedAliasBody)
	require.Error(t, err)
	require.True(t, IsReasoningEffortPolicyDenied(err))

	// Non-GPT-6.3 models keep existing "disabled" handling untouched.
	nonGPT63Body := []byte(`{"model":"gpt-6.2-astra","reasoning":{"effort":"disabled"}}`)
	unchangedNon63, changed, err := ApplyOpenAIReasoningEffortPolicy(nonGPT63Body, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.False(t, changed)
	require.JSONEq(t, string(nonGPT63Body), string(unchangedNon63))

	// Dated snapshot gpt-6.3-astra-2026-12-11 (including provider-prefixed and
	// underscore spellings) preserves its pinned canonical model ID on compat
	// requests (without turning the date into output_config.effort) and strips
	// sampling parameters in AnthropicToResponses.
	const dated = "gpt-6.3-astra-2026-12-11"
	require.Equal(t, base, normalizeKnownOpenAICodexModel(dated))
	require.Equal(t, base, normalizeCodexModel(dated))
	require.Equal(t, dated, NormalizeOpenAICompatRequestedModel(dated))
	require.Equal(t, dated, NormalizeOpenAICompatRequestedModel("openai/gpt-6.3-astra-2026-12-11"))
	require.Equal(t, dated, NormalizeOpenAICompatRequestedModel("GPT_6.3_ASTRA_2026_12_11"))
	require.True(t, isOpenAIGPT6Model(dated))
	require.True(t, isOpenAICodexImageInputModel(dated))
	require.True(t, shouldAutoInjectPromptCacheKeyForCompat(dated))
	require.True(t, openai.RequiresResponsesForToolCalls(dated))
	require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", dated))
	for _, variant := range []string{dated, "openai/" + dated, "openai/" + base, "GPT_6.3_ASTRA"} {
		convertedVariant, err := apicompat.AnthropicToResponses(&apicompat.AnthropicRequest{
			Model:       variant,
			Temperature: &sampling,
			TopP:        &sampling,
		})
		require.NoError(t, err, variant)
		require.Nil(t, convertedVariant.Temperature, variant)
		require.Nil(t, convertedVariant.TopP, variant)
	}
	datedAnthropic := &apicompat.AnthropicRequest{Model: dated, Temperature: &sampling, TopP: &sampling}
	applyOpenAICompatModelNormalization(datedAnthropic)
	require.Equal(t, dated, datedAnthropic.Model)
	require.Nil(t, datedAnthropic.OutputConfig)
	datedConverted, err := apicompat.AnthropicToResponses(datedAnthropic)
	require.NoError(t, err)
	require.Equal(t, dated, datedConverted.Model)
	require.Equal(t, "medium", datedConverted.Reasoning.Effort)
	require.Nil(t, datedConverted.Temperature)
	require.Nil(t, datedConverted.TopP)
	datedBody, datedChanged, err := normalizeGPT6ResponsesSampling([]byte(`{"temperature":0.5,"top_p":0.9,"reasoning":{"effort":"disabled"}}`), dated)
	require.NoError(t, err)
	require.True(t, datedChanged)
	require.JSONEq(t, `{"reasoning":{"effort":"disabled"}}`, string(datedBody))

	// Unrelated *-persistent models with supports_thinking=true must not be
	// misclassified as fixed single-level "persistent" models.
	supportsThinking := true
	unrelatedMeta := upstreamMetadataFromCapabilityEntry("custom-model-persistent", upstreamModelCapabilityEntry{
		SupportsThinking: &supportsThinking,
	})
	require.Equal(t, []string{"low", "medium", "high"}, unrelatedMeta.SupportedReasoningLevels)

	body, changed, err := normalizeGPT6ResponsesSampling([]byte(`{"temperature":0.7,"top_p":0.9,"logprobs":true,"top_logprobs":3,"include":["reasoning.encrypted_content","message.output_text.logprobs"]}`), base)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"include":["reasoning.encrypted_content"]}`, string(body))

	// GPT-6.3 Astra does not support Ultrafast: ForceOpenAIUltrafast alone must
	// not inject "ultrafast", and combined with ForceOpenAIFast falls back to "priority".
	for _, kind := range []string{AccountTypeAPIKey, AccountTypeOAuth} {
		account := &Account{ID: 1, Platform: PlatformOpenAI, Type: kind}
		ultraOnly := context.WithValue(context.Background(), ctxkey.Group, &Group{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIUltrafast: true})
		require.Empty(t, openAIGroupForcedServiceTier(ultraOnly, account, base))

		ultraAndFast := context.WithValue(context.Background(), ctxkey.Group, &Group{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIUltrafast: true, ForceOpenAIFast: true})
		require.Equal(t, OpenAIFastTierPriority, openAIGroupForcedServiceTier(ultraAndFast, account, base))
	}

	for _, model := range []string{"gpt-6.3", "gpt-6.3-foo", "gpt-6.3-astra-preview", "gpt-6.3-astra-ultra", "gpt-6.3-astra-persistent"} {
		require.Empty(t, normalizeKnownOpenAICodexModel(model))
		require.False(t, openAIModelSupportsUltrafast(model))
	}
}

func TestGPT63CompatHTTPRejectsDisabledReasoning(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, protocol := range []string{"chat", "responses", "messages"} {
		for _, effort := range []string{"none", "minimal"} {
			t.Run(protocol+"_"+effort, func(t *testing.T) {
				var body string
				switch protocol {
				case "chat":
					body = fmt.Sprintf(`{"model":"public","reasoning_effort":%q,"messages":[{"role":"user","content":"hi"}]}`, effort)
				case "responses":
					body = fmt.Sprintf(`{"model":"public","reasoning":{"effort":%q},"input":"hi"}`, effort)
				case "messages":
					body = fmt.Sprintf(`{"model":"public","output_config":{"effort":%q},"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`, effort)
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+protocol, strings.NewReader(body))
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"public": model}}}
				svc := &OpenAIGatewayService{cfg: &config.Config{}}
				var err error
				switch protocol {
				case "chat":
					_, err = svc.forwardAsRawChatCompletions(context.Background(), c, account, []byte(body), "")
				case "responses":
					_, err = svc.forwardResponsesViaRawChatCompletions(context.Background(), c, account, []byte(body), time.Now())
				case "messages":
					_, err = svc.forwardAnthropicViaRawChatCompletions(context.Background(), c, account, []byte(body), "")
				}
				require.ErrorContains(t, err, "does not support reasoning effort")
				require.Equal(t, http.StatusBadRequest, recorder.Code)
			})
		}
	}
}

func TestGPT63WebSocketResolvedModel(t *testing.T) {
	const dated = "gpt-6.3-astra-2026-12-11"
	for _, effort := range []string{"none", "minimal"} {
		body := []byte(fmt.Sprintf(`{"type":"response.create","reasoning":{"effort":%q}}`, effort))
		_, err := enforceOpenAIWSGPT63PersistentCeiling(body, dated, nil)
		require.ErrorContains(t, err, "does not support reasoning effort")
	}
	body := []byte(`{"type":"response.create","temperature":0.4,"reasoning":{"effort":"disabled"}}`)
	normalized, err := enforceOpenAIWSGPT63PersistentCeiling(body, dated, nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"response.create","reasoning":{"effort":"disabled"}}`, string(normalized))
	unchanged, err := enforceOpenAIWSGPT63PersistentCeiling(body, "gpt-4o", nil)
	require.NoError(t, err)
	require.Equal(t, body, unchanged)
}

func TestGPT63NativeResponsesOutbound(t *testing.T) {
	const dated = "gpt-6.3-astra-2026-12-11"
	for _, route := range []string{"native", "relay", "passthrough"} {
		for _, effort := range []string{"none", "minimal", "high", "disabled"} {
			t.Run(route+"/"+effort, func(t *testing.T) {
				account := rawChatCompletionsTestAccount()
				model := dated
				switch route {
				case "native":
					account.Credentials["base_url"] = "https://api.openai.com"
				case "relay":
					model = "public"
					account.Credentials["model_mapping"] = map[string]any{model: dated}
				case "passthrough":
					account.Extra = map[string]any{"openai_passthrough": true}
				}
				body := []byte(fmt.Sprintf(`{"model":%q,"input":"hi","reasoning":{"effort":%q},"temperature":0.4,"top_p":0.8,"logprobs":true,"top_logprobs":2,"include":["message.output_text.logprobs","reasoning.encrypted_content"]}`, model, effort))
				capture := &httpUpstreamRecorder{err: errors.New("capture outbound request")}
				gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
				request := adaptiveProtocolTestContext("/v1/responses", body)
				_, err := gateway.Forward(context.Background(), request, account, body)
				if effort == "none" || effort == "minimal" {
					require.Empty(t, capture.requests)
					require.ErrorContains(t, err, "does not support reasoning effort")
					require.Equal(t, http.StatusBadRequest, request.Writer.Status())
					return
				}
				require.NotNil(t, capture.lastReq)
				var outbound map[string]any
				require.NoError(t, json.Unmarshal(capture.lastBody, &outbound))
				require.Equal(t, dated, outbound["model"])
				require.Equal(t, effort, outbound["reasoning"].(map[string]any)["effort"])
				require.Equal(t, []any{"reasoning.encrypted_content"}, outbound["include"])
				for _, key := range []string{"temperature", "top_p", "logprobs", "top_logprobs"} {
					require.NotContains(t, outbound, key)
				}
			})
		}
	}
}

func TestGPT63PinnedUpstreamModel(t *testing.T) {
	const dated = "gpt-6.3-astra-2026-12-11"
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
		account := &Account{Platform: PlatformOpenAI, Type: accountType, Credentials: map[string]any{
			"model_mapping": map[string]any{"public": dated},
		}}
		billing, upstream := resolveOpenAIForwardMappedModels(account, "public", false)
		require.Equal(t, dated, billing, accountType)
		require.Equal(t, dated, upstream, accountType)
		require.Equal(t, dated, normalizeOpenAIModelForUpstream(account, dated), accountType)
	}
}

func TestGPT63RawChatSampling(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		model    string
		fallback bool
		keep     bool
	}{
		{name: "direct", model: "gpt-6.3-astra"},
		{name: "fallback", model: "gpt-6.3-astra-2026-12-11", fallback: true},
		{name: "unrelated", model: "gpt-4o", keep: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body := []byte(`{"model":"public","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","temperature":0.3,"top_p":0.8,"logprobs":true,"top_logprobs":2}`)
			account := rawChatCompletionsTestAccount()
			account.Credentials["model_mapping"] = map[string]any{"public": testCase.model}
			captured := &httpUpstreamRecorder{}
			if testCase.fallback {
				captured.responses = append(captured.responses, &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"not found"}}`)),
				})
			}
			captured.responses = append(captured.responses, &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl_1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)),
			})
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: captured}
			request := adaptiveProtocolTestContext("/v1/chat/completions", body)
			var err error
			if testCase.fallback {
				_, err = svc.ForwardAsChatCompletions(context.Background(), request, account, body, "", "")
				require.Len(t, captured.requests, 2)
				require.Equal(t, "/v1/responses", captured.requests[0].URL.Path)
			} else {
				_, err = svc.forwardAsRawChatCompletions(context.Background(), request, account, body, "")
			}
			require.NoError(t, err)
			require.Equal(t, "/v1/chat/completions", captured.lastReq.URL.Path)
			var outbound map[string]any
			require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
			require.Equal(t, testCase.model, outbound["model"])
			require.Equal(t, "high", outbound["reasoning_effort"])
			for _, key := range []string{"temperature", "top_p", "logprobs", "top_logprobs"} {
				_, present := outbound[key]
				require.Equal(t, testCase.keep, present, key)
			}
		})
	}
}

func TestGPT63ResponsesToChatDropsSamplingAfterMapping(t *testing.T) {
	account := passthroughArgsFallbackAccount()
	account.Credentials["model_mapping"] = map[string]any{"public": "gpt-6.3-astra"}
	body := []byte(`{"model":"public","input":"hi","temperature":0.3,"top_p":0.8,"reasoning":{"effort":"max"}}`)
	captured := &httpUpstreamRecorder{err: errors.New("capture outbound request")}
	svc := &OpenAIGatewayService{cfg: passthroughArgsTestConfig(), httpUpstream: captured}
	_, err := svc.forwardResponsesViaRawChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/responses", body), account, body, time.Now())
	require.Error(t, err)
	var outbound map[string]any
	require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
	require.Equal(t, "gpt-6.3-astra", outbound["model"])
	require.Equal(t, "max", outbound["reasoning_effort"])
	require.NotContains(t, outbound, "temperature")
	require.NotContains(t, outbound, "top_p")
}

func TestGPT63ChatFallbackRejectsToolCalls(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, body := range []string{
		`{"model":"public","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object","properties":{}}}}]}`,
		`{"model":"public","messages":[{"role":"user","content":"hi"}],"functions":[{"name":"ping","parameters":{"type":"object","properties":{}}}]}`,
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"public": model}}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		_, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, []byte(body), "")
		require.ErrorContains(t, err, "requires Responses for tool calls")
		require.Equal(t, http.StatusBadRequest, recorder.Code)
	}
}

func TestGPT63MappedAliasPersistentCeilingEnforcedAcrossHTTPFallbacks(t *testing.T) {
	const model = "gpt-6.3-astra"
	denyCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
	})
	account := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"model_mapping": map[string]any{"public": model}},
	}
	svc := &OpenAIGatewayService{cfg: &config.Config{}}

	t.Run("raw chat completions deny", func(t *testing.T) {
		body := `{"model":"public","reasoning_effort":"disabled","messages":[{"role":"user","content":"hi"}]}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		_, err := svc.forwardAsRawChatCompletions(denyCtx, c, account, []byte(body), "")
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Equal(t, http.StatusForbidden, recorder.Code)
	})

	t.Run("responses chat fallback deny", func(t *testing.T) {
		body := `{"model":"public","reasoning":{"effort":"disabled"},"input":"hi"}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		_, err := svc.forwardResponsesViaRawChatCompletions(denyCtx, c, account, []byte(body), time.Now())
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Equal(t, http.StatusForbidden, recorder.Code)
		require.True(t, IsResponseCommitted(c))
		var respBody map[string]any
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &respBody))
	})

	t.Run("passthrough deny on channel-mapped GPT-6.3 persistent", func(t *testing.T) {
		body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
		passthroughAcct := &Account{
			ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			Extra:       map[string]any{"openai_passthrough": true},
		}
		_, err := svc.forwardOpenAIPassthrough(denyCtx, c, passthroughAcct, body, body, "public", false, nil, false, time.Now())
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Equal(t, http.StatusForbidden, recorder.Code)
		require.True(t, IsResponseCommitted(c))
		var respBody map[string]any
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &respBody))
	})

	t.Run("passthrough downgrade rewrites disabled effort before upstream", func(t *testing.T) {
		downgradeCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
			ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
			MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
		})
		body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":"hi"}`)
		captured := &httpUpstreamRecorder{err: errors.New("capture passthrough outbound")}
		passthroughSvc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: captured}
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
		passthroughAcct := &Account{
			ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			Extra:       map[string]any{"openai_passthrough": true},
		}
		_, err := passthroughSvc.forwardOpenAIPassthrough(downgradeCtx, c, passthroughAcct, body, body, "public", false, nil, false, time.Now())
		require.Error(t, err)
		require.NotEmpty(t, captured.lastBody)
		var outbound map[string]any
		require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
		require.Equal(t, "high", outbound["reasoning"].(map[string]any)["effort"])
	})

	t.Run("policy denied writer handles nil gin context and committed SSE stream safely", func(t *testing.T) {
		require.NotPanics(t, func() {
			writeOpenAIReasoningEffortPolicyDeniedResponse(nil, &ReasoningEffortOverLimitError{Requested: "disabled", Max: "high"})
		})
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte(": keepalive\n\n"))
		writeOpenAIReasoningEffortPolicyDeniedResponse(c, &ReasoningEffortOverLimitError{Requested: "disabled", Max: "high"})
		require.True(t, IsResponseCommitted(c))
		require.Contains(t, recorder.Body.String(), "event: response.failed")
		require.Contains(t, recorder.Body.String(), "permission_error")
	})
}

func TestGPT63PricingAcrossTiersCacheTTLAndLongContext(t *testing.T) {
	const model = "gpt-6.3-astra"
	const unit = 8e-6

	embeddedJSON, err := os.ReadFile("../../resources/model-pricing/model_prices_and_context_window.json")
	require.NoError(t, err)
	embeddedCatalog := &PricingService{}
	embeddedCatalog.pricingData, err = embeddedCatalog.parsePricingData(embeddedJSON)
	require.NoError(t, err)

	for name, svc := range map[string]*BillingService{
		"fallback":         newTestBillingService(),
		"catalog fallback": NewBillingService(nil, newStubPricingServiceFromJSON(t, `{"other":{"input_cost_per_token":1}}`)),
		"embedded catalog": NewBillingService(&config.Config{}, embeddedCatalog),
	} {
		t.Run(name, func(t *testing.T) {
			for _, billedModel := range []string{model, "gpt-6.3-astra-2026-12-11"} {
				for _, resolver := range []*ModelPricingResolver{nil, NewModelPricingResolver(nil, svc)} {
					enabled := true
					tokens := UsageTokens{
						InputTokens:            100,
						OutputTokens:           50,
						CacheCreationTokens:    60,
						CacheCreation30mTokens: 40,
						CacheCreation12hTokens: 20,
						CacheReadTokens:        30,
					}
					// Standard: $8/1M input, $40/1M output, $10/1M 30m cache write,
					// $20/1M 12h cache write, $0.40/1M cache read.
					standard, err := svc.CalculateCostUnified(CostInput{
						Model:                     billedModel,
						Tokens:                    tokens,
						RateMultiplier:            1,
						Resolver:                  resolver,
						LongContextBillingEnabled: &enabled,
					})
					require.NoError(t, err)
					require.InDelta(t, 100*unit, standard.InputCost, 1e-12)
					require.InDelta(t, 50*unit*5, standard.OutputCost, 1e-12)
					require.InDelta(t, 40*unit*1.25+20*unit*2.5, standard.CacheCreationCost, 1e-12)
					require.InDelta(t, 30*unit*0.05, standard.CacheReadCost, 1e-12)

					// Priority (Fast): 2x across all token buckets including 30m & 12h cache writes.
					priority, err := svc.CalculateCostUnified(CostInput{
						Model:                     billedModel,
						Tokens:                    tokens,
						RateMultiplier:            1,
						ServiceTier:               OpenAIFastTierPriority,
						Resolver:                  resolver,
						LongContextBillingEnabled: &enabled,
					})
					require.NoError(t, err)
					require.InDelta(t, standard.InputCost*2, priority.InputCost, 1e-12)
					require.InDelta(t, standard.OutputCost*2, priority.OutputCost, 1e-12)
					require.InDelta(t, standard.CacheCreationCost*2, priority.CacheCreationCost, 1e-12)
					require.InDelta(t, standard.CacheReadCost*2, priority.CacheReadCost, 1e-12)

					// Long-context threshold: 272k standard vs 272,001 -> 2x input / 1.5x output.
					lcInput := CostInput{
						Model:                     billedModel,
						Tokens:                    UsageTokens{InputTokens: 272000, OutputTokens: 50},
						RateMultiplier:            1,
						Resolver:                  resolver,
						LongContextBillingEnabled: &enabled,
					}
					atThreshold, err := svc.CalculateCostUnified(lcInput)
					require.NoError(t, err)
					require.InDelta(t, 272000*unit, atThreshold.InputCost, 1e-12)
					require.InDelta(t, 50*unit*5, atThreshold.OutputCost, 1e-12)

					lcInput.Tokens.InputTokens++
					overThreshold, err := svc.CalculateCostUnified(lcInput)
					require.NoError(t, err)
					require.InDelta(t, 272001*unit*2, overThreshold.InputCost, 1e-12)
					require.InDelta(t, 50*unit*5*1.5, overThreshold.OutputCost, 1e-12)

					// Subscription OAuth accounts are exempt from long-context surcharge; API keys are billed.
					for _, kind := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
						lcInput.DisableModelLongContextPricing = openAISubscriptionLongContextExempt(
							&Account{Platform: PlatformOpenAI, Type: kind},
							&OpenAIForwardResult{Model: "public", UpstreamModel: billedModel},
						)
						cost, err := svc.CalculateCostUnified(lcInput)
						require.NoError(t, err)
						factor := 2.0
						if kind == AccountTypeOAuth {
							factor = 1.0
						}
						require.InDelta(t, 272001*unit*factor, cost.InputCost, 1e-12)
					}
				}
			}
			// Request-specific calculation must not mutate shared fallback pricing.
			require.Zero(t, svc.fallbackPrices[model].UltrafastMultiplier)
		})
	}
}

func TestGPT63CodexCatalogPriorityAudioAndCapabilities(t *testing.T) {
	const model = "gpt-6.3-astra"
	descriptor := newConfiguredCodexModelDescriptor(model)
	require.Equal(t, model, descriptor.Slug)
	require.Equal(t, 1, descriptor.Priority)
	require.Equal(t, int64(272000), descriptor.ContextWindow)
	require.Equal(t, int64(872000), descriptor.MaxContextWindow)
	require.NotNil(t, descriptor.DefaultReasoningLevel)
	require.Equal(t, "low", *descriptor.DefaultReasoningLevel)
	require.NotEmpty(t, descriptor.officialMetadata)

	// Offline catalog priority slots align with openai/codex rust-v0.177.3 both on
	// the struct and after MarshalJSON (which merges officialMetadata).
	for _, tc := range []struct {
		slug     string
		priority int
	}{
		{"gpt-6.3-astra", 1},
		{"gpt-6.2-sol", 2},
		{"gpt-6.2-astra", 3},
		{"gpt-6.1-terra", 4},
		{"gpt-6.1-sol", 5},
	} {
		d := newConfiguredCodexModelDescriptor(tc.slug)
		require.Equal(t, tc.priority, d.Priority, tc.slug)
		encoded, err := json.Marshal(d)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		require.EqualValues(t, tc.priority, decoded["priority"], tc.slug)
	}

	// Synced upstream Codex catalog preserves "persistent" level and its description.
	syncedManifest, err := json.Marshal(map[string][]json.RawMessage{"models": {openai.CodexGPT63AstraMetadata}})
	require.NoError(t, err)
	_, syncedMeta, err := extractUpstreamModelCatalog(syncedManifest, false)
	require.NoError(t, err)
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}, syncedMeta[model].SupportedReasoningLevels)
	require.Equal(t, []string{"text", "image", "audio"}, syncedMeta[model].InputModalities)
	syncedOAuth := Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	syncedOAuth.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: syncedMeta})
	syncedBody, err := (&GatewayService{accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: {syncedOAuth}}}}).
		BuildCodexModelsManifestForGroup(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, "", []string{model})
	require.NoError(t, err)
	syncedModel := decodeCodexManifestModels(t, syncedBody)[0]
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}, effortsFromManifestModel(t, syncedModel))
	syncedLevels := syncedModel["supported_reasoning_levels"].([]any)
	lastLevel := syncedLevels[len(syncedLevels)-1].(map[string]any)
	require.Equal(t, "persistent", lastLevel["effort"])
	require.Equal(t, "Keep working on long-running tasks", lastLevel["description"])
	require.Equal(t, []any{"text", "image", "audio"}, syncedModel["input_modalities"])

	var raw map[string]any
	require.NoError(t, json.Unmarshal(descriptor.officialMetadata, &raw))
	require.Equal(t, model, raw["slug"])
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}, effortsFromManifestModel(t, raw))
	require.Equal(t, "xhigh", raw["multi_agent_reasoning_effort"])
	require.Equal(t, "v2", raw["multi_agent_version"])
	require.Equal(t, true, raw["use_responses_lite"])
	require.Equal(t, "code_mode_only", raw["tool_mode"])

	// Neither OAuth nor official API key should synthesize an Ultrafast tier.
	for _, kind := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
		account := &Account{Platform: PlatformOpenAI, Type: kind}
		caps := accountCodexToolCapabilities(account, model)
		require.NotContains(t, string(caps["service_tiers"]), "ultrafast")
		if kind == AccountTypeAPIKey {
			require.Equal(t, "false", string(caps["use_responses_lite"]))
		} else {
			require.Equal(t, "true", string(caps["use_responses_lite"]))
		}
	}

	// Audio input modality preservation across group manifest and API-key manifest completion.
	oauthAcct := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	officialAPIKey := Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com/v1"}}
	officialChatBridge := Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com/v1"}, Extra: map[string]any{"openai_responses_mode": "force_chat_completions"}}
	officialProbedFallback := Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com/v1"}, Extra: map[string]any{"openai_responses_supported": false}}
	relayNoAudio := Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example/v1"}}
	relayWithAudio := Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example/v1"}}
	relayWithAudio.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			model: {ID: model, InputModalities: []string{"text", "image", "audio"}},
		},
	})

	for _, tc := range []struct {
		name      string
		accounts  []Account
		wantAudio bool
		wantLite  bool
	}{
		{"OAuth subscription preserves bundled audio", []Account{oauthAcct}, true, true},
		{"official OpenAI API key preserves audio on Responses", []Account{officialAPIKey}, true, false},
		{"official OpenAI API key strips audio on Chat bridge", []Account{officialChatBridge}, false, false},
		{"official OpenAI API key strips audio on probed Chat fallback", []Account{officialProbedFallback}, false, false},
		{"third-party relay without audio metadata excludes audio and Responses Lite", []Account{relayNoAudio}, false, false},
		{"third-party relay declaring audio preserves audio without Responses Lite", []Account{relayWithAudio}, true, false},
		{"mixed official and chat-bridged accounts exclude audio", []Account{officialAPIKey, officialChatBridge}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &GatewayService{accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: tc.accounts}}}
			body, err := svc.BuildCodexModelsManifestForGroup(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, "", []string{model})
			require.NoError(t, err)
			models := decodeCodexManifestModels(t, body)
			require.Len(t, models, 1)
			want := []any{"text", "image"}
			if tc.wantAudio {
				want = []any{"text", "image", "audio"}
			}
			require.Equal(t, want, models[0]["input_modalities"])
			require.Equal(t, tc.wantLite, models[0]["use_responses_lite"])
			tiers, ok := models[0]["service_tiers"].([]any)
			require.True(t, ok)
			require.Len(t, tiers, 1)
			require.Equal(t, "priority", tiers[0].(map[string]any)["id"])
		})
	}

	// Mapped public alias follows target account's audio & Responses Lite capabilities.
	aliasedOfficial := Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com/v1", "model_mapping": map[string]any{"public": model}}}
	aliasedRelay := Account{ID: 8, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example/v1", "model_mapping": map[string]any{"public": model}}}
	for _, tc := range []struct {
		name    string
		account Account
		want    []any
	}{
		{"official alias keeps audio", aliasedOfficial, []any{"text", "image", "audio"}},
		{"relay alias excludes audio", aliasedRelay, []any{"text", "image"}},
	} {
		t.Run("alias/"+tc.name, func(t *testing.T) {
			svc := &GatewayService{accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: {tc.account}}}}
			body, err := svc.BuildCodexModelsManifestForGroup(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, "", []string{"public"})
			require.NoError(t, err)
			models := decodeCodexManifestModels(t, body)
			require.Len(t, models, 1)
			require.Equal(t, tc.want, models[0]["input_modalities"])
			require.Equal(t, false, models[0]["use_responses_lite"])
		})
	}

	// CompleteAPIKeyCodexModelsManifestForClient stays consistent for official API keys,
	// including dated snapshots and explicit upstream input_modalities overrides.
	for _, tc := range []struct {
		name      string
		source    string
		converted bool
		account   *Account
		want      []any
	}{
		{"official Responses keeps audio", `{"data":[{"id":"gpt-6.3-astra"}]}`, true, &officialAPIKey, []any{"text", "image", "audio"}},
		{"official dated snapshot keeps audio without Responses Lite", `{"data":[{"id":"gpt-6.3-astra-2026-12-11"}]}`, true, &officialAPIKey, []any{"text", "image", "audio"}},
		{"official explicit non-audio list is respected", `{"data":[{"id":"gpt-6.3-astra","input_modalities":["text","image"]}]}`, true, &officialAPIKey, []any{"text", "image"}},
		{"official explicit non-audio manifest is respected", `{"models":[{"slug":"gpt-6.3-astra","input_modalities":["text","image"]}]}`, false, &officialAPIKey, []any{"text", "image"}},
		{"official Chat bridge strips audio", `{"data":[{"id":"gpt-6.3-astra"}]}`, true, &officialChatBridge, []any{"text", "image"}},
		{"official probed Chat fallback strips audio", `{"data":[{"id":"gpt-6.3-astra"}]}`, true, &officialProbedFallback, []any{"text", "image"}},
		{"relay without audio strips audio", `{"data":[{"id":"gpt-6.3-astra"}]}`, true, &relayNoAudio, []any{"text", "image"}},
		{"relay with audio keeps audio", `{"data":[{"id":"gpt-6.3-astra"}]}`, true, &relayWithAudio, []any{"text", "image", "audio"}},
	} {
		t.Run("api_key_manifest/"+tc.name, func(t *testing.T) {
			source := []byte(tc.source)
			body := source
			if tc.converted {
				body = convertOpenAIModelListToCodexManifestForAccount(source, tc.account)
			}
			response := &OpenAIModelsResponse{
				Body:                         body,
				upstreamSourceBody:           source,
				convertedFromOpenAIModelList: tc.converted,
			}
			require.NoError(t, (&OpenAIGatewayService{}).CompleteAPIKeyCodexModelsManifestForClient(response, tc.account))
			models := decodeCodexManifestModels(t, response.Body)
			require.Len(t, models, 1)
			require.Equal(t, tc.want, models[0]["input_modalities"])
			require.Equal(t, false, models[0]["use_responses_lite"])
		})
	}
}

// B1 regression: raw UI effort aliases ("ultra", "persistent"), active nested
// configuration_update invalid efforts, and sub-minimum group ceiling ("minimal"
// with downgrade) must be rejected without producing illegal outbound values.
func TestGPT63RejectsRawUIAliasesNestedConfigUpdateAndSubMinimumCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "gpt-6.3-astra"

	// 1. Official API Key /v1/responses rejects raw "ultra", "persistent", and
	// active configuration_update invalid efforts even with no group ceiling.
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "top-level ultra", body: `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"ultra"}}`},
		{name: "top-level persistent", body: `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"persistent"}}`},
		{name: "nested config_update none", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"none"}}]}`},
		{name: "nested config_update minimal", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"minimal"}}]}`},
		{name: "nested config_update ultra", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"ultra"}}]}`},
		{name: "nested config_update persistent", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"persistent"}}]}`},
		{name: "nested config_update ultra followed by empty update", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"ultra"}},{"type":"configuration_update","reasoning":{}}]}`},
		{name: "nested config_update ultra followed by bogus update", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"ultra"}},{"type":"configuration_update","reasoning":{"effort":"bogus"}}]}`},
	} {
		t.Run("responses/"+tc.name, func(t *testing.T) {
			account := rawChatCompletionsTestAccount()
			account.Credentials["base_url"] = "https://api.openai.com"
			capture := &httpUpstreamRecorder{err: errors.New("must not reach upstream")}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")

			_, err := svc.Forward(context.Background(), c, account, []byte(tc.body))
			require.ErrorContains(t, err, "does not support reasoning effort")
			require.Empty(t, capture.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.True(t, IsResponseCommitted(c))
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded))

			// Same validator covers WebSocket frames once effective model is resolved.
			_, wsErr := enforceOpenAIWSGPT63PersistentCeiling([]byte(tc.body), model, nil)
			require.ErrorContains(t, wsErr, "does not support reasoning effort")
		})
	}

	// Superseded historical configuration_update ("none" -> "low") remains valid.
	superseded := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"none"}},{"type":"configuration_update","reasoning":{"effort":"low"}}]}`)
	require.NoError(t, validateGPT61RawEffort(superseded, model))

	// 2. Group ceiling "minimal" with over_limit="downgrade" must deny instead of
	// rewriting GPT-6.3 Persistent or higher efforts to the Astra-disabled "minimal".
	minimalDowngradeCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		MaxReasoningEffort: "minimal", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
	})
	openAIAcct := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "mapped alias top-level disabled", body: `{"model":"public","reasoning":{"effort":"disabled"},"input":"hi"}`},
		{name: "mapped alias config_update disabled", body: `{"model":"public","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`},
		{name: "mapped alias experimental persistent", body: `{"model":"public","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":"hi"}`},
	} {
		t.Run("minimal_ceiling/"+tc.name, func(t *testing.T) {
			_, changed, err := enforceOpenAIGPT63PersistentCeilingFromContext(minimalDowngradeCtx, openAIAcct, model, []byte(tc.body))
			require.Error(t, err)
			require.True(t, IsReasoningEffortPolicyDenied(err))
			require.False(t, changed)

			wsHooks := &OpenAIWSIngressHooks{MaxReasoningEffort: "minimal", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade}
			_, wsErr := enforceOpenAIWSGPT63PersistentCeiling([]byte(tc.body), model, wsHooks)
			require.Error(t, wsErr)
			require.True(t, IsReasoningEffortPolicyDenied(wsErr))
		})
	}
	_, changed, err := ApplyOpenAIReasoningEffortPolicy(
		[]byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"high"}}`),
		"minimal", nil, ReasoningEffortOverLimitDowngrade,
	)
	require.Error(t, err)
	require.True(t, IsReasoningEffortPolicyDenied(err))
	require.False(t, changed)
}

// B2 regression: Responses->Chat fallback must serialize downgraded Persistent
// effort in the actual outbound Chat JSON, propagate active configuration_update
// effort, and reject unrepresentable Persistent semantics when unbounded.
func TestGPT63ResponsesChatFallbackPersistentDowngradeAndConfigUpdate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	downgradeCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
		MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
	})

	for _, tc := range []struct {
		name       string
		ctx        context.Context
		body       string
		wantEffort string
	}{
		{
			name:       "top-level disabled downgrades to high in outbound chat JSON",
			ctx:        downgradeCtx,
			body:       `{"model":"public","input":"hi","reasoning":{"effort":"disabled"}}`,
			wantEffort: "high",
		},
		{
			name:       "experimental persistent downgrades to high in outbound chat JSON",
			ctx:        downgradeCtx,
			body:       `{"model":"public","input":"hi","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			wantEffort: "high",
		},
		{
			name:       "latest configuration_update disabled downgrades and overrides top-level low",
			ctx:        downgradeCtx,
			body:       `{"model":"public","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`,
			wantEffort: "high",
		},
		{
			name:       "latest representable configuration_update overrides top-level low",
			ctx:        context.Background(),
			body:       `{"model":"public","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"xhigh"}}]}`,
			wantEffort: "xhigh",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := passthroughArgsFallbackAccount()
			account.Credentials["model_mapping"] = map[string]any{"public": "gpt-6.3-astra"}
			captured := &httpUpstreamRecorder{err: errors.New("capture outbound chat")}
			svc := &OpenAIGatewayService{cfg: passthroughArgsTestConfig(), httpUpstream: captured}
			c := adaptiveProtocolTestContext("/v1/responses", []byte(tc.body))
			c.Request = c.Request.WithContext(tc.ctx)

			_, err := svc.forwardResponsesViaRawChatCompletions(tc.ctx, c, account, []byte(tc.body), time.Now())
			require.Error(t, err)
			require.NotEmpty(t, captured.lastBody)
			var outbound map[string]any
			require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
			require.Equal(t, "gpt-6.3-astra", outbound["model"])
			require.Equal(t, tc.wantEffort, outbound["reasoning_effort"])
		})
	}

	// Unbounded Persistent semantics cannot be losslessly represented in Chat Completions.
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "unbounded top-level disabled", body: `{"model":"public","input":"hi","reasoning":{"effort":"disabled"}}`},
		{name: "unbounded experimental persistent", body: `{"model":"public","input":"hi","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`},
		{name: "unbounded config_update disabled", body: `{"model":"public","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`},
	} {
		t.Run("reject_unrepresentable/"+tc.name, func(t *testing.T) {
			account := passthroughArgsFallbackAccount()
			account.Credentials["model_mapping"] = map[string]any{"public": "gpt-6.3-astra"}
			captured := &httpUpstreamRecorder{err: errors.New("must not reach upstream")}
			svc := &OpenAIGatewayService{cfg: passthroughArgsTestConfig(), httpUpstream: captured}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))

			_, err := svc.forwardResponsesViaRawChatCompletions(context.Background(), c, account, []byte(tc.body), time.Now())
			require.ErrorContains(t, err, "persistent reasoning requires Responses API")
			require.Empty(t, captured.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.True(t, IsResponseCommitted(c))
		})
	}
}

// B3 regression: native Compact V2 fallback switching from gpt-5.5 to
// gpt-6.3-astra on retry must re-enforce group Persistent ceilings (deny and
// downgrade) on both normal Forward and passthrough, for HTTP and SSE failures.
func TestGPT63CompactV2FallbackReappliesGroupCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	compactV2Body := func(stream bool) []byte {
		return []byte(fmt.Sprintf(
			`{"model":"gpt-5.5","stream":%v,"reasoning":{"effort":"low"},"input":[{"role":"user","content":"compact me"},{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"compaction_trigger"}]}`,
			stream,
		))
	}
	httpContextExceeded := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`)),
		}
	}
	sseContextExceeded := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"maximum context length exceeded\"}}}\n\n")),
		}
	}
	okResponse := func(stream bool) *http.Response {
		if stream {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"model\":\"gpt-6.3-astra\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n")),
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"resp_ok","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5}}`)),
		}
	}

	for _, mode := range []string{"forward_http", "forward_sse", "passthrough_http", "passthrough_sse"} {
		for _, overLimit := range []string{ReasoningEffortOverLimitDeny, ReasoningEffortOverLimitDowngrade} {
			t.Run(mode+"/"+overLimit, func(t *testing.T) {
				stream := strings.HasSuffix(mode, "_sse")
				passthrough := strings.HasPrefix(mode, "passthrough_")
				body := compactV2Body(stream)

				firstResp := httpContextExceeded()
				if stream {
					firstResp = sseContextExceeded()
				}
				upstream := &httpUpstreamRecorder{responses: []*http.Response{firstResp, okResponse(stream)}}
				cfg := &config.Config{
					Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra"},
				}
				svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
				account := &Account{
					ID: 1, Name: "api-compact", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
					Status:      StatusActive, Schedulable: true,
				}
				if passthrough {
					account.Extra = map[string]any{"openai_passthrough": true}
				}
				groupCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
					ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
					MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: overLimit,
				})
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(groupCtx)
				c.Request.Header.Set("Content-Type", "application/json")
				MarkOpenAINativeCompactionV2(c)

				result, err := svc.Forward(groupCtx, c, account, body)
				if overLimit == ReasoningEffortOverLimitDeny {
					require.Error(t, err)
					require.True(t, IsReasoningEffortPolicyDenied(err))
					require.Len(t, upstream.bodies, 1, "denied compact fallback must not dispatch second upstream attempt")
					require.Equal(t, http.StatusForbidden, rec.Code)
					require.True(t, IsResponseCommitted(c))
					return
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Len(t, upstream.bodies, 2)
				require.Equal(t, "gpt-5.5", gjson.GetBytes(upstream.bodies[0], "model").String())
				require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.bodies[1], "model").String())
				require.Equal(t, "high", gjson.GetBytes(upstream.bodies[1], "input.1.reasoning.effort").String())
			})
		}
	}
}

// B5 regression: SetupToken accounts without a synced Astra snapshot must
// advertise use_responses_lite=true and tool_mode=code_mode_only just like
// OAuth/PAT, while still honoring explicit synced capabilities.
func TestGPT63SetupTokenCodexCatalogPublishesResponsesLite(t *testing.T) {
	const model = "gpt-6.3-astra"
	setupDefault := Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeSetupToken}
	setupChatGPTURL := Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"base_url": "https://chatgpt.com/backend-api/codex"}}
	patAccount := Account{ID: 13, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{openAIAuthModeCredentialKey: OpenAIAuthModePersonalAccessToken}}
	setupExplicitStandard := Account{ID: 14, Platform: PlatformOpenAI, Type: AccountTypeSetupToken}
	setupExplicitStandard.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			model: {
				ID:              model,
				InputModalities: []string{"text", "image", "audio"},
				CodexToolCapabilities: map[string]json.RawMessage{
					"use_responses_lite": json.RawMessage("false"),
					"tool_mode":          json.RawMessage("null"),
				},
			},
		},
	})

	for _, tc := range []struct {
		name         string
		account      Account
		wantLite     bool
		wantToolMode any
	}{
		{"SetupToken default URL publishes Lite", setupDefault, true, "code_mode_only"},
		{"SetupToken chatgpt.com URL publishes Lite", setupChatGPTURL, true, "code_mode_only"},
		{"PAT positive control publishes Lite", patAccount, true, "code_mode_only"},
		{"SetupToken explicit synced capability overrides default", setupExplicitStandard, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &GatewayService{accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: {tc.account}}}}
			body, err := svc.BuildCodexModelsManifestForGroup(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, "", []string{model})
			require.NoError(t, err)
			models := decodeCodexManifestModels(t, body)
			require.Len(t, models, 1)
			require.Equal(t, tc.wantLite, models[0]["use_responses_lite"])
			require.Equal(t, tc.wantToolMode, models[0]["tool_mode"])
			require.Equal(t, []any{"text", "image", "audio"}, models[0]["input_modalities"])
		})
	}
}

// B6 regression: Responses->Chat fallback must explicitly reject input_audio
// instead of silently dropping it, and raw Chat Completions must govern
// unsupported audio/modalities output parameters on GPT-6.3 Astra.
func TestGPT63ChatFallbackRejectsInputAudioAndRawChatGovernsAudioParams(t *testing.T) {
	gin.SetMode(gin.TestMode)

	audioBodies := []struct {
		name string
		body string
	}{
		{
			name: "message content input_audio alongside input_text",
			body: `{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_text","text":"Please transcribe this audio"},{"type":"input_audio","input_audio":{"data":"UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YQAAAAA=","format":"wav"}}]}]}`,
		},
		{
			name: "top-level input_audio item",
			body: `{"model":"gpt-6.3-astra","input":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}`,
		},
		{
			name: "tool output input_audio part",
			body: `{"model":"gpt-6.3-astra","input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
		},
	}

	for _, tc := range audioBodies {
		t.Run("responses_chat_fallback/"+tc.name, func(t *testing.T) {
			account := passthroughArgsFallbackAccount()
			captured := &httpUpstreamRecorder{err: errors.New("must not reach upstream")}
			svc := &OpenAIGatewayService{cfg: passthroughArgsTestConfig(), httpUpstream: captured}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))

			_, err := svc.forwardResponsesViaRawChatCompletions(context.Background(), c, account, []byte(tc.body), time.Now())
			require.ErrorContains(t, err, "input_audio")
			require.Empty(t, captured.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.True(t, IsResponseCommitted(c))
		})
	}

	t.Run("raw_chat_strips_mixed_modalities_and_audio_config", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		ctx := logger.IntoContext(context.Background(), zap.New(core))
		body := []byte(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"modalities":["text","audio"],"audio":{"voice":"alloy","format":"wav"}}`)
		account := rawChatCompletionsTestAccount()
		captured := &httpUpstreamRecorder{err: errors.New("capture raw chat")}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: captured}
		c := adaptiveProtocolTestContext("/v1/chat/completions", body)
		c.Request = c.Request.WithContext(ctx)

		_, err := svc.forwardAsRawChatCompletions(ctx, c, account, body, "")
		require.Error(t, err)
		require.NotEmpty(t, captured.lastBody)
		var outbound map[string]any
		require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
		require.NotContains(t, outbound, "audio")
		require.NotContains(t, outbound, "modalities")
		entries := logs.FilterMessage("openai raw chat unsupported audio parameters ignored").All()
		require.Len(t, entries, 1)
		require.Equal(t, []any{"modalities", "audio"}, entries[0].ContextMap()["ignored_parameters"])
	})

	t.Run("raw_chat_rejects_audio_only_modalities", func(t *testing.T) {
		body := []byte(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"modalities":["audio"],"audio":{"voice":"alloy","format":"wav"}}`)
		account := rawChatCompletionsTestAccount()
		captured := &httpUpstreamRecorder{err: errors.New("must not reach upstream")}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: captured}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))

		_, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
		require.ErrorContains(t, err, "only supports text output")
		require.Empty(t, captured.requests)
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("raw_chat_preserves_text_only_modalities_and_unrelated_models", func(t *testing.T) {
		for _, tc := range []struct {
			model      string
			body       string
			wantAudio  bool
			wantModals bool
		}{
			{model: "gpt-6.3-astra", body: `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"modalities":["text"]}`, wantAudio: false, wantModals: true},
			{model: "gpt-4o", body: `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"modalities":["text","audio"],"audio":{"voice":"alloy","format":"wav"}}`, wantAudio: true, wantModals: true},
		} {
			account := rawChatCompletionsTestAccount()
			captured := &httpUpstreamRecorder{err: errors.New("capture raw chat")}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: captured}
			c := adaptiveProtocolTestContext("/v1/chat/completions", []byte(tc.body))
			_, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, []byte(tc.body), "")
			require.Error(t, err)
			require.NotEmpty(t, captured.lastBody)
			var outbound map[string]any
			require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
			_, hasAudio := outbound["audio"]
			_, hasModals := outbound["modalities"]
			require.Equal(t, tc.wantAudio, hasAudio, tc.model)
			require.Equal(t, tc.wantModals, hasModals, tc.model)
		}
	})
}

// B7 regression: native entrypoints without extra model_mapping must resolve
// local GPT-6.3 effort suffixes to the real upstream model while injecting the
// matching effort, resolve "-openai-compact" to the base model, and preserve
// dated snapshots verbatim.
func TestGPT63NativeEntrypointsResolveLocalEffortAndCompactSuffixes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	okJSON := func(model string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"resp_1","model":%q,"status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5}}`, model))),
		}
	}
	okSSE := func(model string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":%q,\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n", model))),
		}
	}

	for _, tc := range []struct {
		name         string
		accountType  string
		body         string
		groupCeiling string
		groupAction  string
		wantDenied   bool
		wantModel    string
		wantEffort   string
	}{
		{
			name:        "api key resolves -max to base model and injects reasoning.effort=max",
			accountType: AccountTypeAPIKey,
			body:        `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "max",
		},
		{
			name:        "oauth resolves -max to base model and injects reasoning.effort=max",
			accountType: AccountTypeOAuth,
			body:        `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "max",
		},
		{
			name:        "explicit reasoning.effort wins over model suffix",
			accountType: AccountTypeAPIKey,
			body:        `{"model":"gpt-6.3-astra-max","input":"hi","reasoning":{"effort":"low"}}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "low",
		},
		{
			name:         "group ceiling downgrade caps suffix-derived effort",
			accountType:  AccountTypeAPIKey,
			body:         `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			groupCeiling: "high",
			groupAction:  ReasoningEffortOverLimitDowngrade,
			wantModel:    "gpt-6.3-astra",
			wantEffort:   "high",
		},
		{
			name:         "group ceiling deny rejects suffix-derived effort above ceiling",
			accountType:  AccountTypeAPIKey,
			body:         `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			groupCeiling: "high",
			groupAction:  ReasoningEffortOverLimitDeny,
			wantDenied:   true,
		},
		{
			name:        "api key resolves -openai-compact to base model without injecting effort",
			accountType: AccountTypeAPIKey,
			body:        `{"model":"gpt-6.3-astra-openai-compact","input":"hi"}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "",
		},
		{
			name:        "api key preserves dated snapshot verbatim without injecting effort",
			accountType: AccountTypeAPIKey,
			body:        `{"model":"gpt-6.3-astra-2026-12-11","input":"hi"}`,
			wantModel:   "gpt-6.3-astra-2026-12-11",
			wantEffort:  "",
		},
		{
			name:        "oauth preserves dated snapshot verbatim without injecting effort",
			accountType: AccountTypeOAuth,
			body:        `{"model":"gpt-6.3-astra-2026-12-11","input":"hi"}`,
			wantModel:   "gpt-6.3-astra-2026-12-11",
			wantEffort:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var account *Account
			var resp *http.Response
			if tc.accountType == AccountTypeOAuth {
				account = &Account{
					ID: 2, Name: "oauth-suffix", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
					Status:      StatusActive, Schedulable: true,
				}
				resp = okSSE(tc.wantModel)
			} else {
				account = &Account{
					ID: 1, Name: "apikey-suffix", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
					Status:      StatusActive, Schedulable: true,
				}
				resp = okJSON(tc.wantModel)
			}
			upstream := &httpUpstreamRecorder{resp: resp}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			ctx := context.Background()
			if tc.groupCeiling != "" {
				ctx = context.WithValue(ctx, ctxkey.Group, &Group{
					ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
					MaxReasoningEffort: tc.groupCeiling, MaxReasoningEffortOverLimit: tc.groupAction,
				})
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body)).WithContext(ctx)
			c.Request.Header.Set("Content-Type", "application/json")

			result, err := svc.Forward(ctx, c, account, []byte(tc.body))
			if tc.wantDenied {
				require.Error(t, err)
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.Empty(t, upstream.requests)
				require.Equal(t, http.StatusForbidden, rec.Code)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotEmpty(t, upstream.lastBody)
			require.Equal(t, tc.wantModel, gjson.GetBytes(upstream.lastBody, "model").String())
			require.Equal(t, tc.wantEffort, gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
			if tc.wantEffort == "" {
				require.Nil(t, result.ReasoningEffort)
			} else {
				require.NotNil(t, result.ReasoningEffort)
				require.Equal(t, tc.wantEffort, *result.ReasoningEffort)
			}
		})
	}

	// Raw Chat Completions also resolves -max and injects reasoning_effort=max.
	t.Run("raw_chat_resolves_max_suffix", func(t *testing.T) {
		body := []byte(`{"model":"gpt-6.3-astra-max","messages":[{"role":"user","content":"hi"}]}`)
		account := rawChatCompletionsTestAccount()
		captured := &httpUpstreamRecorder{err: errors.New("capture raw chat")}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: captured}
		c := adaptiveProtocolTestContext("/v1/chat/completions", body)
		_, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
		require.Error(t, err)
		require.NotEmpty(t, captured.lastBody)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(captured.lastBody, "model").String())
		require.Equal(t, "max", gjson.GetBytes(captured.lastBody, "reasoning_effort").String())
	})
}

// B8 regression: Compact requests redirected or retried onto gpt-6.3-astra
// (normal Forward and passthrough, legacy /responses/compact and Compact V2)
// must bill using Astra's $8/$40 price card under default billing while
// preserving explicit BillingModelSource overrides.
func TestGPT63CompactFallbackAndMappingBillAtAstraPricing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		inputTokens  = 1000
		outputTokens = 500
		astraCost    = inputTokens*8e-6 + outputTokens*40e-6 // $8/1M in, $40/1M out
		gpt55Cost    = inputTokens*5e-6 + outputTokens*30e-6 // $5/1M in, $30/1M out
	)

	recordCost := func(t *testing.T, res *OpenAIForwardResult, account *Account, billingSource, originalModel, channelMapped string) float64 {
		t.Helper()
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		userRepo := &openAIRecordUsageUserRepoStub{}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
		groupID := int64(21)
		err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  res,
			APIKey:  &APIKey{ID: 101, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1}},
			User:    &User{ID: 201},
			Account: account,
			ChannelUsageFields: ChannelUsageFields{
				OriginalModel:      originalModel,
				ChannelMappedModel: channelMapped,
				BillingModelSource: billingSource,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, usageRepo.lastLog)
		return usageRepo.lastLog.TotalCost
	}

	okAstraCompactResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"resp_astra","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":%d,"output_tokens":%d}}`, inputTokens, outputTokens))),
		}
	}
	ctxExceededResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)),
		}
	}

	for _, tc := range []struct {
		name        string
		passthrough bool
		legacyPath  bool
	}{
		{name: "forward_compact_v2_retry", passthrough: false, legacyPath: false},
		{name: "forward_legacy_compact_mapping", passthrough: false, legacyPath: true},
		{name: "passthrough_compact_v2_retry", passthrough: true, legacyPath: false},
		{name: "passthrough_legacy_compact_mapping", passthrough: true, legacyPath: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var responses []*http.Response
			var path string
			var body []byte
			if tc.legacyPath {
				path = "/v1/responses/compact"
				body = []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"}]}`)
				responses = []*http.Response{okAstraCompactResp()}
			} else {
				path = "/v1/responses"
				body = []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"},{"type":"compaction_trigger"}]}`)
				responses = []*http.Response{ctxExceededResp(), okAstraCompactResp()}
			}
			upstream := &httpUpstreamRecorder{responses: responses}
			cfg := &config.Config{
				Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra"},
			}
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
			account := &Account{
				ID: 31, Name: "compact-billing", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
				Status:      StatusActive, Schedulable: true,
			}
			if tc.legacyPath {
				account.Credentials["compact_model_mapping"] = map[string]any{"gpt-5.5": "gpt-6.3-astra"}
				cfg.Gateway.OpenAICompactModel = ""
			}
			if tc.passthrough {
				account.Extra = map[string]any{"openai_passthrough": true}
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			if !tc.legacyPath {
				MarkOpenAINativeCompactionV2(c)
			}

			result, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, "gpt-5.5", result.Model)
			require.Equal(t, "gpt-6.3-astra", result.UpstreamModel)
			require.Equal(t, "gpt-6.3-astra", result.BillingModel)

			// Default billing source charges Astra ($8/$40), not gpt-5.5 ($5/$30).
			defaultCost := recordCost(t, result, account, "", "gpt-5.5", "")
			require.InDelta(t, astraCost, defaultCost, 1e-12)

			// Explicit user-configured BillingModelSourceRequested still wins.
			requestedCost := recordCost(t, result, account, BillingModelSourceRequested, "gpt-5.5", "")
			require.InDelta(t, gpt55Cost, requestedCost, 1e-12)

			// Explicit BillingModelSourceChannelMapped still wins when channel mapped.
			channelMappedCost := recordCost(t, result, account, BillingModelSourceChannelMapped, "public-alias", "gpt-5.5")
			require.InDelta(t, gpt55Cost, channelMappedCost, 1e-12)
		})
	}
}

// B9 regression: fixed direct HTTP (OAuth/PAT/SetupToken) must emit a
// structured log recording removed logprobs/top_logprobs/include fields when
// normalizing GPT-6.3 Astra requests while preserving reasoning.encrypted_content.
func TestGPT63FixedDirectHTTPLogsRemovedLogprobsControls(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name        string
		accountType string
		authMode    string
	}{
		{name: "oauth", accountType: AccountTypeOAuth},
		{name: "pat", accountType: AccountTypeOAuth, authMode: OpenAIAuthModePersonalAccessToken},
		{name: "setup_token", accountType: AccountTypeSetupToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, restore := captureStructuredLog(t)
			defer restore()

			body := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"}],"top_logprobs":3,"logprobs":true,"include":["message.output_text.logprobs","reasoning.encrypted_content"]}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			account := codexBodyEncodingTestAccount(2630)
			account.Type = tc.accountType
			if tc.authMode != "" {
				account.Credentials[openAIAuthModeCredentialKey] = tc.authMode
			}
			upstream := captureCodexHTTPForward(t, c, account, body, &config.Config{})

			require.False(t, gjson.GetBytes(upstream.lastBody, "top_logprobs").Exists())
			require.False(t, gjson.GetBytes(upstream.lastBody, "logprobs").Exists())
			var include []string
			for _, item := range gjson.GetBytes(upstream.lastBody, "include").Array() {
				include = append(include, item.String())
			}
			require.Equal(t, []string{"reasoning.encrypted_content"}, include)

			for _, field := range []string{"top_logprobs", "logprobs", "include.message.output_text.logprobs"} {
				require.True(t, logs.ContainsFieldValue("ignored_parameters", field), "expected structured log for removed field %s", field)
			}
		})
	}
}

// B1 regression: GPT-6.3 reasoning effort uses a strict five-level allowlist
// (low/medium/high/xhigh/max); unknown values such as "auto" are rejected at
// top-level and active configuration_update items, while "disabled" is allowed
// only on Responses Persistent-aware paths.
func TestGPT63StrictEffortAllowlistRejectsUnknownAndNestedAuto(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "gpt-6.3-astra"

	for _, effort := range []string{"auto", "disabled", "none", "minimal", "ultra", "persistent", "bogus"} {
		require.ErrorContains(t, openai.ValidateGPT63ReasoningEffort(model, effort), "does not support reasoning effort", effort)
	}
	for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		require.NoError(t, openai.ValidateGPT63ReasoningEffort(model, effort), effort)
	}

	for _, tc := range []struct {
		name        string
		passthrough bool
		body        string
	}{
		{name: "forward top-level auto", body: `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"auto"}}`},
		{name: "passthrough top-level auto", passthrough: true, body: `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"auto"}}`},
		{name: "nested config_update auto", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"auto"}}]}`},
		{name: "nested config_update auto followed by empty update", body: `{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"effort":"auto"}},{"type":"configuration_update","reasoning":{}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := rawChatCompletionsTestAccount()
			account.Credentials["base_url"] = "https://api.openai.com/v1"
			if tc.passthrough {
				account.Extra = map[string]any{"openai_passthrough": true}
			}
			capture := &httpUpstreamRecorder{err: errors.New("must not reach upstream")}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")

			_, err := svc.Forward(context.Background(), c, account, []byte(tc.body))
			require.ErrorContains(t, err, "does not support reasoning effort")
			require.Empty(t, capture.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)

			_, wsErr := enforceOpenAIWSGPT63PersistentCeiling([]byte(tc.body), model, nil)
			require.ErrorContains(t, wsErr, "does not support reasoning effort")
		})
	}

	// Superseded historical unknown configuration_update followed by a valid
	// effort stays valid so prior turns do not brick the session.
	superseded := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"auto"}},{"type":"configuration_update","reasoning":{"effort":"low"}}]}`)
	require.NoError(t, validateGPT61RawEffort(superseded, model))

	// Non-Persistent APIs reject "disabled", while Responses Persistent retains it.
	require.ErrorContains(t, validateGPT61RawEffort([]byte(`{"model":"gpt-6.3-astra","reasoning_effort":"disabled"}`), model), "does not support reasoning effort")
	require.ErrorContains(t, validateGPT61RawEffort([]byte(`{"model":"gpt-6.3-astra","output_config":{"effort":"disabled"}}`), model), "does not support reasoning effort")
	require.NoError(t, validateGPT61RawEffort([]byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`), model))
	require.NoError(t, validateGPT61RawEffort([]byte(`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`), model))
}

// R3 B7 regression: OpenAI API-key passthrough admission must use the same
// effective model that is written to the wire for GPT-6.3 local suffixes.
func TestGPT63PassthroughAstraChannelAdmissionMatchesWireModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(66)

	account := &Account{
		ID: 66, Name: "official-astra-passthrough", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, GroupIDs: []int64{groupID},
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
		Extra:       map[string]any{"openai_passthrough": true},
	}
	channelSvc := newTestChannelService(makeStandardRepo(Channel{
		ID: 1, Status: StatusActive, GroupIDs: []int64{groupID},
		RestrictModels: true, BillingModelSource: BillingModelSourceUpstream,
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-6.3-astra"}}},
	}, map[int64]string{groupID: PlatformOpenAI}))
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_astra","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
	}}
	svc := &OpenAIGatewayService{
		cfg:            rawChatCompletionsTestConfig(),
		accountRepo:    stubOpenAIAccountRepo{accounts: []Account{*account}},
		channelService: channelSvc,
		httpUpstream:   upstream,
	}

	selected, err := svc.SelectAccountForModelWithExclusions(context.Background(), &groupID, "", "gpt-6.3-astra-max", nil)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, account.ID, selected.ID)

	body := []byte(`{"model":"gpt-6.3-astra-max","input":"hi"}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	result, err := svc.Forward(context.Background(), c, selected, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 1)
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, "max", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
	require.Equal(t, "gpt-6.3-astra", result.UpstreamModel)
}

// R3 B7 regression: a compact fallback with the same normalized wire model is
// not a model switch and must not trigger another upstream request.
func TestGPT63PassthroughCompactSameEffectiveModelDoesNotRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{
		ID: 67, Name: "official-compact-passthrough", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{
			"api_key": "sk-test", "base_url": "https://api.openai.com/v1",
			"compact_model_mapping": map[string]any{"gpt-5.5": "gpt-6.3-astra-max"},
		},
		Extra: map[string]any{"openai_passthrough": true},
	}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"resp_unexpected_retry","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
		},
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	result, err := svc.Forward(context.Background(), c, account, body)
	require.Error(t, err)
	require.Nil(t, result)
	require.Len(t, upstream.bodies, 1)
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.bodies[0], "model").String())
	require.Equal(t, "max", gjson.GetBytes(upstream.bodies[0], "reasoning.effort").String())
}

// R4 B7 regression: the process-wide compact fallback must retain its local
// effort suffix while the retry decision uses the normalized wire model.
func TestGPT63PassthroughCompactGlobalFallbackPreservesEffort(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{
		ID: 68, Name: "official-global-compact-passthrough", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
		Extra:       map[string]any{"openai_passthrough": true},
	}
	cfg := &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra-max"}}
	svc := &OpenAIGatewayService{cfg: cfg}
	body := []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"}]}`)
	errorBody := []byte(`{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)

	t.Run("fallback_retry", func(t *testing.T) {
		c := newOpenAICompactFallbackTestContext(t, "/v1/responses/compact")
		retryBody, fallbackModel, retry, err := svc.prepareOpenAICompactFallbackRetryWithContext(
			context.Background(), c, account, "gpt-5.5", body, http.StatusBadRequest,
			"context window exceeded", errorBody, false,
		)
		require.NoError(t, err)
		require.True(t, retry)
		require.Equal(t, "gpt-6.3-astra", fallbackModel)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(retryBody, "model").String())
		require.Equal(t, "max", gjson.GetBytes(retryBody, "reasoning.effort").String())
	})

	t.Run("legacy_initial", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{responses: []*http.Response{
			{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(errorBody)),
			},
			{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"resp_unexpected_retry","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			},
		}}
		svc.httpUpstream = upstream
		c := newOpenAICompactFallbackTestContext(t, "/v1/responses/compact")
		result, err := svc.Forward(context.Background(), c, account, body)
		require.Error(t, err)
		require.Nil(t, result)
		require.Len(t, upstream.bodies, 1)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.bodies[0], "model").String())
		require.Equal(t, "max", gjson.GetBytes(upstream.bodies[0], "reasoning.effort").String())
	})
}

// R5-1 regression: a global Astra compact fallback mapped to a non-Astra
// target must not carry the Astra local effort suffix onto the retry request.
func TestGPT63CompactFallbackMappedNonAstraDoesNotInheritAstraEffort(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{
		ID: 70, Name: "official-mapped-compact", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://api.openai.com/v1",
			"model_mapping": map[string]any{
				"gpt-5.5":           "gpt-5.5",
				"gpt-6.3-astra-max": "gpt-4.1",
			},
		},
	}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"resp_mapped","model":"gpt-4.1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
		},
	}}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra-max"}},
		httpUpstream: upstream,
	}
	c := newOpenAICompactFallbackTestContext(t, "/v1/responses")
	MarkOpenAINativeCompactionV2(c)
	body := []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"},{"type":"compaction_trigger"}]}`)

	result, err := svc.Forward(context.Background(), c, account, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, "gpt-5.5", gjson.GetBytes(upstream.bodies[0], "model").String())
	require.Equal(t, "gpt-4.1", gjson.GetBytes(upstream.bodies[1], "model").String())
	require.False(t, gjson.GetBytes(upstream.bodies[1], "reasoning.effort").Exists(), "retry body: %s", upstream.bodies[1])
}

// R4 B7 regression: third-party passthrough admission and the wire request
// must both preserve a non-vendor-prefixed GPT-6.3 local suffix.
func TestGPT63ThirdPartyRelayPassthroughAdmissionMatchesWireModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(166)
	account := &Account{
		ID: 69, Name: "third-party-suffix-passthrough", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, GroupIDs: []int64{groupID},
		Credentials: map[string]any{"api_key": "sk-relay", "base_url": "https://relay.example/v1"},
		Extra:       map[string]any{"openai_passthrough": true},
	}
	channelSvc := newTestChannelService(makeStandardRepo(Channel{
		ID: 1, Status: StatusActive, GroupIDs: []int64{groupID},
		RestrictModels: true, BillingModelSource: BillingModelSourceUpstream,
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-6.3-astra-max"}}},
	}, map[int64]string{groupID: PlatformOpenAI}))
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_relay_astra","model":"gpt-6.3-astra-max","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
	}}
	svc := &OpenAIGatewayService{
		cfg:            rawChatCompletionsTestConfig(),
		accountRepo:    stubOpenAIAccountRepo{accounts: []Account{*account}},
		channelService: channelSvc,
		httpUpstream:   upstream,
	}

	selected, err := svc.SelectAccountForModelWithExclusions(context.Background(), &groupID, "", "gpt-6.3-astra-max", nil)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, account.ID, selected.ID)

	body := []byte(`{"model":"gpt-6.3-astra-max","input":"hi"}`)
	c := newOpenAICompactFallbackTestContext(t, "/v1/responses")
	result, err := svc.Forward(context.Background(), c, selected, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 1)
	require.Equal(t, "gpt-6.3-astra-max", gjson.GetBytes(upstream.bodies[0], "model").String())
}

// B7 regression: official OpenAI API Key and OAuth passthrough (HTTP and WS
// first + follow-up frames) must resolve local GPT-6.3 effort/compact suffixes
// without rewriting third-party relay vendor-namespaced models (N4).
func TestGPT63PassthroughHTTPAndWSResolveLocalSuffixes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	okJSON := func(model string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"resp_pt","model":%q,"status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5}}`, model))),
		}
	}
	okSSE := func(model string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_pt\",\"model\":%q,\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n", model))),
		}
	}

	// 1. HTTP passthrough matrix (official API Key, OAuth, ceiling, explicit override, relay N4 guard).
	for _, tc := range []struct {
		name         string
		accountType  string
		baseURL      string
		body         string
		groupCeiling string
		groupAction  string
		wantDenied   bool
		wantModel    string
		wantEffort   string
	}{
		{
			name:        "official apikey resolves -max suffix",
			accountType: AccountTypeAPIKey,
			baseURL:     "https://api.openai.com/v1",
			body:        `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "max",
		},
		{
			name:        "official oauth resolves -max suffix",
			accountType: AccountTypeOAuth,
			body:        `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "max",
		},
		{
			name:        "official apikey resolves -openai-compact without injecting effort",
			accountType: AccountTypeAPIKey,
			baseURL:     "https://api.openai.com/v1",
			body:        `{"model":"gpt-6.3-astra-openai-compact","input":"hi"}`,
			wantModel:   "gpt-6.3-astra",
			wantEffort:  "",
		},
		{
			name:        "official apikey preserves dated snapshot verbatim",
			accountType: AccountTypeAPIKey,
			baseURL:     "https://api.openai.com/v1",
			body:        `{"model":"gpt-6.3-astra-2026-12-11","input":"hi"}`,
			wantModel:   "gpt-6.3-astra-2026-12-11",
			wantEffort:  "",
		},
		{
			name:         "explicit low wins over -max suffix under high/deny",
			accountType:  AccountTypeAPIKey,
			baseURL:      "https://api.openai.com/v1",
			body:         `{"model":"gpt-6.3-astra-max","input":"hi","reasoning":{"effort":"low"}}`,
			groupCeiling: "high",
			groupAction:  ReasoningEffortOverLimitDeny,
			wantModel:    "gpt-6.3-astra",
			wantEffort:   "low",
		},
		{
			name:         "implicit -max suffix denied under high/deny",
			accountType:  AccountTypeAPIKey,
			baseURL:      "https://api.openai.com/v1",
			body:         `{"model":"gpt-6.3-astra-max","input":"hi"}`,
			groupCeiling: "high",
			groupAction:  ReasoningEffortOverLimitDeny,
			wantDenied:   true,
		},
		{
			name:        "third-party relay passthrough preserves vendor namespace",
			accountType: AccountTypeAPIKey,
			baseURL:     "https://relay.example/v1",
			body:        `{"model":"openai/gpt-6.3-astra","input":"hi"}`,
			wantModel:   "openai/gpt-6.3-astra",
			wantEffort:  "",
		},
	} {
		t.Run("http_passthrough/"+tc.name, func(t *testing.T) {
			var account *Account
			var resp *http.Response
			if tc.accountType == AccountTypeOAuth {
				account = &Account{
					ID: 71, Name: "oauth-pt", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
					Extra:       map[string]any{"openai_passthrough": true},
					Status:      StatusActive, Schedulable: true,
				}
				resp = okSSE(tc.wantModel)
			} else {
				account = &Account{
					ID: 72, Name: "apikey-pt", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-test", "base_url": tc.baseURL},
					Extra:       map[string]any{"openai_passthrough": true},
					Status:      StatusActive, Schedulable: true,
				}
				resp = okJSON(tc.wantModel)
			}
			upstream := &httpUpstreamRecorder{resp: resp}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			ctx := context.Background()
			if tc.groupCeiling != "" {
				ctx = context.WithValue(ctx, ctxkey.Group, &Group{
					ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
					MaxReasoningEffort: tc.groupCeiling, MaxReasoningEffortOverLimit: tc.groupAction,
				})
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body)).WithContext(ctx)
			c.Request.Header.Set("Content-Type", "application/json")

			res, err := svc.Forward(ctx, c, account, []byte(tc.body))
			if tc.wantDenied {
				require.Error(t, err)
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.Empty(t, upstream.requests)
				require.Equal(t, http.StatusForbidden, rec.Code)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, res)
			require.NotEmpty(t, upstream.lastBody)
			require.Equal(t, tc.wantModel, gjson.GetBytes(upstream.lastBody, "model").String())
			require.Equal(t, tc.wantEffort, gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
		})
	}

	// 2. WS passthrough: official API Key resolves first frame, follow-up frame
	// with suffix, follow-up frame with -openai-compact, and follow-up omitting model.
	t.Run("ws_passthrough/official_first_and_followup_frames", func(t *testing.T) {
		controlCtx, cancelControl := context.WithCancelCause(context.Background())
		defer cancelControl(context.Canceled)

		upstream := newStagedPassthroughConn()
		account := passthroughLifecycleAccount()
		account.Credentials["base_url"] = "https://api.openai.com/v1"
		account.Extra["openai_passthrough"] = true

		server, _ := startPassthroughHookRecordingServer(
			t,
			controlCtx,
			newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream),
			account,
			nil,
		)
		defer server.Close()

		dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
		clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		cancelDial()
		require.NoError(t, err)
		defer func() { _ = clientConn.CloseNow() }()

		sendTurn := func(frame, respID string) []byte {
			t.Helper()
			wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			require.NoError(t, clientConn.Write(wctx, coderws.MessageText, []byte(frame)))
			cancel()
			written := requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
			upstream.Send(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"model":"gpt-6.3-astra","usage":{"input_tokens":5,"output_tokens":3}}}`, respID))
			ev, readErr := readPassthroughLifecycleFrame(t, clientConn, 2*time.Second)
			require.NoError(t, readErr)
			require.Equal(t, "response.completed", gjson.GetBytes(ev, "type").String())
			return written
		}

		turn1 := sendTurn(`{"type":"response.create","model":"gpt-6.3-astra-max","input":"hi"}`, "resp_ws_pt_1")
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(turn1, "model").String())
		require.Equal(t, "max", gjson.GetBytes(turn1, "reasoning.effort").String())

		turn2 := sendTurn(`{"type":"response.create","model":"gpt-6.3-astra-xhigh","previous_response_id":"resp_ws_pt_1","input":"next"}`, "resp_ws_pt_2")
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(turn2, "model").String())
		require.Equal(t, "xhigh", gjson.GetBytes(turn2, "reasoning.effort").String())

		turn3 := sendTurn(`{"type":"response.create","model":"gpt-6.3-astra-openai-compact","previous_response_id":"resp_ws_pt_2","input":"compact"}`, "resp_ws_pt_3")
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(turn3, "model").String())
		require.Empty(t, gjson.GetBytes(turn3, "reasoning.effort").String())

		turn4 := sendTurn(`{"type":"response.create","previous_response_id":"resp_ws_pt_3","input":"inherit"}`, "resp_ws_pt_4")
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(turn4, "model").String())
		require.Equal(t, "max", gjson.GetBytes(turn4, "reasoning.effort").String())
	})

	// 3. WS passthrough on third-party relay preserves vendor-namespaced slug verbatim (N4).
	t.Run("ws_passthrough/relay_preserves_vendor_namespace", func(t *testing.T) {
		controlCtx, cancelControl := context.WithCancelCause(context.Background())
		defer cancelControl(context.Canceled)

		upstream := newStagedPassthroughConn()
		account := passthroughLifecycleAccount()
		account.Credentials["base_url"] = "https://relay.example/v1"
		account.Extra["openai_passthrough"] = true

		server, _ := startPassthroughHookRecordingServer(
			t,
			controlCtx,
			newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream),
			account,
			nil,
		)
		defer server.Close()

		dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
		clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		cancelDial()
		require.NoError(t, err)
		defer func() { _ = clientConn.CloseNow() }()

		wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		require.NoError(t, clientConn.Write(wctx, coderws.MessageText, []byte(`{"type":"response.create","model":"openai/gpt-6.3-astra","input":"hi"}`)))
		cancel()
		written := requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
		require.Equal(t, "openai/gpt-6.3-astra", gjson.GetBytes(written, "model").String())
		require.Empty(t, gjson.GetBytes(written, "reasoning.effort").String())
	})
}

// N1 regression: native Chat-only accounts (/v1/chat/completions) must reject
// unbounded GPT-6.3 Persistent semantics (reasoning_effort="disabled" or
// reasoning.experimental.persistent) with HTTP 400 while preserving group
// ceiling downgrade and deny behavior.
func TestGPT63RawChatCompletionsRejectsUnboundedPersistent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name  string
		extra map[string]any
		body  string
	}{
		{
			name:  "forced chat-only rejects reasoning_effort=disabled",
			extra: map[string]any{"openai_responses_mode": "force_chat_completions"},
			body:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"disabled"}`,
		},
		{
			name:  "probed chat-only rejects reasoning_effort=disabled",
			extra: map[string]any{"openai_responses_supported": false},
			body:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"disabled"}`,
		},
		{
			name:  "forced chat-only rejects experimental persistent",
			extra: map[string]any{"openai_responses_mode": "force_chat_completions"},
			body:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := rawChatCompletionsTestAccount()
			account.Credentials["base_url"] = "https://api.openai.com/v1"
			account.Extra = tc.extra
			capture := &httpUpstreamRecorder{err: errors.New("must not reach upstream")}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")

			_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(tc.body), "", "")
			require.ErrorContains(t, err, "persistent reasoning requires Responses API")
			require.Empty(t, capture.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.True(t, IsResponseCommitted(c))
		})
	}

	// Group ceiling with downgrade still caps disabled -> high on raw Chat.
	t.Run("group ceiling downgrade rewrites disabled to high", func(t *testing.T) {
		downgradeCtx := context.WithValue(context.Background(), ctxkey.Group, &Group{
			ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
			MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
		})
		account := rawChatCompletionsTestAccount()
		account.Credentials["base_url"] = "https://api.openai.com/v1"
		account.Extra = map[string]any{"openai_responses_mode": "force_chat_completions"}
		capture := &httpUpstreamRecorder{err: errors.New("capture outbound chat")}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
		body := []byte(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"disabled"}`)
		c := adaptiveProtocolTestContext("/v1/chat/completions", body)
		c.Request = c.Request.WithContext(downgradeCtx)

		_, err := svc.ForwardAsChatCompletions(downgradeCtx, c, account, body, "", "")
		require.Error(t, err)
		require.NotEmpty(t, capture.lastBody)
		require.Equal(t, "high", gjson.GetBytes(capture.lastBody, "reasoning_effort").String())
	})
}

// N2 regression: standard WS ingress must evaluate group ceiling against an
// explicit reasoning.effort ("low") rather than falsely denying on an
// overridden model suffix ("-max") on both first and follow-up turns.
func TestGPT63WSIngressExplicitEffortOverridesSuffixUnderDenyCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newWSSvc := func(t *testing.T, events [][]byte) (*OpenAIGatewayService, *openAIWSCaptureConn) {
		t.Helper()
		cfg := &config.Config{}
		cfg.Security.URLAllowlist.Enabled = false
		cfg.Security.URLAllowlist.AllowInsecureHTTP = true
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.OAuthEnabled = true
		cfg.Gateway.OpenAIWS.APIKeyEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
		cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
		cfg.Gateway.OpenAIWS.QueueLimitPerConn = 8
		cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

		captureConn := &openAIWSCaptureConn{events: events}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: captureConn})
		return &OpenAIGatewayService{
			cfg:              cfg,
			httpUpstream:     &httpUpstreamRecorder{},
			cache:            &stubGatewayCache{},
			openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
			toolCorrector:    NewCodexToolCorrector(),
			openaiWSPool:     pool,
		}, captureConn
	}

	denyHooks := &OpenAIWSIngressHooks{
		MaxReasoningEffort:          "high",
		MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
	}
	account := &Account{
		ID: 963, Name: "openai-ws-n2", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
		Extra:       map[string]any{"responses_websockets_v2_enabled": true},
	}

	t.Run("explicit low wins over -max suffix under high/deny", func(t *testing.T) {
		svc, captureConn := newWSSvc(t, [][]byte{
			[]byte(`{"type":"response.completed","response":{"id":"resp_n2_1","model":"gpt-6.3-astra","usage":{"input_tokens":5,"output_tokens":3}}}`),
		})
		serverErrCh := make(chan error, 1)
		wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
			if err != nil {
				serverErrCh <- err
				return
			}
			defer func() { _ = conn.CloseNow() }()
			rec := httptest.NewRecorder()
			ginCtx, _ := gin.CreateTestContext(rec)
			ginCtx.Request = r.Clone(r.Context())
			readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			_, firstMsg, readErr := conn.Read(readCtx)
			cancel()
			if readErr != nil {
				serverErrCh <- readErr
				return
			}
			serverErrCh <- svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "sk-test", firstMsg, denyHooks)
		}))
		defer wsServer.Close()

		dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
		clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
		cancelDial()
		require.NoError(t, err)
		defer func() { _ = clientConn.CloseNow() }()

		wctx, cancelW := context.WithTimeout(context.Background(), 3*time.Second)
		require.NoError(t, clientConn.Write(wctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.3-astra-max","stream":true,"input":"hi","reasoning":{"effort":"low"}}`)))
		cancelW()

		rctx, cancelR := context.WithTimeout(context.Background(), 3*time.Second)
		_, event, readErr := clientConn.Read(rctx)
		cancelR()
		require.NoError(t, readErr)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
		require.NoError(t, clientConn.Close(coderws.StatusNormalClosure, "done"))

		require.Len(t, captureConn.writes, 1)
		require.Equal(t, "gpt-6.3-astra", captureConn.writes[0]["model"])
		reasoning, ok := captureConn.writes[0]["reasoning"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "low", reasoning["effort"])
	})

	t.Run("implicit -max suffix without explicit effort is still denied under high/deny", func(t *testing.T) {
		svc, captureConn := newWSSvc(t, nil)
		serverErrCh := make(chan error, 1)
		wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
			if err != nil {
				serverErrCh <- err
				return
			}
			defer func() { _ = conn.CloseNow() }()
			rec := httptest.NewRecorder()
			ginCtx, _ := gin.CreateTestContext(rec)
			ginCtx.Request = r.Clone(r.Context())
			readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			_, firstMsg, readErr := conn.Read(readCtx)
			cancel()
			if readErr != nil {
				serverErrCh <- readErr
				return
			}
			serverErrCh <- svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "sk-test", firstMsg, denyHooks)
		}))
		defer wsServer.Close()

		dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
		clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
		cancelDial()
		require.NoError(t, err)
		defer func() { _ = clientConn.CloseNow() }()

		wctx, cancelW := context.WithTimeout(context.Background(), 3*time.Second)
		require.NoError(t, clientConn.Write(wctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.3-astra-max","stream":true,"input":"hi"}`)))
		cancelW()

		srvErr := <-serverErrCh
		require.Error(t, srvErr)
		require.True(t, IsReasoningEffortPolicyDenied(srvErr))
		require.Empty(t, captureConn.writes)
	})
}

// N3 regression: non-Astra compact mappings and retries (e.g. gpt-5.5 ->
// gpt-5.5-pro) must preserve the baseline default billing model (gpt-5.5,
// $0.02 for 1000in/500out) on both normal Forward and passthrough.
func TestGPT63NonAstraCompactPreservesOriginalDefaultBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		inputTokens  = 1000
		outputTokens = 500
		gpt55Cost    = inputTokens*5e-6 + outputTokens*30e-6 // $0.02
	)
	okProResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"resp_pro","model":"gpt-5.5-pro","status":"completed","output":[],"usage":{"input_tokens":%d,"output_tokens":%d}}`, inputTokens, outputTokens))),
		}
	}
	ctxExceededResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)),
		}
	}

	for _, tc := range []struct {
		name        string
		passthrough bool
		legacyPath  bool
	}{
		{name: "forward_legacy_compact_mapping", passthrough: false, legacyPath: true},
		{name: "passthrough_legacy_compact_mapping", passthrough: true, legacyPath: true},
		{name: "forward_compact_v2_retry", passthrough: false, legacyPath: false},
		{name: "passthrough_compact_v2_retry", passthrough: true, legacyPath: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var responses []*http.Response
			var path string
			var body []byte
			if tc.legacyPath {
				path = "/v1/responses/compact"
				body = []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"}]}`)
				responses = []*http.Response{okProResp()}
			} else {
				path = "/v1/responses"
				body = []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"compact"},{"type":"compaction_trigger"}]}`)
				responses = []*http.Response{ctxExceededResp(), okProResp()}
			}
			upstream := &httpUpstreamRecorder{responses: responses}
			cfg := &config.Config{
				Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-5.5-pro"},
			}
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
			account := &Account{
				ID: 33, Name: "non-astra-compact", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
				Status:      StatusActive, Schedulable: true,
			}
			if tc.legacyPath {
				account.Credentials["compact_model_mapping"] = map[string]any{"gpt-5.5": "gpt-5.5-pro"}
				cfg.Gateway.OpenAICompactModel = ""
			}
			if tc.passthrough {
				account.Extra = map[string]any{"openai_passthrough": true}
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			if !tc.legacyPath {
				MarkOpenAINativeCompactionV2(c)
			}

			result, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, "gpt-5.5-pro", gjson.GetBytes(upstream.lastBody, "model").String())
			require.Equal(t, "gpt-5.5-pro", result.UpstreamModel)

			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			userRepo := &openAIRecordUsageUserRepoStub{}
			usageSvc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
			groupID := int64(21)
			require.NoError(t, usageSvc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result:  result,
				APIKey:  &APIKey{ID: 101, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1}},
				User:    &User{ID: 201},
				Account: account,
				ChannelUsageFields: ChannelUsageFields{
					OriginalModel: "gpt-5.5",
				},
			}))
			require.NotNil(t, usageRepo.lastLog)
			require.InDelta(t, gpt55Cost, usageRepo.lastLog.TotalCost, 1e-12)
		})
	}
}

// N4 regression: third-party relay OpenAI API Key accounts with explicit
// vendor-namespaced model mappings (e.g. "openai/gpt-6.3-astra") must send the
// configured relay slug verbatim rather than stripping the vendor prefix.
func TestGPT63ThirdPartyRelayPreservesVendorNamespacedModelMapping(t *testing.T) {
	gin.SetMode(gin.TestMode)

	relayAcct := &Account{
		ID: 41, Name: "third-party-relay", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"api_key":  "sk-relay",
			"base_url": "https://relay.example/v1",
			"model_mapping": map[string]any{
				"public-astra": "openai/gpt-6.3-astra",
				"public-dated": "openai/gpt-6.3-astra-2026-12-11",
			},
		},
	}
	officialAPIKey := &Account{
		ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-official", "base_url": "https://api.openai.com/v1"},
	}
	oauthAcct := &Account{ID: 43, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	// Unit matrix on normalizeOpenAIModelForUpstream.
	require.Equal(t, "openai/gpt-6.3-astra", normalizeOpenAIModelForUpstream(relayAcct, "openai/gpt-6.3-astra"))
	require.Equal(t, "openai/gpt-6.3-astra-2026-12-11", normalizeOpenAIModelForUpstream(relayAcct, "openai/gpt-6.3-astra-2026-12-11"))
	require.Equal(t, "openrouter/openai/gpt-6.3-astra", normalizeOpenAIModelForUpstream(relayAcct, "openrouter/openai/gpt-6.3-astra"))
	require.Equal(t, "gpt-6.3-astra", normalizeOpenAIModelForUpstream(relayAcct, "gpt-6.3-astra-max"))
	require.Equal(t, "gpt-6.3-astra", normalizeOpenAIModelForUpstream(officialAPIKey, "openai/gpt-6.3-astra"))
	require.Equal(t, "gpt-6.3-astra-2026-12-11", normalizeOpenAIModelForUpstream(officialAPIKey, "openai/gpt-6.3-astra-2026-12-11"))
	require.Equal(t, "gpt-6.3-astra", normalizeOpenAIModelForUpstream(oauthAcct, "openai/gpt-6.3-astra"))

	// Real HTTP Forward (/v1/responses) on relay preserves vendor-namespaced slug.
	for _, tc := range []struct {
		reqModel  string
		wantModel string
	}{
		{reqModel: "public-astra", wantModel: "openai/gpt-6.3-astra"},
		{reqModel: "public-dated", wantModel: "openai/gpt-6.3-astra-2026-12-11"},
	} {
		t.Run("forward/"+tc.reqModel, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"input":"hi"}`, tc.reqModel))
			capture := &httpUpstreamRecorder{err: errors.New("capture relay outbound")}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
			c := adaptiveProtocolTestContext("/v1/responses", body)
			_, err := svc.Forward(context.Background(), c, relayAcct, body)
			require.Error(t, err)
			require.NotEmpty(t, capture.lastBody)
			require.Equal(t, tc.wantModel, gjson.GetBytes(capture.lastBody, "model").String())
		})
	}

	// Real raw Chat Completions on relay also preserves vendor-namespaced slug.
	t.Run("raw_chat/public-astra", func(t *testing.T) {
		body := []byte(`{"model":"public-astra","messages":[{"role":"user","content":"hi"}]}`)
		capture := &httpUpstreamRecorder{err: errors.New("capture relay raw chat")}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
		c := adaptiveProtocolTestContext("/v1/chat/completions", body)
		_, err := svc.forwardAsRawChatCompletions(context.Background(), c, relayAcct, body, "")
		require.Error(t, err)
		require.NotEmpty(t, capture.lastBody)
		require.Equal(t, "openai/gpt-6.3-astra", gjson.GetBytes(capture.lastBody, "model").String())
	})
}
