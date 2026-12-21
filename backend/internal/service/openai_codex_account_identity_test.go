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

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type codexAccountIdentityRepoStub struct {
	AccountRepository
	account *Account
}

func TestCodexHTTPClientWindowLegacyBuilders(t *testing.T) {
	account := directImagesTestAccount()
	body := []byte(`{"model":"gpt-5.2","input":"private prompt"}`)
	for _, tc := range []struct {
		name, window string
		invalid      bool
	}{
		{"numeric", "1", false},
		{"opaque", "client-window", false},
		{"uuid", "018f2222-2222-7222-8222-222222222222", false},
		{"spaced", " client-window ", false},
		{"max_suffix", "session:4294967295", false},
		{"empty", "", false},
		{"whitespace", "  ", false},
		{"whitespace_tab", " \t", false},
		{"bad_suffix", "session:bad", true},
		{"overflow", "session:4294967296", true},
		{"missing_base", ":1", true},
		{"missing_suffix", "session:", true},
		{"control", "private\nwindow", true},
		{"embedded_tab", "private\twindow", true},
		{"unicode_control", "private\u0080window", true},
		{"oversize", strings.Repeat("x", 4097), true},
	} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", tc.name, passthrough), func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
				c.Request.Header.Set("X-Codex-Window-Id", tc.window)
				upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
				svc := newOpenAIImagesTestService(upstream)
				var req *http.Request
				var err error
				if passthrough {
					req, err = svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "token")
				} else {
					req, err = svc.buildUpstreamRequest(context.Background(), c, account, body, "token", false, "", false)
				}
				if tc.invalid {
					var headerErr *OpenAIOutboundHeaderError
					require.ErrorAs(t, err, &headerErr)
					require.NotContains(t, err.Error(), tc.window)
					require.Empty(t, upstream.requests)
					return
				}
				require.NoError(t, err)
				if strings.TrimSpace(tc.window) == "" {
					require.NotContains(t, req.Header, "X-Codex-Window-Id")
				} else {
					base, suffix, ok := codexHTTPWindowParts(tc.window)
					if !ok {
						base, suffix = strings.TrimSpace(tc.window), "0"
					}
					require.Equal(t, scopeCodexAccountIdentityValue(account, 0, "session", base)+":"+suffix, req.Header.Get("X-Codex-Window-Id"))
				}
				_, err = svc.doOpenAIUpstream(req, "", account)
				require.NoError(t, err)
				require.Len(t, upstream.requests, 1)
			})
		}
	}
}

