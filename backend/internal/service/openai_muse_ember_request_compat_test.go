package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func museEmberTestAccount(base string) *Account {
	return &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": base}}
}

func museEmberTestDecode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	return body
}

func TestMuseEmberScopesPreserveFixture(t *testing.T) {
	fixture, err := os.ReadFile("testdata/codex_exec_0171_linux_amd64/standard.json")
	require.NoError(t, err)
	target := museEmberTestAccount("https://openrouter.ai/api/v1")
	oauth := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	for _, tc := range []struct {
		name                string
		policy              codexHTTPPolicy
		account             *Account
		compact             bool
		requested, upstream string
	}{
		{"fixed OAuth", codexHTTPExec, oauth, false, "muse-ember", "vertex/muse-ember"},
		{"fixed SetupToken", codexHTTPExec, &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, false, "muse-ember", "vertex/muse-ember"},
		{"legacy SetupToken", codexHTTPLegacy, &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, false, "muse-ember", "vertex/muse-ember"},
		{"fixed policy API key", codexHTTPExec, target, false, "muse-ember", "vertex/muse-ember"},
		{"OpenRouter other model", codexHTTPLegacy, target, false, "openai/gpt-5", "openai/gpt-5"},
		{"API key other model", codexHTTPLegacy, museEmberTestAccount("http://127.0.0.1:18080/v1"), false, "gpt-5", "vertex/gpt-5"},
		{"compact", codexHTTPLegacy, target, true, "muse-ember", "vertex/muse-ember"},
		{"nil account", codexHTTPLegacy, nil, false, "muse-ember", "vertex/muse-ember"},
		{"legacy OAuth", codexHTTPLegacy, oauth, false, "muse-ember", "vertex/muse-ember"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := append([]byte(nil), fixture...)
			body := museEmberTestDecode(t, fixture)
			before, err := json.Marshal(body)
			require.NoError(t, err)
			require.False(t, applyOpenAIMuseEmberRequestCompat(body, tc.policy, tc.account, tc.compact, tc.requested, tc.upstream))
			after, err := json.Marshal(body)
			require.NoError(t, err)
			require.Equal(t, before, after)
			// The caller only serializes when changed is true.
			require.Equal(t, original, fixture)
		})
	}
}

func TestMuseEmberMalformedInputsDoNotPanic(t *testing.T) {
	for _, raw := range []string{
		`{"tools":[null,1,{"type":[]},{"type":"function","name":"write_stdin","parameters":{"properties":{"session_id":{"type":[{},[1],"number"]}}}}],"input":[null,{"type":{}},{"type":"reasoning","encrypted_content":[]}]}`,
		`{"tools":{"type":"web_search"},"input":{"type":"additional_tools"},"tool_choice":{"type":"allowed_tools","tools":{}},"include":[{},[],null]}`,
	} {
		body := museEmberTestDecode(t, []byte(raw))
		require.NotPanics(t, func() {
			applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("https://openrouter.ai"), false, "muse-ember", "vertex/muse-ember")
		})
	}
	body := museEmberTestDecode(t, []byte(`{"tools":{"invalid":true},"input":[{"type":"additional_tools","tools":[{"type":"web_search"}]}],"parallel_tool_calls":true}`))
	require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("https://openrouter.ai"), false, "muse-ember", "muse-ember"))
	require.Equal(t, map[string]any{"invalid": true}, body["tools"])
	require.Equal(t, true, body["parallel_tool_calls"])
}

func TestMuseEmberExplicitToolNamespace(t *testing.T) {
	body := museEmberTestDecode(t, []byte(`{"tools":[{"type":"function","namespace":"multi_agent_v1","name":"wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}},{"type":"function","namespace":"other","name":"wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}}]}`))
	require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("http://localhost"), false, "muse-ember", "muse-ember"))
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	require.Equal(t, "integer", gjson.GetBytes(encoded, "tools.0.parameters.properties.timeout_ms.type").String())
	require.Equal(t, "number", gjson.GetBytes(encoded, "tools.1.parameters.properties.timeout_ms.type").String())
}

