//go:build unit

package service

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
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const publicPersistent = `{"experimental":{"persistent":{},"other":1},"summary":"auto"}`

func TestPublicPersistentUsage(t *testing.T) {
	for _, reasoning := range []string{publicPersistent, `{"effort":"disabled","context":"all_turns"}`} {
		for _, body := range []string{
			fmt.Sprintf(`{"model":"gpt-6.3-astra","reasoning":%s}`, reasoning),
			fmt.Sprintf(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":%s}]}`, reasoning),
		} {
			t.Run(body, func(t *testing.T) {
				got, changed, err := ApplyOpenAIReasoningEffortPolicy([]byte(body), "", nil, "")
				require.NoError(t, err)
				require.False(t, changed)
				require.Equal(t, body, string(got))
				assertAstraUsage(t, got, "persistent", "persistent")
			})
		}
	}
}

func TestPublicPersistentCapped(t *testing.T) {
	body := []byte(fmt.Sprintf(`{"model":"alias","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":%s},{"type":"configuration_update","reasoning":{}}]}`, publicPersistent))
	capped, err := enforceOpenAIWSGPT63PersistentCeiling(body, astraUsageModel, &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh"})
	require.NoError(t, err)
	require.Equal(t, "xhigh", gjson.GetBytes(capped, "input.1.reasoning.effort").String())
	require.False(t, gjson.GetBytes(capped, "input.1.reasoning.experimental.persistent").Exists())
	require.Equal(t, "1", gjson.GetBytes(capped, "input.1.reasoning.experimental.other").String())
	require.Equal(t, "max", gjson.GetBytes(capped, "input.0.reasoning.effort").String())
	require.Equal(t, "low", gjson.GetBytes(capped, "reasoning.effort").String())
	assertAstraUsage(t, body, "persistent", "persistent")
	assertAstraUsage(t, capped, "xhigh", "xhigh")
	_, err = enforceOpenAIWSGPT63PersistentCeiling(body, astraUsageModel, &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh", MaxReasoningEffortOverLimit: "deny"})
	require.True(t, IsReasoningEffortPolicyDenied(err))
}

func astraTestSSE(id string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf("data: %s\n\ndata: [DONE]\n\n", astraTestCompleted(id))))}
}

func astraTestCompleted(id string) []byte {
	return []byte(fmt.Sprintf(`{"type":"response.completed","response":{"model":"gpt-6.3-astra","id":%q,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":2}}}`, id))
}