func TestOpenAIOutboundHeaderErrorTransportDoesNotMarkUpstream502(t *testing.T) {
	for _, tc := range []struct {
		name  string
		error func(*gin.Context) error
	}{
		{"client", func(c *gin.Context) error { return validateCodexHTTPClientWindow(c) }},
		{"internal", func(*gin.Context) error { return &OpenAIOutboundHeaderError{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("X-Codex-Window-Id", "session:bad")
			err := tc.error(c)
			require.Error(t, err)
			result := (&OpenAIGatewayService{}).handleOpenAIUpstreamTransportError(context.Background(), c, directImagesTestAccount(), err, false)
			require.Same(t, err, result)
			_, marked := c.Get(OpsUpstreamStatusCodeKey)
			require.False(t, marked, "local header errors must not be recorded as an upstream 502")
		})
	}
}

func TestCodexAccountIdentity_SuffixRestrictedToValidWindowCount(t *testing.T) {
	account := directImagesTestAccount()
	for _, suffix := range []string{"0", "12", "bad\nval", strings.Repeat("9", 100)} {
		t.Run(fmt.Sprintf("window_%q", suffix), func(t *testing.T) {
			headers := http.Header{}
			for _, name := range []string{"Session-Id", "Thread-Id", "X-Client-Request-Id"} {
				headers.Set(name, "seed:arbitrary\nsuffix")
			}
			headers.Set("X-Codex-Window-Id", "seed:"+suffix)
			applyCodexAccountIdentityHeaders(headers, account, 42)
			for _, name := range []string{"Session-Id", "Thread-Id", "X-Client-Request-Id"} {
				require.Regexp(t, `^[0-9a-f-]{36}$`, headers.Get(name))
			}
			window := headers.Get("X-Codex-Window-Id")
			require.NotContains(t, window, "bad")
			require.Regexp(t, `^[0-9a-f-]{36}(:[0-9]{1,10})?$`, window)
			if suffix == "0" || suffix == "12" {
				require.True(t, strings.HasSuffix(window, ":"+suffix))
			}
			metadata := map[string]any{"session_id": "seed:arbitrary\nsuffix", "window_id": "seed:" + suffix}
			require.True(t, forkHTTPWire.scopeFields(metadata, account, 42))
			require.Regexp(t, `^[0-9a-f-]{36}$`, metadata["session_id"])
			require.Regexp(t, `^[0-9a-f-]{36}(:[0-9]{1,10})?$`, metadata["window_id"])
			if suffix == "0" || suffix == "12" {
				window, ok := metadata["window_id"].(string)
				require.True(t, ok)
				require.True(t, strings.HasSuffix(window, ":"+suffix))
			}
		})
	}
}

func TestOpenAIOutboundHeadersRejectedBeforeDispatch(t *testing.T) {
	for _, value := range []string{"sensitive\nvalue", strings.Repeat("x", 70<<10)} {
		req, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
		require.NoError(t, err)
		req.Header.Set("User-Agent", value)
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := newOpenAIImagesTestService(upstream)
		_, err = svc.doOpenAIUpstream(req, "", directImagesTestAccount())
		var localErr *OpenAIOutboundHeaderError
		require.ErrorAs(t, err, &localErr)
		require.NotContains(t, err.Error(), "sensitive")
		require.Empty(t, upstream.requests)
	}
	for _, header := range []string{"Session-Id", "Thread-Id", "X-Client-Request-Id", "X-Codex-Window-Id"} {
		req, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
		require.NoError(t, err)
		req.Header.Set(header, "valid-http-but-unsafe:private-prompt")
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := newOpenAIImagesTestService(upstream)
		_, err = svc.doOpenAIUpstream(req, "", directImagesTestAccount())
		var localErr *OpenAIOutboundHeaderError
		require.ErrorAs(t, err, &localErr)
		var configErr *CodexHTTPTransportConfigError
		require.ErrorAs(t, err, &configErr)
		require.NotContains(t, err.Error(), "private-prompt")
		require.Empty(t, upstream.requests)
	}
	reqWithTab, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
	require.NoError(t, err)
	reqWithTab.Header.Set("X-Codex-Window-Id", "018f2222-2222-7222-8222-222222222222:0\t")
	require.Error(t, validateOpenAIOutboundHeaders(reqWithTab, directImagesTestAccount()))
}

func TestCodexHTTPIdentity_AccessTokenFallbackPreservesIsolation(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "token-one"}}
	other := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "token-two"}}
	require.Empty(t, codexAccountIdentityNamespace(account))
	seed := "client:private\nsuffix"
	first := scopeCodexAccountIdentityValue(account, 42, "session", seed)
	require.Regexp(t, `^[0-9a-f-]{36}$`, first)
	require.Equal(t, first, scopeCodexAccountIdentityValue(account, 42, "session", seed))
	require.NotEqual(t, first, scopeCodexAccountIdentityValue(account, 43, "session", seed))
	require.NotEqual(t, first, scopeCodexAccountIdentityValue(other, 42, "session", seed))
	require.Equal(t, seed, upstreamWSWire.scopeID(account, 42, "session", seed))
}

func TestCodexHTTPIdentity_AccessTokenOnlyFixedHTTP(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","prompt_cache_key":"client-session","client_metadata":{"session_id":"client-session","window_id":"client-session:12"},"input":[{"role":"user","content":"keep"}]}`)
	forward := func(token string, keyID int64) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		c.Request.Header.Set("Session-Id", "client-session")
		c.Set("api_key", &APIKey{ID: keyID})
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
		account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": token}}
		upstream := captureCodexHTTPForward(t, c, account, body, &config.Config{})
		session := upstream.lastReq.Header.Get("Session-Id")
		require.Regexp(t, `^[0-9a-f-]{36}$`, session)
		require.Equal(t, session, upstream.lastReq.Header.Get("Thread-Id"))
		require.Equal(t, session, upstream.lastReq.Header.Get("X-Client-Request-Id"))
		require.Equal(t, session+":12", upstream.lastReq.Header.Get("X-Codex-Window-Id"))
		require.Equal(t, session, gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String())
		require.Equal(t, session+":12", gjson.GetBytes(upstream.lastBody, "client_metadata.window_id").String())
		return session
	}
	first := forward("token-one", 42)
	require.Equal(t, first, forward("token-one", 42))
	require.NotEqual(t, first, forward("token-two", 42))
	require.NotEqual(t, first, forward("token-one", 43))
}

