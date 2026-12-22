package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestCodex0177HTTPWireReference(t *testing.T) {
	testCodexHTTPWireReference(t, "codex_exec_0177_linux_amd64")
}

func testCodexHTTPWireReference(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", dir, "http.json"))
	require.NoError(t, err)
	var ref struct {
		RequestLine                string            `json:"request_line"`
		Headers                    map[string]string `json:"headers"`
		StandardAndCompactOrder    []string          `json:"standard_and_compact_order"`
		LiteOrder                  []string          `json:"lite_order"`
		StandardWithCookieOrder    []string          `json:"standard_with_cookie_order"`
		StandardWithTurnStateOrder []string          `json:"standard_with_turn_state_order"`
		ZstdHeaderHex              string            `json:"zstd_header_hex"`
		ConditionalBodyFields      struct {
			StreamOptions map[string]string `json:"stream_options_when_reasoning_summary_enabled"`
		} `json:"conditional_body_fields"`
	}
	require.NoError(t, json.Unmarshal(raw, &ref))
	// The old fixture remains an inbound compatibility check. Only the
	// explicitly approved version and User-Agent changed between captures.
	if dir == "codex_exec_0177_linux_amd64" {
		require.Equal(t, "0.177.3", ref.Headers["version"])
		for _, field := range []string{"version", "user-agent"} {
			ref.Headers[field] = strings.ReplaceAll(ref.Headers[field], "0.177.3", "0.179.0")
		}
	}
	require.Equal(t, "0.179.0", ref.Headers["version"])
	frameHeader, err := hex.DecodeString(ref.ZstdHeaderHex)
	require.NoError(t, err)
	require.NotEmpty(t, frameHeader)
	decoder, err := zstd.NewReader(nil)
	require.NoError(t, err)
	t.Cleanup(decoder.Close)

	codexCanonicalUAMu.RLock()
	previousResolver := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	SetCodexCanonicalUserAgentResolver(func() string {
		return "codex_exec/0.163.0 (Ubuntu 24.4.0; x86_64) xterm-256color (codex_exec; 0.163.0)"
	})
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(previousResolver) })

	for _, tc := range []struct {
		name, path, model                       string
		lite, cookie, tools, turnState, summary bool
	}{
		{name: "Standard", path: "/v1/responses", model: "gpt-5.5"},
		{name: "Standard With Cookie", path: "/v1/responses", model: "gpt-5.5", cookie: true},
		{name: "Standard With Turn-State", path: "/v1/responses", model: "gpt-5.5", turnState: true},
		{name: "Standard With Summary StreamOptions", path: "/v1/responses", model: "gpt-5.5", summary: true},
		{name: "Lite No Tools", path: "/v1/responses", model: "gpt-6.2-sol", lite: true},
		{name: "Lite With Tools", path: "/v1/responses", model: "gpt-6.2-sol", lite: true, tools: true},
		{name: "Astra Lite", path: "/v1/responses", model: "gpt-6.3-astra", lite: true, summary: true},
		{name: "Compact V2", path: "/v1/responses/compact", model: "gpt-5.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compact := tc.path == "/v1/responses/compact"
			input := fmt.Sprintf(`{"model":%q,"instructions":"caller task","input":"caller history","stream":false}`, tc.model)
			if tc.tools {
				input = fmt.Sprintf(`{"model":%q,"instructions":"caller task","input":"caller history","tools":[{"type":"function","name":"read_file","description":"Read file","parameters":{"type":"object"}}],"stream":false}`, tc.model)
			}
			if tc.summary {
				input, err = sjson.Set(input, "reasoning", map[string]any{"effort": "medium", "summary": "auto"})
				require.NoError(t, err)
				input, err = sjson.Set(input, "stream_options", ref.ConditionalBodyFields.StreamOptions)
				require.NoError(t, err)
			}
			reply := codexHTTPCompactSSECompleted
			if compact {
				input = codexHTTPCompactInput
				reply = codexHTTPCompactSSEItem + reply
			}
			account := codexBodyEncodingTestAccount(177)
			account.Credentials["codex_device_id"] = ""
			setCodexHTTPTestMode(account, tc.model, tc.lite)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(input))
			c.Request.Header.Set("User-Agent", "noncodex-harness/1")
			c.Request.Header.Set("originator", "codex_vscode")
			c.Request.Header.Set("version", "0.140.0")
			if tc.turnState {
				c.Request.Header.Set("x-codex-turn-state", "turn_state_0177_fixture")
			}
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			upstream := &codexHTTPTransportRecorder{httpUpstreamRecorder: httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(reply)),
				},
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			_, err := svc.Forward(c.Request.Context(), c, account, []byte(input))
			require.NoError(t, err)
			require.Len(t, upstream.profiles, 1)
			require.Zero(t, upstream.plainCalls)
			profile := upstream.profiles[0]
			require.True(t, profile.DisableCompression)

			req := upstream.lastReq.Clone(t.Context())
			if tc.cookie {
				req.Header.Set("Cookie", "__cf_bm=fixture-cookie")
			}
			req.Body, err = req.GetBody()
			require.NoError(t, err)
			t.Cleanup(func() { _ = req.Body.Close() })
			var wire codexHTTPWireBuffer
			require.NoError(t, req.Write(tlsfingerprint.NewOrderedWriteConn(&wire, profile.HeaderOrders()...)))
			head, encoded, found := bytes.Cut(wire.buf.Bytes(), []byte("\r\n\r\n"))
			require.True(t, found)
			lines := strings.Split(string(head), "\r\n")
			require.Equal(t, ref.RequestLine, lines[0])
			headerNames := make([]string, 0, len(lines)-1)
			headers := make(map[string]string, len(lines)-1)
			for _, line := range lines[1:] {
				name, value, found := strings.Cut(line, ": ")
				require.True(t, found, line)
				headerNames = append(headerNames, name)
				headers[name] = value
			}
			wantOrder := ref.StandardAndCompactOrder
			switch {
			case tc.cookie:
				wantOrder = ref.StandardWithCookieOrder
			case tc.turnState:
				wantOrder = ref.StandardWithTurnStateOrder
				require.Equal(t, "turn_state_0177_fixture", headers["x-codex-turn-state"])
			case tc.lite:
				wantOrder = ref.LiteOrder
				require.Equal(t, "true", headers[strings.ToLower(responsesLiteHeader)])
			}
			require.Equal(t, wantOrder, headerNames)
			for name, value := range ref.Headers {
				require.Equal(t, value, headers[name], name)
			}
			require.Equal(t, strconv.Itoa(len(encoded)), headers["content-length"])
			require.True(t, bytes.HasPrefix(encoded, frameHeader), "fixed zstd frame header changed")
			decoded, err := decoder.DecodeAll(encoded, nil)
			require.NoError(t, err)
			attemptBody, fixed := codexHTTPAttemptBody(upstream.lastReq)
			require.True(t, fixed)
			require.Equal(t, attemptBody, decoded)

			installID := headers["x-codex-installation-id"]
			require.NotEmpty(t, installID)
			require.Equal(t, installID, gjson.GetBytes(decoded, "client_metadata.x-codex-installation-id").String())
			turnMeta := gjson.GetBytes(decoded, "client_metadata.x-codex-turn-metadata").String()
			require.NotEmpty(t, turnMeta)
			require.Equal(t, installID, gjson.Get(turnMeta, "installation_id").String())
			require.Equal(t, ref.Headers["originator"], gjson.GetBytes(decoded, "client_metadata.originator").String())
			require.False(t, gjson.GetBytes(decoded, "client_metadata.mcp_attribution").Exists(), "0.179.0 omits client_metadata.mcp_attribution")

			if tc.summary {
				require.Equal(t, "auto", gjson.GetBytes(decoded, "reasoning.summary").String())
				require.Equal(t, ref.ConditionalBodyFields.StreamOptions["reasoning_summary_delivery"],
					gjson.GetBytes(decoded, "stream_options.reasoning_summary_delivery").String())
			}

			require.Contains(t, string(decoded), "caller task")
			require.Contains(t, string(decoded), "caller history")
			require.Equal(t, compact, HasCompactionTriggerInInput(decoded))
			require.False(t, gjson.GetBytes(decoded, "instructions").Exists(), "codex exec 0.179.0 never sends top-level instructions")
			if tc.lite {
				require.False(t, gjson.GetBytes(decoded, "tools").Exists(), "Lite mode never sends top-level tools")
				if tc.tools {
					require.Equal(t, "additional_tools", gjson.GetBytes(decoded, "input.0.type").String())
					require.Equal(t, "developer", gjson.GetBytes(decoded, "input.1.role").String())
					require.Equal(t, "caller task", gjson.GetBytes(decoded, "input.1.content.0.text").String())
					require.Equal(t, "model.base_instructions", gjson.GetBytes(decoded, "input.1.internal_chat_message_metadata_passthrough.content_item_kinds.0").String())
				} else {
					require.False(t, gjson.GetBytes(decoded, `input.#(type=="additional_tools")`).Exists(), "Lite mode without tools must omit empty additional_tools carrier")
					require.Equal(t, "developer", gjson.GetBytes(decoded, "input.0.role").String())
					require.Equal(t, "caller task", gjson.GetBytes(decoded, "input.0.content.0.text").String())
					require.Equal(t, "model.base_instructions", gjson.GetBytes(decoded, "input.0.internal_chat_message_metadata_passthrough.content_item_kinds.0").String())
				}
			} else {
				require.True(t, gjson.GetBytes(decoded, "tools").Exists(), "Standard mode retains top-level tools")
				require.False(t, gjson.GetBytes(decoded, `input.#(type=="additional_tools")`).Exists())
				require.Equal(t, "developer", gjson.GetBytes(decoded, "input.0.role").String())
				require.Equal(t, "caller task", gjson.GetBytes(decoded, "input.0.content.0.text").String())
				require.Equal(t, "model.base_instructions", gjson.GetBytes(decoded, "input.0.internal_chat_message_metadata_passthrough.content_item_kinds.0").String())
			}
		})
	}
}

