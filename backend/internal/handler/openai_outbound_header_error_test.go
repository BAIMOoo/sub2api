//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type codexWindowSchedulerSettings struct{ service.SettingRepository }

func (codexWindowSchedulerSettings) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{"openai_advanced_scheduler_enabled": "true"}, nil
}

func (codexWindowSchedulerSettings) GetValue(context.Context, string) (string, error) {
	return "", nil
}

func TestOpenAIInternalOutboundHeaderErrorRemains502(t *testing.T) {
	for _, anthropic := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		require.True(t, (&OpenAIGatewayHandler{}).writeCodexHTTPTransportConfigError(c, &service.OpenAIOutboundHeaderError{}, false, anthropic))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		if anthropic {
			require.Equal(t, "api_error", gjson.Get(rec.Body.String(), "error.type").String())
		} else {
			require.Equal(t, "upstream_configuration_error", gjson.Get(rec.Body.String(), "error.code").String())
		}
	}
}

func TestOpenAIGatewayHandler_InvalidCodexWindowHeaderReturns400(t *testing.T) {
	// The scheduler setting is cached process-wide; a subprocess makes this
	// regression independent of other handler tests and their settings.
	const childEnv = "SUB2API_WINDOW_HEADER_TEST_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenAIGatewayHandler_InvalidCodexWindowHeaderReturns400$", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	gin.SetMode(gin.TestMode)
	const groupID int64 = 9201
	for _, tc := range []struct {
		name, path, body string
		call             func(*OpenAIGatewayHandler, *gin.Context)
	}{
		{"responses", "/v1/responses", `{"model":"gpt-5.2","input":"private-prompt"}`, (*OpenAIGatewayHandler).Responses},
		{"chat", "/v1/chat/completions", `{"model":"gpt-5.2","messages":[{"role":"user","content":"private-prompt"}]}`, (*OpenAIGatewayHandler).ChatCompletions},
		{"messages", "/v1/messages", `{"model":"gpt-5.2","max_tokens":16,"messages":[{"role":"user","content":"private-prompt"}]}`, (*OpenAIGatewayHandler).Messages},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := []service.Account{modelUpgradeOAuthAccount(1, groupID, ""), modelUpgradeOAuthAccount(2, groupID, "")}
			upstream := newAstraProCapturedUpstream()
			repo := &modelUpgradeAcceptanceAccountRepo{openAIImagesSizeRoutingAccountRepo: openAIImagesSizeRoutingAccountRepo{openAIImagesFailoverAccountRepo{accounts: accounts}}}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			rateLimit := service.NewRateLimitService(repo, nil, cfg, nil, nil)
			rateLimit.SetSettingService(service.NewSettingService(codexWindowSchedulerSettings{}, cfg))
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, rateLimit, billing, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
			handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			handler.maxAccountSwitches = 10
			require.Zero(t, gateway.SnapshotOpenAIAccountSchedulerMetrics().RuntimeStatsAccountCount)
			c, rec := newModelUpgradeAcceptanceResponseContext(t, groupID, tc.body)
			core, logs := observer.New(zap.DebugLevel)
			c.Request = c.Request.WithContext(logger.IntoContext(c.Request.Context(), zap.New(core)))
			c.Request.URL.Path = tc.path
			c.Request.Header.Set("X-Codex-Window-Id", "session:bad")
			apiKey, ok := middleware.GetAPIKeyFromContext(c)
			require.True(t, ok)
			apiKey.Group.AllowMessagesDispatch = true

			tc.call(handler, c)

			require.Equal(t, http.StatusBadRequest, rec.Code, "%s logs=%+v", rec.Body.String(), logs.All())
			require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
			require.Equal(t, "invalid Codex window identity", gjson.Get(rec.Body.String(), "error.message").String())
			require.NotContains(t, rec.Body.String(), "session:bad")
			require.NotContains(t, rec.Body.String(), "private-prompt")
			_, accountIDs, _ := upstream.snapshot()
			require.Empty(t, accountIDs)
			require.Empty(t, repo.cooldownSnapshot())
			metrics := gateway.SnapshotOpenAIAccountSchedulerMetrics()
			require.EqualValues(t, 1, metrics.SelectTotal)
			require.Zero(t, metrics.AccountSwitchTotal)
			require.Zero(t, metrics.RuntimeStatsAccountCount, "no scheduling result or failure was reported")
			gateway.ReportOpenAIAccountScheduleResult(&accounts[0], "gpt-5.2", false, nil)
			require.Equal(t, 1, gateway.SnapshotOpenAIAccountSchedulerMetrics().RuntimeStatsAccountCount, "negative control proves failure reporting is observable")
		})
	}
}