func TestCodexHTTPSessionSanitizesInvalidWindowSuffix(t *testing.T) {
	for _, suffix := range []string{"0", "12", "bad\nval", strings.Repeat("9", 100)} {
		metadata := map[string]any{"x-codex-window-id": "seed:" + suffix}
		request := map[string]any{"prompt_cache_key": "session", "client_metadata": metadata}
		require.NoError(t, ensureCodexHTTPSession(nil, directImagesTestAccount(), request))
		window, ok := metadata["x-codex-window-id"].(string)
		require.True(t, ok)
		require.Regexp(t, `^[0-9a-f-]{36}:[0-9]{1,10}$`, window)
		if suffix == "0" || suffix == "12" {
			require.True(t, strings.HasSuffix(window, ":"+suffix))
		} else {
			require.True(t, strings.HasSuffix(window, ":0"))
		}
	}
	for _, metadata := range []map[string]any{
		{"window_id": "seed:12"},
		{"x-codex-turn-metadata": `{"window_id":"seed:12"}`},
	} {
		request := map[string]any{"prompt_cache_key": "session", "client_metadata": metadata}
		require.NoError(t, ensureCodexHTTPSession(nil, directImagesTestAccount(), request))
		window, ok := metadata["x-codex-window-id"].(string)
		require.True(t, ok)
		require.True(t, strings.HasSuffix(window, ":12"))
		if original, ok := metadata["window_id"]; ok {
			require.Equal(t, window, original)
		}
		turn, ok := metadata["x-codex-turn-metadata"].(string)
		require.True(t, ok)
		require.Equal(t, window, gjson.Get(turn, "window_id").String())
	}
}

func (s *codexAccountIdentityRepoStub) GetByID(_ context.Context, _ int64) (*Account, error) {
	return s.account, nil
}

func TestCodexRequestBodyIdentityNamespaceIsStablePerOAuthAccount(t *testing.T) {
	body := []byte(`{"model":"gpt-5.6-codex","prompt_cache_key":"client-session","client_metadata":{"x-codex-installation-id":"client-installation","session_id":"client-session","thread_id":"client-thread","x-codex-window-id":"client-window","x-codex-turn-metadata":"{\"installation_id\":\"client-installation\",\"session_id\":\"client-session\",\"thread_id\":\"client-thread\",\"turn_id\":\"client-turn\",\"window_id\":\"client-window\"}"}}`)
	account11 := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-11"}}
	account19 := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-19"}}

	first, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account11, 77, "")
	require.NoError(t, err)
	require.True(t, changed)
	firstAgain, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account11, 77, "")
	require.NoError(t, err)
	require.True(t, changed)
	second, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account19, 77, "")
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, string(first), string(firstAgain))

	paths := []string{
		"prompt_cache_key",
		"client_metadata.x-codex-installation-id",
		"client_metadata.session_id",
		"client_metadata.thread_id",
		"client_metadata.x-codex-window-id",
	}
	for _, path := range paths {
		require.NotEqual(t, gjson.GetBytes(body, path).String(), gjson.GetBytes(first, path).String(), path)
		require.NotEqual(t, gjson.GetBytes(first, path).String(), gjson.GetBytes(second, path).String(), path)
	}
	require.Equal(t, gjson.GetBytes(first, "prompt_cache_key").String(), gjson.GetBytes(first, "client_metadata.session_id").String())

	var embeddedFirst map[string]any
	var embeddedSecond map[string]any
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(first, "client_metadata.x-codex-turn-metadata").String()), &embeddedFirst))
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(second, "client_metadata.x-codex-turn-metadata").String()), &embeddedSecond))
	for _, field := range []string{"installation_id", "session_id", "thread_id", "turn_id", "window_id"} {
		require.NotEqual(t, embeddedFirst[field], embeddedSecond[field], field)
	}
}

