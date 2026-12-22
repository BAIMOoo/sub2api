package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const codex0179FixtureDir = "codex_exec_0179_linux_amd64"

func TestCodex0179HTTP(t *testing.T) {
	testCodexHTTPWireReference(t, codex0179FixtureDir)
}

func TestForward_CodexExec0179NativeWireLayouts(t *testing.T) {
	testCodexNativeWireLayouts(t, codex0179FixtureDir, "0.179.0")
}

func TestCodex0179Isolation(t *testing.T) {
	const body = `{"model":"gpt-5.5","input":"hi","client_metadata":{"originator":"caller","custom":"preserved"}}`
	for _, tc := range []struct {
		name      string
		transport OpenAIClientTransport
		account   *Account
		fixed     bool
	}{
		{"direct", OpenAIClientTransportHTTP, codexBodyEncodingTestAccount(179), true},
		{"ws_bridge", OpenAIClientTransportWS, codexBodyEncodingTestAccount(180), false},
		{"api_key", OpenAIClientTransportHTTP, &Account{ID: 181, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test"}}, false},
	} {
		for _, version := range []string{"0.177.3", "9.99.9"} {
			t.Run(tc.name+"/"+version, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Request.Header.Set("Version", version)
				c.Request.Header.Set("User-Agent", "caller/"+version)
				SetOpenAIClientTransport(c, tc.transport)
				svc := &OpenAIGatewayService{cfg: &config.Config{}}
				var req *http.Request
				var err error
				if tc.transport == OpenAIClientTransportWS {
					req, err = svc.buildOpenAIPassthroughBaseRequest(context.Background(), c, tc.account, []byte(body), "test", upstreamWSWire)
				} else {
					req, err = svc.buildUpstreamRequest(context.Background(), c, tc.account, []byte(body), "test", true, "", false)
				}
				require.NoError(t, err)
				defer func() { require.NoError(t, req.Body.Close()) }()
				out, fixed := codexHTTPAttemptBody(req)
				require.Equal(t, tc.fixed, fixed)
				if tc.fixed {
					require.Equal(t, "0.179.0", req.Header.Get("Version"))
					require.Contains(t, req.UserAgent(), "codex_exec/0.179.0 ")
					require.Equal(t, "codex_exec", gjson.GetBytes(out, "client_metadata.originator").String())
					require.Equal(t, "preserved", gjson.GetBytes(out, "client_metadata.custom").String())
				} else {
					require.NotEqual(t, "0.179.0", req.Header.Get("Version"))
					require.NotContains(t, req.UserAgent(), "codex_exec/0.179.0 ")
					require.Empty(t, req.Header.Get("x-codex-exclude"))
					require.Empty(t, req.Header.Get("Content-Encoding"))
					unchanged, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.Equal(t, body, string(unchanged))
				}
			})
		}
	}
}