func TestMuseEmberModelAndOpenRouterURL(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  bool
	}{
		{" meta/Muse-Ember-1.1:free ", true}, {"muse-ember", true}, {"other/muse-emberish", true},
		{"meta/gpt-5:free", false}, {"muse-ember/other", false}, {"", false},
	} {
		require.Equal(t, tc.want, isOpenAIMuseEmberModel(tc.model, ""), tc.model)
		require.Equal(t, tc.want, isOpenAIMuseEmberModel("", tc.model), tc.model)
	}
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://openrouter.ai/api/v1", true}, {"HTTPS://WWW.OPENROUTER.AI:443/v1", true},
		{"http://openrouter.ai/v1", false}, {"https://openrouter.ai:444/v1", false},
		{"https://openrouter.ai.evil.test/v1", false}, {"https://openrouter.ai@evil.test/", false},
		{"https://user@openrouter.ai/", false}, {"https://openrouter.ai/?q=1", false},
		{"https://openrouter.ai/?", false}, {"https://openrouter.ai/#", false},
		{"http://127.0.0.1:18080/v1", false}, {"https://openrouter.ai:/", false},
	} {
		require.Equal(t, tc.want, isOpenRouterBaseURL(tc.url), tc.url)
	}
}

func TestMuseEmberVertexReasoningAfterReplayNormalization(t *testing.T) {
	raw := []byte(`{"store":false,"input":[{"type":"reasoning","id":"rs_1","content":[],"status":"completed","encrypted_content":"cipher"},{"type":"reasoning","encrypted_content":""},{"type":"reasoning","encrypted_content":42},{"type":"message","role":"user","content":"hello"},{"type":"reasoning","encrypted_content":"cipher2","summary":[],"extra":true}]}`)
	normalized, changed, err := normalizeOpenAIAPIKeyStoreFalseReasoningReplay(raw, false)
	require.NoError(t, err)
	require.True(t, changed)
	require.True(t, gjson.GetBytes(normalized, "input.0.summary").Exists())
	body := museEmberTestDecode(t, normalized)
	require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("http://127.0.0.1:18080/v1"), false, "muse-ember", "vertex/muse-ember-1.1"))
	require.Equal(t, []any{
		map[string]any{"type": "reasoning", "encrypted_content": "cipher"},
		map[string]any{"type": "message", "role": "user", "content": "hello"},
		map[string]any{"type": "reasoning", "encrypted_content": "cipher2"},
	}, body["input"])
	require.False(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("http://127.0.0.1:18080/v1"), false, "muse-ember", "vertex/muse-ember-1.1"))

	other := museEmberTestDecode(t, []byte(`{"input":[{"type":"reasoning","encrypted_content":" ","summary":[]},{"type":"reasoning"},{"type":"reasoning","encrypted_content":null},{"type":"reasoning","encrypted_content":"ok"}]}`))
	require.True(t, applyOpenAIMuseEmberRequestCompat(other, codexHTTPLegacy, museEmberTestAccount("http://localhost"), false, "muse-ember", "vertex/muse-ember"))
	require.Equal(t, []any{map[string]any{"type": "reasoning", "encrypted_content": "ok"}}, other["input"])
	spaced := museEmberTestDecode(t, []byte(`{"input":[{"type":" reasoning ","encrypted_content":"ok"},{"type":" reasoning ","encrypted_content":" "}]}`))
	require.True(t, minimizeMuseEmberReasoning(spaced))
	require.Equal(t, []any{map[string]any{"type": "reasoning", "encrypted_content": "ok"}}, spaced["input"])
}