func TestCodexAccountIdentityNamespaceUsesStableCredentialSource(t *testing.T) {
	firstRow := &Account{ID: 8, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "shared-upstream-account"}}
	secondRow := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "shared-upstream-account"}}
	require.Equal(t, codexAccountIdentityNamespace(firstRow), codexAccountIdentityNamespace(secondRow))

	firstUser := &Account{ID: 20, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "team-account", "chatgpt_user_id": "user-1"}}
	sameUser := &Account{ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "team-account", "chatgpt_user_id": "user-1"}}
	secondUser := &Account{ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "team-account", "chatgpt_user_id": "user-2"}}
	require.Equal(t, codexAccountIdentityNamespace(firstUser), codexAccountIdentityNamespace(sameUser))
	require.NotEqual(t, codexAccountIdentityNamespace(firstUser), codexAccountIdentityNamespace(secondUser))

	seed := "11111111-1111-4111-8111-111111111111"
	seeded := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{codexFingerprintSeedExtraKey: seed}}
	require.Equal(t, "seed:"+seed, codexAccountIdentityNamespace(seeded))

	// Local row IDs repeat across independent deployments, so they are not a
	// safe fallback for upstream identity.
	require.Empty(t, codexAccountIdentityNamespace(&Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth}))

	setupTokenA := &Account{ID: 30, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "setup-token-a"}}
	setupTokenADuplicate := &Account{ID: 31, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "setup-token-a"}}
	setupTokenB := &Account{ID: 32, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "setup-token-b"}}
	setupNamespace := codexAccountIdentityNamespace(setupTokenA)
	require.NotEmpty(t, setupNamespace)
	require.NotContains(t, setupNamespace, "setup-token-a")
	require.Equal(t, setupNamespace, codexAccountIdentityNamespace(setupTokenADuplicate))
	require.NotEqual(t, setupNamespace, codexAccountIdentityNamespace(setupTokenB))
}

func TestCodexAccountIdentitySourceResolvesShadowAndOverwritesFailoverContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	parentID := int64(11)
	parent := &Account{ID: parentID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "team-account",
		"chatgpt_user_id":    "user-1",
	}}
	shadow := &Account{ID: 111, ParentAccountID: &parentID, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	service := &OpenAIGatewayService{accountRepo: &codexAccountIdentityRepoStub{account: parent}}

	resolved, err := service.prepareCodexAccountIdentitySource(context.Background(), c, shadow)
	require.NoError(t, err)
	require.Same(t, parent, resolved)
	require.Same(t, parent, codexAccountIdentitySource(c, shadow))

	req, err := service.buildUpstreamRequest(
		context.Background(), c, shadow,
		[]byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-session"}`),
		"token", true, "client-session", true,
	)
	require.NoError(t, err)
	// 出站会话身份用官方头名承载：session-id 由客户端原始会话 UUID 作用域化而来，
	// 下划线 Session_ID/Conversation_ID 不再发出。
	scopedSession := scopeCodexAccountIdentityValue(parent, 0, "session", "client-session")
	require.Equal(t, scopedSession, req.Header.Get("session-id"))
	require.Equal(t, scopedSession, req.Header.Get("thread-id"))
	require.Equal(t, scopedSession, req.Header.Get("x-client-request-id"))
	require.Equal(t, scopedSession+":0", req.Header.Get("x-codex-window-id"))
	require.Empty(t, req.Header.Get("session_id"))
	require.Empty(t, req.Header.Get("conversation_id"))

	next := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "other-account",
		"chatgpt_user_id":    "user-2",
	}}
	resolved, err = service.prepareCodexAccountIdentitySource(context.Background(), c, next)
	require.NoError(t, err)
	require.Same(t, next, resolved)
	require.Same(t, next, codexAccountIdentitySource(c, shadow))
}