func TestForward_CodexExec0177NativeWireLayouts(t *testing.T) {
	testCodexNativeWireLayouts(t, "codex_exec_0177_linux_amd64", "0.177.3")
}

func testCodexNativeWireLayouts(t *testing.T, dir, version string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	userAgent := fmt.Sprintf("codex_exec/%[1]s (Alpine Linux 3.24.4; x86_64) unknown (codex_exec; %[1]s)", version)
	codexCanonicalUAMu.RLock()
	previousResolver := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	SetCodexCanonicalUserAgentResolver(func() string {
		return "codex_exec/0.163.0 (Ubuntu 24.4.0; x86_64) xterm-256color (codex_exec; 0.163.0)"
	})
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(previousResolver) })

	for _, tc := range []struct {
		name, fixture, path string
		lite, compact       bool
		summary             bool
	}{
		{name: "standard", fixture: "standard.json", path: "/v1/responses"},
		{name: "standard_summary", fixture: "standard.json", path: "/v1/responses", summary: true},
		{name: "lite", fixture: "lite.json", path: "/v1/responses", lite: true},
		{name: "standard_update", fixture: "standard.json", path: "/v1/responses"},
		{name: "lite_update", fixture: "lite.json", path: "/v1/responses", lite: true},
		{name: "astra_persistent", fixture: "astra.json", path: "/v1/responses", lite: true},
		{name: "astra_capped", fixture: "astra.json", path: "/v1/responses", lite: true},
		{name: "compact", fixture: "compact.json", path: "/v1/responses/compact", compact: true},
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%v", tc.name, passthrough), func(t *testing.T) {
				body, err := os.ReadFile(filepath.Join("testdata", dir, tc.fixture))
				require.NoError(t, err)
				if strings.HasSuffix(tc.name, "_update") {
					body, err = sjson.SetBytes(body, "client_metadata.originator", "codex_exec")
					require.NoError(t, err)
					body, err = sjson.SetBytes(body, "reasoning.effort", "low")
					require.NoError(t, err)
					body, err = sjson.SetRawBytes(body, "input.-1", []byte(`{"type":"configuration_update","reasoning":{"effort":"high"}}`))
					require.NoError(t, err)
				}
				if tc.summary {
					body, err = sjson.SetBytes(body, "reasoning", map[string]any{"effort": "medium", "summary": "auto"})
					require.NoError(t, err)
					body, err = sjson.SetBytes(body, "stream_options", map[string]any{"reasoning_summary_delivery": "sequential_cutoff"})
					require.NoError(t, err)
				}
				var request map[string]any
				require.NoError(t, json.Unmarshal(body, &request))

				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Request.Header.Set("User-Agent", userAgent)
				c.Request.Header.Set("originator", "codex_exec")
				c.Request.Header.Set("version", version)
				sessionID, ok := request["prompt_cache_key"].(string)
				require.True(t, ok)
				c.Request.Header.Set("session-id", sessionID)
				metadata, ok := request["client_metadata"].(map[string]any)
				require.True(t, ok)
				for header, field := range map[string]string{
					"thread-id":               "thread_id",
					"x-codex-window-id":       "x-codex-window-id",
					"x-codex-turn-metadata":   "x-codex-turn-metadata",
					"x-codex-installation-id": "x-codex-installation-id",
				} {
					value, ok := metadata[field].(string)
					require.True(t, ok, field)
					c.Request.Header.Set(header, value)
				}
				if tc.lite {
					c.Request.Header.Set(responsesLiteHeader, "true")
				}
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				reply := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_native_0177\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n"
				if tc.compact {
					reply = codexHTTPCompactSSEItem + codexHTTPCompactSSECompleted
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(reply)),
				}}
				account := codexBodyEncodingTestAccount(177)
				account.Status, account.Schedulable, account.Concurrency = StatusActive, true, 1
				account.Extra = map[string]any{"openai_oauth_passthrough": passthrough}
				setCodexHTTPTestMode(account, gjson.GetBytes(body, "model").String(), tc.lite)
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				ctx := context.Background()
				if tc.name == "astra_capped" {
					ctx = WithOpenAIReasoningEffortPolicy(ctx, "xhigh", nil, "downgrade")
					require.Equal(t, "persistent", optionalStringValue(CanonicalRequestedReasoningEffort(body)))
					// Change only the expected effective fields in the comparison copy.
					base, ok := request["reasoning"].(map[string]any)
					require.True(t, ok)
					require.Equal(t, "disabled", base["effort"])
					base["effort"] = "xhigh"
					if version == "0.179.0" {
						items, ok := request["input"].([]any)
						require.True(t, ok)
						require.NotEmpty(t, items)
						require.Equal(t, map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "disabled"}}, items[len(items)-1])
						items[len(items)-1] = map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "xhigh"}}
					}
				}
				result, err := svc.Forward(ctx, c, account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				if strings.HasSuffix(tc.name, "_update") {
					require.NotNil(t, result.ReasoningEffort)
					require.Equal(t, "high", *result.ReasoningEffort)
				} else if tc.name == "astra_capped" {
					require.Equal(t, "xhigh", optionalStringValue(result.ReasoningEffort))
				} else if tc.name == "astra_persistent" {
					require.NotNil(t, result.ReasoningEffort)
					require.Equal(t, "persistent", *result.ReasoningEffort)
				}
				require.NotNil(t, upstream.lastReq)
				require.Equal(t, chatgptCodexURL, upstream.lastReq.URL.String())
				require.Equal(t, "codex_exec", upstream.lastReq.Header.Get("originator"))
				require.Equal(t, codexExecHTTPUserAgent(), upstream.lastReq.Header.Get("user-agent"))
				require.Equal(t, codexExecHTTPVersion, upstream.lastReq.Header.Get("version"))
				require.Equal(t, codexExecHTTPExcludeStreamFields, upstream.lastReq.Header.Get("x-codex-exclude-stream-fields"))
				require.Equal(t, codexExecHTTPExclude, upstream.lastReq.Header.Get("x-codex-exclude"))
				require.Equal(t, codexExecHTTPAcceptEncoding, upstream.lastReq.Header.Get("accept-encoding"))
				require.Equal(t, codexRequestBodyContentEncoding, upstream.lastReq.Header.Get("content-encoding"))
				require.Equal(t, tc.lite, isOpenAIResponsesLiteHeader(upstream.lastReq.Header.Get(responsesLiteHeader)))

				var forwarded map[string]any
				require.NoError(t, json.Unmarshal(upstream.lastBody, &forwarded))
				require.NotContains(t, forwarded, "instructions")
				cacheKey := gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String()
				require.NotEmpty(t, cacheKey)
				require.Equal(t, cacheKey, upstream.lastReq.Header.Get("session-id"))
				forwardedMetadata, ok := forwarded["client_metadata"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, cacheKey, forwardedMetadata["session_id"])
				require.Equal(t, cacheKey, forwardedMetadata["thread_id"])
				require.Equal(t, forwardedMetadata["turn_id"], forwardedMetadata["root_turn_id"])
				require.Equal(t, forwardedMetadata["x-codex-window-id"], upstream.lastReq.Header.Get("x-codex-window-id"))
				require.Equal(t, forwardedMetadata["x-codex-installation-id"], upstream.lastReq.Header.Get("x-codex-installation-id"))
				require.NotContains(t, forwardedMetadata, "mcp_attribution")

				require.Equal(t, "codex_exec", forwardedMetadata["originator"])
				if version == "0.177.3" {
					metadata["originator"] = "codex_exec"
				} else {
					require.Equal(t, "codex_exec", metadata["originator"])
				}
				maskCodexExecScopedIdentities(t, request)
				maskCodexExecScopedIdentities(t, forwarded)
				require.Equal(t, request, forwarded, "native request fields, stream_options, prompts, tools, and item IDs must survive forwarding")
			})
		}
	}
}