func TestMuseEmberSixIntegerSchemas(t *testing.T) {
	body := museEmberTestDecode(t, []byte(`{
		"tools":[
		 {"type":"function","name":"exec_command","parameters":{"properties":{"yield_time_ms":{"type":["number","null"],"description":"wait","minimum":0,"default":5},"max_output_tokens":{"type":"number","maximum":100},"other":{"type":"number"}}}},
		 {"type":"function","name":"write_stdin","parameters":{"properties":{"session_id":{"type":"number"},"yield_time_ms":{"type":"number"},"max_output_tokens":{"type":"number"}}}},
		 {"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}}]},
		 {"type":"namespace","name":"other","tools":[{"type":"function","name":"wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}}]},
		 {"type":"function","name":"multi_agent_v1.wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}},
		 {"type":"function","name":"multi_agent_v1__wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}},
		 {"type":"function","name":"wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}},
		 {"type":"function","name":"custom","parameters":{"properties":{"session_id":{"type":"number"}}}}
		],"input":[{"type":"additional_tools","tools":[{"type":"function","name":"exec_command","parameters":{"properties":{"yield_time_ms":{"type":"integer"},"max_output_tokens":{"type":"string"}}}},{"type":"function","name":"write_stdin","parameters":{"properties":{"session_id":{"type":["null","number"]}}}}]}]}`))
	require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("http://localhost"), false, "muse-ember", "muse-ember"))
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	for _, path := range []string{"tools.0.parameters.properties.max_output_tokens.type", "tools.1.parameters.properties.session_id.type", "tools.1.parameters.properties.yield_time_ms.type", "tools.1.parameters.properties.max_output_tokens.type", "tools.2.tools.0.parameters.properties.timeout_ms.type", "tools.4.parameters.properties.timeout_ms.type", "tools.5.parameters.properties.timeout_ms.type", "tools.6.parameters.properties.timeout_ms.type"} {
		require.Equal(t, "integer", gjson.GetBytes(encoded, path).String(), path)
	}
	require.JSONEq(t, `["integer","null"]`, gjson.GetBytes(encoded, "tools.0.parameters.properties.yield_time_ms.type").Raw)
	require.JSONEq(t, `["null","integer"]`, gjson.GetBytes(encoded, "input.0.tools.1.parameters.properties.session_id.type").Raw)
	require.Equal(t, "wait", gjson.GetBytes(encoded, "tools.0.parameters.properties.yield_time_ms.description").String())
	require.Equal(t, int64(5), gjson.GetBytes(encoded, "tools.0.parameters.properties.yield_time_ms.default").Int())
	require.Equal(t, "number", gjson.GetBytes(encoded, "tools.0.parameters.properties.other.type").String())
	require.Equal(t, "number", gjson.GetBytes(encoded, "tools.3.tools.0.parameters.properties.timeout_ms.type").String())
	require.Equal(t, "number", gjson.GetBytes(encoded, "tools.7.parameters.properties.session_id.type").String())
	require.Equal(t, "integer", gjson.GetBytes(encoded, "input.0.tools.0.parameters.properties.yield_time_ms.type").String())
	require.Equal(t, "string", gjson.GetBytes(encoded, "input.0.tools.0.parameters.properties.max_output_tokens.type").String())
	require.False(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("http://localhost"), false, "muse-ember", "muse-ember"))
	nested := museEmberTestDecode(t, []byte(`{"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"wait_agent","parameters":{"properties":{"timeout_ms":{"type":"number"}}}}]}]}]}`))
	require.True(t, normalizeMuseEmberToolSchemas(nested))
	encoded, err = json.Marshal(nested)
	require.NoError(t, err)
	require.Equal(t, "integer", gjson.GetBytes(encoded, "input.0.tools.0.tools.0.parameters.properties.timeout_ms.type").String())
}

func TestMuseEmberOpenRouterWebSearch(t *testing.T) {
	for _, base := range []string{"https://openrouter.ai/api/v1", "https://www.openrouter.ai:443/api/v1"} {
		t.Run(base, func(t *testing.T) {
			body := museEmberTestDecode(t, []byte(`{"tools":[{"type":" WEB_SEARCH "},{"type":"web_search_preview"},{"type":"web_search_preview_2025_03_11"},{"type":"function","name":"web_search"},{"type":"function","name":"my_web_search"}],"input":[{"type":"web_search_call","id":"history"},{"type":"additional_tools","tools":[{"type":"web_search"}]}],"tool_choice":{"type":"allowed_tools","tools":[{"type":"web_search"},{"type":"function","name":"my_web_search"}]},"parallel_tool_calls":true,"include":["web_search_call.action.sources","reasoning.encrypted_content"]}`))
			require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount(base), false, "muse-ember", "meta/muse-ember:free"))
			encoded, err := json.Marshal(body)
			require.NoError(t, err)
			require.Len(t, gjson.GetBytes(encoded, "tools").Array(), 2)
			require.Equal(t, "web_search", gjson.GetBytes(encoded, "tools.0.name").String())
			require.Equal(t, "my_web_search", gjson.GetBytes(encoded, "tools.1.name").String())
			require.Equal(t, "web_search_call", gjson.GetBytes(encoded, "input.0.type").String())
			require.Len(t, gjson.GetBytes(encoded, "input").Array(), 1)
			require.Equal(t, "my_web_search", gjson.GetBytes(encoded, "tool_choice.tools.0.name").String())
			require.True(t, gjson.GetBytes(encoded, "parallel_tool_calls").Bool())
			require.JSONEq(t, `["reasoning.encrypted_content"]`, gjson.GetBytes(encoded, "include").Raw)
		})
	}
	for _, choice := range []string{`{"type":"web_search_preview"}`, `{"type":"allowed_tools","tools":[{"type":"web_search"}]}`, `"auto"`} {
		body := museEmberTestDecode(t, []byte(`{"tools":[{"type":"web_search"}],"tool_choice":`+choice+`,"parallel_tool_calls":true,"include":["web_search_call.action.sources"]}`))
		require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("https://openrouter.ai"), false, "muse-ember", "muse-ember"))
		for _, key := range []string{"tools", "tool_choice", "parallel_tool_calls", "include"} {
			require.NotContains(t, body, key)
		}
	}
	body := museEmberTestDecode(t, []byte(`{"tools":[{"type":"web_search"}],"input":[{"type":"additional_tools","tools":[{"type":"function","name":"keep"}]}],"parallel_tool_calls":true}`))
	require.True(t, applyOpenAIMuseEmberRequestCompat(body, codexHTTPLegacy, museEmberTestAccount("https://openrouter.ai"), false, "muse-ember", "muse-ember"))
	require.NotContains(t, body, "tools")
	require.Contains(t, body, "parallel_tool_calls")
	empty := museEmberTestDecode(t, []byte(`{"tools":[{"type":"function","name":"keep"}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}}`))
	beforeEmpty, err := json.Marshal(empty)
	require.NoError(t, err)
	require.False(t, applyOpenAIMuseEmberRequestCompat(empty, codexHTTPLegacy, museEmberTestAccount("https://openrouter.ai"), false, "muse-ember", "muse-ember"))
	afterEmpty, err := json.Marshal(empty)
	require.NoError(t, err)
	require.Equal(t, beforeEmpty, afterEmpty)
	local := museEmberTestDecode(t, []byte(`{"tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"},"include":["web_search_call.action.sources"]}`))
	before, _ := json.Marshal(local)
	require.False(t, applyOpenAIMuseEmberRequestCompat(local, codexHTTPLegacy, museEmberTestAccount("http://127.0.0.1:18080/v1"), false, "muse-ember", "vertex/muse-ember"))
	after, _ := json.Marshal(local)
	require.True(t, bytes.Equal(before, after))
}