func TestBuildOpenAIWSHeadersNamespacesCodexIdentityByOAuthAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	c.Set("api_key_id", int64(77))
	c.Request.Header.Set("x-codex-installation-id", "client-installation")
	c.Request.Header.Set("thread-id", "client-thread")
	c.Request.Header.Set("x-codex-window-id", "client-window")
	c.Request.Header.Set("x-client-request-id", "client-request")

	account11 := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-11"}}
	account19 := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-19"}}
	service := &OpenAIGatewayService{}
	build := func(account *Account) http.Header {
		headers, _, err := service.buildOpenAIWSHeaders(
			context.Background(), c, account, "token",
			OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2},
			true, "", "", "client-session", "", "",
		)
		require.NoError(t, err)
		return headers
	}

	first := build(account11)
	firstAgain := build(account11)
	second := build(account19)
	// WS 握手仍发下划线 session_id（路线 B 待办），HTTP 侧已切官方头名。
	for _, header := range []string{"session_id", "x-codex-installation-id", "thread-id", "x-codex-window-id", "x-client-request-id"} {
		require.NotEmpty(t, first.Get(header), header)
		require.Equal(t, first.Get(header), firstAgain.Get(header), header)
		require.NotEqual(t, first.Get(header), second.Get(header), header)
	}

	httpRequest, err := service.buildUpstreamRequest(
		context.Background(), c, account11,
		[]byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-session"}`),
		"token", true, "client-session", true,
	)
	require.NoError(t, err)
	// HTTP 出站与 WS 握手都由同一个原始客户端会话键派生；HTTP 侧已切到官方头名，
	// WS 握手仍带下划线形态（路线 B 待办），因此这里只校验 HTTP 侧形态与派生稳定。
	require.Equal(t,
		scopeCodexAccountIdentityValue(account11, getAPIKeyIDFromContext(c), "session", "client-session"),
		httpRequest.Header.Get("session-id"),
	)
	require.Empty(t, httpRequest.Header.Get("session_id"))
}

func TestBuildUpstreamRequestNamespacesCodexIdentityByOAuthAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{}
	body := []byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-session"}`)

	build := func(accountID int64, chatgptAccountID string) http.Header {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		c.Set("api_key", &APIKey{ID: 77})
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.0")
		c.Request.Header.Set("x-codex-installation-id", "client-installation")
		c.Request.Header.Set("x-codex-window-id", "client-window")
		c.Request.Header.Set("session-id", "client-session")
		c.Request.Header.Set("thread-id", "client-thread")
		c.Request.Header.Set("x-client-request-id", "client-request")
		c.Request.Header.Set("x-codex-turn-metadata", `{"installation_id":"client-installation","session_id":"client-session","thread_id":"client-thread","turn_id":"client-turn","window_id":"client-window"}`)

		account := &Account{
			ID:       accountID,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"chatgpt_account_id": chatgptAccountID,
			},
		}
		req, err := svc.buildUpstreamRequest(
			context.Background(), c, account, body, "oauth-token", true, "client-session", true,
		)
		require.NoError(t, err)
		return req.Header
	}

	first := build(11, "chatgpt-account-11")
	firstAgain := build(11, "chatgpt-account-11")
	second := build(19, "chatgpt-account-19")

	identityHeaders := []string{
		"x-codex-window-id",
		"session-id",
		"thread-id",
		"x-client-request-id",
		"x-codex-turn-metadata",
	}
	checked := 0
	for _, header := range identityHeaders {
		if first.Get(header) == "" && second.Get(header) == "" {
			continue
		}
		checked++
		require.NotEmpty(t, first.Get(header), header)
		require.Equal(t, first.Get(header), firstAgain.Get(header), "same account must retain stable identity: %s", header)
		require.NotEqual(t, first.Get(header), second.Get(header), "account failover must rotate upstream identity: %s", header)
	}
	require.GreaterOrEqual(t, checked, 5, "test must exercise the real outbound identity surface")
	// 桌面 app 会带 x-codex-installation-id 进来，但官方 HTTP 出站不发这个头，
	// 因此透传白名单不再放行它：客户端带了也不得出现在出站头里。
	require.Empty(t, first.Get("x-codex-installation-id"))
	require.Empty(t, second.Get("x-codex-installation-id"))
}

