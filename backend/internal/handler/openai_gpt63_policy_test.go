//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureForwardErrorResponseSkipsCommittedPolicyDeniedResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &OpenAIGatewayHandler{}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))

	// Simulate post-mapping policy denial writing a 403 JSON response with
	// MarkResponseCommitted(c) set. ensureForwardErrorResponse must NOT append a
	// fallback SSE response.failed frame onto the JSON body.
	service.MarkResponseCommitted(c)
	c.JSON(http.StatusForbidden, gin.H{
		"error": gin.H{
			"type":    "permission_error",
			"message": `reasoning effort "disabled" exceeds this group's limit of "high"`,
		},
	})

	wroteFallback := h.ensureForwardErrorResponse(c, false)
	require.False(t, wroteFallback)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.NotContains(t, recorder.Body.String(), "event: response.failed")
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &decoded))
}

func TestEnsureForwardErrorResponseSkipsCommittedCodexCompatibility400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "ingress", body: `{"model":"gpt-5.5","commands":"unsupported"}`},
		{name: "image-only", body: `{"model":"gpt-image-2.6-flare","input":"draw"}`},
		{name: "unverified forced image", body: `{"model":"gpt-6.2-sol","input":"draw","tools":[{"type":"image_generation"}],"tool_choice":{"type":"image_generation"}}`},
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(tc.name+"/passthrough="+strconv.FormatBool(passthrough), func(t *testing.T) {
				upstream := &openAIResponsesFailoverCancelUpstream{}
				h := newOpenAIImagesSizeRoutingTestHandler(t, nil, upstream)
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
				c.Set("api_key", &service.APIKey{Group: &service.Group{AllowImageGeneration: true}})
				service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
				account := &service.Account{
					ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "test-token", "chatgpt_account_id": "test-account"},
					Extra:       map[string]any{"openai_oauth_passthrough": passthrough},
				}
				account.SetUpstreamModelMetadataSnapshot(service.UpstreamModelMetadataSnapshot{Models: map[string]service.UpstreamModelMetadata{
					"gpt-6.2-sol": {ID: "gpt-6.2-sol", CodexToolCapabilities: map[string]json.RawMessage{"use_responses_lite": json.RawMessage(`true`)}},
				}})
				_, err := h.gatewayService.Forward(c.Request.Context(), c, account, []byte(tc.body))
				require.Error(t, err)
				require.Empty(t, upstream.calls())
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
				before := recorder.Body.String()
				require.True(t, json.Valid(recorder.Body.Bytes()), before)
				wroteFallback := h.ensureForwardErrorResponse(c, false)
				assert.False(t, wroteFallback)
				assert.True(t, service.IsResponseCommitted(c))
				assert.Equal(t, before, recorder.Body.String())
				assert.NotContains(t, recorder.Body.String(), "event: response.failed")
				assert.True(t, json.Valid(recorder.Body.Bytes()))
				assert.Empty(t, service.GetOpsStreamErrors(c))
			})
		}
	}
}

func TestOpenAIWSReasoningEffortPolicyForCompositePoolAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	apiKey := &service.APIKey{
		Group: &service.Group{
			ID:                          10,
			Platform:                    service.PlatformComposite,
			MaxReasoningEffort:          "high",
			MaxReasoningEffortOverLimit: service.ReasoningEffortOverLimitDeny,
			ReasoningEffortMappings:     []service.ReasoningEffortMapping{{From: "max", To: "high"}},
		},
	}

	// Selected OpenAI account in a composite pool (both resolved and unresolved fallback)
	// inherits the group's WS policy.
	for _, resolved := range []bool{false, true} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		req := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		if resolved {
			req = req.WithContext(service.WithResolvedTargetPlatform(req.Context(), service.PlatformOpenAI))
		}
		c.Request = req

		maxEffort, mappings, overLimit, ok := openAIWSReasoningEffortPolicyForAccount(c, apiKey, &service.Account{Platform: service.PlatformOpenAI})
		require.True(t, ok)
		require.Equal(t, "high", maxEffort)
		require.Equal(t, service.ReasoningEffortOverLimitDeny, overLimit)
		require.Len(t, mappings, 1)

		// Grok target / account does not inherit OpenAI policy.
		grokCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		grokReq := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		if resolved {
			grokReq = grokReq.WithContext(service.WithResolvedTargetPlatform(grokReq.Context(), service.PlatformGrok))
		}
		grokCtx.Request = grokReq
		maxEffort, mappings, overLimit, ok = openAIWSReasoningEffortPolicyForAccount(grokCtx, apiKey, &service.Account{Platform: service.PlatformGrok})
		require.False(t, ok)
		require.Empty(t, maxEffort)
		require.Empty(t, mappings)
		require.Empty(t, overLimit)
	}
}

func TestOpenAIResponsesHandlerReturnsClean400JSONForGPT63ValidationErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name            string
		account         service.Account
		body            string
		wantMessagePart string
	}{
		{
			name: "native responses rejects none effort with clean 400 JSON",
			account: service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			},
			body:            `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"none"}}`,
			wantMessagePart: "does not support reasoning effort",
		},
		{
			name: "native responses rejects minimal effort with clean 400 JSON",
			account: service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			},
			body:            `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"minimal"}}`,
			wantMessagePart: "does not support reasoning effort",
		},
		{
			name: "native responses rejects raw UI ultra effort with clean 400 JSON",
			account: service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			},
			body:            `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"ultra"}}`,
			wantMessagePart: "does not support reasoning effort",
		},
		{
			name: "native responses rejects raw UI persistent effort with clean 400 JSON",
			account: service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			},
			body:            `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"persistent"}}`,
			wantMessagePart: "does not support reasoning effort",
		},
		{
			name: "native responses rejects nested configuration_update effort with clean 400 JSON",
			account: service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
			},
			body:            `{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"ultra"}}],"reasoning":{"effort":"low"}}`,
			wantMessagePart: "does not support reasoning effort",
		},
		{
			name: "chat-only fallback rejects input_audio with clean 400 JSON",
			account: service.Account{
				ID: 2, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
				Extra:       map[string]any{"openai_responses_mode": "force_chat_completions"},
			},
			body:            `{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_text","text":"transcribe"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
			wantMessagePart: "input_audio",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &openAIResponsesFailoverCancelUpstream{}
			h := newOpenAIImagesSizeRoutingTestHandler(t, []service.Account{tc.account}, upstream)

			rec, _ := serveOpenAIResponsesSizeRoutingRequest(h, 11, tc.body)

			require.Empty(t, upstream.calls(), "validation error must not reach upstream")
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Result().Header.Get("Content-Type"), "application/json")
			require.NotContains(t, rec.Body.String(), "event: response.failed", "must not append fallback SSE after 400 JSON")
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded), "full HTTP 400 body must be valid JSON: %s", rec.Body.String())
			errObj, ok := decoded["error"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "invalid_request_error", errObj["type"])
			require.Contains(t, errObj["message"], tc.wantMessagePart)
		})
	}
}