func TestMuseEmberForwardVertexReplay(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"resp_test","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`))}}
	svc := newOpenAIImageGenerationControlTestService(upstream)
	c, _ := newOpenAIImageGenerationControlTestContext(true, "test-client")
	account := newOpenAIImageGenerationControlTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"muse-ember": "vertex/muse-ember"}
	body := []byte(`{"model":"muse-ember","store":false,"stream":false,"input":[{"type":"reasoning","encrypted_content":"cipher","id":"rs_1","summary":[],"status":"completed"},{"type":"message","role":"user","content":"hello"}]}`)
	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"reasoning","encrypted_content":"cipher"}`, gjson.GetBytes(upstream.lastBody, "input.0").Raw)
}

func TestMuseEmberForwardOpenRouter(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"resp_test","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`))}}
	svc := newOpenAIImageGenerationControlTestService(upstream)
	c, _ := newOpenAIImageGenerationControlTestContext(true, "test-client")
	account := newOpenAIImageGenerationControlTestAccount()
	account.Credentials["base_url"] = "https://openrouter.ai/api/v1"
	account.Credentials["model_mapping"] = map[string]any{"muse-ember": "meta/muse-ember:free"}
	body := []byte(`{"model":"muse-ember","stream":false,"input":[{"type":"message","role":"user","content":"hello"}],"tools":[{"type":"web_search"},{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number"}}}}],"tool_choice":{"type":"allowed_tools","tools":[]}}`)
	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.Equal(t, "meta/muse-ember:free", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Len(t, gjson.GetBytes(upstream.lastBody, "tools").Array(), 1)
	require.Equal(t, "integer", gjson.GetBytes(upstream.lastBody, "tools.0.parameters.properties.yield_time_ms.type").String())
	require.JSONEq(t, `{"type":"allowed_tools","tools":[]}`, gjson.GetBytes(upstream.lastBody, "tool_choice").Raw)
}

func TestMuseEmberForwardOAuthPreservesToolBytes(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"))}}
	svc := newOpenAIImageGenerationControlTestService(upstream)
	c, _ := newOpenAIImageGenerationControlTestContext(true, "test-client")
	account := &Account{ID: 888, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1, Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"}}
	body := []byte(`{"model":"muse-ember","stream":false,"input":[{"type":"message","role":"user","content":"hello"}],"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number","maximum":9007199254740993}}}},{"type":"web_search"}]}`)
	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.Equal(t, `[{"name":"exec_command","parameters":{"properties":{"yield_time_ms":{"maximum":9007199254740993,"type":"number"}},"type":"object"},"type":"function"},{"type":"web_search"}]`, gjson.GetBytes(upstream.lastBody, "tools").Raw)
}