// 出站去掉 x-codex-installation-id 头，但正文 client_metadata 里的同名键保持不变
// （官方命令行确实只在正文里带 installation_id，作用域化规则也不受影响）。
func TestForwardDropsClientInstallationIDHeaderButKeepsBodyClientMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	c.Request.Header.Set("originator", "codex_cli_rs")
	c.Request.Header.Set("x-codex-installation-id", "client-installation")

	body := []byte(`{"model":"gpt-5.6-codex","stream":false,"prompt_cache_key":"client-session","client_metadata":{"x-codex-installation-id":"client-installation"},"input":[{"type":"message","role":"user","content":"hi"}]}`)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             91,
		Name:           "oauth-installation-drop",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)

	require.Empty(t, upstream.lastReq.Header.Get("x-codex-installation-id"),
		"客户端带来的 x-codex-installation-id 不得出现在出站头里")
	require.NotEmpty(t, upstream.lastBody)
	require.Equal(t,
		scopeCodexAccountIdentityValue(account, getAPIKeyIDFromContext(c), codexIdentityKindInstallation, "client-installation"),
		gjson.GetBytes(upstream.lastBody, "client_metadata.x-codex-installation-id").String(),
		"正文 client_metadata 里的同名键仍按既有作用域化规则保留",
	)
}

// An ephemeral Codex fork, such as thread/sample, names itself in
// client_metadata.session_id but keeps its parent's session-id header and
// prompt_cache_key. Upstream, the fork must keep the parent's cache key.
func TestCodexForkKeepsParentPromptCacheKeyUpstream(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "transformed", true: "passthrough"}[passthrough], func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			forward := func(promptCacheKey, bodySessionID string) (http.Header, []byte) {
				t.Helper()
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.167.0")
				c.Request.Header.Set("originator", "codex_cli_rs")
				c.Request.Header.Set("session-id", "parent-session")
				body := []byte(`{"model":"gpt-5.6-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
				body, err := sjson.SetBytes(body, "prompt_cache_key", promptCacheKey)
				require.NoError(t, err)
				body, err = sjson.SetBytes(body, "client_metadata.session_id", bodySessionID)
				require.NoError(t, err)

				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
					Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
				}}
				svc := &OpenAIGatewayService{
					cfg:           &config.Config{},
					httpUpstream:  upstream,
					toolCorrector: NewCodexToolCorrector(),
				}
				account := newTestOAuthAccount(4501, map[string]any{"openai_oauth_passthrough": passthrough})
				account.Status = StatusActive
				account.Schedulable = true
				account.Concurrency = 1
				account.Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"}

				_, err = svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.NotNil(t, upstream.lastReq)
				return upstream.lastReq.Header, upstream.lastBody
			}

			parentHeader, parentBody := forward("parent-session", "parent-session")
			parentKey := gjson.GetBytes(parentBody, "prompt_cache_key").String()
			require.NotEqual(t, "parent-session", parentKey, "the key is account-scoped")
			require.Equal(t, gjson.GetBytes(parentBody, "client_metadata.session_id").String(), parentKey)

			forkHeader, forkBody := forward("parent-session", "fork-session")
			require.Equal(t, parentKey, gjson.GetBytes(forkBody, "prompt_cache_key").String(),
				"a fork keeps its parent's upstream cache key")
			require.Equal(t, parentHeader.Get("session_id"), forkHeader.Get("session_id"))
			require.NotEqual(t,
				gjson.GetBytes(parentBody, "client_metadata.session_id").String(),
				gjson.GetBytes(forkBody, "client_metadata.session_id").String(),
				"the fork keeps its own session identity",
			)

			_, customBody := forward("caller-cache-key", "parent-session")
			require.NotEqual(t, parentKey, gjson.GetBytes(customBody, "prompt_cache_key").String(),
				"a caller-chosen key keeps its own namespace")
		})
	}
}

func TestCodexHTTPAgentRuntimeIdentityIsolation(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"auth_mode": OpenAIAuthModeAgentIdentity, "agent_runtime_id": "runtime-one", "task_id": "old",
	}}
	identity := func(seed string) string {
		headers := http.Header{}
		applyCodexSessionIdentityHeaders(headers, seed)
		applyCodexAccountIdentityHeaders(headers, account, 42)
		return headers.Get("session-id")
	}
	first := identity("session-one")
	require.Regexp(t, `^[0-9a-f-]{36}$`, first)
	account.Credentials["task_id"] = "new"
	require.Equal(t, first, identity("session-one"))
	require.NotEqual(t, first, identity("session-two"))
	account.Credentials["agent_runtime_id"] = "runtime-two"
	require.NotEqual(t, first, identity("session-one"))
}