func TestAstraChatShape(t *testing.T) {
	for _, tc := range []struct{ ceiling, want string }{{"", "persistent"}, {"xhigh", "xhigh"}} {
		t.Run(tc.want, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}],"reasoning":{"effort":"low"}}`)
			upstream := &httpUpstreamRecorder{resp: astraTestSSE("resp_chat")}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1, Credentials: map[string]any{"api_key": "test"}, Extra: map[string]any{"openai_responses_supported": true}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			result, err := svc.ForwardAsChatCompletions(WithOpenAIReasoningEffortPolicy(context.Background(), tc.ceiling, nil, ""), c, account, body, "", "")
			require.NoError(t, err)
			require.Equal(t, tc.want, optionalStringValue(result.ReasoningEffort))
			require.Equal(t, "low", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
			require.Equal(t, tc.want, optionalStringValue(extractOpenAIReasoningEffortFromBody(upstream.lastBody, astraUsageModel)))
		})
	}
}

func TestAstraIngress(t *testing.T) {
	for _, bridge := range []bool{false, true} {
		t.Run(fmt.Sprintf("bridge=%t", bridge), func(t *testing.T) {
			cfg := &config.Config{}
			ws := &cfg.Gateway.OpenAIWS
			ws.Enabled = true
			ws.APIKeyEnabled = true
			ws.ResponsesWebsocketsV2 = true
			ws.HTTPBridgeEnabled = bridge
			ws.HTTPBridgeThresholdBytes = 1
			ws.MaxConnsPerAccount = 1
			ws.MaxIdlePerAccount = 1
			ws.QueueLimitPerConn = 8
			ws.DialTimeoutSeconds = 3
			ws.ReadTimeoutSeconds = 3
			ws.WriteTimeoutSeconds = 3
			upstream := &httpUpstreamRecorder{responses: []*http.Response{astraTestSSE("resp_a"), astraTestSSE("resp_b")}}
			capture := &openAIWSCaptureConn{events: [][]byte{astraTestCompleted("resp_a"), astraTestCompleted("resp_b")}}
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: capture})
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool}
			account := &Account{ID: 963, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1, Status: StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test", "model_mapping": map[string]any{"routed": astraUsageModel}}, Extra: map[string]any{"responses_websockets_v2_enabled": true}}
			results := make(chan *OpenAIForwardResult, 2)
			hooks := &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh", MapRequestModel: func(turn int, model string) (string, error) {
				if model != "alias" {
					return "", fmt.Errorf("unexpected model %q", model)
				}
				return "routed", nil
			}, AfterTurn: func(_ int, result *OpenAIForwardResult, err error) {
				if err == nil {
					results <- result
				}
			}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				_, first, err := conn.Read(r.Context())
				if err != nil {
					t.Error(err)
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r
				if err = svc.ProxyResponsesWebSocketFromClient(r.Context(), c, conn, account, "test", first, hooks); err != nil {
					t.Log(err)
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.CloseNow()
			for i, frame := range []string{
				`{"type":"response.create","model":"alias","reasoning":{"effort":"low"},"input":[{"role":"user","content":"one"}]}`,
				`{"type":"response.create","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"role":"user","content":"two"}]}`,
			} {
				require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(frame)))
				_, _, err = conn.Read(ctx)
				require.NoError(t, err)
				select {
				case result := <-results:
					require.NotNil(t, result)
					if i == 0 {
						require.Equal(t, "low", optionalStringValue(result.RequestedReasoningEffort))
						require.Equal(t, "low", optionalStringValue(result.ReasoningEffort))
					} else {
						require.Equal(t, "xhigh", optionalStringValue(result.ReasoningEffort))
						require.Equal(t, "persistent", optionalStringValue(result.RequestedReasoningEffort))
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			var wire []byte
			if bridge {
				require.Len(t, upstream.bodies, 2)
				wire = upstream.bodies[1]
			} else {
				require.Len(t, capture.writes, 2)
				wire, err = json.Marshal(capture.writes[1])
				require.NoError(t, err)
			}
			require.Equal(t, astraUsageModel, gjson.GetBytes(wire, "model").String())
			require.Equal(t, "low", gjson.GetBytes(wire, "reasoning.effort").String())
			require.Equal(t, "xhigh", gjson.GetBytes(wire, `input.#(type=="configuration_update").reasoning.effort`).String())
		})
	}
}

// The existing group policy also checks the pinned baseline. A lower
// active update does not authorize a more expensive top-level effort.
func TestPublicPersistentCachePolicy(t *testing.T) {
	body := []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","reasoning":%s,"input":[{"type":"configuration_update","reasoning":{"effort":"low"}}]}`, publicPersistent))
	assertAstraUsage(t, body, "low", "low")
	_, _, err := ApplyOpenAIReasoningEffortPolicy(body, "xhigh", nil, "deny")
	require.True(t, IsReasoningEffortPolicyDenied(err))
	capped, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "xhigh", nil, "downgrade")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "xhigh", gjson.GetBytes(capped, "reasoning.effort").String())
	require.False(t, gjson.GetBytes(capped, "reasoning.experimental.persistent").Exists())
	assertAstraUsage(t, capped, "low", "low")
	historical := []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":%s},{"type":"configuration_update","reasoning":{"effort":"low"}}]}`, publicPersistent))
	got, changed, err := ApplyOpenAIReasoningEffortPolicy(historical, "xhigh", nil, "deny")
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, historical, got)
}
